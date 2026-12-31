package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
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
		localPaths: localPrivatePaths(reposDir),
		channels:   map[int64]IrvcChannel{},
	}
	d.runtime = newRuntime(d, st, sm, hm, "")

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", d.handleStatus)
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

func TestDaemonHTTPRoleIsolationAndConcurrencyCap(t *testing.T) {
	d, mux, _ := newTestDaemonHTTP(t)
	sp, err := d.runtime.EnsureSpace(IrvcChannel{ID: 54, Type: "text", Name: "alpha-dev"})
	if err != nil {
		t.Fatal(err)
	}

	coordHdr := map[string]string{
		roleHeader:  string(MCPRoleCoordinator),
		spaceHeader: sp.SpaceID,
	}
	workerHdr := map[string]string{
		roleHeader:   string(MCPRoleWorker),
		spaceHeader:  sp.SpaceID,
		workerHeader: "w-test",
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

	// Worker can read space_context and space_file_read, but is forbidden from writing memory/files or starting workers.
	if rec := doReq(t, mux, "GET", "/space/context", workerHdr, nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Prefers Go.") {
		t.Fatalf("worker space_context failed: %d %s", rec.Code, rec.Body.String())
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

	// Coordinator cannot call worker_ask.
	if rec := doReq(t, mux, "POST", "/worker/ask", coordHdr, map[string]any{"question": "hi"}); rec.Code != http.StatusForbidden {
		t.Fatalf("coordinator worker_ask expected 403, got %d", rec.Code)
	}

	// Start 2 workers (hits MaxConcurrentWorkers=2), 3rd must be rejected.
	r1 := doReq(t, mux, "POST", "/worker/start", coordHdr, map[string]any{
		"title": "repo-task", "prompt": "check demo", "project": "demo", "files": []string{"spec.md"},
	})
	if r1.Code != 200 {
		t.Fatalf("worker 1 start failed: %d %s", r1.Code, r1.Body.String())
	}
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

	// Status reports spaces and workers accurately.
	stRec := doReq(t, mux, "GET", "/status", nil, nil)
	if stRec.Code != 200 {
		t.Fatalf("status failed: %d", stRec.Code)
	}
	var st DaemonStatus
	if err := json.Unmarshal(stRec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Spaces != 1 || st.Workers != 2 || st.ActiveWorkers != 2 {
		t.Fatalf("unexpected status: %+v", st)
	}
}
