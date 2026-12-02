package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/integrations/rongcloud"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// clawDeviceControlState is one bound agent's run-state, as squeezed out of
// the control table for the asking device.
//
// Version is 0 for an agent that has no control row at all — the state the
// supervisor already assumes on a fresh bind. Sending 0 lets the device tell
// "nothing has ever been asked of me here" from "someone pressed stop", without
// the server having to materialise a row for every node the moment it binds.
type clawDeviceControlState struct {
	Agent        string `json:"agent"`
	NodeID       string `json:"nodeId"`
	DesiredState string `json:"desiredState"`
	Version      int64  `json:"version"`
	// 绑定智能体的使用权限（迁移 607）。随同一次 10s 轮询下发，设备端据此做三件事：
	//   1. allowPrivate 与响应顶层的 ownerUserId 一起构成私聊闸门 —— 服务端没有
	//      私聊派发点（CLI 直接收到 P2P 文本就执行），这道闸门只能在设备端；
	//   2. allowFs 决定 agent 子进程能不能读写本机文件（服务端只下发，不强制）；
	//   3. behaviorPrompt 是每轮注入的行为准则（已是**生效值**，空则填默认模板）。
	AllowPrivate    bool   `json:"allowPrivate"`
	AllowGroup      bool   `json:"allowGroup"`
	AllowDiscussion bool   `json:"allowDiscussion"`
	AllowChatroom   bool   `json:"allowChatroom"`
	AllowFs         bool   `json:"allowFs"`
	BehaviorPrompt  string `json:"behaviorPrompt"`
	// WorkDir 是 owner 配置的 agent 工作目录根（可为空串 = 未配置，设备端用
	// 自己的启动目录）。设备端把它作为子进程 spawn 的 cwd；目录不存在时设备端
	// 自行回退，服务端不校验盘上状态。
	WorkDir string `json:"workDir"`
}

// ClawDeviceControl POST /api/claw/device/control —— agentsbb supervisor 轮询
// 本机各 agent 的期望运行状态。认证与 device/nodes、device/heartbeat 一致（机器节点
// device credential）。
//
// 这是启停指令唯一的投递路径。走 IM 不可行：能真正拉起/杀掉 agent 的是 supervisor
// 主进程，而它不持有融云连接（imlib 是模块级单例，一个 IM 用户只能有一个进程登录），
// 持连接的是它拉起的每个 agent 子进程；且一旦子进程被停掉，「启动」就没有任何进程能
// 收到。所以让始终在线的 supervisor 主动来拉，而不是服务端去找它。
//
// 同一次往返还带 exe 升级：请求体里的 version/platform 是「这台机器的安装版本」，
// 响应体里的 upgrade 是「该不该升级、升到哪个版本、从哪下」。合成一次往返的理由见
// claw_device_upgrade.go 文件头 —— 版本是机器属性，而这是唯一的机器级定时轮询。
func (h *Handler) ClawDeviceControl(w http.ResponseWriter, r *http.Request) {
	if h.RongCloudNode == nil {
		clawJSON(w, 503, 503, "RongCloud 集成未配置", nil)
		return
	}
	var req struct {
		NodeID       string `json:"nodeId"`
		CredentialID string `json:"credentialId"`
		Secret       string `json:"secret"`
		// 旧 CLI 不带这两个字段：那时 version 为空，版本列显示「未知」，
		// upgrade 分支自然不会被触发（服务端不会给没上报过平台的机器下发
		// Windows 升级指令）。
		Version  string `json:"version"`
		Platform string `json:"platform"`
		// Hostname 是设备操作系统的主机名。1.3.4 起随这次 10 秒轮询一起上报，
		// 后台「机器名称」在昵称为空时用它兜底（老版本不带，保持库里已有值）。
		Hostname string `json:"hostname"`
		// InstallDir 是 CLI 可执行文件所在目录（process.execPath 的 dirname），
		// 供后台详情页给用户精确到路径的排查指引。旧 CLI 不带：为空则 upsert
		// 保留库里已有值，不会把已上报的目录擦掉。
		InstallDir string `json:"installDir"`
		// ServiceReady 是这台机器的**常驻自愈**是否就位（掉线后会不会自己回来）。
		// 用 *bool 而不是 bool：老 CLI 根本不带这个字段，若按 false 处理会把所有
		// 存量设备误标成「不会自愈」；只有明确带了才落库。
		ServiceReady *bool `json:"serviceReady"`
		// ServiceDetail 是没就位的原因，给人看的一句话（页面直接显示）。
		ServiceDetail string `json:"serviceDetail"`
		// Observed 是设备对本机各 agent **实际状态**的回执（见 clawDeviceObservedState）。
		// 服务端把它贴在对应的控制指令行上，页面才能把「已下发」与「已生效/失败」分开。
		Observed []clawDeviceObservedState `json:"observed"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil ||
		req.NodeID == "" || req.CredentialID == "" || req.Secret == "" {
		clawJSON(w, 400, 400, "缺少设备凭据", nil)
		return
	}
	// 先拿机器节点：升级行是按机器存的，需要它的 uuid/workspace/machine_id。
	// 这条查一次与 AgentNodesForDevice 内部的校验重复，但那是已索引的主键查询，
	// 每 10 秒一次可以接受；把机器维度拆出来比让 AgentNodesForDevice 顺手返回
	// 一个调用方多半不关心的结构更不容易出错。
	machineNode, err := h.RongCloudNode.AuthorizeDevice(r.Context(), req.NodeID, req.CredentialID, req.Secret)
	if err != nil {
		if errors.Is(err, rongcloud.ErrInvalidDeviceCredential) {
			clawJSON(w, 401, 401, "设备凭据无效", nil)
			return
		}
		slog.Warn("claw: device control machine lookup failed", "nodeId", req.NodeID, "error", err)
		clawJSON(w, 500, 500, "查询设备控制状态失败", nil)
		return
	}
	refs, err := h.RongCloudNode.AgentNodesForDevice(r.Context(), req.NodeID, req.CredentialID, req.Secret)
	if err != nil {
		if errors.Is(err, rongcloud.ErrInvalidDeviceCredential) {
			clawJSON(w, 401, 401, "设备凭据无效", nil)
			return
		}
		slog.Warn("claw: device control lookup failed", "nodeId", req.NodeID, "error", err)
		clawJSON(w, 500, 500, "查询设备控制状态失败", nil)
		return
	}
	states, err := h.clawAdminDeviceControlStates(r.Context(), refs)
	if err != nil {
		slog.Warn("claw: device control state read failed", "nodeId", req.NodeID, "error", err)
		clawJSON(w, 500, 500, "查询设备控制状态失败", nil)
		return
	}
	// 权限与认领者单独查一次（一条按 rc id 的批量查询），失败按「设备控制状态
	// 读不出来」同等级处理：这一屏的每一项都是设备端用来决定「怎么干活」的输入，
	// 少下发比下发错更危险 —— 500 会让设备保留上一轮的认知，二进制默认值
	// （全 false）会让在用 agent 集体不响应。
	perms, ownerUserID, err := h.clawAgentPermissionRows(r.Context(), refs, machineNode)
	if err != nil {
		slog.Warn("claw: device agent permission read failed", "nodeId", req.NodeID, "error", err)
		clawJSON(w, 500, 500, "查询智能体权限失败", nil)
		return
	}
	applyDevicePermissions(states, refs, perms)
	// ownerUserId 是 CLI 判定「这条私聊是不是主人发的」的唯一依据（私聊派发不经
	// 服务端，见上方 allowPrivate 的说明）。未认领时给空串：CLI 对空串按「不是
	// 主人」处理，也就是私聊闸门默认关闭 —— 与新绑定 agent 权限默认全关一致。
	payload := map[string]interface{}{"agents": states, "ownerUserId": ownerUserID}
	if h.DB != nil {
		version := strings.TrimSpace(req.Version)
		platform := strings.TrimSpace(req.Platform)
		hostname := strings.TrimSpace(req.Hostname)
		installDir := strings.TrimSpace(req.InstallDir)
		if version != "" || platform != "" || hostname != "" || installDir != "" {
			// 版本上报失败绝不影响启停：下一轮再报就是了。
			if err := h.clawDeviceRecordUpgradeState(r.Context(), machineNode, version, platform, hostname, installDir, 0); err != nil {
				slog.Warn("claw: device version report failed",
					"machine", machineIDForDevice(machineNode), "error", err)
			}
		}
		// 来源 IP 与版本上报分开：这条**不依赖设备带任何字段**，老 CLI 也照样有值
		// （服务端看到的就是这台机器出口）。同样是失败不影响启停。
		if err := h.clawDeviceRecordRemoteIP(r.Context(), machineNode, clawDeviceObservedIP(r)); err != nil {
			slog.Warn("claw: device remote ip record failed",
				"machine", machineIDForDevice(machineNode), "error", err)
		}
		// 常驻自愈状态：没就位就意味着「这台机器掉线后不会自己回来」，页面要能说出来。
		// 与版本上报一样，失败不影响启停。
		if err := h.clawDeviceRecordServiceHealth(r.Context(), machineNode, req.ServiceReady, req.ServiceDetail); err != nil {
			slog.Warn("claw: device service health record failed",
				"machine", machineIDForDevice(machineNode), "error", err)
		}
		// 启停回执：设备说它现在实际是什么状态。写在读期望状态之后、返回之前都行，
		// 因为这一轮的响应已经按「读到的期望」构造好了 —— 回执只影响管理端页面。
		if err := h.clawDeviceRecordAppliedStates(r.Context(), refs, req.Observed); err != nil {
			slog.Warn("claw: device control ack record failed",
				"machine", machineIDForDevice(machineNode), "error", err)
		}
		intent, err := h.clawDeviceUpgradeIntent(r.Context(), machineNode, version)
		if err != nil {
			slog.Warn("claw: device upgrade intent failed",
				"machine", machineIDForDevice(machineNode), "error", err)
		}
		if intent != nil {
			payload["upgrade"] = intent
		}
	}
	clawJSON(w, 200, 200, "", payload)
}

func (h *Handler) clawAdminDeviceControlStates(ctx context.Context, refs []rongcloud.AgentNodeRef) ([]clawDeviceControlState, error) {
	overrides, err := h.clawAdminDeviceControlOverrides(ctx, refs)
	if err != nil {
		return nil, err
	}
	return applyDeviceControlOverrides(refs, overrides), nil
}

// clawAdminDeviceControlOverrides reads the stored control rows for refs, keyed
// by node uuid text.
func (h *Handler) clawAdminDeviceControlOverrides(ctx context.Context, refs []rongcloud.AgentNodeRef) (map[string]clawDeviceControlState, error) {
	overrides := make(map[string]clawDeviceControlState, len(refs))
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref.ID.Valid {
			ids = append(ids, ref.ID.String())
		}
	}
	if len(ids) == 0 || h.DB == nil {
		return overrides, nil
	}
	// node_id::text rather than = ANY($1::uuid[]): the caller already holds the
	// uuids as text, and comparing as text avoids depending on how pgx infers
	// the array element type from a []string.
	rows, err := h.DB.Query(ctx, `
		SELECT node_id::text, desired_state, desired_version
		FROM rongcloud_node_control
		WHERE node_id::text = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, state string
		var version int64
		if err := rows.Scan(&id, &state, &version); err != nil {
			return nil, err
		}
		overrides[id] = clawDeviceControlState{DesiredState: state, Version: version}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return overrides, nil
}

// applyDeviceControlOverrides merges stored rows over the "running by default"
// baseline. Agents with no row default to running: the supervisor's baseline is
// "start everything bound", and only an explicit operator decision overrides
// it. Pure, so that rule is unit-testable without a database.
func applyDeviceControlOverrides(refs []rongcloud.AgentNodeRef, overrides map[string]clawDeviceControlState) []clawDeviceControlState {
	states := make([]clawDeviceControlState, 0, len(refs))
	for _, ref := range refs {
		state := clawDeviceControlState{
			Agent:        ref.Agent,
			NodeID:       ref.NodeID,
			DesiredState: rongcloud.NodeDesiredRunning,
		}
		if ref.ID.Valid {
			if row, ok := overrides[ref.ID.String()]; ok {
				if row.DesiredState != "" {
					state.DesiredState = row.DesiredState
				}
				state.Version = row.Version
			}
		}
		states = append(states, state)
	}
	return states
}

// clawAgentPermissionRows 一次查出本机全部 agent 的权限位与认领者，并算出响应
// 顶层的 ownerUserId。
//
// 为什么不复用 AgentNodesForDevice 顺带返回：那个方法在 rongcloud 包里、只服务
// 设备认证，把权限塞进 AgentNodeRef 会让「凭证校验」和「权限下发」这两个变更
// 节奏不同的东西绑在一起。这里一次索引查询（rc id 数组）就够，10s 一次的开销
// 可以忽略。
//
// ownerUserId 优先取机器主节点的认领者 —— 整台设备的归属就是它。机器节点未认领
// 时退到第一个已认领的 agent：绑定流程里 agent 与机器节点共享同一个认领者，只取
// 机器节点会让「机器节点没写过投影、agent 写过」的历史数据把私聊闸门全关掉。
func (h *Handler) clawAgentPermissionRows(
	ctx context.Context,
	refs []rongcloud.AgentNodeRef,
	machineNode db.RongcloudNode,
) (map[string]db.ListRongCloudNodePermissionsByRcUserIDsRow, string, error) {
	perms := make(map[string]db.ListRongCloudNodePermissionsByRcUserIDsRow, len(refs))
	ownerUserID := ""
	if machineNode.ClaimedByUserID.Valid {
		ownerUserID = machineNode.ClaimedByUserID.String
	}
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		if ref.RongcloudUserID != "" {
			ids = append(ids, ref.RongcloudUserID)
		}
	}
	if len(ids) == 0 || h.Queries == nil {
		return perms, ownerUserID, nil
	}
	rows, err := h.Queries.ListRongCloudNodePermissionsByRcUserIDs(ctx, ids)
	if err != nil {
		return nil, "", err
	}
	for _, row := range rows {
		perms[row.RongcloudUserID] = row
	}
	if ownerUserID == "" {
		for _, ref := range refs {
			if row, ok := perms[ref.RongcloudUserID]; ok && row.ClaimedByUserID.Valid && row.ClaimedByUserID.String != "" {
				ownerUserID = row.ClaimedByUserID.String
				break
			}
		}
	}
	return perms, ownerUserID, nil
}

// applyDevicePermissions 按 rc id 把权限位贴到 states 上。
//
// states 与 refs 由 applyDeviceControlOverrides 按同一顺序产出（同一份 refs、同一
// 个循环），所以按下标对齐即可；长度不一致时只贴能对齐的部分，绝不 panic ——
// 这条路径跑在每 10s 一次的轮询里，崩一次就是整台设备的智能体全部失联。
//
// 纯函数（不发查询），便于单测：权限缺失（map 里没有这个 rc id，或节点行还没
// 迁移）时保持零值 = 全关 + 默认模板，即 fail-closed。
func applyDevicePermissions(states []clawDeviceControlState, refs []rongcloud.AgentNodeRef, perms map[string]db.ListRongCloudNodePermissionsByRcUserIDsRow) {
	for i := range states {
		if i >= len(refs) {
			return
		}
		row, ok := perms[refs[i].RongcloudUserID]
		if !ok {
			states[i].BehaviorPrompt = rongcloud.EffectiveAgentBehaviorPrompt("")
			continue
		}
		states[i].AllowPrivate = row.AllowPrivate
		states[i].AllowGroup = row.AllowGroup
		states[i].AllowDiscussion = row.AllowDiscussion
		states[i].AllowChatroom = row.AllowChatroom
		states[i].AllowFs = row.AllowFs
		// 下发的是**生效值**：设备端不该知道「默认模板」这个概念，也不该各自
		// 维护一份文案（三端漂移会让同一个 agent 在不同场景有两套准则）。
		states[i].BehaviorPrompt = rongcloud.EffectiveAgentBehaviorPrompt(row.BehaviorPrompt)
		if row.WorkDir.Valid {
			states[i].WorkDir = strings.TrimSpace(row.WorkDir.String)
		}
	}
}


// ---- 按账号启停（设备端 / 运维助手） ---------------------------------------
//
// 管理端一直是按节点启停（/api/admin/nodes/{id}/start|stop），但设备侧的运维
// 助手只有整机级的 `agentsbb stop/restart` —— 一句话就能把同机其他账号
// 的智能体一起拉下来。这条接口把「启停某一个智能体」的能力下放到设备凭据，
// 让运维助手（以及后台）用同一张 control 表、同一套收敛逻辑，粒度收窄到账号。

// controlActor 是发起启停的节点身份。
type controlActor struct {
	NodeID          string
	RongcloudUserID string
	AIType          string
	// IsMachine 真 = 机器主节点（supervisor 的凭据）。它代表整台设备，可以
	// 操作本机任意 agent —— 与后台管理端同一语义。
	IsMachine bool
}

// controlTargetAllowed 决定 actor 能不能启停 target。规则按优先级：
//
//  1. 机器主节点：本机任意 agent（supervisor / 后台语义）；
//  2. per-agent 运维节点（"<ownerRC>_ops"）：只允许它服务的那个账号 ——
//     「每个设备的运维助手只准操作本账号」在服务端的落点。CLI 的
//     CLAWMESSENGER_OPS_SCOPE 是第一道，绕不过这里这一道；
//  3. 机器级 ops（旧 CLI，去掉 "_ops" 不命中本机任何 agent）：全机兼容；
//  4. 其他 agent 节点：只允许操作自己。
//
// 纯函数，便于单测（不碰 DB / IM）。
func controlTargetAllowed(actor controlActor, refs []rongcloud.AgentNodeRef, target rongcloud.AgentNodeRef) bool {
	if actor.IsMachine {
		return true
	}
	if owner, perAgent := perAgentOpsOwner(actor.RongcloudUserID, refs); perAgent {
		return target.RongcloudUserID != "" && target.RongcloudUserID == owner
	}
	if actor.AIType == rongcloud.OpsAgentType {
		return true
	}
	return actor.NodeID != "" && actor.NodeID == target.NodeID
}

// matchControlTarget 在本机 agent 清单里找 req.Target 指向的那一个。
//
// 三种写法都认：agent 名（hermes）、节点 uuid、融云 id（rc_node_<key>_hermes）。
//
// 认融云 id 是给老设备的兜底：0.2.45 及更早的 CLI 从 <machineRC>_<agent> 里
// 取 agent 名时算错，会把 rc_node_<key> 当 target 发上来。只认名字的话它们一律
// 404「本机没有这个智能体」，而 CLI 又把 404 译成「接口还没上线」——用户看到
// 的是「服务端要升级」，实际是名字算错了（2026-10-20 12:43 的现场）。
// 认了 rc id，这些设备不升级也能按账号启停；权限仍由 controlTargetAllowed 判。
func matchControlTarget(refs []rongcloud.AgentNodeRef, target string) *rongcloud.AgentNodeRef {
	if target == "" {
		return nil
	}
	for i := range refs {
		if refs[i].NodeID == target || refs[i].Agent == target || refs[i].RongcloudUserID == target {
			return &refs[i]
		}
	}
	return nil
}

// perAgentOpsOwner 判定 rc 是否 per-agent 运维账号，并返回它服务的 agent rc。
//
// 旧机器级 ops 也叫 "rc_node_<key>_ops"，同样以 "_ops" 结尾，所以不能只看
// 后缀：去掉后缀后必须命中本机某个 agent 的融云 id，才算 per-agent。
func perAgentOpsOwner(rcUserID string, refs []rongcloud.AgentNodeRef) (string, bool) {
	if !strings.HasSuffix(rcUserID, "_ops") {
		return "", false
	}
	owner := strings.TrimSuffix(rcUserID, "_ops")
	for _, ref := range refs {
		if ref.RongcloudUserID == owner {
			return owner, true
		}
	}
	return "", false
}

// ClawDeviceControlSet POST /api/claw/device/control/set —— 设备端按账号启停。
//
// 认证与 device/control 一致（设备凭据）。action: start | stop | restart。
// restart 复用 running 状态，但把 desired_version 强制 +1；supervisor 看到
// 「状态没变、版本变了」就杀进程重拉 —— 只重启这一个 agent，不碰别人。
func (h *Handler) ClawDeviceControlSet(w http.ResponseWriter, r *http.Request) {
	if h.RongCloudNode == nil {
		clawJSON(w, 503, 503, "RongCloud 集成未配置", nil)
		return
	}
	if h.DB == nil {
		clawJSON(w, 503, 503, "数据库不可用", nil)
		return
	}
	var req struct {
		NodeID       string `json:"nodeId"`
		CredentialID string `json:"credentialId"`
		Secret       string `json:"secret"`
		Target       string `json:"target"`
		Action       string `json:"action"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil ||
		req.NodeID == "" || req.CredentialID == "" || req.Secret == "" || req.Target == "" {
		clawJSON(w, 400, 400, "缺少设备凭据或目标智能体", nil)
		return
	}

	desired := rongcloud.NodeDesiredRunning
	forceRestart := false
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "", "start":
		desired = rongcloud.NodeDesiredRunning
	case "stop":
		desired = rongcloud.NodeDesiredStopped
	case "restart":
		desired = rongcloud.NodeDesiredRunning
		forceRestart = true
	default:
		clawJSON(w, 400, 400, "action 只能是 start / stop / restart", nil)
		return
	}

	ctx := r.Context()
	actorNode, err := h.RongCloudNode.AuthorizeDevice(ctx, req.NodeID, req.CredentialID, req.Secret)
	if err != nil {
		if errors.Is(err, rongcloud.ErrInvalidDeviceCredential) {
			clawJSON(w, 401, 401, "设备凭据无效", nil)
			return
		}
		slog.Warn("claw: device control actor lookup failed", "nodeId", req.NodeID, "error", err)
		clawJSON(w, 500, 500, "校验设备凭据失败", nil)
		return
	}
	refs, err := h.RongCloudNode.AgentNodesForDevice(ctx, req.NodeID, req.CredentialID, req.Secret)
	if err != nil {
		if errors.Is(err, rongcloud.ErrInvalidDeviceCredential) {
			clawJSON(w, 401, 401, "设备凭据无效", nil)
			return
		}
		slog.Warn("claw: device control refs failed", "nodeId", req.NodeID, "error", err)
		clawJSON(w, 500, 500, "查询本机智能体失败", nil)
		return
	}

	target := matchControlTarget(refs, req.Target)
	if target == nil {
		clawJSON(w, 404, 404, "本机没有这个智能体", nil)
		return
	}
	if !target.ID.Valid {
		clawJSON(w, 409, 409, "该智能体还没有可控制的节点记录", nil)
		return
	}

	actorIsMachine := true
	for _, ref := range refs {
		if ref.ID == actorNode.ID {
			actorIsMachine = false
			break
		}
	}
	actor := controlActor{
		NodeID:          actorNode.NodeID,
		RongcloudUserID: actorNode.RongcloudUserID,
		AIType:          actorNode.AiType.String,
		IsMachine:       actorIsMachine,
	}
	if !controlTargetAllowed(actor, refs, *target) {
		clawJSON(w, 403, 403, "只能操作本账号的智能体", nil)
		return
	}

	version, err := h.clawDeviceSetNodeControl(ctx, target.ID, desired, "device:"+actorNode.NodeID, forceRestart)
	if err != nil {
		slog.Warn("claw: device control write failed",
			"nodeId", req.NodeID, "target", target.NodeID, "error", err)
		clawJSON(w, 500, 500, "下发启停指令失败", nil)
		return
	}
	clawJSON(w, 200, 200, "", map[string]interface{}{
		"agent":        target.Agent,
		"nodeId":       target.NodeID,
		"desiredState": desired,
		"version":      version,
		"restart":      forceRestart,
	})
}

// clawDeviceSetNodeControl writes operator intent. forceVersion=true 时无论
// 状态是否变化都推进版本（restart 的语义：状态仍是 running，但要求重拉）。
func (h *Handler) clawDeviceSetNodeControl(
	ctx context.Context,
	nodeUUID pgtype.UUID,
	state, actor string,
	forceVersion bool,
) (int64, error) {
	var version int64
	err := h.DB.QueryRow(ctx, `
		INSERT INTO rongcloud_node_control (node_id, workspace_id, desired_state, desired_version, changed_by)
		SELECT n.id, n.workspace_id, $2, 1, $3
		  FROM rongcloud_node n
		 WHERE n.id = $1
		ON CONFLICT (node_id) DO UPDATE
		   SET desired_state = EXCLUDED.desired_state,
		       desired_version = rongcloud_node_control.desired_version
		                         + CASE WHEN $4 OR rongcloud_node_control.desired_state IS DISTINCT FROM EXCLUDED.desired_state
		                                THEN 1 ELSE 0 END,
		       changed_by = EXCLUDED.changed_by,
		       updated_at = now()
		RETURNING desired_version`,
		nodeUUID, state, pgtype.Text{String: actor, Valid: actor != ""}, forceVersion).Scan(&version)
	return version, err
}
