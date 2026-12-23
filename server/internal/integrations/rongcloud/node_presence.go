package rongcloud

// node_presence.go 统一「节点现在是否在线」的判定口径。
//
// rongcloud_node.deploy_status 在 Python 原版里并不是权威状态，而是「最近一次
// 观测到的在线状态」缓存：
//   - system_host._node_is_available 先查融云 presence，再 _sync_cached_presence
//     把结果 UPDATE 回 im_nodes.deploy_status；
//   - /api/claw/node/<id>/online 那一类查询同理，每次都把 presence 写回列。
//
// Go 移植时保留了这个列、却没有任何写入者（建节点时写死 offline，之后无人更新），
// 于是所有读列的判定都变成恒假：圆桌布置弹窗点「推荐角色」必报 SYSTEM_HOST_OFFLINE，
// 圆桌创建时也挑不出任何可用设备。这里按原版语义把权威信号换回融云 presence ——
// 服务端下发到设备的命令本身就走的融云 P2P，设备进程掉线就是收不到。

import (
	"context"
	"log/slog"
	"strings"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// presenceTargetForRCID 返回真正需要查询融云在线状态的账号 id。
// 单账号模式下节点/成员的虚拟融云 id 不再单独注册账号，所有 agent 复用
// 认领用户的共享账号；此时必须查共享账号的在线状态，否则会永远判离线。
func presenceTargetForRCID(ctx context.Context, routeFor func(context.Context, string) DeliveryRoute, rcID string) string {
	target := strings.TrimSpace(rcID)
	if routeFor == nil || target == "" {
		return target
	}
	route := routeFor(ctx, target)
	if route.Enabled && strings.TrimSpace(route.TransportTargetID) != "" {
		return strings.TrimSpace(route.TransportTargetID)
	}
	return target
}

// nodeIsOnline 报告节点当前是否在线。client/rongcloud id 缺失时（单测或未装配
// 融云凭据）回落读 deploy_status 列，保持历史行为。
//
// presence 查询失败按离线处理（fail closed）：命令发不出去，讨论/房间都驱动不了，
// 谎报在线只会让流程走到更靠后的地方再失败。这一点与原版 _rongcloud_online 一致。
//
// 判定语义**没有变**：权威信号仍然是融云 /user/checkOnline.json。变的只是同一次
// 观测在 nodePresenceCacheTTL（4s）内会被复用 —— 一轮推荐要对 N 台候选设备做
// 同一件事，串行逐台问一遍是 1-4s × N 的主要来源。失败结果不缓存（见
// node_presence_cache.go 的文件头注释）。
func nodeIsOnline(ctx context.Context, client *rongcloudAPIClient, node db.RongcloudNode) bool {
	return nodeIsOnlineWithRoute(ctx, client, nil, node)
}

// nodeIsOnlineWithRoute 与 nodeIsOnline 同语义，但支持单账号路由：在线判定
// 针对实际承载该节点的融云账号（共享账号），而不是未注册的虚拟节点 id。
func nodeIsOnlineWithRoute(ctx context.Context, client *rongcloudAPIClient, routeFor func(context.Context, string) DeliveryRoute, node db.RongcloudNode) bool {
	target := presenceTargetForRCID(ctx, routeFor, node.RongcloudUserID)
	if client == nil || target == "" {
		return node.DeployStatus == "online"
	}
	if online, hit := client.presence.lookup(target); hit {
		return online
	}
	online, err := client.checkOnline(ctx, target)
	if err != nil {
		// 查询失败按离线处理（fail closed），但必须留痕：静默吞掉会让「节点真的
		// 掉线」与「融云 API 打不通/凭据不对」看起来完全一样，排查时只能靠猜。
		slog.Warn("rongcloud: 节点在线查询失败，按离线处理",
			"node_id", node.NodeID,
			"rongcloud_user_id", target,
			"error", err)
		return false
	}
	client.presence.store(target, online)
	return online
}

// nodePresenceByRCID 是 nodeIsOnline 的「只有融云 id、没有节点行」版本，供
// 群聊/聊天室的按序派发使用（成员表只带 rongcloud_user_id）。
//
// 与 nodeIsOnline 的差别只有一个，但很关键：它把「这次问不出结论」与「确实
// 离线」分开返回（known）。派发方只在 known && !online 时才跳过成员 ——
// 拿不到结论时宁可照旧派发（让超时/派发失败分支兜底），也不能因为一次接口
// 抖动把所有发言者都判成离线，那样用户看到的是一屋子占位气泡。
//
// 同样复用 client.presence 的短 TTL 缓存：一次接力里同一位成员只会在自己那
// 一轮被问到（轮间隔以秒/分钟计），缓存主要用来吸收「同一轮内重复确认」。
func nodePresenceByRCID(ctx context.Context, client *rongcloudAPIClient, rcID string) (online bool, known bool) {
	return nodePresenceByRCIDWithRoute(ctx, client, nil, rcID)
}

// nodePresenceByRCIDWithRoute 是单账号感知的成员在线判定：成员表里存的是虚拟
// 融云 id，真实连接在共享账号上，查询前先经 routeFor 解析出实际目标账号。
func nodePresenceByRCIDWithRoute(ctx context.Context, client *rongcloudAPIClient, routeFor func(context.Context, string) DeliveryRoute, rcID string) (online bool, known bool) {
	target := presenceTargetForRCID(ctx, routeFor, rcID)
	if client == nil || target == "" {
		return false, false
	}
	if online, hit := client.presence.lookup(target); hit {
		return online, true
	}
	online, known, err := client.checkOnlinePresence(ctx, target)
	if err != nil {
		slog.Warn("rongcloud: 成员在线查询失败，按未知处理（不跳过）",
			"rongcloud_user_id", target,
			"error", err)
		return false, false
	}
	if !known {
		// 响应里没有 status：协议/网关异常。不落缓存（未知不是观测值），也不
		// 当成离线 —— 调用方会照旧派发。
		return false, false
	}
	client.presence.store(target, online)
	return online, true
}

// syncNodePresenceCache 把一次 presence 观测写回 rongcloud_node.deploy_status。
// 只在观测值与列值不一致时写，避免热点路径上产生无谓的 UPDATE。
// 写失败不影响判定（列只是缓存，不是权威状态）。
func syncNodePresenceCache(ctx context.Context, queries *db.Queries, node db.RongcloudNode, online bool) {
	if queries == nil {
		return
	}
	want := "offline"
	if online {
		want = "online"
	}
	if node.DeployStatus == want {
		return
	}
	_, _ = queries.UpdateRongCloudNodeDeployStatus(ctx, db.UpdateRongCloudNodeDeployStatusParams{
		ID:           node.ID,
		DeployStatus: want,
	})
}
