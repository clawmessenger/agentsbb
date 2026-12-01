-- RongCloud integration queries (Phase 2a). No foreign keys (MUL-3515 §4).

-- =====================
-- rongcloud_user
-- =====================

-- name: CreateRongCloudUser :one
INSERT INTO rongcloud_user (workspace_id, rongcloud_user_id, name, portrait_uri, token_encrypted, is_system_reserved, is_ai_node, node_type)
VALUES (@workspace_id, @rongcloud_user_id, @name, @portrait_uri, @token_encrypted, @is_system_reserved, @is_ai_node, @node_type)
RETURNING *;

-- name: GetRongCloudUserByRongCloudID :one
SELECT * FROM rongcloud_user WHERE rongcloud_user_id = $1;

-- 批量按融云 id 取镜像用户（user/getProfiles 的数据侧）。`::text[]` 的写法与
-- 同文件 ListRongCloudNodePermissionsByRcUserIDs 一致 —— sqlc 对 `ANY(@ids::text[])`
-- 生成 `[]string` 入参，与 pgx 的数组绑定兼容。调用方负责去重；缺失的 id 不返回行，
-- handler 层要为它们补占位条目（前端靠 userId 对齐 map，缺键等于白等）。
-- name: GetRongCloudUsersByRongCloudIDs :many
SELECT * FROM rongcloud_user WHERE rongcloud_user_id = ANY(@rongcloud_user_ids::text[]);

-- name: GetRongCloudUserByID :one
SELECT * FROM rongcloud_user WHERE id = $1;

-- name: GetRongCloudUserByWorkspaceAndID :one
SELECT * FROM rongcloud_user WHERE workspace_id = $1 AND id = $2;

-- name: ListRongCloudUsersByWorkspace :many
SELECT * FROM rongcloud_user WHERE workspace_id = $1 ORDER BY created_at ASC;

-- name: ListRongCloudSystemUsers :many
SELECT * FROM rongcloud_user WHERE workspace_id = $1 AND is_system_reserved = TRUE ORDER BY created_at ASC;

-- name: UpdateRongCloudUserToken :one
UPDATE rongcloud_user SET token_encrypted = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: UpdateRongCloudUserProfile :one
UPDATE rongcloud_user SET name = $2, portrait_uri = $3, updated_at = now() WHERE id = $1 RETURNING *;

-- name: UpdateRongCloudUserStatus :one
UPDATE rongcloud_user SET is_system_reserved = $1, is_ai_node = $2, node_type = $3, updated_at = now() WHERE id = $4 RETURNING *;

-- name: DeleteRongCloudUser :exec
DELETE FROM rongcloud_user WHERE id = $1;

-- =====================
-- rongcloud_node
-- =====================

-- name: CreateRongCloudNode :one
INSERT INTO rongcloud_node (workspace_id, owner_user_id, rongcloud_user_id, node_id, ai_type, capabilities, deploy_status, binding_version, machine_id)
VALUES (@workspace_id, @owner_user_id, @rongcloud_user_id, @node_id, @ai_type, @capabilities, @deploy_status, @binding_version, @machine_id)
RETURNING *;

-- name: GetRongCloudNodeByID :one
SELECT * FROM rongcloud_node WHERE id = $1;

-- name: GetRongCloudNodeByNodeID :one
SELECT * FROM rongcloud_node WHERE node_id = $1;

-- name: GetRongCloudNodeByRongCloudUserID :one
SELECT * FROM rongcloud_node WHERE rongcloud_user_id = $1;

-- name: ListRongCloudNodesByWorkspace :many
SELECT * FROM rongcloud_node WHERE workspace_id = $1 ORDER BY created_at ASC;

-- name: ListRongCloudNodesByOwner :many
SELECT * FROM rongcloud_node WHERE owner_user_id = $1 ORDER BY created_at ASC;

-- name: ListRongCloudNodesByMachineID :many
SELECT * FROM rongcloud_node WHERE machine_id = $1 ORDER BY created_at ASC;

-- name: UpdateRongCloudNodeDeployStatus :one
UPDATE rongcloud_node SET deploy_status = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: UpdateRongCloudNodeCapabilities :one
UPDATE rongcloud_node SET capabilities = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: UpdateRongCloudNodeBindingVersion :one
UPDATE rongcloud_node SET binding_version = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: DeleteRongCloudNode :exec
DELETE FROM rongcloud_node WHERE id = $1;

-- =====================
-- rongcloud_chatroom
-- =====================

-- name: CreateRongCloudChatroom :one
INSERT INTO rongcloud_chatroom (workspace_id, rongcloud_chatroom_id, owner_user_id, host_node_id, max_rounds, conversation_kind, config, status, name, portrait_uri)
VALUES (@workspace_id, @rongcloud_chatroom_id, @owner_user_id, @host_node_id, @max_rounds, @conversation_kind, @config, @status, @name, @portrait_uri)
RETURNING *;

-- name: GetRongCloudChatroomByID :one
SELECT * FROM rongcloud_chatroom WHERE id = $1;

-- name: GetRongCloudChatroomByRongCloudID :one
SELECT * FROM rongcloud_chatroom WHERE rongcloud_chatroom_id = $1;

-- name: ListRongCloudChatroomsByWorkspace :many
SELECT * FROM rongcloud_chatroom WHERE workspace_id = $1 AND status = 'active' ORDER BY created_at ASC;

-- name: ListRongCloudChatroomsByOwner :many
SELECT * FROM rongcloud_chatroom WHERE owner_user_id = $1 AND status = 'active' ORDER BY created_at ASC;

-- name: UpdateRongCloudChatroom :one
UPDATE rongcloud_chatroom SET host_node_id = @host_node_id, max_rounds = @max_rounds, conversation_kind = @conversation_kind, config = @config, updated_at = now() WHERE id = @id RETURNING *;

-- name: DeleteRongCloudChatroom :exec
UPDATE rongcloud_chatroom SET status = 'deleted', updated_at = now() WHERE id = $1;

-- =====================
-- rongcloud_chatroom_member
-- =====================

-- name: CreateRongCloudChatroomMember :one
INSERT INTO rongcloud_chatroom_member (chatroom_id, node_id, member_type, role_name, role_instructions, capabilities, model, speaking_order, enabled, discussion_model)
VALUES (@chatroom_id, @node_id, @member_type, @role_name, @role_instructions, @capabilities, @model, @speaking_order, @enabled, @discussion_model)
RETURNING *;

-- name: ListRongCloudChatroomMembers :many
SELECT * FROM rongcloud_chatroom_member WHERE chatroom_id = $1 ORDER BY speaking_order ASC NULLS LAST, created_at ASC;

-- name: DeleteRongCloudChatroomMembersByChatroom :exec
DELETE FROM rongcloud_chatroom_member WHERE chatroom_id = $1;

-- name: DeleteRongCloudChatroomMember :exec
DELETE FROM rongcloud_chatroom_member WHERE chatroom_id = $1 AND node_id = $2;

-- =====================
-- rongcloud_device
-- =====================

-- name: CreateRongCloudDevice :one
INSERT INTO rongcloud_device (workspace_id, owner_user_id, node_id, device_name, device_type, credential_id, credential_secret_encrypted, status)
VALUES (@workspace_id, @owner_user_id, @node_id, @device_name, @device_type, @credential_id, @credential_secret_encrypted, @status)
RETURNING *;

-- name: GetRongCloudDeviceByID :one
SELECT * FROM rongcloud_device WHERE id = $1;

-- name: ListRongCloudDevicesByWorkspace :many
SELECT * FROM rongcloud_device WHERE workspace_id = $1 AND status != 'deleted' ORDER BY created_at ASC;

-- name: ListRongCloudDevicesByOwner :many
SELECT * FROM rongcloud_device WHERE owner_user_id = $1 AND status != 'deleted' ORDER BY created_at ASC;

-- name: DeleteRongCloudDevice :exec
UPDATE rongcloud_device SET status = 'deleted', updated_at = now() WHERE id = $1;

-- =====================
-- rongcloud_pairing_session
-- =====================

-- name: CreateRongCloudPairingSession :one
INSERT INTO rongcloud_pairing_session (workspace_id, ticket, status, client_claim_key, idempotency_key, candidate_node_ids, expires_at)
VALUES (@workspace_id, @ticket, @status, @client_claim_key, @idempotency_key, @candidate_node_ids, @expires_at)
RETURNING *;

-- name: GetRongCloudPairingSessionByTicket :one
SELECT * FROM rongcloud_pairing_session WHERE ticket = $1;

-- name: UpdateRongCloudPairingSessionStatus :one
UPDATE rongcloud_pairing_session SET status = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: UpdateRongCloudPairingSessionClaim :one
UPDATE rongcloud_pairing_session SET status = 'claimed', idempotency_key = $2, updated_at = now() WHERE id = $1 RETURNING *;

-- name: BackfillRongCloudPairingSessionCandidates :one
UPDATE rongcloud_pairing_session SET candidate_node_ids = $2, updated_at = now()
WHERE ticket = $1 AND status = 'pending'
RETURNING *;

-- name: UpdateRongCloudPairingSessionReportedAgents :one
UPDATE rongcloud_pairing_session SET reported_agents = $2, updated_at = now()
WHERE ticket = $1 AND status IN ('pending', 'claimed')
RETURNING *;

-- name: UpdateRongCloudPairingSessionBoundAgents :one
UPDATE rongcloud_pairing_session SET bound_agents = $2, updated_at = now()
WHERE ticket = $1 AND status = 'claimed'
RETURNING *;

-- name: GetRongCloudDeviceByNodeID :one
SELECT * FROM rongcloud_device WHERE node_id = $1 AND status != 'deleted' ORDER BY created_at ASC LIMIT 1;

-- name: GetRongCloudDeviceByNodeAndCredential :one
SELECT * FROM rongcloud_device WHERE node_id = $1 AND credential_id = $2 AND status != 'deleted' LIMIT 1;

-- name: DeleteRongCloudPairingSession :exec
DELETE FROM rongcloud_pairing_session WHERE id = $1;

-- =====================
-- rongcloud_node_model_catalog
-- =====================

-- name: CreateRongCloudNodeModelCatalog :one
INSERT INTO rongcloud_node_model_catalog (workspace_id, node_id, model_id, provider, model_name, config)
VALUES (@workspace_id, @node_id, @model_id, @provider, @model_name, @config)
RETURNING *;

-- name: ListRongCloudNodeModelCatalogsByNode :many
SELECT * FROM rongcloud_node_model_catalog WHERE node_id = $1 ORDER BY created_at ASC;

-- name: DeleteRongCloudNodeModelCatalog :exec
DELETE FROM rongcloud_node_model_catalog WHERE id = $1;

-- =====================
-- rongcloud_system_config
-- =====================

-- name: UpsertRongCloudSystemConfig :one
INSERT INTO rongcloud_system_config (workspace_id, config_key, node_id, config, config_version)
VALUES (@workspace_id, @config_key, @node_id, @config, @config_version)
ON CONFLICT (workspace_id, config_key) DO UPDATE SET
    node_id = EXCLUDED.node_id,
    config = EXCLUDED.config,
    config_version = EXCLUDED.config_version,
    updated_at = now()
RETURNING *;

-- name: GetRongCloudSystemConfig :one
SELECT * FROM rongcloud_system_config WHERE workspace_id = $1 AND config_key = $2;

-- name: ListRongCloudSystemConfigs :many
SELECT * FROM rongcloud_system_config WHERE workspace_id = $1 ORDER BY config_key ASC;

-- name: DeleteRongCloudSystemConfig :exec
DELETE FROM rongcloud_system_config WHERE workspace_id = $1 AND config_key = $2;

-- =====================
-- rongcloud_discussion_event
-- =====================

-- name: CreateRongCloudDiscussionEvent :one
INSERT INTO rongcloud_discussion_event (
    chatroom_id, workspace_id, event_type, round_number, speaking_order,
    node_id, content, msg_uid
) VALUES (
    @chatroom_id, @workspace_id, @event_type, @round_number, @speaking_order,
    @node_id, @content, @msg_uid
) RETURNING *;

-- name: ListRongCloudDiscussionEventsByChatroom :many
SELECT * FROM rongcloud_discussion_event
WHERE chatroom_id = $1
ORDER BY created_at ASC;

-- =====================
-- rongcloud_pairing_session device-code flow (598)
-- =====================

-- name: CreateRongCloudPairingDeviceSession :one
INSERT INTO rongcloud_pairing_session (workspace_id, ticket, user_code, status, candidate_node_ids, reported_agents, device_info, expires_at)
VALUES (@workspace_id, @ticket, @user_code, 'pending', '[]'::jsonb, @reported_agents, @device_info, @expires_at)
RETURNING *;

-- name: GetRongCloudPairingSessionByUserCode :one
SELECT * FROM rongcloud_pairing_session WHERE user_code = @user_code;

-- =====================
-- 绑定智能体权限（607）
-- =====================

-- 权限读取：批量按融云 id 取。派发侧（群聊 / 聊天室 / 讨论组 v3）每轮只需要
-- **一次**这样的查询就够，不能按成员逐个查 —— 讨论组是「每轮每人」，逐个查
-- 会把 8 人 × 10 轮放大成 80 次往返。
--
-- claimed_by_user_id 一起带出来是给设备轮询用的：/api/claw/device/control 要在
-- 同一次往返里下发 ownerUserId（CLI 靠它判定「这条私聊是不是主人发的」），
-- 单独再查一遍是白跑一趟。
-- name: ListRongCloudNodePermissionsByRcUserIDs :many
SELECT rongcloud_user_id, allow_private, allow_group, allow_discussion,
       allow_chatroom, allow_fs, behavior_prompt, work_dir, claimed_by_user_id
FROM rongcloud_node
WHERE rongcloud_user_id = ANY(@rongcloud_user_ids::text[]);

-- 权限写入：owner 在设备名片里改自己的 agent。WHERE 只认 node_id，
-- 归属校验在 handler 层（claimed_by_user_id == 当前登录用户）做，
-- 因为这一层没有「当前用户」的概念。
-- name: UpdateRongCloudNodeAgentPermission :one
UPDATE rongcloud_node
SET allow_private    = @allow_private,
    allow_group      = @allow_group,
    allow_discussion = @allow_discussion,
    allow_chatroom   = @allow_chatroom,
    allow_fs         = @allow_fs,
    behavior_prompt  = @behavior_prompt,
    work_dir         = @work_dir,
    updated_at       = now()
WHERE node_id = @node_id
RETURNING *;
