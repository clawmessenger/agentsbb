package rongcloud

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// /api/claw/nodes 的归属标记判据。设备列表按融云好友边返回，好友边里既有
// 自己的 agent，也有别人分享过来的；C 端设备管理页只靠 is_owner 决定要不要
// 显示，所以这里钉住「谁的算我的」这条口径，避免以后改动时把用户自己的设备
// 藏掉（藏掉比多显示一台更难排查）。
func TestDeviceOwnerFlag(t *testing.T) {
	const me = "rc-me"
	const billy = "rc-billy"

	nodeWithOwner := func(owner string) db.RongcloudNode {
		node := db.RongcloudNode{}
		if owner != "" {
			node.ClaimedByUserID = pgtype.Text{String: owner, Valid: true}
		}
		return node
	}

	cases := []struct {
		name        string
		node        db.RongcloudNode
		viewer      string
		wantOwnerID string
		wantIsOwner bool
	}{
		{name: "未认领算我的", node: nodeWithOwner(""), viewer: me, wantOwnerID: "", wantIsOwner: true},
		{name: "归属是我", node: nodeWithOwner(me), viewer: me, wantOwnerID: me, wantIsOwner: true},
		{name: "归属是别人", node: nodeWithOwner(billy), viewer: me, wantOwnerID: billy, wantIsOwner: false},
		{name: "内部全量视图不打标", node: nodeWithOwner(billy), viewer: "", wantOwnerID: billy, wantIsOwner: true},
		{name: "归属值带空白先 trim", node: nodeWithOwner("  " + me + "  "), viewer: me, wantOwnerID: me, wantIsOwner: true},
		{name: "观察者带空白先 trim", node: nodeWithOwner(me), viewer: " " + me + " ", wantOwnerID: me, wantIsOwner: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ownerID, isOwner := deviceOwnerFlag(tc.node, tc.viewer)
			if ownerID != tc.wantOwnerID {
				t.Fatalf("owner_id = %q, want %q", ownerID, tc.wantOwnerID)
			}
			if isOwner != tc.wantIsOwner {
				t.Fatalf("is_owner = %v, want %v", isOwner, tc.wantIsOwner)
			}
		})
	}
}
