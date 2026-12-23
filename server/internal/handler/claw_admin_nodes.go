// Package handler - 管理后台「设备管理」。
//
// 这一片在 Go 侧一直是空桩：GET /api/admin/nodes 返回空页、/{id} 与 /{id}/status
// 直接 404，所以管理端页面永远列不出设备，其上的启停/归属/编辑/删除按钮也点不到。
// 这里把它们换成真实实现。
//
// 数据源与判据全部复用既有集成层，避免和 C 端设备列表漂移：
//   - 可见性：rongcloud.IsDisplayNode（隐藏每台机器的内部节点与内置 ops 运维节点）
//   - 在线态：NodeService.IsOnline（服务端心跳 + 90s TTL），不是库里那个会长期停在
//     迁移时旧值的 deploy_status
//   - 昵称：rongcloud_user.name（好友列表/IM 会话渲染的就是它，改名必须同步融云）
//   - 归属：NodeService.NodeClaimants（反查融云好友边，见 node_claim.go）
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// clawAdminDescriptionKeyPrefix namespaces the admin-authored node description
// inside rongcloud_system_config. rongcloud_node has no description column and
// adding one would force a sqlc regeneration (every generated query expands
// `SELECT *` into positional scans), so the description rides the generic
// key/value store that already carries a node_id column for exactly this kind
// of per-node payload.
const clawAdminDescriptionKeyPrefix = "node_meta:"

// ---- 行加载 ----------------------------------------------------------------

// clawAdminNodeRecord is the subset of rongcloud_node the admin surface needs.
type clawAdminNodeRecord struct {
	ID              pgtype.UUID
	NodeID          string
	RongcloudUserID string
	AIType          string
	MachineID       string
	Capabilities    []byte
	DeployStatus    string
	ClaimedByUserID string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// dbNode projects the record onto the shape rongcloud.IsDisplayNode expects.
func (r clawAdminNodeRecord) dbNode() db.RongcloudNode {
	var node db.RongcloudNode
	node.ID = r.ID
	node.MachineID = r.MachineID
	node.RongcloudUserID = r.RongcloudUserID
	node.AiType = pgtype.Text{String: r.AIType, Valid: r.AIType != ""}
	node.Capabilities = r.Capabilities
	if r.ClaimedByUserID != "" {
		node.ClaimedByUserID = pgtype.Text{String: r.ClaimedByUserID, Valid: true}
	}
	return node
}

const clawAdminNodeColumns = `
	id, node_id, rongcloud_user_id, COALESCE(ai_type, ''), COALESCE(machine_id, ''),
	COALESCE(capabilities, '[]'::jsonb), deploy_status, created_at, updated_at,
	COALESCE(claimed_by_user_id, '')`

func scanClawAdminNode(row pgx.Row) (clawAdminNodeRecord, error) {
	var rec clawAdminNodeRecord
	err := row.Scan(&rec.ID, &rec.NodeID, &rec.RongcloudUserID, &rec.AIType, &rec.MachineID,
		&rec.Capabilities, &rec.DeployStatus, &rec.CreatedAt, &rec.UpdatedAt, &rec.ClaimedByUserID)
	return rec, err
}

func (h *Handler) clawAdminListNodeRecords(ctx context.Context) ([]clawAdminNodeRecord, error) {
	rows, err := h.DB.Query(ctx, `SELECT `+clawAdminNodeColumns+` FROM rongcloud_node ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]clawAdminNodeRecord, 0, 16)
	for rows.Next() {
		rec, err := scanClawAdminNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// clawAdminNodeByPathID resolves the {id} path segment. The admin list publishes
// the text node_id (node_xxx), which is what the C 端 contract and the frontend
// both key on; the row's uuid is accepted too so a stale bookmark still works.
func (h *Handler) clawAdminNodeByPathID(ctx context.Context, rawID string) (clawAdminNodeRecord, bool, error) {
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return clawAdminNodeRecord{}, false, nil
	}
	row := h.DB.QueryRow(ctx, `SELECT `+clawAdminNodeColumns+`
		FROM rongcloud_node WHERE node_id = $1 OR id::text = $1 LIMIT 1`, rawID)
	rec, err := scanClawAdminNode(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return clawAdminNodeRecord{}, false, nil
	}
	if err != nil {
		return clawAdminNodeRecord{}, false, err
	}
	return rec, true, nil
}

// clawAdminNodeUserNames maps rongcloud_user_id -> display name + the reserved
// flag, for the whole table. Both are joined in Go rather than SQL so the list
// can reuse rongcloud.IsDisplayNode instead of re-deriving machineIdentityKey
// (a sha256 branch) in SQL, where it would silently drift from isMachineNode.
func (h *Handler) clawAdminNodeUserNames(ctx context.Context) (names map[string]string, reserved map[string]bool, err error) {
	rows, err := h.DB.Query(ctx, `
		SELECT rongcloud_user_id, COALESCE(name, ''), is_system_reserved
		FROM rongcloud_user`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	names = make(map[string]string)
	reserved = make(map[string]bool)
	for rows.Next() {
		var rcID, name string
		var isReserved bool
		if err := rows.Scan(&rcID, &name, &isReserved); err != nil {
			return nil, nil, err
		}
		names[rcID] = name
		reserved[rcID] = isReserved
	}
	return names, reserved, rows.Err()
}

// clawAdminNodeDescriptions reads the admin-authored descriptions written by
// clawAdminUpdateNode (see clawAdminDescriptionKeyPrefix).
func (h *Handler) clawAdminNodeDescriptions(ctx context.Context) (map[string]string, error) {
	wsID, err := h.clawAdminDiscussionHostWorkspaceID(ctx)
	if err != nil {
		return map[string]string{}, nil
	}
	// starts_with 而不是 LIKE：clawAdminDescriptionKeyPrefix 里的下划线在 LIKE 里是
	// 单字符通配符，会让 'node_meta:' 顺带匹配 'nodeXmeta:' 这类键。
	rows, err := h.DB.Query(ctx, `
		SELECT config_key, COALESCE(config->>'description', '')
		FROM rongcloud_system_config
		WHERE workspace_id = $1::uuid AND starts_with(config_key, $2)`, wsID, clawAdminDescriptionKeyPrefix)
	if err != nil {
		return map[string]string{}, nil
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var key, description string
		if err := rows.Scan(&key, &description); err != nil {
			return out, nil
		}
		out[strings.TrimPrefix(key, clawAdminDescriptionKeyPrefix)] = description
	}
	return out, nil
}

// clawAdminDiscussionHostNodeKey returns the node currently designated as the
// platform discussion host, as a text node_id. The admin device list marks it
// reserved so the UI refuses to re-home it — its own tooltip already says
// "系统保留节点请在讨论主持设置中管理".
func (h *Handler) clawAdminReservedHostNodeKeys(ctx context.Context) map[string]bool {
	out := make(map[string]bool)
	var nodeUUID string
	err := h.DB.QueryRow(ctx, `
		SELECT COALESCE(node_id::text, '') FROM rongcloud_system_config
		WHERE config_key = $1 ORDER BY updated_at DESC LIMIT 1`,
		clawAdminDiscussionHostKey).Scan(&nodeUUID)
	if err != nil || nodeUUID == "" {
		return out
	}
	if rec, found, err := h.clawAdminNodeByPathID(ctx, nodeUUID); err == nil && found {
		out[rec.NodeID] = true
	}
	return out
}

// clawAdminNodeClaimants resolves the IM owner of every supplied node. Failures
// degrade to "unclaimed" rather than failing the page: the 归属 column is
// informational and RongCloud may be unreachable.
func (h *Handler) clawAdminNodeClaimants(ctx context.Context, rcUserIDs []string) map[string]string {
	if h.RongCloudNode == nil || len(rcUserIDs) == 0 {
		return map[string]string{}
	}
	accounts, err := h.clawAdminIMAccountIDs(ctx)
	if err != nil || len(accounts) == 0 {
		return map[string]string{}
	}
	all, err := h.RongCloudNode.NodeClaimants(ctx, accounts)
	if err != nil {
		return map[string]string{}
	}
	out := make(map[string]string, len(rcUserIDs))
	for _, rcID := range rcUserIDs {
		if claimant, ok := all[rcID]; ok {
			out[rcID] = claimant
		}
	}
	return out
}

// clawAdminIMAccountIDs lists the claw/IM accounts whose friend edges can claim
// a node, with their display names.
func (h *Handler) clawAdminIMAccounts(ctx context.Context) (map[string]string, error) {
	rows, err := h.DB.Query(ctx, `
		SELECT user_id, COALESCE(nickname, username, '') FROM claw_im_users WHERE status = 'active'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var userID, name string
		if err := rows.Scan(&userID, &name); err != nil {
			return nil, err
		}
		out[userID] = name
	}
	return out, rows.Err()
}

func (h *Handler) clawAdminIMAccountIDs(ctx context.Context) ([]string, error) {
	accounts, err := h.clawAdminIMAccounts(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(accounts))
	for id := range accounts {
		ids = append(ids, id)
	}
	return ids, nil
}

// ---- 线上语义 —— 状态与投影 -------------------------------------------------

type clawAdminNodeRow struct {
	NodeID           string `json:"node_id"`
	Name             string `json:"name"`
	UserID           string `json:"user_id,omitempty"`
	Username         string `json:"username,omitempty"`
	NodeType         string `json:"node_type"`
	DeployType       string `json:"deploy_type,omitempty"`
	DeployStatus     string `json:"deploy_status"`
	Description      string `json:"description,omitempty"`
	CreatedAt        string `json:"created_at,omitempty"`
	UpdatedAt        string `json:"updated_at,omitempty"`
	IsSystemReserved bool   `json:"is_system_reserved"`
	// Controllable 表示该节点可被启停（与启停接口的 IsDisplayNode 门槛同源）。
	// DesiredState/DesiredVersion 是最近一次下发、等待设备收敛的指令：设备离线
	// 时指令会一直挂着，页面靠它区分「没点成功」与「设备还没执行」。
	Controllable   bool   `json:"controllable"`
	DesiredState   string `json:"desired_state,omitempty"`
	DesiredVersion int64  `json:"desired_version,omitempty"`
	// ---- 启停的可验证性（迁移 611）--------------------------------------------
	//
	// ControlState 是「这条指令到哪一步了」的结论，由 desired_* 与设备回执折算：
	//   applied —— 设备已确认（回执版本追平下发版本、且实际状态就是期望状态）
	//   pending —— 已下发但设备还没确认（离线 / 老 CLI / 刚下发还没轮到下一轮轮询）
	//   failed  —— 设备明确说做不到（本机没装这个 agent 的 CLI、或起过就崩）
	// 没有它，页面只能显示「待执行」—— 而「待执行 8 小时」和「5 秒前刚点」长得一样。
	ControlState  string `json:"control_state,omitempty"`
	ControlDetail string `json:"control_detail,omitempty"`
	AppliedState  string `json:"applied_state,omitempty"`
	ControlAt     string `json:"control_applied_at,omitempty"`
	// ---- 常驻自愈（迁移 611）--------------------------------------------------
	//
	// ServiceReadyKnown=false 表示老 CLI 从未上报过，页面不下结论（不是「没就位」）。
	// ServiceReady=false 且 Known=true 才是「这台机器掉线后不会自己回来」。
	ServiceReady      bool   `json:"service_ready"`
	ServiceReadyKnown bool   `json:"service_ready_known"`
	ServiceDetail     string `json:"service_detail,omitempty"`
	ServiceAt         string `json:"service_at,omitempty"`
	// 机器维度（exe 归属）：同一台机器上的多个 agent 行共享一个 machine_id，
	// 也就共享一个 exe 版本与一个升级任务。页面的「exe 版本」列与「升级」按钮
	// 都按 machine_id 聚合，避免同机重复下载。
	MachineID string `json:"machine_id,omitempty"`
	// MachineName 是这台机器的名字，取自机器主节点的昵称（去掉 CLI 拼上去的
	// " <aiType>" 后缀，如「小久 opencode」→「小久」）。同机多行同值 —— 三台机器
	// 各跑一个 opencode 时，靠它才分得清是哪台。
	MachineName string `json:"machine_name,omitempty"`
	// Hostname 是设备自己上报的操作系统主机名（如 SHGuoZiWei-10.1.1.225）。
	// 与 MachineName 的分工：前者是系统事实、后者是人起的名字（可改、可能为空）。
	// 老设备（1.3.4 之前）不上报，此时为空，页面回退到 MachineName。
	Hostname string `json:"hostname,omitempty"`
	// ExeVersion 是设备上报的安装版本（install.ts 单机单路径）；空 = 从未上报，
	// 页面显示「未知」。
	ExeVersion string `json:"exe_version,omitempty"`
	// ExePlatform 是设备上报的 "<os>-<arch>"（如 win32-x64）。页面的「升级」按钮
	// 据此禁用：本期只做 Windows-x64 的自动重启，其它平台只能看版本。
	ExePlatform string `json:"exe_platform,omitempty"`
	// InstallDir 是设备上报的 CLI 安装目录（exe 所在文件夹）。详情页用它给出精确
	// 到路径的排查指引。空串 = 从未上报（老 CLI 不带 installDir），页面显示「-」。
	InstallDir string `json:"install_dir,omitempty"`
	// ---- 智能体 CLI 自己的版本与路径（迁移 612）-------------------------------
	//
	// 上面三个字段（ExeVersion/ExePlatform/InstallDir）描述的是 **agentsbb
	// 自己**（supervisor）。详情页讲的却是「某个智能体」：运维要知道 codex 装的是
	// 哪个版本、二进制在哪个目录，出问题时要直接去那儿翻日志、换二进制。所以
	// 「版本」「安装目录」两栏展示这一组，supervisor 的版本另列（升级要用）。
	//
	// 空串 = 设备没探到（agent CLI 不在 PATH / 老 CLI 未上报），页面显示「-」。
	AgentCLIVersion string `json:"agent_cli_version,omitempty"`
	AgentCLIPath    string `json:"agent_cli_path,omitempty"`
	// ReportedAt 是设备最近一次上报 reported_* 字段的时间（10 秒心跳保活刷新），
	// 供详情页判断数据新鲜度。与 UpgradeUpdatedAt 的分工：后者是整行 updated_at
	//（含管理端下发指令），前者才回答「设备数据是什么时候说的」。
	ReportedAt string `json:"reported_at,omitempty"`
	// RemoteIP 是**服务端观测**到的设备来源地址（不是设备自述）：supervisor 每
	// 10 秒来轮询一次，取的正是那次连接的来源。设备在 NAT 后面时，它通常就是这
	// 台机器的公网出口 IP —— 防火墙/白名单要放行的那个数。空串 = 还没轮询过。
	RemoteIP string `json:"remote_ip,omitempty"`
	// RemoteIPPublic 标记 RemoteIP 是不是公网可路由的地址。false 时页面上打
	// 「内网」标记：设备与服务端同处内网，服务端看到的就是 10.x/192.168.x，
	// 不能当公网 IP 展示（会把人引向错误的排查方向）。
	RemoteIPPublic bool `json:"remote_ip_public"`
	// RemoteIPAt 是最近一次观测到该地址的时间（每轮轮询刷新）。与 reported_at
	// 分开：后者只在设备带版本/主机名上报时才刷新。
	RemoteIPAt string `json:"remote_ip_at,omitempty"`
	// UpgradeStatus/Target/Error/UpdatedAt 来自 rongcloud_node_upgrade，
	// 与版本同表读取 —— 一次查询同时拿到「现在什么版本」和「升到哪一步了」。
	UpgradeStatus    string `json:"upgrade_status,omitempty"`
	UpgradeTarget    string `json:"upgrade_target,omitempty"`
	UpgradeError     string `json:"upgrade_error,omitempty"`
	UpgradeUpdatedAt string `json:"upgrade_updated_at,omitempty"`
}

// clawAdminMachineNames 机器键 -> 机器名，索引来自**机器主节点**的昵称。
//
// 为什么不能直接用节点自己的昵称：智能体节点的昵称默认就是 agent 名（三台机器上
// 都叫「opencode」），后台列表里三行于是完全一样。机器主节点（rc_node_<machineKey>，
// 面向用户隐藏）的昵称才是人给这台机器起的名字，CLI 注册时写成
// "<os.hostname()> <aiType>"，所以还要去掉后缀 —— 与 C 端设备列表用的是同一个
// 函数（rongcloud.MachineDisplayName），不允许在后台重写一套。
func (h *Handler) clawAdminMachineNames(records []clawAdminNodeRecord, names map[string]string) map[string]string {
	out := make(map[string]string, 4)
	for _, rec := range records {
		if rec.MachineID == "" || !rongcloud.IsMachineNode(rec.dbNode()) {
			continue
		}
		if label := rongcloud.MachineDisplayName(names[rec.RongcloudUserID], rec.AIType); label != "" {
			out[rec.MachineID] = label
		}
	}
	return out
}

// clawAdminNodeUpgrades 取全部机器的升级/版本行，键是 machine_id。
// 表量级 = 机器数（一台一行），全量取比在页面循环里逐台查便宜。
func (h *Handler) clawAdminNodeUpgrades(ctx context.Context) map[string]clawNodeUpgrade {
	out := make(map[string]clawNodeUpgrade, 4)
	if h.DB == nil {
		return out
	}
	rows, err := h.DB.Query(ctx, `SELECT `+clawNodeUpgradeColumns+`
		  FROM rongcloud_node_upgrade`)
	if err != nil {
		// 这条吞掉会让「迁移 601 没跑」表现成「全站版本列都是未知」而服务端零信号，
		// 排起来非常费劲 —— 至少要留一条日志。
		slog.Warn("claw admin: reading node upgrade rows failed (migration 601 applied?)", "error", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		upgrade, err := scanClawNodeUpgrade(rows)
		if err != nil {
			continue
		}
		out[upgrade.MachineID] = upgrade
	}
	return out
}

// clawAdminAttachUpgrade 把机器维度的版本/升级信息贴到行投影上。
//
// 放在 clawAdminNodeRowFor 之后而不是塞进它的参数里：那个函数的签名被现有单测
// 钉着（claw_admin_nodes_test.go），多一个参数会让一组与升级无关的投影测试跟着
// 改；而 attach 是纯附加语义，老行不贴也仍然合法。
func (h *Handler) clawAdminAttachUpgrade(row clawAdminNodeRow, rec clawAdminNodeRecord, upgrades map[string]clawNodeUpgrade, machineNames map[string]string) clawAdminNodeRow {
	// 机器键必须和设备侧 machineIDForDevice 推导一致：machine_id 为空的旧行用
	// rongcloud_user_id 剥掉 `rc_node_` 兜底。只按 machine_id 查的话，这类机器
	// 会正常上报版本却被永远显示成「未知」，还升不了（审查报告 M6）。
	machineID := rec.MachineID
	if machineID == "" {
		machineID = strings.TrimPrefix(rec.RongcloudUserID, "rc_node_")
	}
	if machineID == "" {
		return row
	}
	row.MachineID = machineID
	if label := machineNames[machineID]; label != "" {
		row.MachineName = label
	}
	upgrade, ok := upgrades[machineID]
	if !ok {
		return row
	}
	row.ExeVersion = upgrade.ReportedVersion
	row.ExePlatform = upgrade.ReportedPlatform
	row.Hostname = upgrade.ReportedHostname
	row.InstallDir = upgrade.InstallDir
	row.RemoteIP = upgrade.RemoteIP
	if upgrade.RemoteIP != "" {
		row.RemoteIPPublic = clawIPIsPublic(net.ParseIP(upgrade.RemoteIP))
	}
	if upgrade.RemoteIPAt.Valid {
		row.RemoteIPAt = upgrade.RemoteIPAt.Time.UTC().Format(time.RFC3339)
	}
	if upgrade.ReportedAt.Valid {
		row.ReportedAt = upgrade.ReportedAt.Time.UTC().Format(time.RFC3339)
	}
	// 常驻自愈：三态。ServiceAt 为空 = 老 CLI 没报过，Known 保持 false，页面不下结论。
	if upgrade.ServiceAt.Valid {
		row.ServiceReadyKnown = true
		row.ServiceReady = upgrade.ServiceReady
		row.ServiceDetail = upgrade.ServiceDetail
		row.ServiceAt = upgrade.ServiceAt.Time.UTC().Format(time.RFC3339)
	}
	row.UpgradeStatus = upgrade.Status
	row.UpgradeTarget = upgrade.TargetVersion
	if upgrade.ErrorCode != "" {
		row.UpgradeError = upgrade.ErrorCode
	}
	if !upgrade.UpdatedAt.IsZero() {
		row.UpgradeUpdatedAt = upgrade.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return row
}

// clawNodeAgentCLI 是 rongcloud_node_agent_cli 的一行：某个 agent 自己的 CLI
// 版本与安装路径（设备侧探测后上报，见 CLI 的 agent-runtime-info.ts）。
type clawNodeAgentCLI struct {
	CLIVersion string
	CLIPath    string
	ProbedAt   pgtype.Timestamptz
}

// clawNodeAgentCLIByNode 取**一个节点**的 agent CLI 信息。
//
// 详情页 / C 端状态探针一次只问一个节点，按 node_id 主键查比全表捞再筛便宜，
// 也不会被「同机多个 agent」混淆（那正是这张表按节点建的原因）。
//
// 迁移没跑（表不存在）时返回 found=false 而不是报错：这属于「还没上这个功能」，
// 不该让整个详情页 500。
func (h *Handler) clawNodeAgentCLIByNode(ctx context.Context, nodeID pgtype.UUID) (clawNodeAgentCLI, bool) {
	if h.DB == nil || !nodeID.Valid {
		return clawNodeAgentCLI{}, false
	}
	var out clawNodeAgentCLI
	err := h.DB.QueryRow(ctx, `
		SELECT cli_version, cli_path, probed_at
		  FROM rongcloud_node_agent_cli
		 WHERE node_id = $1`, nodeID).Scan(&out.CLIVersion, &out.CLIPath, &out.ProbedAt)
	if err != nil {
		return clawNodeAgentCLI{}, false
	}
	return out, true
}

// clawAdminAttachAgentCLI 把 agent CLI 的版本/路径贴到行投影上。
//
// 与 clawAdminAttachUpgrade 分开的理由相同（不动物理签名被钉住的函数），而且
// 语义本来就是两组字段：那一组是 supervisor 的环境，这一组是智能体自己的。
func clawAdminAttachAgentCLI(row clawAdminNodeRow, cli clawNodeAgentCLI, found bool) clawAdminNodeRow {
	if !found {
		return row
	}
	row.AgentCLIVersion = cli.CLIVersion
	row.AgentCLIPath = cli.CLIPath
	return row
}

// clawAdminNodeAgentCLIs 取全部节点的 agent CLI 行（rongcloud_node_agent_cli，
// 迁移 612），键是 node_id 的文本形式（uuidToText）。表量级 = 节点数（一个 agent
// 一行），列表页一次批查比在行循环里逐行查便宜 —— 与 clawAdminNodeUpgrades 同款。
//
// 表不存在（迁移没跑）时返回空 map 而不是报错：这属于「还没上这个功能」，不该
// 让整个列表 500 —— 与 clawNodeAgentCLIByNode 的降级语义一致。
func (h *Handler) clawAdminNodeAgentCLIs(ctx context.Context) map[string]clawNodeAgentCLI {
	out := make(map[string]clawNodeAgentCLI, 4)
	if h.DB == nil {
		return out
	}
	rows, err := h.DB.Query(ctx, `
		SELECT node_id, cli_version, cli_path, probed_at
		  FROM rongcloud_node_agent_cli`)
	if err != nil {
		// 吞掉错误会让「迁移 612 没跑」表现成「全站 CLI 版本列都是 -」而服务端
		// 零信号，排起来费劲 —— 至少留一条日志（与 clawAdminNodeUpgrades 同款）。
		slog.Warn("claw admin: reading node agent CLI rows failed (migration 612 applied?)", "error", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID pgtype.UUID
		var cli clawNodeAgentCLI
		if err := rows.Scan(&nodeID, &cli.CLIVersion, &cli.CLIPath, &cli.ProbedAt); err != nil {
			continue
		}
		out[uuidToText(nodeID)] = cli
	}
	return out
}

// clawAdminNodeControl 是 rongcloud_node_control 的一行（运维期望状态 + 设备回执）。
type clawAdminNodeControl struct {
	DesiredState   string
	DesiredVersion int64
	// Applied* 是设备对这条指令的执行回执（迁移 611）。从未上报时 AppliedAt 无效，
	// 页面据此显示「待设备确认」而不是「失败」—— 这两件事必须分开，否则离线设备
	// 会被误判成故障。
	AppliedState   string
	AppliedVersion int64
	AppliedError   string
	AppliedAt      pgtype.Timestamptz
}

// clawAdminNodeControls 取全部已下发的期望状态指令，键是 rongcloud_node.id 的
// 文本形式。表量级 = 被操作过的节点数，全量取比在页面循环里逐条查便宜。
func (h *Handler) clawAdminNodeControls(ctx context.Context) map[string]clawAdminNodeControl {
	out := make(map[string]clawAdminNodeControl, 4)
	rows, err := h.DB.Query(ctx, `SELECT node_id, desired_state, desired_version,
		applied_state, applied_version, applied_error, applied_at
		FROM rongcloud_node_control`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var nodeUUID pgtype.UUID
		var ctl clawAdminNodeControl
		if err := rows.Scan(&nodeUUID, &ctl.DesiredState, &ctl.DesiredVersion,
			&ctl.AppliedState, &ctl.AppliedVersion, &ctl.AppliedError, &ctl.AppliedAt); err != nil {
			continue
		}
		out[uuidToText(nodeUUID)] = ctl
	}
	return out
}

func uuidToText(u pgtype.UUID) string {
	if !u.Valid {
		return ""
	}
	buf, _ := u.MarshalJSON()
	// pgtype.UUID.MarshalJSON 返回带引号的字符串形式。
	return strings.Trim(string(buf), `"`)
}

// clawAdminNodeStatus reports the derived liveness of a node. `detail` explains
// where the value comes from so an operator is not left wondering why it
// disagrees with the stored deploy_status column.
func (h *Handler) clawAdminNodeStatus(rec clawAdminNodeRecord) (string, string) {
	if h.RongCloudNode == nil {
		return "offline", "心跳表不可用"
	}
	if h.RongCloudNode.IsOnline(rec.ID) {
		return "online", "心跳正常（90 秒内）"
	}
	return "offline", "90 秒内无心跳"
}

// clawAdminSupervisorReachable 判定「这台机器上的 supervisor 是否还在轮询控制接口」。
//
// 心跳是 agent 子进程每 30s 发的，不是 supervisor 发的：agent 被停止后心跳停、
// 后台显示「离线」，但 supervisor 主进程还活着还在 10s 一拍地拉
// /api/claw/device/control，此时的「启动」指令 10 秒内就会被执行 —— 用 agent 自身
// 心跳回答「设备在不在线」会把这种最常见的情况说成「等设备上线后执行」，读起来
// 像死锁（要启动它，但它得先在线）。
//
// 正确信号是机器维度：通过 rec.MachineID 找到同机所有节点（机器主节点 + 全部
// agent 节点 + ops 节点），只要其中任意一个在 90s TTL 内有心跳，就说明 supervisor
// 活着（supervisor 会拉起所有 running 的 agent，ops 节点通常是 running 的）。管理端
// 没有设备凭据，不能走 AuthorizeDevice/AgentNodesForDevice，这里复用
// clawAdminListNodeRecords 全表（量级 = 设备数，见该函数注释）按 machine_id 过滤。
//
// 兜底：machine_id 为空的旧行、或列表里找不到同机节点（并发删除等异常），回退
// agent 自身心跳 —— 即旧语义，宁可保守也不虚报可达。
func (h *Handler) clawAdminSupervisorReachable(ctx context.Context, rec clawAdminNodeRecord) bool {
	if h.RongCloudNode == nil {
		return false
	}
	// agent 自己在线 = supervisor 必然活着（agent 就是它拉起的子进程），
	// 顺带省掉一次全表扫描。
	if h.RongCloudNode.IsOnline(rec.ID) {
		return true
	}
	if rec.MachineID == "" || h.DB == nil {
		return false
	}
	records, err := h.clawAdminListNodeRecords(ctx)
	if err != nil {
		// 全表读不出来时退回 agent 自身心跳（上面刚查过为不在线），
		// 不能断言 supervisor 在线。
		return false
	}
	return clawAdminMachineSupervisorAlive(records, rec.MachineID, rec.ID, h.RongCloudNode.IsOnline)
}

// clawAdminMachineSupervisorAlive is the pure core of supervisor liveness: any
// same-machine node heartbeating within the TTL means the machine's supervisor
// process is up and polling. When no row matches machineID at all the answer
// degrades to the target agent's own heartbeat (legacy semantics).
func clawAdminMachineSupervisorAlive(records []clawAdminNodeRecord, machineID string, selfID pgtype.UUID, isOnline func(pgtype.UUID) bool) bool {
	matched := false
	for _, node := range records {
		if node.MachineID != machineID {
			continue
		}
		matched = true
		if isOnline(node.ID) {
			return true
		}
	}
	if !matched {
		return isOnline(selfID)
	}
	return false
}

func (h *Handler) clawAdminNodeRowFor(rec clawAdminNodeRecord, name, description, claimant, claimantName string, reserved bool, ctl clawAdminNodeControl) clawAdminNodeRow {
	status, _ := h.clawAdminNodeStatus(rec)
	row := clawAdminNodeRow{
		NodeID:           rec.NodeID,
		Name:             name,
		NodeType:         rec.AIType,
		DeployStatus:     status,
		Description:      description,
		CreatedAt:        rec.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:        rec.UpdatedAt.UTC().Format(time.RFC3339),
		IsSystemReserved: reserved,
		Controllable:     rongcloud.IsDisplayNode(rec.dbNode()),
		DesiredState:     ctl.DesiredState,
		DesiredVersion:   ctl.DesiredVersion,
	}
	// 指令结论只在**真的下发过**时才有意义：DesiredState 为空 = 这台 agent 从未被
	// 启停过（服务端基线就是 running），此时给个「已生效」会凭空多出一条状态。
	if ctl.DesiredState != "" {
		row.ControlState, row.ControlDetail = clawAppliedOutcome(ctl.DesiredState, ctl.DesiredVersion, ctl)
		row.AppliedState = ctl.AppliedState
		if ctl.AppliedAt.Valid {
			row.ControlAt = ctl.AppliedAt.Time.UTC().Format(time.RFC3339)
		}
	}
	if claimant != "" {
		row.UserID = claimant
		row.Username = claimantName
	}
	if row.Name == "" {
		row.Name = rec.AIType
	}
	return row
}

// clawAdminNodeMatches applies the list filters. keyword matches what the page's
// placeholder promises (节点ID、名称或描述); node_type is the ai_type.
func clawAdminNodeMatches(rec clawAdminNodeRecord, name, description, keyword, nodeType string) bool {
	if nodeType != "" && rec.AIType != nodeType {
		return false
	}
	if keyword == "" {
		return true
	}
	haystack := strings.ToLower(strings.Join([]string{
		rec.NodeID, rec.RongcloudUserID, rec.MachineID, rec.AIType, name, description,
	}, "\n"))
	return strings.Contains(haystack, strings.ToLower(keyword))
}

// ---- GET /api/admin/nodes -------------------------------------------------

func (h *Handler) ClawAdminListNodes(w http.ResponseWriter, r *http.Request) {
	if h.requireClawAdmin("node:read", w, r) == nil {
		return
	}
	ctx := r.Context()
	records, err := h.clawAdminListNodeRecords(ctx)
	if err != nil {
		clawAdminFail(w, 500, "获取设备列表失败")
		return
	}
	names, reserved, err := h.clawAdminNodeUserNames(ctx)
	if err != nil {
		clawAdminFail(w, 500, "获取设备列表失败")
		return
	}
	descriptions, _ := h.clawAdminNodeDescriptions(ctx)
	hostNodes := h.clawAdminReservedHostNodeKeys(ctx)

	page, pageSize := clawAdminPagination(r)
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	nodeType := strings.TrimSpace(r.URL.Query().Get("node_type"))

	// 先按可见性过滤再分页：可见性判据是 Go 侧的 isHiddenNode（含 sha256 分支的
	// machineIdentityKey），在 SQL 里重写一遍必然与它漂移；workspace 的节点数由
	// 设备数决定，量级很小。LegacyNodeRecords 也是同样的取全量再过滤的写法。
	visible := make([]clawAdminNodeRecord, 0, len(records))
	for _, rec := range records {
		if !rongcloud.IsDisplayNode(rec.dbNode()) {
			continue
		}
		if !clawAdminNodeMatches(rec, names[rec.RongcloudUserID], descriptions[rec.NodeID], keyword, nodeType) {
			continue
		}
		visible = append(visible, rec)
	}

	total := len(visible)
	start := (page - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	pageRecords := visible[start:end]

	rcIDs := make([]string, 0, len(pageRecords))
	for _, rec := range pageRecords {
		rcIDs = append(rcIDs, rec.RongcloudUserID)
	}
	claimants := h.clawAdminNodeClaimants(ctx, rcIDs)
	accountNames, _ := h.clawAdminIMAccounts(ctx)
	controls := h.clawAdminNodeControls(ctx)
	upgrades := h.clawAdminNodeUpgrades(ctx)
	agentCLIs := h.clawAdminNodeAgentCLIs(ctx)
	// 机器名要用全量记录算（机器主节点是隐藏行，不在分页结果里）。
	machineNames := h.clawAdminMachineNames(records, names)

	items := make([]clawAdminNodeRow, 0, len(pageRecords))
	for _, rec := range pageRecords {
		claimant := claimants[rec.RongcloudUserID]
		row := h.clawAdminNodeRowFor(
			rec,
			names[rec.RongcloudUserID],
			descriptions[rec.NodeID],
			claimant,
			accountNames[claimant],
			reserved[rec.RongcloudUserID] || hostNodes[rec.NodeID],
			controls[uuidToText(rec.ID)],
		)
		row = h.clawAdminAttachUpgrade(row, rec, upgrades, machineNames)
		// agent CLI 版本是该节点智能体自己的（rongcloud_node_agent_cli，迁移 612），
		// 与 supervisor 的 exe_version 是两组字段；详情接口已是单查带出，列表页
		// 这里用同一份 attach 函数贴上，保证两端同源。
		if cli, ok := agentCLIs[uuidToText(rec.ID)]; ok {
			row = clawAdminAttachAgentCLI(row, cli, true)
		}
		items = append(items, row)
	}
	clawAdminOK(w, map[string]interface{}{
		"items": items, "total": total, "page": page, "page_size": pageSize,
	})
}

// ---- GET /api/admin/nodes/status/all --------------------------------------

func (h *Handler) ClawAdminAllNodeStatuses(w http.ResponseWriter, r *http.Request) {
	if h.requireClawAdmin("node:read", w, r) == nil {
		return
	}
	records, err := h.clawAdminListNodeRecords(r.Context())
	if err != nil {
		clawAdminFail(w, 500, "获取设备状态失败")
		return
	}
	out := make(map[string]map[string]string, len(records))
	for _, rec := range records {
		status, detail := h.clawAdminNodeStatus(rec)
		out[rec.NodeID] = map[string]string{"status": status, "detail": detail}
	}
	clawAdminOK(w, out)
}

// ---- GET /api/admin/nodes/{id} 与 /{id}/status -----------------------------

func (h *Handler) ClawAdminGetNode(w http.ResponseWriter, r *http.Request) {
	if h.requireClawAdmin("node:read", w, r) == nil {
		return
	}
	ctx := r.Context()
	rec, found, err := h.clawAdminNodeByPathID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		clawAdminFail(w, 500, "获取设备失败")
		return
	}
	if !found {
		clawAdminFail(w, 404, "设备不存在")
		return
	}
	names, reserved, _ := h.clawAdminNodeUserNames(ctx)
	descriptions, _ := h.clawAdminNodeDescriptions(ctx)
	hostNodes := h.clawAdminReservedHostNodeKeys(ctx)
	claimants := h.clawAdminNodeClaimants(ctx, []string{rec.RongcloudUserID})
	accountNames, _ := h.clawAdminIMAccounts(ctx)
	claimant := claimants[rec.RongcloudUserID]

	row := h.clawAdminNodeRowFor(
		rec, names[rec.RongcloudUserID], descriptions[rec.NodeID], claimant,
		accountNames[claimant], reserved[rec.RongcloudUserID] || hostNodes[rec.NodeID],
		h.clawAdminNodeControls(ctx)[uuidToText(rec.ID)],
	)
	allRecords, _ := h.clawAdminListNodeRecords(ctx)
	row = h.clawAdminAttachUpgrade(
		row, rec, h.clawAdminNodeUpgrades(ctx), h.clawAdminMachineNames(allRecords, names))
	// 智能体自己的 CLI 版本/路径：详情页「版本」「安装目录」两栏展示的是它，
	// 不是上面 ExeVersion/InstallDir（那是 supervisor 自己的）。
	agentCLI, cliFound := h.clawNodeAgentCLIByNode(ctx, rec.ID)
	clawAdminOK(w, clawAdminAttachAgentCLI(row, agentCLI, cliFound))
}

func (h *Handler) ClawAdminGetNodeStatus(w http.ResponseWriter, r *http.Request) {
	if h.requireClawAdmin("node:read", w, r) == nil {
		return
	}
	rec, found, err := h.clawAdminNodeByPathID(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		clawAdminFail(w, 500, "获取设备状态失败")
		return
	}
	if !found {
		clawAdminFail(w, 404, "设备不存在")
		return
	}
	status, detail := h.clawAdminNodeStatus(rec)
	clawAdminOK(w, map[string]string{"status": status, "detail": detail})
}

// ---- PUT /api/admin/nodes/{id} -------------------------------------------

// clawAdminUpdateNodeBody 只声明真正可写的字段。deploy_status 不是可写字段：
// 线上在线态由心跳表（90s TTL）推导，库里那一列会长期停在迁移时的旧值，写它只会
// 造成"提示成功但状态没变"的假象。
type clawAdminUpdateNodeBody struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
}

func (h *Handler) ClawAdminUpdateNode(w http.ResponseWriter, r *http.Request) {
	ident := h.requireClawAdmin("node:write", w, r)
	if ident == nil {
		return
	}
	ctx := r.Context()
	rec, found, err := h.clawAdminNodeByPathID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		clawAdminFail(w, 500, "设备查找失败")
		return
	}
	if !found {
		clawAdminFail(w, 404, "设备不存在")
		return
	}

	var body clawAdminUpdateNodeBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		clawAdminFail(w, 400, "请求参数错误")
		return
	}

	// 节点昵称渲染在好友列表与 IM 会话标题里，权威值是 rongcloud_user.name；
	// 改完必须推融云（refreshUser），否则前端看到的仍是旧名字。
	if body.Name != nil {
		name := strings.TrimSpace(*body.Name)
		if name == "" {
			clawAdminFail(w, 400, "设备名称不能为空")
			return
		}
		if len([]rune(name)) > 128 {
			clawAdminFail(w, 400, "设备名称过长")
			return
		}
		if h.RongCloudNode != nil {
			user, err := h.RongCloudNode.GetUserByRongCloudID(ctx, rec.RongcloudUserID)
			if err != nil {
				clawAdminFail(w, 503, "设备账号不存在")
				return
			}
			if err := h.RongCloudNode.UpdateUserProfile(ctx, user.ID, name, ""); err != nil {
				clawAdminFail(w, 502, "同步融云昵称失败")
				return
			}
		}
	}

	// 描述走 rongcloud_system_config 的 node_meta:<node_id>，见文件头注释。
	if body.Description != nil {
		description := strings.TrimSpace(*body.Description)
		if len([]rune(description)) > 500 {
			clawAdminFail(w, 400, "描述过长")
			return
		}
		wsID, err := h.clawAdminDiscussionHostWorkspaceID(ctx)
		if err != nil {
			clawAdminFail(w, 500, "缺少可用工作区")
			return
		}
		payload, err := json.Marshal(map[string]string{"description": description})
		if err != nil {
			clawAdminFail(w, 400, "请求参数错误")
			return
		}
		if _, err := h.DB.Exec(ctx, `
			INSERT INTO rongcloud_system_config (workspace_id, config_key, config, config_version)
			VALUES ($1::uuid, $2, $3, 1)
			ON CONFLICT (workspace_id, config_key)
			DO UPDATE SET config = $3,
			              config_version = rongcloud_system_config.config_version + 1,
			              updated_at = now()`,
			wsID, clawAdminDescriptionKeyPrefix+rec.NodeID, payload); err != nil {
			clawAdminFail(w, 500, "保存描述失败")
			return
		}
	}

	h.clawAdminAudit(r, ident, "node_updated", "node", rec.NodeID, map[string]interface{}{
		"name":        body.Name != nil,
		"description": body.Description != nil,
	})

	// 回读，保证返回值就是页面接下来会渲染的那一份。
	names, reserved, _ := h.clawAdminNodeUserNames(ctx)
	descriptions, _ := h.clawAdminNodeDescriptions(ctx)
	hostNodes := h.clawAdminReservedHostNodeKeys(ctx)
	claimants := h.clawAdminNodeClaimants(ctx, []string{rec.RongcloudUserID})
	accountNames, _ := h.clawAdminIMAccounts(ctx)
	claimant := claimants[rec.RongcloudUserID]
	clawAdminOK(w, h.clawAdminNodeRowFor(
		rec, names[rec.RongcloudUserID], descriptions[rec.NodeID], claimant,
		accountNames[claimant], reserved[rec.RongcloudUserID] || hostNodes[rec.NodeID],
		h.clawAdminNodeControls(ctx)[uuidToText(rec.ID)],
	))
}

// ---- DELETE /api/admin/nodes/{id} ----------------------------------------

// ClawAdminDeleteNode 解除绑定：删节点行 + 它的模型目录 + 融云好友边。复用
// UnbindNode，与 C 端「取消绑定」同一套语义（融云账号本身保留，重新绑定会复用，
// 免得同一个 agent 出现两个账号）。
func (h *Handler) ClawAdminDeleteNode(w http.ResponseWriter, r *http.Request) {
	ident := h.requireClawAdmin("node:write", w, r)
	if ident == nil {
		return
	}
	ctx := r.Context()
	rec, found, err := h.clawAdminNodeByPathID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		clawAdminFail(w, 500, "设备查找失败")
		return
	}
	if !found {
		clawAdminFail(w, 404, "设备不存在")
		return
	}
	if h.RongCloudNode == nil {
		clawAdminFail(w, 503, "RongCloud 集成未配置")
		return
	}

	claimants := h.clawAdminNodeClaimants(ctx, []string{rec.RongcloudUserID})
	// UnbindNode 内部会把 claimed_by_user_id 投影列清掉，需要节点服务持有连接池。
	h.clawAttachNodeClaimDB()
	if err := h.RongCloudNode.UnbindNode(ctx, rec.dbNode(), claimants[rec.RongcloudUserID]); err != nil {
		clawAdminFail(w, 500, "删除设备失败")
		return
	}
	h.RongCloudNode.InvalidateNodeClaimants()

	h.clawAdminAudit(r, ident, "node_deleted", "node", rec.NodeID, map[string]interface{}{
		"rongcloud_id": rec.RongcloudUserID,
		"ai_type":      rec.AIType,
	})
	clawAdminOK(w, map[string]interface{}{"node_id": rec.NodeID})
}

// ---- POST /api/admin/nodes/{id}/start & /stop ------------------------------
//
// 启停是异步语义，页面按钮的文案就是「启动指令已发送」。能真正拉起/杀掉 agent 的
// 是设备上的 supervisor 主进程，它按固定间隔轮询 /api/claw/device/control 并把自己的
// 子进程集合收敛到期望状态（见 claw_device_control.go 的注释：为什么不能走 IM）。
//
// 这里刻意不写 rongcloud_node.deploy_status：IsOnline 读的是服务端心跳表，不是这一
// 列，写它只会让页面标签变一下而设备毫无变化 —— 正是这次要消除的那种「假成功」。

func (h *Handler) ClawAdminStartNode(w http.ResponseWriter, r *http.Request) {
	h.clawAdminSetNodeDesiredState(w, r, rongcloud.NodeDesiredRunning)
}

func (h *Handler) ClawAdminStopNode(w http.ResponseWriter, r *http.Request) {
	h.clawAdminSetNodeDesiredState(w, r, rongcloud.NodeDesiredStopped)
}

func (h *Handler) clawAdminSetNodeDesiredState(w http.ResponseWriter, r *http.Request, state string) {
	ident := h.requireClawAdmin("node:write", w, r)
	if ident == nil {
		return
	}
	if h.DB == nil {
		clawAdminFail(w, 503, "数据库不可用")
		return
	}
	ctx := r.Context()
	rec, found, err := h.clawAdminNodeByPathID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		clawAdminFail(w, 500, "设备查找失败")
		return
	}
	if !found {
		clawAdminFail(w, 404, "设备不存在")
		return
	}
	// 机器主节点与内置 ops 节点没有可启停的 agent 进程（IsDisplayNode 与设备列表
	// 用的是同一判据），对它们下发指令只会留下一条无人消费的记录。
	if !rongcloud.IsDisplayNode(rec.dbNode()) {
		clawAdminFail(w, 409, "该节点不是可启停的设备")
		return
	}
	version, err := h.clawAdminUpsertNodeControl(ctx, rec.ID, state, ident.AdminID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			clawAdminFail(w, 404, "设备不存在")
			return
		}
		clawAdminFail(w, 500, "下发指令失败")
		return
	}
	action := "node_started"
	if state == rongcloud.NodeDesiredStopped {
		action = "node_stopped"
	}
	h.clawAdminAudit(r, ident, action, "node", rec.NodeID, map[string]interface{}{
		"desired_state": state,
		"version":       version,
	})
	// 指令真正的消费者是设备上的 supervisor（10 秒一轮的 /device/control 轮询），
	// 它活着与否和「目标 agent 自己在不在心跳」是两回事：agent 被停掉后心跳自然
	// 停了，但 supervisor 还在轮询，启动指令 10 秒内就会被执行。回给页面两个字段：
	//   - supervisor_online：这台机器的 supervisor 是否可达（同机任一节点 90s 内
	//     有心跳即视为可达）—— 决定提示文案「约 10 秒内执行」还是「挂起等上线」。
	//   - device_online：目标 agent 自身是否在线（被停掉的 agent 为 false），供
	//     前端区分「agent 没跑」与「机器失联」。
	supervisorOnline := h.clawAdminSupervisorReachable(ctx, rec)
	deliveryDetail := "设备当前不在线，指令已挂起，将在设备上线后执行"
	if h.RongCloudNode == nil {
		// 与 clawAdminNodeStatus 的降级口径一致：集成未配置时说明的是
		// 「服务端读不到心跳」，不是「设备离线」。
		deliveryDetail = "心跳表不可用，指令已记录，将在设备可观测后执行"
	} else if supervisorOnline {
		deliveryDetail = "设备 supervisor 在线，指令将在约 10 秒内执行"
	}
	clawAdminOK(w, map[string]interface{}{
		"node_id":           rec.NodeID,
		"desired_state":     state,
		"version":           version,
		"device_online":     h.RongCloudNode != nil && h.RongCloudNode.IsOnline(rec.ID),
		"supervisor_online": supervisorOnline,
		"delivery_detail":   deliveryDetail,
	})
}

// clawAdminUpsertNodeControl records operator intent and returns the row's new
// version. The version only advances when the state actually changes, so
// pressing 停止 twice is not two distinct commands and cannot re-kill a node the
// operator just started again.
func (h *Handler) clawAdminUpsertNodeControl(ctx context.Context, nodeUUID pgtype.UUID, state, actor string) (int64, error) {
	var version int64
	err := h.DB.QueryRow(ctx, `
		INSERT INTO rongcloud_node_control (node_id, workspace_id, desired_state, desired_version, changed_by)
		SELECT n.id, n.workspace_id, $2, 1, $3
		  FROM rongcloud_node n
		 WHERE n.id = $1
		ON CONFLICT (node_id) DO UPDATE
		   SET desired_state = EXCLUDED.desired_state,
		       desired_version = rongcloud_node_control.desired_version
		                         + CASE WHEN rongcloud_node_control.desired_state IS DISTINCT FROM EXCLUDED.desired_state
		                                THEN 1 ELSE 0 END,
		       changed_by = EXCLUDED.changed_by,
		       updated_at = now()
		RETURNING desired_version`,
		nodeUUID, state, pgtype.Text{String: actor, Valid: actor != ""}).Scan(&version)
	return version, err
}

// ---- PUT /api/admin/nodes/{id}/owner ---------------------------------------

type clawAdminTransferOwnerBody struct {
	UserID         *string `json:"user_id"`
	ExpectedUserID *string `json:"expected_user_id"`
}

// ClawAdminTransferNodeOwner 变更设备归属。归属的真相是融云好友边 —— 旧站把它当
// 「谁的好友列表里有这台设备」，融云也没有「谁加了我」的查询，所以只能按已知的 IM
// 账号逐个反查（node_claim.go）。变更即重建边：从原归属摘掉，挂到新归属。
//
// 不写 rongcloud_node.owner_user_id：实测这一列 12 行全部指向同一个 multica 安装
// 账号（resolveWorkspaceAttribution 取 workspace 的第一个 manager），与 claw_im_users
// 的账号体系 0 匹配且没有映射字段，写它等于写入一个语义错误的归属。
func (h *Handler) ClawAdminTransferNodeOwner(w http.ResponseWriter, r *http.Request) {
	ident := h.requireClawAdmin("node:write", w, r)
	if ident == nil {
		return
	}
	if h.RongCloudNode == nil {
		clawAdminFail(w, 503, "RongCloud 集成未配置")
		return
	}
	ctx := r.Context()
	rec, found, err := h.clawAdminNodeByPathID(ctx, chi.URLParam(r, "id"))
	if err != nil {
		clawAdminFail(w, 500, "设备查找失败")
		return
	}
	if !found {
		clawAdminFail(w, 404, "设备不存在")
		return
	}
	var body clawAdminTransferOwnerBody
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		clawAdminFail(w, 400, "请求参数错误")
		return
	}
	if body.UserID == nil || strings.TrimSpace(*body.UserID) == "" {
		clawAdminFail(w, 400, "缺少目标用户")
		return
	}
	target := strings.TrimSpace(*body.UserID)
	if target == rec.RongcloudUserID {
		clawAdminFail(w, 400, "目标用户不能是设备自身")
		return
	}
	accounts, err := h.clawAdminIMAccounts(ctx)
	if err != nil {
		clawAdminFail(w, 500, "用户查询失败")
		return
	}
	if _, ok := accounts[target]; !ok {
		clawAdminFail(w, 400, "目标用户不存在或未启用")
		return
	}

	names, reserved, _ := h.clawAdminNodeUserNames(ctx)
	hostNodes := h.clawAdminReservedHostNodeKeys(ctx)
	isReserved := reserved[rec.RongcloudUserID] || hostNodes[rec.NodeID]
	if isReserved {
		clawAdminFail(w, 409, "系统保留节点不支持变更归属")
		return
	}

	// 先丢掉服务端缓存，保证 current 反映的是当前好友边而不是 15 秒内的旧快照。
	h.RongCloudNode.InvalidateNodeClaimants()
	current := h.clawAdminNodeClaimants(ctx, []string{rec.RongcloudUserID})[rec.RongcloudUserID]
	if body.ExpectedUserID != nil {
		if expected := strings.TrimSpace(*body.ExpectedUserID); expected != current {
			clawAdminFail(w, 409, "设备归属已被其他操作变更，请刷新后重试")
			return
		}
	}

	if current != target {
		if current != "" {
			if err := h.RongCloudNode.RevokeFriendship(ctx, current, rec.RongcloudUserID); err != nil {
				clawAdminFail(w, 502, "解除原归属失败")
				return
			}
		}
		if _, err := h.RongCloudNode.GrantFriendship(ctx, target, rec.RongcloudUserID, rec.NodeID); err != nil {
			// 尽力把原归属补回去，免得设备在两处都不可见。
			if current != "" {
				_, _ = h.RongCloudNode.GrantFriendship(ctx, current, rec.RongcloudUserID, rec.NodeID)
			}
			clawAdminFail(w, 502, "设置新归属失败")
			return
		}
		// 写路径 ②：好友边已经改到 target，claimed_by_user_id 投影必须同步。
		// 列是读路径的第一跳，写不进去就会一直答旧归属（不像 15s 缓存会过期）。
		h.clawAttachNodeClaimDB()
		if err := h.RongCloudNode.SetNodeClaim(ctx, rec.RongcloudUserID, target); err != nil {
			// 投影写失败不能回滚已经成功的换边；退而求其次把它清成 NULL，
			// 让下一次读回退到好友边反查（那才是真话），而不是留着旧归属。
			if !errors.Is(err, rongcloud.ErrNodeClaimStoreUnavailable) {
				slog.Warn("claw admin: sync node claim after owner transfer failed",
					"node", rec.NodeID, "from", current, "to", target, "error", err)
				if err := h.RongCloudNode.ClearNodeClaim(ctx, rec.RongcloudUserID, ""); err != nil {
					slog.Warn("claw admin: clear node claim after failed sync failed",
						"node", rec.NodeID, "error", err)
				}
			}
		}
		h.RongCloudNode.InvalidateNodeClaimants()
		h.clawAdminAudit(r, ident, "node_owner_changed", "node", rec.NodeID, map[string]interface{}{
			"from": current,
			"to":   target,
		})
	}

	claimants := h.clawAdminNodeClaimants(ctx, []string{rec.RongcloudUserID})
	accountNames, _ := h.clawAdminIMAccounts(ctx)
	descriptions, _ := h.clawAdminNodeDescriptions(ctx)
	claimant := claimants[rec.RongcloudUserID]
	clawAdminOK(w, h.clawAdminNodeRowFor(
		rec, names[rec.RongcloudUserID], descriptions[rec.NodeID], claimant,
		accountNames[claimant], isReserved,
		h.clawAdminNodeControls(ctx)[uuidToText(rec.ID)],
	))
}
