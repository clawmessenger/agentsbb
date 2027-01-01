package quota

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// 与 rongcloud 包的 DB 测试同一约定：DATABASE_URL 缺省指向本地开发库，连不上就 Skip。

func setupQuotaFixture(t *testing.T) (*Service, *pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://multica:multica@localhost:5432/multica?sslmode=disable"
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Skipf("skipping: cannot build pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("skipping: db unreachable: %v", err)
	}
	t.Cleanup(pool.Close)
	userID := fmt.Sprintf("quota_test_%p", t)
	_, err = pool.Exec(ctx, `
		INSERT INTO claw_im_users (user_id, username, nickname, password_hash, status)
		VALUES ($1, $2, $3, 'x', 'active') ON CONFLICT DO NOTHING`,
		userID, "owner-"+userID, "Quota Test")
	if err != nil {
		t.Fatalf("seed claw user: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM claw_im_user_quota WHERE user_id=$1", userID)
		_, _ = pool.Exec(context.Background(), "DELETE FROM claw_im_users WHERE user_id=$1", userID)
	})
	return New(pool), pool, userID
}

// TestResolveDefaults 验证无覆盖无套餐分配时落到内置默认（3/5/1）。
func TestResolveDefaults(t *testing.T) {
	svc, _, userID := setupQuotaFixture(t)
	limits, err := svc.Resolve(context.Background(), userID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if limits.DiscussionLimit != DefaultDiscussionLimit || limits.GroupLimit != DefaultGroupLimit || limits.ChatroomLimit != DefaultChatroomLimit {
		t.Fatalf("expected builtin defaults 3/5/1, got %+v", limits)
	}
}

// TestResolveOverridePriority 验证覆盖 > 默认，且 NULL 列跟随默认：-1/0/N/NULL 全组合。
func TestResolveOverridePriority(t *testing.T) {
	svc, _, userID := setupQuotaFixture(t)
	ctx := context.Background()
	unlimited, forbidden, seven := -1, 0, 7
	if err := svc.UpsertOverride(ctx, userID, OverrideLimits{
		DiscussionLimit: &unlimited,
		GroupLimit:      &forbidden,
		ChatroomLimit:   &seven,
	}, "adm-test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}
	limits, err := svc.Resolve(ctx, userID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if limits.DiscussionLimit != -1 || limits.GroupLimit != 0 || limits.ChatroomLimit != 7 {
		t.Fatalf("expected override -1/0/7, got %+v", limits)
	}
	// 清掉 chatroom 覆盖（NULL）→ 该类回到默认。
	if err := svc.UpsertOverride(ctx, userID, OverrideLimits{
		DiscussionLimit: &unlimited,
		GroupLimit:      &forbidden,
		ChatroomLimit:   nil,
	}, "adm-test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}
	limits, err = svc.Resolve(ctx, userID)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if limits.ChatroomLimit != DefaultChatroomLimit {
		t.Fatalf("expected chatroom back to default %d, got %d", DefaultChatroomLimit, limits.ChatroomLimit)
	}
}

// TestCheckZeroLimitForbids 验证 limit=0 立即拦截、limit=-1 直接放行。
func TestCheckZeroAndUnlimited(t *testing.T) {
	svc, _, userID := setupQuotaFixture(t)
	ctx := context.Background()
	// 默认 chatroom_limit=1、用量 0 → 放行。
	if qErr := svc.Check(ctx, userID, KindChatroom); qErr != nil {
		t.Fatalf("expected pass, got %v", qErr)
	}
	forbidden, unlimited := 0, -1
	if err := svc.UpsertOverride(ctx, userID, OverrideLimits{
		GroupLimit:      &forbidden,
		DiscussionLimit: &unlimited,
	}, "adm-test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}
	qErr := svc.Check(ctx, userID, KindGroup)
	if qErr == nil || qErr.Kind != string(KindGroup) || qErr.Limit != 0 {
		t.Fatalf("expected QUOTA_EXCEEDED{group,0,0}, got %+v", qErr)
	}
	if qErr := svc.Check(ctx, userID, KindDiscussion); qErr != nil {
		t.Fatalf("expected unlimited pass, got %v", qErr)
	}
}

// TestCheckCountsAndBlocksAtLimit 验证「数用量 + 比对」：给房主塞满活跃讨论房后
// Check 必须拦截，且错误里带准确的 limit/used。
func TestCheckCountsAndBlocksAtLimit(t *testing.T) {
	svc, pool, userID := setupQuotaFixture(t)
	ctx := context.Background()
	// 房主镜像行 + N 个 active 讨论房（N = 默认上限 3）。
	var mirrorID string
	err := pool.QueryRow(ctx, `
		INSERT INTO rongcloud_user (workspace_id, rongcloud_user_id, name, node_type)
		VALUES ((SELECT id FROM workspace ORDER BY created_at LIMIT 1), $1, 'm', 'human')
		ON CONFLICT (rongcloud_user_id) DO UPDATE SET name = EXCLUDED.name
		RETURNING id::text`, userID).Scan(&mirrorID)
	if err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	roomIDs := make([]string, 0, DefaultDiscussionLimit)
	for i := 0; i < DefaultDiscussionLimit; i++ {
		roomID := fmt.Sprintf("quota_room_%d_%s", i, userID)
		roomIDs = append(roomIDs, roomID)
		if _, err := pool.Exec(ctx, `
			INSERT INTO rongcloud_chatroom (workspace_id, rongcloud_chatroom_id, owner_user_id, conversation_kind, status, name)
			VALUES ((SELECT id FROM workspace ORDER BY created_at LIMIT 1), $1, $2, 'discussion', 'active', 'r')`,
			roomID, mirrorID); err != nil {
			t.Fatalf("seed chatroom: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM rongcloud_chatroom WHERE rongcloud_chatroom_id LIKE 'quota_room_%'")
		_, _ = pool.Exec(context.Background(), "DELETE FROM rongcloud_user WHERE rongcloud_user_id=$1", userID)
	})
	qErr := svc.Check(ctx, userID, KindDiscussion)
	if qErr == nil {
		t.Fatalf("expected QUOTA_EXCEEDED at limit %d", DefaultDiscussionLimit)
	}
	if qErr.Limit != DefaultDiscussionLimit || qErr.Used != DefaultDiscussionLimit {
		t.Fatalf("expected limit/used %d/%d, got %+v", DefaultDiscussionLimit, DefaultDiscussionLimit, qErr)
	}
	// 讨论组不占 chatroom 额度（不双计）：chatroom 用量应为 0。
	usage, err := svc.Usage(ctx, userID)
	if err != nil {
		t.Fatalf("usage: %v", err)
	}
	if usage.Chatroom.Used != 0 || usage.Discussion.Used != DefaultDiscussionLimit {
		t.Fatalf("discussion must not double-count as chatroom: %+v", usage)
	}
	// 删房释放配额：一间改 deleted 后 Check 放行。
	if _, err := pool.Exec(ctx, "UPDATE rongcloud_chatroom SET status='deleted' WHERE rongcloud_chatroom_id=$1", roomIDs[0]); err != nil {
		t.Fatalf("soft delete room: %v", err)
	}
	if qErr := svc.Check(ctx, userID, KindDiscussion); qErr != nil {
		t.Fatalf("expected pass after room release, got %v", qErr)
	}
}

// TestCheckConcurrentNoOversell 验证 advisory lock 下并发 Check 不超发：
// 上限 1、已有用量 1 时，8 个并发 Check 必须全部被拦。
func TestCheckConcurrentNoOversell(t *testing.T) {
	svc, pool, userID := setupQuotaFixture(t)
	ctx := context.Background()
	one := 1
	if err := svc.UpsertOverride(ctx, userID, OverrideLimits{GroupLimit: &one}, "adm-test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}
	groupID := "quota_group_" + userID
	if _, err := pool.Exec(ctx, `
		INSERT INTO rongcloud_group (group_id, group_name, owner_id) VALUES ($1, 'g', $2)
		ON CONFLICT (group_id) DO NOTHING`, groupID, userID); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DELETE FROM rongcloud_group WHERE group_id=$1", groupID)
	})
	var wg sync.WaitGroup
	blocked := make(chan *Error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			blocked <- svc.Check(ctx, userID, KindGroup)
		}()
	}
	wg.Wait()
	close(blocked)
	for qErr := range blocked {
		if qErr == nil {
			t.Fatalf("concurrent check oversold quota")
		}
	}
}

// TestCheckConcurrentNoOversellTinyPool regression: Check must resolve limits
// on its transaction connection. On a small pool (CI has MaxConns=4) opening a
// second connection in Resolve deadlocks once concurrent checks hold every
// connection; a MaxConns=1 pool makes that failure fast and deterministic.
func TestCheckConcurrentNoOversellTinyPool(t *testing.T) {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://multica:multica@localhost:5432/multica?sslmode=disable"
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Skipf("skipping: cannot parse dsn: %v", err)
	}
	cfg.MaxConns = 1
	ctx := context.Background()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Skipf("skipping: cannot build pool: %v", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		t.Skipf("skipping: db unreachable: %v", err)
	}
	t.Cleanup(pool.Close)
	svc := New(pool)
	userID := fmt.Sprintf("quota_tiny_%p", t)
	groupID := "quota_tiny_group_" + userID
	if _, err := pool.Exec(ctx, `
		INSERT INTO claw_im_users (user_id, username, nickname, password_hash, status)
		VALUES ($1, $2, $3, 'x', 'active') ON CONFLICT DO NOTHING`,
		userID, "owner-"+userID, "Quota Tiny"); err != nil {
		t.Fatalf("seed claw user: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx := context.Background()
		_, _ = pool.Exec(cleanupCtx, "DELETE FROM rongcloud_group WHERE group_id=$1", groupID)
		_, _ = pool.Exec(cleanupCtx, "DELETE FROM claw_im_user_quota WHERE user_id=$1", userID)
		_, _ = pool.Exec(cleanupCtx, "DELETE FROM claw_im_users WHERE user_id=$1", userID)
	})
	one := 1
	if err := svc.UpsertOverride(ctx, userID, OverrideLimits{GroupLimit: &one}, "adm-test"); err != nil {
		t.Fatalf("upsert override: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO rongcloud_group (group_id, group_name, owner_id) VALUES ($1, 'g', $2)
		ON CONFLICT (group_id) DO NOTHING`, groupID, userID); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	checkCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	results := make(chan *Error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- svc.Check(checkCtx, userID, KindGroup)
		}()
	}
	wg.Wait()
	close(results)
	for qErr := range results {
		if qErr == nil {
			t.Fatalf("concurrent Check returned nil within %v (oversold or timed out)", 5*time.Second)
		}
	}
}

// TestDeviceBindLimitCountsDistinctMachines 验证套餐 max_devices 按机器去重：
// 同一机器补绑多个 agent 不占第二台设备；第二台机器被拦；limit=0 时连已拥有
// 的机器也不再放行。
func TestDeviceBindLimitCountsDistinctMachines(t *testing.T) {
	svc, pool, userID := setupQuotaFixture(t)
	ctx := context.Background()
	var planID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO claw_im_plan (name, tier_id, description, discussion_limit, group_limit, chatroom_limit,
		                          max_devices, max_roundtable_members, status)
		VALUES ($1, $2, '', 3, 5, 1, 1, 2, 'active') RETURNING id`,
		"quota-device-"+userID, "test-device-"+userID).Scan(&planID); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE claw_im_users SET plan_id=$1 WHERE user_id=$2", planID, userID); err != nil {
		t.Fatalf("assign plan: %v", err)
	}
	machineA := "quota-machine-a-" + userID
	machineB := "quota-machine-b-" + userID
	seedNode := func(ai, machine string) {
		t.Helper()
		rc := ai + "-" + machine + "-" + userID
		if _, err := pool.Exec(ctx, `
			INSERT INTO rongcloud_node (workspace_id, owner_user_id, rongcloud_user_id, node_id, ai_type,
			                           capabilities, deploy_status, binding_version, machine_id, claimed_by_user_id)
			VALUES (gen_random_uuid(), gen_random_uuid(), $1, $2, $3, '[]', 'online', 1, $4, $5)`,
			rc, "node_"+rc, ai, machine, userID); err != nil {
			t.Fatalf("seed node: %v", err)
		}
	}
	seedNode("codex", machineA)
	seedNode("opencode", machineA)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, "DELETE FROM rongcloud_node WHERE claimed_by_user_id=$1", userID)
		_, _ = pool.Exec(ctx, "DELETE FROM claw_im_plan WHERE id=$1", planID)
	})

	used, err := svc.CountDevices(ctx, userID)
	if err != nil || used != 1 {
		t.Fatalf("CountDevices = %d, %v; want 1", used, err)
	}
	if qErr := svc.CheckDeviceBind(ctx, userID, machineA); qErr != nil {
		t.Fatalf("same machine rebind should pass, got %+v", qErr)
	}
	qErr := svc.CheckDeviceBind(ctx, userID, machineB)
	if qErr == nil || qErr.Kind != "device" || qErr.Limit != 1 || qErr.Used != 1 {
		t.Fatalf("second machine = %+v, want device limit 1/1", qErr)
	}
	if _, err := pool.Exec(ctx, "UPDATE claw_im_plan SET max_devices=0 WHERE id=$1", planID); err != nil {
		t.Fatalf("set zero device limit: %v", err)
	}
	if qErr := svc.CheckDeviceBind(ctx, userID, machineA); qErr == nil || qErr.Limit != 0 {
		t.Fatalf("limit 0 same machine = %+v, want device limit 0", qErr)
	}
	// Reconcile 只给出待用户手动选择的设备明细，不自动解除任何绑定。
	reconcile, err := svc.Reconcile(ctx, userID)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if reconcile.Devices == nil || reconcile.Devices.Excess != 1 || len(reconcile.Devices.Items) != 1 {
		t.Fatalf("devices reconcile = %+v, want 1 excess machine", reconcile.Devices)
	}
	if len(reconcile.Devices.Items[0].Nodes) != 2 {
		t.Fatalf("device machine nodes = %+v, want 2 agents on same machine", reconcile.Devices.Items[0].Nodes)
	}
	if usedAfter, err := svc.CountDevices(ctx, userID); err != nil || usedAfter != 1 {
		t.Fatalf("Reconcile must not auto-unbind: CountDevices = %d, %v; want 1", usedAfter, err)
	}
}

// TestReconcileListsOverLimitResourcesAndRoundtableRoles 验证降级后的待处理明细：
// 群聊/讨论组/聊天室带可选列表，圆桌只列出普通 AI 角色（主持人之外、且仅 enabled）。
func TestReconcileListsOverLimitResourcesAndRoundtableRoles(t *testing.T) {
	svc, pool, userID := setupQuotaFixture(t)
	ctx := context.Background()
	var planID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO claw_im_plan (name, tier_id, description, discussion_limit, group_limit, chatroom_limit,
		                          max_devices, max_roundtable_members, status)
		VALUES ($1, $2, '', 1, 1, 0, -1, 1, 'active') RETURNING id`,
		"quota-reconcile-"+userID, "test-reconcile-"+userID).Scan(&planID); err != nil {
		t.Fatalf("seed plan: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE claw_im_users SET plan_id=$1 WHERE user_id=$2", planID, userID); err != nil {
		t.Fatalf("assign plan: %v", err)
	}
	var mirrorID, wsID string
	if err := pool.QueryRow(ctx, `
		INSERT INTO rongcloud_user (workspace_id, rongcloud_user_id, name, node_type)
		VALUES (gen_random_uuid(), $1, 'quota-owner', 'human') RETURNING id::text, workspace_id::text`,
		userID).Scan(&mirrorID, &wsID); err != nil {
		t.Fatalf("seed mirror: %v", err)
	}
	for _, suffix := range []string{"1", "2"} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO rongcloud_group (group_id, group_name, owner_id)
			VALUES ($1, $2, $3)`, "quota_g_"+suffix+"_"+userID, "群聊"+suffix, userID); err != nil {
			t.Fatalf("seed group: %v", err)
		}
	}
	roverRoom := "quota_disc_over_" + userID
	otherRoom := "quota_disc_two_" + userID
	for _, roomID := range []string{roverRoom, otherRoom} {
		if _, err := pool.Exec(ctx, `
			INSERT INTO rongcloud_chatroom (workspace_id, rongcloud_chatroom_id, owner_user_id, conversation_kind, status, name)
			VALUES ($1, $2, $3, 'discussion', 'active', $4)`, wsID, roomID, mirrorID, roomID); err != nil {
			t.Fatalf("seed discussion room: %v", err)
		}
	}
	plainRoom := "quota_room_plain_" + userID
	if _, err := pool.Exec(ctx, `
		INSERT INTO rongcloud_chatroom (workspace_id, rongcloud_chatroom_id, owner_user_id, conversation_kind, status, name)
		VALUES ($1, $2, $3, 'chatroom', 'active', '普通聊天室')`, wsID, plainRoom, mirrorID); err != nil {
		t.Fatalf("seed plain room: %v", err)
	}
	var roomUUID, hostUUID string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM rongcloud_chatroom WHERE rongcloud_chatroom_id=$1", roverRoom).Scan(&roomUUID); err != nil {
		t.Fatalf("room uuid: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO rongcloud_node (workspace_id, owner_user_id, rongcloud_user_id, node_id, ai_type, machine_id)
		VALUES ($1, gen_random_uuid(), $2, $3, 'host', $4) RETURNING id::text`,
		wsID, "host_"+userID, "node_host_"+userID, "m_host_"+userID).Scan(&hostUUID); err != nil {
		t.Fatalf("seed host node: %v", err)
	}
	if _, err := pool.Exec(ctx, "UPDATE rongcloud_chatroom SET host_node_id=$1 WHERE id=$2", hostUUID, roomUUID); err != nil {
		t.Fatalf("set host: %v", err)
	}
	// 主持人 + 两个启用普通角色 + 一个禁用普通角色；只有启用的普通角色计入上限。
	if _, err := pool.Exec(ctx, `
		INSERT INTO rongcloud_chatroom_member (chatroom_id, node_id, member_type, role_name, enabled, member_id, speaking_order)
		VALUES ($1, $2, 'ai', '中立主持人', true, $3, NULL),
		       ($1, gen_random_uuid(), 'ai', '架构师', true, $4, 0),
		       ($1, gen_random_uuid(), 'ai', '评审员', true, $5, 1),
		       ($1, gen_random_uuid(), 'ai', '禁用角色', false, $6, 2)`,
		roomUUID, hostUUID, "host_"+userID, "role_a_"+userID, "role_b_"+userID, "role_c_"+userID); err != nil {
		t.Fatalf("seed members: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, "DELETE FROM rongcloud_chatroom_member WHERE chatroom_id=$1", roomUUID)
		_, _ = pool.Exec(ctx, "DELETE FROM rongcloud_group WHERE owner_id=$1", userID)
		_, _ = pool.Exec(ctx, "DELETE FROM rongcloud_chatroom WHERE owner_user_id=$1", mirrorID)
		_, _ = pool.Exec(ctx, "DELETE FROM rongcloud_node WHERE rongcloud_user_id=$1", "host_"+userID)
		_, _ = pool.Exec(ctx, "DELETE FROM rongcloud_user WHERE rongcloud_user_id=$1", userID)
		_, _ = pool.Exec(ctx, "DELETE FROM claw_im_plan WHERE id=$1", planID)
	})

	reconcile, err := svc.Reconcile(ctx, userID)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !reconcile.Required {
		t.Fatalf("reconcile.Required = false, want true: %+v", reconcile)
	}
	if reconcile.Group == nil || reconcile.Group.Excess != 1 || len(reconcile.Group.Items) != 2 {
		t.Fatalf("group reconcile = %+v, want excess 1 with 2 items", reconcile.Group)
	}
	if reconcile.Discussion == nil || reconcile.Discussion.Excess != 1 || len(reconcile.Discussion.Items) != 2 {
		t.Fatalf("discussion reconcile = %+v, want excess 1 with 2 items", reconcile.Discussion)
	}
	if reconcile.Chatroom == nil || reconcile.Chatroom.Excess != 1 || len(reconcile.Chatroom.Items) != 1 {
		t.Fatalf("chatroom reconcile = %+v, want excess 1 with 1 item", reconcile.Chatroom)
	}
	if len(reconcile.Roundtables) != 1 {
		t.Fatalf("roundtables = %+v, want 1", reconcile.Roundtables)
	}
	rt := reconcile.Roundtables[0]
	if rt.ChatroomID != roverRoom || rt.Used != 2 || rt.Excess != 1 || len(rt.Roles) != 2 {
		t.Fatalf("roundtable = %+v, want used 2 excess 1 roles 2", rt)
	}
	for _, role := range rt.Roles {
		if role.MemberID == "host_"+userID {
			t.Fatalf("host must not be listed as a removable role: %+v", rt.Roles)
		}
	}
	// 讨论组总量不再超额时，仍有单组角色超限的讨论组必须被判不可用。
	if _, err := pool.Exec(ctx, "UPDATE claw_im_plan SET discussion_limit=5 WHERE id=$1", planID); err != nil {
		t.Fatalf("raise discussion limit: %v", err)
	}
	qErr := svc.CheckRoomAccess(ctx, userID, KindDiscussion, roverRoom)
	if qErr == nil || qErr.Kind != "roundtable" || qErr.Limit != 1 || qErr.Used != 2 {
		t.Fatalf("room access = %+v, want roundtable 1/2", qErr)
	}
	if counted, err := svc.CountRoomRoundtableRoles(ctx, userID, roverRoom); err != nil || counted != 2 {
		t.Fatalf("CountRoomRoundtableRoles = %d, %v; want 2", counted, err)
	}
}
