package rongcloud

import (
	"context"
	"strings"
)

// UsersAreMutualFriends reports whether both users have each other in their
// RongCloud friend list. The direction is checked both ways on purpose: a
// one-way friend edge can be created by a caller without the other user's
// consent, so it must not unlock that user's agents.
func (s *NodeService) UsersAreMutualFriends(ctx context.Context, userID, otherID string) (bool, error) {
	userID = strings.TrimSpace(userID)
	otherID = strings.TrimSpace(otherID)
	if userID == "" || otherID == "" {
		return false, nil
	}
	if userID == otherID {
		return true, nil
	}
	if s == nil || s.client == nil {
		return false, nil
	}
	ids, err := s.client.FriendIDs(ctx, userID)
	if err != nil {
		return false, err
	}
	if !containsStringID(ids, otherID) {
		return false, nil
	}
	reverse, err := s.client.FriendIDs(ctx, otherID)
	if err != nil {
		return false, err
	}
	return containsStringID(reverse, userID), nil
}

func containsStringID(ids []string, want string) bool {
	for _, id := range ids {
		if strings.TrimSpace(id) == want {
			return true
		}
	}
	return false
}
