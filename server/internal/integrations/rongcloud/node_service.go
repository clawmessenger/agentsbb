package rongcloud

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util/secretbox"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type NodeRegisterParams struct {
	Name          string   `json:"name"`
	MacAddress    string   `json:"mac_address"`
	NodeType      string   `json:"node_type"`
	AIType        string   `json:"ai_type"`
	Capabilities  []string `json:"capabilities"`
	PairingTicket string   `json:"pairing_ticket"` // optional: attribute node to the ticket's workspace
	Agents        []string `json:"agents"`         // optional: agents discovered on the device, reported to the pairing session
	WorkspaceID   pgtype.UUID
	OwnerUserID   pgtype.UUID
}

type NodeRegisterResult struct {
	NodeID                 string   `json:"node_id"`
	Token                  string   `json:"token"`
	Capabilities           []string `json:"capabilities"`
	DeviceCredentialTicket string   `json:"device_credential_ticket"`
	BindingVersion         int      `json:"binding_version"`
}

type NodeService struct {
	queries    *db.Queries
	client     *rongcloudAPIClient
	box        *secretbox.Box
	logger     *slog.Logger
	mu         sync.Mutex
	heartbeats map[pgtype.UUID]time.Time
	// perAgentOpsEnabled 决定是否为每个 agent 单独建一个运维账号
	// （"<agentRC>_ops"）。2026-11 起默认关闭：融云开发环境注册用户上限 100，
	// 而「每 agent 一个 ops」在本机一台就吃掉 20+ 个名额，还让运维入口跟着
	// agent 数量线性膨胀。关掉后运维入口统一回落到每机一个的机器级 ops，
	// 作用域隔离改由提示词 + 命令层 scope 承担（见 packages/agentsbb-cli 的
	// ops.ts / main.ts）。
	//
	// 保留开关是为了可回退：个别设备如果确实需要「每个 agent 一个独立运维
	// 会话」，把 CLAW_PER_AGENT_OPS_ENABLED 置真即可恢复旧行为。
	perAgentOpsEnabled atomic.Bool
	// claimMu guards the memoised friend-edge inversion behind NodeClaimants.
	claimMu      sync.Mutex
	claimCache   map[string]string
	claimCacheAt time.Time
	// claimDB is the connection used for rongcloud_node.claimed_by_user_id, the
	// local projection of "who claims this node" (migrations/600). sqlc has no
	// query for that column yet (and the generated package must not be
	// regenerated during this change), so the projection is read/written with
	// plain SQL. Guarded by mu; set through SetClaimDB.
	claimDB db.DBTX
	// unifiedAccount 打开单账号身份模型：设备端各 agent（含 ops）复用认领用户
	// 的 claw_im_users.rongcloud_token 登录融云，不再每台机器/每个 agent 注册
	// 独立融云账号；消息按 envelope 的 machineId/agent/sessionId 路由。
	unifiedAccount atomic.Bool
}

func NewNodeService(queries *db.Queries, client *rongcloudAPIClient, box *secretbox.Box, logger *slog.Logger) *NodeService {
	if logger == nil {
		logger = slog.Default()
	}
	return &NodeService{queries: queries, client: client, box: box, logger: logger, heartbeats: make(map[pgtype.UUID]time.Time)}
}

// SetPerAgentOpsEnabled 打开/关闭 per-agent 运维账号（默认关闭，见字段注释）。
// 必须在服务开始处理请求前调用；启动后再改只影响此后新建的节点。
func (s *NodeService) SetPerAgentOpsEnabled(enabled bool) {
	s.perAgentOpsEnabled.Store(enabled)
}

// PerAgentOpsEnabled 报告当前是否仍为每个 agent 单独建运维账号。
func (s *NodeService) PerAgentOpsEnabled() bool {
	return s.perAgentOpsEnabled.Load()
}

// SetUnifiedAccountEnabled 打开/关闭单账号身份模型。服务端启动期调用。
func (s *NodeService) SetUnifiedAccountEnabled(enabled bool) {
	s.unifiedAccount.Store(enabled)
}

// UnifiedAccountEnabled 报告是否启用单账号身份模型。
func (s *NodeService) UnifiedAccountEnabled() bool {
	return s.unifiedAccount.Load()
}

// sharedUserToken 返回机器认领用户（claw_im_users）的融云登录凭据。
// 优先取机器主节点自己的 claimed_by_user_id；机器主节点通常不单独写归属，
// 则回落到同机任一已认领 agent 节点上的 claimed_by_user_id。
// 融云 id 就是 user_id 本身，token 取 claw_im_users.rongcloud_token。
func (s *NodeService) sharedUserToken(ctx context.Context, machineNode db.RongcloudNode) (userID, token string, ok bool) {
	dbtx := s.claimStore()
	if dbtx == nil {
		return "", "", false
	}
	if machineNode.ClaimedByUserID.Valid {
		userID = strings.TrimSpace(machineNode.ClaimedByUserID.String)
	}
	if userID == "" {
		machineID := strings.TrimSpace(machineNode.MachineID)
		if machineID == "" {
			machineID = strings.TrimPrefix(machineNode.RongcloudUserID, "rc_node_")
		}
		if machineID != "" {
			var claimed string
			if err := dbtx.QueryRow(ctx,
				`SELECT COALESCE(claimed_by_user_id, '') FROM rongcloud_node
				  WHERE machine_id = $1 AND claimed_by_user_id IS NOT NULL AND btrim(claimed_by_user_id) <> ''
				  ORDER BY updated_at DESC LIMIT 1`,
				machineID).Scan(&claimed); err == nil {
				userID = strings.TrimSpace(claimed)
			}
		}
	}
	if userID == "" {
		return "", "", false
	}
	var stored string
	query := "SELECT COALESCE(rongcloud_token, '') FROM claw_im_users WHERE user_id = $1 AND status = 'active'"
	if err := dbtx.QueryRow(ctx, query, userID).Scan(&stored); err != nil || strings.TrimSpace(stored) == "" {
		return "", "", false
	}
	return userID, strings.TrimSpace(stored), true
}

// heartbeatTTL is how long a device heartbeat stays fresh before the node is
// considered offline.
const heartbeatTTL = 90 * time.Second

// Heartbeat authenticates a device credential and records a liveness tick for
// the node, used to render online/offline status in the legacy device list.
func (s *NodeService) Heartbeat(ctx context.Context, nodeIDText, credentialID, secret string) error {
	if s.queries == nil {
		return errors.New("rongcloud: database not configured")
	}
	node, err := s.queries.GetRongCloudNodeByNodeID(ctx, nodeIDText)
	if err != nil {
		return ErrInvalidDeviceCredential
	}
	device, err := s.queries.GetRongCloudDeviceByNodeAndCredential(ctx, db.GetRongCloudDeviceByNodeAndCredentialParams{
		NodeID:       node.ID,
		CredentialID: pgtype.Text{String: credentialID, Valid: credentialID != ""},
	})
	if err != nil {
		return ErrInvalidDeviceCredential
	}
	if !device.CredentialSecretEncrypted.Valid || s.box == nil {
		return ErrInvalidDeviceCredential
	}
	sealed, err := base64.StdEncoding.DecodeString(device.CredentialSecretEncrypted.String)
	if err != nil {
		return ErrInvalidDeviceCredential
	}
	plain, err := s.box.Open(sealed)
	if err != nil || !hmac.Equal([]byte(plain), []byte(secret)) {
		return ErrInvalidDeviceCredential
	}
	s.mu.Lock()
	s.heartbeats[node.ID] = time.Now()
	s.mu.Unlock()
	return nil
}

// IsOnline reports whether the node has heartbeated within heartbeatTTL.
func (s *NodeService) IsOnline(id pgtype.UUID) bool {
	s.mu.Lock()
	last, ok := s.heartbeats[id]
	s.mu.Unlock()
	return ok && time.Since(last) < heartbeatTTL
}

// GetNodeByNodeID 按业务节点 ID（node_xxx）查节点行，供状态端点使用。
func (s *NodeService) GetNodeByNodeID(ctx context.Context, nodeIDText string) (db.RongcloudNode, error) {
	return s.queries.GetRongCloudNodeByNodeID(ctx, nodeIDText)
}

// OmStatusForNode 返回给定节点所在机器的运维助手（ops 节点）的融云 id 与在线状态。
//
// 背景：ops 节点在设备列表里是隐藏的，只以 om_rongcloud_id 的形式挂在同机
// agent 节点上；而 ops agent 进程和其他 agent 一样按自己的 nodeId 心跳，所以
// 它的在线状态可以直接从心跳表读。没有 MachineID（未绑定机器）或机器上没有
// ops 节点时 found=false，调用方据此省略字段，让前端回退到节点自身状态。
//
// online 的语义是「运维端能不能干活」，不是「ops 进程最近 90s 有没有打卡」：
// ops 子进程由宿主 supervisor 托管，宿主有心跳就一定会被拉起来，所以 ops
// 心跳空窗时回退宿主心跳（见下方 hostAlive）。
func (s *NodeService) OmStatusForNode(ctx context.Context, node db.RongcloudNode) (omRongcloudID string, online bool, found bool, err error) {
	if node.MachineID == "" {
		return "", false, false, nil
	}
	nodes, err := s.queries.ListRongCloudNodesByWorkspace(ctx, node.WorkspaceID)
	if err != nil {
		return "", false, false, fmt.Errorf("list nodes: %w", err)
	}
	// 机器级 ops 的旧命名（"rc_node_<key>_ops"）同样以 "_ops" 结尾，必须用
	// 同机 agent 集合判别，不能只看后缀。挑哪一个由 pickOpsNode 决定 ——
	// per-agent 账号已退役，默认优先机器级（见该函数的注释）。
	agentRCs := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.MachineID == node.MachineID && !isHiddenNode(n) {
			agentRCs[n.RongcloudUserID] = true
		}
	}
	// 宿主节点有心跳 = 这台机器的 supervisor 还活着。ops 子进程是 supervisor
	// 拉起的、和它服务的 agent 同生共死，所以「宿主在线」已经足够说明运维端
	// 在跑 —— ops 自己的心跳只是 30s 一拍，服务端重启后心跳表是空的，头 90s
	// 读到的一定是离线。运维是随设备常驻的能力，不能因为一拍空窗就报离线，
	// 否则用户每次重启服务都会看到「运维助手离线」。
	hostAlive := s.IsOnline(node.ID)
	// 被后台「禁用」的运维账号不能再作为运维入口：否则管理端显示已禁用，
	// 前端却仍指向它，用户点进去就是一个已被停掉的会话。查询失败时保持
	// 原行为（fail-open），避免配置表异常导致所有机器的运维入口消失。
	nodes = s.filterDisabledOpsNodes(ctx, nodes)
	chosen := pickOpsNode(nodes, node.MachineID, node.RongcloudUserID, s.perAgentOpsEnabled.Load())
	if chosen == nil {
		return "", false, false, nil
	}
	return chosen.RongcloudUserID, s.IsOnline(chosen.ID) || hostAlive, true, nil
}

// filterDisabledOpsNodes 剔除被管理端禁用的运维账号节点。
//
// 状态存在 rongcloud_system_config（与后台用户管理页同一份数据），key 为
// admin_ops_account_status:<融云id>。只在 ops 节点上做过滤，agent 节点原样保留。
// 查询出错时返回原切片：宁可让一个已禁用的账号短暂仍可见，也不能让配置表
// 抖动把所有机器的运维入口一次性抹掉。
func (s *NodeService) filterDisabledOpsNodes(ctx context.Context, nodes []db.RongcloudNode) []db.RongcloudNode {
	if s == nil || s.queries == nil || len(nodes) == 0 {
		return nodes
	}
	var workspaceID pgtype.UUID
	for _, n := range nodes {
		if n.WorkspaceID.Valid {
			workspaceID = n.WorkspaceID
			break
		}
	}
	if !workspaceID.Valid {
		return nodes
	}
	configs, err := s.queries.ListRongCloudSystemConfigs(ctx, workspaceID)
	if err != nil {
		return nodes
	}
	disabled := make(map[string]bool)
	for _, cfg := range configs {
		if !strings.HasPrefix(cfg.ConfigKey, "admin_ops_account_status:") {
			continue
		}
		var v struct {
			Status string `json:"status"`
		}
		if json.Unmarshal(cfg.Config, &v) == nil && v.Status != "" && v.Status != "active" {
			disabled[strings.TrimPrefix(cfg.ConfigKey, "admin_ops_account_status:")] = true
		}
	}
	return excludeDisabledOpsNodes(nodes, disabled)
}

// excludeDisabledOpsNodes 是 filterDisabledOpsNodes 的纯逻辑部分，只剔除
// 命中禁用集合的 ops 节点，agent 节点一律保留。
func excludeDisabledOpsNodes(nodes []db.RongcloudNode, disabled map[string]bool) []db.RongcloudNode {
	if len(disabled) == 0 {
		return nodes
	}
	out := make([]db.RongcloudNode, 0, len(nodes))
	for _, n := range nodes {
		if n.AiType.String == OpsAgentType && disabled[n.RongcloudUserID] {
			continue
		}
		out = append(out, n)
	}
	return out
}

// isMachineLevelOpsRC 判定一个 ops 账号是不是这台机器的「机器级」运维账号。
//
// 只认两种名字，且 machine key 必须精确匹配：
//   - "ops_<machineKey>"          新方案
//   - "rc_node_<machineKey>_ops"  旧方案
//
// 不能用 classifyOpsRCUser 的「去掉 _ops 是否命中同机 agent」来判：agent 被
// 注销/删除后它留下的 ops 行（如 antigravity_3300776275_ops）就不再命中任何
// agent，会被误当成机器级 —— 而那正是 token 已失效的僵尸账号，选中它设备就
// 连不上融云（2026-11-16 现场：新起 ops 子进程 60s 一次 31004 崩溃重启）。
func isMachineLevelOpsRC(rcUserID, machineID string) bool {
	key := machineIdentityKey(machineID)
	if key == "" {
		return false
	}
	return rcUserID == "ops_"+key || rcUserID == "rc_node_"+key+"_ops"
}

// pickOpsNode 在机器的 ops 节点里挑出运维入口（纯函数，便于单测）。
//
// perAgentEnabled 为真 → 旧行为：优先该 agent 专属的 "<agentRC>_ops"，没有
// 再回退机器级。默认（关闭）则相反：per-agent 运维账号已退役（见
// NodeService.perAgentOpsEnabled），存量行可能还在库里但**没有进程应答**，
// 指向它会让用户看到「运维助手离线」；机器级 ops 才是每机唯一在跑的那个。
//
// 机器级按名字精确匹配（isMachineLevelOpsRC），不按「是否被同机 agent 引用」
// 推断 —— 后者会把已注销 agent 留下的僵尸 ops 行当成机器级（见该函数注释）。
func pickOpsNode(nodes []db.RongcloudNode, machineID, agentRC string, perAgentEnabled bool) *db.RongcloudNode {
	wantPerAgentRC := perAgentOpsRCUserID(agentRC)
	var machineLevel, perAgent *db.RongcloudNode
	for _, n := range nodes {
		if n.MachineID != machineID || n.AiType.String != OpsAgentType {
			continue
		}
		if perAgentEnabled && n.RongcloudUserID == wantPerAgentRC {
			copied := n
			perAgent = &copied
			continue
		}
		if isMachineLevelOpsRC(n.RongcloudUserID, machineID) {
			copied := n
			machineLevel = &copied
		}
	}
	if perAgentEnabled {
		if perAgent != nil {
			return perAgent
		}
		return machineLevel
	}
	return machineLevel
}

func pgText(s string) pgtype.Text {
	return pgtype.Text{String: s, Valid: s != ""}
}

func (s *NodeService) enrollmentToken(bridgeSecret, serverURL, runtimeID string) string {
	message := fmt.Sprintf("quukk/server-enrollment/v1\x00%s\x00%s", serverURL, runtimeID)
	mac := hmac.New(sha256.New, []byte(bridgeSecret))
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *NodeService) VerifyEnrollmentToken(token, bridgeSecret, serverURL, runtimeID string) bool {
	expected := s.enrollmentToken(bridgeSecret, serverURL, runtimeID)
	return hmac.Equal([]byte(token), []byte(expected))
}

// rongcloudRCIdentityLimit is the provider's maximum length for a user id.
const rongcloudRCIdentityLimit = 64

// machineIdentityKey derives the stable key embedded in every rongcloud user id
// a machine owns: "<agent>_<key>" for its agent nodes and "rc_node_<key>" for
// the machine node itself.
//
// Rongcloud caps user ids at 64 chars, and CLI machine ids are numeric (10
// digits), so the new shape never overflows. Older rows carry
// "agentsbb-<uuid>" (51 chars) and legacy MAC addresses, and anything too
// long is shortened to a stable sha256 prefix.
func machineIdentityKey(machineID string) string {
	// Frozen at the value the original "rc_node_<machine>_<agent>" scheme used:
	// already-registered machines were hashed against it, so widening the budget
	// would derive a second key for the same machine and duplicate every node
	// under it. The new "<agent>_<key>" shape only needs
	// 64 - len("antigravity") - 1 = 52.
	reserve := 8 + 1 + 24
	budget := rongcloudRCIdentityLimit - reserve
	if budget < 8 {
		budget = 8
	}
	if len(machineID) <= budget {
		return machineID
	}
	sum := sha256.Sum256([]byte(machineID))
	return "m_" + hex.EncodeToString(sum[:12])
}

// OpsAgentType is the ai_type of the built-in maintenance agent that every
// agentsbb device binds (see packages/agentsbb-cli src/ops.ts). Its node
// exists only to power the ops (运维) feature, so it is hidden from the
// user-facing device list and friend list.
const OpsAgentType = "ops"

// isMachineNode reports whether n is the per-machine infrastructure node that
// Register creates for a device, as opposed to a bound agent node that
// ensureAgentNode creates as "<agent>_<machine key>". The machine node's
// rongcloud user id is the raw machine key behind the "rc_node_" prefix and
// carries no agent suffix, which is what distinguishes it from its children.
func isMachineNode(n db.RongcloudNode) bool {
	if n.MachineID == "" {
		return false
	}
	return n.RongcloudUserID == "rc_node_"+machineIdentityKey(n.MachineID)
}

// IsMachineNode 是 isMachineNode 的导出形式，给管理端复用。
//
// 管理端需要它来挑出「机器主节点」并从它的昵称里取机器名。判定必须与设备侧
// 完全同源：在 SQL 里重写一遍 `rc_node_ || machine_id` 会与 machineIdentityKey
// 的归一化（MAC 大小写、.local 后缀）漂移，结果就是部分机器永远没有名字。
func IsMachineNode(n db.RongcloudNode) bool { return isMachineNode(n) }

// MachineDisplayName 是 machineDisplayName 的导出形式，给管理端复用。
func MachineDisplayName(name, aiType string) string { return machineDisplayName(name, aiType) }

// isHiddenNode reports whether n must be excluded from the user-facing device
// list and friend list. Two kinds of nodes are internal plumbing: the
// per-machine infrastructure node and the built-in ops maintenance agent.
func isHiddenNode(n db.RongcloudNode) bool {
	return n.AiType.String == OpsAgentType || isMachineNode(n)
}

func (s *NodeService) Register(ctx context.Context, params NodeRegisterParams) (NodeRegisterResult, error) {
	if s.queries == nil {
		return NodeRegisterResult{}, errors.New("rongcloud: database not configured")
	}
	if s.client == nil {
		return NodeRegisterResult{}, errors.New("rongcloud: API client not configured")
	}
	// Resolve workspace attribution: explicit params take precedence, then a
	// pending pairing ticket. The rongcloud tables require a workspace and an
	// owner, so without either source Register fails fast instead of pushing
	// a NOT NULL violation down into the database.
	if !params.WorkspaceID.Valid {
		resolved, err := s.resolveWorkspaceAttribution(ctx, params.PairingTicket)
		if err != nil {
			return NodeRegisterResult{}, err
		}
		params.WorkspaceID = resolved.workspaceID
		if !params.OwnerUserID.Valid {
			params.OwnerUserID = resolved.ownerUserID
		}
	}
	rcUserID := fmt.Sprintf("rc_node_%s", machineIdentityKey(params.MacAddress))
	// 机器主节点同样要带默认头像：它虽然在好友列表里隐藏，但会话/群成员里仍会
	// 出现，空头像会让各端各自兜底出不同的图。
	// 单账号模式：不再在融云为每台机器注册独立账号（会占融云用户名额）；
	// 机器节点只保留本地行用于设备控制与归属，IM 连接一律复用用户账号。
	token := ""
	var err error
	if !s.unifiedAccount.Load() {
		token, err = s.client.getUserToken(ctx, rcUserID, params.Name, DefaultUserPortrait())
		if err != nil {
			return NodeRegisterResult{}, fmt.Errorf("rongcloud: getUserToken: %w", err)
		}
	}
	encToken := ""
	if s.box != nil && token != "" {
		sealed, err := s.box.Seal([]byte(token))
		if err != nil {
			return NodeRegisterResult{}, fmt.Errorf("rongcloud: encrypt token: %w", err)
		}
		encToken = base64.StdEncoding.EncodeToString(sealed)
	}
	// Register must be idempotent per machine: a repeat `agentsbb pair` on a
	// device that already registered would otherwise collide with the unique
	// rongcloud_user_id / node rows and fail with a 500. Reuse the existing
	// identity and just refresh its stored IM token.
	rcUser, err := s.queries.GetRongCloudUserByRongCloudID(ctx, rcUserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return NodeRegisterResult{}, fmt.Errorf("rongcloud: lookup user: %w", err)
	}
	if err == nil {
		if encToken != "" {
			_, _ = s.queries.UpdateRongCloudUserToken(ctx, db.UpdateRongCloudUserTokenParams{
				ID:             rcUser.ID,
				TokenEncrypted: pgText(encToken),
			})
		}
	} else {
		rcUser, err = s.queries.CreateRongCloudUser(ctx, db.CreateRongCloudUserParams{
			WorkspaceID:     params.WorkspaceID,
			RongcloudUserID: rcUserID,
			Name:            pgText(params.Name),
			PortraitUri:     pgText(DefaultUserPortrait()),
			TokenEncrypted:  pgText(encToken),
			IsAiNode:        true,
			NodeType:        "ai",
		})
		if err != nil {
			return NodeRegisterResult{}, fmt.Errorf("rongcloud: create user: %w", err)
		}
	}
	nodeID := fmt.Sprintf("node_%s", hex.EncodeToString(rcUser.ID.Bytes[:8]))
	// The device reports few (usually zero) capabilities; the discussion set the
	// runtime will actually ask this node for is derived from its ai_type. See
	// node_capabilities.go.
	capabilitiesJSON := nodeCapabilitiesJSON(params.Capabilities, params.AIType)
	node, err := s.queries.GetRongCloudNodeByRongCloudUserID(ctx, rcUserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return NodeRegisterResult{}, fmt.Errorf("rongcloud: lookup node: %w", err)
	}
	if err != nil {
		node, err = s.queries.CreateRongCloudNode(ctx, db.CreateRongCloudNodeParams{
			WorkspaceID:     params.WorkspaceID,
			OwnerUserID:     params.OwnerUserID,
			RongcloudUserID: rcUserID,
			NodeID:          nodeID,
			AiType:          pgText(params.AIType),
			Capabilities:    capabilitiesJSON,
			DeployStatus:    "offline",
			BindingVersion:  1,
			MachineID:       params.MacAddress,
		})
		if err != nil {
			return NodeRegisterResult{}, fmt.Errorf("rongcloud: create node: %w", err)
		}
	} else if refreshed := nodeCapabilitiesJSONFromStored(node.Capabilities, params.AIType); string(refreshed) != string(node.Capabilities) {
		// Register is idempotent per machine, so a device that registered before
		// the discussion capability set existed keeps its row. Repair it in place
		// on the next pair instead of leaving it without any capabilities.
		if updated, err := s.queries.UpdateRongCloudNodeCapabilities(ctx, db.UpdateRongCloudNodeCapabilitiesParams{
			ID:           node.ID,
			Capabilities: refreshed,
		}); err == nil {
			node = updated
		}
	}
	credID, credSecret, err := generateDeviceCredential()
	if err != nil {
		return NodeRegisterResult{}, fmt.Errorf("rongcloud: generate device credential: %w", err)
	}
	encSecret := ""
	if s.box != nil {
		sealed, err := s.box.Seal([]byte(credSecret))
		if err == nil {
			encSecret = base64.StdEncoding.EncodeToString(sealed)
		}
	}
	_, _ = s.queries.CreateRongCloudDevice(ctx, db.CreateRongCloudDeviceParams{
		WorkspaceID:               params.WorkspaceID,
		OwnerUserID:               params.OwnerUserID,
		NodeID:                    node.ID,
		DeviceName:                params.Name,
		DeviceType:                pgText(params.AIType),
		CredentialID:              pgText(credID),
		CredentialSecretEncrypted: pgText(encSecret),
		Status:                    "active",
	})
	// When registration is attributed to a pairing ticket, record the newly
	// created node as the session's candidate so a later claim can mint the
	// device credential. Best-effort: a missing or already-claimed session
	// must not fail the registration itself.
	if params.PairingTicket != "" {
		if candidates, err := json.Marshal([]pgtype.UUID{node.ID}); err == nil {
			_, _ = s.queries.BackfillRongCloudPairingSessionCandidates(ctx, db.BackfillRongCloudPairingSessionCandidatesParams{
				Ticket:           params.PairingTicket,
				CandidateNodeIds: candidates,
			})
		}
		// Report the agents the device discovered so the web dialog can list
		// them for check-box binding. Best-effort, same as the backfill.
		reported := params.Agents
		if reported == nil {
			reported = []string{}
		}
		if agentsJSON, err := json.Marshal(reported); err == nil {
			_, _ = s.queries.UpdateRongCloudPairingSessionReportedAgents(ctx, db.UpdateRongCloudPairingSessionReportedAgentsParams{
				Ticket:         params.PairingTicket,
				ReportedAgents: agentsJSON,
			})
		}
	}
	return NodeRegisterResult{
		NodeID:                 nodeID,
		Token:                  token,
		Capabilities:           MergeNodeCapabilities(params.Capabilities, params.AIType),
		DeviceCredentialTicket: credID,
		BindingVersion:         int(node.BindingVersion),
	}, nil
}

// ErrWorkspaceAttributionRequired is returned by Register when neither an
// explicit workspace nor a usable pairing ticket was supplied. The rongcloud
// tables have no nullable workspace, so an unattributed node cannot be stored.
var ErrWorkspaceAttributionRequired = errors.New("rongcloud: workspace attribution required")

// ErrInvalidPairingTicket is returned by Register when the pairing ticket does
// not exist, is no longer pending, or has expired. Registering with a bad
// ticket must fail loudly, not silently drop the attribution.
var ErrInvalidPairingTicket = errors.New("rongcloud: invalid or expired pairing ticket")

// ErrRongCloudClientUnavailable is returned when a caller asks for a remote
// rongcloud operation but the API client was never wired in (integration
// disabled). Callers use it to distinguish "nothing to do remotely" from an
// actual rongcloud failure that must abort the flow.
var ErrRongCloudClientUnavailable = errors.New("rongcloud: API client not configured")

type workspaceAttribution struct {
	workspaceID pgtype.UUID
	ownerUserID pgtype.UUID
}

// resolveWorkspaceAttribution fills the workspace (and a default owner) from a
// pending, unexpired pairing ticket. An empty ticket yields
// ErrWorkspaceAttributionRequired; an unknown, non-pending, or expired one
// yields ErrInvalidPairingTicket. Any other lookup failure is a database
// fault, not a verdict on the ticket: it is logged and returned as a distinct
// error so the handler maps it to 500 instead of a wrong 400. The owner
// defaults to the workspace's first manager (owner role first) because the
// pairing session carries no owner of its own; an explicit params.OwnerUserID
// still wins.
func (s *NodeService) resolveWorkspaceAttribution(ctx context.Context, ticket string) (workspaceAttribution, error) {
	if ticket == "" {
		return workspaceAttribution{}, ErrWorkspaceAttributionRequired
	}
	session, err := s.queries.GetRongCloudPairingSessionByTicket(ctx, ticket)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return workspaceAttribution{}, ErrInvalidPairingTicket
		}
		s.logger.Error("rongcloud: pairing ticket lookup failed", "error", err)
		return workspaceAttribution{}, fmt.Errorf("rongcloud: get pairing session: %w", err)
	}
	if session.Status != "pending" || !session.ExpiresAt.Time.After(time.Now()) {
		return workspaceAttribution{}, ErrInvalidPairingTicket
	}
	managers, err := s.queries.ListWorkspaceManagerUserIDs(ctx, session.WorkspaceID)
	if err != nil {
		s.logger.Error("rongcloud: workspace manager lookup failed", "workspace_id", session.WorkspaceID, "error", err)
		return workspaceAttribution{}, fmt.Errorf("rongcloud: resolve workspace owner: %w", err)
	}
	if len(managers) == 0 {
		// rongcloud_node.owner_user_id is NOT NULL; a zero UUID would only
		// resurface as an opaque insert failure further down.
		return workspaceAttribution{}, fmt.Errorf("rongcloud: workspace %s has no manager to own the node", session.WorkspaceID)
	}
	return workspaceAttribution{workspaceID: session.WorkspaceID, ownerUserID: managers[0]}, nil
}

func (s *NodeService) RefreshToken(ctx context.Context, nodeID string) (string, error) {
	if s.queries == nil || s.client == nil {
		return "", errors.New("rongcloud: service not configured")
	}
	node, err := s.queries.GetRongCloudNodeByNodeID(ctx, nodeID)
	if err != nil {
		return "", fmt.Errorf("rongcloud: get node: %w", err)
	}
	rcUser, err := s.queries.GetRongCloudUserByRongCloudID(ctx, node.RongcloudUserID)
	if err != nil {
		return "", fmt.Errorf("rongcloud: get user: %w", err)
	}
	// getUserToken 在融云侧用户不存在时会建号：传空 name/portrait 就会落下
	// 一个无名无头像的账号。用库内的权威资料，头像再按节点 ai_type 兜一层默认图
	// （agent 各自品牌图 / 运维机器人图 / 统一默认图）。
	name := rcUser.Name.String
	if node.AiType.String == OpsAgentType {
		if trimmed := strings.TrimSpace(name); trimmed == "" || trimmed == OpsAgentType {
			name = OpsNodeDisplayName(node.RongcloudUserID)
		}
	}
	portrait := strings.TrimSpace(rcUser.PortraitUri.String)
	if isReplaceableNodePortrait(portrait) {
		portrait = DefaultAgentNodePortrait(node.AiType.String)
	}
	token, err := s.client.getUserToken(ctx, node.RongcloudUserID, name, portrait)
	if err != nil {
		return "", fmt.Errorf("rongcloud: refresh token: %w", err)
	}
	encToken := ""
	if s.box != nil {
		sealed, err := s.box.Seal([]byte(token))
		if err == nil {
			encToken = base64.StdEncoding.EncodeToString(sealed)
		}
	}
	_, _ = s.queries.UpdateRongCloudUserToken(ctx, db.UpdateRongCloudUserTokenParams{
		ID:             rcUser.ID,
		TokenEncrypted: pgText(encToken),
	})
	return token, nil
}

func generateDeviceCredential() (string, string, error) {
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return "", "", err
	}
	credID := "dc_" + hex.EncodeToString(idBytes)
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return "", "", err
	}
	secret := base64.URLEncoding.EncodeToString(secretBytes)
	return credID, secret, nil
}

func (s *NodeService) EnrollDeviceCredential(ctx context.Context, nodeID string) (string, string, error) {
	if s.queries == nil {
		return "", "", errors.New("rongcloud: database not configured")
	}
	node, err := s.queries.GetRongCloudNodeByNodeID(ctx, nodeID)
	if err != nil {
		return "", "", fmt.Errorf("rongcloud: get node for enroll: %w", err)
	}
	credID, secret, err := generateDeviceCredential()
	if err != nil {
		return "", "", err
	}
	encSecret := ""
	if s.box != nil {
		sealed, err := s.box.Seal([]byte(secret))
		if err == nil {
			encSecret = base64.StdEncoding.EncodeToString(sealed)
		}
	}
	_, err = s.queries.CreateRongCloudDevice(ctx, db.CreateRongCloudDeviceParams{
		WorkspaceID:               node.WorkspaceID,
		OwnerUserID:               node.OwnerUserID,
		NodeID:                    node.ID,
		DeviceName:                node.NodeID,
		DeviceType:                node.AiType,
		CredentialID:              pgText(credID),
		CredentialSecretEncrypted: pgText(encSecret),
		Status:                    "active",
	})
	if err != nil {
		return "", "", fmt.Errorf("rongcloud: create device: %w", err)
	}
	return credID, secret, nil
}

// LegacyNodeRecords returns the nodes the given claw user owns, mapped to the
// legacy NodeRecord shape consumed by the old web client's device list.
// Ownership truth is the RongCloud friend edge (same as NodeClaimants inverts):
// the claw user_id doubles as its rc account id (the login flow issues the rc
// token with user_id as the rc id), so FriendIDs(user_id) lists exactly the
// bound agent nodes. Every returned record carries binding_role=owner — the
// legacy web/mini-program device lists gate discussion participation on
// binding_role === 'owner', and a missing field used to blank the
// eligible-device set ("当前没有可参与讨论的设备"). An empty userID falls back
// to the old workspace-wide listing without filtering for internal callers.
func (s *NodeService) LegacyNodeRecords(ctx context.Context, userID string) ([]map[string]interface{}, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: no queries")
	}
	var ownedRC map[string]bool
	if userID != "" {
		ownedRC = make(map[string]bool)
		if s.client != nil {
			friends, ferr := s.client.FriendIDs(ctx, userID)
			if ferr == nil {
				for _, friend := range friends {
					ownedRC[friend] = true
				}
			} else if !s.unifiedAccount.Load() {
				return nil, ferr
			}
		} else if !s.unifiedAccount.Load() {
			return nil, errors.New("rongcloud: API client not configured")
		}
	}
	insts, err := s.queries.ListActiveChannelInstallations(ctx, string(TypeRongCloud))
	if err != nil {
		return nil, err
	}
	if len(insts) == 0 {
		return nil, errors.New("no active rongcloud channel installation found")
	}
	nodes, err := s.queries.ListRongCloudNodesByWorkspace(ctx, insts[0].WorkspaceID)
	if err != nil {
		return nil, err
	}
	// 单账号后没有融云好友边：把 claimed_by_user_id 投影命中的节点也并入
	// 归属集（旧模式两者取并集，兼容投影已写但好友边暂不可用的过渡期）。
	if ownedRC != nil {
		uid := strings.TrimSpace(userID)
		for _, n := range nodes {
			if n.ClaimedByUserID.Valid && strings.TrimSpace(n.ClaimedByUserID.String) == uid {
				ownedRC[n.RongcloudUserID] = true
			}
		}
	}
	// The ops (运维) node for each machine powers the maintenance feature but
	// must not surface as its own device row. Index it by machine so the
	// visible agent nodes can advertise the capability via om_rongcloud_id.
	// per-agent ops 节点单独建索引：om_rongcloud_id 始终指向机器级 ops
	// （旧前端/旧 CLI 的兼容入口），ops_rongcloud_id 才是该 agent 专属的
	// 运维会话对端。判定依赖 agent 融云 id 集合（见 classifyOpsRCUser：
	// 旧方案机器级 ops 的 rc 同样以 "_ops" 结尾，单看后缀必误判）。
	agentRCs := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if !isHiddenNode(n) {
			agentRCs[n.RongcloudUserID] = true
		}
	}
	opsByMachine := make(map[string]string)
	opsByAgentRC := make(map[string]string)
	// The machine's own infrastructure node is hidden too, but its nickname is
	// the only human-readable label for the box ("小久", "SHGuoZiWei-10.1.1.225").
	// Agent nodes are named after their agent and the machine key the web
	// derives from the RongCloud id is an opaque hash, so without this a machine
	// running three agents shows three indistinguishable rows — the exact
	// "which one is which" the device list is supposed to answer.
	machineNameByMachine := make(map[string]string)
	for _, n := range nodes {
		if n.AiType.String == OpsAgentType && n.MachineID != "" {
			if owner, perAgent := classifyOpsRCUser(n.RongcloudUserID, agentRCs); perAgent {
				opsByAgentRC[owner] = n.RongcloudUserID
			} else {
				opsByMachine[n.MachineID] = n.RongcloudUserID
			}
		}
		if !isMachineNode(n) {
			continue
		}
		u, err := s.queries.GetRongCloudUserByRongCloudID(ctx, n.RongcloudUserID)
		if err != nil || !u.Name.Valid {
			continue
		}
		if label := machineDisplayName(u.Name.String, n.AiType.String); label != "" {
			machineNameByMachine[n.MachineID] = label
		}
	}
	records := make([]map[string]interface{}, 0, len(nodes))
	for _, n := range nodes {
		// Only bound agent nodes are user-facing; the per-machine
		// infrastructure node and the ops maintenance agent stay internal.
		if isHiddenNode(n) {
			continue
		}
		// When the caller is a claw user, only their friend-edge-owned nodes
		// surface — the HTTP list is per-user, not workspace-wide. Internal
		// callers (userID == "") keep the workspace-wide view.
		if ownedRC != nil && !ownedRC[n.RongcloudUserID] {
			continue
		}
		aiType := n.AiType.String
		online := "offline"
		if s.IsOnline(n.ID) {
			online = "online"
		}
		record := map[string]interface{}{
			"node_id":         n.NodeID,
			"node_type":       aiType,
			"agent":           aiType,
			"machine_id":      n.MachineID,
			"name":            aiType,
			"rongcloud_id":    n.RongcloudUserID,
			"binding_role":    "owner",
			"deploy_status":   online,
			"realtime_status": online,
			"status":          "active",
			"created_at":      n.CreatedAt.Time,
			"updated_at":      n.UpdatedAt.Time,
		}
		if route := s.DeliveryRouteForNode(ctx, n); route.Enabled {
			record["unified_account"] = true
			record["im_target_id"] = route.TransportTargetID
		}
		// 讨论组的「显示侧」：这台 agent 能不能被我拉进讨论组。
		//
		// 归属按融云好友边算，好友边里既有我自己的 agent，也有别人分享过来的 ——
		// 后者能不能进讨论组，取决于**它主人的** allow_discussion，而我通过
		// `/api/claw/nodes/{id}/permissions` 查不到（非主人一律 403）。不下发这个
		// 标记，前端就只能把它列进候选，用户选完再被服务端闸门剔掉，最终看到的是
		// 「角色推荐失败：没有可用于讨论的在线设备」（候选池被权限过滤成空集），
		// 既没指向权限也没指向设备，是纯粹的死胡同。
		//
		// 判据见 discussionJoinBlockedFlag（discussion_join_gate.go）：显示侧、
		// 候选池、confirm 三处共用 nodeDiscussionJoinAllowed，不另写等价 if。
		if discussionJoinBlockedFlag(n, userID) {
			record["discussionJoinBlocked"] = true
		}
		// Expose the machine's ops node to the client so the device detail
		// can still offer the 运维 entry point without listing the ops node.
		if opsRC, ok := opsByMachine[n.MachineID]; ok && opsRC != "" {
			record["om_rongcloud_id"] = opsRC
			record["has_om_capability"] = true
		}
		// per-agent 运维节点存在时下发专属对端：新前端优先用它开运维会话，
		// 每个智能体的运维聊天记录在融云侧就是两条独立私聊。
		// per-agent 运维已退役（2026-11，默认关闭，见 perAgentOpsEnabled）：存量行
		// 没有进程应答，下发会让孩子端运维会话连到孤儿账号永不回复，见
		// perAgentOpsRecordFor 的注释。
		if opsRC, ok := perAgentOpsRecordFor(n.RongcloudUserID, opsByAgentRC, s.perAgentOpsEnabled.Load()); ok {
			record["ops_rongcloud_id"] = opsRC
			record["has_om_capability"] = true
		}
		// The box this agent runs on. Sibling agent nodes of one machine all
		// carry the same value, which is what lets the list tell "three agents
		// on 小久" apart from "three different machines".
		if label, ok := machineNameByMachine[n.MachineID]; ok && label != "" {
			record["machine_name"] = label
		}
		if len(n.Capabilities) > 0 {
			record["capabilities"] = json.RawMessage(n.Capabilities)
		}
		// name 之外再下发 portraitUri（缺陷 D-004）：设备管理（Home.tsx 的
		// avatarImg: node.portraitUri）与通讯录名片（contacts.ts 的
		// nodePortrait 优先链）都按 node.portraitUri 读头像。此前 record 没有
		// 这个字段，这两处只能退到 IM SDK 的资料缓存 —— 节点头像更新后
		// （ClawUpdateNode 只写 rongcloud_user + 推融云），它们会长期停留在
		// 旧默认图，而单聊列表读会话资料已是新图，三个入口各不相同。融云侧
		// user 资料是唯一已同步的真相，随 name 一起下发。
		if u, err := s.queries.GetRongCloudUserByRongCloudID(ctx, n.RongcloudUserID); err == nil {
			if u.Name.Valid && u.Name.String != "" {
				record["name"] = u.Name.String
				record["nickname"] = u.Name.String
			}
			if portrait := strings.TrimSpace(u.PortraitUri.String); portrait != "" {
				record["portraitUri"] = portrait
			}
		}
		records = append(records, record)
	}
	return records, nil
}

// GetUserByID 按 rongcloud_user.id（UUID）直查用户行。
func (s *NodeService) GetUserByID(ctx context.Context, id pgtype.UUID) (db.RongcloudUser, error) {
	return s.queries.GetRongCloudUserByID(ctx, id)
}

// GetUserByRongCloudID 按融云用户 ID（rc_user_id 字符串）查用户行。
func (s *NodeService) GetUserByRongCloudID(ctx context.Context, rcUserID string) (db.RongcloudUser, error) {
	return s.queries.GetRongCloudUserByRongCloudID(ctx, rcUserID)
}

// UpdateUserProfile 更新节点关联融云用户的昵称与头像（空串保旧由调用方处理），
// 并同步推送融云侧用户信息（/user/refresh.json）。融云好友列表渲染的是
// 融云侧的昵称，而 getToken 不会更新已存在用户的信息——若只写本地库，
// 好友列表会一直显示旧昵称（或裸的用户 id）。
//
// 头像兜底：UpdateRongCloudUserProfile（rongcloud.sql:31）的 SET 没有 COALESCE，
// 传空串就把本地镜像清空，所以这里先取库内现值，仍为空才落统一默认图 ——
// 绝不允许把空 portrait_uri 写进 rongcloud_user。
func (s *NodeService) UpdateUserProfile(ctx context.Context, id pgtype.UUID, name, portrait string) error {
	portrait = strings.TrimSpace(portrait)
	if portrait == "" {
		if current, err := s.queries.GetRongCloudUserByID(ctx, id); err == nil {
			portrait = strings.TrimSpace(current.PortraitUri.String)
		}
		portrait = DefaultPortraitIfEmpty(portrait)
	}
	user, err := s.queries.UpdateRongCloudUserProfile(ctx, db.UpdateRongCloudUserProfileParams{
		ID:          id,
		Name:        pgText(name),
		PortraitUri: pgText(portrait),
	})
	if err != nil {
		return err
	}
	if s.client != nil && user.RongcloudUserID != "" {
		if _, err := s.client.refreshUser(ctx, user.RongcloudUserID, name, portrait); err != nil {
			return fmt.Errorf("rongcloud: refresh user info: %w", err)
		}
	}
	return nil
}

// ListUserFriends returns a claw/IM user's RongCloud friend list mapped to the
// legacy UserInfo shape the web client's contact list expects. This backs the
// HTTP /api/user/friends fallback the frontend calls alongside the IM SDK.
//
// `ownerId` / `ownerName` 只对**节点**（agent）好友出现：联系人列表把人与
// agent 混在一起平铺，用户看不出「这几个智能体是东风的」。归属的真相是融云
// 好友边（owner → node 的单向边），本地投影是 rongcloud_node.claimed_by_user_id
// （migrations/600）。这里一次 SELECT 批量读投影，**绝不能对每个 agent 好友各
// 反查一次**（那是 O(N) 次 /friend/get.json）。投影缺失（老数据尚未自愈）时
// 干脆不带这两个键：前端会退回「不分组」，而不是把 agent 硬塞到某个真人下面。
//
// `groupJoinBlocked` 只在「这个 agent 的主人不是我、且主人关掉了群聊权限」时为
// true —— 也就是把它拉进群必然会被加入侧闸门逐人拒绝的那些人。前端拿它把候选
// 名单里的人直接剔掉（用户的要求：不显示、也不提示）。
//
// 为什么判定放在服务端：GET /api/claw/nodes/{id}/permissions 对非主人一律 403
// （behaviorPrompt 刻意不公开），前端根本没有查别人权限的通道。判定所依据的
// 两个事实（claimed_by_user_id、allow_group）本来就在这一条 SELECT 里，顺手
// 算完不会多一次 I/O。
//
// 为什么复用 decideAgentJoin 而不是就地写一份等价 if：加入侧的判据（尤其是
// 「主人豁免」「未认领放行」这两条）必须与显示侧逐字一致，两份实现迟早分叉，
// 分叉的表现就是「列表里有它、点确认却被拒」这种无法解释的组合。
func (s *NodeService) ListUserFriends(ctx context.Context, rongCloudUserID string) ([]map[string]interface{}, error) {
	if s.client == nil {
		return nil, errors.New("rongcloud: API client not configured")
	}
	friends, err := s.client.getFriends(ctx, rongCloudUserID)
	if err != nil {
		if !s.unifiedAccount.Load() {
			return nil, err
		}
		// 单账号模式不再依赖融云好友边；好友接口失败时仍可从归属投影列出
		// 自己名下的 agent。
		friends = nil
	}
	ids := make([]string, 0, len(friends))
	for _, f := range friends {
		if id := strings.TrimSpace(f.UserID); id != "" {
			ids = append(ids, id)
		}
	}
	owners := s.friendOwnerProjection(ctx, ids)
	// 哪些好友「连拉都拉不进群」：显示侧据此把它们从候选名单里剔掉。
	//
	// owners 是投影结果，拿不到时是空 map（无 DBTX / 查询失败，见
	// friendOwnerProjection 的降级分支），groupJoinBlockedIDs 于是返回空集 =
	// 「一个都不标记」= 不过滤。显示侧 fail-open 是可以接受的：真实加入由加入侧
	// 闸门 fail-closed 兜底，表现为加入时被逐人点名拒绝（带 reason），并不比现在
	// 更差。反过来若因为「权限读不到」就把整个好友列表回 5xx，用户连正常好友都
	// 看不到 —— 拿次要信息的重要性去否决主功能，是最糟的取舍。
	blocked := groupJoinBlockedIDs(ids, owners, rongCloudUserID)
	list := make([]map[string]interface{}, 0, len(friends))
	for _, f := range friends {
		nickname := f.Name
		if nickname == "" {
			nickname = f.UserID
		}
		record := map[string]interface{}{
			"userId":      f.UserID,
			"username":    f.UserID,
			"nickname":    nickname,
			"portraitUri": f.PortraitURI,
		}
		// 自己认领自己的情况（owner == 好友本人）没有分组意义，只是噪声。
		if owner, ok := owners[f.UserID]; ok && owner.id != "" && owner.id != f.UserID {
			record["ownerId"] = owner.id
			if owner.name != "" {
				record["ownerName"] = owner.name
			}
		}
		// 前端按「有且为 true」判断，所以只在被拦时才打这个键 —— 给每个好友都
		// 带上 false 会让回包变大，也容易让前端把「缺键」和「false」当成两种语义。
		if blocked[f.UserID] {
			record["groupJoinBlocked"] = true
		}
		// Unified-account route metadata: lets contacts route a virtual agent
		// conversation to its owner's shared RongCloud account.
		if s.queries != nil {
			if node, err := s.queries.GetRongCloudNodeByRongCloudUserID(ctx, f.UserID); err == nil {
				record["machineId"] = node.MachineID
				record["agent"] = node.AiType.String
				if route := s.DeliveryRouteForNode(ctx, node); route.Enabled {
					record["unifiedAccount"] = true
					record["imTargetId"] = route.TransportTargetID
					if _, ok := record["ownerId"]; !ok && route.TransportTargetID != "" {
						record["ownerId"] = route.TransportTargetID
					}
				}
			}
		}
		list = append(list, record)
	}
	// 单账号模式：自有 agent 不再作为融云好友存在，直接把 claimed_by_user_id
	// 投影到当前账号下的 agent 节点补进好友列表，供通讯录「我的智能体」分组。
	if s.unifiedAccount.Load() {
		if dbtx := s.claimStore(); dbtx != nil {
			seen := make(map[string]bool, len(list))
			for _, rec := range list {
				if id, _ := rec["userId"].(string); id != "" {
					seen[id] = true
				}
			}
			ownerName := ""
			_ = dbtx.QueryRow(ctx,
				`SELECT COALESCE(NULLIF(nickname,''), NULLIF(username,''), '') FROM claw_im_users WHERE user_id = $1`,
				rongCloudUserID).Scan(&ownerName)
			rows, qErr := dbtx.Query(ctx, `
				SELECT n.rongcloud_user_id, COALESCE(u.name,''), COALESCE(u.portrait_uri,''),
				       COALESCE(n.ai_type,''), COALESCE(n.machine_id,''), COALESCE(n.node_id,'')
				  FROM rongcloud_node n
				  LEFT JOIN rongcloud_user u ON u.rongcloud_user_id = n.rongcloud_user_id
				 WHERE n.claimed_by_user_id = $1
				 ORDER BY n.created_at ASC`, rongCloudUserID)
			if qErr == nil {
				for rows.Next() {
					var rcID, name, portrait, aiType, machineID, nodeID string
					if err := rows.Scan(&rcID, &name, &portrait, &aiType, &machineID, &nodeID); err != nil {
						continue
					}
					if rcID == "" || seen[rcID] || aiType == OpsAgentType {
						continue
					}
					if machineID != "" && rcID == "rc_node_"+machineIdentityKey(machineID) {
						continue // machine infrastructure node stays hidden
					}
					seen[rcID] = true
					if name == "" {
						name = rcID
					}
					record := map[string]interface{}{
						"userId":         rcID,
						"username":       rcID,
						"nickname":       name,
						"portraitUri":    portrait,
						"ownerId":        rongCloudUserID,
						"nodeId":         nodeID,
						"machineId":      machineID,
						"agent":          aiType,
						"imTargetId":     rongCloudUserID,
						"unifiedAccount": true,
					}
					if ownerName != "" {
						record["ownerName"] = ownerName
					}
					list = append(list, record)
				}
				rows.Close()
			}
			// 其他人分享给我的智能体：审批通过后不再建「请求方↔节点虚拟账号」
			// 融云好友边（新节点在融云侧没有独立账号），关系真相留在
			// im_friend_request，列表在这里补出可路由的虚拟会话条目。
			sharedRows, sharedErr := dbtx.Query(ctx, `
				SELECT n.rongcloud_user_id, COALESCE(u.name,''), COALESCE(u.portrait_uri,''),
				       COALESCE(n.ai_type,''), COALESCE(n.machine_id,''), COALESCE(n.node_id,''),
				       r.to_user_id,
				       COALESCE(NULLIF(o.nickname,''), NULLIF(o.username,''), r.to_user_id)
				  FROM im_friend_request r
				  JOIN rongcloud_node n ON n.rongcloud_user_id = r.device_node_id
				  LEFT JOIN rongcloud_user u ON u.rongcloud_user_id = n.rongcloud_user_id
				  LEFT JOIN claw_im_users o ON o.user_id = r.to_user_id
				 WHERE r.from_user_id = $1 AND r.status = 1
				   AND n.claimed_by_user_id = r.to_user_id
				 ORDER BY r.decided_at ASC`, rongCloudUserID)
			if sharedErr == nil {
				defer sharedRows.Close()
				for sharedRows.Next() {
					var rcID, name, portrait, aiType, machineID, nodeID, ownerID, sharedOwnerName string
					if err := sharedRows.Scan(&rcID, &name, &portrait, &aiType, &machineID, &nodeID, &ownerID, &sharedOwnerName); err != nil {
						continue
					}
					if rcID == "" || seen[rcID] || aiType == OpsAgentType {
						continue
					}
					if machineID != "" && rcID == "rc_node_"+machineIdentityKey(machineID) {
						continue
					}
					seen[rcID] = true
					if name == "" {
						name = rcID
					}
					record := map[string]interface{}{
						"userId":         rcID,
						"username":       rcID,
						"nickname":       name,
						"portraitUri":    portrait,
						"ownerId":        ownerID,
						"ownerName":      sharedOwnerName,
						"nodeId":         nodeID,
						"machineId":      machineID,
						"agent":          aiType,
						"imTargetId":     ownerID,
						"unifiedAccount": true,
					}
					list = append(list, record)
				}
			}
		}
	}
	return list, nil
}

// groupJoinBlockedIDs 把「好友候选 + 节点归属/权限投影 + 当前登录账号」翻成
// 「不该出现在候选名单里的 id 集合」。
//
// 抽成纯函数是为了可测：ListUserFriends 本身要真融云 + 真 DBTX 才能跑，而真正
// 值得钉住的是这条映射（谁的 agent 在什么开关下该消失），不是 I/O。
//
// 判定**完全**交给加入侧的 decideAgentJoin —— 这里只做两件它不做的事：
//  1. 把投影（只有已认领的行）翻成 perms；未认领的不进 map，于是被它当成
//     真人放行，正好等于加入侧「未认领放行」的口径。
//  2. 把 (allowed, rejected) 的两拨拆成「要不要标记」的集合。
//
// viewerRCID 是当前登录账号的融云 id（= claw_im_users.user_id）。空串时直接返回
// 空集：这时 decideAgentJoin 会按「拿不到发起人」不做主人豁免，照常按开关判，
// 于是我会亲眼看到自己名下、自己关了群聊开关的 agent 从候选名单里消失，而它们
// 其实是我有权拉的。加入侧对空 inviterID 取 fail-closed 是对的（宁可拒一次），
// 显示侧不该跟着 fail-closed：藏东西的代价是「我明明有却找不到」，且没有任何
// 提示可循。生产路径上 RongCloudUserID 来自认证，不会为空，这里是防御性分支。
func groupJoinBlockedIDs(friendIDs []string, owners map[string]friendOwner, viewerRCID string) map[string]bool {
	if len(friendIDs) == 0 || len(owners) == 0 {
		return nil
	}
	if strings.TrimSpace(viewerRCID) == "" {
		return nil
	}
	perms := make(map[string]agentJoinPermission, len(owners))
	for id, owner := range owners {
		claimedBy := strings.TrimSpace(owner.id)
		if claimedBy == "" {
			// 未认领：投影本身已经过滤掉了，这里再挡一次是为了防止将来有人放宽
			// 那条 SQL 的 WHERE 时，把一个「claimedBy 空」的条目塞进 perms 里 ——
			// decideAgentJoin 会把 claimedBy 空的条目也当放行，结果一样，但语义
			// 上「进了 perms 就代表它是被认领的 agent」这条不变式会先破掉。
			continue
		}
		perms[id] = agentJoinPermission{claimedBy: claimedBy, allowGroup: owner.allowGroup}
	}
	if len(perms) == 0 {
		return nil
	}
	_, rejected := decideAgentJoin(friendIDs, perms, viewerRCID)
	if len(rejected) == 0 {
		return nil
	}
	blocked := make(map[string]bool, len(rejected))
	for _, r := range rejected {
		blocked[r.UserID] = true
	}
	return blocked
}

// friendOwner is the claimant of one node: 认领者的融云 id + 展示名，
// 外加主人给的群聊开关（allow_group，migrations/607）。
type friendOwner struct {
	id   string
	name string
	// allowGroup 是 rongcloud_node.allow_group：主人是否允许这个 agent 进别人的
	// 群聊。列是 BOOLEAN NOT NULL DEFAULT false，所以零值 false 就意味着「关」，
	// 不需要额外的 Valid 判断。
	allowGroup bool
}

// friendOwnerProjection batch-reads rongcloud_node.claimed_by_user_id for the
// given node ids, plus the claimant's display name for the group header the
// contact list draws when that owner is not itself a contact, plus the
// claimant's 群聊开关 (allow_group) for the join-candidate filter.
//
// 读投影而不是反查好友边：反查是每个 C 端账号一次 /friend/get.json，放在
// 「打开通讯录」这条最高频的路径上会把页面拖死。投影未命中就当作「不知道」，
// 前端退化为不分组 —— 归属不会答错，只是暂时不展示分组。
func (s *NodeService) friendOwnerProjection(ctx context.Context, nodeRCIDs []string) map[string]friendOwner {
	out := make(map[string]friendOwner, len(nodeRCIDs))
	if len(nodeRCIDs) == 0 {
		return out
	}
	dbtx := s.claimStore()
	if dbtx == nil {
		// 没注入 DBTX（单测 / 未接线的实例）：静默跳过，好友列表照常可用。
		return out
	}
	rows, err := dbtx.Query(ctx, `
		SELECT n.rongcloud_user_id,
		       n.claimed_by_user_id,
		       n.allow_group,
		       COALESCE(NULLIF(u.nickname, ''), NULLIF(u.username, ''), '') AS owner_name
		FROM rongcloud_node n
		LEFT JOIN claw_im_users u ON u.user_id = n.claimed_by_user_id
		WHERE n.rongcloud_user_id = ANY($1)
		  AND n.claimed_by_user_id IS NOT NULL
		  AND n.claimed_by_user_id <> ''`, nodeRCIDs)
	if err != nil {
		s.log().Debug("rongcloud: read friend owners failed", "error", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var nodeRC, ownerRC, ownerName string
		var allowGroup bool
		if err := rows.Scan(&nodeRC, &ownerRC, &allowGroup, &ownerName); err != nil {
			s.log().Debug("rongcloud: scan friend owner failed", "error", err)
			return out
		}
		if nodeRC == "" || ownerRC == "" {
			continue
		}
		out[nodeRC] = friendOwner{id: ownerRC, name: ownerName, allowGroup: allowGroup}
	}
	if err := rows.Err(); err != nil {
		s.log().Debug("rongcloud: iterate friend owners failed", "error", err)
	}
	return out
}

// BackfillFriendsOptions tunes BackfillAgentFriends.
type BackfillFriendsOptions struct {
	// IncludeOps also friends the internal ops (运维) node. Off by default:
	// the ops node is hidden from the user-facing friend list by design and
	// stays reachable through the device-detail maintenance entry instead.
	IncludeOps bool
	// Bidirectional also writes the reverse edge (agent -> owner). RongCloud
	// friend relations are one-way, so this mirrors the legacy device-claim
	// flow, which added both directions.
	Bidirectional bool
	// DryRun reports what would happen without calling RongCloud.
	DryRun bool
	// OnlyRCUserIDs 是可选的白名单：非空时存量补齐只处理 rongcloud_user_id 精确
	// 命中这些值的行。CLI 的 -user 走它，否则一次「只补某个用户」会顺手刷全部
	// workspace 的 rongcloud_user —— 那既是越权写也是不可控的融云调用量。
	OnlyRCUserIDs []string
	// AgentPortraits 把「融云 id 能解析出 agent 类型」的行刷成该类型的品牌头像
	// （`<base>/<kind>-256.png`，见 agent_portrait.go），用于存量 agent 一次性
	// 换图。与统一默认图那套语义互斥：开着它时机器主节点 / ops / 真人镜像行
	// 一律 skipped，不会被顺手重刷。用户自选的头像两种模式都不会覆盖。
	AgentPortraits bool
	// RegisterMissing 让品牌头像这一路顺手补建融云侧缺失的账号：命中 1002
	// （userId 不存在）时改走 /user/getToken.json —— 它带 name/portraitUri 创建
	// 用户，一次调用就把账号和头像一起落下，不需要再补一次 refresh。
	//
	// 默认关闭。这是往融云写「身份」而不是改一个字段：库里可能存在早就不在
	// 线的机器留下的残行，未经确认就把它们注册成真实 IM 账号，等于凭空造出
	// 一批能收发消息的账号。要补的时候显式开。
	RegisterMissing bool
}

// BackfillFriendOutcome records one owner->agent friend attempt.
type BackfillFriendOutcome struct {
	Owner  string `json:"owner"`
	Agent  string `json:"agent"`
	NodeRC string `json:"node_rc"`
	// Status is one of: planned (dry run), added, already, failed.
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// BackfillAgentFriends ensures every visible agent node of workspaceID is a
// friend of each owner rongcloud user id. It repairs bindings created before
// BindAgents wrote the friend edge: the web client's contact list reads the
// RongCloud friend list, so those devices never appeared there. Writes are
// idempotent — RongCloud answers 25460 for an existing edge, reported as
// "already". Machine infrastructure nodes and (unless IncludeOps) the ops node
// are skipped, matching the device-list visibility rules.
func (s *NodeService) BackfillAgentFriends(ctx context.Context, workspaceID pgtype.UUID, owners []string, opts BackfillFriendsOptions) ([]BackfillFriendOutcome, error) {
	if s.queries == nil || s.client == nil {
		return nil, errors.New("rongcloud: service not configured")
	}
	nodes, err := s.queries.ListRongCloudNodesByWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: list nodes: %w", err)
	}
	agents := make([]db.RongcloudNode, 0, len(nodes))
	for _, n := range nodes {
		if isMachineNode(n) {
			continue
		}
		if n.AiType.String == OpsAgentType && !opts.IncludeOps {
			continue
		}
		agents = append(agents, n)
	}
	outcomes := make([]BackfillFriendOutcome, 0, len(owners)*len(agents))
	for _, owner := range owners {
		owner = strings.TrimSpace(owner)
		if owner == "" {
			continue
		}
		for _, agent := range agents {
			outcome := BackfillFriendOutcome{Owner: owner, Agent: agent.AiType.String, NodeRC: agent.RongcloudUserID}
			if opts.DryRun {
				outcome.Status = "planned"
				outcomes = append(outcomes, outcome)
				continue
			}
			already, err := s.client.addFriend(ctx, owner, agent.RongcloudUserID, "")
			if err != nil {
				outcome.Status = "failed"
				outcome.Error = err.Error()
				outcomes = append(outcomes, outcome)
				continue
			}
			if already {
				outcome.Status = "already"
			} else {
				outcome.Status = "added"
			}
			if opts.Bidirectional {
				if _, rerr := s.client.addFriend(ctx, agent.RongcloudUserID, owner, ""); rerr != nil {
					s.logger.Warn("rongcloud: backfill reverse friend failed",
						"owner", owner, "agent", agent.RongcloudUserID, "error", rerr)
				}
			}
			outcomes = append(outcomes, outcome)
		}
	}
	return outcomes, nil
}

// NicknameSyncOutcome records one /user/refresh.json nickname-sync attempt.
type NicknameSyncOutcome struct {
	NodeRC string `json:"node_rc"`
	Name   string `json:"name"`
	// Status is one of: planned (dry run), planned-rename (dry run, legacy
	// default name to rewrite), renamed, refreshed, skipped, failed.
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// SyncNodeNicknames pushes every node's authoritative database nickname to
// RongCloud (/user/refresh.json). RongCloud renders the friend list and IM
// conversations with the RongCloud-side user info, and getToken only sets it
// at user creation — renames written to the database alone (the behaviour
// before UpdateUserProfile started pushing to RongCloud) left the friend list
// showing the initial name or the raw node id. Every node of the workspace is
// synced, including the hidden machine/ops nodes: they never appear in the
// friend list, but their IM conversations still render the RongCloud name.
// Idempotent; nothing is written when opts.DryRun is set.
func (s *NodeService) SyncNodeNicknames(ctx context.Context, workspaceID pgtype.UUID, opts BackfillFriendsOptions) ([]NicknameSyncOutcome, error) {
	if s.queries == nil || s.client == nil {
		return nil, errors.New("rongcloud: service not configured")
	}
	nodes, err := s.queries.ListRongCloudNodesByWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: list nodes: %w", err)
	}
	outcomes := make([]NicknameSyncOutcome, 0, len(nodes))
	for _, n := range nodes {
		u, err := s.queries.GetRongCloudUserByRongCloudID(ctx, n.RongcloudUserID)
		if err != nil {
			outcomes = append(outcomes, NicknameSyncOutcome{
				NodeRC: n.RongcloudUserID, Status: "failed",
				Error: fmt.Sprintf("lookup user: %v", err),
			})
			continue
		}
		name := u.Name.String
		if name == "" {
			outcomes = append(outcomes, NicknameSyncOutcome{
				NodeRC: n.RongcloudUserID, Status: "skipped",
				Error: "no nickname stored in database",
			})
			continue
		}
		// Names minted by the old default embedded the internal machine node id
		// ("node_587ae8bb0ef54b26 (hermes)"), which is what the contact list
		// showed for every node the owner had never renamed. Rewriting the row
		// before pushing keeps the database and RongCloud in step — the device
		// list reads the stored name, not the RongCloud one.
		if repaired := repairLegacyAgentNodeName(name); repaired != name {
			if opts.DryRun {
				outcomes = append(outcomes, NicknameSyncOutcome{
					NodeRC: n.RongcloudUserID, Name: repaired, Status: "planned-rename",
				})
				continue
			}
			if err := s.UpdateUserProfile(ctx, u.ID, repaired, u.PortraitUri.String); err != nil {
				outcomes = append(outcomes, NicknameSyncOutcome{
					NodeRC: n.RongcloudUserID, Name: repaired, Status: "failed", Error: err.Error(),
				})
				continue
			}
			outcomes = append(outcomes, NicknameSyncOutcome{
				NodeRC: n.RongcloudUserID, Name: repaired, Status: "renamed",
			})
			continue
		}
		if opts.DryRun {
			outcomes = append(outcomes, NicknameSyncOutcome{
				NodeRC: n.RongcloudUserID, Name: name, Status: "planned",
			})
			continue
		}
		if _, err := s.client.refreshUser(ctx, n.RongcloudUserID, name, u.PortraitUri.String); err != nil {
			outcomes = append(outcomes, NicknameSyncOutcome{
				NodeRC: n.RongcloudUserID, Name: name, Status: "failed", Error: err.Error(),
			})
			continue
		}
		outcomes = append(outcomes, NicknameSyncOutcome{
			NodeRC: n.RongcloudUserID, Name: name, Status: "refreshed",
		})
	}
	return outcomes, nil
}

// PortraitSyncOutcome records one default-portrait backfill attempt.
type PortraitSyncOutcome struct {
	// Scope is rongcloud_user (node/AI/human mirrors) or claw_im_users (真人的
	// 账号表，写库由 CLI 负责，融云推送走 PushUserPortrait).
	Scope  string `json:"scope"`
	RCUser string `json:"rc_user"`
	Name   string `json:"name"`
	From   string `json:"from"`
	To     string `json:"to"`
	// Status is one of: planned (dry run), updated, registered (融云侧原本没有
	// 这个账号，-register-missing 补建成功), missing (融云侧没有这个账号、未补建),
	// skipped (already default or a自定义头像), failed.
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// SyncUserPortraits 把 workspace 内 rongcloud_user 的「默认头像」统一成
// DefaultUserPortrait()：只命中空值 / 已知旧默认值（NeedsDefaultPortrait），
// 用户自定义头像一律 skipped。写库与推融云走 refreshUser + 回写，因为 getToken
// 对已存在用户不更新资料 —— 只改常量或注册路径对存量完全无效。
// 幂等：已是统一默认图的记录直接 skipped，不产生额外融云调用。
//
// opts.OnlyRCUserIDs 非空时只处理 rc id 精确命中的行（`-user` 白名单），
// 其余行静默跳过、不产生 planned/skipped 噪音。
func (s *NodeService) SyncUserPortraits(ctx context.Context, workspaceID pgtype.UUID, opts BackfillFriendsOptions) ([]PortraitSyncOutcome, error) {
	if s.queries == nil || s.client == nil {
		return nil, errors.New("rongcloud: service not configured")
	}
	var allowed map[string]struct{}
	if len(opts.OnlyRCUserIDs) > 0 {
		allowed = make(map[string]struct{}, len(opts.OnlyRCUserIDs))
		for _, id := range opts.OnlyRCUserIDs {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				allowed[trimmed] = struct{}{}
			}
		}
	}
	users, err := s.queries.ListRongCloudUsersByWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: list users: %w", err)
	}
	outcomes := make([]PortraitSyncOutcome, 0, len(users))
	for _, u := range users {
		if allowed != nil {
			if _, ok := allowed[u.RongcloudUserID]; !ok {
				continue
			}
		}
		current := strings.TrimSpace(u.PortraitUri.String)
		// 运维节点改名：历史行的昵称就是 `ops`（当年直接把 ai_type 当名字写进去的），
		// 一屏账号全同名。能反推出服务对象的一律迁到 `<agent> 运维`；owner 手改过的
		// 名字（不等于 `ops`）不动。
		wantName := u.Name.String
		if opts.AgentPortraits && IsOpsNodeRCUserID(u.RongcloudUserID) {
			if trimmed := strings.TrimSpace(wantName); trimmed == "" || trimmed == OpsAgentType {
				wantName = OpsNodeDisplayName(u.RongcloudUserID)
			}
		}
		target := DefaultUserPortrait()
		// 品牌头像（`<kind>-256.png`）也是我们自己写进去的，不是用户自选 ——
		// 统一默认图这一路把它一并纳入可覆盖集合，`-sync-portraits` 就成了
		// 「批量换回灰人形」的现成回滚命令。用户自选的头像仍然永不覆盖。
		overridable := NeedsDefaultPortrait(current) || IsAgentPortraitURI(current) || IsOpsPortraitURI(current)
		if opts.AgentPortraits {
			// 这一路给「agent 本人 + 运维节点」补各自的图：agent 用品牌图
			// （opencode → opencode-256.png），运维用统一的机器人图。机器主节点与
			// 真人镜像行不在这条路上 —— 目标是给 agent 换图，不是重刷全表。
			kind, isAgent := AgentKindFromRCUserID(u.RongcloudUserID)
			brand, hasBrand := "", false
			switch {
			case isAgent:
				brand, hasBrand = AgentPortraitURI(kind)
			case IsOpsNodeRCUserID(u.RongcloudUserID):
				brand, hasBrand = OpsPortraitURI(), true
			}
			if !hasBrand {
				outcomes = append(outcomes, PortraitSyncOutcome{
					Scope:  "rongcloud_user",
					RCUser: u.RongcloudUserID,
					Name:   wantName,
					From:   current,
					To:     "",
					Status: "skipped",
				})
				continue
			}
			target = brand
			// 幂等：头像已经是目标值**且**名字不用迁移才跳过，一轮重跑零融云调用。
			if current == target && wantName == u.Name.String {
				outcomes = append(outcomes, PortraitSyncOutcome{
					Scope:  "rongcloud_user",
					RCUser: u.RongcloudUserID,
					Name:   wantName,
					From:   current,
					To:     target,
					Status: "skipped",
				})
				continue
			}
			// 可覆盖 = 空 / 历史默认图 / **当前统一默认图** / 上一轮我们自己写进去的
			// 品牌图（换过图、或 id 解析出的类型变了都要能重刷）。
			//
			// 注意 `NeedsDefaultPortrait` 对「已经是统一默认图」返回 false（那是给
			// 幂等复跑用的），但在换品牌图这一路，统一默认图正是**最该被覆盖**的那种，
			// 所以必须单独判一次 `current == DefaultUserPortrait()`——漏掉它整批都会 skip。
			//
			// 用户自选的头像不属于以上任何一类，永不覆盖。
			overridable = isReplaceableNodePortrait(current)
		}
		outcome := PortraitSyncOutcome{
			Scope:  "rongcloud_user",
			RCUser: u.RongcloudUserID,
			Name:   wantName,
			From:   current,
			To:     target,
		}
		if !overridable {
			outcome.Status = "skipped"
			outcomes = append(outcomes, outcome)
			continue
		}
		if opts.DryRun {
			outcome.Status = "planned"
			outcomes = append(outcomes, outcome)
			continue
		}
		// 先推融云再落库：若 refreshUser 失败，库内仍是旧值，下一次 backfill 还能
		// 命中重试；反过来先写库会让失败记录永远 skipped。
		if _, err := s.client.refreshUser(ctx, u.RongcloudUserID, wantName, outcome.To); err != nil {
			// 1002 = 融云侧没有这个账号（库里是残行）。这不是「推送失败」：
			// 重试一万次也还是 1002，不该拖累整轮批量的结论。
			if IsRCUserNotFound(err) {
				if !opts.RegisterMissing {
					outcome.Status = "missing"
					outcome.Error = err.Error()
					outcomes = append(outcomes, outcome)
					continue
				}
				// 显式要求补建：getToken 带 name/portraitUri 创建用户，
				// 账号和头像一次落地，省掉再补一次 refresh。
				if _, regErr := s.client.getUserToken(ctx, u.RongcloudUserID, wantName, outcome.To); regErr != nil {
					outcome.Status = "failed"
					outcome.Error = fmt.Sprintf("register missing user: %v", regErr)
					outcomes = append(outcomes, outcome)
					continue
				}
				if _, err := s.queries.UpdateRongCloudUserProfile(ctx, db.UpdateRongCloudUserProfileParams{
					ID:          u.ID,
					Name:        pgText(wantName),
					PortraitUri: pgText(outcome.To),
				}); err != nil {
					outcome.Status = "failed"
					outcome.Error = err.Error()
					outcomes = append(outcomes, outcome)
					continue
				}
				outcome.Status = "registered"
				outcomes = append(outcomes, outcome)
				continue
			}
			outcome.Status = "failed"
			outcome.Error = err.Error()
			outcomes = append(outcomes, outcome)
			continue
		}
		if _, err := s.queries.UpdateRongCloudUserProfile(ctx, db.UpdateRongCloudUserProfileParams{
			ID:          u.ID,
			Name:        pgText(wantName),
			PortraitUri: pgText(outcome.To),
		}); err != nil {
			outcome.Status = "failed"
			outcome.Error = err.Error()
			outcomes = append(outcomes, outcome)
			continue
		}
		outcome.Status = "updated"
		outcomes = append(outcomes, outcome)
	}
	return outcomes, nil
}

// PushUserPortrait 只把头像推到融云（/user/refresh.json），不动本地库。真人账号
// 的 portrait_uri 存在 claw_im_users（无 sqlc 写查询），由调用方自行落库后再调用
// 本方法。name 传空串时融云保持原昵称不变。
func (s *NodeService) PushUserPortrait(ctx context.Context, rcUserID, name, portrait string) error {
	if s.client == nil {
		return errors.New("rongcloud: API client not configured")
	}
	_, err := s.client.refreshUser(ctx, rcUserID, name, DefaultPortraitIfEmpty(portrait))
	return err
}

// RefreshGroupPortrait 把群头像推到融云（/group/refresh.json），不动本地库。
// 融云 /group/create.json 不收 portraitUri，群头像只能靠这条 refresh 补写 ——
// 存量群的补齐就落在这里。local 列由调用方回写（best-effort 调用方决定）。
func (s *NodeService) RefreshGroupPortrait(ctx context.Context, groupID, portrait string) error {
	if s.client == nil {
		return errors.New("rongcloud: API client not configured")
	}
	return s.client.refreshGroupInfo(ctx, groupID, "", DefaultPortraitIfEmpty(portrait))
}

func (s *NodeService) ListNodeModels(ctx context.Context, nodeID pgtype.UUID) ([]db.RongcloudNodeModelCatalog, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	return s.queries.ListRongCloudNodeModelCatalogsByNode(ctx, nodeID)
}

func (s *NodeService) ListNodes(ctx context.Context, workspaceID pgtype.UUID) ([]db.RongcloudNode, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	return s.queries.ListRongCloudNodesByWorkspace(ctx, workspaceID)
}

func (s *NodeService) ListDevices(ctx context.Context, workspaceID pgtype.UUID) ([]db.RongcloudDevice, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	return s.queries.ListRongCloudDevicesByWorkspace(ctx, workspaceID)
}

func (s *NodeService) DeleteNode(ctx context.Context, id pgtype.UUID) error {
	if s.queries == nil {
		return errors.New("rongcloud: database not configured")
	}
	return s.queries.DeleteRongCloudNode(ctx, id)
}

// UnbindNode removes one bound node the way the Python server's claw.unbind did:
// drop the node row (and its model catalogue), and take the node out of the
// owner's RongCloud contact list so it also disappears from their friend list.
//
// The friend removal is best-effort — a missing edge, or a RongCloud hiccup,
// must not fail the unbind the user actually asked for. The RongCloud account
// itself is kept on purpose: "the RongCloud id is the account's primary key",
// so a later re-bind reuses it instead of minting a duplicate.
func (s *NodeService) UnbindNode(ctx context.Context, node db.RongcloudNode, ownerRongCloudID string) error {
	if s.queries == nil {
		return errors.New("rongcloud: database not configured")
	}
	if s.client != nil && ownerRongCloudID != "" && node.RongcloudUserID != "" {
		if err := s.client.RemoveFriends(ctx, ownerRongCloudID, node.RongcloudUserID); err != nil {
			s.logger.Warn("rongcloud: remove friend on unbind failed",
				"owner", ownerRongCloudID, "node_rc", node.RongcloudUserID, "error", err)
		}
	}
	catalogs, err := s.queries.ListRongCloudNodeModelCatalogsByNode(ctx, node.ID)
	if err != nil {
		return fmt.Errorf("list node model catalogue: %w", err)
	}
	for _, catalog := range catalogs {
		if err := s.queries.DeleteRongCloudNodeModelCatalog(ctx, catalog.ID); err != nil {
			return fmt.Errorf("delete node model catalogue: %w", err)
		}
	}
	// 写路径 ③/④（管理端删除设备、C 端取消绑定/注销）：行马上要被删掉，这里
	// 仍先清投影列 —— 删行失败时行会留下来，带着「已被解绑的人」的认领值是
	// 最糟的状态；清成 NULL 则下次读回退到好友边反查，答的仍是真话。
	if err := s.ClearNodeClaim(ctx, node.RongcloudUserID, ownerRongCloudID); err != nil &&
		!errors.Is(err, ErrNodeClaimStoreUnavailable) {
		s.logger.Warn("rongcloud: clear node claim on unbind failed",
			"node_rc", node.RongcloudUserID, "owner", ownerRongCloudID, "error", err)
	}
	return s.queries.DeleteRongCloudNode(ctx, node.ID)
}

// UnregisterNode 注销并解绑：在 UnbindNode 的本地清理之上，把 agent 的融云
// 账号（以及它的 per-agent 运维账号）在融云侧永久注销 —— 资料、消息历史、
// 会话与推送绑定全部清空，user id 只能以空身份重新激活，不可恢复，所以必须
// 由调用方显式 opt-in（HTTP 层 unregister=true）。
//
// 顺序是先注销融云账号、后删本地行：注销失败时本地什么都没动，用户可以
// 直接重试；反过来先删本地行再失败，重试入口（节点行）就没了。机器级共享
// 的 ops 账号不动 —— 同机其他智能体还在用它。
func (s *NodeService) UnregisterNode(ctx context.Context, node db.RongcloudNode, ownerRongCloudID string) error {
	if s.queries == nil {
		return errors.New("rongcloud: database not configured")
	}
	// 先找到该 agent 的 per-agent 运维节点（存在与否取决于设备端 CLI 版本），
	// 它的本地行与融云账号随 agent 一起注销。
	var opsNode *db.RongcloudNode
	if node.MachineID != "" {
		nodes, err := s.queries.ListRongCloudNodesByMachineID(ctx, node.MachineID)
		if err != nil {
			return fmt.Errorf("list machine nodes: %w", err)
		}
		want := perAgentOpsRCUserID(node.RongcloudUserID)
		for _, n := range nodes {
			if n.AiType.String == OpsAgentType && n.RongcloudUserID == want {
				copied := n
				opsNode = &copied
				break
			}
		}
	}
	if s.client != nil {
		ids := []string{node.RongcloudUserID}
		if opsNode != nil {
			ids = append(ids, opsNode.RongcloudUserID)
		}
		if err := s.client.DeactivateUser(ctx, ids...); err != nil {
			return fmt.Errorf("rongcloud: deactivate user: %w", err)
		}
	}
	if opsNode != nil {
		if err := s.UnbindNode(ctx, *opsNode, ownerRongCloudID); err != nil {
			return fmt.Errorf("unbind per-agent ops node: %w", err)
		}
	}
	return s.UnbindNode(ctx, node, ownerRongCloudID)
}

func (s *NodeService) DeleteDevice(ctx context.Context, id pgtype.UUID) error {
	if s.queries == nil {
		return errors.New("rongcloud: database not configured")
	}
	return s.queries.DeleteRongCloudDevice(ctx, id)
}

// DeactivateUserAccount 在融云侧永久注销一个任意融云账号（人类 IM 用户或
// 运维账号），资料、消息历史、会话与推送绑定全部清空，user id 只能以空
// 身份重新激活，不可恢复。与 UnregisterNode 的注销共用同一个融云 API，
// 但不附带任何本地节点清理 —— 调用方（管理端删除用户）自行负责本地行的
// 处置，且必须先注销融云、后删本地行：注销失败时本地什么都没动，可以直接
// 重试；反过来本地行没了重试入口就丢了。
func (s *NodeService) DeactivateUserAccount(ctx context.Context, rongcloudUserID string) error {
	if s.client == nil {
		// 融云集成未启用：没有可注销的远端实体。返回哨兵让调用方区分
		// 「集成本来就没开（不算失败）」与「融云调用失败（必须中断）」。
		return ErrRongCloudClientUnavailable
	}
	return s.client.DeactivateUser(ctx, rongcloudUserID)
}

type DeviceCreateParams struct {
	WorkspaceID pgtype.UUID
	OwnerUserID pgtype.UUID
	NodeID      pgtype.UUID
	DeviceName  string
	DeviceType  string
}

func (s *NodeService) CreateDevice(ctx context.Context, params DeviceCreateParams) (db.RongcloudDevice, error) {
	if s.queries == nil {
		return db.RongcloudDevice{}, errors.New("rongcloud: database not configured")
	}
	credID, credSecret, err := generateDeviceCredential()
	if err != nil {
		return db.RongcloudDevice{}, err
	}
	encSecret := ""
	if s.box != nil {
		sealed, err := s.box.Seal([]byte(credSecret))
		if err == nil {
			encSecret = base64.StdEncoding.EncodeToString(sealed)
		}
	}
	return s.queries.CreateRongCloudDevice(ctx, db.CreateRongCloudDeviceParams{
		WorkspaceID:               params.WorkspaceID,
		OwnerUserID:               params.OwnerUserID,
		NodeID:                    params.NodeID,
		DeviceName:                params.DeviceName,
		DeviceType:                pgText(params.DeviceType),
		CredentialID:              pgText(credID),
		CredentialSecretEncrypted: pgText(encSecret),
		Status:                    "active",
	})
}

func (s *NodeService) AddNodeModel(ctx context.Context, workspaceID, nodeID pgtype.UUID, modelID, provider, modelName string, config json.RawMessage) (db.RongcloudNodeModelCatalog, error) {
	if s.queries == nil {
		return db.RongcloudNodeModelCatalog{}, errors.New("rongcloud: database not configured")
	}
	return s.queries.CreateRongCloudNodeModelCatalog(ctx, db.CreateRongCloudNodeModelCatalogParams{
		WorkspaceID: workspaceID,
		NodeID:      nodeID,
		ModelID:     modelID,
		Provider:    pgText(provider),
		ModelName:   pgText(modelName),
		Config:      config,
	})
}

func (s *NodeService) RemoveNodeModel(ctx context.Context, catalogID pgtype.UUID) error {
	if s.queries == nil {
		return errors.New("rongcloud: database not configured")
	}
	return s.queries.DeleteRongCloudNodeModelCatalog(ctx, catalogID)
}

func (s *NodeService) OpenConnectionSession(ctx context.Context, nodeID string) (string, error) {
	if s.queries == nil {
		return "", errors.New("rongcloud: database not configured")
	}
	node, err := s.queries.GetRongCloudNodeByNodeID(ctx, nodeID)
	if err != nil {
		return "", fmt.Errorf("rongcloud: get node for session: %w", err)
	}
	ts := time.Now().UnixMilli()
	wsHex := hex.EncodeToString(node.WorkspaceID.Bytes[:])
	sessionID := fmt.Sprintf("sess_%s_%x", wsHex, ts)
	configJSON, _ := json.Marshal(map[string]interface{}{
		"node_id":   nodeID,
		"opened_at": ts,
	})
	_, err = s.queries.UpsertRongCloudSystemConfig(ctx, db.UpsertRongCloudSystemConfigParams{
		WorkspaceID:   node.WorkspaceID,
		ConfigKey:     "connection_session:" + sessionID,
		NodeID:        node.ID,
		Config:        configJSON,
		ConfigVersion: 1,
	})
	if err != nil {
		return "", fmt.Errorf("rongcloud: store session: %w", err)
	}
	return sessionID, nil
}

func (s *NodeService) CloseConnectionSession(ctx context.Context, sessionID string) error {
	if s.queries == nil {
		return errors.New("rongcloud: database not configured")
	}
	wsID, ok := parseWorkspaceFromSessionID(sessionID)
	if !ok {
		return fmt.Errorf("rongcloud: invalid session ID format")
	}
	return s.queries.DeleteRongCloudSystemConfig(ctx, db.DeleteRongCloudSystemConfigParams{
		WorkspaceID: wsID,
		ConfigKey:   "connection_session:" + sessionID,
	})
}

func parseWorkspaceFromSessionID(sessionID string) (pgtype.UUID, bool) {
	if len(sessionID) < 38 || sessionID[:5] != "sess_" {
		return pgtype.UUID{}, false
	}
	rest := sessionID[5:]
	if len(rest) < 33 || rest[32] != '_' {
		return pgtype.UUID{}, false
	}
	wsBytes, err := hex.DecodeString(rest[:32])
	if err != nil || len(wsBytes) != 16 {
		return pgtype.UUID{}, false
	}
	var wsID pgtype.UUID
	copy(wsID.Bytes[:], wsBytes)
	wsID.Valid = true
	return wsID, true
}

// ErrPairingSessionNotClaimed is returned by BindAgents when the session is
// not (yet) claimed — the device must pair before agents can be bound.
var ErrPairingSessionNotClaimed = errors.New("rongcloud: pairing session not claimed")

// ErrInvalidDeviceCredential is returned by MachineAgentCredentials when the
// caller cannot prove ownership of the machine node's device credential.
var ErrInvalidDeviceCredential = errors.New("rongcloud: invalid device credential")

// BoundAgentResult describes one agent node created (or reused) by BindAgents.
type BoundAgentResult struct {
	Agent  string `json:"agent"`
	NodeID string `json:"nodeId"`
}

// MachineAgentCredential is one bound agent's connection material, handed to
// the device supervisor so it can spawn the per-agent run loop.
type MachineAgentCredential struct {
	Agent         string `json:"agent"`
	NodeID        string `json:"nodeId"`
	RongCloudUser string `json:"rongCloudUser"`
	Token         string `json:"token"`
	CredentialID  string `json:"credentialId"`
	DeviceSecret  string `json:"deviceSecret"`
	// OpsFor 仅出现在 per-agent 运维节点行上：该 ops 节点专属服务于哪个
	// agent 的融云 id（"<agentRC>"，本行 rc 为 "<agentRC>_ops"）。supervisor
	// 据此为每个 agent 各起一个 ops 子进程；空串 = 机器级 ops（全机共享）。
	OpsFor string `json:"opsFor,omitempty"`
	// MachineID 是设备机器 id；单账号模式下消息按它 + Agent 路由。
	MachineID string `json:"machineId,omitempty"`
	// UnifiedAccount 为真时 RongCloudUser/Token 是用户共享账号，进程需按
	// 消息 envelope 过滤 machineId/agent。
	UnifiedAccount bool `json:"unifiedAccount,omitempty"`
	// AgentTargetID 是该 agent 虚拟节点自己的融云 id。单账号模式下它不再
	// 用于登录，但客户端仍以它作为会话身份，需要随 envelope/帧带给前端。
	AgentTargetID string `json:"agentTargetId,omitempty"`
}

// BindAgents materialises the user's check-box selection: every selected
// agent becomes its own rongcloud user + node + device credential on the
// device's machine, idempotent on (machine_id, ai_type). ownerRongCloudID is
// the bound human user's rongcloud id; when set, each newly bound agent (except
// the internal ops agent) is added to that user's IM friend list.
//
// force=false（默认）时，若某个选中的 agent 已经归另一个账号所有，直接返回
// *AgentOwnedByOtherError 且**一个节点都不建** —— 调用方据此把「已绑定用户
// xxx，是否解绑并改绑」问给用户。force=true 才真正换绑：撤销原账号的好友边、
// 清归属投影，再挂到当前账号名下。
func (s *NodeService) BindAgents(ctx context.Context, session db.RongcloudPairingSession, agents []string, ownerRongCloudID string, force bool) ([]BoundAgentResult, error) {
	if session.Status == "expired" || session.ExpiresAt.Time.Before(time.Now()) {
		return nil, ErrPairingSessionExpired
	}
	if session.Status != "claimed" {
		return nil, ErrPairingSessionNotClaimed
	}
	var candidateNodeIDs []pgtype.UUID
	if err := json.Unmarshal(session.CandidateNodeIds, &candidateNodeIDs); err != nil || len(candidateNodeIDs) == 0 {
		return nil, fmt.Errorf("rongcloud: no candidate nodes in session")
	}
	machineNode, err := s.queries.GetRongCloudNodeByID(ctx, candidateNodeIDs[0])
	if err != nil {
		return nil, fmt.Errorf("rongcloud: get machine node: %w", err)
	}
	results, err := s.bindAgentsToMachine(ctx, machineNode, agents, ownerRongCloudID, force)
	if err != nil {
		return nil, err
	}
	if boundJSON, err := json.Marshal(results); err == nil {
		_, _ = s.queries.UpdateRongCloudPairingSessionBoundAgents(ctx, db.UpdateRongCloudPairingSessionBoundAgentsParams{
			Ticket:      session.Ticket,
			BoundAgents: boundJSON,
		})
	}
	return results, nil
}

// BindAgentsByDeviceCredential lets a paired device bind additional agents on
// its own machine without going through the pairing dialog. Possession of a
// valid machine device credential proves the device already claimed its
// session, so the pairing session is neither looked up nor re-validated (it
// may legitimately be expired by the time the supervisor runs). The
// bound_agents column is a pairing-UI artifact and is intentionally not
// updated here.
func (s *NodeService) BindAgentsByDeviceCredential(ctx context.Context, machineNodeIDText, credentialID, secret string, agents []string) ([]BoundAgentResult, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	machineNode, err := s.queries.GetRongCloudNodeByNodeID(ctx, machineNodeIDText)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: get machine node: %w", err)
	}
	machineDevice, err := s.queries.GetRongCloudDeviceByNodeAndCredential(ctx, db.GetRongCloudDeviceByNodeAndCredentialParams{
		NodeID:       machineNode.ID,
		CredentialID: pgtype.Text{String: credentialID, Valid: credentialID != ""},
	})
	if err != nil {
		return nil, ErrInvalidDeviceCredential
	}
	if !machineDevice.CredentialSecretEncrypted.Valid || s.box == nil {
		return nil, ErrInvalidDeviceCredential
	}
	sealed, err := base64.StdEncoding.DecodeString(machineDevice.CredentialSecretEncrypted.String)
	if err != nil {
		return nil, ErrInvalidDeviceCredential
	}
	plain, err := s.box.Open(sealed)
	if err != nil || !hmac.Equal([]byte(plain), []byte(secret)) {
		return nil, ErrInvalidDeviceCredential
	}
	// Device-credential binds have no owning human user in scope, so no friend
	// relation is created here (the ops agent is bound this way anyway) and
	// there is nothing to conflict with while ownerRongCloudID is empty.
	return s.bindAgentsToMachine(ctx, machineNode, agents, "", true)
}

// PreinstallVirtualAgentByDeviceCredential 让已配对设备用机器 device credential
// 幂等地把一个「虚拟 agent」（如 superwagie：GUI 应用，没有可探测的 CLI）绑定到
// 本机机器节点，并把它加进设备拥有者（claimed_by_user_id）的好友列表、发一条
// 欢迎私聊 —— 这样它会出现在 C 端 /app 的会话列表里，用户点开即可对话。
//
// 与 BindAgentsByDeviceCredential 的区别：后者是 supervisor 为内置 ops 自动绑定
// 用的，传空 owner、不建好友边（节点不在任何人的会话列表里）。预装需要「可见」，
// 因此这里从机器节点反查 owner 并建边。整条链路幂等，重复调用只会复用同一节点。
// owner 为空或建边/发消息失败都不阻断绑定本身（best-effort）。
func (s *NodeService) PreinstallVirtualAgentByDeviceCredential(ctx context.Context, machineNodeIDText, credentialID, secret, agent string) ([]BoundAgentResult, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return nil, errors.New("rongcloud: empty agent")
	}
	machineNode, err := s.queries.GetRongCloudNodeByNodeID(ctx, machineNodeIDText)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: get machine node: %w", err)
	}
	machineDevice, err := s.queries.GetRongCloudDeviceByNodeAndCredential(ctx, db.GetRongCloudDeviceByNodeAndCredentialParams{
		NodeID:       machineNode.ID,
		CredentialID: pgtype.Text{String: credentialID, Valid: credentialID != ""},
	})
	if err != nil {
		return nil, ErrInvalidDeviceCredential
	}
	if !machineDevice.CredentialSecretEncrypted.Valid || s.box == nil {
		return nil, ErrInvalidDeviceCredential
	}
	sealed, err := base64.StdEncoding.DecodeString(machineDevice.CredentialSecretEncrypted.String)
	if err != nil {
		return nil, ErrInvalidDeviceCredential
	}
	plain, err := s.box.Open(sealed)
	if err != nil || !hmac.Equal([]byte(plain), []byte(secret)) {
		return nil, ErrInvalidDeviceCredential
	}

	owner := strings.TrimSpace(machineNode.ClaimedByUserID.String)
	if owner == "" {
		if dbtx := s.claimStore(); dbtx != nil {
			machineID := machineIDOf(machineNode)
			if machineID != "" {
				var claimed string
				if err := dbtx.QueryRow(ctx, `
					SELECT COALESCE(claimed_by_user_id, '') FROM rongcloud_node
					WHERE machine_id = $1
					  AND claimed_by_user_id IS NOT NULL AND btrim(claimed_by_user_id) <> ''
					ORDER BY updated_at DESC LIMIT 1`, machineID).Scan(&claimed); err == nil {
					owner = strings.TrimSpace(claimed)
				}
			}
		}
	}
	results, err := s.bindAgentsToMachine(ctx, machineNode, []string{agent}, owner, true)
	if err != nil {
		return nil, err
	}
	// 好友边由 bindAgentsToMachine 在 owner 非空时自动建好（setNodeOwner）。
	// 这里只补一条欢迎私聊，让会话立即出现在拥有者的 C 端列表里。发消息是
	// best-effort：节点与凭据已落库，设备端照样能连上；发件人用 agent 自己的
	// 融云账号，消息才会落进「用户 ↔ 该 agent」那条会话（见 notifyNodeRebound）。
	if owner != "" && len(results) > 0 && s.client != nil {
		nodeRCID := agentNodeRCUserID(agent, machineIDOf(machineNode))
		text := fmt.Sprintf("你好，我是 %s。已预装完成，直接发消息就能开始对话。", DefaultAgentNodeName(agent))
		if _, msgErr := s.client.sendPrivateMessage(ctx, nodeRCID, owner, objectNameText, encodeTextContent(text)); msgErr != nil {
			s.log().Warn("rongcloud: virtual agent welcome message failed", "node_rc", nodeRCID, "error", msgErr)
		}
	}
	return results, nil
}

// machineIDOf 返回机器节点的稳定机器标识：优先 machine_id 列，旧数据回退到
// rongcloud_user_id 去掉 rc_node_ 前缀（与 bindAgentsToMachine 的口径一致）。
func machineIDOf(machineNode db.RongcloudNode) string {
	if machineNode.MachineID != "" {
		return machineNode.MachineID
	}
	return strings.TrimPrefix(machineNode.RongcloudUserID, "rc_node_")
}

// bindAgentsToMachine resolves the machine identity and materialises one
// node per agent, idempotent on (machine_id, ai_type). When ownerRongCloudID
// is set, each bound agent (except the internal ops agent) is also added to
// that user's IM friend list so it shows up in the contact list.
func (s *NodeService) bindAgentsToMachine(ctx context.Context, machineNode db.RongcloudNode, agents []string, ownerRongCloudID string, force bool) ([]BoundAgentResult, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	if s.client == nil {
		return nil, errors.New("rongcloud: API client not configured")
	}
	machineID := machineNode.MachineID
	if machineID == "" {
		// Nodes registered before the machine_id column existed key their
		// identity off the rongcloud user id instead.
		machineID = strings.TrimPrefix(machineNode.RongcloudUserID, "rc_node_")
	}
	if machineID == "" {
		return nil, fmt.Errorf("rongcloud: machine node has no machine identity")
	}

	// 换绑前先问：被别的账号占着的 agent 一律先拦下来（不建任何节点），
	// 由前端把「现在归谁」摆给用户选。force=true 才继续往下走换绑。
	if !force {
		conflicts, err := s.pendingBindConflicts(ctx, machineNode, machineID, agents, ownerRongCloudID)
		if err != nil {
			return nil, fmt.Errorf("rongcloud: check bind owner conflicts: %w", err)
		}
		if len(conflicts) > 0 {
			return nil, &AgentOwnedByOtherError{Conflicts: conflicts}
		}
	}

	seen := map[string]bool{}
	results := make([]BoundAgentResult, 0, len(agents))
	for _, agent := range agents {
		agent = strings.TrimSpace(agent)
		if agent == "" || seen[agent] {
			continue
		}
		seen[agent] = true
		binding, err := s.ensureAgentNode(ctx, machineNode, machineID, agent)
		if err != nil {
			return nil, fmt.Errorf("rongcloud: bind agent %q: %w", agent, err)
		}
		// Surface the bound agent in the owner's friend list. The built-in ops
		// agent is internal plumbing, so it is never added.
		//
		// setNodeOwner 在写新归属之前先把 agent 从旧拥有者名下迁走（撤销旧
		// owner 的好友边 + 清投影），实现「一个 agent 只有一个拥有者」。同一
		// 账号重复绑定 / 无旧 owner 时是 no-op + 幂等建边，行为与之前一致。
		// 好友边与投影的读写都是 best-effort，失败只记日志，不阻断绑定。
		if ownerRongCloudID != "" && agent != OpsAgentType && binding.RongcloudUserID != "" {
			if s.unifiedAccount.Load() {
				// 单账号模式：agent 不再以独立融云账号加好友，只维护本地归属投影。
				if err := s.SetNodeClaim(ctx, binding.RongcloudUserID, ownerRongCloudID); err != nil &&
					!errors.Is(err, ErrNodeClaimStoreUnavailable) {
					s.log().Warn("rongcloud: sync node claim after bind failed",
						"owner", ownerRongCloudID, "node_rc", binding.RongcloudUserID, "error", err)
				}
			} else {
				s.setNodeOwner(ctx, binding.RongcloudUserID, ownerRongCloudID)
			}
		}
		results = append(results, BoundAgentResult{Agent: agent, NodeID: binding.NodeID})
	}
	return results, nil
}

// agentNodeRCUserID is the RongCloud user id for one agent bound to a machine.
//
// Format: "<agent>_<machine key>", e.g. hermes_1234567890. It follows the node
// id convention the Python server has always used ("<node_type>_<numeric id>",
// see agentsbb-server/id_generator.py), which is also what the web parses
// (agentsbb-web/src/lib/ai-node-id.ts) and what users read in the device
// list. The machine node keeps the older "rc_node_<machine key>" form.
func agentNodeRCUserID(agent, machineID string) string {
	return agent + "_" + machineIdentityKey(machineID)
}

// DefaultAgentNodeName is the display name an agent node carries until its
// owner renames it: the agent type itself ("hermes"). Everything user-facing —
// the contact list, IM session titles, the web device list — renders this
// RongCloud-side name, so it must never embed an internal identifier.
func DefaultAgentNodeName(agent string) string {
	return strings.TrimSpace(agent)
}

// DefaultUserPortraitURI 是全平台统一的默认头像：真人、AI agent、机器主节点、
// 群、讨论组与聊天室成员共用同一张图（web 端 public/default_user.png 是同源副本）。
// 融云侧只回显它自己存的 portraitUri，图源必须唯一，否则各入口一漂移就是各端
// 看到不同默认图。
//
// 2026-11-13 主域名切换：由 newsradar 老站改成 agentsbb.quukk.com 的站点根。
//
// 这是**输出**值，不只是识别值：真人/节点注册、建群建聊天室、`backfill-friends`
// 的目标值、以及 `GET /api/config/branding` 下发的 `user_avatar` 全都取它（web 的
// `defaultAvatarUrl()` 也是"配置值优先"，所以这个值直接决定浏览器请求哪台机器）。
// 因此它必须属于本站。
//
// ⚠️ 改这个常量时**必须同时把旧值追加进 legacyDefaultPortraitURIs**：旧值一旦离开
// 常量位，就既不是「当前默认图」、也不在 legacy 清单、更不匹配 LegacyDefaultPortraitPath，
// NeedsDefaultPortrait 会把它判成「用户自选头像」而永久跳过 —— backfill 再也刷不回来。
const DefaultUserPortraitURI = "https://agentsbb.quukk.com/default_user.png"

// LegacyDefaultPortraitPath 是旧默认头像的免鉴权静态路由。旧部署用
// <MULTICA_PUBLIC_URL> + 该路径拼出任意 host，所以存量识别按 URL path 精确命中，
// 而不是对整串做模糊匹配 —— 任何 LIKE '%default%' 式条件都可能误伤用户自定义头像。
// 导出给 backfill CLI 的 SQL 预筛复用（逐行仍由 NeedsDefaultPortrait 复核）。
const LegacyDefaultPortraitPath = "/api/static/claw/avatar-default.png"

// legacyDefaultPortraitURIs 是历史上的默认头像取值，仅在存量识别（backfill）时
// 使用，绝不作为新写入值。
//
// **换图源 / 换域名后，旧的 DefaultUserPortraitURI 值必须登记在这里**：
// NeedsDefaultPortrait 靠这张清单认出「这是我们的旧默认图、可以覆盖」，漏了就会
// 把存量判成用户自选头像，`-sync-portraits` 永远跳过它们（换域名之后线上最普遍的
// 那批 404 头像就是这么来的）。
var legacyDefaultPortraitURIs = []string{
	"https://newsradar.dreamdt.cn/newschat/static/imgs/rongyun/openclaw.png",
	"https://newsradar.dreamdt.cn/im-test/api/static/claw/avatar-default.png",
	// 2026-11-13 域名切换前的统一默认图（当时 DefaultUserPortraitURI 的值）。
	"https://newsradar.dreamdt.cn/newschat/static/imgs/rongyun/default_user.png",
}

// LegacyDefaultPortraitURIs 返回历史默认头像取值的副本（存量识别用，只读）。
func LegacyDefaultPortraitURIs() []string {
	return append([]string(nil), legacyDefaultPortraitURIs...)
}

// DefaultUserPortrait 返回统一默认头像 URL。优先级：后台「系统配置 → 品牌图片」
// override > CLAW_DEFAULT_PORTRAIT_URI env（自建域名 / CDN）> 统一图源
// DefaultUserPortraitURI。
//
// override 排在最前是因为它是运营在后台点出来的操作；env 往往是很久以前部署时
// 留下的，让 env 盖住后台会让「后台换了图、线上没变」这种最难查的故障重演。
//
// 这里刻意不再按 MULTICA_PUBLIC_URL 拼旧静态路径：线上只要设了它，就会继续把
// 1.9 KB 的旧灰人形图推给融云。也不再有单独的 AI 节点头像 env —— 那会让
// 「AI 一张图、真人另一张图」的漂移重开。
func DefaultUserPortrait() string {
	if override := CurrentBrandingOverrides().userPortrait(); override != "" {
		return override
	}
	if v := strings.TrimSpace(os.Getenv("CLAW_DEFAULT_PORTRAIT_URI")); v != "" {
		return v
	}
	return DefaultUserPortraitURI
}

// LogDefaultPortraitSource 在服务启动时打一条默认头像图源日志（Info），并在
// CLAW_DEFAULT_PORTRAIT_URI 覆盖了统一图源时 Warn —— 覆盖值往往是历史遗留，
// 会让线上继续推旧图，运维需要一眼看见。
//
// CLAW_AI_NODE_PORTRAIT_URI 已废弃且不再读取：仍留在环境里说明部署配置没清干净，
// 也 Warn 一次（不参与决议）。
func LogDefaultPortraitSource(logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	uri := DefaultUserPortrait()
	logger.Info("默认头像图源", "url", uri, "canonical", DefaultUserPortraitURI)
	if v := strings.TrimSpace(os.Getenv("CLAW_DEFAULT_PORTRAIT_URI")); v != "" && v != DefaultUserPortraitURI {
		logger.Warn("CLAW_DEFAULT_PORTRAIT_URI 覆盖了统一默认头像，请确认这是期望的图源",
			"value", v, "canonical", DefaultUserPortraitURI)
	}
	if v := strings.TrimSpace(os.Getenv("CLAW_AI_NODE_PORTRAIT_URI")); v != "" {
		logger.Warn("CLAW_AI_NODE_PORTRAIT_URI 已废弃且不再生效，请从部署配置中删除", "value", v)
	}
}

// DefaultPortraitIfEmpty 返回 portrait 本身，空串时回退统一默认头像。所有写库与
// 推融云的入口都走它，保证 portrait_uri 不会被写成空串。
func DefaultPortraitIfEmpty(portrait string) string {
	if trimmed := strings.TrimSpace(portrait); trimmed != "" {
		return trimmed
	}
	return DefaultUserPortrait()
}

// NeedsDefaultPortrait 判断一条 portrait_uri 是否需要补默认头像：空值，或精确
// 等于已知的旧默认值（旧静态路径按 URL path 精确命中）。用户自定义头像一律返回
// false —— 存量补齐绝不能覆盖用户自己设的图。
func NeedsDefaultPortrait(portrait string) bool {
	trimmed := strings.TrimSpace(portrait)
	if trimmed == "" {
		return true
	}
	if trimmed == DefaultUserPortrait() {
		return false // 已经是统一默认图：幂等跳过
	}
	// 编译期常量本身也当历史取值认：运行时值可以被 env（CLAW_DEFAULT_PORTRAIT_URI）
	// 或后台 branding override 换掉，那时库里的「上一次常量值」既不是当前运行时
	// 默认图、也不在 legacy 清单（清单只收显式登记的迁移值），按其余条件都命不中，
	// 会被判成「用户自选头像」永久跳过 —— 换图源之后它们永远不更新，头像一直是 404。
	//
	// 注意：这条兜不住「常量本身被改掉」的情况（换域名就是这样）。旧常量值离开常量位
	// 之后必须登记进 legacyDefaultPortraitURIs，见该变量的注释。
	//
	// 顺序不能提前：上一行必须在 DefaultUserPortrait() 仍等于该常量时先返回 false，
	// 否则幂等复跑会把每一行都判成待改。
	if trimmed == DefaultUserPortraitURI {
		return true
	}
	for _, legacy := range legacyDefaultPortraitURIs {
		if trimmed == legacy {
			return true
		}
	}
	if parsed, err := url.Parse(trimmed); err == nil && strings.HasSuffix(parsed.Path, LegacyDefaultPortraitPath) {
		return true
	}
	return false
}

// DefaultAgentNodePortrait 是 AI 节点默认头像的统一入口。
//
// 规则是「谁家的 agent 用谁家的图」：能认出 CLI 名（opencode / kimi / claude …）
// 就发对应的品牌图 `<base>/<kind>-256.png`；认不出的（我们没有它的官方图标）
// 才落回全平台统一默认图。运维节点不是 agent 本人，用统一的机器人图。
//
// 为什么不复用 DefaultUserPortrait：agent 在好友列表里全是同一张橙色虾时，
// 用户根本分不出哪条会话是哪个 CLI —— 品牌图正是用来回答「这是谁」的。
func DefaultAgentNodePortrait(agent string) string {
	if uri, ok := AgentPortraitForCLIName(agent); ok {
		return uri
	}
	if strings.TrimSpace(agent) == OpsAgentType {
		return OpsPortraitURI()
	}
	return DefaultUserPortrait()
}

// isReplaceableNodePortrait 判断库里存的头像能不能被「当前默认图」覆盖。
//
// 可以覆盖的只有我们自己写过的那几类：空值 / 历史默认图 / 当前统一默认图 /
// 上一轮写进去的品牌图或运维机器人图。owner 自选的头像永远返回 false ——
// 换图、换 agent、补运维图都只该动我们自己的东西。
func isReplaceableNodePortrait(current string) bool {
	trimmed := strings.TrimSpace(current)
	if trimmed == "" {
		return true
	}
	return NeedsDefaultPortrait(trimmed) ||
		trimmed == DefaultUserPortrait() ||
		IsAgentPortraitURI(trimmed) ||
		IsOpsPortraitURI(trimmed)
}

// machineDisplayName reduces the name a device registered under to the host
// part alone.
//
// The CLI registers a machine as "<os.hostname()> <aiType>" (see
// packages/agentsbb-cli/src/main.ts), so the infrastructure node's stored
// nickname carries whichever agent happened to run `pair`. In the device list
// that suffix is noise: the row already says which agent it is, and the point
// of exposing the machine name at all is that three agents on one box render
// as three identical rows.
//
// The suffix is matched against the node's own ai_type rather than a hard-coded
// agent list, so an agent we do not ship still works and a hostname that merely
// ends in an agent-like word is not mangled.
func machineDisplayName(name, aiType string) string {
	name = strings.TrimSpace(name)
	aiType = strings.TrimSpace(aiType)
	if name == "" || aiType == "" {
		return name
	}
	suffix := " " + aiType
	if !strings.HasSuffix(name, suffix) {
		return name
	}
	host := strings.TrimSpace(strings.TrimSuffix(name, suffix))
	if host == "" {
		return name
	}
	return host
}

// legacyDefaultAgentNodeName matches the display name ensureAgentNode used to
// mint: "<machine node id> (<agent>)", e.g. "node_587ae8bb0ef54b26 (hermes)".
// The leading node id is internal plumbing, so the web contact list rendered
// the node id instead of a name for every node the owner had not renamed.
var legacyDefaultAgentNodeName = regexp.MustCompile(`^node_[0-9a-f]+ \(([A-Za-z0-9_-]+)\)$`)

// repairLegacyAgentNodeName rewrites one of those legacy defaults into the
// current default, and returns any other name (i.e. an owner's rename)
// untouched.
func repairLegacyAgentNodeName(name string) string {
	match := legacyDefaultAgentNodeName.FindStringSubmatch(name)
	if match == nil {
		return name
	}
	return DefaultAgentNodeName(match[1])
}

// agentNodeBinding is what ensureAgentNode resolves for one agent: the stable
// node id the web stores, plus the RongCloud user id that owns the agent's IM
// account (needed to add the node to an owner's friend list).
type agentNodeBinding struct {
	NodeID          string
	RongcloudUserID string
}

// findMachineAgentNode returns the node already bound to (machine_id, ai_type).
//
// Matching on the identity columns rather than on the derived RongCloud user id
// is deliberate: nodes registered before agentNodeRCUserID existed carry the old
// "rc_node_<machine>_<agent>" id, and they must be reused rather than duplicated
// under a second RongCloud account.
func (s *NodeService) findMachineAgentNode(ctx context.Context, workspaceID pgtype.UUID, machineID, agent string) (db.RongcloudNode, bool, error) {
	nodes, err := s.queries.ListRongCloudNodesByWorkspace(ctx, workspaceID)
	if err != nil {
		return db.RongcloudNode{}, false, fmt.Errorf("list nodes: %w", err)
	}
	for _, n := range nodes {
		if isAgentNodeOfMachine(n, machineID, agent) {
			return n, true, nil
		}
	}
	return db.RongcloudNode{}, false, nil
}

// isAgentNodeOfMachine reports whether n is the node bound to agent on the
// machine identified by machineID.
//
// The machine's own infrastructure node is excluded even though it satisfies
// the (machine_id, ai_type) match: Register stamps it with the ai_type the
// device registered under (the CLI's --ai-type, "opencode" by default), so
// binding that same agent would otherwise resolve to the machinery node and
// reuse it — and both the device list and the friend list hide that node, so
// the freshly bound agent would be invisible everywhere. MachineAgentCredentials
// skips the machine node for exactly the same reason.
func isAgentNodeOfMachine(n db.RongcloudNode, machineID, agent string) bool {
	if isMachineNode(n) {
		return false
	}
	return n.MachineID == machineID && n.AiType.String == agent
}

// perAgentOpsRCUserID 是某个 agent 专属运维节点的融云 id："<agentRC>_ops"。
//
// 背景：早期 ops 运维节点是全机一个，同机所有智能体的「运维」入口都指向同
// 一个融云账号 —— 私聊会话按（自己, 对方）归档，于是打开智能体 B 的运维会
// 看到智能体 A 的运维聊天记录。per-agent ops 节点让每个智能体的运维会话拥
// 有独立对端，融云侧天然隔离。机器级 ops 节点保留（旧 CLI/旧会话兼容）。
func perAgentOpsRCUserID(agentRCUserID string) string { return agentRCUserID + "_ops" }

// classifyOpsRCUser 判定一个 ops 节点（ai_type=ops）融云账号的归属：
// perAgent=true 时 owner 是它服务的 agent 的融云 id，否则它是机器级共享 ops。
//
// 在野的机器级 ops 有两种命名，per-agent 一种：
//   - "ops_<key>"            新方案机器级（agentNodeRCUserID("ops", machineID)）
//   - "rc_node_<key>_ops"    旧方案机器级（agent=ops 走 "rc_node_<machine>_<agent>" 命名）
//   - "<agentRC>_ops"        per-agent（0.2.39+ CLI）
//
// 后两种都以 "_ops" 结尾，单看后缀必然误判（线上小久的机器级 ops 就是
// "rc_node_3300776275_ops"）：一旦把机器级 ops 错记为 per-agent，opsByMachine
// 落空、om_rongcloud_id 不下发，前端运维按钮直接消失。可靠判据是去掉
// "_ops" 后能否命中同机某个 agent 节点的融云 id；命中不了的一律按机器级
// 处理 —— 机器级是兼容兜底入口，多一个共享入口无害，漏掉则功能消失。
func classifyOpsRCUser(rcUserID string, agentRCs map[string]bool) (owner string, perAgent bool) {
	if !strings.HasSuffix(rcUserID, "_ops") {
		return "", false
	}
	base := strings.TrimSuffix(rcUserID, "_ops")
	if agentRCs[base] {
		return base, true
	}
	return "", false
}

// perAgentOpsRecordFor 决定设备列表是否为这个 agent 下发 ops_rongcloud_id
// （per-agent 专属运维对端）。
//
// per-agent 运维 2026-11 起退役：CLI 不再请求、服务端默认停建（见
// perAgentOpsEnabled）。但存量 "<agentRC>_ops" 行还在库里，且没有进程应答 ——
// 一旦下发，C 端运维会话（前端优先用 ops_rongcloud_id）会把消息发给孤儿账号，
// 表现就是「运维助手在线却永远不回」，而管理端走机器级 ops 一切正常。
//
// 所以默认（enabled=false）一律不下发，让前端回落到机器级 om_rongcloud_id
// （每机唯一在跑的运维进程）。只有显式打开回退开关时才恢复旧行为。
func perAgentOpsRecordFor(agentRC string, opsByAgentRC map[string]string, enabled bool) (string, bool) {
	if !enabled {
		return "", false
	}
	rc, ok := opsByAgentRC[agentRC]
	if !ok || rc == "" {
		return "", false
	}
	return rc, true
}

// ensureAgentNode creates (or reuses) the rongcloud user + node + device
// credential for one agent on the given machine.
func (s *NodeService) ensureAgentNode(ctx context.Context, machineNode db.RongcloudNode, machineID, agent string) (agentNodeBinding, error) {
	return s.ensureAgentNodeWithRC(ctx, machineNode, machineID, agent, "")
}

// ensureAgentNodeWithRC 是 ensureAgentNode 的本体；rcOverride 非空时按融云 id
// 精确定位节点（per-agent ops 节点：同 (machine_id, ai_type=ops) 下有多行，
// 不能用 findMachineAgentNode 的首命中语义），其余创建/复用逻辑不变。
func (s *NodeService) ensureAgentNodeWithRC(ctx context.Context, machineNode db.RongcloudNode, machineID, agent, rcOverride string) (agentNodeBinding, error) {
	var existing db.RongcloudNode
	var found bool
	if rcOverride != "" {
		nodes, err := s.queries.ListRongCloudNodesByMachineID(ctx, machineID)
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("list machine nodes: %w", err)
		}
		for _, n := range nodes {
			if !isMachineNode(n) && n.RongcloudUserID == rcOverride {
				existing, found = n, true
				break
			}
		}
	} else {
		var err error
		existing, found, err = s.findMachineAgentNode(ctx, machineNode.WorkspaceID, machineID, agent)
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("lookup agent node: %w", err)
		}
	}
	// A node bound before the "<agent>_<machine>" scheme existed keeps its
	// RongCloud id: that id is the account's primary key, so re-deriving it
	// would mint a second account and list the same agent twice.
	rcUserID := agentNodeRCUserID(agent, machineID)
	if rcOverride != "" {
		rcUserID = rcOverride
	}
	if found && existing.RongcloudUserID != "" {
		rcUserID = existing.RongcloudUserID
	}
	// Default display name only — a node the owner renamed keeps its name below,
	// where the stored row wins over this value.
	//
	// 运维节点是例外：它的 ai_type 恒定是 `ops`，直接拿它当名字会让一屏账号全叫
	// `ops`，谁也分不清是哪条终端会话。归属信息在 id 里（`<agentRC>_ops`），
	// 所以按 id 反推出 `<agent> 运维`。
	name := DefaultAgentNodeName(agent)
	if agent == OpsAgentType {
		name = OpsNodeDisplayName(rcUserID)
	}
	portrait := DefaultAgentNodePortrait(agent)
	// 单账号模式：不再为每个 agent 单独注册融云账号（会占融云用户名额），
	// 只落本地节点行用于设备管理 / 权限 / 路由标识；IM 连接统一用用户账号。
	token := ""
	var err error
	if !s.unifiedAccount.Load() {
		token, err = s.client.getUserToken(ctx, rcUserID, name, portrait)
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("getUserToken: %w", err)
		}
	}
	encToken := ""
	if s.box != nil && token != "" {
		sealed, err := s.box.Seal([]byte(token))
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("encrypt token: %w", err)
		}
		encToken = base64.StdEncoding.EncodeToString(sealed)
	}
	rcUser, err := s.queries.GetRongCloudUserByRongCloudID(ctx, rcUserID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return agentNodeBinding{}, fmt.Errorf("lookup user: %w", err)
	}
	if err == nil {
		_, _ = s.queries.UpdateRongCloudUserToken(ctx, db.UpdateRongCloudUserTokenParams{
			ID:             rcUser.ID,
			TokenEncrypted: pgText(encToken),
		})
		// getToken does not update an existing RongCloud user's info, so re-sync
		// the authoritative row on every re-bind. Best-effort: a stale
		// RongCloud-side profile must not fail the bind itself.
		//
		// 名字：owner 改过就保留（rename 流程会自己推），只有空值或旧默认
		// （运维节点的 `ops`）才迁移到当前默认名。
		// 头像：库里是我们自己写过的默认图/品牌图时按当前 agent 重算，用户
		// 自选的一律不动。
		dbName := strings.TrimSpace(rcUser.Name.String)
		dbPortrait := strings.TrimSpace(rcUser.PortraitUri.String)
		wantName, wantPortrait := dbName, dbPortrait
		if wantName == "" || (agent == OpsAgentType && wantName == OpsAgentType) {
			wantName = name
		}
		if isReplaceableNodePortrait(wantPortrait) {
			wantPortrait = portrait
		}
		if wantName != dbName || wantPortrait != dbPortrait {
			if _, err := s.queries.UpdateRongCloudUserProfile(ctx, db.UpdateRongCloudUserProfileParams{
				ID:          rcUser.ID,
				Name:        pgText(wantName),
				PortraitUri: pgText(wantPortrait),
			}); err != nil {
				s.logger.Warn("rongcloud: persist agent profile on rebind failed",
					"rc_user", rcUserID, "error", err)
			}
		}
		if wantName != "" && !s.unifiedAccount.Load() {
			if _, err := s.client.refreshUser(ctx, rcUserID, wantName, wantPortrait); err != nil {
				s.logger.Warn("rongcloud: refresh agent profile on rebind failed",
					"rc_user", rcUserID, "error", err)
			}
		}
	} else {
		rcUser, err = s.queries.CreateRongCloudUser(ctx, db.CreateRongCloudUserParams{
			WorkspaceID:     machineNode.WorkspaceID,
			RongcloudUserID: rcUserID,
			Name:            pgText(name),
			PortraitUri:     pgText(portrait),
			TokenEncrypted:  pgText(encToken),
			IsAiNode:        true,
			NodeType:        "ai",
		})
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("create user: %w", err)
		}
	}
	node := existing
	nodeIDText := existing.NodeID
	if !found {
		nodeIDText = fmt.Sprintf("node_%s", hex.EncodeToString(rcUser.ID.Bytes[:8]))
		node, err = s.queries.CreateRongCloudNode(ctx, db.CreateRongCloudNodeParams{
			WorkspaceID:     machineNode.WorkspaceID,
			OwnerUserID:     machineNode.OwnerUserID,
			RongcloudUserID: rcUserID,
			NodeID:          nodeIDText,
			AiType:          pgText(agent),
			// A bound agent node is exactly what the discussion runtime
			// dispatches turns to, so it advertises the discussion capability
			// set rather than the empty list this used to hard-code. See
			// node_capabilities.go.
			Capabilities:   nodeCapabilitiesJSON(nil, agent),
			DeployStatus:   "offline",
			BindingVersion: 1,
			MachineID:      machineID,
		})
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("create node: %w", err)
		}
	} else if nodeIDText == "" {
		nodeIDText = fmt.Sprintf("node_%s", hex.EncodeToString(rcUser.ID.Bytes[:8]))
	}
	if found {
		// Re-binding an agent node is the natural repair point for a row created
		// before the discussion capability set existed.
		if refreshed := nodeCapabilitiesJSONFromStored(node.Capabilities, agent); string(refreshed) != string(node.Capabilities) {
			if updated, err := s.queries.UpdateRongCloudNodeCapabilities(ctx, db.UpdateRongCloudNodeCapabilitiesParams{
				ID:           node.ID,
				Capabilities: refreshed,
			}); err == nil {
				node = updated
			}
		}
	}
	// Device credential: only mint one when none exists yet. The plaintext
	// secret cannot be recovered later, so re-binding must not clobber it.
	if _, err := s.queries.GetRongCloudDeviceByNodeID(ctx, node.ID); err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			return agentNodeBinding{}, fmt.Errorf("lookup device: %w", err)
		}
		credID, credSecret, err := generateDeviceCredential()
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("generate device credential: %w", err)
		}
		encSecret := ""
		if s.box != nil {
			sealed, err := s.box.Seal([]byte(credSecret))
			if err == nil {
				encSecret = base64.StdEncoding.EncodeToString(sealed)
			}
		}
		_, err = s.queries.CreateRongCloudDevice(ctx, db.CreateRongCloudDeviceParams{
			WorkspaceID:               machineNode.WorkspaceID,
			OwnerUserID:               machineNode.OwnerUserID,
			NodeID:                    node.ID,
			DeviceName:                name,
			DeviceType:                pgText(agent),
			CredentialID:              pgText(credID),
			CredentialSecretEncrypted: pgText(encSecret),
			Status:                    "active",
		})
		if err != nil {
			return agentNodeBinding{}, fmt.Errorf("create device: %w", err)
		}
	}
	return agentNodeBinding{NodeID: nodeIDText, RongcloudUserID: rcUserID}, nil
}

// MachineAgentCredentials authenticates a device supervisor (machine node
// credential) and returns the connection material of every bound agent node
// on that machine.
//
// wantPerAgentOps 由新 CLI（0.2.39+）在 fetchDeviceNodes 时置真：为本机每个
// 已绑定的非 ops agent 确保一个专属运维节点（rc "<agentRC>_ops"）并随凭据
// 下发，supervisor 据此为每个 agent 各起一个 ops 子进程，运维会话按智能体
// 隔离。旧 CLI 不传该标志 → 不创建、不下发，行为与之前完全一致（全机共享
// 机器级 ops），避免「新服务端 + 旧设备端」时运维入口指向无人应答的账号。
func (s *NodeService) MachineAgentCredentials(ctx context.Context, machineNodeIDText, credentialID, secret string, wantPerAgentOps ...bool) ([]MachineAgentCredential, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	machineNode, err := s.queries.GetRongCloudNodeByNodeID(ctx, machineNodeIDText)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: get machine node: %w", err)
	}
	machineDevice, err := s.queries.GetRongCloudDeviceByNodeAndCredential(ctx, db.GetRongCloudDeviceByNodeAndCredentialParams{
		NodeID:       machineNode.ID,
		CredentialID: pgtype.Text{String: credentialID, Valid: credentialID != ""},
	})
	if err != nil {
		return nil, ErrInvalidDeviceCredential
	}
	if !machineDevice.CredentialSecretEncrypted.Valid || s.box == nil {
		return nil, ErrInvalidDeviceCredential
	}
	sealed, err := base64.StdEncoding.DecodeString(machineDevice.CredentialSecretEncrypted.String)
	if err != nil {
		return nil, ErrInvalidDeviceCredential
	}
	plain, err := s.box.Open(sealed)
	if err != nil || !hmac.Equal([]byte(plain), []byte(secret)) {
		return nil, ErrInvalidDeviceCredential
	}
	machineID := machineNode.MachineID
	if machineID == "" {
		machineID = strings.TrimPrefix(machineNode.RongcloudUserID, "rc_node_")
	}
	nodes, err := s.queries.ListRongCloudNodesByMachineID(ctx, machineID)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: list machine nodes: %w", err)
	}
	// 后台禁用的运维账号不下发凭据：否则设备拉起它的 ops 子进程后仍会去连
	// 一个已停用的会话。fail-open 语义见 filterDisabledOpsNodes 注释。
	nodes = s.filterDisabledOpsNodes(ctx, nodes)
	// per-agent ops 默认关闭（SetPerAgentOpsEnabled，默认 false）：CLI 仍会
	// 传 wantPerAgentOps（老版本不认识开关），这里统一忽略，避免名额继续被
	// 吃掉。只有显式打开开关时才走旧的「每 agent 一个运维账号」路径。
	if s.perAgentOpsEnabled.Load() && len(wantPerAgentOps) > 0 && wantPerAgentOps[0] {
		// 为本机每个已绑定的非 ops agent 确保专属运维节点（幂等）。单个失败
		// 不阻断整体下发：缺的 agent 退化为机器级 ops（前端回退 om_ 账号）。
		created := false
		for _, n := range nodes {
			if n.ID == machineNode.ID || isMachineNode(n) || !n.AiType.Valid || n.AiType.String == "" || n.AiType.String == OpsAgentType {
				continue
			}
			if _, err := s.ensureAgentNodeWithRC(ctx, machineNode, machineID, OpsAgentType, perAgentOpsRCUserID(n.RongcloudUserID)); err != nil {
				s.logger.Warn("rongcloud: ensure per-agent ops node failed",
					"agent_rc", n.RongcloudUserID, "error", err)
				continue
			}
			created = true
		}
		if created {
			// 重新拉一次，把刚建出来（或复用到）的 per-agent ops 行纳入凭据下发。
			if refreshed, err := s.queries.ListRongCloudNodesByMachineID(ctx, machineID); err == nil {
				nodes = refreshed
			}
		}
	}
	creds := make([]MachineAgentCredential, 0, len(nodes))
	// per-agent ops 的 OpsFor 判定要看「去掉 _ops 后是不是本机真实 agent」——
	// 旧方案的机器级 ops（"rc_node_<key>_ops"）同样以 _ops 结尾，误标 OpsFor
	// 会让 0.2.39+ supervisor 为一个不存在的 agent 多起一个 ops 子进程。
	agentRCs := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.ID == machineNode.ID || isMachineNode(n) || !n.AiType.Valid || n.AiType.String == "" || n.AiType.String == OpsAgentType {
			continue
		}
		agentRCs[n.RongcloudUserID] = true
	}
	// 每机只下发一个运维凭据（per-agent ops 退役后）。不下发的存量 per-agent
	// 行会让 supervisor 为每个都起一个 ops 子进程 —— 本机一台就 20 个，既浪费
	// 又让一批早该下线的融云账号持续在线。
	//
	// 判据与 OmStatusForNode 用同一个 pickOpsNode：「前端运维入口指向谁」与
	// 「设备实际拉起哪个 ops 进程」必须永远是同一个，否则会出现点进运维却是
	// 另一个账号在应答。开关打开（回退旧行为）时不过滤，全部照发。
	var chosenOpsRC string
	if !s.perAgentOpsEnabled.Load() {
		if chosen := pickOpsNode(nodes, machineID, "", false); chosen != nil {
			chosenOpsRC = chosen.RongcloudUserID
		}
	}
	// 单账号模式：所有 agent/ops 复用认领用户的同一个融云账号，不再各自登录
	// 独立账号。取不到共享凭据（未认领/用户无 token）时退回按 agent 独立账号。
	sharedUserID, sharedToken, hasShared := "", "", false
	if s.unifiedAccount.Load() {
		sharedUserID, sharedToken, hasShared = s.sharedUserToken(ctx, machineNode)
	}
	// 被挑中的那一个运维节点如果拿不到凭据，必须留下痕迹：此前这里是静默
	// continue，线上表现成「运维进程根本没起来」，日志里一个字都没有
	// （2026-11-16 排查耗掉半小时）。token/secret 解不开是换过 secretbox key
	// 的典型症状，只有日志能看出来。
	logSkip := func(rc, why string) {
		if rc == chosenOpsRC {
			s.logger.Warn("rongcloud: chosen ops node has no usable credential",
				"agent_rc", rc, "reason", why)
		}
	}
	for _, n := range nodes {
		if n.ID == machineNode.ID {
			continue // the machine node itself is not an agent target
		}
		if !n.AiType.Valid || n.AiType.String == "" {
			continue
		}
		if n.AiType.String == OpsAgentType && chosenOpsRC != "" && n.RongcloudUserID != chosenOpsRC {
			continue
		}
		var token []byte
		if !hasShared {
			rcUser, err := s.queries.GetRongCloudUserByRongCloudID(ctx, n.RongcloudUserID)
			if err != nil || !rcUser.TokenEncrypted.Valid || s.box == nil {
				logSkip(n.RongcloudUserID, "rongcloud user row or token missing")
				continue
			}
			tokenSealed, err := base64.StdEncoding.DecodeString(rcUser.TokenEncrypted.String)
			if err != nil {
				logSkip(n.RongcloudUserID, "token is not base64")
				continue
			}
			token, err = s.box.Open(tokenSealed)
			if err != nil {
				logSkip(n.RongcloudUserID, "token cannot be decrypted")
				continue
			}
		}
		device, err := s.queries.GetRongCloudDeviceByNodeID(ctx, n.ID)
		if err != nil || !device.CredentialID.Valid || !device.CredentialSecretEncrypted.Valid {
			logSkip(n.RongcloudUserID, "device credential missing")
			continue
		}
		secretSealed, err := base64.StdEncoding.DecodeString(device.CredentialSecretEncrypted.String)
		if err != nil {
			logSkip(n.RongcloudUserID, "device secret is not base64")
			continue
		}
		deviceSecret, err := s.box.Open(secretSealed)
		if err != nil {
			logSkip(n.RongcloudUserID, "device secret cannot be decrypted")
			continue
		}
		cred := MachineAgentCredential{
			Agent:         n.AiType.String,
			NodeID:        n.NodeID,
			RongCloudUser: n.RongcloudUserID,
			AgentTargetID: n.RongcloudUserID,
			Token:         string(token),
			CredentialID:  device.CredentialID.String,
			DeviceSecret:  string(deviceSecret),
			MachineID:     machineID,
		}
		if hasShared {
			// 用户、各机器上的 agent 与 ops 全部使用同一个用户账号登录；
			// 区分谁是谁靠消息 envelope 的 machineId + agent + sessionId。
			cred.RongCloudUser = sharedUserID
			cred.Token = sharedToken
			cred.UnifiedAccount = true
		}
		if n.AiType.String == OpsAgentType {
			if owner, perAgent := classifyOpsRCUser(n.RongcloudUserID, agentRCs); perAgent {
				cred.OpsFor = owner
			}
		}
		creds = append(creds, cred)
	}
	return creds, nil
}

// VerifyMachineDeviceCredential 校验机器节点 device credential，返回已认证的机器节点。
// 供 handler 在绑定/预装前先确认凭据，再做套餐配额检查，避免无效凭据也能读到配额错误。
func (s *NodeService) VerifyMachineDeviceCredential(ctx context.Context, machineNodeIDText, credentialID, secret string) (db.RongcloudNode, error) {
	if s.queries == nil {
		return db.RongcloudNode{}, errors.New("rongcloud: database not configured")
	}
	machineNode, err := s.queries.GetRongCloudNodeByNodeID(ctx, machineNodeIDText)
	if err != nil {
		return db.RongcloudNode{}, ErrInvalidDeviceCredential
	}
	machineDevice, err := s.queries.GetRongCloudDeviceByNodeAndCredential(ctx, db.GetRongCloudDeviceByNodeAndCredentialParams{
		NodeID:       machineNode.ID,
		CredentialID: pgtype.Text{String: credentialID, Valid: credentialID != ""},
	})
	if err != nil {
		return db.RongcloudNode{}, ErrInvalidDeviceCredential
	}
	if !machineDevice.CredentialSecretEncrypted.Valid || s.box == nil {
		return db.RongcloudNode{}, ErrInvalidDeviceCredential
	}
	sealed, err := base64.StdEncoding.DecodeString(machineDevice.CredentialSecretEncrypted.String)
	if err != nil {
		return db.RongcloudNode{}, ErrInvalidDeviceCredential
	}
	plain, err := s.box.Open(sealed)
	if err != nil || !hmac.Equal([]byte(plain), []byte(secret)) {
		return db.RongcloudNode{}, ErrInvalidDeviceCredential
	}
	return machineNode, nil
}

// UnbindMachineByDeviceCredential lets a paired device retire itself with the
// machine device credential (the same authentication the bind endpoint uses):
// every bound agent node plus the per-machine infrastructure node is unbound
// (friend edges dropped, local rows deleted) and the enrolled device credential
// rows are marked deleted. The owner is derived from the claim projection, so
// unclaimed machines still unbind cleanly. No RongCloud account is
// deactivated: re-pairing reuses the same ids.
func (s *NodeService) UnbindMachineByDeviceCredential(ctx context.Context, machineNodeIDText, credentialID, secret string) ([]string, error) {
	if s.queries == nil {
		return nil, errors.New("rongcloud: database not configured")
	}
	machineNode, err := s.VerifyMachineDeviceCredential(ctx, machineNodeIDText, credentialID, secret)
	if err != nil {
		return nil, err
	}
	machineID := machineNode.MachineID
	if machineID == "" {
		machineID = strings.TrimPrefix(machineNode.RongcloudUserID, "rc_node_")
	}
	if machineID == "" {
		return nil, fmt.Errorf("rongcloud: machine node has no machine identity")
	}
	nodes, err := s.queries.ListRongCloudNodesByMachineID(ctx, machineID)
	if err != nil {
		return nil, fmt.Errorf("rongcloud: list machine nodes: %w", err)
	}
	owner := ""
	if machineNode.ClaimedByUserID.Valid {
		owner = strings.TrimSpace(machineNode.ClaimedByUserID.String)
	}
	if owner == "" {
		for _, n := range nodes {
			if n.ClaimedByUserID.Valid && strings.TrimSpace(n.ClaimedByUserID.String) != "" {
				owner = strings.TrimSpace(n.ClaimedByUserID.String)
				break
			}
		}
	}
	unbound := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if err := s.UnbindNode(ctx, n, owner); err != nil {
			return nil, fmt.Errorf("rongcloud: unbind node %s: %w", n.NodeID, err)
		}
		if n.NodeID != "" {
			unbound = append(unbound, n.NodeID)
		}
	}
	// Mark every enrolled device credential for this machine as deleted so the
	// credential can never bind or fetch nodes again, even if the local
	// credentials.json survived (a copied backup, a restored machine).
	device, err := s.queries.GetRongCloudDeviceByNodeID(ctx, machineNode.ID)
	if err == nil && device.CredentialID.Valid {
		if err := s.queries.DeleteRongCloudDevice(ctx, device.ID); err != nil {
			return nil, fmt.Errorf("rongcloud: delete device credential: %w", err)
		}
	}
	return unbound, nil
}
