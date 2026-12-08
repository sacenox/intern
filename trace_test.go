package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTraceStoreAppendReloadAndScrubSecrets(t *testing.T) {
	dir := t.TempDir()
	store, err := openTraceStore(dir)
	if err != nil {
		t.Fatalf("openTraceStore: %v", err)
	}

	extraSecret := "custom-super-secret-value"
	irvcTok := "irvc_" + "secret12345678"
	skTok := "sk-" + "abcdef1234567890"
	ghpTok := "ghp_" + "0123456789abcdef012345"
	ghoTok := "gho_" + "abcdef0123456789"
	saved, err := store.Append(TraceEntry{
		EventSeq:    3,
		ChannelID:   10,
		ChannelName: "dev",
		Author:      "alice",
		Source:      "hook:post",
		Tool:        "run_command",
		Command:     `INTERN_IRVC_TOKEN=` + irvcTok + ` API_KEY="` + skTok + `" curl -H "Authorization: Bearer tok.abc.def.123456" -X POST https://example.com/api`,
		Output:      ghpTok + " " + ghoTok + " " + extraSecret,
	}, extraSecret)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if saved.Seq != 1 || saved.EventSeq != 3 {
		t.Fatalf("unexpected seq/eventSeq: %+v", saved)
	}
	for _, leaked := range []string{
		irvcTok,
		skTok,
		"tok.abc.def.123456",
		ghpTok,
		ghoTok,
		extraSecret,
	} {
		if strings.Contains(saved.Command, leaked) || strings.Contains(saved.Output, leaked) || strings.Contains(saved.Summary, leaked) {
			t.Fatalf("secret %q leaked into saved trace: %+v", leaked, saved)
		}
	}

	reloaded, err := openTraceStore(dir)
	if err != nil {
		t.Fatalf("reopen trace store: %v", err)
	}
	list := reloaded.List(0, 0)
	if len(list) != 1 || list[0].Seq != 1 || list[0].EventSeq != 3 {
		t.Fatalf("unexpected reloaded list: %+v", list)
	}
}

func TestClassifyTraceAndLinks(t *testing.T) {
	exitOne := 1
	cases := []struct {
		name     string
		entry    TraceEntry
		wantCat  string
		wantKind string
		wantLink string
	}{
		{
			name: "gh pr create",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "run_command",
				Command: "gh pr create --title test",
				Output:  "https://github.com/acme/intern/pull/31\n",
			},
			wantCat:  "effect",
			wantKind: "github",
			wantLink: "PR #31",
		},
		{
			name: "git push",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "run_command",
				Command: "git add . && git push origin staging",
			},
			wantCat:  "effect",
			wantKind: "git",
		},
		{
			name: "ssh deploy",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "run_command",
				Command: "ssh deploy@host systemctl restart app",
			},
			wantCat:  "effect",
			wantKind: "ssh",
		},
		{
			name: "mcp tool call",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "call_mcp_tool",
				Command: "tracker/create_ticket",
			},
			wantCat:  "effect",
			wantKind: "mcp",
		},
		{
			name: "edit file milestone",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "edit_file",
				Command: "/repo/trace.go",
			},
			wantCat:  "milestone",
			wantKind: "file",
		},
		{
			name: "go test milestone",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "run_command",
				Command: "go test -race ./...",
			},
			wantCat:  "milestone",
			wantKind: "check",
		},
		{
			name: "read file",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "read_file",
				Command: "/repo/daemon.go",
			},
			wantCat:  "read",
			wantKind: "read",
		},
		{
			name: "git status read",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "run_command",
				Command: "git status --short",
			},
			wantCat:  "read",
			wantKind: "read",
		},
		{
			name: "failed check promoted to error",
			entry: TraceEntry{
				Source:   "hook:post",
				Tool:     "run_command",
				Command:  "go test ./...",
				ExitCode: &exitOne,
			},
			wantCat:  "error",
			wantKind: "check",
		},
		{
			name: "intern_catchup read",
			entry: TraceEntry{
				Source:  "mcp",
				Tool:    "intern_catchup",
				Command: `{"channel_id":55}`,
			},
			wantCat:  "read",
			wantKind: "mcp",
		},
		{
			name: "issue url link",
			entry: TraceEntry{
				Source:  "hook:post",
				Tool:    "run_command",
				Command: "gh issue create --title bug",
				Output:  "Created https://github.com/acme/intern/issues/42",
			},
			wantCat:  "effect",
			wantKind: "github",
			wantLink: "Issue #42",
		},
	}

	for _, tc := range cases {
		e := tc.entry
		classifyTrace(&e)
		if e.Category != tc.wantCat || e.Kind != tc.wantKind {
			t.Errorf("%s: got (%s, %s), want (%s, %s)", tc.name, e.Category, e.Kind, tc.wantCat, tc.wantKind)
		}
		if tc.wantLink != "" {
			found := false
			for _, l := range e.Links {
				if l.Label == tc.wantLink {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("%s: expected link %q in %+v", tc.name, tc.wantLink, e.Links)
			}
		}
	}
}

func TestPostToolHookRecordsToDaemonAndLinksActiveEvent(t *testing.T) {
	t.Setenv("INTERN_ACP", "")
	dir := t.TempDir()
	q, err := openEventQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := q.Append(QueueEvent{
		Kind:        "mention",
		ChannelID:   7,
		ChannelType: "text",
		ChannelName: "dev",
		Scope:       "shared",
		MessageID:   99,
		Author:      "alice",
		Body:        "@intern open the PR",
		CreatedAt:   time.Now().Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := openTraceStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	d := &Daemon{
		cfg:      Config{StateDir: dir, Token: "irvc_" + "live_secret_token_value"},
		queue:    q,
		traces:   tr,
		channels: map[int64]IrvcChannel{},
	}
	d.recordActiveEvent(ev)

	sock := filepath.Join(dir, "intern.sock")
	ln, err := listenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /traces", d.handlePostTrace)
	mux.HandleFunc("GET /traces", d.handleGetTraces)
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		_ = srv.Close()
		_ = ln.Close()
	}()

	client := newDaemonClient(sock)
	payload := `{
		"toolCall": {
			"id": "toolu_01",
			"name": "run_command",
			"args": {
				"CommandLine": "gh pr create --title \"Add trace view\""
			}
		},
		"toolResponse": {
			"output": "https://github.com/acme/intern/pull/55"
		},
		"cwd": "/repo/intern",
		"stepIdx": 4
	}`
	var out bytes.Buffer
	if err := runPostToolHook(client, strings.NewReader(payload), &out); err != nil {
		t.Fatalf("runPostToolHook: %v", err)
	}
	if strings.TrimSpace(out.String()) != "{}" {
		t.Fatalf("unexpected hook stdout: %q", out.String())
	}

	errPayload := `{
		"toolCall": {
			"id": "toolu_02",
			"name": "run_command",
			"args": {"CommandLine": "go test ./..."}
		},
		"error": "exit status 1",
		"cwd": "/repo/intern"
	}`
	out.Reset()
	if err := runPostToolHook(client, strings.NewReader(errPayload), &out); err != nil {
		t.Fatalf("runPostToolHook error case: %v", err)
	}

	events, traces, err := client.Traces(0, 0)
	if err != nil {
		t.Fatalf("client.Traces: %v", err)
	}
	if len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("unexpected events: %+v", events)
	}
	if len(traces) != 2 {
		t.Fatalf("expected 2 traces, got %d: %+v", len(traces), traces)
	}
	if traces[0].EventSeq != 1 || traces[0].Category != "effect" || traces[0].Kind != "github" {
		t.Fatalf("unexpected first trace: %+v", traces[0])
	}
	if len(traces[0].Links) != 1 || traces[0].Links[0].Label != "PR #55" {
		t.Fatalf("expected PR #55 link, got %+v", traces[0].Links)
	}
	if traces[1].Category != "error" || traces[1].Status != "error" || traces[1].ExitCode == nil || *traces[1].ExitCode != 1 {
		t.Fatalf("unexpected error trace: %+v", traces[1])
	}
}

func TestUIEndpointsAndSSEStream(t *testing.T) {
	dir := t.TempDir()
	q, err := openEventQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	ev, _, err := q.Append(QueueEvent{
		Kind:        "dm",
		ChannelID:   5,
		ChannelType: "dm",
		ChannelName: "alice",
		Scope:       "private",
		MessageID:   12,
		Author:      "alice",
		Body:        "check deploy",
		CreatedAt:   time.Now().Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	tr, err := openTraceStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Append(TraceEntry{
		EventSeq: ev.Seq,
		Source:   "hook:post",
		Tool:     "run_command",
		Command:  "git push origin main",
		Status:   "ok",
	}); err != nil {
		t.Fatal(err)
	}

	d := &Daemon{
		cfg:       Config{StateDir: dir},
		queue:     q,
		traces:    tr,
		connected: true,
		self:      IrvcUser{Username: "intern"},
		channels:  map[int64]IrvcChannel{},
	}

	ts := httptest.NewServer(newDaemonUIHandler(d))
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d", resp.StatusCode)
	}

	resp, err = http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	var st uiStateResponse
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if !st.Live || !st.Connected || st.BotUser != "intern" || len(st.Events) != 1 || len(st.Traces) != 1 {
		t.Fatalf("unexpected /api/state: %+v", st)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	streamResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer streamResp.Body.Close()

	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = tr.Append(TraceEntry{
			EventSeq: ev.Seq,
			Source:   "hook:post",
			Tool:     "run_command",
			Command:  "ssh web01 systemctl status app",
			Status:   "ok",
		})
	}()

	sc := bufio.NewScanner(streamResp.Body)
	gotEvent := false
	gotData := false
	for sc.Scan() {
		line := sc.Text()
		if line == "event: trace" {
			gotEvent = true
		}
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, "systemctl status app") {
			gotData = true
			break
		}
	}
	if !gotEvent || !gotData {
		t.Fatalf("expected SSE trace event, gotEvent=%v gotData=%v", gotEvent, gotData)
	}

	offline := httptest.NewServer(newStandaloneUIHandler(dir, nil))
	defer offline.Close()
	offResp, err := http.Get(offline.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	var offState uiStateResponse
	if err := json.NewDecoder(offResp.Body).Decode(&offState); err != nil {
		offResp.Body.Close()
		t.Fatal(err)
	}
	offResp.Body.Close()
	if offState.Live || len(offState.Events) != 1 || len(offState.Traces) != 2 {
		t.Fatalf("unexpected offline /api/state: %+v", offState)
	}
}
