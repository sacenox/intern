package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html web/assets/*
var uiAssetsFS embed.FS

const (
	uiSSEKeepaliveInterval = 25 * time.Second
	uiMaxDiffBytes         = 256 * 1024
)

type uiEvent struct {
	Seq    int64  `json:"seq"`
	Reason string `json:"reason,omitempty"`
	TS     int64  `json:"ts"`
}

// uiEventHub coalesces rapid state change notifications into debounced SSE broadcasts.
type uiEventHub struct {
	debounce time.Duration

	mu       sync.Mutex
	closed   bool
	seq      int64
	subs     map[chan uiEvent]struct{}
	timer    *time.Timer
	lastWhy  string
	doneOnce sync.Once
	done     chan struct{}
}

func newUIEventHub(debounce time.Duration) *uiEventHub {
	if debounce <= 0 {
		debounce = 250 * time.Millisecond
	}
	return &uiEventHub{
		debounce: debounce,
		subs:     map[chan uiEvent]struct{}{},
		done:     make(chan struct{}),
	}
}

func (h *uiEventHub) Notify(reason string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	if reason != "" {
		h.lastWhy = reason
	}
	if h.timer != nil {
		return
	}
	h.timer = time.AfterFunc(h.debounce, h.flush)
}

func (h *uiEventHub) flush() {
	h.mu.Lock()
	if h.closed {
		h.timer = nil
		h.mu.Unlock()
		return
	}
	h.timer = nil
	h.seq++
	ev := uiEvent{
		Seq:    h.seq,
		Reason: h.lastWhy,
		TS:     time.Now().UnixMilli(),
	}
	h.lastWhy = ""
	targets := make([]chan uiEvent, 0, len(h.subs))
	for ch := range h.subs {
		targets = append(targets, ch)
	}
	h.mu.Unlock()

	for _, ch := range targets {
		select {
		case ch <- ev:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func (h *uiEventHub) Subscribe() (chan uiEvent, func()) {
	ch := make(chan uiEvent, 1)
	h.mu.Lock()
	if !h.closed {
		h.subs[ch] = struct{}{}
	}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *uiEventHub) Done() <-chan struct{} {
	return h.done
}

func (h *uiEventHub) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.closed = true
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	h.subs = map[chan uiEvent]struct{}{}
	h.mu.Unlock()
	h.doneOnce.Do(func() {
		close(h.done)
	})
}

type uiServer struct {
	daemon    *Daemon
	srv       *http.Server
	url       string
	boundPort string
}

func startUIServer(d *Daemon, addr string) (*uiServer, net.Listener, error) {
	if err := validateLoopbackAddr(addr); err != nil {
		return nil, nil, fmt.Errorf("invalid ui_addr %q: %w", addr, err)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("listen web UI %s: %w", addr, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP == nil || !tcpAddr.IP.IsLoopback() {
		_ = ln.Close()
		return nil, nil, fmt.Errorf("listen web UI %s resolved to non-loopback address %s", addr, ln.Addr().String())
	}
	actualAddr := ln.Addr().String()
	_, boundPort, _ := net.SplitHostPort(actualAddr)
	u := &uiServer{
		daemon:    d,
		url:       "http://" + actualAddr,
		boundPort: boundPort,
	}
	u.srv = &http.Server{
		Handler:           u.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return u, ln, nil
}

func (u *uiServer) URL() string {
	if u == nil {
		return ""
	}
	return u.url
}

func (u *uiServer) Serve(ln net.Listener) error {
	return u.srv.Serve(ln)
}

func (u *uiServer) Shutdown(ctx context.Context) error {
	if u == nil || u.srv == nil {
		return nil
	}
	return u.srv.Shutdown(ctx)
}

func (u *uiServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", u.handleIndex)
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /assets/{path...}", u.handleAsset)
	mux.HandleFunc("GET /api/snapshot", u.handleSnapshot)
	mux.HandleFunc("GET /api/events", u.handleEvents)

	mux.HandleFunc("GET /api/spaces/{spaceId}/memory", u.handleSpaceMemoryGet)
	mux.HandleFunc("PUT /api/spaces/{spaceId}/memory", u.handleSpaceMemoryPut)
	mux.HandleFunc("GET /api/spaces/{spaceId}/files", u.handleSpaceFilesList)
	mux.HandleFunc("GET /api/spaces/{spaceId}/file", u.handleSpaceFileGet)
	mux.HandleFunc("GET /api/spaces/{spaceId}/activity", u.handleSpaceActivity)
	mux.HandleFunc("POST /api/spaces/{spaceId}/stop-all", u.handleSpaceStopAll)

	mux.HandleFunc("GET /api/workers/{workerId}", u.handleWorkerDetail)
	mux.HandleFunc("POST /api/workers/{workerId}/stop", u.handleWorkerStop)
	mux.HandleFunc("POST /api/workers/{workerId}/archive", u.handleWorkerArchive)
	mux.HandleFunc("POST /api/workers/{workerId}/answer", u.handleWorkerAnswer)
	mux.HandleFunc("POST /api/workers/{workerId}/send", u.handleWorkerSend)

	return u.withSecurity(mux)
}

func (u *uiServer) writeErr(w http.ResponseWriter, status int, err error) {
	msg := ""
	if err != nil {
		msg = u.daemon.redactSecrets(err.Error())
	}
	writeJSON(w, status, map[string]any{"error": msg})
}

func (u *uiServer) withSecurity(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")

		reqHost, reqPort, ok := parseAllowedLoopbackHost(r.Host)
		if !ok {
			u.writeErr(w, http.StatusForbidden, errors.New("forbidden: Host header must be loopback (127.0.0.1, localhost, or [::1])"))
			return
		}
		if u.boundPort != "" {
			effectiveReqPort := reqPort
			if effectiveReqPort == "" {
				effectiveReqPort = "80"
			}
			if effectiveReqPort != u.boundPort {
				u.writeErr(w, http.StatusForbidden, errors.New("forbidden: Host port does not match bound UI port"))
				return
			}
		}

		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch:
			if !isAllowedSameOrigin(r, reqHost, reqPort, u.boundPort) {
				u.writeErr(w, http.StatusForbidden, errors.New("forbidden: same-origin Origin or Sec-Fetch-Site header required"))
				return
			}
		default:
			if strings.HasPrefix(r.URL.Path, "/api/") && !isAllowedAPIFetchSite(r) {
				u.writeErr(w, http.StatusForbidden, errors.New("forbidden: cross-origin API request rejected"))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// parseAllowedLoopbackHost accepts strictly 127.0.0.1[:port], localhost[:port], or [::1][:port]
// with no surrounding whitespace and a strict decimal TCP port (1..65535) if specified.
func parseAllowedLoopbackHost(rawHost string) (host string, port string, ok bool) {
	if rawHost == "" || rawHost != strings.TrimSpace(rawHost) {
		return "", "", false
	}
	h := rawHost
	if strings.HasPrefix(h, "[") {
		if strings.HasSuffix(h, "]") {
			inner := h[1 : len(h)-1]
			if inner == "::1" {
				return "::1", "", true
			}
			return "", "", false
		}
		hp, p, err := net.SplitHostPort(h)
		if err != nil || hp != "::1" || !isStrictTCPPort(p, false) {
			return "", "", false
		}
		return "::1", p, true
	}
	if strings.Contains(h, ":") {
		hp, p, err := net.SplitHostPort(h)
		if err != nil || !isStrictTCPPort(p, false) {
			return "", "", false
		}
		if hp == "127.0.0.1" || strings.EqualFold(hp, "localhost") {
			return strings.ToLower(hp), p, true
		}
		return "", "", false
	}
	if h == "127.0.0.1" || strings.EqualFold(h, "localhost") {
		return strings.ToLower(h), "", true
	}
	return "", "", false
}

func isAllowedAPIFetchSite(r *http.Request) bool {
	vals := r.Header.Values("Sec-Fetch-Site")
	if len(vals) == 0 {
		return true
	}
	if len(vals) > 1 {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(vals[0]))
	return v == "" || v == "same-origin" || v == "none"
}

func isAllowedSameOrigin(r *http.Request, reqHost, reqPort, boundPort string) bool {
	sfsVals := r.Header.Values("Sec-Fetch-Site")
	if len(sfsVals) > 1 {
		return false
	}
	secFetchSite := ""
	if len(sfsVals) == 1 {
		secFetchSite = strings.ToLower(strings.TrimSpace(sfsVals[0]))
		if secFetchSite != "" && secFetchSite != "same-origin" {
			return false
		}
	}

	origVals := r.Header.Values("Origin")
	if len(origVals) > 1 {
		return false
	}
	if len(origVals) == 1 && strings.TrimSpace(origVals[0]) != "" {
		origin := strings.TrimSpace(origVals[0])
		u, err := url.Parse(origin)
		if err != nil || u.Opaque != "" || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
		oHost, oPort, ok := parseAllowedLoopbackHost(u.Host)
		if !ok || oHost != reqHost {
			return false
		}
		expectedPort := boundPort
		if expectedPort == "" {
			expectedPort = reqPort
			if expectedPort == "" {
				expectedPort = "80"
			}
		}
		if oPort == "" {
			oPort = "80"
		}
		if oPort != expectedPort {
			return false
		}
		return true
	}
	return secFetchSite == "same-origin"
}

// --- Static Asset Handlers ---

func (u *uiServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(uiAssetsFS, "web/index.html")
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; font-src 'self'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (u *uiServer) handleAsset(w http.ResponseWriter, r *http.Request) {
	rel := path.Clean("/" + r.PathValue("path"))
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || rel == "." || strings.Contains(rel, "..") {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(uiAssetsFS, "web/assets/"+rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ext := strings.ToLower(path.Ext(rel))
	ct := mime.TypeByExtension(ext)
	switch ext {
	case ".woff2":
		ct = "font/woff2"
	case ".css":
		ct = "text/css; charset=utf-8"
	case ".js":
		ct = "text/javascript; charset=utf-8"
	case ".txt":
		ct = "text/plain; charset=utf-8"
	}
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=86400")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// --- Snapshot & SSE ---

type uiDaemonSnapshot struct {
	Connected            bool             `json:"connected"`
	IrvcURL              string           `json:"irvcUrl"`
	BotUser              string           `json:"botUser"`
	BotID                int64            `json:"botId"`
	Hostname             string           `json:"hostname"`
	ACPCommand           []string         `json:"acpCommand"`
	ACPModel             string           `json:"acpModel"`
	ACPThoughtLevel      string           `json:"acpThoughtLevel"`
	ACPMode              string           `json:"acpMode"`
	MaxConcurrentWorkers int              `json:"maxConcurrentWorkers"`
	SessionIdleTTLSec    int              `json:"sessionIdleTtlSec"`
	Repos                []string         `json:"repos"`
	DBSizeBytes          int64            `json:"dbSizeBytes"`
	UIURL                string           `json:"uiUrl,omitempty"`
	LastError            string           `json:"lastError,omitempty"`
	Procs                []DaemonProcInfo `json:"procs"`
}

type uiSpaceWait struct {
	Thread  string   `json:"thread"`
	Workers []string `json:"workers"`
}

type uiSpaceSummary struct {
	SpaceID             string       `json:"spaceId"`
	ChannelID           int64        `json:"channelId"`
	Name                string       `json:"name"`
	IsDM                bool         `json:"isDM"`
	Scope               string       `json:"scope"`
	InputsRev           int64        `json:"inputsRev"`
	MemorySizeBytes     int64        `json:"memorySizeBytes"`
	MemorySoftCap       int64        `json:"memorySoftCap"`
	MemoryHardCap       int64        `json:"memoryHardCap"`
	MemoryUpdatedAt     int64        `json:"memoryUpdatedAt"`
	ActiveWait          *uiSpaceWait `json:"activeWait,omitempty"`
	OpenWorkerCount     int          `json:"openWorkerCount"`
	ArchivedWorkerCount int          `json:"archivedWorkerCount"`
	FileCount           int          `json:"fileCount"`
}

type uiWorkerSummary struct {
	ID                 string           `json:"id"`
	SpaceID            string           `json:"spaceId"`
	Title              string           `json:"title"`
	Project            string           `json:"project"`
	Branch             string           `json:"branch"`
	WorktreePath       string           `json:"worktreePath"`
	State              WorkerState      `json:"state"`
	OriginChannelID    int64            `json:"originChannelId,omitempty"`
	OriginThreadRootID int64            `json:"originThreadRootId,omitempty"`
	OriginMessageID    int64            `json:"originMessageId,omitempty"`
	CreatedAt          int64            `json:"createdAt"`
	UpdatedAt          int64            `json:"updatedAt"`
	ArchivedAt         int64            `json:"archivedAt,omitempty"`
	PendingQuestion    *PendingQuestion `json:"pendingQuestion,omitempty"`
	LastSummary        string           `json:"lastSummary,omitempty"`
	LastError          string           `json:"lastError,omitempty"`
	AddCount           int              `json:"addCount"`
	DelCount           int              `json:"delCount"`
	ChangedFilesCount  int              `json:"changedFilesCount"`
}

type uiSnapshotResponse struct {
	Daemon  uiDaemonSnapshot  `json:"daemon"`
	Spaces  []uiSpaceSummary  `json:"spaces"`
	Workers []uiWorkerSummary `json:"workers"`
	Now     int64             `json:"now"`
}

func (u *uiServer) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	d := u.daemon
	d.mu.RLock()
	connected := d.connected
	self := d.self
	lastErr := d.lastError
	d.mu.RUnlock()

	repos := DiscoverRepos(d.cfg.ReposDir)
	if repos == nil {
		repos = []string{}
	}
	procs := []DaemonProcInfo{}
	if d.runtime != nil {
		procs = d.runtime.ActiveProcs()
	}
	var dbSize int64
	if d.store != nil {
		dbSize = d.store.DBSizeBytes()
	}

	daemonSnap := uiDaemonSnapshot{
		Connected:            connected,
		IrvcURL:              d.cfg.IrvcURL,
		BotUser:              self.Username,
		BotID:                self.ID,
		Hostname:             d.hostname,
		ACPCommand:           d.cfg.ACPCommand,
		ACPModel:             d.cfg.ACPModel,
		ACPThoughtLevel:      d.cfg.ACPThoughtLevel,
		ACPMode:              d.cfg.ACPMode,
		MaxConcurrentWorkers: d.cfg.MaxConcurrentWorkers,
		SessionIdleTTLSec:    d.cfg.SessionIdleTTLSec,
		Repos:                repos,
		DBSizeBytes:          dbSize,
		UIURL:                u.URL(),
		LastError:            d.redactSecrets(lastErr),
		Procs:                procs,
	}

	spacesRecs, err := d.store.ListSpaces()
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	workerRecs, err := d.store.ListAllWorkers(true)
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	waitsMap, err := d.store.ListAllWaits()
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}

	openCountBySpace := map[string]int{}
	archivedCountBySpace := map[string]int{}
	workerByID := map[string]WorkerRecord{}
	workersOut := make([]uiWorkerSummary, 0, len(workerRecs))

	for _, wk := range workerRecs {
		workerByID[wk.ID] = wk
		if wk.State == WorkerStateArchived {
			archivedCountBySpace[wk.SpaceID]++
		} else {
			openCountBySpace[wk.SpaceID]++
		}
		var addC, delC, filesC int
		if wk.State != WorkerStateArchived && wk.Project != "" && wk.WorktreePath != "" {
			addC, delC, filesC = WorktreeDiffSummary(wk.WorktreePath)
		}
		workersOut = append(workersOut, uiWorkerSummary{
			ID:                 wk.ID,
			SpaceID:            wk.SpaceID,
			Title:              wk.Title,
			Project:            wk.Project,
			Branch:             wk.Branch,
			WorktreePath:       wk.WorktreePath,
			State:              wk.State,
			OriginChannelID:    wk.OriginChannelID,
			OriginThreadRootID: wk.OriginThreadRootID,
			OriginMessageID:    wk.OriginMessageID,
			CreatedAt:          wk.CreatedAt,
			UpdatedAt:          wk.UpdatedAt,
			ArchivedAt:         wk.ArchivedAt,
			PendingQuestion:    wk.PendingQuestion,
			LastSummary:        d.redactSecrets(wk.LastSummary),
			LastError:          d.redactSecrets(wk.LastError),
			AddCount:           addC,
			DelCount:           delC,
			ChangedFilesCount:  filesC,
		})
	}

	spacesOut := make([]uiSpaceSummary, 0, len(spacesRecs))
	for _, sp := range spacesRecs {
		memSize, memUpdated, _ := d.spaces.MemoryStat(sp.SpaceID)
		fileMetas, _ := d.spaces.ListSpaceFilesMeta(sp.SpaceID)
		var activeWait *uiSpaceWait
		if ws, ok := waitsMap[sp.SpaceID]; ok && len(ws.WaitingWorkers) > 0 {
			threadLabel := formatWaitThreadLabel(sp, ws.WaitingWorkers, workerByID)
			activeWait = &uiSpaceWait{
				Thread:  threadLabel,
				Workers: ws.WaitingWorkers,
			}
		}
		spacesOut = append(spacesOut, uiSpaceSummary{
			SpaceID:             sp.SpaceID,
			ChannelID:           sp.ChannelID,
			Name:                formatSpaceDisplayName(sp),
			IsDM:                sp.IsDM,
			Scope:               sp.Scope,
			InputsRev:           sp.InputsRev,
			MemorySizeBytes:     memSize,
			MemorySoftCap:       MemorySoftWarnBytes,
			MemoryHardCap:       MemoryHardCapBytes,
			MemoryUpdatedAt:     memUpdated,
			ActiveWait:          activeWait,
			OpenWorkerCount:     openCountBySpace[sp.SpaceID],
			ArchivedWorkerCount: archivedCountBySpace[sp.SpaceID],
			FileCount:           len(fileMetas),
		})
	}

	writeJSON(w, http.StatusOK, uiSnapshotResponse{
		Daemon:  daemonSnap,
		Spaces:  spacesOut,
		Workers: workersOut,
		Now:     time.Now().Unix(),
	})
}

func formatWaitThreadLabel(sp SpaceRecord, workerIDs []string, byID map[string]WorkerRecord) string {
	for _, wid := range workerIDs {
		if wk, ok := byID[wid]; ok && wk.OriginThreadRootID > 0 {
			return fmt.Sprintf("#%d", wk.OriginThreadRootID)
		}
	}
	if sp.IsDM {
		return "DM"
	}
	return formatSpaceDisplayName(sp)
}

func (u *uiServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		u.writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if _, err := io.WriteString(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	hub := u.daemon.uiHub
	if hub == nil {
		<-r.Context().Done()
		return
	}
	subCh, unsub := hub.Subscribe()
	defer unsub()

	keepalive := time.NewTicker(uiSSEKeepaliveInterval)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-hub.Done():
			return
		case ev := <-subCh:
			raw, _ := json.Marshal(ev)
			if _, err := fmt.Fprintf(w, "event: update\ndata: %s\n\n", raw); err != nil {
				return
			}
			flusher.Flush()
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// --- Space Memory, Files & Activity ---

func (u *uiServer) handleSpaceMemoryGet(w http.ResponseWriter, r *http.Request) {
	spaceID := strings.TrimSpace(r.PathValue("spaceId"))
	if _, err := u.daemon.store.GetSpace(spaceID); err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("space %q not found", spaceID))
		return
	}
	content, hash, sizeBytes, updatedAt, warn, err := u.daemon.spaces.ReadMemoryFull(spaceID)
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	resp := map[string]any{
		"spaceId":   spaceID,
		"content":   content,
		"sha256":    hash,
		"bytes":     sizeBytes,
		"softCap":   MemorySoftWarnBytes,
		"hardCap":   MemoryHardCapBytes,
		"updatedAt": updatedAt,
	}
	if warn != "" {
		resp["warning"] = warn
	}
	writeJSON(w, http.StatusOK, resp)
}

func (u *uiServer) handleSpaceMemoryPut(w http.ResponseWriter, r *http.Request) {
	spaceID := strings.TrimSpace(r.PathValue("spaceId"))
	if _, err := u.daemon.store.GetSpace(spaceID); err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("space %q not found", spaceID))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MemoryHardCapBytes+64*1024)
	var req struct {
		Content      string `json:"content"`
		ExpectedHash string `json:"expected_hash,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		u.writeErr(w, http.StatusBadRequest, fmt.Errorf("invalid json: %w", err))
		return
	}
	newHash, totalBytes, updatedAt, warn, err := u.daemon.spaces.WriteMemoryChecked(spaceID, req.Content, req.ExpectedHash)
	if err != nil {
		if errors.Is(err, ErrMemoryConflict) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":       err.Error(),
				"currentHash": newHash,
				"bytes":       totalBytes,
			})
			return
		}
		u.writeErr(w, http.StatusBadRequest, err)
		return
	}
	u.daemon.notifyUI("memory")
	resp := map[string]any{
		"spaceId":   spaceID,
		"sha256":    newHash,
		"bytes":     totalBytes,
		"softCap":   MemorySoftWarnBytes,
		"hardCap":   MemoryHardCapBytes,
		"updatedAt": updatedAt,
	}
	if warn != "" {
		resp["warning"] = warn
	}
	writeJSON(w, http.StatusOK, resp)
}

func (u *uiServer) handleSpaceFilesList(w http.ResponseWriter, r *http.Request) {
	spaceID := strings.TrimSpace(r.PathValue("spaceId"))
	if _, err := u.daemon.store.GetSpace(spaceID); err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("space %q not found", spaceID))
		return
	}
	files, err := u.daemon.spaces.ListSpaceFilesMeta(spaceID)
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if files == nil {
		files = []SpaceFileMeta{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"spaceId": spaceID,
		"files":   files,
	})
}

func (u *uiServer) handleSpaceFileGet(w http.ResponseWriter, r *http.Request) {
	spaceID := strings.TrimSpace(r.PathValue("spaceId"))
	if _, err := u.daemon.store.GetSpace(spaceID); err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("space %q not found", spaceID))
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		u.writeErr(w, http.StatusBadRequest, errors.New("name query parameter is required"))
		return
	}
	if name == "AGENTS.md" {
		content, sizeBytes, updatedAt, err := u.daemon.spaces.ReadAgentsMD(spaceID)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				u.writeErr(w, http.StatusNotFound, errors.New("AGENTS.md not found"))
				return
			}
			u.writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"name":      "AGENTS.md",
			"content":   content,
			"bytes":     sizeBytes,
			"truncated": false,
			"updatedAt": updatedAt,
			"readOnly":  true,
		})
		return
	}
	full, normRel, err := u.daemon.spaces.ResolveSpaceFile(spaceID, name, false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			u.writeErr(w, http.StatusNotFound, err)
			return
		}
		u.writeErr(w, http.StatusBadRequest, err)
		return
	}
	var updatedAt int64
	if st, serr := os.Lstat(full); serr == nil {
		updatedAt = st.ModTime().Unix()
	}
	content, totalBytes, truncated, err := u.daemon.spaces.ReadSpaceFile(spaceID, normRel, 0, SpaceFileHardMax)
	if err != nil {
		u.writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":      normRel,
		"content":   content,
		"bytes":     totalBytes,
		"truncated": truncated,
		"updatedAt": updatedAt,
		"readOnly":  false,
	})
}

type uiActivityItem struct {
	ID        string `json:"id"`
	CreatedAt int64  `json:"createdAt"`
	Kind      string `json:"kind"`
	Detail    string `json:"detail"`
	Thread    string `json:"thread"`
	Status    string `json:"status"`
}

func (u *uiServer) handleSpaceActivity(w http.ResponseWriter, r *http.Request) {
	spaceID := strings.TrimSpace(r.PathValue("spaceId"))
	sp, err := u.daemon.store.GetSpace(spaceID)
	if err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("space %q not found", spaceID))
		return
	}
	inboxItems, err := u.daemon.store.ListSpaceInbox(spaceID, 100)
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	guardrailItems, err := u.daemon.store.ListGuardrailBlocks(spaceID, 100)
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}

	items := make([]uiActivityItem, 0, len(inboxItems)+len(guardrailItems))
	for _, it := range inboxItems {
		act := formatInboxActivity(sp, it)
		act.Detail = u.daemon.redactSecrets(act.Detail)
		items = append(items, act)
	}
	for _, g := range guardrailItems {
		thread := "—"
		if g.ThreadRootID > 0 {
			thread = fmt.Sprintf("#%d", g.ThreadRootID)
		} else if sp.IsDM {
			thread = "DM"
		}
		items = append(items, uiActivityItem{
			ID:        fmt.Sprintf("guardrail-%d", g.ID),
			CreatedAt: g.CreatedAt,
			Kind:      "guardrail",
			Detail:    u.daemon.redactSecrets(CompactSummary(g.Reason, 220)),
			Thread:    thread,
			Status:    "blocked",
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].CreatedAt != items[j].CreatedAt {
			return items[i].CreatedAt > items[j].CreatedAt
		}
		return items[i].ID > items[j].ID
	})
	if len(items) > 100 {
		items = items[:100]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"spaceId": spaceID,
		"items":   items,
	})
}

func formatInboxActivity(sp SpaceRecord, it InboxItem) uiActivityItem {
	detail := string(it.Kind)
	thread := "—"
	if sp.IsDM {
		thread = "DM"
	}
	switch it.Kind {
	case InboxKindIRVCMessage:
		var ev QueueEvent
		if json.Unmarshal([]byte(it.PayloadJSON), &ev) == nil {
			author := ev.Author
			if author == "" {
				author = "user"
			}
			detail = fmt.Sprintf("@%s: %s", author, CompactSummary(ev.Body, 180))
			if ev.ThreadRootID > 0 {
				thread = fmt.Sprintf("#%d", ev.ThreadRootID)
			} else if ev.MessageID > 0 && !sp.IsDM {
				thread = fmt.Sprintf("#%d", ev.MessageID)
			}
		}
	case InboxKindWaitOver:
		var wp WaitOverPayload
		if json.Unmarshal([]byte(it.PayloadJSON), &wp) == nil {
			switch wp.Reason {
			case WaitWakeWorkerQuestion:
				if len(wp.Questions) > 0 && wp.Questions[0].PendingQuestion != nil {
					q := wp.Questions[0]
					detail = fmt.Sprintf("Urgent wake: %s asked %q", q.ID, CompactSummary(q.PendingQuestion.Question, 140))
					if q.OriginThreadRootID > 0 {
						thread = fmt.Sprintf("#%d", q.OriginThreadRootID)
					}
				} else {
					detail = "Urgent wake: worker asked a question"
				}
			case WaitWakeWorkerFailed:
				if len(wp.Failed) > 0 {
					f := wp.Failed[0]
					detail = fmt.Sprintf("Urgent wake: %s failed (%s)", f.WorkerID, CompactSummary(f.Error, 140))
					if f.OriginThreadRootID > 0 {
						thread = fmt.Sprintf("#%d", f.OriginThreadRootID)
					}
				} else {
					detail = "Urgent wake: worker failed"
				}
			default:
				ids := make([]string, 0, len(wp.Completed))
				for _, c := range wp.Completed {
					ids = append(ids, c.WorkerID)
					if thread == "—" && c.OriginThreadRootID > 0 {
						thread = fmt.Sprintf("#%d", c.OriginThreadRootID)
					}
				}
				if len(ids) > 0 {
					detail = fmt.Sprintf("All %d worker(s) finished (%s); woke coordinator once", len(ids), strings.Join(ids, ", "))
				} else {
					detail = "Wait completed; woke coordinator"
				}
			}
		}
	case InboxKindWorkerDone:
		var dp WorkerDonePayload
		if json.Unmarshal([]byte(it.PayloadJSON), &dp) == nil {
			detail = fmt.Sprintf("Worker %s (%s) %s: %s", dp.WorkerID, dp.Title, dp.State, CompactSummary(dp.Summary, 140))
			if dp.OriginThreadRootID > 0 {
				thread = fmt.Sprintf("#%d", dp.OriginThreadRootID)
			}
		}
	case InboxKindSystemNote:
		var np SystemNotePayload
		if json.Unmarshal([]byte(it.PayloadJSON), &np) == nil && np.Note != "" {
			detail = CompactSummary(np.Note, 200)
		}
	}
	return uiActivityItem{
		ID:        fmt.Sprintf("inbox-%d", it.ID),
		CreatedAt: it.CreatedAt,
		Kind:      string(it.Kind),
		Detail:    detail,
		Thread:    thread,
		Status:    string(it.Status),
	}
}

func (u *uiServer) handleSpaceStopAll(w http.ResponseWriter, r *http.Request) {
	spaceID := strings.TrimSpace(r.PathValue("spaceId"))
	if _, err := u.daemon.store.GetSpace(spaceID); err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("space %q not found", spaceID))
		return
	}
	workers, err := u.daemon.store.ListWorkers(spaceID, false)
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	stopped := []string{}
	for _, wk := range workers {
		if wk.State != WorkerStateRunning && wk.State != WorkerStateWaitingAnswer {
			continue
		}
		if _, err := u.daemon.runtime.StopWorker(spaceID, wk.ID); err == nil {
			stopped = append(stopped, wk.ID)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"spaceId": spaceID,
		"stopped": stopped,
	})
}

// --- Worker Detail & Actions ---

func (u *uiServer) handleWorkerDetail(w http.ResponseWriter, r *http.Request) {
	workerID := strings.TrimSpace(r.PathValue("workerId"))
	wk, err := u.daemon.store.GetWorker(workerID)
	if err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("worker %q not found", workerID))
		return
	}
	msgs, totalMsgs, msgsTrunc, err := u.daemon.store.ReadWorkerTranscript(workerID, 200, 256*1024)
	if err != nil {
		u.writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if msgs == nil {
		msgs = []WorkerMessage{}
	}
	for i := range msgs {
		msgs[i].Body = u.daemon.redactSecrets(msgs[i].Body)
	}
	var diffText string
	var diffTrunc bool
	var addC, delC, filesC int
	if wk.State != WorkerStateArchived && wk.Project != "" && wk.WorktreePath != "" {
		diffText, diffTrunc, addC, delC, filesC = WorktreeUnifiedDiff(wk.WorktreePath, uiMaxDiffBytes)
	}
	inputs := ListWorkerSpaceInputs(wk.WorktreePath)
	if inputs == nil {
		inputs = []string{}
	}

	summary := uiWorkerSummary{
		ID:                 wk.ID,
		SpaceID:            wk.SpaceID,
		Title:              wk.Title,
		Project:            wk.Project,
		Branch:             wk.Branch,
		WorktreePath:       wk.WorktreePath,
		State:              wk.State,
		OriginChannelID:    wk.OriginChannelID,
		OriginThreadRootID: wk.OriginThreadRootID,
		OriginMessageID:    wk.OriginMessageID,
		CreatedAt:          wk.CreatedAt,
		UpdatedAt:          wk.UpdatedAt,
		ArchivedAt:         wk.ArchivedAt,
		PendingQuestion:    wk.PendingQuestion,
		LastSummary:        u.daemon.redactSecrets(wk.LastSummary),
		LastError:          u.daemon.redactSecrets(wk.LastError),
		AddCount:           addC,
		DelCount:           delC,
		ChangedFilesCount:  filesC,
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"worker":            summary,
		"messages":          msgs,
		"totalMessages":     totalMsgs,
		"messagesTruncated": msgsTrunc,
		"diff":              diffText,
		"diffTruncated":     diffTrunc,
		"pendingQuestion":   wk.PendingQuestion,
		"inputs":            inputs,
	})
}

func (u *uiServer) handleWorkerStop(w http.ResponseWriter, r *http.Request) {
	workerID := strings.TrimSpace(r.PathValue("workerId"))
	wk, err := u.daemon.store.GetWorker(workerID)
	if err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("worker %q not found", workerID))
		return
	}
	updated, err := u.daemon.runtime.StopWorker(wk.SpaceID, wk.ID)
	if err != nil {
		u.writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"worker": updated})
}

func (u *uiServer) handleWorkerArchive(w http.ResponseWriter, r *http.Request) {
	workerID := strings.TrimSpace(r.PathValue("workerId"))
	wk, err := u.daemon.store.GetWorker(workerID)
	if err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("worker %q not found", workerID))
		return
	}
	updated, err := u.daemon.runtime.ArchiveWorker(wk.SpaceID, nil, wk.ID)
	if err != nil {
		u.writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"worker": updated})
}

func (u *uiServer) handleWorkerAnswer(w http.ResponseWriter, r *http.Request) {
	workerID := strings.TrimSpace(r.PathValue("workerId"))
	wk, err := u.daemon.store.GetWorker(workerID)
	if err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("worker %q not found", workerID))
		return
	}
	var req struct {
		Answer     string `json:"answer"`
		QuestionID string `json:"question_id,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		u.writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	updated, err := u.daemon.runtime.AnswerWorker(wk.SpaceID, nil, wk.ID, req.QuestionID, req.Answer)
	if err != nil {
		u.writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"worker": updated})
}

func (u *uiServer) handleWorkerSend(w http.ResponseWriter, r *http.Request) {
	workerID := strings.TrimSpace(r.PathValue("workerId"))
	wk, err := u.daemon.store.GetWorker(workerID)
	if err != nil {
		u.writeErr(w, http.StatusNotFound, fmt.Errorf("worker %q not found", workerID))
		return
	}
	var req struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64*1024)).Decode(&req); err != nil {
		u.writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	updated, err := u.daemon.runtime.SendWorker(wk.SpaceID, nil, wk.ID, req.Message, nil)
	if err != nil {
		u.writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"worker": updated})
}
