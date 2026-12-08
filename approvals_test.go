package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestApprovalHubReactionAndReply(t *testing.T) {
	allow := func(u string) bool { return strings.EqualFold(u, "alice") }

	hub := newApprovalHub()
	p := hub.register(100, 55, "prompt", false)

	if hub.resolveByReaction(IrvcMessage{
		ID:        100,
		ChannelID: 55,
		Reactions: map[string][]string{"+1": {"bob"}},
	}, "intern", allow) {
		t.Fatal("unauthorized reaction should be ignored")
	}

	if !hub.resolveByReaction(IrvcMessage{
		ID:        100,
		ChannelID: 55,
		Reactions: map[string][]string{"+1": {"bob", "alice"}},
	}, "intern", allow) {
		t.Fatal("expected alice +1 reaction to resolve approval")
	}
	res := <-p.done
	if res.Status != "approved" || res.By != "alice" || res.MessageID != 100 {
		t.Fatalf("unexpected reaction result: %+v", res)
	}

	p2 := hub.register(200, 55, "prompt 2", false)
	dm := IrvcChannel{ID: 55, Type: "dm", Name: "alice"}
	if hub.resolveByReply(dm, IrvcMessage{ID: 201, ChannelID: 55, Username: "alice", Body: "let's check later"}, "intern", allow) {
		t.Fatal("non-approval message should not be consumed")
	}
	if hub.resolveByReply(dm, IrvcMessage{ID: 202, ChannelID: 55, Username: "bob", Body: "no"}, "intern", allow) {
		t.Fatal("unauthorized user reply should not resolve")
	}
	if !hub.resolveByReply(dm, IrvcMessage{ID: 203, ChannelID: 55, Username: "alice", Body: "n"}, "intern", allow) {
		t.Fatal("expected single-pending DM reply to resolve")
	}
	res2 := <-p2.done
	if res2.Status != "denied" || res2.By != "alice" || res2.MessageID != 200 {
		t.Fatalf("unexpected reply result: %+v", res2)
	}

	p3 := hub.register(300, 55, "prompt 3", false)
	p4 := hub.register(301, 55, "prompt 4", false)
	if hub.resolveByReply(dm, IrvcMessage{ID: 302, ChannelID: 55, Username: "alice", Body: "yes"}, "intern", allow) {
		t.Fatal("ambiguous DM reply with 2 pending approvals should not resolve without reply_to")
	}
	if !hub.resolveByReply(dm, IrvcMessage{ID: 303, ChannelID: 55, Username: "alice", ReplyToID: 301, Body: "yes"}, "intern", allow) {
		t.Fatal("expected inline reply_to to disambiguate pending approval")
	}
	res4 := <-p4.done
	if res4.Status != "approved" || res4.MessageID != 301 {
		t.Fatalf("unexpected disambiguated result: %+v", res4)
	}
	hub.remove(p3.messageID)
}

func TestApprovalChannelMembersPolicy(t *testing.T) {
	allow := func(u string) bool { return strings.EqualFold(u, "alice") }
	ch := IrvcChannel{ID: 54, Type: "text", Name: "dev"}
	hub := newApprovalHub()

	p := hub.register(400, 54, "prompt", true)
	if hub.resolveByReaction(IrvcMessage{
		ID:        400,
		ChannelID: 54,
		Reactions: map[string][]string{"👍": {"intern"}},
	}, "intern", allow) {
		t.Fatal("bot must never self-approve")
	}
	if !hub.resolveByReaction(IrvcMessage{
		ID:        400,
		ChannelID: 54,
		Reactions: map[string][]string{"👍": {"bob"}},
	}, "intern", allow) {
		t.Fatal("expected channel member bob to approve via reaction when allowAnyMember is true")
	}
	res := <-p.done
	if res.Status != "approved" || res.By != "bob" {
		t.Fatalf("unexpected channel member reaction result: %+v", res)
	}

	p2 := hub.register(401, 54, "prompt 2", true)
	if hub.resolveByReply(ch, IrvcMessage{ID: 402, ChannelID: 54, Username: "intern", ReplyToID: 401, Body: "y"}, "intern", allow) {
		t.Fatal("bot reply must never self-approve")
	}
	if hub.resolveByReply(ch, IrvcMessage{ID: 403, ChannelID: 54, Username: "bob", Body: "n"}, "intern", allow) {
		t.Fatal("shared channel reply without reply_to should not resolve")
	}
	if !hub.resolveByReply(ch, IrvcMessage{ID: 404, ChannelID: 54, Username: "bob", ReplyToID: 401, Body: "👎"}, "intern", allow) {
		t.Fatal("expected channel member bob inline reply to deny when allowAnyMember is true")
	}
	res2 := <-p2.done
	if res2.Status != "denied" || res2.By != "bob" {
		t.Fatalf("unexpected channel member reply result: %+v", res2)
	}
}

func TestHookPreToolAndStop(t *testing.T) {
	t.Setenv("INTERN_ACP", "")
	var watchers int64
	var approveStatus = "approved"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			writeJSON(w, http.StatusOK, DaemonStatus{Connected: true, Watchers: watchers})
		case "/approve":
			writeJSON(w, http.StatusOK, ApprovalResult{Status: approveStatus, By: "alice", MessageID: 42})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := &DaemonClient{
		socketPath: "test",
		http:       srv.Client(),
		streamHTTP: srv.Client(),
	}
	origTransport := srv.Client().Transport
	rewrite := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		u := *req.URL
		u.Scheme = "http"
		u.Host = strings.TrimPrefix(srv.URL, "http://")
		cloned := req.Clone(req.Context())
		cloned.URL = &u
		if origTransport == nil {
			return http.DefaultTransport.RoundTrip(cloned)
		}
		return origTransport.RoundTrip(cloned)
	})
	client.http = &http.Client{Transport: rewrite}
	client.streamHTTP = &http.Client{Transport: rewrite}

	var out bytes.Buffer
	sandboxed := `{"toolCall":{"name":"run_command","args":{"CommandLine":"go test","BypassSandbox":false}}}`
	if err := runPreToolHook(client, preToolHookOpts{}, strings.NewReader(sandboxed), &out); err != nil {
		t.Fatalf("sandboxed pre-tool: %v", err)
	}
	var got preToolHookOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "allow" || len(got.PermissionOverrides) != 0 {
		t.Fatalf("unexpected sandboxed decision: %+v (%v)", got, err)
	}

	out.Reset()
	unsandboxed := `{"toolCall":{"name":"run_command","args":{"CommandLine":"git push origin staging","BypassSandbox":true,"toolSummary":"Push staging"}},"cwd":"/repo"}`
	if err := runPreToolHook(client, preToolHookOpts{}, strings.NewReader(unsandboxed), &out); err != nil {
		t.Fatalf("unsandboxed approved pre-tool: %v", err)
	}
	got = preToolHookOutput{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "allow" || len(got.PermissionOverrides) != 1 || got.PermissionOverrides[0] != "command(git push origin staging)" {
		t.Fatalf("unexpected approved decision: %+v (%v)", got, err)
	}

	approveStatus = "denied"
	out.Reset()
	if err := runPreToolHook(client, preToolHookOpts{}, strings.NewReader(unsandboxed), &out); err != nil {
		t.Fatalf("unsandboxed denied pre-tool: %v", err)
	}
	got = preToolHookOutput{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "deny" {
		t.Fatalf("unexpected denied decision: %+v (%v)", got, err)
	}

	approveStatus = "timeout"
	out.Reset()
	if err := runPreToolHook(client, preToolHookOpts{}, strings.NewReader(unsandboxed), &out); err != nil {
		t.Fatalf("unsandboxed timeout pre-tool: %v", err)
	}
	got = preToolHookOutput{}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "ask" {
		t.Fatalf("unexpected timeout decision: %+v (%v)", got, err)
	}

	out.Reset()
	stopIn := `{"terminationReason":"NO_TOOL_CALL","fullyIdle":true,"continuationActive":false}`
	if err := runStopHook(client, strings.NewReader(stopIn), &out); err != nil {
		t.Fatalf("stop hook (watchers=0): %v", err)
	}
	var stopOut stopHookOutput
	if err := json.Unmarshal(out.Bytes(), &stopOut); err != nil || stopOut.Decision != "continue" {
		t.Fatalf("expected continue when watchers=0: %+v (%v)", stopOut, err)
	}

	watchers = 1
	out.Reset()
	if err := runStopHook(client, strings.NewReader(stopIn), &out); err != nil {
		t.Fatalf("stop hook (watchers=1): %v", err)
	}
	stopOut = stopHookOutput{}
	if err := json.Unmarshal(out.Bytes(), &stopOut); err != nil || stopOut.Decision != "" {
		t.Fatalf("expected empty decision when watchers=1: %+v (%v)", stopOut, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestActiveApprovalRoutingAndFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/channels" {
			writeJSON(w, http.StatusOK, []IrvcChannel{
				{ID: 54, Type: "text", Name: "dev"},
				{ID: 55, Type: "dm", Name: "alice"},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	d := &Daemon{
		cfg: Config{
			ApprovalRouting: "active",
			AllowedDMUsers:  []string{"alice"},
		},
		irvc:     newIrvcClient(srv.URL, "tok"),
		channels: map[int64]IrvcChannel{},
	}

	ch, threadID, err := d.resolveApprovalChannel("")
	if err != nil || ch.ID != 55 || threadID != 0 {
		t.Fatalf("expected DM fallback with no active event: ch=%+v thread=%d err=%v", ch, threadID, err)
	}

	d.recordActiveEvent(QueueEvent{ChannelID: 54, ThreadRootID: 99})
	ch, threadID, err = d.resolveApprovalChannel("")
	if err != nil || ch.ID != 54 || threadID != 99 {
		t.Fatalf("expected active channel 54 thread 99: ch=%+v thread=%d err=%v", ch, threadID, err)
	}

	d.mu.Lock()
	d.lastEventAt = time.Now().Add(-20 * time.Minute)
	d.mu.Unlock()
	ch, threadID, err = d.resolveApprovalChannel("")
	if err != nil || ch.ID != 55 || threadID != 0 {
		t.Fatalf("expected DM fallback when active event stale: ch=%+v thread=%d err=%v", ch, threadID, err)
	}

	d.recordActiveEvent(QueueEvent{ChannelID: 54, ThreadRootID: 99})
	d.cfg.ApprovalRouting = "dm"
	ch, threadID, err = d.resolveApprovalChannel("")
	if err != nil || ch.ID != 55 || threadID != 0 {
		t.Fatalf("expected DM when approval_routing=dm: ch=%+v thread=%d err=%v", ch, threadID, err)
	}
}

func TestCommandAutoAllowAndAskPrecedence(t *testing.T) {
	t.Setenv("INTERN_ACP", "")
	allow := []string{"gh pr view", "gh issue view", "python3 /tmp/*", "git *"}
	ask := []string{"git * push*", "gh pr merge*"}

	cases := []struct {
		cmd  string
		want bool
	}{
		{"gh pr view 19", true},
		{"gh pr view", true},
		{"gh pr viewer", false},
		{"python3 /tmp/qa/run.py", true},
		{"git -C /repo status", true},
		{"git -C /repo push origin main", false},
		{"gh pr merge 19", false},
		{"ssh host uptime", false},
	}
	for _, tc := range cases {
		if got := commandAutoAllowed(tc.cmd, allow, ask); got != tc.want {
			t.Errorf("commandAutoAllowed(%q): got %v, want %v", tc.cmd, got, tc.want)
		}
	}
	if !commandAutoAllowed("anything here", []string{"*"}, nil) {
		t.Fatal("wildcard * should allow all commands")
	}
	if commandAutoAllowed("ssh prod", []string{"*"}, []string{"ssh *"}) {
		t.Fatal("approval_ask should override wildcard *")
	}

	var out bytes.Buffer
	unsandboxed := `{"toolCall":{"name":"run_command","args":{"CommandLine":"python3 /tmp/qa.py","BypassSandbox":true}}}`
	if err := runPreToolHook(nil, preToolHookOpts{Allow: allow, Ask: ask}, strings.NewReader(unsandboxed), &out); err != nil {
		t.Fatalf("auto-allowed pre-tool: %v", err)
	}
	var got preToolHookOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Decision != "allow" || len(got.PermissionOverrides) != 1 {
		t.Fatalf("expected immediate allow without daemon: %+v (%v)", got, err)
	}
}
