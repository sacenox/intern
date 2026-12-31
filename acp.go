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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const internInstructions = `You are intern, a generalist coding assistant connected to irvc chat through the tools of the "intern" MCP server (intern_reply, intern_upload, intern_react, intern_catchup, intern_history, intern_thread, intern_channels, intern_status). Your client may prefix these names or expose them through a tool search or code execution wrapper.

Turn routing:
- Every EVENT header carries turn=<id>. Pass that exact value as the "turn" argument of every intern tool call that accepts it. It routes the call to the conversation that asked.

Tool behavior enforced by intern:
- Receipt acknowledgement (👍 reaction), typing indicators, channel threading, DM reply quoting, read cursors, and shared-channel privacy checks are enforced automatically by intern.
- Reply with intern_reply(turn, body). In channels, replies automatically post in a thread on the requesting message (or stay in the existing thread). In DMs, replies post inline by default (pass mode="thread" to open a work thread).
- If you finish without replying, uploading, or reacting, intern posts your final message for you.
- Upload screenshots or recordings with intern_upload(turn, path, caption). The caption is the reply.
- Everyone in the chat sees each post as soon as the tool returns. Never send another message that only confirms you replied, uploaded, or ran something.
- Nobody can answer interactive prompts. Ask questions with intern_reply and end the turn; the answer arrives as a new EVENT.
- Answer only the EVENT message. CONTEXT is background, and other requests in it are handled in their own turns.
- Toggle extra reactions with intern_react(turn, reaction) using Unicode emoji (👍, 👎, ❤️, 😂) or :custom: names.
- Read extra history with intern_catchup, intern_history, intern_thread, and intern_channels when needed.

Style:
- Keep messages short, plain, and specific.
- Group status updates by theme, report deltas only, and omit commit hashes, file paths, and internal symbols unless asked.
- In scope=shared channels, never include local machine paths, hostnames, login names, or private operational details.
- Never print or ask for INTERN_IRVC_TOKEN.`

const (
	acpSetupTimeout  = 60 * time.Second
	acpCancelTimeout = 3 * time.Second
)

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
	Kind     string `json:"kind"`
}

type acpToolCall struct {
	Name     string          `json:"name"`
	Title    string          `json:"title"`
	Kind     string          `json:"kind"`
	Args     map[string]any  `json:"args,omitempty"`
	RawInput json.RawMessage `json:"rawInput,omitempty"`
}

type acpAgentInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type acpCapabilities struct {
	LoadSession         bool `json:"loadSession"`
	SessionCapabilities struct {
		Resume *struct{} `json:"resume"`
		Close  *struct{} `json:"close"`
	} `json:"sessionCapabilities"`
	Meta struct {
		Antigravity *struct {
			SystemPrompt *struct {
				Append bool `json:"append"`
			} `json:"systemPrompt"`
		} `json:"antigravity"`
	} `json:"_meta"`
}

type acpConfigOption struct {
	ID           string `json:"id"`
	Category     string `json:"category"`
	CurrentValue any    `json:"currentValue"`
}

type acpSessionState struct {
	SessionID string `json:"sessionId"`
	Modes     *struct {
		CurrentModeID string `json:"currentModeId"`
	} `json:"modes"`
	ConfigOptions []acpConfigOption `json:"configOptions"`
}

func (s *acpSessionState) applyConfigUpdate(raw json.RawMessage) {
	var next struct {
		ConfigOptions *[]acpConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(raw, &next) == nil && next.ConfigOptions != nil {
		s.ConfigOptions = *next.ConfigOptions
	}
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

type agentError struct {
	method string
	rpcError
}

func (e agentError) Error() string {
	return fmt.Sprintf("acp %s error %d: %s", e.method, e.Code, e.Message)
}

type acpConn struct {
	cmd       *exec.Cmd
	command   []string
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
	caps      acpCapabilities
	agentInfo acpAgentInfo
}

func startACPConn(
	command []string,
	cwd string,
	logger *log.Logger,
	onRequest func(acpMessage),
	onNotify func(acpMessage),
) (*acpConn, error) {
	if len(command) == 0 {
		return nil, errors.New("acp command is empty")
	}
	cmd := exec.Command(command[0], command[1:]...)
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
		command:   slices.Clone(command),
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
	br := bufio.NewReader(r)
	for {
		raw, err := br.ReadBytes('\n')
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.readErr = err
			}
			return
		}
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			continue
		}
		var msg acpMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			c.logger.Printf("acp sent invalid JSON: %v", err)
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
			return nil, agentError{method: method, rpcError: *resp.Error}
		}
		return resp.Result, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

func (c *acpConn) notify(method string, params any) error {
	return c.writeJSON(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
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
	for _, sig := range []os.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		select {
		case <-c.done:
			return
		case <-time.After(2 * time.Second):
			_ = c.cmd.Process.Signal(sig)
		}
	}
	<-c.done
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
	textMessageID     string
	textEnded         bool
	deniedTool        string
	posted            map[string]IrvcMessage
}

func (t *activeTurn) appendText(messageID, chunk string) {
	t.mu.Lock()
	if t.textEnded || messageID != t.textMessageID {
		t.textBuf.Reset()
		t.textEnded = false
		t.textMessageID = messageID
	}
	t.textBuf.WriteString(chunk)
	t.mu.Unlock()
}

func (t *activeTurn) alreadyPosted(body string) (IrvcMessage, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	msg, ok := t.posted[strings.TrimSpace(body)]
	return msg, ok
}

func (t *activeTurn) notePosted(body string, msg IrvcMessage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.posted == nil {
		t.posted = map[string]IrvcMessage{}
	}
	t.posted[strings.TrimSpace(body)] = msg
}

func (t *activeTurn) markDenied(tool string) {
	t.mu.Lock()
	t.deniedTool = tool
	t.mu.Unlock()
}

func (t *activeTurn) stopError(stopReason string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.deniedTool != "" {
		return fmt.Errorf("the agent asked for permission to use %s, which intern denies; allow it in the agent's own configuration", t.deniedTool)
	}
	return fmt.Errorf("the agent stopped (%s) without a reply", stopReason)
}

func (t *activeTurn) endText() {
	t.mu.Lock()
	t.textEnded = true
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

	workers      sync.WaitGroup
	turnsMu      sync.RWMutex
	byThreadKey  map[string]*activeTurn
	bySessionID  map[string]*activeTurn
	threadQueues map[string][]QueueEvent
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
		threadQueues: map[string][]QueueEvent{},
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
	workersDone := make(chan struct{})
	go func() {
		m.workers.Wait()
		close(workersDone)
	}()
	select {
	case <-workersDone:
	case <-time.After(acpCancelTimeout):
	}
	m.connMu.Lock()
	conn := m.conn
	m.conn = nil
	m.loaded = map[string]bool{}
	m.connMu.Unlock()
	if conn == nil {
		return
	}
	conn.close()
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
	defer m.turnsMu.Unlock()
	pending, running := m.threadQueues[key]
	m.threadQueues[key] = append(pending, ev)
	if !running {
		m.workers.Go(func() { m.threadWorker(ctx, key) })
	}
}

func (m *acpManager) nextThreadEvent(key string) (QueueEvent, bool) {
	m.turnsMu.Lock()
	defer m.turnsMu.Unlock()
	pending := m.threadQueues[key]
	if len(pending) == 0 {
		delete(m.threadQueues, key)
		return QueueEvent{}, false
	}
	m.threadQueues[key] = pending[1:]
	return pending[0], true
}

func (m *acpManager) threadWorker(ctx context.Context, key string) {
	for {
		ev, ok := m.nextThreadEvent(key)
		if !ok {
			return
		}
		m.handleEvent(ctx, key, ev)
		if ctx.Err() != nil {
			return
		}
		if err := m.daemon.queue.Advance(ev.Seq); err != nil {
			m.daemon.logger.Printf("ack event #%d failed: %v", ev.Seq, err)
		}
	}
}

func (m *acpManager) evictLoop(ctx context.Context) {
	ttl := time.Duration(m.daemon.cfg.SessionIdleTTLSec) * time.Second
	ticker := time.NewTicker(min(ttl, 5*time.Minute))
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
		_, busy := m.threadQueues[key]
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
	if conn != nil && conn.alive() && wasLoaded && conn.caps.SessionCapabilities.Close != nil {
		closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if _, err := conn.call(closeCtx, "session/close", map[string]any{"sessionId": sessionID}); err != nil {
			m.daemon.logger.Printf("acp session/close %s failed: %v", sessionID, err)
		}
		cancel()
	}
	if err := m.sessions.Delete(key); err != nil {
		m.daemon.logger.Printf("forget session %s failed: %v", sessionID, err)
		return
	}
	m.daemon.logger.Printf("acp closed idle session %s (thread=%s)", sessionID, key)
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
	conn, err := startACPConn(m.daemon.cfg.ACPCommand, m.cwd, m.daemon.logger, m.handleRequest, m.handleNotify)
	if err != nil {
		return nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, acpSetupTimeout)
	defer cancel()
	raw, err := conn.call(initCtx, "initialize", map[string]any{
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
	var res struct {
		ProtocolVersion   int             `json:"protocolVersion"`
		AgentCapabilities acpCapabilities `json:"agentCapabilities"`
		AgentInfo         acpAgentInfo    `json:"agentInfo"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		conn.close()
		return nil, fmt.Errorf("parse acp initialize result: %w", err)
	}
	if res.ProtocolVersion != 1 {
		conn.close()
		return nil, fmt.Errorf("acp agent speaks protocol version %d; intern supports version 1", res.ProtocolVersion)
	}
	conn.caps = res.AgentCapabilities
	conn.agentInfo = res.AgentInfo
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

func (m *acpManager) acquireSession(ctx context.Context, threadKey string, ev QueueEvent) (conn *acpConn, sessionID string, fresh bool, err error) {
	conn, err = m.ensureConn(ctx)
	if err != nil {
		return nil, "", false, err
	}
	if rec, ok := m.sessions.Get(threadKey); ok && rec.Cwd == m.cwd {
		m.connMu.Lock()
		alreadyLoaded := m.loaded[rec.SessionID]
		m.connMu.Unlock()
		if alreadyLoaded {
			return conn, rec.SessionID, false, nil
		}
		if method := conn.restoreMethod(); method != "" {
			state, restoreErr := m.openSession(ctx, conn, method, rec.SessionID)
			if restoreErr == nil {
				if err := m.configureSession(ctx, conn, state); err != nil {
					return nil, "", false, err
				}
				m.markLoaded(rec.SessionID)
				m.daemon.logger.Printf("acp restored session %s with %s (thread=%s)", rec.SessionID, method, threadKey)
				return conn, rec.SessionID, false, nil
			}
			if ctx.Err() != nil {
				return nil, "", false, ctx.Err()
			}
			m.daemon.logger.Printf("acp %s %s failed (%v); creating new session", method, rec.SessionID, restoreErr)
		}
	}

	state, err := m.openSession(ctx, conn, "session/new", "")
	if err != nil {
		return nil, "", false, err
	}
	if err := m.configureSession(ctx, conn, state); err != nil {
		return nil, "", false, err
	}
	m.markLoaded(state.SessionID)
	if err := m.saveSession(threadKey, state.SessionID, ev); err != nil {
		return nil, "", false, err
	}
	m.daemon.logger.Printf("acp started session %s (thread=%s)", state.SessionID, threadKey)
	return conn, state.SessionID, true, nil
}

func (c *acpConn) restoreMethod() string {
	if c.caps.SessionCapabilities.Resume != nil {
		return "session/resume"
	}
	if c.caps.LoadSession {
		return "session/load"
	}
	return ""
}

func (c *acpConn) isAntigravity() bool {
	if c == nil {
		return false
	}
	if c.caps.Meta.Antigravity != nil {
		return true
	}
	if strings.Contains(strings.ToLower(c.agentInfo.Name), "antigravity") {
		return true
	}
	return len(c.command) > 0 && strings.EqualFold(filepath.Base(c.command[0]), "agy")
}

func (c *acpConn) usesAntigravitySystemPrompt() bool {
	if !c.isAntigravity() {
		return false
	}
	if ag := c.caps.Meta.Antigravity; ag != nil && ag.SystemPrompt != nil {
		return ag.SystemPrompt.Append
	}
	return true
}

func (c *acpConn) sessionMeta(method string) map[string]any {
	if !c.isAntigravity() || (method != "session/new" && method != "session/resume") {
		return nil
	}
	agMeta := map[string]any{
		"eagerMcpServers": []string{"intern"},
	}
	if c.usesAntigravitySystemPrompt() {
		agMeta["systemPrompt"] = map[string]any{
			"append": internInstructions,
		}
	}
	return map[string]any{
		"antigravity": agMeta,
	}
}

func (m *acpManager) openSession(ctx context.Context, conn *acpConn, method, sessionID string) (acpSessionState, error) {
	params := map[string]any{
		"cwd":        m.cwd,
		"mcpServers": m.mcpServersParam(),
	}
	if sessionID != "" {
		params["sessionId"] = sessionID
	}
	if meta := conn.sessionMeta(method); meta != nil {
		params["_meta"] = meta
	}
	callCtx, cancel := context.WithTimeout(ctx, acpSetupTimeout)
	defer cancel()
	raw, err := conn.call(callCtx, method, params)
	if err != nil {
		return acpSessionState{}, err
	}
	var state acpSessionState
	if err := json.Unmarshal(raw, &state); err != nil {
		return acpSessionState{}, fmt.Errorf("parse acp %s result: %w", method, err)
	}
	if sessionID != "" {
		state.SessionID = sessionID
	}
	if state.SessionID == "" {
		return acpSessionState{}, fmt.Errorf("acp %s returned no sessionId: %s", method, raw)
	}
	return state, nil
}

func (m *acpManager) markLoaded(sessionID string) {
	m.connMu.Lock()
	m.loaded[sessionID] = true
	m.connMu.Unlock()
}

func (m *acpManager) saveSession(threadKey, sessionID string, ev QueueEvent) error {
	return m.sessions.Put(threadKey, sessionRecord{
		SessionID:    sessionID,
		ChannelID:    ev.ChannelID,
		ThreadRootID: ev.ThreadRootID,
		Cwd:          m.cwd,
		LastUsed:     time.Now().Unix(),
	})
}

func (m *acpManager) configureSession(ctx context.Context, conn *acpConn, state acpSessionState) error {
	for _, want := range []struct{ category, value string }{
		{"mode", m.daemon.cfg.ACPMode},
		{"model", m.daemon.cfg.ACPModel},
		{"thought_level", m.daemon.cfg.ACPThoughtLevel},
	} {
		if want.value == "" {
			continue
		}
		method, params, err := sessionSettingCall(state, want.category, want.value)
		if err != nil {
			return err
		}
		if method == "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, acpSetupTimeout)
		raw, err := conn.call(callCtx, method, params)
		cancel()
		if err != nil {
			return fmt.Errorf("apply acp_%s %q: %w", want.category, want.value, err)
		}
		if method == "session/set_config_option" {
			state.applyConfigUpdate(raw)
		}
	}
	return nil
}

func sessionSettingCall(state acpSessionState, category, value string) (method string, params map[string]any, err error) {
	if category == "mode" && strings.EqualFold(value, "none") {
		return "", nil, nil
	}
	for _, opt := range state.ConfigOptions {
		if opt.Category != category && opt.ID != category {
			continue
		}
		if opt.CurrentValue == value {
			return "", nil, nil
		}
		return "session/set_config_option", map[string]any{
			"sessionId": state.SessionID,
			"configId":  opt.ID,
			"value":     value,
		}, nil
	}
	if category == "mode" && state.Modes != nil {
		if state.Modes.CurrentModeID == value {
			return "", nil, nil
		}
		return "session/set_mode", map[string]any{
			"sessionId": state.SessionID,
			"modeId":    value,
		}, nil
	}
	return "", nil, fmt.Errorf("acp agent offers no %s setting; remove acp_%s from the intern config", category, category)
}

func (m *acpManager) handleEvent(ctx context.Context, threadKey string, ev QueueEvent) {
	_, retry, err := m.daemon.ensureReaction(ev.MessageID, pickupReaction)
	if err != nil {
		m.daemon.logger.Printf("pickup react failed (msg=%d): %v", ev.MessageID, err)
	}
	typingCtx, stopTyping := context.WithCancel(ctx)
	defer stopTyping()
	go m.typingLoop(typingCtx, ev.ChannelID)

	turn := &activeTurn{threadKey: threadKey, event: ev}
	err = m.runTurn(ctx, turn, retry)
	if err == nil || ctx.Err() != nil {
		return
	}
	m.daemon.logger.Printf("acp turn failed (%s seq=%d): %v", threadKey, ev.Seq, err)
	if noticeErr := m.daemon.postFailureNotice(turn, err); noticeErr != nil {
		m.daemon.logger.Printf("failure notice not posted (%s): %v", threadKey, noticeErr)
	}
}

func (m *acpManager) runTurn(ctx context.Context, turn *activeTurn, retry bool) error {
	ev := turn.event
	conn, sessionID, fresh, err := m.acquireSession(ctx, turn.threadKey, ev)
	if err != nil {
		return err
	}
	turn.sessionID = sessionID
	m.turnsMu.Lock()
	m.byThreadKey[turn.threadKey] = turn
	m.bySessionID[sessionID] = turn
	m.turnsMu.Unlock()
	defer func() {
		m.turnsMu.Lock()
		delete(m.byThreadKey, turn.threadKey)
		delete(m.bySessionID, sessionID)
		m.turnsMu.Unlock()
	}()

	text := m.buildPrompt(ev, fresh, fresh && !conn.usesAntigravitySystemPrompt())
	if retry {
		text += "\nThis EVENT is a retry after intern restarted. Finish it without repeating messages you already sent.\n"
	}
	stopReason, err := m.prompt(ctx, conn, turn, text)
	if err != nil {
		return err
	}
	if !turn.hasResponded() {
		if err := m.postFinalMessage(ctx, conn, turn, stopReason); err != nil {
			return err
		}
	}
	return m.saveSession(turn.threadKey, sessionID, ev)
}

func (m *acpManager) prompt(ctx context.Context, conn *acpConn, turn *activeTurn, text string) (string, error) {
	turn.endText()
	start := time.Now()
	raw, err := conn.call(ctx, "session/prompt", map[string]any{
		"sessionId": turn.sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": text}},
	})
	if ctx.Err() != nil {
		if err := conn.notify("session/cancel", map[string]any{"sessionId": turn.sessionID}); err != nil {
			m.daemon.logger.Printf("acp session/cancel %s failed: %v", turn.sessionID, err)
		}
		return "", ctx.Err()
	}
	if err != nil {
		return "", err
	}
	var res acpPromptResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("parse acp session/prompt result: %w", err)
	}
	m.daemon.logger.Printf("acp turn finished (thread=%s, %s, stop=%s, tokens=%d)",
		turn.threadKey, time.Since(start).Round(time.Millisecond), res.StopReason, res.Usage.TotalTokens)
	return res.StopReason, nil
}

func (m *acpManager) postFinalMessage(ctx context.Context, conn *acpConn, turn *activeTurn, stopReason string) error {
	text := turn.assistantText()
	if text == "" || stopReason == "cancelled" {
		return turn.stopError(stopReason)
	}
	blocked := m.daemon.checkContent(turn.event.ChannelID, text)
	if blocked != nil {
		m.daemon.logger.Printf("fallback reply blocked (%s): %v; prompting rewrite", turn.threadKey, blocked)
		if _, err := m.prompt(ctx, conn, turn, fmt.Sprintf(
			"Your previous reply was not posted because: %v. Rewrite it cleanly and send it with intern_reply (turn=%s).",
			blocked, turn.threadKey)); err != nil {
			return err
		}
		if turn.hasResponded() {
			return nil
		}
		text = turn.assistantText()
	}
	_, err := m.daemon.postTurnReply(turn, text, "")
	return err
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

func (m *acpManager) buildPrompt(ev QueueEvent, isFresh, includeInstructions bool) string {
	var b strings.Builder
	if includeInstructions {
		b.WriteString("INSTRUCTIONS\n" + internInstructions + "\nEND INSTRUCTIONS\n\n")
	}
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
	fmt.Fprintf(&b, "EVENT %s #%d turn=%s channel=%d(%q) scope=%s msg=%d",
		ev.Kind, ev.Seq, threadKeyForEvent(ev), ev.ChannelID, ev.ChannelName, scope, ev.MessageID)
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
		MessageID     string `json:"messageId"`
		Content       struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(params.Update, &update); err != nil && update.SessionUpdate == "" {
		m.daemon.logger.Printf("acp sent invalid session/update: %v", err)
		return
	}
	switch update.SessionUpdate {
	case "agent_message_chunk":
		if update.Content.Text != "" {
			turn.appendText(update.MessageID, update.Content.Text)
		}
	case "tool_call":
		turn.endText()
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
	if isInternTool(params.ToolCall) {
		m.replyPermission(conn, msg.ID, params.Options, "allow_once", "allow_always")
		return
	}
	tool := params.ToolCall.label()
	m.daemon.logger.Printf("acp denied permission request for %s; allow it in the agent's own configuration", tool)
	if turn := m.activeTurnForSession(params.SessionID); turn != nil {
		turn.markDenied(tool)
	}
	m.replyPermission(conn, msg.ID, params.Options, "reject_once", "reject_always")
}

func (m *acpManager) replyPermission(conn *acpConn, id json.RawMessage, options []acpOption, kinds ...string) {
	outcome := map[string]any{"outcome": "cancelled"}
	if optionID := optionOfKind(options, kinds...); optionID != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": optionID}
	}
	if err := conn.replyResult(id, map[string]any{"outcome": outcome}); err != nil {
		m.daemon.logger.Printf("acp permission reply failed: %v", err)
	}
}

func optionOfKind(options []acpOption, kinds ...string) string {
	for _, kind := range kinds {
		for _, opt := range options {
			if opt.Kind == kind {
				return opt.OptionID
			}
		}
	}
	return ""
}

func (tc acpToolCall) label() string {
	for _, s := range []string{tc.Name, tc.Kind, tc.Title} {
		if s != "" {
			return s
		}
	}
	return "an unnamed tool"
}

func isKnownInternTool(name string) bool {
	return slices.ContainsFunc(mcpTools, func(t mcpTool) bool { return t.Name == name })
}

func isInternServerName(server string) bool {
	server = strings.TrimSpace(server)
	if strings.EqualFold(server, "intern") {
		return true
	}
	if rest, ok := strings.CutPrefix(strings.ToLower(server), "intern_"); ok && len(rest) >= 4 {
		for _, r := range rest {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
				return false
			}
		}
		return true
	}
	return false
}

func isInternCallMCPTool(tc acpToolCall) bool {
	if tc.Name != "call_mcp_tool" {
		return false
	}
	checkMap := func(m map[string]any) bool {
		srv, _ := m["ServerName"].(string)
		if !isInternServerName(srv) {
			return false
		}
		tool, _ := m["ToolName"].(string)
		return isKnownInternTool(strings.TrimSpace(tool))
	}
	if len(tc.Args) > 0 && checkMap(tc.Args) {
		return true
	}
	if len(tc.RawInput) > 0 {
		var raw map[string]any
		if json.Unmarshal(tc.RawInput, &raw) == nil && checkMap(raw) {
			return true
		}
	}
	return false
}

func isInternTool(tc acpToolCall) bool {
	if isInternCallMCPTool(tc) {
		return true
	}
	name := tc.Name
	if name == "" {
		name = tc.Title
	}
	for _, prefix := range []string{"mcp__intern__", "mcp_intern_", "intern/", "intern_intern_"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			name = "intern_" + strings.TrimPrefix(rest, "intern_")
			break
		}
	}
	return isKnownInternTool(name)
}
