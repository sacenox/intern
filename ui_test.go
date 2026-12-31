package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestUIDaemon(t *testing.T) (*Daemon, *uiServer, func()) {
	t.Helper()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	reposDir := filepath.Join(tmp, "repos")
	if err := os.MkdirAll(reposDir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := openStore(stateDir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	spaces := newSpaceManager(stateDir, reposDir)
	habitats := newHabitatManager(stateDir, reposDir, spaces)
	cfg := Config{
		IrvcURL:              "http://127.0.0.1:8080",
		ReposDir:             reposDir,
		SocketPath:           filepath.Join(tmp, "intern.sock"),
		StateDir:             stateDir,
		ACPCommand:           []string{"agy", "acp"},
		ACPModel:             "gemini-4-neon",
		ACPThoughtLevel:      "high",
		ACPMode:              "auto",
		SessionIdleTTLSec:    3600,
		MaxConcurrentWorkers: 6,
		UIAddr:               "127.0.0.1:0",
		Token:                "irvc_super_secret_token_do_not_leak",
	}
	d := &Daemon{
		cfg:        cfg,
		store:      store,
		spaces:     spaces,
		habitats:   habitats,
		logger:     log.New(io.Discard, "", 0),
		localPaths: localPrivatePaths(cfg.ReposDir, cfg.StateDir, cfg.SocketPath),
		hostname:   "testhost",
		connected:  true,
		self:       IrvcUser{ID: 18, Username: "intern"},
		channels:   map[int64]IrvcChannel{},
		tokens:     map[string]mcpPrincipal{},
		uiHub:      newUIEventHub(20 * time.Millisecond),
	}
	d.runtime = newRuntime(d, store, spaces, habitats, "")
	d.issueMCPToken(MCPRoleCoordinator, "ch-54", "")

	uiSrv, ln, err := startUIServer(d, "127.0.0.1:0")
	if err != nil {
		store.Close()
		t.Fatalf("startUIServer: %v", err)
	}
	d.uiSrv = uiSrv
	go func() { _ = uiSrv.Serve(ln) }()

	cleanup := func() {
		d.Close()
		_ = store.Close()
	}
	return d, uiSrv, cleanup
}

func initUITestGitRepo(t *testing.T, repoDir string) {
	t.Helper()
	if err := os.MkdirAll(repoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test"},
	} {
		if _, err := runGit(repoDir, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	if err := os.WriteFile(filepath.Join(repoDir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repoDir, "add", "."); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(repoDir, "commit", "-m", "init"); err != nil {
		t.Fatal(err)
	}
}

func TestValidateLoopbackAddrAndConfig(t *testing.T) {
	valid := []string{
		"127.0.0.1:7842",
		"127.0.0.1:0",
		"[::1]:7842",
		"[::1]:0",
		"localhost:7842",
		"LOCALHOST:0",
	}
	for _, addr := range valid {
		if err := validateLoopbackAddr(addr); err != nil {
			t.Errorf("expected loopback addr %q to be valid, got %v", addr, err)
		}
	}

	invalid := []string{
		"0.0.0.0:7842",
		"[::]:7842",
		":7842",
		"127.0.0.2:7842",
		"[::ffff:127.0.0.1]:7842",
		"[::1%lo]:7842",
		"192.168.1.5:7842",
		"10.0.0.1:7842",
		"hulk:7842",
		"evil.com:7842",
		"127.0.0.1",
		"127.0.0.1:-1",
		"127.0.0.1:+7842",
		"127.0.0.1:07842",
		"127.0.0.1:99999",
	}
	for _, addr := range invalid {
		if err := validateLoopbackAddr(addr); err == nil {
			t.Errorf("expected non-loopback/invalid addr %q to be rejected", addr)
		}
	}

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"ui_addr":"0.0.0.0:7842"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(cfgPath, Config{}); err == nil {
		t.Fatal("expected loadConfig to reject 0.0.0.0:7842")
	}

	t.Setenv("INTERN_UI_ADDR", "127.0.0.1:7842")
	cfg, err := loadConfig(filepath.Join(tmp, "missing.json"), Config{})
	if err != nil {
		t.Fatalf("expected env INTERN_UI_ADDR valid, got %v", err)
	}
	if cfg.UIAddr != "127.0.0.1:7842" {
		t.Fatalf("expected UIAddr 127.0.0.1:7842, got %q", cfg.UIAddr)
	}
}

func TestUISecurityHostAndCSRF(t *testing.T) {
	_, uiSrv, cleanup := newTestUIDaemon(t)
	defer cleanup()

	handler := uiSrv.Handler()

	// Host DNS-rebinding & port validation rejection
	for _, badHost := range []string{
		"evil.com:" + uiSrv.boundPort,
		"127.0.0.1.evil.com:" + uiSrv.boundPort,
		"192.168.1.10:" + uiSrv.boundPort,
		"0.0.0.0:" + uiSrv.boundPort,
		"127.0.0.1:9999",
		"localhost:9999",
		"[::1]:9999",
		"127.0.0.1",
		"localhost",
		"[::1]",
		" 127.0.0.1:" + uiSrv.boundPort,
		"127.0.0.1:" + uiSrv.boundPort + " ",
		"127.0.0.1:+" + uiSrv.boundPort,
		"127.0.0.1:0" + uiSrv.boundPort,
		"",
	} {
		req := httptest.NewRequest(http.MethodGet, "/api/snapshot", nil)
		req.Host = badHost
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("Host=%q: got %d, want 403", badHost, rec.Code)
		}
	}

	for _, goodHost := range []string{"127.0.0.1:" + uiSrv.boundPort, "localhost:" + uiSrv.boundPort, "LOCALHOST:" + uiSrv.boundPort, "[::1]:" + uiSrv.boundPort} {
		req := httptest.NewRequest(http.MethodGet, "/api/snapshot", nil)
		req.Host = goodHost
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("Host=%q: got %d, want 200", goodHost, rec.Code)
		}
		if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "" {
			t.Errorf("unexpected CORS header on /api/snapshot: %q", acao)
		}
	}

	// Cross-site / same-site browser probes to GET /api/* must be rejected; same-origin & none allowed
	for _, badSFS := range []string{"cross-site", "same-site"} {
		for _, path := range []string{"/api/snapshot", "/api/events"} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = "127.0.0.1:" + uiSrv.boundPort
			req.Header.Set("Sec-Fetch-Site", badSFS)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Errorf("GET %s Sec-Fetch-Site=%q: got %d, want 403", path, badSFS, rec.Code)
			}
		}
	}
	for _, goodSFS := range []string{"same-origin", "none"} {
		req := httptest.NewRequest(http.MethodGet, "/api/snapshot", nil)
		req.Host = "127.0.0.1:" + uiSrv.boundPort
		req.Header.Set("Sec-Fetch-Site", goodSFS)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET /api/snapshot Sec-Fetch-Site=%q: got %d, want 200", goodSFS, rec.Code)
		}
	}

	// CSRF rejection on mutations
	csrfBad := []struct {
		name   string
		host   string
		origin string
		sfs    string
	}{
		{"no headers", "127.0.0.1:" + uiSrv.boundPort, "", ""},
		{"evil origin", "127.0.0.1:" + uiSrv.boundPort, "http://evil.com", ""},
		{"wrong port origin", "127.0.0.1:" + uiSrv.boundPort, "http://127.0.0.1:9999", ""},
		{"host mismatch origin", "localhost:" + uiSrv.boundPort, "http://127.0.0.1:" + uiSrv.boundPort, ""},
		{"null origin", "127.0.0.1:" + uiSrv.boundPort, "null", ""},
		{"https origin", "127.0.0.1:" + uiSrv.boundPort, "https://127.0.0.1:" + uiSrv.boundPort, ""},
		{"cross-site sec-fetch-site", "127.0.0.1:" + uiSrv.boundPort, "http://127.0.0.1:" + uiSrv.boundPort, "cross-site"},
		{"same-site sec-fetch-site", "127.0.0.1:" + uiSrv.boundPort, "", "same-site"},
	}
	for _, tc := range csrfBad {
		req := httptest.NewRequest(http.MethodPut, "/api/spaces/ch-1/memory", strings.NewReader(`{"content":"x"}`))
		req.Host = tc.host
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.sfs != "" {
			req.Header.Set("Sec-Fetch-Site", tc.sfs)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("CSRF case %q: got %d, want 403", tc.name, rec.Code)
		}
	}

	// Duplicate Origin or Sec-Fetch-Site headers must be rejected
	dupReq := httptest.NewRequest(http.MethodPut, "/api/spaces/ch-1/memory", strings.NewReader(`{"content":"x"}`))
	dupReq.Host = "127.0.0.1:" + uiSrv.boundPort
	dupReq.Header.Add("Origin", "http://127.0.0.1:"+uiSrv.boundPort)
	dupReq.Header.Add("Origin", "http://evil.com")
	dupRec := httptest.NewRecorder()
	handler.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusForbidden {
		t.Errorf("duplicate Origin: got %d, want 403", dupRec.Code)
	}

	// Index serves CSP header locking down external origins
	idxReq := httptest.NewRequest(http.MethodGet, "/", nil)
	idxReq.Host = "127.0.0.1:" + uiSrv.boundPort
	idxRec := httptest.NewRecorder()
	handler.ServeHTTP(idxRec, idxReq)
	if csp := idxRec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Errorf("expected strict CSP header on /, got %q", csp)
	}

	// Valid Origin passes CSRF (reaches 404 for unknown space)
	req := httptest.NewRequest(http.MethodPut, "/api/spaces/ch-999/memory", strings.NewReader(`{"content":"x"}`))
	req.Host = "127.0.0.1:" + uiSrv.boundPort
	req.Header.Set("Origin", "http://127.0.0.1:"+uiSrv.boundPort)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 after passing CSRF, got %d: %s", rec.Code, rec.Body.String())
	}

	// Valid Sec-Fetch-Site: same-origin without Origin passes CSRF
	req2 := httptest.NewRequest(http.MethodPut, "/api/spaces/ch-999/memory", strings.NewReader(`{"content":"x"}`))
	req2.Host = "127.0.0.1:" + uiSrv.boundPort
	req2.Header.Set("Sec-Fetch-Site", "same-origin")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 with Sec-Fetch-Site: same-origin, got %d", rec2.Code)
	}
}

func TestUIStaticAssetsAndStatusUIURL(t *testing.T) {
	d, uiSrv, cleanup := newTestUIDaemon(t)
	defer cleanup()

	// Verify GET /status includes uiUrl and never leaks secrets
	statusRec := httptest.NewRecorder()
	d.handleStatus(statusRec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status code: %d", statusRec.Code)
	}
	var st DaemonStatus
	if err := json.Unmarshal(statusRec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.UIURL != uiSrv.URL() || !strings.HasPrefix(st.UIURL, "http://127.0.0.1:") {
		t.Fatalf("unexpected uiUrl: %q", st.UIURL)
	}
	if strings.Contains(statusRec.Body.String(), "irvc_super_secret_token") {
		t.Fatal("status leaked IRVC token")
	}

	// Verify index.html & bundled WOFF2 font served locally without CDN links
	resp, err := http.Get(uiSrv.URL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: %d", resp.StatusCode)
	}
	html := string(body)
	if !strings.Contains(html, "figtree-latin-wght-normal.woff2") {
		t.Fatal("index.html missing bundled Figtree woff2")
	}
	if strings.Contains(html, "fonts.googleapis.com") || strings.Contains(html, "fonts.gstatic.com") {
		t.Fatal("index.html must never link Google Fonts CDN")
	}

	fontResp, err := http.Get(uiSrv.URL() + "/assets/figtree-latin-wght-normal.woff2")
	if err != nil {
		t.Fatal(err)
	}
	fontBytes, _ := io.ReadAll(fontResp.Body)
	fontResp.Body.Close()
	if fontResp.StatusCode != http.StatusOK || len(fontBytes) < 10000 {
		t.Fatalf("font fetch failed: status=%d len=%d", fontResp.StatusCode, len(fontBytes))
	}
	if ct := fontResp.Header.Get("Content-Type"); ct != "font/woff2" {
		t.Fatalf("unexpected font content-type: %q", ct)
	}
}

func TestUISnapshotAndSSELiveUpdates(t *testing.T) {
	d, uiSrv, cleanup := newTestUIDaemon(t)
	defer cleanup()

	ch := IrvcChannel{ID: 54, Type: "text", Name: "irvc-dev"}
	sp, err := d.runtime.EnsureSpace(ch)
	if err != nil {
		t.Fatal(err)
	}

	// Connect SSE client
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, uiSrv.URL()+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("unexpected SSE content-type: %q", resp.Header.Get("Content-Type"))
	}

	sc := bufio.NewScanner(resp.Body)
	// First line should be ": connected"
	if !sc.Scan() || !strings.Contains(sc.Text(), "connected") {
		t.Fatalf("expected initial connected comment, got %q (err=%v)", sc.Text(), sc.Err())
	}

	// Trigger multiple rapid notifications and verify coalesced update arrives
	d.notifyUI("test1")
	d.notifyUI("test2")
	d.notifyUI("test3")

	gotEvent := false
	gotData := ""
	for sc.Scan() {
		line := sc.Text()
		if line == "event: update" {
			gotEvent = true
		} else if strings.HasPrefix(line, "data: ") {
			gotData = strings.TrimPrefix(line, "data: ")
			break
		}
	}
	if !gotEvent || !strings.Contains(gotData, `"seq":`) {
		t.Fatalf("did not receive SSE update event: gotEvent=%v data=%q err=%v", gotEvent, gotData, sc.Err())
	}

	// Check snapshot contents & no secrets
	snapResp, err := http.Get(uiSrv.URL() + "/api/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	snapRaw, _ := io.ReadAll(snapResp.Body)
	snapResp.Body.Close()
	if snapResp.StatusCode != http.StatusOK {
		t.Fatalf("snapshot status: %d", snapResp.StatusCode)
	}
	if strings.Contains(string(snapRaw), "irvc_super_secret_token") {
		t.Fatal("snapshot leaked IRVC token")
	}
	var snap uiSnapshotResponse
	if err := json.Unmarshal(snapRaw, &snap); err != nil {
		t.Fatal(err)
	}
	if !snap.Daemon.Connected || snap.Daemon.BotUser != "intern" || snap.Daemon.DBSizeBytes <= 0 {
		t.Fatalf("unexpected daemon snapshot: %+v", snap.Daemon)
	}
	if len(snap.Spaces) != 1 || snap.Spaces[0].SpaceID != sp.SpaceID || snap.Spaces[0].Name != "#irvc-dev" {
		t.Fatalf("unexpected spaces snapshot: %+v", snap.Spaces)
	}
}

func TestUIMemoryConflictAndFilesSecurity(t *testing.T) {
	d, uiSrv, cleanup := newTestUIDaemon(t)
	defer cleanup()

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "irvc-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.spaces.WriteSpaceFile(sp.SpaceID, "notes.md", "hello notes"); err != nil {
		t.Fatal(err)
	}
	// Create a symlink inside files/ pointing outside to verify rejection
	outside := filepath.Join(t.TempDir(), "secret.txt")
	_ = os.WriteFile(outside, []byte("outside secret"), 0o600)
	_ = os.Symlink(outside, filepath.Join(d.spaces.FilesDir(sp.SpaceID), "escape.txt"))

	// Read MEMORY.md
	memResp, err := http.Get(uiSrv.URL() + "/api/spaces/" + sp.SpaceID + "/memory")
	if err != nil {
		t.Fatal(err)
	}
	var memData struct {
		Content string `json:"content"`
		SHA256  string `json:"sha256"`
	}
	_ = json.NewDecoder(memResp.Body).Decode(&memData)
	memResp.Body.Close()
	if memResp.StatusCode != http.StatusOK || memData.SHA256 == "" {
		t.Fatalf("memory GET failed: %d %+v", memResp.StatusCode, memData)
	}

	// Update MEMORY.md with matching expected_hash
	putMemory := func(content, expectedHash string) *http.Response {
		payload, _ := json.Marshal(map[string]string{"content": content, "expected_hash": expectedHash})
		req, _ := http.NewRequest(http.MethodPut, uiSrv.URL()+"/api/spaces/"+sp.SpaceID+"/memory", bytes.NewReader(payload))
		req.Header.Set("Origin", uiSrv.URL())
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	r1 := putMemory("# Updated Memory\nLine 2\n", memData.SHA256)
	var r1Body map[string]any
	_ = json.NewDecoder(r1.Body).Decode(&r1Body)
	r1.Body.Close()
	if r1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on valid expected_hash, got %d: %+v", r1.StatusCode, r1Body)
	}

	// Stale expected_hash must return 409 Conflict
	r2 := putMemory("# Stale Overwrite\n", memData.SHA256)
	r2.Body.Close()
	if r2.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 on stale expected_hash, got %d", r2.StatusCode)
	}

	// Over soft budget (24 KB) returns warning
	big := strings.Repeat("a", MemorySoftWarnBytes+100)
	r3 := putMemory(big, "")
	var r3Body map[string]any
	_ = json.NewDecoder(r3.Body).Decode(&r3Body)
	r3.Body.Close()
	if r3.StatusCode != http.StatusOK || r3Body["warning"] == nil {
		t.Fatalf("expected 200 with soft warning, got %d: %+v", r3.StatusCode, r3Body)
	}

	// List files: AGENTS.md is readOnly=true, notes.md is readOnly=false, symlink escape.txt is omitted
	listResp, err := http.Get(uiSrv.URL() + "/api/spaces/" + sp.SpaceID + "/files")
	if err != nil {
		t.Fatal(err)
	}
	var listData struct {
		Files []SpaceFileMeta `json:"files"`
	}
	_ = json.NewDecoder(listResp.Body).Decode(&listData)
	listResp.Body.Close()
	if len(listData.Files) != 2 || listData.Files[0].Name != "AGENTS.md" || !listData.Files[0].ReadOnly || listData.Files[1].Name != "notes.md" || listData.Files[1].ReadOnly {
		t.Fatalf("unexpected files list: %+v", listData.Files)
	}

	// Read AGENTS.md succeeds and marks readOnly=true
	agResp, err := http.Get(uiSrv.URL() + "/api/spaces/" + sp.SpaceID + "/file?name=AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	var agData map[string]any
	_ = json.NewDecoder(agResp.Body).Decode(&agData)
	agResp.Body.Close()
	if agResp.StatusCode != http.StatusOK || agData["readOnly"] != true {
		t.Fatalf("AGENTS.md read failed: %d %+v", agResp.StatusCode, agData)
	}

	// Symlink and traversal reads must be rejected
	for _, bad := range []string{"escape.txt", "../MEMORY.md", "../../etc/passwd"} {
		badResp, err := http.Get(uiSrv.URL() + "/api/spaces/" + sp.SpaceID + "/file?name=" + bad)
		if err != nil {
			t.Fatal(err)
		}
		badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Errorf("file name=%q: got %d, want 400", bad, badResp.StatusCode)
		}
	}
}

func TestUIWorkerDetailDiffAndActions(t *testing.T) {
	d, uiSrv, cleanup := newTestUIDaemon(t)
	defer cleanup()

	initUITestGitRepo(t, filepath.Join(d.cfg.ReposDir, "demo"))
	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "irvc-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.spaces.WriteSpaceFile(sp.SpaceID, "spec.md", "spec body"); err != nil {
		t.Fatal(err)
	}
	// Record an inbox item and a guardrail block for activity verification
	_, _, _ = d.store.EnqueueIRVCMessage(sp.SpaceID, QueueEvent{
		Kind: "mention", ChannelID: 54, ChannelType: "text", ChannelName: "irvc-dev",
		MessageID: 418, Author: "sean", Body: "fix the bug", CreatedAt: time.Now().Unix(),
	})
	d.recordGuardrailBlock(sp.SpaceID, 418, "blocked in shared channel: message contains local path")

	// Start a worker (runCtx is nil so worker actor won't spawn an external ACP process)
	wk, err := d.runtime.StartWorker(sp.SpaceID, nil, "Fix demo bug", "Please fix main.go", "demo", []string{"spec.md"})
	if err != nil {
		t.Fatalf("StartWorker: %v", err)
	}

	// Modify tracked file and add an untracked file in the worker's worktree
	if err := os.WriteFile(filepath.Join(wk.WorktreePath, "main.go"), []byte("package main\n\nfunc main() {\n\tprintln(\"fixed\")\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wk.WorktreePath, "helper.go"), []byte("package main\n\nfunc helper() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// GET worker detail: verify transcript, unified diff, and .space-inputs (excluded from diff!)
	detResp, err := http.Get(uiSrv.URL() + "/api/workers/" + wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	var det struct {
		Worker   uiWorkerSummary `json:"worker"`
		Messages []WorkerMessage `json:"messages"`
		Diff     string          `json:"diff"`
		Inputs   []string        `json:"inputs"`
	}
	_ = json.NewDecoder(detResp.Body).Decode(&det)
	detResp.Body.Close()
	if detResp.StatusCode != http.StatusOK {
		t.Fatalf("worker detail status: %d", detResp.StatusCode)
	}
	if len(det.Messages) != 1 || det.Messages[0].Body != "Please fix main.go" {
		t.Fatalf("unexpected transcript: %+v", det.Messages)
	}
	if !strings.Contains(det.Diff, "println(\"fixed\")") || !strings.Contains(det.Diff, "helper.go") {
		t.Fatalf("expected diff to contain main.go and helper.go changes, got:\n%s", det.Diff)
	}
	if strings.Contains(det.Diff, ".space-inputs") {
		t.Fatalf("diff must exclude .space-inputs, got:\n%s", det.Diff)
	}
	if len(det.Inputs) != 1 || det.Inputs[0] != "spec.md" {
		t.Fatalf("unexpected .space-inputs: %+v", det.Inputs)
	}
	if det.Worker.ChangedFilesCount != 2 || det.Worker.AddCount < 4 {
		t.Fatalf("unexpected diff counts: %+v", det.Worker)
	}

	postUI := func(path string, body any) *http.Response {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, uiSrv.URL()+path, bytes.NewReader(raw))
		req.Header.Set("Origin", uiSrv.URL())
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Simulate worker asking a question
	claimed, err := d.store.ClaimNextTurn(TargetWorker, wk.ID)
	if err != nil || len(claimed) == 0 {
		t.Fatalf("claim worker turn: %v (%d)", err, len(claimed))
	}
	pq := &PendingQuestion{ID: "q-test1", Question: "Use flag A or B?", Choices: []string{"A", "B"}, CreatedAt: time.Now().Unix()}
	if _, _, err := d.store.CompleteWorkerTurn(wk.ID, []int64{claimed[0].ID}, WorkerStateWaitingAnswer, "", "Question", "", pq); err != nil {
		t.Fatal(err)
	}

	// POST /send must be rejected while waiting_answer
	sendWhileAsking := postUI("/api/workers/"+wk.ID+"/send", map[string]string{"message": "hello"})
	sendWhileAsking.Body.Close()
	if sendWhileAsking.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 sending while waiting_answer, got %d", sendWhileAsking.StatusCode)
	}

	// POST /answer answers question and re-enrolls worker as running
	ansResp := postUI("/api/workers/"+wk.ID+"/answer", map[string]string{"question_id": "q-test1", "answer": "Use A"})
	ansResp.Body.Close()
	if ansResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 answering question, got %d", ansResp.StatusCode)
	}
	afterAns, _ := d.store.GetWorker(wk.ID)
	if afterAns.State != WorkerStateRunning || afterAns.PendingQuestion != nil {
		t.Fatalf("expected worker running with cleared question, got %+v", afterAns)
	}

	// POST /api/spaces/{id}/stop-all stops running workers in the Space
	stopAllResp := postUI("/api/spaces/"+sp.SpaceID+"/stop-all", map[string]any{})
	var stopAllData struct {
		Stopped []string `json:"stopped"`
	}
	_ = json.NewDecoder(stopAllResp.Body).Decode(&stopAllData)
	stopAllResp.Body.Close()
	if stopAllResp.StatusCode != http.StatusOK || len(stopAllData.Stopped) != 1 || stopAllData.Stopped[0] != wk.ID {
		t.Fatalf("unexpected stop-all result: %d %+v", stopAllResp.StatusCode, stopAllData)
	}
	afterStop, _ := d.store.GetWorker(wk.ID)
	if afterStop.State != WorkerStateStopped {
		t.Fatalf("expected worker stopped, got %s", afterStop.State)
	}

	// POST /send works on stopped worker, then POST /stop stops it, then POST /archive cleans worktree
	sendResp := postUI("/api/workers/"+wk.ID+"/send", map[string]string{"message": "one more check"})
	sendResp.Body.Close()
	if sendResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on send, got %d", sendResp.StatusCode)
	}
	stopResp := postUI("/api/workers/"+wk.ID+"/stop", map[string]any{})
	stopResp.Body.Close()
	if stopResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on stop, got %d", stopResp.StatusCode)
	}
	archResp := postUI("/api/workers/"+wk.ID+"/archive", map[string]any{})
	archResp.Body.Close()
	if archResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on archive, got %d", archResp.StatusCode)
	}
	afterArch, _ := d.store.GetWorker(wk.ID)
	if afterArch.State != WorkerStateArchived {
		t.Fatalf("expected worker archived, got %s", afterArch.State)
	}

	// Verify Activity endpoint includes both inbox and guardrail items
	actResp, err := http.Get(uiSrv.URL() + "/api/spaces/" + sp.SpaceID + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	var actData struct {
		Items []uiActivityItem `json:"items"`
	}
	_ = json.NewDecoder(actResp.Body).Decode(&actData)
	actResp.Body.Close()
	if actResp.StatusCode != http.StatusOK {
		t.Fatalf("activity status: %d", actResp.StatusCode)
	}
	hasGuardrail := false
	hasInbox := false
	for _, it := range actData.Items {
		if it.Kind == "guardrail" && it.Status == "blocked" {
			hasGuardrail = true
		}
		if it.Kind == "irvc_message" {
			hasInbox = true
		}
	}
	if !hasGuardrail || !hasInbox {
		t.Fatalf("expected both guardrail and irvc_message in activity, got %+v", actData.Items)
	}
}

func TestUISecretNonLeakage(t *testing.T) {
	d, uiSrv, cleanup := newTestUIDaemon(t)
	defer cleanup()

	mcpTok := d.issueMCPToken(MCPRoleWorker, "ch-54", "w-sec")
	irvcTok := d.cfg.Token

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "irvc-dev"})
	if err != nil {
		t.Fatal(err)
	}
	d.setConnected(false, "upstream failed with "+irvcTok+" and "+mcpTok, nil)
	d.recordGuardrailBlock(sp.SpaceID, 10, "leaked "+irvcTok+" and "+mcpTok)

	// /api/snapshot must scrub both tokens
	snapResp, err := http.Get(uiSrv.URL() + "/api/snapshot")
	if err != nil {
		t.Fatal(err)
	}
	snapBody, _ := io.ReadAll(snapResp.Body)
	snapResp.Body.Close()
	if strings.Contains(string(snapBody), irvcTok) || strings.Contains(string(snapBody), mcpTok) {
		t.Fatalf("snapshot leaked secret token: %s", snapBody)
	}

	// /api/spaces/*/activity must scrub both tokens
	actResp, err := http.Get(uiSrv.URL() + "/api/spaces/" + sp.SpaceID + "/activity")
	if err != nil {
		t.Fatal(err)
	}
	actBody, _ := io.ReadAll(actResp.Body)
	actResp.Body.Close()
	if strings.Contains(string(actBody), irvcTok) || strings.Contains(string(actBody), mcpTok) {
		t.Fatalf("activity leaked secret token: %s", actBody)
	}

	// Error responses must also scrub tokens
	errResp, err := http.Get(uiSrv.URL() + "/api/workers/" + mcpTok)
	if err != nil {
		t.Fatal(err)
	}
	errBody, _ := io.ReadAll(errResp.Body)
	errResp.Body.Close()
	if strings.Contains(string(errBody), mcpTok) {
		t.Fatalf("error response leaked MCP token: %s", errBody)
	}
}

func TestUIStopAllStopsWaitingAnswerAndReconcilesWait(t *testing.T) {
	d, uiSrv, cleanup := newTestUIDaemon(t)
	defer cleanup()

	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 55, Type: "text", Name: "ops"})
	if err != nil {
		t.Fatal(err)
	}
	wk, err := d.runtime.StartWorker(sp.SpaceID, nil, "Ask worker", "do work", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := d.store.ClaimNextTurn(TargetWorker, wk.ID)
	if err != nil || len(claimed) == 0 {
		t.Fatalf("claim turn: %v", err)
	}
	pq := &PendingQuestion{ID: "q-stopall", Question: "Proceed?", CreatedAt: time.Now().Unix()}
	if _, _, err := d.store.CompleteWorkerTurn(wk.ID, []int64{claimed[0].ID}, WorkerStateWaitingAnswer, "", "Asked", "", pq); err != nil {
		t.Fatal(err)
	}

	req, _ := http.NewRequest(http.MethodPost, uiSrv.URL()+"/api/spaces/"+sp.SpaceID+"/stop-all", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Origin", uiSrv.URL())
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Stopped []string `json:"stopped"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(out.Stopped) != 1 || out.Stopped[0] != wk.ID {
		t.Fatalf("expected stop-all to stop waiting_answer worker, got %d %+v", resp.StatusCode, out)
	}
	after, err := d.store.GetWorker(wk.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != WorkerStateStopped || after.PendingQuestion != nil {
		t.Fatalf("expected worker stopped with cleared question, got %+v", after)
	}
}

func TestWorktreeDiffEdgeCases(t *testing.T) {
	// 1. Missing/cleaned directory returns zeros safely
	if a, d, f := WorktreeDiffSummary(filepath.Join(t.TempDir(), "missing")); a != 0 || d != 0 || f != 0 {
		t.Fatalf("expected zeros for missing dir, got %d %d %d", a, d, f)
	}

	// 2. Unborn/empty git repo with staged + untracked files (including space in name)
	unborn := filepath.Join(t.TempDir(), "unborn")
	if err := os.MkdirAll(unborn, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(unborn, "init"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unborn, "staged.txt"), []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runGit(unborn, "add", "staged.txt"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unborn, "file with space.txt"), []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffText, _, addC, delC, changedFiles := WorktreeUnifiedDiff(unborn, 64*1024)
	if changedFiles != 2 || addC != 3 || delC != 0 {
		t.Fatalf("unborn repo summary mismatch: add=%d del=%d files=%d\ndiff:\n%s", addC, delC, changedFiles, diffText)
	}
	if !strings.Contains(diffText, "staged.txt") || !strings.Contains(diffText, "file with space.txt") {
		t.Fatalf("unborn repo diff missing files:\n%s", diffText)
	}

	// 3. Flag-like internBase config value must never be passed as a git flag
	repo := filepath.Join(t.TempDir(), "repo")
	initUITestGitRepo(t, repo)
	brOut, err := runGit(repo, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	br := strings.TrimSpace(brOut)
	pwnPath := filepath.Join(t.TempDir(), "should-not-exist")
	if _, err := runGit(repo, "config", "branch."+br+".internBase", "--output="+pwnPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "main.go"), []byte("package main\n\nfunc main() { println(1) }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	diffText, _, addC, _, changedFiles = WorktreeUnifiedDiff(repo, 64*1024)
	if _, statErr := os.Stat(pwnPath); !os.IsNotExist(statErr) {
		t.Fatalf("flag injection created output file %s", pwnPath)
	}
	if changedFiles != 1 || addC < 1 || !strings.Contains(diffText, "println(1)") {
		t.Fatalf("expected normal diff fallback after ignoring unsafe internBase, got files=%d add=%d\n%s", changedFiles, addC, diffText)
	}
}

func TestMemoryConcurrentWriteRace(t *testing.T) {
	tmp := t.TempDir()
	sm := newSpaceManager(filepath.Join(tmp, "state"), filepath.Join(tmp, "repos"))
	spaceID := "ch-race"

	var wg sync.WaitGroup
	// Concurrent coordinator WriteMemory (append + replace) and UI WriteMemoryChecked + ReadMemoryFull
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				_, _, err := sm.WriteMemory(spaceID, "coordinator line\n", "append")
				if err != nil {
					t.Errorf("WriteMemory(%d,%d): %v", id, j, err)
					return
				}
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				_, hash, _, _, _, err := sm.ReadMemoryFull(spaceID)
				if err != nil {
					t.Errorf("ReadMemoryFull(%d,%d): %v", id, j, err)
					return
				}
				_, _, _, _, werr := sm.WriteMemoryChecked(spaceID, "# UI snapshot\n", hash)
				if werr != nil && !strings.Contains(werr.Error(), "modified since last read") {
					t.Errorf("WriteMemoryChecked(%d,%d) unexpected error: %v", id, j, werr)
					return
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestActiveProcsNonBlockingWhenProcLocked(t *testing.T) {
	d, _, cleanup := newTestUIDaemon(t)
	defer cleanup()

	p := newACPAgentProc(MCPRoleCoordinator, "space:ch-1", "ch-1", "", t.TempDir(), t.TempDir(), "", "", "", d.cfg, d.logger)
	d.runtime.mu.Lock()
	d.runtime.spaceProcs["ch-1"] = p
	d.runtime.mu.Unlock()

	// Hold p.mu to simulate a slow AcquireSession / CloseIdle RPC
	p.mu.Lock()
	defer p.mu.Unlock()

	done := make(chan []DaemonProcInfo, 1)
	go func() {
		done <- d.runtime.ActiveProcs()
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("ActiveProcs blocked while an acpAgentProc mutex was held")
	}
}
