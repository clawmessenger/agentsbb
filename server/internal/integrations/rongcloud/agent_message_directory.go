package rongcloud

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// VisibleAgentContacts lists the agent contacts the viewer is allowed to
// message through the server-brokered agent-message path.
//
// Without userFilter the list contains the viewer's own agents plus agents
// explicitly shared with the viewer through an approved im_friend_request.
// Supplying userFilter (an AgentsBB user id or 虾说一气号) additionally exposes
// that user's agents when the owner opted into allow_private. The query is
// deliberately scoped to contacts the existing authorization check would
// accept, so the directory never becomes a global user/agent enumeration.
func (s *NodeService) VisibleAgentContacts(ctx context.Context, viewerID, userFilter, query string, limit int) ([]map[string]interface{}, error) {
	viewerID = strings.TrimSpace(viewerID)
	if s == nil || viewerID == "" {
		return nil, ErrNodeClaimStoreUnavailable
	}
	dbtx := s.claimStore()
	if dbtx == nil {
		return nil, ErrNodeClaimStoreUnavailable
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	userFilter = strings.TrimSpace(userFilter)
	query = strings.ToLower(strings.TrimSpace(query))
	unified := s.unifiedAccount.Load()

	rows, err := dbtx.Query(ctx, `
		SELECT n.node_id, n.rongcloud_user_id, COALESCE(n.ai_type,''), COALESCE(n.machine_id,''),
		       COALESCE(n.claimed_by_user_id,''), n.allow_private,
		       COALESCE(nu.name,''), COALESCE(nu.portrait_uri,''),
		       COALESCE(o.username,''),
		       COALESCE(NULLIF(o.nickname,''), NULLIF(o.username,''), n.claimed_by_user_id, ''),
		       EXISTS (
		         SELECT 1 FROM im_friend_request r
		          WHERE r.from_user_id = $1 AND r.device_node_id = n.rongcloud_user_id
		            AND r.to_user_id = n.claimed_by_user_id AND r.status = 1
		       )
		  FROM rongcloud_node n
		  LEFT JOIN rongcloud_user nu ON nu.rongcloud_user_id = n.rongcloud_user_id
		  LEFT JOIN claw_im_users o ON o.user_id = n.claimed_by_user_id
		 WHERE COALESCE(n.ai_type,'') <> '' AND n.ai_type <> 'ops'
		   AND (
		     n.claimed_by_user_id = $1
		     OR EXISTS (
		       SELECT 1 FROM im_friend_request r
		        WHERE r.from_user_id = $1 AND r.device_node_id = n.rongcloud_user_id
		          AND r.to_user_id = n.claimed_by_user_id AND r.status = 1
		     )
		     OR ($2 <> '' AND n.allow_private = true AND (o.user_id = $2 OR o.username = $2))
		   )
		 ORDER BY (n.claimed_by_user_id = $1) DESC, n.created_at ASC`, viewerID, userFilter)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]map[string]interface{}, 0, 16)
	for rows.Next() {
		var nodeID, rcID, aiType, machineID, ownerID, ownerUsername, ownerName string
		var agentName, portrait string
		var allowPrivate, shared bool
		if err := rows.Scan(&nodeID, &rcID, &aiType, &machineID, &ownerID, &allowPrivate,
			&agentName, &portrait, &ownerUsername, &ownerName, &shared); err != nil {
			return nil, err
		}
		node := db.RongcloudNode{
			NodeID:          nodeID,
			RongcloudUserID: rcID,
			MachineID:       machineID,
			AiType:          pgtype.Text{String: aiType, Valid: aiType != ""},
		}
		if isHiddenNode(node) {
			continue
		}
		if userFilter != "" && ownerID != userFilter && ownerUsername != userFilter {
			continue
		}
		displayName := strings.TrimSpace(agentName)
		if displayName == "" {
			displayName = rcID
		}
		if query != "" {
			haystack := strings.ToLower(strings.Join([]string{
				nodeID, rcID, aiType, displayName, ownerID, ownerUsername, ownerName,
			}, " "))
			if !strings.Contains(haystack, query) {
				continue
			}
		}
		relation := "other"
		switch {
		case ownerID != "" && ownerID == viewerID:
			relation = "own"
		case shared:
			relation = "shared"
		case allowPrivate:
			relation = "allow_private"
		}
		record := map[string]interface{}{
			"nodeId":         nodeID,
			"agentTargetId":  rcID,
			"agent":          aiType,
			"name":           displayName,
			"portraitUri":    portrait,
			"ownerId":        ownerID,
			"ownerUsername":  ownerUsername,
			"ownerName":      ownerName,
			"relation":       relation,
			"allowPrivate":   allowPrivate,
			"unifiedAccount": unified,
		}
		out = append(out, record)
		if len(out) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
