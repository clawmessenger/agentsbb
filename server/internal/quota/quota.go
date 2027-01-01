// Package quota 实现用户级三类资源（讨论组/群聊/聊天室）的创建配额。
//
// 模型（拍板项）：
//   - 取值语义：-1=不限，0=禁止，N=上限，NULL=跟随套餐/内置默认；
//   - 优先级：claw_im_user_quota 按用户覆盖 > claw_im_plan 套餐 > 内置默认（3/5/1）；
//   - 计数口径：房主名下 status='active' 的对应类型房间（群镜像无 status 列，解散即
//     物理删行）；讨论组不双计 chatroom；configuring 半成品计入，GC 删房自动释放；
//   - 并发防超建：Check 在事务内先取 pg_advisory_xact_lock(hashtext(user_id))，
//     把「查上限 + 数用量」临界区串行化。融云 API 调用在锁外（创建链路无法整包
//     进一个 DB 事务），失败走既有幂等回滚。
//
// 键域：统一用 rc 用户 id（claw_im_users.user_id，即融云 TEXT id）。
package quota

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// 资源类别。与 QUOTA_EXCEEDED 错误的 data.kind 取值一致（前后端契约）。
type Kind string

const (
	KindDiscussion Kind = "discussion"
	KindGroup      Kind = "group"
	KindChatroom   Kind = "chatroom"
)

// 内置默认配额（拍板项：讨论组 3 / 群聊 5 / 聊天室 1）。改动需改码重启。
const (
	DefaultDiscussionLimit      = 3
	DefaultGroupLimit           = 5
	DefaultChatroomLimit        = 1
	DefaultMaxDevices           = -1
	DefaultMaxRoundtableMembers = -1
)

// CodeQuotaExceeded 是超限错误的对外错误码（命令通道 code=429 / REST 429）。
const CodeQuotaExceeded = "QUOTA_EXCEEDED"

// Limits 是三类资源的最终生效上限（-1/0/N，已按优先级解析完毕）。
type Limits struct {
	DiscussionLimit int `json:"discussion_limit"`
	GroupLimit      int `json:"group_limit"`
	ChatroomLimit   int `json:"chatroom_limit"`
	// MaxDevices 是同时接入设备数上限（-1 不限 / 0 禁止 / N 上限）。
	MaxDevices int `json:"max_devices"`
	// MaxRoundtableMembers 是单个圆桌讨论组的 AI 参与角色数上限（主持人另计）。
	MaxRoundtableMembers int `json:"max_roundtable_members"`
}

// PlanInfo 是用户当前生效套餐的完整配置（管理后台按套餐维护）。
type PlanInfo struct {
	ID          int    `json:"id"`
	Name        string `json:"name"`
	TierID      string `json:"tier_id"`
	Description string `json:"description"`
	Limits      Limits `json:"limits"`
	Recommended bool   `json:"recommended"`
	SortOrder   int    `json:"sort_order"`
	IsDefault   bool   `json:"is_default"`
}

func defaultLimits() Limits {
	return Limits{
		DiscussionLimit:      DefaultDiscussionLimit,
		GroupLimit:           DefaultGroupLimit,
		ChatroomLimit:        DefaultChatroomLimit,
		MaxDevices:           DefaultMaxDevices,
		MaxRoundtableMembers: DefaultMaxRoundtableMembers,
	}
}

// OverrideLimits 是按用户覆盖的写入形态：指针为 nil 表示「清除覆盖，跟随默认」。
type OverrideLimits struct {
	DiscussionLimit *int `json:"discussion_limit"`
	GroupLimit      *int `json:"group_limit"`
	ChatroomLimit   *int `json:"chatroom_limit"`
}

// KindUsage 是一类资源的用量视图。Remaining 为 -1 表示不限。
type KindUsage struct {
	Limit     int `json:"limit"`
	Used      int `json:"used"`
	Remaining int `json:"remaining"`
}

// Usage 是三类资源的用量汇总（GET /api/quota/me 的 data 形状）。
type Usage struct {
	Discussion KindUsage `json:"discussion"`
	Group      KindUsage `json:"group"`
	Chatroom   KindUsage `json:"chatroom"`
}

// Error 是配额超限错误。Code 恒为 QUOTA_EXCEEDED，Kind/Limit/Used 透传给前端
// 渲染「当前用量/上限」提示。
type Error struct {
	Kind  string
	Limit int
	Used  int
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: kind=%s limit=%d used=%d", CodeQuotaExceeded, e.Kind, e.Limit, e.Used)
}

// Code 返回对外错误码。
func (e *Error) Code() string { return CodeQuotaExceeded }

// Data 返回透传给前端的结构化字段（命令通道 commandResult.data）。
func (e *Error) Data() map[string]interface{} {
	return map[string]interface{}{"kind": e.Kind, "limit": e.Limit, "used": e.Used}
}

// Service 是配额服务。持有连接池是因为 Check 需要在事务内取 advisory lock
// （sqlc 的 Queries 不持有事务，临界区必须由这里组）。
type Service struct {
	pool *pgxpool.Pool
}

// New 构造配额服务。pool 为 nil 时所有方法退化为「放行 + 零用量」
// （融云集成未装配的部署不引入新失败面）。
func New(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool}
}

// ResolvePlanInfo 读取用户当前生效套餐（用户 plan_id 指向的启用中套餐；
// 缺省回落默认套餐；都没有时回落内置默认）。每次实时查库，无缓存。
// rowQuerier 抽象能执行单行查询的对象：*pgxpool.Pool 与事务 pgx.Tx 都满足。
// Check 传入事务（tx），避免已持有事务连接时再向连接池申请第二条连接。
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Service) ResolvePlanInfo(ctx context.Context, userID string) (PlanInfo, error) {
	fallback := PlanInfo{Name: "免费版", Limits: defaultLimits()}
	if s.pool == nil || userID == "" {
		return fallback, nil
	}
	return s.resolvePlanInfo(ctx, s.pool, userID)
}

func (s *Service) resolvePlanInfo(ctx context.Context, q rowQuerier, userID string) (PlanInfo, error) {
	fallback := PlanInfo{Name: "免费版", Limits: defaultLimits()}
	scan := func(row pgx.Row) (PlanInfo, error) {
		var info PlanInfo
		err := row.Scan(
			&info.ID, &info.Name, &info.TierID, &info.Description,
			&info.Limits.DiscussionLimit, &info.Limits.GroupLimit, &info.Limits.ChatroomLimit,
			&info.Limits.MaxDevices, &info.Limits.MaxRoundtableMembers,
			&info.Recommended, &info.SortOrder, &info.IsDefault,
		)
		return info, err
	}
	row := q.QueryRow(ctx, `
		SELECT p.id, p.name, COALESCE(p.tier_id, ''), p.description,
		       p.discussion_limit, p.group_limit, p.chatroom_limit,
		       p.max_devices, p.max_roundtable_members,
		       p.recommended, p.sort_order, p.is_default
		FROM claw_im_users u
		JOIN claw_im_plan p ON p.id = u.plan_id
		WHERE u.user_id = $1 AND p.status = 'active'`, userID)
	info, err := scan(row)
	if err == nil {
		return info, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return fallback, fmt.Errorf("quota: resolve plan for %s: %w", userID, err)
	}
	row = q.QueryRow(ctx, `
		SELECT id, name, COALESCE(tier_id, ''), description,
		       discussion_limit, group_limit, chatroom_limit,
		       max_devices, max_roundtable_members,
		       recommended, sort_order, is_default
		FROM claw_im_plan
		WHERE is_default AND status = 'active'
		LIMIT 1`)
	info, err = scan(row)
	if err == nil {
		return info, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return fallback, nil
	}
	return fallback, fmt.Errorf("quota: resolve default plan: %w", err)
}

// Resolve 解析用户的最终生效上限：按用户覆盖 > 套餐 > 内置默认。
func (s *Service) Resolve(ctx context.Context, userID string) (Limits, error) {
	if s.pool == nil {
		return s.resolve(ctx, nil, nil, userID)
	}
	return s.resolve(ctx, db.New(s.pool), s.pool, userID)
}

// resolve 在给定查询器上解析上限。Check 传入事务绑定的 queries 与 tx，避免在已持有
// 事务连接时再向连接池申请第二条连接（小连接池并发下会自锁）。
func (s *Service) resolve(ctx context.Context, queries *db.Queries, q rowQuerier, userID string) (Limits, error) {
	limits := defaultLimits()
	if q == nil || userID == "" {
		return limits, nil
	}
	if plan, err := s.resolvePlanInfo(ctx, q, userID); err == nil {
		limits = plan.Limits
	}
	if queries == nil {
		return limits, nil
	}
	// 覆盖层：非 NULL 的列压过套餐/默认。
	override, err := queries.GetClawIMUserQuota(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return limits, nil
		}
		return Limits{}, fmt.Errorf("quota: resolve override for %s: %w", userID, err)
	}
	if override.DiscussionLimit.Valid {
		limits.DiscussionLimit = int(override.DiscussionLimit.Int32)
	}
	if override.GroupLimit.Valid {
		limits.GroupLimit = int(override.GroupLimit.Int32)
	}
	if override.ChatroomLimit.Valid {
		limits.ChatroomLimit = int(override.ChatroomLimit.Int32)
	}
	return limits, nil
}

// CountDevices 统计用户已接入的设备台数：按机器去重（同一台机器绑定多个
// agent 只算 1 台），不含内置运维节点与机器主节点。
func (s *Service) CountDevices(ctx context.Context, userID string) (int, error) {
	if s.pool == nil || userID == "" {
		return 0, nil
	}
	return s.countDevices(ctx, s.pool, userID)
}

func (s *Service) countDevices(ctx context.Context, q rowQuerier, userID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `
		SELECT COUNT(DISTINCT CASE
			WHEN machine_id IS NOT NULL AND machine_id <> '' THEN machine_id
			ELSE rongcloud_user_id
		END)::int
		FROM rongcloud_node
		WHERE claimed_by_user_id = $1
		  AND ai_type IS NOT NULL AND ai_type <> '' AND ai_type <> 'ops'`, userID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("quota: count devices for %s: %w", userID, err)
	}
	return n, nil
}

// CheckDeviceBind 校验用户能否接入一台新设备：已在本人名下的同一台机器
// （重绑 / 补绑 agent）直接放行；新设备按套餐 max_devices 校验。
func (s *Service) CheckDeviceBind(ctx context.Context, userID, machineID string) *Error {
	if s.pool == nil || userID == "" {
		return nil
	}
	// 用事务 + advisory lock 把「已接入机器数 + 套餐上限」串行化，避免两台
	// 设备并发绑定同时读到旧用量而超额。
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil
	}
	defer func() { _ = tx.Rollback(ctx) }()
	queries := db.New(s.pool).WithTx(tx)
	if err := queries.AdvisoryLockClawIMUserQuota(ctx, userID); err != nil {
		return nil
	}
	limits, err := s.resolve(ctx, queries, tx, userID)
	if err != nil || limits.MaxDevices < 0 {
		return nil
	}
	used, err := s.countDevices(ctx, tx, userID)
	if err != nil {
		return nil
	}
	if limits.MaxDevices == 0 {
		return &Error{Kind: "device", Limit: 0, Used: used}
	}
	if machineID != "" {
		var owns bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM rongcloud_node
				WHERE claimed_by_user_id = $1 AND machine_id = $2
				  AND ai_type IS NOT NULL AND ai_type <> '' AND ai_type <> 'ops'
			)`, userID, machineID).Scan(&owns); err == nil && owns {
			return nil
		}
	}
	if used >= limits.MaxDevices {
		return &Error{Kind: "device", Limit: limits.MaxDevices, Used: used}
	}
	return nil
}

// CheckRoundtableMembers 校验单个圆桌讨论组的 AI 角色数是否超过当前套餐上限。
// 主持人由系统单独承担，不计入角色数；上限为 -1 时不限制。
func (s *Service) CheckRoundtableMembers(ctx context.Context, userID string, count int) *Error {
	if s.pool == nil || userID == "" {
		return nil
	}
	limits, err := s.Resolve(ctx, userID)
	if err != nil || limits.MaxRoundtableMembers < 0 {
		return nil
	}
	if count > limits.MaxRoundtableMembers {
		return &Error{Kind: "roundtable", Limit: limits.MaxRoundtableMembers, Used: count}
	}
	return nil
}

// limitFor 取某类资源的生效上限。
func (l Limits) limitFor(kind Kind) int {
	switch kind {
	case KindDiscussion:
		return l.DiscussionLimit
	case KindGroup:
		return l.GroupLimit
	default:
		return l.ChatroomLimit
	}
}

// count 数一类资源的当前用量（计数口径见包注释）。
func (s *Service) count(ctx context.Context, queries *db.Queries, userID string, kind Kind) (int, error) {
	var n int64
	var err error
	switch kind {
	case KindDiscussion:
		n, err = queries.CountActiveDiscussionChatroomsByOwnerRcID(ctx, userID)
	case KindGroup:
		n, err = queries.CountOwnedGroupsByOwnerID(ctx, userID)
	case KindChatroom:
		n, err = queries.CountActivePlainChatroomsByOwnerRcID(ctx, userID)
	default:
		return 0, fmt.Errorf("quota: unknown kind %q", kind)
	}
	if err != nil {
		return 0, fmt.Errorf("quota: count %s for %s: %w", kind, userID, err)
	}
	return int(n), nil
}

// Usage 返回三类资源的 limit/used/remaining（未登录/未装配场景由调用方拦截）。
func (s *Service) Usage(ctx context.Context, userID string) (Usage, error) {
	limits, err := s.Resolve(ctx, userID)
	if err != nil {
		return Usage{}, err
	}
	usage := Usage{}
	if s.pool == nil || userID == "" {
		usage.Discussion = kindUsage(limits.DiscussionLimit, 0)
		usage.Group = kindUsage(limits.GroupLimit, 0)
		usage.Chatroom = kindUsage(limits.ChatroomLimit, 0)
		return usage, nil
	}
	queries := db.New(s.pool)
	for _, kind := range []Kind{KindDiscussion, KindGroup, KindChatroom} {
		used, cErr := s.count(ctx, queries, userID, kind)
		if cErr != nil {
			return Usage{}, cErr
		}
		switch kind {
		case KindDiscussion:
			usage.Discussion = kindUsage(limits.DiscussionLimit, used)
		case KindGroup:
			usage.Group = kindUsage(limits.GroupLimit, used)
		case KindChatroom:
			usage.Chatroom = kindUsage(limits.ChatroomLimit, used)
		}
	}
	return usage, nil
}

func kindUsage(limit, used int) KindUsage {
	remaining := limit - used
	if limit < 0 {
		remaining = -1
	} else if remaining < 0 {
		remaining = 0
	}
	return KindUsage{Limit: limit, Used: used, Remaining: remaining}
}

// Check 校验用户能否再建一个 kind 类资源：放行返回 nil，超限返回 *Error。
// limit=-1 不限直接放行；limit=0 禁止；否则 used >= limit 即超限。
//
// 临界区用 pg_advisory_xact_lock(hashtext(userID)) 串行化：同一用户的并发创建
// 在「查上限 + 数用量」期间互斥，不超发。锁随事务提交/回滚自动释放。
func (s *Service) Check(ctx context.Context, userID string, kind Kind) *Error {
	if s.pool == nil || userID == "" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		// 数据库不可用时不引入新失败面：放行并记不到日志是这里拿不到 logger 的
		// 代价；创建链路本身的 DB 写入会紧跟着失败并如实报错。
		return nil
	}
	defer func() { _ = tx.Rollback(ctx) }()
	queries := db.New(s.pool).WithTx(tx)
	if err := queries.AdvisoryLockClawIMUserQuota(ctx, userID); err != nil {
		return nil
	}
	limits, err := s.resolve(ctx, queries, tx, userID)
	if err != nil {
		return nil
	}
	limit := limits.limitFor(kind)
	if limit < 0 {
		return nil
	}
	used, err := s.count(ctx, queries, userID, kind)
	if err != nil {
		return nil
	}
	if used >= limit {
		return &Error{Kind: string(kind), Limit: limit, Used: used}
	}
	return nil
}

// UpsertOverride 保存管理端的按用户覆盖（三类整体写入，nil=清除该类的覆盖）。
// updated_by 落管理员 id（最小审计）。
func (s *Service) UpsertOverride(ctx context.Context, userID string, limits OverrideLimits, adminID string) error {
	if s.pool == nil {
		return errors.New("quota: database not available")
	}
	row, err := db.New(s.pool).UpsertClawIMUserQuota(ctx, db.UpsertClawIMUserQuotaParams{
		UserID:          userID,
		DiscussionLimit: int4OrNull(limits.DiscussionLimit),
		GroupLimit:      int4OrNull(limits.GroupLimit),
		ChatroomLimit:   int4OrNull(limits.ChatroomLimit),
		UpdatedBy:       adminID,
	})
	_ = row
	if err != nil {
		return fmt.Errorf("quota: upsert override for %s: %w", userID, err)
	}
	return nil
}

// GetOverride 读取按用户覆盖行（管理端 GET 用）；无覆盖时 found=false。
func (s *Service) GetOverride(ctx context.Context, userID string) (OverrideLimits, bool, error) {
	if s.pool == nil {
		return OverrideLimits{}, false, errors.New("quota: database not available")
	}
	row, err := db.New(s.pool).GetClawIMUserQuota(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return OverrideLimits{}, false, nil
	}
	if err != nil {
		return OverrideLimits{}, false, fmt.Errorf("quota: get override for %s: %w", userID, err)
	}
	return OverrideLimits{
		DiscussionLimit: int4Ptr(row.DiscussionLimit),
		GroupLimit:      int4Ptr(row.GroupLimit),
		ChatroomLimit:   int4Ptr(row.ChatroomLimit),
	}, true, nil
}

func int4OrNull(v *int) pgtype.Int4 {
	if v == nil {
		return pgtype.Int4{}
	}
	return pgtype.Int4{Int32: int32(*v), Valid: true}
}

func int4Ptr(v pgtype.Int4) *int {
	if !v.Valid {
		return nil
	}
	out := int(v.Int32)
	return &out
}
