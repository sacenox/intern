package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestDaemonHTTP(t *testing.T) (*Daemon, *http.ServeMux, string) {
	t.Helper()
	stateDir := t.TempDir()
	reposDir := t.TempDir()
	initTestGitRepo(t, filepath.Join(reposDir, "demo"))

	st, err := openStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sm := newSpaceManager(stateDir, reposDir)
	hm := newHabitatManager(stateDir, reposDir, sm)
	cfg := Config{
		ReposDir:             reposDir,
		StateDir:             stateDir,
		SocketPath:           filepath.Join(stateDir, "intern.sock"),
		AllowedChannels:      []string{"*"},
		AllowedDMUsers:       []string{"*"},
		MaxConcurrentWorkers: 2,
	}
	d := &Daemon{
		cfg:        cfg,
		store:      st,
		spaces:     sm,
		habitats:   hm,
		logger:     log.New(io.Discard, "", 0),
		localPaths: localPrivatePaths(cfg.ReposDir, cfg.StateDir, cfg.SocketPath),
		channels:   map[int64]IrvcChannel{},
		tokens:     map[string]mcpPrincipal{},
	}
	d.runtime = newRuntime(d, st, sm, hm, "")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", d.handleStatus)
	mux.HandleFunc("POST /upload", d.handleUpload)
	mux.HandleFunc("POST /react", d.handleReact)
	mux.HandleFunc("GET /space/context", d.handleSpaceContext)
	mux.HandleFunc("POST /space/memory", d.handleSpaceMemoryWrite)
	mux.HandleFunc("GET /space/file", d.handleSpaceFileRead)
	mux.HandleFunc("POST /space/file", d.handleSpaceFileWrite)
	mux.HandleFunc("POST /worker/start", d.handleWorkerStart)
	mux.HandleFunc("POST /worker/send", d.handleWorkerSend)
	mux.HandleFunc("GET /worker/read", d.handleWorkerRead)
	mux.HandleFunc("GET /worker/list", d.handleWorkerList)
	mux.HandleFunc("GET /worker/search", d.handleWorkerSearch)
	mux.HandleFunc("POST /worker/answer", d.handleWorkerAnswer)
	mux.HandleFunc("POST /worker/stop", d.handleWorkerStop)
	mux.HandleFunc("POST /worker/archive", d.handleWorkerArchive)
	mux.HandleFunc("POST /worker/ask", d.handleWorkerAsk)
	mux.HandleFunc("GET /skills", d.handleSkillsList)
	mux.HandleFunc("GET /skills/load", d.handleSkillsLoad)
	return d, mux, reposDir
}

func doReq(t *testing.T, mux *http.ServeMux, method, path string, headers map[string]string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, r)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestDaemonHTTPBearerAuthRoleIsolationAndConcurrencyCap(t *testing.T) {
	d, mux, _ := newTestDaemonHTTP(t)
	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "alpha-dev"})
	if err != nil {
		t.Fatal(err)
	}
	spOther, err := d.runtime.EnsureSpace(IrvcChannel{ID: 55, Type: "dm", Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated requests to MCP endpoints MUST fail closed with 403 (never default to coordinator).
	for _, tc := range []struct{ method, path string }{
		{"GET", "/space/context"},
		{"POST", "/space/memory"},
		{"POST", "/worker/start"},
		{"POST", "/worker/ask"},
		{"POST", "/upload"},
	} {
		if rec := doReq(t, mux, tc.method, tc.path, map[string]string{
			roleHeader:  string(MCPRoleCoordinator),
			spaceHeader: sp.SpaceID,
		}, map[string]any{}); rec.Code != http.StatusForbidden {
			t.Errorf("unauthenticated %s %s expected 403, got %d", tc.method, tc.path, rec.Code)
		}
	}
	// GET /status stays accessible to local intern status CLI without a bearer token.
	if rec := doReq(t, mux, "GET", "/status", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("GET /status without token expected 200, got %d", rec.Code)
	}

	coordTok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	coordHdr := map[string]string{
		"Authorization": "Bearer " + coordTok,
		roleHeader:      string(MCPRoleCoordinator),
		spaceHeader:     sp.SpaceID,
	}

	// Spoofing a different Space in header must fail with 403.
	if rec := doReq(t, mux, "GET", "/space/context", map[string]string{
		"Authorization": "Bearer " + coordTok,
		spaceHeader:     spOther.SpaceID,
	}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("space header spoof expected 403, got %d", rec.Code)
	}

	// Coordinator can write MEMORY.md and files/.
	rec := doReq(t, mux, "POST", "/space/memory", coordHdr, map[string]any{"content": "# Notes\nPrefers Go.\n"})
	if rec.Code != 200 {
		t.Fatalf("coordinator memory write failed: %d %s", rec.Code, rec.Body.String())
	}
	rec = doReq(t, mux, "POST", "/space/file", coordHdr, map[string]any{"path": "spec.md", "content": "spec body"})
	if rec.Code != 200 {
		t.Fatalf("coordinator file write failed: %d %s", rec.Code, rec.Body.String())
	}

	// Start 2 workers (hits MaxConcurrentWorkers=2), 3rd must be rejected.
	r1 := doReq(t, mux, "POST", "/worker/start", coordHdr, map[string]any{
		"title": "repo-task", "prompt": "check demo", "project": "demo", "files": []string{"spec.md"},
	})
	if r1.Code != 200 {
		t.Fatalf("worker 1 start failed: %d %s", r1.Code, r1.Body.String())
	}
	var w1Resp struct {
		Worker WorkerRecord `json:"worker"`
	}
	_ = json.Unmarshal(r1.Body.Bytes(), &w1Resp)

	r2 := doReq(t, mux, "POST", "/worker/start", coordHdr, map[string]any{
		"title": "scratch-task", "prompt": "analyze",
	})
	if r2.Code != 200 {
		t.Fatalf("worker 2 start failed: %d %s", r2.Code, r2.Body.String())
	}
	r3 := doReq(t, mux, "POST", "/worker/start", coordHdr, map[string]any{
		"title": "overflow", "prompt": "too many",
	})
	if r3.Code != 400 || !strings.Contains(r3.Body.String(), "concurrency cap") {
		t.Fatalf("worker 3 expected concurrency cap error, got %d %s", r3.Code, r3.Body.String())
	}

	// Worker token bound to real worker w1 in sp.
	workerTok := d.issueMCPToken(MCPRoleWorker, sp.SpaceID, w1Resp.Worker.ID)
	workerHdr := map[string]string{
		"Authorization": "Bearer " + workerTok,
		roleHeader:      string(MCPRoleWorker),
		spaceHeader:     sp.SpaceID,
		workerHeader:    w1Resp.Worker.ID,
	}

	// Worker can read space_context (without repos leak) and space_file_read, but is forbidden from writes/starts.
	ctxRec := doReq(t, mux, "GET", "/space/context", workerHdr, nil)
	if ctxRec.Code != 200 || !strings.Contains(ctxRec.Body.String(), "Prefers Go.") {
		t.Fatalf("worker space_context failed: %d %s", ctxRec.Code, ctxRec.Body.String())
	}
	if strings.Contains(ctxRec.Body.String(), `"repos"`) {
		t.Fatalf("worker space_context must not leak repos list: %s", ctxRec.Body.String())
	}
	if rec := doReq(t, mux, "GET", "/space/file?path=spec.md", workerHdr, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "spec body") {
		t.Fatalf("worker space_file_read failed: %d %s", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/space/memory", map[string]any{"content": "hack"}},
		{"POST", "/space/file", map[string]any{"path": "x.md", "content": "hack"}},
		{"POST", "/worker/start", map[string]any{"title": "nested", "prompt": "hi"}},
	} {
		if rec := doReq(t, mux, tc.method, tc.path, workerHdr, tc.body); rec.Code != http.StatusForbidden {
			t.Errorf("worker %s %s expected 403, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Worker token pointing to wrong Space must fail ownership check with 403.
	badWorkerTok := d.issueMCPToken(MCPRoleWorker, spOther.SpaceID, w1Resp.Worker.ID)
	if rec := doReq(t, mux, "GET", "/space/context", map[string]string{
		"Authorization": "Bearer " + badWorkerTok,
	}, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-space worker token expected 403, got %d", rec.Code)
	}

	// Coordinator cannot call worker_ask.
	if rec := doReq(t, mux, "POST", "/worker/ask", coordHdr, map[string]any{"question": "hi"}); rec.Code != http.StatusForbidden {
		t.Fatalf("coordinator worker_ask expected 403, got %d", rec.Code)
	}

	// Status reports spaces and workers accurately.
	stRec := doReq(t, mux, "GET", "/status", nil, nil)
	if stRec.Code != 200 {
		t.Fatalf("status failed: %d", stRec.Code)
	}
	var st DaemonStatus
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Spaces != 2 || st.Workers != 2 || st.ActiveWorkers != 2 {
		t.Fatalf("unexpected status: %+v", st)
	}
}

func TestResolveUploadPathRestrictsToSpaceFilesOnly(t *testing.T) {
	d, _, reposDir := newTestDaemonHTTP(t)
	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "alpha-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.spaces.WriteSpaceFile(sp.SpaceID, "chart.png", "pngdata"); err != nil {
		t.Fatal(err)
	}
	// Create a file in repos_dir and a symlink inside files/ pointing outside.
	repoFile := filepath.Join(reposDir, "secret.txt")
	if err := os.WriteFile(repoFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoFile, filepath.Join(d.spaces.FilesDir(sp.SpaceID), "leak.txt")); err != nil {
		t.Fatal(err)
	}

	// Relative file inside files/ succeeds.
	got, err := d.runtime.resolveUploadPath(sp.SpaceID, "chart.png")
	if err != nil || !strings.HasSuffix(got, filepath.Join("files", "chart.png")) {
		t.Fatalf("valid Space file upload failed: got=%q err=%v", got, err)
	}

	// Reject arbitrary absolute paths, repos_dir files, traversal, MEMORY.md, and symlinks.
	for _, bad := range []string{
		"/etc/passwd",
		repoFile,
		filepath.Join(d.spaces.FilesDir(sp.SpaceID), "chart.png"),
		"../MEMORY.md",
		"secret.txt",
		"leak.txt",
	} {
		if p, err := d.runtime.resolveUploadPath(sp.SpaceID, bad); err == nil {
			t.Errorf("expected upload path %q rejected, got %q", bad, p)
		}
	}
}

func TestHandleReactCrossChannelAndUploadFilenameGuardrail(t *testing.T) {
	// Fake IRVC server returning a message in channel 999 for /api/messages/777/thread.
	irvcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/messages/777/thread" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"root":    IrvcMessage{ID: 777, ChannelID: 999, Body: "other channel"},
				"replies": []IrvcMessage{},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer irvcSrv.Close()

	d, mux, _ := newTestDaemonHTTP(t)
	d.irvc = newIrvcClient(irvcSrv.URL, "irvc_test_secret_token")
	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "alpha-dev"})
	if err != nil {
		t.Fatal(err)
	}
	// Register an active Space turn.
	ev := QueueEvent{ChannelID: 54, ChannelType: "text", MessageID: 100}
	turn := &spaceTurn{
		turnID:          "ch-54:100",
		space:           sp,
		primaryEvent:    &ev,
		originChannelID: 54,
		originMessageID: 100,
	}
	d.runtime.mu.Lock()
	d.runtime.activeSpaceByID[sp.SpaceID] = turn
	d.runtime.activeSpaceByTurn[turn.turnID] = turn
	d.runtime.mu.Unlock()

	tok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	hdr := map[string]string{
		"Authorization": "Bearer " + tok,
		turnHeader:      turn.turnID,
	}

	// Reacting to a message in another channel (channel 999 != 54) must be rejected with 403.
	rec := doReq(t, mux, "POST", "/react", hdr, map[string]any{"messageId": 777, "reaction": "👍"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-channel react expected 403, got %d: %s", rec.Code, rec.Body.String())
	}

	// Uploading a file whose filename contains a secret token must be blocked before upload.
	secretName := "leak-irvc_abcdef123456.txt"
	if _, _, err := d.spaces.WriteSpaceFile(sp.SpaceID, secretName, "ok"); err != nil {
		t.Fatal(err)
	}
	upRec := doReq(t, mux, "POST", "/upload", hdr, map[string]any{"path": secretName, "caption": "clean caption"})
	if upRec.Code != http.StatusBadRequest || !strings.Contains(upRec.Body.String(), "blocked") {
		t.Fatalf("upload with secret filename expected 400 blocked, got %d: %s", upRec.Code, upRec.Body.String())
	}

	// Starting a DM work thread updates originThreadRootID for subsequent worker_start calls.
	turn.markReplied(true, 100)
	_, tid, _ := turn.originSnapshot()
	if tid != 100 {
		t.Fatalf("expected originThreadRootID updated to 100, got %d", tid)
	}

	// StopWorker must NOT mark dispatchedWork on the active turn.
	r1 := doReq(t, mux, "POST", "/worker/start", hdr, map[string]any{"title": "stop-me", "prompt": "hi"})
	if r1.Code != 200 {
		t.Fatalf("worker start: %d %s", r1.Code, r1.Body.String())
	}
	var wResp struct {
		Worker WorkerRecord `json:"worker"`
	}
	_ = json.Unmarshal(r1.Body.Bytes(), &wResp)
	// Reset dispatchedWork and verify StopWorker leaves it false.
	turn.mu.Lock()
	turn.dispatchedWork = false
	turn.mu.Unlock()
	stopRec := doReq(t, mux, "POST", "/worker/stop", hdr, map[string]any{"worker": wResp.Worker.ID})
	if stopRec.Code != 200 {
		t.Fatalf("worker stop: %d %s", stopRec.Code, stopRec.Body.String())
	}
	if turn.didDispatchWork() {
		t.Fatal("StopWorker must not set dispatchedWork on the Space turn")
	}

	// Active MCP bearer tokens must be blocked from outbound replies in both shared and private channels.
	dmSp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 55, Type: "dm", Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.checkContent(sp.ChannelID, "leaked token "+tok); err == nil {
		t.Fatal("expected active MCP token blocked in shared channel")
	}
	if err := d.checkContent(dmSp.ChannelID, "leaked token "+tok); err == nil {
		t.Fatal("expected active MCP token blocked even in private DM")
	}
}

func TestDaemonWorkersDisabledEndpoints(t *testing.T) {
	d, mux, _ := newTestDaemonHTTP(t)
	workersOff := false
	d.cfg.WorkersEnabled = &workersOff

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 77, Type: "text", Name: "shitposting"})
	if err != nil {
		t.Fatal(err)
	}
	coordTok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	hdr := map[string]string{"Authorization": "Bearer " + coordTok}

	// All coordinator worker HTTP endpoints must return 403 with a clear disabled error.
	endpoints := []struct {
		method string
		path   string
		body   any
	}{
		{"POST", "/worker/start", map[string]any{"title": "t", "prompt": "p"}},
		{"POST", "/worker/send", map[string]any{"worker": "w-1", "message": "hi"}},
		{"GET", "/worker/read?worker=w-1", nil},
		{"GET", "/worker/list", nil},
		{"GET", "/worker/search?query=a", nil},
		{"POST", "/worker/answer", map[string]any{"worker": "w-1", "question_id": "q-1", "answer": "yes"}},
		{"POST", "/worker/stop", map[string]any{"worker": "w-1"}},
		{"POST", "/worker/archive", map[string]any{"worker": "w-1"}},
	}
	for _, ep := range endpoints {
		rec := doReq(t, mux, ep.method, ep.path, hdr, ep.body)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "workers_enabled=false") {
			t.Errorf("%s %s expected 403 workers_enabled=false, got %d: %s", ep.method, ep.path, rec.Code, rec.Body.String())
		}
	}

	// /space/context omits repos when workers are disabled.
	ctxRec := doReq(t, mux, "GET", "/space/context", hdr, nil)
	if ctxRec.Code != http.StatusOK {
		t.Fatalf("GET /space/context failed: %d %s", ctxRec.Code, ctxRec.Body.String())
	}
	var ctxResp map[string]any
	if err := json.Unmarshal(ctxRec.Body.Bytes(), &ctxResp); err != nil {
		t.Fatal(err)
	}
	if _, hasRepos := ctxResp["repos"]; hasRepos {
		t.Fatalf("expected /space/context to omit repos when workers_enabled=false, got %#v", ctxResp["repos"])
	}
}

func TestDaemonIgnoredUsersAndCatchUpSkipsDMs(t *testing.T) {
	stateDir := t.TempDir()
	st, err := openStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dmMessagesFetched := false
	irvcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/channels":
			_ = json.NewEncoder(w).Encode([]IrvcChannel{
				{ID: 77, Type: "text", Name: "shitposting"},
				{ID: 88, Type: "dm", Name: "alice", Unread: 3},
			})
		case "/api/channels/88/messages":
			dmMessagesFetched = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []IrvcMessage{{ID: 500, ChannelID: 88, UserID: 2, Username: "alice", Body: "hello dm"}},
				"hasMore":  false,
			})
		case "/api/mentions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mentions": []IrvcMention{
					{
						Kind:   "direct",
						Unread: true,
						Channel: IrvcChannel{
							ID: 77, Type: "text", Name: "shitposting",
						},
						Message: IrvcMessage{
							ID: 101, ChannelID: 77, UserID: 20, Username: "Intern", Body: "@red ping from bot",
						},
					},
					{
						Kind:   "direct",
						Unread: true,
						Channel: IrvcChannel{
							ID: 77, Type: "text", Name: "shitposting",
						},
						Message: IrvcMessage{
							ID: 102, ChannelID: 77, UserID: 30, Username: "xonecas", Body: "@red ping from human",
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(irvcSrv.Close)

	sm := newSpaceManager(stateDir, "")
	hm := newHabitatManager(stateDir, "", sm)
	workersOff := false
	cfg := Config{
		IrvcURL:         irvcSrv.URL,
		StateDir:        stateDir,
		SocketPath:      filepath.Join(stateDir, "red.sock"),
		AllowedChannels: []string{"shitposting"},
		AllowedDMUsers:  nil, // DMs disabled
		IgnoredUsers:    []string{"intern"},
		WorkersEnabled:  &workersOff,
	}
	d := &Daemon{
		cfg:      cfg,
		irvc:     newIrvcClient(irvcSrv.URL, "irvc_testtoken"),
		store:    st,
		spaces:   sm,
		habitats: hm,
		logger:   log.New(io.Discard, "", 0),
		channels: map[int64]IrvcChannel{},
		tokens:   map[string]mcpPrincipal{},
	}
	d.runtime = newRuntime(d, st, sm, hm, "")

	me := IrvcUser{ID: 99, Username: "red"}
	if err := d.catchUp(me); err != nil {
		t.Fatalf("catchUp failed: %v", err)
	}
	if dmMessagesFetched {
		t.Fatal("catchUp must NOT fetch unread DM messages when allowed_dm_users is empty")
	}

	// Live WS event from ignored user (case-insensitive) must be ignored; non-ignored user must be enqueued.
	d.handleWSEvent(me, IrvcWSEvent{
		Type: "message",
		Message: &IrvcMessage{
			ID: 103, ChannelID: 77, UserID: 20, Username: "INTERN", Body: "@red live bot ping",
		},
	})
	d.handleWSEvent(me, IrvcWSEvent{
		Type: "message",
		Message: &IrvcMessage{
			ID: 104, ChannelID: 77, UserID: 30, Username: "xonecas", Body: "@red live human ping",
		},
	})

	// Claim queued items for ch-77: only messages 102 (catchUp) and 104 (live) should exist; 101 and 103 must be ignored.
	spID := SpaceIDForChannel(77, false)
	b1, err := st.ClaimNextTurn(TargetSpace, spID)
	if err != nil || len(b1) != 1 {
		t.Fatalf("first ClaimNextTurn = %+v err=%v", b1, err)
	}
	var ev1 QueueEvent
	_ = json.Unmarshal([]byte(b1[0].PayloadJSON), &ev1)
	if ev1.MessageID != 102 || ev1.Author != "xonecas" {
		t.Fatalf("first claimed event = %+v, want msg 102 by xonecas", ev1)
	}
	b2, err := st.ClaimNextTurn(TargetSpace, spID)
	if err != nil || len(b2) != 1 {
		t.Fatalf("second ClaimNextTurn = %+v err=%v", b2, err)
	}
	var ev2 QueueEvent
	_ = json.Unmarshal([]byte(b2[0].PayloadJSON), &ev2)
	if ev2.MessageID != 104 || ev2.Author != "xonecas" {
		t.Fatalf("second claimed event = %+v, want msg 104 by xonecas", ev2)
	}
	b3, err := st.ClaimNextTurn(TargetSpace, spID)
	if err != nil || len(b3) != 0 {
		t.Fatalf("expected no more queued events, got %+v err=%v", b3, err)
	}
}

func TestDaemonReplyModeChannelAndThreadDefault(t *testing.T) {
	type sentPayload struct {
		ChannelPath  string
		Body         string
		ReplyToID    int64
		ThreadRootID int64
	}
	var sent []sentPayload
	var nextID int64 = 900

	irvcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
			var req struct {
				Body         string `json:"body"`
				ReplyToID    int64  `json:"replyToId"`
				ThreadRootID int64  `json:"threadRootId"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			sent = append(sent, sentPayload{
				ChannelPath:  r.URL.Path,
				Body:         req.Body,
				ReplyToID:    req.ReplyToID,
				ThreadRootID: req.ThreadRootID,
			})
			nextID++
			_ = json.NewEncoder(w).Encode(IrvcMessage{
				ID:           nextID,
				ChannelID:    77,
				Body:         req.Body,
				ReplyToID:    req.ReplyToID,
				ThreadRootID: req.ThreadRootID,
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []IrvcMessage{{ID: 250, ChannelID: 77, Body: "newer"}},
				"hasMore":  false,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/upload":
			_ = json.NewEncoder(w).Encode(map[string]any{"url": "/media/pic.png"})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/read"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(irvcSrv.Close)

	setupDaemon := func(replyMode string) (*Daemon, *http.ServeMux) {
		d, mux, _ := newTestDaemonHTTP(t)
		d.cfg.ReplyMode = replyMode
		d.irvc = newIrvcClient(irvcSrv.URL, "irvc_testtoken")
		mux.HandleFunc("POST /reply", d.handleReply)
		return d, mux
	}

	// 1) reply_mode="channel": /reply, /upload, and fallback reply all post directly to channel with replyTo=0, threadRoot=0.
	d, mux := setupDaemon("channel")
	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 77, Type: "text", Name: "shitposting"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.spaces.WriteSpaceFile(sp.SpaceID, "pic.png", "fakepng"); err != nil {
		t.Fatal(err)
	}
	tok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	ev := QueueEvent{
		Kind:         "mention",
		ChannelID:    77,
		ChannelType:  "text",
		ChannelName:  "shitposting",
		Scope:        "shared",
		MessageID:    210,
		ThreadRootID: 200,
		Author:       "xonecas",
		Body:         "@red yo",
	}
	turn := &spaceTurn{
		turnID:             "ch-77:210",
		space:              sp,
		primaryEvent:       &ev,
		originChannelID:    77,
		originThreadRootID: 200,
		originMessageID:    210,
	}
	d.runtime.mu.Lock()
	d.runtime.activeSpaceByID[sp.SpaceID] = turn
	d.runtime.activeSpaceByTurn[turn.turnID] = turn
	d.runtime.mu.Unlock()

	hdr := map[string]string{
		"Authorization": "Bearer " + tok,
		turnHeader:      turn.turnID,
	}
	rec := doReq(t, mux, "POST", "/reply", hdr, map[string]any{
		"body":         "direct channel reply",
		"mode":         "thread",
		"threadRootId": 200,
		"replyToId":    210,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /reply failed: %d %s", rec.Code, rec.Body.String())
	}
	upRec := doReq(t, mux, "POST", "/upload", hdr, map[string]any{
		"path":         "pic.png",
		"caption":      "look",
		"mode":         "thread",
		"threadRootId": 200,
		"replyToId":    210,
	})
	if upRec.Code != http.StatusOK {
		t.Fatalf("POST /upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	if err := d.runtime.postCoordinatorFallback(t.Context(), nil, turn, "fallback text"); err != nil {
		t.Fatalf("postCoordinatorFallback failed: %v", err)
	}
	if len(sent) != 3 {
		t.Fatalf("expected 3 sent messages in channel mode, got %d: %+v", len(sent), sent)
	}
	for i, s := range sent {
		if s.ReplyToID != 0 || s.ThreadRootID != 0 {
			t.Errorf("channel mode message[%d] (%q) had replyTo=%d threadRoot=%d, want 0/0", i, s.Body, s.ReplyToID, s.ThreadRootID)
		}
	}

	// DM remains unaffected in channel mode (quotes msg 100 when latest is 250).
	dmSp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 88, Type: "dm", Name: "xonecas"})
	if err != nil {
		t.Fatal(err)
	}
	dmEv := QueueEvent{Kind: "dm", ChannelID: 88, ChannelType: "dm", ChannelName: "xonecas", Scope: "private", MessageID: 100}
	dmTurn := &spaceTurn{
		turnID:          "dm-88:100",
		space:           dmSp,
		primaryEvent:    &dmEv,
		originChannelID: 88,
		originMessageID: 100,
	}
	if _, err := d.postSpaceTurnReply(dmTurn, "dm reply", "direct", 0, 0); err != nil {
		t.Fatalf("DM reply failed: %v", err)
	}
	dmSent := sent[len(sent)-1]
	if dmSent.ReplyToID != 100 || dmSent.ThreadRootID != 0 {
		t.Fatalf("DM reply in channel mode should still quote msg 100, got %+v", dmSent)
	}

	// 2) Default reply_mode="" ("thread"): channel reply threads on msg 200 as before.
	dDef, muxDef := setupDaemon("")
	spDef, err := dDef.runtime.EnsureSpace(IrvcChannel{ID: 77, Type: "text", Name: "general"})
	if err != nil {
		t.Fatal(err)
	}
	tokDef := dDef.issueMCPToken(MCPRoleCoordinator, spDef.SpaceID, "")
	evDef := QueueEvent{Kind: "mention", ChannelID: 77, ChannelType: "text", ChannelName: "general", Scope: "shared", MessageID: 200}
	turnDef := &spaceTurn{
		turnID:             "ch-77:200",
		space:              spDef,
		primaryEvent:       &evDef,
		originChannelID:    77,
		originThreadRootID: 200,
		originMessageID:    200,
	}
	dDef.runtime.mu.Lock()
	dDef.runtime.activeSpaceByID[spDef.SpaceID] = turnDef
	dDef.runtime.activeSpaceByTurn[turnDef.turnID] = turnDef
	dDef.runtime.mu.Unlock()
	recDef := doReq(t, muxDef, "POST", "/reply", map[string]string{
		"Authorization": "Bearer " + tokDef,
		turnHeader:      turnDef.turnID,
	}, map[string]any{"body": "threaded reply"})
	if recDef.Code != http.StatusOK {
		t.Fatalf("default POST /reply failed: %d %s", recDef.Code, recDef.Body.String())
	}
	defSent := sent[len(sent)-1]
	if defSent.ThreadRootID != 200 || defSent.ReplyToID != 0 {
		t.Fatalf("default thread mode should thread on 200, got %+v", defSent)
	}
}

func TestSpaceTurnNoAutoReactAndTriggersTyping(t *testing.T) {
	var reactCalls atomic.Int32
	var explicitReactCalls atomic.Int32
	var postedBody atomic.Value

	irvcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reactions"):
			reactCalls.Add(1)
			explicitReactCalls.Add(1)
			_ = json.NewEncoder(w).Encode(IrvcMessage{
				ID:        301,
				ChannelID: 77,
				Reactions: map[string][]string{"❤️": {"red"}},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []IrvcMessage{{ID: 301, ChannelID: 77, UserID: 2, Username: "xonecas", Body: "@red ping"}},
				"hasMore":  false,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
			var req struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			postedBody.Store(req.Body)
			_ = json.NewEncoder(w).Encode(IrvcMessage{ID: 302, ChannelID: 77, Body: req.Body})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/read"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(irvcSrv.Close)

	// Fake ACP server script that replies to initialize, session/new, and session/prompt.
	fakeACP := filepath.Join(t.TempDir(), "fake-acp.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"fake-acp","version":"0.1"}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-1"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","messageId":"m1","content":{"text":"pong"}}}}\n'
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
  esac
done
`
	if err := os.WriteFile(fakeACP, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	// Capture WS typing indicator sent by executeSpaceTurn via net.Pipe.
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})
	typingCh := make(chan string, 1)
	go func() {
		br := bufio.NewReader(serverConn)
		var hdr [2]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return
		}
		n := int(hdr[1] & 0x7f)
		var mask [4]byte
		if _, err := io.ReadFull(br, mask[:]); err != nil {
			return
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(br, payload); err != nil {
			return
		}
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
		typingCh <- string(payload)
	}()

	d, mux, _ := newTestDaemonHTTP(t)
	d.cfg.ACPCommand = []string{fakeACP}
	d.cfg.ACPMode = "none"
	d.irvc = newIrvcClient(irvcSrv.URL, "irvc_testtoken")
	d.ws = &wsConn{conn: clientConn, br: bufio.NewReader(clientConn)}
	t.Cleanup(func() { d.runtime.Close() })

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 77, Type: "text", Name: "shitposting"})
	if err != nil {
		t.Fatal(err)
	}
	ev := QueueEvent{
		Kind:        "mention",
		ChannelID:   77,
		ChannelType: "text",
		ChannelName: "shitposting",
		Scope:       "shared",
		MessageID:   301,
		Author:      "xonecas",
		Body:        "@red ping",
	}
	if _, _, err := d.store.EnqueueIRVCMessage(sp.SpaceID, ev); err != nil {
		t.Fatal(err)
	}
	batch, err := d.store.ClaimNextTurn(TargetSpace, sp.SpaceID)
	if err != nil || len(batch) != 1 {
		t.Fatalf("ClaimNextTurn = %+v err=%v", batch, err)
	}

	d.runtime.executeSpaceTurn(t.Context(), sp.SpaceID, batch)

	// Incoming mention must NOT automatically call ToggleReaction.
	if got := reactCalls.Load(); got != 0 {
		t.Fatalf("incoming mention triggered %d automatic reaction call(s), want 0", got)
	}
	// Typing indicator must have been sent over WS for channel 77.
	select {
	case frame := <-typingCh:
		var msg struct {
			Type      string `json:"type"`
			ChannelID int64  `json:"channelId"`
		}
		if err := json.Unmarshal([]byte(frame), &msg); err != nil || msg.Type != "typing" || msg.ChannelID != 77 {
			t.Fatalf("unexpected typing WS frame: %q (%v)", frame, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for typing indicator WS frame")
	}
	if got, _ := postedBody.Load().(string); got != "pong" {
		t.Fatalf("posted reply = %q, want %q", got, "pong")
	}

	// Explicit intern_react (/react) still works when intentionally called.
	tok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	turn := &spaceTurn{
		turnID:          "ch-77:301",
		space:           sp,
		primaryEvent:    &ev,
		originChannelID: 77,
		originMessageID: 301,
	}
	d.runtime.mu.Lock()
	d.runtime.activeSpaceByID[sp.SpaceID] = turn
	d.runtime.activeSpaceByTurn[turn.turnID] = turn
	d.runtime.mu.Unlock()
	rec := doReq(t, mux, "POST", "/react", map[string]string{
		"Authorization": "Bearer " + tok,
		turnHeader:      turn.turnID,
	}, map[string]any{"reaction": "❤️"})
	if rec.Code != http.StatusOK || explicitReactCalls.Load() != 1 {
		t.Fatalf("explicit POST /react expected 200 and 1 call, got %d calls=%d body=%s", rec.Code, explicitReactCalls.Load(), rec.Body.String())
	}
}

func TestFailedTurnPreservesSeenCursorForNextTurn(t *testing.T) {
	messages := []IrvcMessage{
		{ID: 10, ChannelID: 77, UserID: 2, Username: "xonecas", Body: "@red turn one", CreatedAt: 1000},
	}
	nextID := int64(10)

	irvcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/messages"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": messages,
				"hasMore":  false,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages"):
			var req struct {
				Body string `json:"body"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			nextID++
			msg := IrvcMessage{
				ID:        nextID,
				ChannelID: 77,
				UserID:    99,
				Username:  "red",
				Body:      req.Body,
				CreatedAt: 1000 + nextID,
			}
			messages = append(messages, msg)
			_ = json.NewEncoder(w).Encode(msg)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/read"):
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(irvcSrv.Close)

	// Fake ACP server: turn 1 succeeds, turn 2 returns JSON-RPC error (staying alive), turn 3 succeeds.
	// Records each received prompt line to promptsFile.
	promptsFile := filepath.Join(t.TempDir(), "prompts.log")
	fakeACP := filepath.Join(t.TempDir(), "fake-acp-turns.sh")
	script := `#!/bin/sh
turn=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{},"agentInfo":{"name":"fake-acp","version":"0.1"}}}\n' "$id"
      ;;
    *'"method":"session/new"'*)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-1"}}\n' "$id"
      ;;
    *'"method":"session/prompt"'*)
      turn=$((turn + 1))
      printf 'TURN=%s %s\n' "$turn" "$line" >> "` + promptsFile + `"
      if [ "$turn" -eq 2 ]; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32000,"message":"backend restarted"}}\n' "$id"
      else
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-1","update":{"sessionUpdate":"agent_message_chunk","messageId":"m%s","content":{"text":"reply %s"}}}}\n' "$turn" "$turn"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      fi
      ;;
  esac
done
`
	if err := os.WriteFile(fakeACP, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	d, _, _ := newTestDaemonHTTP(t)
	d.cfg.ACPCommand = []string{fakeACP}
	d.cfg.ACPMode = "none"
	d.cfg.ReplyMode = "channel"
	d.irvc = newIrvcClient(irvcSrv.URL, "irvc_testtoken")
	t.Cleanup(func() { d.runtime.Close() })

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 77, Type: "text", Name: "shitposting"})
	if err != nil {
		t.Fatal(err)
	}

	runMention := func(msg IrvcMessage) {
		t.Helper()
		ev := QueueEvent{
			Kind:        "mention",
			ChannelID:   77,
			ChannelType: "text",
			ChannelName: "shitposting",
			Scope:       "shared",
			MessageID:   msg.ID,
			Author:      msg.Username,
			Body:        msg.Body,
			CreatedAt:   msg.CreatedAt,
		}
		if _, _, err := d.store.EnqueueIRVCMessage(sp.SpaceID, ev); err != nil {
			t.Fatal(err)
		}
		batch, err := d.store.ClaimNextTurn(TargetSpace, sp.SpaceID)
		if err != nil || len(batch) != 1 {
			t.Fatalf("ClaimNextTurn(msg=%d) = %+v err=%v", msg.ID, batch, err)
		}
		d.runtime.executeSpaceTurn(t.Context(), sp.SpaceID, batch)
	}

	// Turn 1: msg 10 succeeds, posts reply msg 11, advances LastSeenID to 11.
	runMention(messages[0])
	if cur := d.store.GetCursor(77); cur.LastSeenID != 11 {
		t.Fatalf("after turn 1 LastSeenID = %d, want 11", cur.LastSeenID)
	}

	// Turn 2: msg 12 fails in proc.Prompt and posts failure notice msg 13.
	// Neither buildCoordinatorPrompt nor postSpaceFailureNotice may advance LastSeenID past 11.
	nextID = 12
	msg12 := IrvcMessage{ID: 12, ChannelID: 77, UserID: 2, Username: "xonecas", Body: "@red turn two fails", CreatedAt: 1012}
	messages = append(messages, msg12)
	runMention(msg12)
	if cur := d.store.GetCursor(77); cur.LastSeenID != 11 {
		t.Fatalf("after failed turn 2 LastSeenID = %d, want 11 (unchanged)", cur.LastSeenID)
	}
	if len(messages) != 4 || messages[3].ID != 13 || !strings.Contains(messages[3].Body, "could not finish") {
		t.Fatalf("expected failure notice at msg 13, got %+v", messages)
	}

	// Turn 3: msg 14 runs on the existing session and must receive CONTEXT with msg 12, 13, and 14.
	nextID = 14
	msg14 := IrvcMessage{ID: 14, ChannelID: 77, UserID: 2, Username: "xonecas", Body: "@red turn three", CreatedAt: 1014}
	messages = append(messages, msg14)
	runMention(msg14)
	if cur := d.store.GetCursor(77); cur.LastSeenID < 14 {
		t.Fatalf("after turn 3 LastSeenID = %d, want >= 14", cur.LastSeenID)
	}

	rawLog, err := os.ReadFile(promptsFile)
	if err != nil {
		t.Fatal(err)
	}
	var turn3Line string
	for _, ln := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		if strings.HasPrefix(ln, "TURN=3 ") {
			turn3Line = ln
			break
		}
	}
	if turn3Line == "" {
		t.Fatalf("missing TURN=3 prompt in log:\n%s", string(rawLog))
	}
	for _, want := range []string{"CONTEXT channel=77", "12\\txonecas\\t@red turn two fails", "13\\tred\\tI could not finish", "14\\txonecas\\t@red turn three"} {
		if !strings.Contains(turn3Line, want) {
			t.Errorf("turn 3 prompt missing %q:\n%s", want, turn3Line)
		}
	}

	// Verify explicit ContextInitialLimit > 0 is honored on fresh sessions.
	d.cfg.ContextInitialLimit = 2
	freshPrompt, pendingSeen := d.runtime.buildCoordinatorPrompt(
		sp,
		"ch-77:14",
		[]QueueEvent{{Kind: "mention", ChannelID: 77, ChannelType: "text", ChannelName: "shitposting", MessageID: 14, Author: "xonecas", Body: "@red turn three"}},
		nil, nil, nil,
		true, false,
	)
	if len(pendingSeen) != 1 || pendingSeen[0].MessageID < 14 {
		t.Fatalf("unexpected pendingSeen: %+v", pendingSeen)
	}
	if strings.Contains(freshPrompt, "10\txonecas\t@red turn one") {
		t.Fatalf("ContextInitialLimit=2 should cap fresh session context to 2 latest messages:\n%s", freshPrompt)
	}
}

func TestSpaceContextRoleAwareBrief(t *testing.T) {
	d, mux, _ := newTestDaemonHTTP(t)
	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 77, Type: "text", Name: "shitposting"})
	if err != nil {
		t.Fatal(err)
	}

	// Coordinator /space/context must NOT include the worker-only brief.
	coordTok := d.issueMCPToken(MCPRoleCoordinator, sp.SpaceID, "")
	coordRec := doReq(t, mux, "GET", "/space/context", map[string]string{"Authorization": "Bearer " + coordTok}, nil)
	if coordRec.Code != http.StatusOK {
		t.Fatalf("coordinator /space/context failed: %d %s", coordRec.Code, coordRec.Body.String())
	}
	var coordResp map[string]any
	if err := json.Unmarshal(coordRec.Body.Bytes(), &coordResp); err != nil {
		t.Fatal(err)
	}
	if _, hasBrief := coordResp["brief"]; hasBrief {
		t.Fatalf("coordinator /space/context must not include worker brief, got %#v", coordResp["brief"])
	}
	if strings.Contains(coordRec.Body.String(), "Delegated worker") || strings.Contains(coordRec.Body.String(), "worker_ask") {
		t.Fatalf("coordinator /space/context leaked worker text: %s", coordRec.Body.String())
	}

	// Worker /space/context must still include RenderSpaceBrief.
	wk, err := d.runtime.StartWorker(sp.SpaceID, nil, "check", "do thing", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	workerTok := d.issueMCPToken(MCPRoleWorker, sp.SpaceID, wk.ID)
	workerRec := doReq(t, mux, "GET", "/space/context", map[string]string{"Authorization": "Bearer " + workerTok}, nil)
	if workerRec.Code != http.StatusOK {
		t.Fatalf("worker /space/context failed: %d %s", workerRec.Code, workerRec.Body.String())
	}
	var workerResp map[string]any
	if err := json.Unmarshal(workerRec.Body.Bytes(), &workerResp); err != nil {
		t.Fatal(err)
	}
	brief, _ := workerResp["brief"].(string)
	if !strings.Contains(brief, "Delegated worker") || !strings.Contains(brief, "worker_ask") {
		t.Fatalf("worker /space/context missing RenderSpaceBrief, got %q", brief)
	}
}
