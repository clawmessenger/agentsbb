package quota

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// ReconcileItem 是降级后需要用户选择保留/解散的一项自有资源。
type ReconcileItem struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	ConversationKind string `json:"conversation_kind,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
}

// ReconcileCategory 是某一类自有资源超出当前套餐额度的可处理明细。
type ReconcileCategory struct {
	Limit  int             `json:"limit"`
	Used   int             `json:"used"`
	Excess int             `json:"excess"`
	Items  []ReconcileItem `json:"items"`
}

// ReconcileRole 是可从圆桌讨论组中移除的普通 AI 角色（不含主持人）。
type ReconcileRole struct {
	MemberID string `json:"member_id"`
	NodeID   string `json:"node_id"`
	RoleName string `json:"role_name"`
	Nickname string `json:"nickname"`
}

// ReconcileRoundtable 是圆桌角色数超过当前套餐上限的讨论组。
type ReconcileRoundtable struct {
	ChatroomID   string          `json:"chatroom_id"`
	DiscussionID string          `json:"discussion_id,omitempty"`
	Name         string          `json:"name"`
	Limit        int             `json:"limit"`
	Used         int             `json:"used"`
	Excess       int             `json:"excess"`
	Roles        []ReconcileRole `json:"roles"`
}

// ReconcileDeviceNode 是一台机器上已绑定的一个智能体节点。
type ReconcileDeviceNode struct {
	NodeID string `json:"node_id"`
	AIType string `json:"ai_type"`
	Name   string `json:"name"`
}

// ReconcileDeviceItem 是一台按 machine_id 去重的已绑定设备，整机解除绑定。
type ReconcileDeviceItem struct {
	ID    string                `json:"id"`
	Name  string                `json:"name"`
	Nodes []ReconcileDeviceNode `json:"nodes"`
}

// ReconcileDevices 是超出当前套餐设备数量上限的可选设备明细。
type ReconcileDevices struct {
	Limit  int                   `json:"limit"`
	Used   int                   `json:"used"`
	Excess int                   `json:"excess"`
	Items  []ReconcileDeviceItem `json:"items"`
}

// Reconcile 是 GET /api/quota/me 返回的降级待处理状态。
// Required=false 时其余字段省略；前端据此展示选择解散/移除的引导。
type Reconcile struct {
	Required    bool                  `json:"required"`
	Devices     *ReconcileDevices     `json:"devices,omitempty"`
	Group       *ReconcileCategory    `json:"group,omitempty"`
	Discussion  *ReconcileCategory    `json:"discussion,omitempty"`
	Chatroom    *ReconcileCategory    `json:"chatroom,omitempty"`
	Roundtables []ReconcileRoundtable `json:"roundtables,omitempty"`
}

func formatReconcileTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func (s *Service) ownedGroupItems(ctx context.Context, userID string) ([]ReconcileItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT group_id, group_name, created_at
		FROM rongcloud_group
		WHERE owner_id = $1
		ORDER BY created_at DESC, group_id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("quota: list groups for %s: %w", userID, err)
	}
	defer rows.Close()
	items := make([]ReconcileItem, 0, 8)
	for rows.Next() {
		var id, name string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &createdAt); err != nil {
			return nil, fmt.Errorf("quota: scan group reconcile item: %w", err)
		}
		items = append(items, ReconcileItem{
			ID: id, Name: name, CreatedAt: formatReconcileTime(createdAt),
		})
	}
	return items, rows.Err()
}

func (s *Service) ownedDeviceItems(ctx context.Context, userID string) ([]ReconcileDeviceItem, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT COALESCE(n.machine_id, ''), n.rongcloud_user_id, n.node_id,
		       COALESCE(n.ai_type, ''), COALESCE(u.name, '')
		FROM rongcloud_node n
		LEFT JOIN rongcloud_user u ON u.rongcloud_user_id = n.rongcloud_user_id
		WHERE n.claimed_by_user_id = $1
		  AND n.ai_type IS NOT NULL AND n.ai_type <> '' AND n.ai_type <> 'ops'
		ORDER BY n.updated_at DESC, n.node_id ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("quota: list devices for %s: %w", userID, err)
	}
	defer rows.Close()
	order := make([]string, 0, 4)
	items := make(map[string]*ReconcileDeviceItem)
	for rows.Next() {
		var machineID, rongcloudUserID, nodeID, aiType, name string
		if err := rows.Scan(&machineID, &rongcloudUserID, &nodeID, &aiType, &name); err != nil {
			return nil, fmt.Errorf("quota: scan device reconcile item: %w", err)
		}
		machineKey := strings.TrimSpace(machineID)
		if machineKey == "" {
			machineKey = rongcloudUserID
		}
		if machineKey == "" {
			continue
		}
		item := items[machineKey]
		if item == nil {
			item = &ReconcileDeviceItem{ID: machineKey, Nodes: make([]ReconcileDeviceNode, 0, 2)}
			items[machineKey] = item
			order = append(order, machineKey)
		}
		displayName := strings.TrimSpace(name)
		if displayName == "" {
			displayName = strings.TrimSpace(aiType)
		}
		if displayName == "" {
			displayName = nodeID
		}
		item.Nodes = append(item.Nodes, ReconcileDeviceNode{
			NodeID: nodeID, AIType: aiType, Name: displayName,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ReconcileDeviceItem, 0, len(order))
	for _, key := range order {
		item := items[key]
		names := make([]string, 0, len(item.Nodes))
		seen := make(map[string]bool)
		for _, node := range item.Nodes {
			if node.Name == "" || seen[node.Name] {
				continue
			}
			seen[node.Name] = true
			names = append(names, node.Name)
		}
		item.Name = strings.Join(names, "、")
		if item.Name == "" {
			item.Name = item.ID
		}
		out = append(out, *item)
	}
	return out, nil
}

func (s *Service) ownedRoomItems(ctx context.Context, userID string, discussion bool) ([]ReconcileItem, error) {
	kindCond := "COALESCE(c.conversation_kind, 'chatroom') <> 'discussion'"
	kind := "chatroom"
	if discussion {
		kindCond = "c.conversation_kind = 'discussion'"
		kind = "discussion"
	}
	rows, err := s.pool.Query(ctx, `
		SELECT c.rongcloud_chatroom_id, c.name, c.created_at
		FROM rongcloud_chatroom c
		JOIN rongcloud_user u ON u.id = c.owner_user_id
		WHERE u.rongcloud_user_id = $1
		  AND c.status = 'active'
		  AND `+kindCond+`
		ORDER BY c.created_at DESC, c.rongcloud_chatroom_id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("quota: list %ss for %s: %w", kind, userID, err)
	}
	defer rows.Close()
	items := make([]ReconcileItem, 0, 8)
	for rows.Next() {
		var id, name string
		var createdAt time.Time
		if err := rows.Scan(&id, &name, &createdAt); err != nil {
			return nil, fmt.Errorf("quota: scan %s reconcile item: %w", kind, err)
		}
		items = append(items, ReconcileItem{
			ID: id, Name: name, ConversationKind: kind, CreatedAt: formatReconcileTime(createdAt),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Service) overLimitRoundtables(ctx context.Context, userID string, limit int) ([]ReconcileRoundtable, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.rongcloud_chatroom_id, c.name, COALESCE(d.discussion_id, ''),
		       m.member_id, COALESCE(n.node_id, ''), COALESCE(m.role_name, ''), COALESCE(m.nickname, '')
		FROM rongcloud_chatroom c
		JOIN rongcloud_user u ON u.id = c.owner_user_id
		LEFT JOIN LATERAL (
			SELECT discussion_id FROM rongcloud_discussion
			WHERE chatroom_id = c.rongcloud_chatroom_id
			ORDER BY created_at DESC
			LIMIT 1
		) d ON true
		JOIN rongcloud_chatroom_member m
		  ON m.chatroom_id = c.id
		 AND m.member_type = 'ai'
		 AND m.enabled
		 AND m.member_id IS NOT NULL AND m.member_id <> ''
		 AND (c.host_node_id IS NULL OR m.node_id IS DISTINCT FROM c.host_node_id)
		LEFT JOIN rongcloud_node n ON n.id = m.node_id
		WHERE u.rongcloud_user_id = $1
		  AND c.status = 'active'
		  AND c.conversation_kind = 'discussion'
		ORDER BY c.created_at DESC, c.rongcloud_chatroom_id, m.speaking_order ASC NULLS LAST, m.created_at ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("quota: list roundtable roles for %s: %w", userID, err)
	}
	defer rows.Close()
	order := make([]string, 0, 4)
	rooms := make(map[string]*ReconcileRoundtable)
	for rows.Next() {
		var chatroomID, name, discussionID, memberID, nodeID, roleName, nickname string
		if err := rows.Scan(&chatroomID, &name, &discussionID, &memberID, &nodeID, &roleName, &nickname); err != nil {
			return nil, fmt.Errorf("quota: scan roundtable reconcile item: %w", err)
		}
		room := rooms[chatroomID]
		if room == nil {
			room = &ReconcileRoundtable{
				ChatroomID: chatroomID, DiscussionID: discussionID, Name: name,
				Limit: limit, Roles: make([]ReconcileRole, 0, 4),
			}
			rooms[chatroomID] = room
			order = append(order, chatroomID)
		}
		room.Roles = append(room.Roles, ReconcileRole{
			MemberID: memberID, NodeID: nodeID, RoleName: roleName, Nickname: nickname,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ReconcileRoundtable, 0)
	for _, id := range order {
		room := rooms[id]
		room.Used = len(room.Roles)
		if room.Used > limit {
			room.Excess = room.Used - limit
			out = append(out, *room)
		}
	}
	return out, nil
}

// Reconcile 实时计算用户是否因套餐降级而超出自有资源额度。
// 只读；用户需要自己选择解散哪些群聊/讨论组/聊天室、移除哪些圆桌角色。
func (s *Service) Reconcile(ctx context.Context, userID string) (Reconcile, error) {
	result := Reconcile{}
	if s.pool == nil || userID == "" {
		return result, nil
	}
	limits, err := s.Resolve(ctx, userID)
	if err != nil {
		return result, err
	}
	usage, err := s.Usage(ctx, userID)
	if err != nil {
		return result, err
	}
	if limits.MaxDevices >= 0 {
		used, cErr := s.CountDevices(ctx, userID)
		if cErr != nil {
			return result, cErr
		}
		if used > limits.MaxDevices {
			items, listErr := s.ownedDeviceItems(ctx, userID)
			if listErr != nil {
				return result, listErr
			}
			result.Devices = &ReconcileDevices{
				Limit: limits.MaxDevices, Used: used,
				Excess: used - limits.MaxDevices, Items: items,
			}
		}
	}
	if limits.GroupLimit >= 0 && usage.Group.Used > limits.GroupLimit {
		items, listErr := s.ownedGroupItems(ctx, userID)
		if listErr != nil {
			return result, listErr
		}
		result.Group = &ReconcileCategory{
			Limit: limits.GroupLimit, Used: usage.Group.Used,
			Excess: usage.Group.Used - limits.GroupLimit, Items: items,
		}
	}
	if limits.DiscussionLimit >= 0 && usage.Discussion.Used > limits.DiscussionLimit {
		items, listErr := s.ownedRoomItems(ctx, userID, true)
		if listErr != nil {
			return result, listErr
		}
		result.Discussion = &ReconcileCategory{
			Limit: limits.DiscussionLimit, Used: usage.Discussion.Used,
			Excess: usage.Discussion.Used - limits.DiscussionLimit, Items: items,
		}
	}
	if limits.ChatroomLimit >= 0 && usage.Chatroom.Used > limits.ChatroomLimit {
		items, listErr := s.ownedRoomItems(ctx, userID, false)
		if listErr != nil {
			return result, listErr
		}
		result.Chatroom = &ReconcileCategory{
			Limit: limits.ChatroomLimit, Used: usage.Chatroom.Used,
			Excess: usage.Chatroom.Used - limits.ChatroomLimit, Items: items,
		}
	}
	if limits.MaxRoundtableMembers >= 0 {
		roundtables, listErr := s.overLimitRoundtables(ctx, userID, limits.MaxRoundtableMembers)
		if listErr != nil {
			return result, listErr
		}
		result.Roundtables = roundtables
	}
	result.Required = result.Devices != nil || result.Group != nil || result.Discussion != nil ||
		result.Chatroom != nil || len(result.Roundtables) > 0
	return result, nil
}

// CountRoomRoundtableRoles 统计一个讨论组里启用的普通 AI 角色数（不含主持人）。
func (s *Service) CountRoomRoundtableRoles(ctx context.Context, ownerUserID, chatroomRCID string) (int, error) {
	if s.pool == nil || ownerUserID == "" || chatroomRCID == "" {
		return 0, nil
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT COUNT(*)::int
		FROM rongcloud_chatroom c
		JOIN rongcloud_user u ON u.id = c.owner_user_id
		JOIN rongcloud_chatroom_member m
		  ON m.chatroom_id = c.id
		 AND m.member_type = 'ai'
		 AND m.enabled
		 AND m.member_id IS NOT NULL AND m.member_id <> ''
		 AND (c.host_node_id IS NULL OR m.node_id IS DISTINCT FROM c.host_node_id)
		WHERE u.rongcloud_user_id = $1
		  AND c.rongcloud_chatroom_id = $2
		  AND c.status = 'active'
		  AND c.conversation_kind = 'discussion'`, ownerUserID, chatroomRCID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("quota: count roundtable roles for %s: %w", chatroomRCID, err)
	}
	return n, nil
}

// CheckRoomAccess 判断一个既有群聊 / 讨论组 / 聊天室是否因房主超出套餐而不可用。
// 这里用 used > limit（而非创建时的 used >= limit）：恰好用完额度不影响存量资源，
// 只有降级/后台调低上限后才需要用户回收资源。
func (s *Service) CheckRoomAccess(ctx context.Context, ownerUserID string, kind Kind, chatroomRCID string) *Error {
	if s.pool == nil || ownerUserID == "" {
		return nil
	}
	limits, err := s.Resolve(ctx, ownerUserID)
	if err != nil {
		return nil
	}
	queries := db.New(s.pool)
	if limit := limits.limitFor(kind); limit >= 0 {
		used, cErr := s.count(ctx, queries, ownerUserID, kind)
		if cErr == nil && used > limit {
			return &Error{Kind: string(kind), Limit: limit, Used: used}
		}
	}
	if kind == KindDiscussion && limits.MaxRoundtableMembers >= 0 && chatroomRCID != "" {
		used, cErr := s.CountRoomRoundtableRoles(ctx, ownerUserID, chatroomRCID)
		if cErr == nil && used > limits.MaxRoundtableMembers {
			return &Error{Kind: "roundtable", Limit: limits.MaxRoundtableMembers, Used: used}
		}
	}
	return nil
}

// pgxRowQuerier 仅用于编译期确认 pgx.Tx 满足 rowQuerier（CheckDeviceBind 用）。
var _ rowQuerier = (pgx.Tx)(nil)
