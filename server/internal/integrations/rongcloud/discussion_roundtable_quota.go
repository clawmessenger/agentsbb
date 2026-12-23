package rongcloud

import (
	"context"

	"github.com/multica-ai/multica/server/internal/quota"
)

// checkRoleLimit 校验本次圆桌角色数是否超过用户当前套餐的 max_roundtable_members。
func (s *roundtableCreationService) checkRoleLimit(ctx context.Context, userID string, roles int) *quota.Error {
	if s == nil || s.quota == nil || userID == "" {
		return nil
	}
	return s.quota.CheckRoundtableMembers(ctx, userID, roles)
}

// maxRoleLimit 返回用户当前套餐的圆桌角色上限；未配置（-1）或服务不可用时返回 -1。
func (s *roundtableCreationService) maxRoleLimit(ctx context.Context, userID string) int {
	if s == nil || s.quota == nil || userID == "" {
		return -1
	}
	info, err := s.quota.ResolvePlanInfo(ctx, userID)
	if err != nil {
		return -1
	}
	return info.Limits.MaxRoundtableMembers
}
