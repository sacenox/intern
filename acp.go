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
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type acpOptions struct {
	ConfigPath string
	Command    []string
	Cwd        string
	Model      string
	Mode       string
	Channel    string
	SessionID  string
	NewSession bool
	NoContext  bool
	TimeoutSec int
}

type acpToolMeta struct {
	started time.Time
	tool    string
	cmd     string
	cwd     string
}

type acpSessionRecord struct {
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	UpdatedAt string `json:"updatedAt"`
}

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

type acpToolUpdate struct {
	SessionUpdate string          `json:"sessionUpdate"`
	ToolCallID    string          `json:"toolCallId"`
	Name          string          `json:"name"`
	Kind          string          `json:"kind"`
	Title         string          `json:"title"`
	Status        string          `json:"status"`
	Args          map[string]any  `json:"args"`
	RawInput      json.RawMessage `json:"rawInput"`
	RawOutput     json.RawMessage `json:"rawOutput"`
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
	cmd.Env = append(envWithout(os.Environ(), "INTERN_IRVC_TOKEN", "INTERN_ACP"), "INTERN_ACP=1")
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

func runACP(cfg Config, client *DaemonClient, opts acpOptions) error {
	cwd := strings.TrimSpace(opts.Cwd)
	if cwd == "" {
		cwd = strings.TrimSpace(cfg.ReposDir)
	}
	if cwd == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("resolve cwd: %w", err)
		}
		cwd = wd
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return fmt.Errorf("resolve cwd %s: %w", cwd, err)
	}
	opts.Cwd = absCwd

	logger := log.New(os.Stderr, "", log.LstdFlags)
	if !socketListening(cfg.SocketPath) {
		rd, err := startDaemon(cfg)
		if err != nil {
			return err
		}
		defer func() { _ = rd.Close() }()
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	runner := &acpRunner{
		cfg:     cfg,
		client:  client.withSource("acp"),
		opts:    opts,
		logger:  logger,
		exePath: resolveSelfExecutable(),
	}
	return runner.run(ctx)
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

type acpRunner struct {
	cfg             Config
	client          *DaemonClient
	opts            acpOptions
	logger          *log.Logger
	exePath         string
	runCtx          context.Context
	conn            *acpConn
	sessionID       string
	primed          bool
	toolStarts      sync.Map
	currentEventSeq atomic.Int64
	traceCh         chan TraceEntry
	traceDone       chan struct{}
}

type batchEventRef struct {
	Seq          int64
	ChannelID    int64
	MessageID    int64
	ThreadRootID int64
	Scope        string
}

func (r *acpRunner) sessionFilePath() string {
	return filepath.Join(r.cfg.StateDir, "acp_session.json")
}

func (r *acpRunner) loadSavedSession() string {
	if r.opts.NewSession {
		return ""
	}
	if strings.TrimSpace(r.opts.SessionID) != "" {
		return strings.TrimSpace(r.opts.SessionID)
	}
	raw, err := os.ReadFile(r.sessionFilePath())
	if err != nil {
		return ""
	}
	var rec acpSessionRecord
	if json.Unmarshal(raw, &rec) != nil {
		return ""
	}
	if rec.Cwd != "" && rec.Cwd != r.opts.Cwd {
		return ""
	}
	return strings.TrimSpace(rec.SessionID)
}

func (r *acpRunner) saveSession(id string) {
	if strings.TrimSpace(id) == "" {
		return
	}
	_ = os.MkdirAll(r.cfg.StateDir, 0o700)
	rec := acpSessionRecord{
		SessionID: id,
		Cwd:       r.opts.Cwd,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	tmp := r.sessionFilePath() + ".tmp"
	if os.WriteFile(tmp, raw, 0o600) == nil {
		_ = os.Rename(tmp, r.sessionFilePath())
	}
}

func (r *acpRunner) mcpServersParam() []map[string]any {
	args := []string{}
	if strings.TrimSpace(r.opts.ConfigPath) != "" {
		args = append(args, "--config", r.opts.ConfigPath)
	}
	args = append(args, "--socket", r.cfg.SocketPath, "--state-dir", r.cfg.StateDir, "mcp")
	return []map[string]any{
		{
			"name":    "intern",
			"command": r.exePath,
			"args":    args,
			"env":     []any{},
		},
	}
}

func (r *acpRunner) ensureSession(ctx context.Context) error {
	if r.conn != nil && r.conn.alive() && r.sessionID != "" {
		return nil
	}
	if r.conn != nil {
		r.conn.close()
		r.conn = nil
	}
	conn, err := startACPConn(ctx, r.opts.Command, r.opts.Cwd, r.logger, r.handleRequest, r.handleNotify)
	if err != nil {
		return err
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
		return err
	}

	mcpServers := r.mcpServersParam()
	savedID := r.sessionID
	if savedID == "" {
		savedID = r.loadSavedSession()
	}
	loaded := false
	if savedID != "" {
		loadCtx, loadCancel := context.WithTimeout(ctx, 20*time.Second)
		_, loadErr := conn.call(loadCtx, "session/load", map[string]any{
			"sessionId":  savedID,
			"cwd":        r.opts.Cwd,
			"mcpServers": mcpServers,
		})
		loadCancel()
		if loadErr == nil {
			r.sessionID = savedID
			r.primed = true
			loaded = true
			r.logger.Printf("intern acp resumed session %s (cwd=%s)", savedID, r.opts.Cwd)
		} else {
			r.logger.Printf("intern acp session/load %s failed (%v); creating new session", savedID, loadErr)
		}
	}
	if !loaded {
		newCtx, newCancel := context.WithTimeout(ctx, 20*time.Second)
		raw, newErr := conn.call(newCtx, "session/new", map[string]any{
			"cwd":        r.opts.Cwd,
			"mcpServers": mcpServers,
		})
		newCancel()
		if newErr != nil {
			conn.close()
			return newErr
		}
		var res struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(raw, &res); err != nil || strings.TrimSpace(res.SessionID) == "" {
			conn.close()
			return fmt.Errorf("acp session/new returned invalid sessionId: %s", string(raw))
		}
		r.sessionID = res.SessionID
		r.primed = false
		r.saveSession(res.SessionID)
		r.logger.Printf("intern acp started session %s (cwd=%s)", res.SessionID, r.opts.Cwd)
	}

	if mode := strings.TrimSpace(r.opts.Mode); mode != "" && !strings.EqualFold(mode, "none") {
		modeCtx, modeCancel := context.WithTimeout(ctx, 10*time.Second)
		_, modeErr := conn.call(modeCtx, "session/set_mode", map[string]any{
			"sessionId": r.sessionID,
			"modeId":    mode,
		})
		modeCancel()
		if modeErr != nil {
			r.logger.Printf("intern acp set_mode %s failed: %v", mode, modeErr)
		}
	}
	if model := strings.TrimSpace(r.opts.Model); model != "" {
		setCtx, setCancel := context.WithTimeout(ctx, 10*time.Second)
		_, setErr := conn.call(setCtx, "session/set_model", map[string]any{
			"sessionId": r.sessionID,
			"modelId":   model,
		})
		setCancel()
		if setErr != nil {
			r.logger.Printf("intern acp set_model %s failed: %v", model, setErr)
		}
	}
	r.conn = conn
	return nil
}

func (r *acpRunner) run(ctx context.Context) error {
	r.runCtx = ctx
	r.traceCh = make(chan TraceEntry, 128)
	r.traceDone = make(chan struct{})
	go func() {
		defer close(r.traceDone)
		for entry := range r.traceCh {
			if r.client != nil {
				_ = r.client.RecordTrace(entry)
			}
		}
	}()
	defer func() {
		if r.conn != nil {
			r.conn.close()
		}
		close(r.traceCh)
		<-r.traceDone
	}()
	if err := r.ensureSession(ctx); err != nil {
		return err
	}

	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		var buf bytes.Buffer
		err := r.client.WatchContextOpts(ctx, true, r.opts.Channel, r.opts.NoContext, true, &buf)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			r.logger.Printf("intern acp watch error: %v (retrying in %s)", err, backoff)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			if backoff < 5*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		batch := strings.TrimSpace(buf.String())
		if batch == "" {
			continue
		}
		refs := parseBatchEvents(batch)
		seqs := make([]int64, 0, len(refs))
		for _, ref := range refs {
			seqs = append(seqs, ref.Seq)
		}
		if len(refs) > 0 {
			r.currentEventSeq.Store(refs[len(refs)-1].Seq)
		}

		var turnErr error
		for attempt := 0; attempt < 2; attempt++ {
			turnErr = r.handleEventBatch(ctx, batch)
			if turnErr == nil || ctx.Err() != nil {
				break
			}
			r.logger.Printf("intern acp turn error (attempt %d/2): %v", attempt+1, turnErr)
			if attempt == 0 {
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(time.Second):
				}
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if turnErr != nil {
			r.recordTraceAsync(TraceEntry{
				EventSeq: r.currentEventSeq.Load(),
				Source:   "acp",
				Category: "error",
				Kind:     "acp",
				Tool:     "session/prompt",
				Summary:  "acp turn failed: " + compactSingleLine(turnErr.Error(), 64),
				Status:   "error",
				Output:   turnErr.Error(),
			})
			if len(refs) > 0 && refs[len(refs)-1].ChannelID > 0 {
				last := refs[len(refs)-1]
				errMsg := "Failed to process this message (check intern logs)."
				if last.Scope == "private" {
					errMsg = "Failed to process this message in ACP: " + compactSingleLine(turnErr.Error(), 160)
				}
				_, _ = r.client.Reply(
					last.ChannelID,
					errMsg,
					last.MessageID,
					last.ThreadRootID,
				)
			}
		}
		if len(seqs) > 0 {
			if err := r.client.Ack(seqs); err != nil {
				r.logger.Printf("intern acp ack error: %v", err)
			}
		}
	}
}

func parseBatchEvents(batch string) []batchEventRef {
	var refs []batchEventRef
	for _, line := range strings.Split(batch, "\n") {
		if !strings.HasPrefix(line, "EVENT ") {
			continue
		}
		var ref batchEventRef
		for _, tok := range strings.Fields(line) {
			switch {
			case strings.HasPrefix(tok, "#") && ref.Seq == 0:
				if n, err := strconv.ParseInt(strings.TrimPrefix(tok, "#"), 10, 64); err == nil && n > 0 {
					ref.Seq = n
				}
			case strings.HasPrefix(tok, "channel="):
				raw := strings.TrimPrefix(tok, "channel=")
				if idx := strings.IndexByte(raw, '('); idx > 0 {
					raw = raw[:idx]
				}
				if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
					ref.ChannelID = n
				}
			case strings.HasPrefix(tok, "msg="):
				if n, err := strconv.ParseInt(strings.TrimPrefix(tok, "msg="), 10, 64); err == nil && n > 0 {
					ref.MessageID = n
				}
			case strings.HasPrefix(tok, "thread="):
				if n, err := strconv.ParseInt(strings.TrimPrefix(tok, "thread="), 10, 64); err == nil && n > 0 {
					ref.ThreadRootID = n
				}
			case strings.HasPrefix(tok, "scope="):
				ref.Scope = strings.TrimPrefix(tok, "scope=")
			}
		}
		if ref.Seq > 0 {
			refs = append(refs, ref)
		}
	}
	return refs
}

func (r *acpRunner) requestContext() context.Context {
	if r.runCtx != nil {
		return r.runCtx
	}
	return context.Background()
}

func (r *acpRunner) recordTraceAsync(entry TraceEntry) {
	if r.traceCh != nil {
		select {
		case r.traceCh <- entry:
			return
		default:
		}
	}
	if r.client != nil {
		_ = r.client.RecordTrace(entry)
	}
}

func (r *acpRunner) handleEventBatch(ctx context.Context, batch string) error {
	if err := r.ensureSession(ctx); err != nil {
		return err
	}
	prompt := buildACPPrompt(batch, !r.primed)
	start := time.Now()
	raw, err := r.conn.call(ctx, "session/prompt", map[string]any{
		"sessionId": r.sessionID,
		"prompt": []map[string]any{
			{"type": "text", "text": prompt},
		},
	})
	if err != nil {
		if !r.conn.alive() {
			r.conn = nil
		}
		return err
	}
	r.primed = true
	r.saveSession(r.sessionID)
	var res acpPromptResult
	if json.Unmarshal(raw, &res) == nil {
		r.logger.Printf("intern acp turn finished (%s, stop=%s, tokens=%d)",
			time.Since(start).Round(time.Millisecond), res.StopReason, res.Usage.TotalTokens)
	}
	return nil
}

func buildACPPrompt(batch string, includePreamble bool) string {
	if !includePreamble {
		return batch
	}
	return strings.Join([]string{
		"You are acting as intern over irvc in an ACP session driven by `intern acp`.",
		"Follow the `intern` skill for replying, threading, uploading evidence, approvals, `intern commit`, and `intern pr`.",
		"Do NOT run `intern watch`: `intern acp` delivers incoming chat events directly as turns.",
		"Plain text output is not posted to irvc: always respond via `intern_reply`, `intern_upload`, or `intern_react`, then end your turn.",
		"",
		batch,
	}, "\n")
}

func (r *acpRunner) handleRequest(msg acpMessage) {
	if msg.Method != "session/request_permission" {
		_ = r.conn.replyError(msg.ID, -32601, "method not supported: "+msg.Method)
		return
	}
	var params acpPermissionParams
	if err := json.Unmarshal(msg.Params, &params); err != nil {
		_ = r.conn.replyError(msg.ID, -32602, "invalid permission params: "+err.Error())
		return
	}
	allowID, denyID := pickACPOptions(params.Options)
	tool, cmd, reason, cwd := describeACPToolCall(params.ToolCall, r.opts.Cwd)

	if isInternMCPTool(tool) && allowID != "" {
		_ = r.replyACPOption(msg.ID, allowID)
		return
	}

	if r.cfg.EnforceGitTools && cmd != "" {
		if denyReason := blockedGitToolReason(cmd); denyReason != "" {
			r.recordTraceAsync(TraceEntry{
				Source:   "acp",
				Category: "error",
				Kind:     "approval",
				Tool:     tool,
				Summary:  "denied by enforce_git_tools: " + compactSingleLine(cmd, 64),
				Command:  cmd,
				Cwd:      cwd,
				Status:   "denied",
				Output:   denyReason,
			})
			_ = r.replyACPOption(msg.ID, denyID)
			return
		}
	}

	if cmd != "" && commandAutoAllowed(cmd, r.cfg.ApprovalAllow, r.cfg.ApprovalAsk) && allowID != "" {
		r.logger.Printf("intern acp auto-allowed %s by approval_allow", tool)
		_ = r.replyACPOption(msg.ID, allowID)
		return
	}

	res, err := r.client.ApproveContext(r.requestContext(), ApprovalRequest{
		Command:    cmd,
		Tool:       tool,
		Reason:     reason,
		Cwd:        cwd,
		Channel:    r.opts.Channel,
		TimeoutSec: r.opts.TimeoutSec,
	})
	if err != nil {
		r.logger.Printf("intern acp approval request failed (%v); denying %s", err, tool)
		_ = r.replyACPOption(msg.ID, denyID)
		return
	}
	if res.Status == "approved" && allowID != "" {
		r.logger.Printf("intern acp approved %s by @%s", tool, res.By)
		_ = r.replyACPOption(msg.ID, allowID)
		return
	}
	r.logger.Printf("intern acp denied %s (status=%s by=%s)", tool, res.Status, res.By)
	_ = r.replyACPOption(msg.ID, denyID)
}

func (r *acpRunner) replyACPOption(id json.RawMessage, optionID string) error {
	if optionID == "" {
		return r.conn.replyResult(id, map[string]any{
			"outcome": map[string]any{"outcome": "cancelled"},
		})
	}
	return r.conn.replyResult(id, map[string]any{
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
		switch strings.ToLower(strings.TrimSpace(opt.Kind)) {
		case "allow_once":
			if allowID == "" {
				allowID = id
			}
		case "reject_once":
			if denyID == "" {
				denyID = id
			}
		}
	}
	for _, opt := range options {
		id := opt.resolvedID()
		if id == "" {
			continue
		}
		kind := strings.ToLower(strings.TrimSpace(opt.Kind))
		name := strings.ToLower(strings.TrimSpace(opt.Name))
		if allowID == "" && (strings.Contains(kind, "allow") || strings.Contains(name, "allow")) {
			allowID = id
		}
		if denyID == "" && (strings.Contains(kind, "reject") || strings.Contains(kind, "deny") || strings.Contains(name, "deny") || strings.Contains(name, "reject")) {
			denyID = id
		}
	}
	return allowID, denyID
}

func isInternMCPTool(name string) bool {
	trimmed := strings.TrimSpace(name)
	for _, prefix := range []string{"mcp_intern_", "mcp__intern__", ""} {
		if prefix != "" && !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		base := strings.TrimPrefix(trimmed, prefix)
		for _, t := range mcpTools {
			if t.Name == base {
				return true
			}
		}
	}
	return false
}

func describeACPToolCall(tc acpToolCall, defaultCwd string) (tool, command, reason, cwd string) {
	tool = strings.TrimSpace(tc.Name)
	if tool == "" {
		tool = strings.TrimSpace(tc.Kind)
	}
	if tool == "" {
		tool = "tool_call"
	}
	args := tc.Args
	if len(args) == 0 && len(tc.RawInput) > 0 {
		_ = json.Unmarshal(tc.RawInput, &args)
	}
	command = extractCommandString(args)
	if command == "" {
		for _, k := range []string{"Path", "path", "file_path", "url", "URL"} {
			if v, ok := args[k].(string); ok && strings.TrimSpace(v) != "" {
				command = strings.TrimSpace(v)
				break
			}
		}
	}
	if command == "" {
		command = strings.TrimSpace(tc.Title)
	}
	if command == "" && len(tc.RawInput) > 0 {
		command = strings.TrimSpace(string(tc.RawInput))
	}
	if command == "" {
		command = tool
	}
	if s, ok := args["toolSummary"].(string); ok && strings.TrimSpace(s) != "" {
		reason = strings.TrimSpace(s)
	} else if t := strings.TrimSpace(tc.Title); t != "" && t != command {
		reason = t
	}
	if c, ok := args["Cwd"].(string); ok && strings.TrimSpace(c) != "" {
		cwd = strings.TrimSpace(c)
	} else if c, ok := args["cwd"].(string); ok && strings.TrimSpace(c) != "" {
		cwd = strings.TrimSpace(c)
	} else {
		cwd = defaultCwd
	}
	return tool, command, reason, cwd
}

func (r *acpRunner) handleNotify(msg acpMessage) {
	if msg.Method != "session/update" {
		return
	}
	var params acpUpdateParams
	if json.Unmarshal(msg.Params, &params) != nil {
		return
	}
	var upd acpToolUpdate
	if json.Unmarshal(params.Update, &upd) != nil {
		return
	}
	switch upd.SessionUpdate {
	case "tool_call":
		if upd.ToolCallID != "" {
			tc := acpToolCall{
				ToolCallID: upd.ToolCallID,
				Name:       upd.Name,
				Kind:       upd.Kind,
				Title:      upd.Title,
				Args:       upd.Args,
				RawInput:   upd.RawInput,
			}
			tool, cmd, _, cwd := describeACPToolCall(tc, r.opts.Cwd)
			r.toolStarts.Store(upd.ToolCallID, acpToolMeta{
				started: time.Now(),
				tool:    tool,
				cmd:     cmd,
				cwd:     cwd,
			})
		}
	case "tool_call_update":
		status := strings.ToLower(strings.TrimSpace(upd.Status))
		if status != "completed" && status != "failed" {
			return
		}
		var durMs int64
		var prev acpToolMeta
		var hasPrev bool
		if upd.ToolCallID != "" {
			if stored, ok := r.toolStarts.LoadAndDelete(upd.ToolCallID); ok {
				prev = stored.(acpToolMeta)
				hasPrev = true
				durMs = time.Since(prev.started).Milliseconds()
			}
		}
		tc := acpToolCall{
			ToolCallID: upd.ToolCallID,
			Name:       upd.Name,
			Kind:       upd.Kind,
			Title:      upd.Title,
			Args:       upd.Args,
			RawInput:   upd.RawInput,
		}
		tool, cmd, _, cwd := describeACPToolCall(tc, r.opts.Cwd)
		if hasPrev {
			if strings.TrimSpace(upd.Name) == "" && prev.tool != "" {
				tool = prev.tool
			}
			if len(upd.Args) == 0 && len(upd.RawInput) == 0 && strings.TrimSpace(upd.Title) == "" && prev.cmd != "" {
				cmd = prev.cmd
			}
			if prev.cwd != "" {
				cwd = prev.cwd
			}
		}
		if isInternMCPTool(tool) {
			return
		}
		outText, exitCode, respErr := parseHookResponse(upd.RawOutput)
		traceStatus := "ok"
		if status == "failed" || respErr != "" || (exitCode != nil && *exitCode != 0) {
			traceStatus = "error"
		}
		if exitCode == nil && respErr != "" {
			exitCode = parseExitCodeFromError(respErr)
		}
		if respErr != "" {
			if outText == "" {
				outText = respErr
			} else if !strings.Contains(outText, respErr) {
				outText = respErr + "\n" + outText
			}
		}
		r.recordTraceAsync(TraceEntry{
			EventSeq:   r.currentEventSeq.Load(),
			Source:     "acp",
			Tool:       tool,
			Command:    cmd,
			Cwd:        cwd,
			Status:     traceStatus,
			ExitCode:   exitCode,
			DurationMs: durMs,
			Output:     outText,
		})
	}
}
