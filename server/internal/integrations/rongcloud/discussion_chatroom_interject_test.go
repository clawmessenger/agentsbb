package rongcloud

import "testing"

// TestChatroomInterjectEligible 覆盖 webhook 兜底插话的入口闸门：
// 只有「聊天室 + 真人 + msgUID + 非空非命令文本」才值得往下走讨论引擎。
func TestChatroomInterjectEligible(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                        string
		chatroomID, actor, uid, txt string
		wantOK                      bool
		wantTxt                     string
	}{
		{
			name: "正常聊天室发言", chatroomID: "rt_abc", actor: "143047",
			uid: "msg-uid-1", txt: "本人是个人开发者，不是企业开发者",
			wantOK: true, wantTxt: "本人是个人开发者，不是企业开发者",
		},
		{
			name: "文本去首尾空白", chatroomID: " rt_abc ", actor: " 143047 ",
			uid: " msg-uid-1 ", txt: "  注意这里  ",
			wantOK: true, wantTxt: "注意这里",
		},
		{
			name: "空文本跳过", chatroomID: "rt_abc", actor: "143047",
			uid: "msg-uid-1", txt: "   ", wantOK: false,
		},
		{
			name: "斜杠命令跳过", chatroomID: "rt_abc", actor: "143047",
			uid: "msg-uid-1", txt: "/use-model wb-proxy/x", wantOK: false,
		},
		{
			name: "缺聊天室ID跳过", chatroomID: "", actor: "143047",
			uid: "msg-uid-1", txt: "你好", wantOK: false,
		},
		{
			name: "缺发言人跳过", chatroomID: "rt_abc", actor: "",
			uid: "msg-uid-1", txt: "你好", wantOK: false,
		},
		{
			name: "缺msgUID跳过（无幂等键）", chatroomID: "rt_abc", actor: "143047",
			uid: "", txt: "你好", wantOK: false,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, _, gotTxt, ok := chatroomInterjectEligible(tc.chatroomID, tc.actor, tc.uid, tc.txt)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && gotTxt != tc.wantTxt {
				t.Fatalf("content = %q, want %q", gotTxt, tc.wantTxt)
			}
		})
	}
}

// TestNewChatroomInterjectHookNilRuntime 未装配运行时时 hook andler 不得 panic。
func TestNewChatroomInterjectHookNilRuntime(t *testing.T) {
	t.Parallel()
	hook := newChatroomInterjectHook(nil)
	// nil runtime 下应直接返回，不触碰任何依赖。
	hook(t.Context(), "rt_abc", "143047", "msg-uid-1", "你好")
}
