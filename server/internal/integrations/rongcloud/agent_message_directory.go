package rongcloud

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

type agentContactRow struct {
	nodeID            string
	rcID              string
	aiType            string
	machineID         string
	ownerID           string
	ownerUsername     string
	ownerName         string
	agentName         string
	portrait          string
	allowPrivate      bool
	shared            bool
	ownerInFriendList bool
}

// VisibleAgentContacts lists the agent contacts the viewer is allowed to
// message through the server-brokered agent-message path.
//
// Without userFilter the list contains the viewer's own agents, agents
// explicitly shared with the viewer through an approved im_friend_request,
// and all visible agents of users who are mutual RongCloud friends with the
// viewer. Supplying userFilter (an AgentsBB user id or 虾说一气号) also allows
// exact lookup of a user whose agents opted into allow_private. Every friend
// relation is verified in both directions so a one-way friend edge cannot
// expose another user's agents.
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

	friendIDs := make([]string, 0)
	if s.client != nil {
		ids, err := s.client.FriendIDs(ctx, viewerID)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("rongcloud: load viewer friend ids for contacts failed", "error", err, "user_id", viewerID)
			}
		} else {
			friendIDs = ids
		}
	}
	if friendIDs == nil {
		friendIDs = []string{}
	}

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
		       ),
		       COALESCE(n.claimed_by_user_id = ANY($3::text[]), false)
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
		     OR n.claimed_by_user_id = ANY($3::text[])
		     OR ($2 <> '' AND n.allow_private = true AND (o.user_id = $2 OR o.username = $2))
		   )
		 ORDER BY (n.claimed_by_user_id = $1) DESC, n.created_at ASC`, viewerID, userFilter, friendIDs)
	if err != nil {
		return nil, err
	}

	candidates := make([]agentContactRow, 0, 16)
	for rows.Next() {
		var row agentContactRow
		if err := rows.Scan(&row.nodeID, &row.rcID, &row.aiType, &row.machineID, &row.ownerID,
			&row.allowPrivate, &row.agentName, &row.portrait, &row.ownerUsername, &row.ownerName,
			&row.shared, &row.ownerInFriendList); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, row)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	mutualCache := make(map[string]bool)
	isMutualFriend := func(ownerID string) bool {
		if ownerID == "" || ownerID == viewerID || s.client == nil {
			return false
		}
		if v, ok := mutualCache[ownerID]; ok {
			return v
		}
		mutual := false
		ids, err := s.client.FriendIDs(ctx, ownerID)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("rongcloud: verify mutual friend for contacts failed", "error", err, "owner_id", ownerID, "viewer_id", viewerID)
			}
		} else {
			mutual = containsStringID(ids, viewerID)
		}
		mutualCache[ownerID] = mutual
		return mutual
	}

	out := make([]map[string]interface{}, 0, 16)
	for _, row := range candidates {
		node := db.RongcloudNode{
			NodeID:          row.nodeID,
			RongcloudUserID: row.rcID,
			MachineID:       row.machineID,
			AiType:          pgtype.Text{String: row.aiType, Valid: row.aiType != ""},
		}
		if isHiddenNode(node) {
			continue
		}
		if userFilter != "" && row.ownerID != userFilter && row.ownerUsername != userFilter {
			continue
		}
		displayName := strings.TrimSpace(row.agentName)
		if displayName == "" {
			displayName = row.rcID
		}
		if query != "" {
			haystack := strings.ToLower(strings.Join([]string{
				row.nodeID, row.rcID, row.aiType, displayName, row.ownerID, row.ownerUsername, row.ownerName,
			}, " "))
			if !strings.Contains(haystack, query) {
				continue
			}
		}
		mutualFriend := row.ownerInFriendList && row.ownerID != viewerID && isMutualFriend(row.ownerID)
		relation := "other"
		switch {
		case row.ownerID != "" && row.ownerID == viewerID:
			relation = "own"
		case row.shared:
			relation = "shared"
		case mutualFriend:
			relation = "friend"
		case row.allowPrivate:
			relation = "allow_private"
		}
		record := map[string]interface{}{
			"nodeId":         row.nodeID,
			"agentTargetId":  row.rcID,
			"agent":          row.aiType,
			"name":           displayName,
			"portraitUri":    row.portrait,
			"ownerId":        row.ownerID,
			"ownerUsername":  row.ownerUsername,
			"ownerName":      row.ownerName,
			"relation":       relation,
			"allowPrivate":   row.allowPrivate,
			"unifiedAccount": unified,
		}
		out = append(out, record)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}
