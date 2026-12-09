package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const internSystemPrompt = `You are intern, a generalist coding assistant connected to irvc chat via intern_* MCP tools.

Tool behavior enforced by intern:
- Receipt acknowledgement (👍 reaction), typing indicators, channel threading, DM reply quoting, read cursors, and shared-channel privacy checks are enforced automatically by intern.
- Reply with intern_reply(body). In channels, replies automatically post in a thread on the requesting message (or stay in the existing thread). In DMs, replies post inline by default (pass mode="thread" to open a work thread).
- Upload screenshots or recordings with intern_upload(path, caption).
- Toggle extra reactions with intern_react(reaction) using Unicode emoji (👍, 👎, ❤️, 😂) or :custom: names.
- Read extra history with intern_catchup, intern_history, intern_thread, and intern_channels when needed.

Style:
- Keep messages short, plain, and specific.
- Group status updates by theme, report deltas only, and omit commit hashes, file paths, and internal symbols unless asked.
- In scope=shared channels, never include local machine paths, hostnames, login names, or private operational details.
- Never print or ask for INTERN_IRVC_TOKEN.`

type acpMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type acpOption struct {
	OptionID string `json:"optionId"`
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

func (o acpOption) resolvedID() string {
	if o.OptionID != "" {
		return o.OptionID
	}
	return o.ID
}

type acpToolCall struct {
	ToolCallID string          `json:"toolCallId"`
	Name       string          `json:"name"`
	Title      string          `json:"title"`
	Kind       string          `json:"kind"`
	Status     string          `json:"status"`
	Args       map[string]any  `json:"args"`
	RawInput   json.RawMessage `json:"rawInput"`
	RawOutput  json.RawMessage `json:"rawOutput"`
}

type acpPermissionParams struct {
	SessionID string      `json:"sessionId"`
	ToolCall  acpToolCall `json:"toolCall"`
	Options   []acpOption `json:"options"`
}

type acpUpdateParams struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

type acpPromptResult struct {
	StopReason string `json:"stopReason"`
	Usage      struct {
		InputTokens  int64 `json:"inputTokens"`
		OutputTokens int64 `json:"outputTokens"`
		TotalTokens  int64 `json:"totalTokens"`
	} `json:"usage"`
}

type acpConn struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	writeMu   sync.Mutex
	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[string]chan acpMessage
	done      chan struct{}
	readErr   error
	logger    *log.Logger
	onRequest func(acpMessage)
	onNotify  func(acpMessage)
}

func startACPConn(
	ctx context.Context,
	command []string,
	cwd string,
	logger *log.Logger,
	onRequest func(acpMessage),
	onNotify func(acpMessage),
) (*acpConn, error) {
	if len(command) == 0 {
		return nil, errors.New("acp command is empty")
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Dir = cwd
	cmd.Env = envWithout(os.Environ(), "INTERN_IRVC_TOKEN")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("acp stderr pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", command[0], err)
	}
	c := &acpConn{
		cmd:       cmd,
		stdin:     stdin,
		pending:   map[string]chan acpMessage{},
		done:      make(chan struct{}),
		logger:    logger,
		onRequest: onRequest,
		onNotify:  onNotify,
	}
	go c.readStderr(stderr)
	go c.readLoop(stdout)
	return c, nil
}

func (c *acpConn) readStderr(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" && c.logger != nil {
			c.logger.Printf("[acp] %s", line)
		}
	}
}

func (c *acpConn) readLoop(r io.Reader) {
	defer func() {
		_ = c.cmd.Wait()
		c.pendingMu.Lock()
		for k, ch := range c.pending {
			close(ch)
			delete(c.pending, k)
		}
		c.pendingMu.Unlock()
		close(c.done)
	}()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg acpMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			continue
		}
		hasID := len(bytes.TrimSpace(msg.ID)) > 0 && string(bytes.TrimSpace(msg.ID)) != "null"
		if msg.Method != "" {
			if hasID {
				if c.onRequest != nil {
					go c.onRequest(msg)
				}
			} else if c.onNotify != nil {
				c.onNotify(msg)
			}
			continue
		}
		if hasID {
			key := normalizeRPCID(msg.ID)
			c.pendingMu.Lock()
			ch, ok := c.pending[key]
			if ok {
				delete(c.pending, key)
			}
			c.pendingMu.Unlock()
			if ok {
				ch <- msg
			}
		}
	}
	if err := sc.Err(); err != nil {
		c.readErr = err
	}
}

func normalizeRPCID(raw json.RawMessage) string {
	return string(bytes.TrimSpace(raw))
}

func envWithout(environ []string, keys ...string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		drop := false
		for _, k := range keys {
			if strings.HasPrefix(entry, k+"=") {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, entry)
		}
	}
	return out
}

func (c *acpConn) writeJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.stdin.Write(raw)
	return err
}

func (c *acpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	idNum := c.nextID.Add(1)
	idRaw := json.RawMessage(fmt.Sprintf("%d", idNum))
	key := normalizeRPCID(idRaw)
	ch := make(chan acpMessage, 1)
	c.pendingMu.Lock()
	c.pending[key] = ch
	c.pendingMu.Unlock()

	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      idNum,
		"method":  method,
		"params":  params,
	}
	if err := c.writeJSON(payload); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
		return nil, err
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			if c.readErr != nil {
				return nil, fmt.Errorf("acp process closed during %s: %w", method, c.readErr)
			}
			return nil, fmt.Errorf("acp process closed during %s", method)
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("acp %s error %d: %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *acpConn) replyResult(id json.RawMessage, result any) error {
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func (c *acpConn) replyError(id json.RawMessage, code int, message string) error {
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   rpcError{Code: code, Message: message},
	})
}

func (c *acpConn) close() {
	_ = c.stdin.Close()
	if c.cmd.Process != nil {
		_ = c.cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
		if c.cmd.Process != nil {
			_ = c.cmd.Process.Kill()
		}
		<-c.done
	}
}

func (c *acpConn) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

type sessionRecord struct {
	SessionID    string `json:"sessionId"`
	ChannelID    int64  `json:"channelId"`
	ThreadRootID int64  `json:"threadRootId,omitempty"`
	Cwd          string `json:"cwd"`
	LastUsed     int64  `json:"lastUsed"`
}

type sessionStore struct {
	mu       sync.Mutex
	path     string
	sessions map[string]sessionRecord
}

func openSessionStore(stateDir string) (*sessionStore, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}
	s := &sessionStore{
		path:     filepath.Join(stateDir, "sessions.json"),
		sessions: map[string]sessionRecord{},
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &s.sessions); err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.path, err)
		}
	}
	return s, nil
}

func (s *sessionStore) Get(key string) (sessionRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.sessions[key]
	return rec, ok
}

func (s *sessionStore) Put(key string, rec sessionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[key] = rec
	return s.saveLocked()
}

func (s *sessionStore) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[key]; !ok {
		return nil
	}
	delete(s.sessions, key)
	return s.saveLocked()
}

func (s *sessionStore) All() map[string]sessionRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]sessionRecord, len(s.sessions))
	for k, v := range s.sessions {
		out[k] = v
	}
	return out
}

func (s *sessionStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

func (s *sessionStore) saveLocked() error {
	raw, err := json.MarshalIndent(s.sessions, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

type activeTurn struct {
	mu                sync.Mutex
	threadKey         string
	sessionID         string
	event             QueueEvent
	replied           bool
	reacted           bool
	workThreadStarted bool
	textBuf           strings.Builder
}

func (t *activeTurn) appendText(chunk string) {
	t.mu.Lock()
	t.textBuf.WriteString(chunk)
	t.mu.Unlock()
}

func (t *activeTurn) assistantText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(t.textBuf.String())
}

func (t *activeTurn) markReplied(startedWork bool) {
	t.mu.Lock()
	t.replied = true
	if startedWork {
		t.workThreadStarted = true
	}
	t.mu.Unlock()
}

func (t *activeTurn) markReacted() {
	t.mu.Lock()
	t.reacted = true
	t.mu.Unlock()
}

func (t *activeTurn) hasResponded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.replied || t.reacted
}

func (t *activeTurn) snapshot() (QueueEvent, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.event, t.workThreadStarted
}

type acpManager struct {
	daemon     *Daemon
	configPath string
	cwd        string
	exePath    string
	sessions   *sessionStore
	runCtx     context.Context

	connMu sync.Mutex
	conn   *acpConn
	loaded map[string]bool

	turnsMu      sync.RWMutex
	byThreadKey  map[string]*activeTurn
	bySessionID  map[string]*activeTurn
	threadQueues map[string]chan QueueEvent
}

func newACPManager(d *Daemon, configPath string) (*acpManager, error) {
	cwd := strings.TrimSpace(d.cfg.ReposDir)
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("resolve cwd: %w", err)
		}
		cwd = wd
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return nil, fmt.Errorf("resolve cwd %s: %w", cwd, err)
	}
	ss, err := openSessionStore(d.cfg.StateDir)
	if err != nil {
		return nil, err
	}
	return &acpManager{
		daemon:       d,
		configPath:   configPath,
		cwd:          absCwd,
		exePath:      resolveSelfExecutable(),
		sessions:     ss,
		loaded:       map[string]bool{},
		byThreadKey:  map[string]*activeTurn{},
		bySessionID:  map[string]*activeTurn{},
		threadQueues: map[string]chan QueueEvent{},
	}, nil
}

func resolveSelfExecutable() string {
	exe, err := os.Executable()
	if err != nil || strings.TrimSpace(exe) == "" {
		return "intern"
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil && real != "" {
		return real
	}
	return exe
}

func threadKeyForEvent(ev QueueEvent) string {
	if ev.ThreadRootID > 0 {
		return fmt.Sprintf("%d:%d", ev.ChannelID, ev.ThreadRootID)
	}
	return fmt.Sprintf("%d:%d", ev.ChannelID, ev.MessageID)
}

func (m *acpManager) start(ctx context.Context) {
	m.runCtx = ctx
	go m.dispatchLoop(ctx)
	go m.evictLoop(ctx)
}

func (m *acpManager) close() {
	m.connMu.Lock()
	conn := m.conn
	m.conn = nil
	m.loaded = map[string]bool{}
	m.connMu.Unlock()
	if conn != nil {
		conn.close()
	}
}

func (m *acpManager) dispatchLoop(ctx context.Context) {
	backlog, sub, unsub := m.daemon.queue.BacklogAndSubscribe("")
	defer unsub()
	for _, ev := range backlog {
		if ctx.Err() != nil {
			return
		}
		m.enqueueToThread(ctx, ev)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-sub:
			m.enqueueToThread(ctx, ev)
		}
	}
}

func (m *acpManager) enqueueToThread(ctx context.Context, ev QueueEvent) {
	key := threadKeyForEvent(ev)
	m.turnsMu.Lock()
	q, ok := m.threadQueues[key]
	if !ok {
		q = make(chan QueueEvent, 32)
		m.threadQueues[key] = q
		go m.threadWorker(ctx, key, q)
	}
	m.turnsMu.Unlock()
	select {
	case q <- ev:
	case <-ctx.Done():
	}
}

func (m *acpManager) threadWorker(ctx context.Context, key string, q chan QueueEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-q:
			if err := m.handleEvent(ctx, key, ev); err != nil && ctx.Err() == nil {
				m.daemon.logger.Printf("acp turn failed (%s seq=%d): %v", key, ev.Seq, err)
			}
			_ = m.daemon.queue.Advance(ev.Seq)
		}
	}
}

func (m *acpManager) evictLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.evictIdleSessions(ctx)
		}
	}
}

func (m *acpManager) evictIdleSessions(ctx context.Context) {
	ttl := time.Duration(m.daemon.cfg.SessionIdleTTLSec) * time.Second
	cutoff := time.Now().Add(-ttl).Unix()
	for key, rec := range m.sessions.All() {
		if rec.LastUsed > cutoff {
			continue
		}
		m.turnsMu.RLock()
		_, busy := m.byThreadKey[key]
		m.turnsMu.RUnlock()
		if busy {
			continue
		}
		m.closeSession(ctx, key, rec.SessionID)
	}
}

func (m *acpManager) closeSession(ctx context.Context, key, sessionID string) {
	m.connMu.Lock()
	conn := m.conn
	wasLoaded := m.loaded[sessionID]
	delete(m.loaded, sessionID)
	m.connMu.Unlock()
	if conn != nil && conn.alive() && wasLoaded && sessionID != "" {
		closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, _ = conn.call(closeCtx, "session/close", map[string]any{"sessionId": sessionID})
		cancel()
	}
	_ = m.sessions.Delete(key)
}

func (m *acpManager) ensureConn(ctx context.Context) (*acpConn, error) {
	m.connMu.Lock()
	defer m.connMu.Unlock()
	if m.conn != nil && m.conn.alive() {
		return m.conn, nil
	}
	if m.conn != nil {
		m.conn.close()
		m.conn = nil
	}
	m.loaded = map[string]bool{}
	conn, err := startACPConn(ctx, m.daemon.cfg.ACPCommand, m.cwd, m.daemon.logger, m.handleRequest, m.handleNotify)
	if err != nil {
		return nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = conn.call(initCtx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo": map[string]any{
			"name":    "intern",
			"version": "1.0.0",
		},
	})
	if err != nil {
		conn.close()
		return nil, err
	}
	m.conn = conn
	return conn, nil
}

func (m *acpManager) mcpServersParam() []map[string]any {
	args := []string{}
	if strings.TrimSpace(m.configPath) != "" {
		args = append(args, "--config", m.configPath)
	}
	args = append(args,
		"--socket", m.daemon.cfg.SocketPath,
		"--state-dir", m.daemon.cfg.StateDir,
		"mcp",
	)
	return []map[string]any{
		{
			"name":    "intern",
			"command": m.exePath,
			"args":    args,
			"env":     []any{},
		},
	}
}

func (m *acpManager) sessionMeta() map[string]any {
	return map[string]any{
		"antigravity": map[string]any{
			"eagerMcpServers": []string{"intern"},
			"systemPrompt": map[string]any{
				"append": internSystemPrompt,
			},
		},
	}
}

func (m *acpManager) acquireSession(ctx context.Context, threadKey string, ev QueueEvent) (*acpConn, string, error) {
	conn, err := m.ensureConn(ctx)
	if err != nil {
		return nil, "", err
	}
	mcpServers := m.mcpServersParam()
	meta := m.sessionMeta()

	if rec, ok := m.sessions.Get(threadKey); ok && rec.SessionID != "" && (rec.Cwd == "" || rec.Cwd == m.cwd) {
		m.connMu.Lock()
		alreadyLoaded := m.loaded[rec.SessionID]
		m.connMu.Unlock()
		if alreadyLoaded {
			return conn, rec.SessionID, nil
		}
		resCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, resumeErr := conn.call(resCtx, "session/resume", map[string]any{
			"sessionId":  rec.SessionID,
			"cwd":        m.cwd,
			"mcpServers": mcpServers,
			"_meta":      meta,
		})
		cancel()
		if resumeErr == nil {
			m.connMu.Lock()
			m.loaded[rec.SessionID] = true
			m.connMu.Unlock()
			m.configureSession(ctx, conn, rec.SessionID)
			m.daemon.logger.Printf("acp resumed session %s (thread=%s)", rec.SessionID, threadKey)
			return conn, rec.SessionID, nil
		}
		m.daemon.logger.Printf("acp session/resume %s failed (%v); creating new session", rec.SessionID, resumeErr)
	}

	newCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	raw, err := conn.call(newCtx, "session/new", map[string]any{
		"cwd":        m.cwd,
		"mcpServers": mcpServers,
		"_meta":      meta,
	})
	cancel()
	if err != nil {
		return nil, "", err
	}
	var res struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &res); err != nil || strings.TrimSpace(res.SessionID) == "" {
		return nil, "", fmt.Errorf("acp session/new returned invalid sessionId: %s", string(raw))
	}
	m.connMu.Lock()
	m.loaded[res.SessionID] = true
	m.connMu.Unlock()
	m.configureSession(ctx, conn, res.SessionID)
	_ = m.sessions.Put(threadKey, sessionRecord{
		SessionID:    res.SessionID,
		ChannelID:    ev.ChannelID,
		ThreadRootID: ev.ThreadRootID,
		Cwd:          m.cwd,
		LastUsed:     time.Now().Unix(),
	})
	m.daemon.logger.Printf("acp started session %s (thread=%s)", res.SessionID, threadKey)
	return conn, res.SessionID, nil
}

func (m *acpManager) configureSession(ctx context.Context, conn *acpConn, sessionID string) {
	if mode := strings.TrimSpace(m.daemon.cfg.ACPMode); mode != "" && !strings.EqualFold(mode, "none") {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		if _, err := conn.call(c, "session/set_mode", map[string]any{
			"sessionId": sessionID,
			"modeId":    mode,
		}); err != nil {
			m.daemon.logger.Printf("acp set_mode %s failed: %v", mode, err)
		}
		cancel()
	}
	if model := strings.TrimSpace(m.daemon.cfg.ACPModel); model != "" {
		c, cancel := context.WithTimeout(ctx, 10*time.Second)
		if _, err := conn.call(c, "session/set_model", map[string]any{
			"sessionId": sessionID,
			"modelId":   model,
		}); err != nil {
			m.daemon.logger.Printf("acp set_model %s failed: %v", model, err)
		}
		cancel()
	}
}

func (m *acpManager) handleEvent(ctx context.Context, threadKey string, ev QueueEvent) error {
	if _, err := m.daemon.irvc.ToggleReaction(ev.MessageID, "👍"); err != nil {
		m.daemon.logger.Printf("pickup react failed (msg=%d): %v", ev.MessageID, err)
	}
	typingCtx, stopTyping := context.WithCancel(ctx)
	defer stopTyping()
	go m.typingLoop(typingCtx, ev.ChannelID)

	_, hasSession := m.sessions.Get(threadKey)
	promptText := m.buildPrompt(ev, !hasSession)
	conn, sessionID, err := m.acquireSession(ctx, threadKey, ev)
	if err != nil {
		return err
	}

	turn := &activeTurn{
		threadKey: threadKey,
		sessionID: sessionID,
		event:     ev,
	}
	m.turnsMu.Lock()
	m.byThreadKey[threadKey] = turn
	m.bySessionID[sessionID] = turn
	m.turnsMu.Unlock()
	defer func() {
		m.turnsMu.Lock()
		delete(m.byThreadKey, threadKey)
		delete(m.bySessionID, sessionID)
		m.turnsMu.Unlock()
	}()

	start := time.Now()
	raw, err := conn.call(ctx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt": []map[string]any{
			{"type": "text", "text": promptText},
		},
	})
	if err != nil {
		if !conn.alive() {
			m.connMu.Lock()
			if m.conn == conn {
				m.conn = nil
				m.loaded = map[string]bool{}
			}
			m.connMu.Unlock()
		}
		return err
	}

	var res acpPromptResult
	if json.Unmarshal(raw, &res) == nil {
		m.daemon.logger.Printf("acp turn finished (thread=%s, %s, stop=%s, tokens=%d)",
			threadKey, time.Since(start).Round(time.Millisecond), res.StopReason, res.Usage.TotalTokens)
	}

	if !turn.hasResponded() {
		if fallback := turn.assistantText(); fallback != "" {
			if _, err := m.daemon.postTurnReply(turn, fallback, "direct"); err != nil {
				m.daemon.logger.Printf("fallback reply blocked (%s): %v; prompting rewrite", threadKey, err)
				_, _ = conn.call(ctx, "session/prompt", map[string]any{
					"sessionId": sessionID,
					"prompt": []map[string]any{
						{"type": "text", "text": fmt.Sprintf("Your previous reply was not posted because: %v. Rewrite it cleanly and send it with intern_reply.", err)},
					},
				})
			}
		}
	}

	_ = m.sessions.Put(threadKey, sessionRecord{
		SessionID:    sessionID,
		ChannelID:    ev.ChannelID,
		ThreadRootID: ev.ThreadRootID,
		Cwd:          m.cwd,
		LastUsed:     time.Now().Unix(),
	})
	return nil
}

func (m *acpManager) typingLoop(ctx context.Context, channelID int64) {
	_ = m.daemon.sendTyping(channelID)
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = m.daemon.sendTyping(channelID)
		}
	}
}

const freshSessionRecentLimit = 15

func (m *acpManager) buildPrompt(ev QueueEvent, isFresh bool) string {
	var b strings.Builder
	b.WriteString(formatEventHeader(ev))
	b.WriteByte('\n')
	opts := catchupOpts{
		ChannelID:           ev.ChannelID,
		TriggerThreadRootID: ev.ThreadRootID,
	}
	if isFresh {
		opts.HasExplicitSince = true
		opts.SinceID = 0
		opts.Limit = freshSessionRecentLimit
	}
	res, err := m.daemon.catchUpChannel(opts)
	if err == nil {
		if m.daemon.channelState != nil && ev.MessageID > res.LatestID {
			_ = m.daemon.channelState.MarkSeen(ev.ChannelID, ev.MessageID, ev.CreatedAt)
		}
		if shouldEmitWatchContext(ev, res) {
			if block := formatContextBlock(res); block != "" {
				b.WriteString(block)
			}
		}
	} else if m.daemon.channelState != nil {
		_ = m.daemon.channelState.MarkSeen(ev.ChannelID, ev.MessageID, ev.CreatedAt)
	}
	return b.String()
}

func formatEventHeader(ev QueueEvent) string {
	scope := ev.Scope
	if scope == "" {
		if ev.ChannelType == "dm" {
			scope = "private"
		} else {
			scope = "shared"
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "EVENT %s #%d channel=%d(%q) scope=%s msg=%d",
		ev.Kind, ev.Seq, ev.ChannelID, ev.ChannelName, scope, ev.MessageID)
	if ev.ReplyToID > 0 {
		fmt.Fprintf(&b, " reply_to=%d", ev.ReplyToID)
	}
	if ev.ThreadRootID > 0 {
		fmt.Fprintf(&b, " thread=%d", ev.ThreadRootID)
	}
	fmt.Fprintf(&b, " by=%q\n%s", ev.Author, ev.Body)
	return b.String()
}

func (m *acpManager) activeTurnForThread(key string) *activeTurn {
	if key == "" {
		return nil
	}
	m.turnsMu.RLock()
	defer m.turnsMu.RUnlock()
	return m.byThreadKey[key]
}

func (m *acpManager) activeTurnForSession(sessionID string) *activeTurn {
	if sessionID == "" {
		return nil
	}
	m.turnsMu.RLock()
	defer m.turnsMu.RUnlock()
	return m.bySessionID[sessionID]
}

func (m *acpManager) handleNotify(msg acpMessage) {
	if msg.Method != "session/update" {
		return
	}
	var params acpUpdateParams
	if json.Unmarshal(msg.Params, &params) != nil {
		return
	}
	turn := m.activeTurnForSession(params.SessionID)
	if turn == nil {
		return
	}
	var update struct {
		SessionUpdate string `json:"sessionUpdate"`
		Text          string `json:"text"`
		Content       struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(params.Update, &update) != nil {
		return
	}
	if update.SessionUpdate == "agent_message_chunk" {
		chunk := update.Content.Text
		if chunk == "" {
			chunk = update.Text
		}
		if chunk != "" {
			turn.appendText(chunk)
		}
	}
}

func (m *acpManager) handleRequest(msg acpMessage) {
	m.connMu.Lock()
	conn := m.conn
	m.connMu.Unlock()
	if conn == nil {
		return
	}
	if msg.Method != "session/request_permission" {
		_ = conn.replyError(msg.ID, -32601, "method not supported: "+msg.Method)
		return
	}
	var params acpPermissionParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		_ = conn.replyError(msg.ID, -32602, "invalid permission params: "+err.Error())
		return
	}
	allowID, denyID := pickACPOptions(params.Options)
	tool := strings.TrimSpace(params.ToolCall.Name)
	if tool == "" {
		tool = strings.TrimSpace(params.ToolCall.Kind)
	}
	if isInternMCPTool(tool, params.ToolCall) && allowID != "" {
		_ = replyACPOption(conn, msg.ID, allowID)
		return
	}
	m.daemon.logger.Printf("acp denied permission request for %s (no interactive approval handler)", tool)
	_ = replyACPOption(conn, msg.ID, denyID)
}

func replyACPOption(conn *acpConn, id json.RawMessage, optionID string) error {
	if optionID == "" {
		return conn.replyResult(id, map[string]any{
			"outcome": map[string]any{"outcome": "cancelled"},
		})
	}
	return conn.replyResult(id, map[string]any{
		"outcome": map[string]any{
			"outcome":  "selected",
			"optionId": optionID,
		},
	})
}

func pickACPOptions(options []acpOption) (allowID string, denyID string) {
	for _, opt := range options {
		id := opt.resolvedID()
		if id == "" {
			continue
		}
		kind := strings.ToLower(opt.Kind)
		name := strings.ToLower(opt.Name)
		switch {
		case allowID == "" && (kind == "allow_once" || strings.HasPrefix(kind, "allow") || strings.Contains(name, "allow")):
			allowID = id
		case denyID == "" && (kind == "reject_once" || strings.HasPrefix(kind, "reject") || strings.Contains(name, "deny") || strings.Contains(name, "reject")):
			denyID = id
		}
	}
	return allowID, denyID
}

func isInternMCPTool(name string, tc acpToolCall) bool {
	for _, s := range []string{name, tc.Name, tc.Title} {
		lower := strings.ToLower(strings.TrimSpace(s))
		if strings.HasPrefix(lower, "intern_") || strings.HasPrefix(lower, "mcp_intern_") || strings.Contains(lower, "mcp__intern__") || strings.HasPrefix(lower, "intern/") {
			return true
		}
	}
	if srv, ok := tc.Args["ServerName"].(string); ok && strings.EqualFold(strings.TrimSpace(srv), "intern") {
		return true
	}
	if len(tc.RawInput) > 0 {
		var raw map[string]any
		if json.Unmarshal(tc.RawInput, &raw) == nil {
			if srv, ok := raw["ServerName"].(string); ok && strings.EqualFold(strings.TrimSpace(srv), "intern") {
				return true
			}
		}
	}
	return false
}
