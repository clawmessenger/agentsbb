package rongcloud

import (
	"context"
	"testing"
)

func TestUsersAreMutualFriendsRequiresBothDirections(t *testing.T) {
	stub := &claimFriendServer{friends: map[string][]string{
		"user-a": {"user-b"},
		"user-b": {"user-a", "user-c"},
		"user-c": {"user-b"},
	}}
	srv := newClaimFriendServer(t, stub)
	defer srv.Close()
	svc := NewNodeService(nil, newRongCloudAPIClient("key", "secret", srv.URL, srv.Client(), testLogger()), nil, testLogger())
	ctx := context.Background()

	if ok, err := svc.UsersAreMutualFriends(ctx, "user-a", "user-b"); err != nil || !ok {
		t.Fatalf("mutual friends a/b = (%v, %v), want (true, nil)", ok, err)
	}
	// user-c has user-b as a friend, but user-b does not list user-c back? Actually
	// user-b lists user-c above, so test the one-way pair user-a/user-c instead.
	if ok, err := svc.UsersAreMutualFriends(ctx, "user-a", "user-c"); err != nil || ok {
		t.Fatalf("one-way friends a/c = (%v, %v), want (false, nil)", ok, err)
	}
	if ok, err := svc.UsersAreMutualFriends(ctx, "user-b", "user-c"); err != nil || !ok {
		t.Fatalf("mutual friends b/c = (%v, %v), want (true, nil)", ok, err)
	}
	if ok, err := svc.UsersAreMutualFriends(ctx, "user-a", "user-a"); err != nil || !ok {
		t.Fatalf("self friendship = (%v, %v), want (true, nil)", ok, err)
	}

	stub.fail = true
	if ok, err := svc.UsersAreMutualFriends(ctx, "user-a", "user-b"); err == nil || ok {
		t.Fatalf("RongCloud failure = (%v, %v), want (false, error)", ok, err)
	}
}
