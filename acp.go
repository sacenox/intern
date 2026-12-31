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

const (
	acpSetupTimeout         = 60 * time.Second
	acpRestoreTimeout       = 15 * time.Second
	acpCancelTimeout        = 5 * time.Second
	freshSessionRecentLimit = 15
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
	startedAt time.Time
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	writeMu   sync.Mutex
	nextID    atomic.Int64
	pendingMu sync.Mutex
	pending   map[string]chan acpMessage
	closed    bool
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
	cmd.Env = envWithout(os.Environ(), "INTERN_IRVC_TOKEN", "INTERN_MCP_TOKEN")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
		startedAt: time.Now(),
		stdin:     stdin,
		stdout:    stdout,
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
		c.closed = true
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
			if c.logger != nil {
				c.logger.Printf("acp sent invalid JSON: %v", err)
			}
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
	if c.closed {
		c.pendingMu.Unlock()
		if c.readErr != nil {
			return nil, fmt.Errorf("acp process closed before %s: %w", method, c.readErr)
		}
		return nil, fmt.Errorf("acp process closed before %s", method)
	}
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
	case <-c.done:
		c.pendingMu.Lock()
		delete(c.pending, key)
		c.pendingMu.Unlock()
		if c.readErr != nil {
			return nil, fmt.Errorf("acp process closed during %s: %w", method, c.readErr)
		}
		return nil, fmt.Errorf("acp process closed during %s", method)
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
	pid := 0
	if c.cmd != nil && c.cmd.Process != nil {
		pid = c.cmd.Process.Pid
	}
	signalGroup := func(sig syscall.Signal) {
		if pid <= 0 {
			return
		}
		if err := syscall.Kill(-pid, sig); err != nil {
			_ = c.cmd.Process.Signal(sig)
		}
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		select {
		case <-c.done:
			return
		case <-time.After(2 * time.Second):
			signalGroup(sig)
		}
	}
	if c.stdout != nil {
		_ = c.stdout.Close()
	}
	select {
	case <-c.done:
	case <-time.After(2 * time.Second):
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

func (c *acpConn) pid() int {
	if c == nil || c.cmd == nil || c.cmd.Process == nil {
		return 0
	}
	return c.cmd.Process.Pid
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
