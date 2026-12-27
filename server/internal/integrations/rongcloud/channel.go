package rongcloud

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/multica-ai/multica/server/internal/integrations/channel"
)

type rongcloudChannel struct {
	cfg           channel.Config
	creds         credentials
	client        *rongcloudAPIClient
	systemHandler *systemHandler
	registrar     WebhookRegistrar
	handler       channel.InboundHandler
	// opsChat 与管理端 HTTP 侧共用同一实例；webhook 在这里把设备回包先交给它认领。
	opsChat *OpsChatBroker
	// agentMessages claims agent_reply envelopes before generic dispatch.
	agentMessages *AgentMessageBroker
	logger        *slog.Logger
	ctx           context.Context
	cancel        context.CancelFunc
	// commands 用于丢弃融云重投的命令回调（见 command_dispatch.go）。
	commands commandDedup
	// chatroomInterject 让聊天室真人文本消息在有活跃 v3 讨论时自动落成插话，
	// 兜住前端状态滞后导致发言退化成普通群消息、agent 读不到的窗口。
	// 由 registration 在 discussionRuntime 装配完成后注入，nil 表示不启用。
	chatroomInterject chatroomInterjectHook
}

func (c *rongcloudChannel) Type() channel.Type {
	return TypeRongCloud
}

func (c *rongcloudChannel) Capabilities() channel.Capability {
	return channel.CapText
}

func (c *rongcloudChannel) Connect(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	c.ctx = ctx
	c.cancel = cancel

	installationID := c.installationID()
	if err := c.registrar.Register(installationID, c.handleWebhook); err != nil {
		return fmt.Errorf("rongcloud: register webhook: %w", err)
	}

	c.logger.Info("rongcloud channel connected", "installation_id", installationID)
	// P7：交互轮次引擎的恢复扫描。派发命令的 available_at 就是该轮的等待上限，
	// 到点仍未被设备回包的命令按超时处理（重试 / 跳过 / 判定失败）。它是持久
	// outbox 上的扫描，因此进程重启后也能接着推进，不需要内存态。
	if rt := c.systemHandler.discussionRuntime; rt != nil {
		go c.runInteractiveSweep(ctx, rt)
		go c.runDiscussionSetupGC(ctx, rt)
	}
	<-ctx.Done()
	c.registrar.Unregister(installationID)
	c.logger.Info("rongcloud channel disconnected", "installation_id", installationID)
	return nil
}

// runInteractiveSweep 周期驱动 v3 轮次引擎的超时恢复，直到 channel 上下文结束。
func (c *rongcloudChannel) runInteractiveSweep(ctx context.Context, rt *discussionRuntime) {
	ticker := time.NewTicker(interactiveSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rt.interactiveSweep(ctx)
		}
	}
}

// runDiscussionSetupGC 周期回收超时的 configuring 半成品讨论组（拍板：5 分钟扫一次，
// 超 10 分钟无交互即回收）。扫描是持久表查询，进程重启安全，无内存态。
func (c *rongcloudChannel) runDiscussionSetupGC(ctx context.Context, rt *discussionRuntime) {
	ticker := time.NewTicker(discussionSetupGCInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rt.sweepAbandonedSetups(ctx)
		}
	}
}

func (c *rongcloudChannel) Disconnect(ctx context.Context) error {
	if c.cancel != nil {
		c.cancel()
	}
	installationID := c.installationID()
	c.registrar.Unregister(installationID)
	c.logger.Info("rongcloud channel disconnected", "installation_id", installationID)
	return nil
}

func (c *rongcloudChannel) Send(ctx context.Context, out channel.OutboundMessage) (channel.SendResult, error) {
	content := encodeTextContent(out.Text)
	msgUID, err := c.client.sendPrivateMessage(ctx, c.creds.SystemNodeID, out.ChatID, objectNameText, content)
	if err != nil {
		return channel.SendResult{}, fmt.Errorf("rongcloud: send: %w", err)
	}
	return channel.SendResult{MessageID: msgUID}, nil
}

func (c *rongcloudChannel) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if !verifyWebhookSignature(c.creds.AppSecret, r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	msg, err := parseWebhookPayload(r)
	if err != nil {
		c.logger.Error("rongcloud: parse webhook payload", "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}

	// 管理端运维对话的设备回包必须最先认领：它既有 chat_stream 自定义消息
	// （下面 isStreamMessage 只认 RC:StreamMsg，会漏进通用分发器），也有
	// RC:TxtMsg 全文兜底（会被当成一条新的用户消息，可能触发系统账号回声）。
	// 没有在途请求时 Accept 一律返回 false，既有链路行为完全不变。
	if c.agentMessages != nil && c.agentMessages.Accept(r.Context(), msg) {
		w.WriteHeader(http.StatusOK)
		return
	}
	if c.opsChat != nil && c.opsChat.Accept(msg) {
		w.WriteHeader(http.StatusOK)
		return
	}

	msgID := msg.MsgUID
	if msgID == "" {
		msgID = fmt.Sprintf("%s_%s_%s", msg.FromUserID, msg.ToUserID, msg.MsgTimeStamp)
	}

	if isCommandMessage(msg.ObjectName) {
		if isDiscussionEventBroadcast(msg) {
			// 服务端代发的讨论事件广播回灌（发送者可能是发言节点）。不是命令，
			// 直接确认丢弃，别进命令分发。
			w.WriteHeader(http.StatusOK)
			return
		}
		if isCommandResult(msg) {
			// 设备回包只做内存里的一次转交（唤醒 broker / 投给讨论协调器），
			// 必须同步且立即，别拖慢等待方。
			c.systemHandler.handleNodeMessage(r.Context(), msg)
			w.WriteHeader(http.StatusOK)
			return
		}
		if isModelCatalogResponse(msg) {
			// 模型目录回包同理（管理端「供应商 → 模型」选择器）。
			// 它和 command_result 一样是「设备在回答服务端发起的一次请求」，
			// 必须同步转交 broker；落到下面的命令分发器里只会被当未知命令丢掉，
			// 管理端于是永远拿不到目录。
			c.systemHandler.handleNodeMessage(r.Context(), msg)
			w.WriteHeader(http.StatusOK)
			return
		}
		// 命令一律先 200 再处理：recommendRoles / createRoundtable 要走融云
		// P2P 下发给设备、等设备端 agent 跑完才回包，同步做会让融云的回调
		// 客户端先超时断开（r.Context() 被取消，回包发不出去），还会触发重投
		// 让设备重复执行。详见 command_dispatch.go。
		c.dispatchCommandAsync(r.Context(), msg)
		w.WriteHeader(http.StatusOK)
		return
	}

	if isStreamMessage(msg.ObjectName) {
		c.systemHandler.handleNodeMessage(r.Context(), msg)
		w.WriteHeader(http.StatusOK)
		return
	}

	inbound, ok := normalizeInbound(msg)
	if !ok {
		w.WriteHeader(http.StatusOK)
		return
	}

	// 聊天室真人文本消息兜底插话（见 discussion_chatroom_interject.go 文件头）。
	// 必须异步 + WithoutCancel：落事件要走 DB 与广播，同步做会拖慢融云回调，
	// 而 r.Context() 在 ACK 后即取消，直接用会让注入半途失败。幂等键是 msgUID，
	// 与前端 submitInterjection 同键，重复回调天然去重。
	if c.chatroomInterject != nil && inbound.Source.ChatType == channel.ChatTypeGroup && inbound.Type == channel.MsgTypeText {
		// 取值顺序与 normalizeInbound 的 recvID 完全一致。
		chatroomID := msg.ToUserID
		if chatroomID == "" {
			chatroomID = msg.TargetID
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 15*time.Second)
			defer cancel()
			c.chatroomInterject(ctx, chatroomID, msg.FromUserID, msgID, inbound.Text)
		}()
	}

	if err := c.handler(r.Context(), inbound); err != nil {
		c.logger.Error("rongcloud: inbound handler", "error", err, "msgUID", msgID)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (c *rongcloudChannel) installationID() string {
	if c.cfg.ID.Valid {
		return c.cfg.ID.String()
	}
	return "default"
}
