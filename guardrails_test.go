package main

import (
	"strings"
	"testing"
)

func TestResolveReplyTarget(t *testing.T) {
	topDM := QueueEvent{ChannelID: 55, ChannelType: "dm", MessageID: 100}
	topShared := QueueEvent{ChannelID: 54, ChannelType: "text", MessageID: 200}
	inThread := QueueEvent{ChannelID: 54, ChannelType: "text", MessageID: 210, ThreadRootID: 200}

	got, err := resolveReplyTarget(topShared, false, "", 200)
	if err != nil || got.ReplyToID != 0 || got.ThreadRootID != 200 || !got.StartedWork {
		t.Fatalf("channel reply should always thread on msg 200: %+v (%v)", got, err)
	}

	got, err = resolveReplyTarget(topShared, false, "direct", 205)
	if err != nil || got.ReplyToID != 0 || got.ThreadRootID != 200 || !got.StartedWork {
		t.Fatalf("channel reply with direct mode must still thread on msg 200: %+v (%v)", got, err)
	}

	got, err = resolveReplyTarget(topDM, false, "", 100)
	if err != nil || got.ThreadRootID != 0 || got.ReplyToID != 0 {
		t.Fatalf("latest DM reply should be plain inline: %+v (%v)", got, err)
	}

	got, err = resolveReplyTarget(topDM, false, "direct", 105)
	if err != nil || got.ThreadRootID != 0 || got.ReplyToID != 100 {
		t.Fatalf("non-latest DM reply should quote msg 100: %+v (%v)", got, err)
	}

	got, err = resolveReplyTarget(topDM, false, "thread", 105)
	if err != nil || got.ThreadRootID != 100 || got.ReplyToID != 0 || !got.StartedWork {
		t.Fatalf("explicit DM thread mode should anchor on msg 100: %+v (%v)", got, err)
	}

	got, err = resolveReplyTarget(topDM, true, "", 105)
	if err != nil || got.ThreadRootID != 100 {
		t.Fatalf("subsequent DM reply after work thread started should stay in thread 100: %+v (%v)", got, err)
	}

	got, err = resolveReplyTarget(inThread, false, "direct", 220)
	if err != nil || got.ThreadRootID != 200 || got.ReplyToID != 0 {
		t.Fatalf("reply inside existing thread must always stay locked to thread 200: %+v (%v)", got, err)
	}

	if _, err := resolveReplyTarget(topShared, false, "bogus", 200); err == nil {
		t.Fatal("expected error for invalid mode")
	}
}

func TestResolveReplyTargetChannelMode(t *testing.T) {
	topDM := QueueEvent{ChannelID: 55, ChannelType: "dm", MessageID: 100}
	topShared := QueueEvent{ChannelID: 54, ChannelType: "text", MessageID: 200}
	inThread := QueueEvent{ChannelID: 54, ChannelType: "text", MessageID: 210, ThreadRootID: 200}

	// Channel mode always posts directly to the channel (no thread, no reply_to), even inside a thread or with explicit mode.
	for _, tc := range []struct {
		ev          QueueEvent
		workStarted bool
		mode        string
	}{
		{topShared, false, ""},
		{topShared, true, "thread"},
		{topShared, false, "direct"},
		{inThread, false, ""},
		{inThread, true, "thread"},
		{inThread, false, "direct"},
	} {
		got, err := resolveReplyTargetWithPolicy(tc.ev, tc.workStarted, tc.mode, 250, "channel")
		if err != nil {
			t.Fatalf("channel mode (%+v, mode=%q) unexpected error: %v", tc.ev, tc.mode, err)
		}
		if got.ChannelID != 54 || got.ReplyToID != 0 || got.ThreadRootID != 0 || got.StartedWork {
			t.Fatalf("channel mode must post top-level with no reply_to/thread, got %+v", got)
		}
	}

	// DMs remain unaffected by reply_mode="channel".
	dmDirect, err := resolveReplyTargetWithPolicy(topDM, false, "direct", 105, "channel")
	if err != nil || dmDirect.ReplyToID != 100 || dmDirect.ThreadRootID != 0 {
		t.Fatalf("DM direct reply should remain unaffected in channel mode: %+v (%v)", dmDirect, err)
	}
	dmThread, err := resolveReplyTargetWithPolicy(topDM, false, "thread", 105, "channel")
	if err != nil || dmThread.ThreadRootID != 100 || !dmThread.StartedWork {
		t.Fatalf("DM thread reply should remain unaffected in channel mode: %+v (%v)", dmThread, err)
	}

	// Default "thread" and "" policies stay identical to resolveReplyTarget.
	for _, policy := range []string{"", "thread"} {
		got, err := resolveReplyTargetWithPolicy(topShared, false, "", 200, policy)
		if err != nil || got.ThreadRootID != 200 || got.ReplyToID != 0 || !got.StartedWork {
			t.Fatalf("policy %q should thread channel reply on 200: %+v (%v)", policy, got, err)
		}
	}
}

func TestCheckOutboundContent(t *testing.T) {
	secrets := []string{"irvc_secret_token_123456"}
	paths := []string{"/home/sean/workbench", "/home/sean"}

	if err := checkOutboundContent("private", "token is irvc_secret_token_123456", secrets, paths, "archbox"); err == nil {
		t.Fatal("expected secret token blocked even in private scope")
	}
	if err := checkOutboundContent("private", "edited /home/sean/workbench/intern/main.go", secrets, paths, "archbox"); err != nil {
		t.Fatalf("private scope should allow local paths: %v", err)
	}
	if err := checkOutboundContent("shared", "edited /home/sean/workbench/intern/main.go", secrets, paths, "archbox"); err == nil || !strings.Contains(err.Error(), "local path") {
		t.Fatalf("expected shared scope to block local path, got: %v", err)
	}
	if err := checkOutboundContent("shared", "file is at /Users/alice/code/app.go", secrets, nil, "archbox"); err == nil {
		t.Fatal("expected shared scope to block /Users/<user> path")
	}
	if err := checkOutboundContent("shared", "running on archbox right now", secrets, nil, "archbox"); err == nil {
		t.Fatal("expected shared scope to block local hostname")
	}
	if err := checkOutboundContent("shared", "Fixed the retry backoff in the daemon and tests pass.", secrets, paths, "archbox"); err != nil {
		t.Fatalf("clean shared message should pass: %v", err)
	}

	priv := localPrivatePaths("/srv/repos", "/var/lib/intern-state", "/run/user/1000/intern.sock")
	for _, want := range []string{"/srv/repos", "/var/lib/intern-state", "/run/user/1000/intern.sock"} {
		if err := checkOutboundContent("shared", "leaked "+want, nil, priv, ""); err == nil {
			t.Errorf("expected private path %q blocked in shared scope", want)
		}
	}
}

func TestNormalizeReaction(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"👍", "👍", true},
		{"+1", "👍", true},
		{"-1", "👎", true},
		{"heart", "❤️", true},
		{"laugh", "😂", true},
		{":shipit:", ":shipit:", true},
		{"", "", false},
		{"thumbs up", "", false},
		{"hello", "", false},
	}
	for _, tc := range cases {
		got, err := normalizeReaction(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Errorf("normalizeReaction(%q): got (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Errorf("normalizeReaction(%q): expected error, got %q", tc.in, got)
		}
	}
}
