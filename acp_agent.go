package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type MCPRole string

const (
	MCPRoleCoordinator MCPRole = "coordinator"
	MCPRoleWorker      MCPRole = "worker"
)

const coordinatorInstructions = CoordinatorContractHeader + `

Turn routing & IRVC tools:
- Every EVENT header carries turn=<id>. Pass that turn value to intern_reply, intern_upload, intern_react, intern_catchup, intern_history, intern_thread, worker_start, worker_send, worker_answer, and worker_stop.
- Reply with intern_reply(turn, body, mode?, thread_root_id?, reply_to?). On autonomous worker wakeups, pass thread_root_id or reply_to from the worker's origin when targeting a specific IRVC thread.
- Upload media with intern_upload(turn, path, caption?, mode?, thread_root_id?, reply_to?).
- Toggle reactions with intern_react(turn, reaction, message_id?).
- Everyone in chat sees each post immediately; never send a follow-up message just confirming you replied or uploaded.
- Autonomous wake turns that only dispatch more work (worker_start / worker_send) or answer a worker (worker_answer) stay quiet automatically—do not spam IRVC.
- Read worker outputs on demand via worker_read(worker, limit?, offset?); list with worker_list; search with worker_search.
- Use space_memory_write to maintain concise working memory in MEMORY.md and space_file_write/space_file_read for files/ deliverables.
- In scope=shared channels, never include local machine paths, hostnames, login names, or private operational details. Never print or ask for INTERN_IRVC_TOKEN.`

const coordinatorTurnRoutingNoWorkers = `Turn routing & IRVC tools:
- Every EVENT header carries turn=<id>. Pass that turn value to intern_reply, intern_upload, intern_react, intern_catchup, intern_history, and intern_thread.
- Reply with intern_reply(turn, body, mode?, thread_root_id?, reply_to?).
- Upload media with intern_upload(turn, path, caption?, mode?, thread_root_id?, reply_to?).
- Toggle reactions with intern_react(turn, reaction, message_id?).
- Everyone in chat sees each post immediately; never send a follow-up message just confirming you replied or uploaded.
- Use space_context and space_memory_write to maintain durable working memory in MEMORY.md, and space_file_write/space_file_read for files/.
- In scope=shared channels, never include local machine paths, hostnames, login names, or private operational details. Never print or ask for INTERN_IRVC_TOKEN.`

const coordinatorTurnRoutingNoWorkersChannel = `Turn routing & IRVC tools:
- Every EVENT header carries turn=<id>. Pass that turn value to intern_reply, intern_upload, intern_react, intern_catchup, intern_history, and intern_thread.
- Reply with intern_reply(turn, body). Replies post directly to the channel (no threads or reply-to links).
- Upload media with intern_upload(turn, path, caption?). Uploads post directly to the channel.
- Toggle reactions with intern_react(turn, reaction, message_id?).
- Everyone in chat sees each post immediately; never send a follow-up message just confirming you replied or uploaded.
- Use space_context and space_memory_write to maintain durable working memory in MEMORY.md, and space_file_write/space_file_read for files/.
- In scope=shared channels, never include local machine paths, hostnames, login names, or private operational details. Never print or ask for INTERN_IRVC_TOKEN.`

const coordinatorInstructionsChannel = CoordinatorContractHeader + `

Turn routing & IRVC tools:
- Every EVENT header carries turn=<id>. Pass that turn value to intern_reply, intern_upload, intern_react, intern_catchup, intern_history, intern_thread, worker_start, worker_send, worker_answer, and worker_stop.
- Reply with intern_reply(turn, body). Channel replies post directly to the channel (no threads or reply-to links).
- Upload media with intern_upload(turn, path, caption?). Channel uploads post directly to the channel.
- Toggle reactions with intern_react(turn, reaction, message_id?).
- Everyone in chat sees each post immediately; never send a follow-up message just confirming you replied or uploaded.
- Autonomous wake turns that only dispatch more work (worker_start / worker_send) or answer a worker (worker_answer) stay quiet automatically—do not spam IRVC.
- Read worker outputs on demand via worker_read(worker, limit?, offset?); list with worker_list; search with worker_search.
- Use space_memory_write to maintain concise working memory in MEMORY.md and space_file_write/space_file_read for files/ deliverables.
- In scope=shared channels, never include local machine paths, hostnames, login names, or private operational details. Never print or ask for INTERN_IRVC_TOKEN.`

func coordinatorInstructionsFor(workersEnabled bool, personaText string) string {
	return coordinatorInstructionsWithOptions(workersEnabled, personaText, "thread")
}

func coordinatorInstructionsWithOptions(workersEnabled bool, personaText, replyMode string) string {
	persona := strings.TrimSpace(personaText)
	channelMode := strings.EqualFold(strings.TrimSpace(replyMode), "channel")
	if workersEnabled {
		base := coordinatorInstructions
		if channelMode {
			base = coordinatorInstructionsChannel
		}
		if persona == "" {
			return base
		}
		return base + "\n\n## Persona\n" + persona
	}
	routing := coordinatorTurnRoutingNoWorkers
	if channelMode {
		routing = coordinatorTurnRoutingNoWorkersChannel
	}
	if persona == "" {
		return coordinatorContractHeaderNoWorkers + "\n\n" + routing
	}
	return persona + "\n\n" + coordinatorContractHeaderPersonaNoWorkers + "\n\n" + routing
}

const workerInstructions = `You are a delegated intern worker running in an isolated workspace.
Prompts arrive from the Space coordinator, NOT directly from the human user.
Execute the requested coding, analysis, or shell work thoroughly inside your workspace, then end your turn with a concise summary of findings, changes, and verification results.
You have read-only Space and skill tools: space_context(memory_offset?, memory_limit?), space_file_read(path, offset?, limit?), skill_list(), and skill_load(name, file?).
If you are genuinely blocked on a requirement or decision, call worker_ask(question, choices?) and end your turn immediately—the Space coordinator will answer in your next turn.
You do not post directly to irvc chat and cannot spawn sub-workers.`

// acpTurnRecorder captures streaming text and permission denials for a single ACP turn.
type acpTurnRecorder struct {
	mu            sync.Mutex
	textBuf       strings.Builder
	textMessageID string
	textEnded     bool
	deniedTool    string
}

func (r *acpTurnRecorder) appendText(messageID, chunk string) {
	r.mu.Lock()
	if r.textEnded || messageID != r.textMessageID {
		r.textBuf.Reset()
		r.textEnded = false
		r.textMessageID = messageID
	}
	r.textBuf.WriteString(chunk)
	r.mu.Unlock()
}

func (r *acpTurnRecorder) endText() {
	r.mu.Lock()
	r.textEnded = true
	r.mu.Unlock()
}

func (r *acpTurnRecorder) assistantText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(r.textBuf.String())
}

func (r *acpTurnRecorder) markDenied(tool string) {
	r.mu.Lock()
	r.deniedTool = tool
	r.mu.Unlock()
}

func (r *acpTurnRecorder) denied() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deniedTool
}

// acpAgentProc owns a dedicated ACP subprocess for a single Space Coordinator or Worker.
type acpAgentProc struct {
	role       MCPRole
	agentKey   string
	spaceID    string
	workerID   string
	cwd        string
	spaceDir   string
	configPath string
	exePath    string
	mcpToken   string
	cfg        Config
	logger     *log.Logger

	mu         sync.Mutex
	conn       *acpConn
	sessionID  string
	loaded     bool
	lastUsed   time.Time
	activeRec  *acpTurnRecorder
	turnCancel context.CancelFunc
}

func newACPAgentProc(role MCPRole, agentKey, spaceID, workerID, cwd, spaceDir, configPath, exePath, mcpToken string, cfg Config, logger *log.Logger) *acpAgentProc {
	return &acpAgentProc{
		role:       role,
		agentKey:   agentKey,
		spaceID:    spaceID,
		workerID:   workerID,
		cwd:        cwd,
		spaceDir:   spaceDir,
		configPath: configPath,
		exePath:    exePath,
		mcpToken:   mcpToken,
		cfg:        cfg,
		logger:     logger,
		lastUsed:   time.Now(),
	}
}

func (p *acpAgentProc) systemPromptText() string {
	if p.role == MCPRoleWorker {
		return workerInstructions
	}
	return coordinatorInstructionsWithOptions(p.cfg.workersEnabled(), p.cfg.PersonaText, p.cfg.replyMode())
}

func (p *acpAgentProc) mcpServersParam() []map[string]any {
	args := []string{}
	if strings.TrimSpace(p.configPath) != "" {
		args = append(args, "--config", p.configPath)
	}
	args = append(args,
		"--socket", p.cfg.SocketPath,
		"--state-dir", p.cfg.StateDir,
		"mcp",
		"--role", string(p.role),
		"--space", p.spaceID,
	)
	if p.workerID != "" {
		args = append(args, "--worker", p.workerID)
	}
	env := []map[string]any{}
	if p.mcpToken != "" {
		env = append(env, map[string]any{
			"name":  "INTERN_MCP_TOKEN",
			"value": p.mcpToken,
		})
	}
	servers := []map[string]any{
		{
			"name":    "intern",
			"command": p.exePath,
			"args":    args,
			"env":     env,
		},
	}
	if p.role == MCPRoleCoordinator {
		for _, extra := range p.cfg.ExtraMCPServers {
			extraArgs := slices.Clone(extra.Args)
			if extraArgs == nil {
				extraArgs = []string{}
			}
			extraEnv := make([]map[string]any, 0, len(extra.Env))
			if len(extra.Env) > 0 {
				keys := make([]string, 0, len(extra.Env))
				for k := range extra.Env {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					extraEnv = append(extraEnv, map[string]any{
						"name":  k,
						"value": extra.Env[k],
					})
				}
			}
			servers = append(servers, map[string]any{
				"name":    extra.Name,
				"command": extra.Command,
				"args":    extraArgs,
				"env":     extraEnv,
			})
		}
	}
	return servers
}

func acpCommandForRole(role MCPRole, baseCmd []string) []string {
	cmd := slices.Clone(baseCmd)
	if len(cmd) < 2 {
		return cmd
	}
	if !strings.EqualFold(filepath.Base(cmd[0]), "agy") || cmd[1] != "acp" {
		return cmd
	}
	hasFlag := func(flagName string) bool {
		prefix := flagName + "="
		for _, arg := range cmd[2:] {
			if arg == flagName || strings.HasPrefix(arg, prefix) {
				return true
			}
		}
		return false
	}
	if !hasFlag("--include-default-customizations") {
		cmd = append(cmd, "--include-default-customizations=false")
	}
	if role == MCPRoleCoordinator && !hasFlag("--cli_dir_name") {
		cmd = append(cmd, "--cli_dir_name", "intern-coordinator")
	}
	return cmd
}

func (p *acpAgentProc) ensureConnLocked(ctx context.Context) (*acpConn, error) {
	if p.conn != nil && p.conn.alive() {
		return p.conn, nil
	}
	if p.conn != nil {
		p.conn.close()
		p.conn = nil
	}
	p.loaded = false

	cmd := acpCommandForRole(p.role, p.cfg.ACPCommand)
	conn, err := startACPConn(cmd, p.cwd, p.logger, p.handleRequest, p.handleNotify)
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
			"version": "2.0.0",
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
	p.conn = conn
	return conn, nil
}

func (p *acpAgentProc) sessionMeta(conn *acpConn, method string) map[string]any {
	if !conn.isAntigravity() || (method != "session/new" && method != "session/resume") {
		return nil
	}
	agMeta := map[string]any{
		"eagerMcpServers": []string{"intern"},
	}
	if conn.usesAntigravitySystemPrompt() {
		agMeta["systemPrompt"] = map[string]any{
			"append": p.systemPromptText(),
		}
	}
	return map[string]any{
		"antigravity": agMeta,
	}
}

func (p *acpAgentProc) openSession(ctx context.Context, conn *acpConn, method, sessionID string) (acpSessionState, error) {
	params := map[string]any{
		"cwd":        p.cwd,
		"mcpServers": p.mcpServersParam(),
	}
	if sessionID != "" {
		params["sessionId"] = sessionID
	}
	if meta := p.sessionMeta(conn, method); meta != nil {
		params["_meta"] = meta
	}
	timeout := acpSetupTimeout
	if sessionID != "" {
		timeout = acpRestoreTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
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

// effectiveModeForRole enforces the structural boundary for the Space Coordinator:
// when running AGY with default acp_mode="auto", the coordinator runs in "default" mode
// so shell commands and outside-Space edits require permission (and are structurally denied).
func effectiveModeForRole(role MCPRole, configuredMode string, isAGY bool, state acpSessionState) string {
	mode := strings.TrimSpace(configuredMode)
	if role == MCPRoleCoordinator && isAGY && strings.EqualFold(mode, "auto") {
		if sessionSupportsMode(state, "default") {
			return "default"
		}
	}
	return mode
}

func sessionSupportsMode(state acpSessionState, want string) bool {
	if state.Modes != nil && state.Modes.CurrentModeID == want {
		return true
	}
	for _, opt := range state.ConfigOptions {
		if opt.Category == "mode" || opt.ID == "mode" {
			if s, ok := opt.CurrentValue.(string); ok && s == want {
				return true
			}
			// AGY always offers "default" when it exposes a mode config option.
			return true
		}
	}
	return state.Modes != nil
}

func (p *acpAgentProc) configureSession(ctx context.Context, conn *acpConn, state acpSessionState) error {
	mode := effectiveModeForRole(p.role, p.cfg.ACPMode, conn.isAntigravity(), state)
	for _, want := range []struct{ category, value string }{
		{"mode", mode},
		{"model", p.cfg.ACPModel},
		{"thought_level", p.cfg.ACPThoughtLevel},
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

// AcquireSession lazily starts the dedicated ACP subprocess and loads/resumes or creates a session.
func (p *acpAgentProc) AcquireSession(ctx context.Context, savedSessionID string) (sessionID string, fresh bool, needsPlainInstructions bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	conn, err := p.ensureConnLocked(ctx)
	if err != nil {
		return "", false, false, err
	}
	if savedSessionID != "" && p.loaded && p.sessionID == savedSessionID {
		p.lastUsed = time.Now()
		return p.sessionID, false, false, nil
	}
	if savedSessionID != "" {
		if method := conn.restoreMethod(); method != "" {
			state, restoreErr := p.openSession(ctx, conn, method, savedSessionID)
			if restoreErr == nil {
				if err := p.configureSession(ctx, conn, state); err != nil {
					return "", false, false, err
				}
				p.sessionID = savedSessionID
				p.loaded = true
				p.lastUsed = time.Now()
				p.logger.Printf("acp restored session %s with %s (%s)", savedSessionID, method, p.agentKey)
				return savedSessionID, false, false, nil
			}
			if ctx.Err() != nil {
				return "", false, false, ctx.Err()
			}
			p.logger.Printf("acp %s %s failed (%v); creating new session (%s)", method, savedSessionID, restoreErr, p.agentKey)
			// Restart the subprocess if session/resume failed or timed out so a wedged
			// restore request cannot block the fallback session/new call.
			p.conn.close()
			p.conn = nil
			p.loaded = false
			conn, err = p.ensureConnLocked(ctx)
			if err != nil {
				return "", false, false, err
			}
		}
	}

	state, err := p.openSession(ctx, conn, "session/new", "")
	if err != nil {
		p.conn.close()
		p.conn = nil
		p.loaded = false
		return "", false, false, err
	}
	if err := p.configureSession(ctx, conn, state); err != nil {
		return "", false, false, err
	}
	p.sessionID = state.SessionID
	p.loaded = true
	p.lastUsed = time.Now()
	p.logger.Printf("acp started session %s (%s)", state.SessionID, p.agentKey)
	return state.SessionID, true, !conn.usesAntigravitySystemPrompt(), nil
}

// Prompt sends a prompt to the loaded session, capturing assistant text and permission denials.
func (p *acpAgentProc) Prompt(ctx context.Context, text string) (stopReason, assistantText, deniedTool string, err error) {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	rec := &acpTurnRecorder{}
	p.mu.Lock()
	conn := p.conn
	sessionID := p.sessionID
	p.activeRec = rec
	p.turnCancel = cancel
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.activeRec = nil
		p.turnCancel = nil
		p.lastUsed = time.Now()
		p.mu.Unlock()
	}()

	if conn == nil || sessionID == "" {
		return "", "", "", fmt.Errorf("acp session not initialized for %s", p.agentKey)
	}

	start := time.Now()
	raw, err := conn.call(turnCtx, "session/prompt", map[string]any{
		"sessionId": sessionID,
		"prompt":    []map[string]any{{"type": "text", "text": text}},
	})
	if turnCtx.Err() != nil {
		if cerr := conn.notify("session/cancel", map[string]any{"sessionId": sessionID}); cerr != nil {
			p.logger.Printf("acp session/cancel %s failed: %v", sessionID, cerr)
		}
		return "cancelled", rec.assistantText(), rec.denied(), turnCtx.Err()
	}
	if err != nil {
		return "", rec.assistantText(), rec.denied(), err
	}
	var res acpPromptResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", rec.assistantText(), rec.denied(), fmt.Errorf("parse acp session/prompt result: %w", err)
	}
	p.logger.Printf("acp turn finished (%s, %s, stop=%s, tokens=%d)",
		p.agentKey, time.Since(start).Round(time.Millisecond), res.StopReason, res.Usage.TotalTokens)
	return res.StopReason, rec.assistantText(), rec.denied(), nil
}

// CancelActive cancels any in-flight turn on this agent process.
func (p *acpAgentProc) CancelActive() {
	p.mu.Lock()
	cancel := p.turnCancel
	conn := p.conn
	sessionID := p.sessionID
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if conn != nil && conn.alive() && sessionID != "" {
		_ = conn.notify("session/cancel", map[string]any{"sessionId": sessionID})
	}
}

func (p *acpAgentProc) IsBusy() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.activeRec != nil
}

func (p *acpAgentProc) Alive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conn != nil && p.conn.alive()
}

func (p *acpAgentProc) LastUsed() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastUsed
}

func (p *acpAgentProc) SessionID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessionID
}

type acpProcSnapshot struct {
	PID       int
	Role      MCPRole
	SpaceID   string
	WorkerID  string
	StartedAt time.Time
	LastUsed  time.Time
	Busy      bool
}

func (p *acpAgentProc) ProcSnapshot() (acpProcSnapshot, bool) {
	if !p.mu.TryLock() {
		return acpProcSnapshot{}, false
	}
	defer p.mu.Unlock()
	if p.conn == nil || !p.conn.alive() {
		return acpProcSnapshot{}, false
	}
	return acpProcSnapshot{
		PID:       p.conn.pid(),
		Role:      p.role,
		SpaceID:   p.spaceID,
		WorkerID:  p.workerID,
		StartedAt: p.conn.startedAt,
		LastUsed:  p.lastUsed,
		Busy:      p.activeRec != nil,
	}, true
}

// CloseIdle closes the ACP session cleanly via session/close (if supported) and shuts down the subprocess.
func (p *acpAgentProc) CloseIdle(ctx context.Context) {
	p.mu.Lock()
	conn := p.conn
	sessionID := p.sessionID
	loaded := p.loaded
	p.conn = nil
	p.loaded = false
	p.sessionID = ""
	p.mu.Unlock()

	if conn == nil {
		return
	}
	if conn.alive() && loaded && sessionID != "" && conn.caps.SessionCapabilities.Close != nil {
		closeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if _, err := conn.call(closeCtx, "session/close", map[string]any{"sessionId": sessionID}); err != nil {
			p.logger.Printf("acp session/close %s failed: %v", sessionID, err)
		}
		cancel()
	}
	conn.close()
	if sessionID != "" {
		p.logger.Printf("acp closed idle session %s (%s)", sessionID, p.agentKey)
	}
}

// Close cancels any active turn and shuts down the ACP subprocess immediately.
func (p *acpAgentProc) Close() {
	p.CancelActive()
	p.mu.Lock()
	conn := p.conn
	p.conn = nil
	p.loaded = false
	p.mu.Unlock()
	if conn != nil {
		conn.close()
	}
}

func (p *acpAgentProc) handleNotify(msg acpMessage) {
	if msg.Method != "session/update" {
		return
	}
	var params acpUpdateParams
	if json.Unmarshal(msg.Params, &params) != nil {
		return
	}
	p.mu.Lock()
	rec := p.activeRec
	p.mu.Unlock()
	if rec == nil {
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
		p.logger.Printf("acp sent invalid session/update: %v", err)
		return
	}
	switch update.SessionUpdate {
	case "agent_message_chunk":
		if update.Content.Text != "" {
			rec.appendText(update.MessageID, update.Content.Text)
		}
	case "tool_call":
		rec.endText()
	}
}

func (p *acpAgentProc) handleRequest(msg acpMessage) {
	p.mu.Lock()
	conn := p.conn
	rec := p.activeRec
	p.mu.Unlock()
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
	if allowed, allowAlways := isAllowedPermissionForRoleWithConfig(p.role, params.ToolCall, p.spaceDir, p.cfg); allowed {
		if allowAlways {
			replyACPPermission(conn, p.logger, msg.ID, params.Options, "allow_once", "allow_always")
		} else {
			// Path-scoped coordinator file tools must never be granted allow_always.
			replyACPPermission(conn, p.logger, msg.ID, params.Options, "allow_once")
		}
		return
	}
	tool := params.ToolCall.label()
	p.logger.Printf("acp denied permission request for %s (%s)", tool, p.agentKey)
	if rec != nil {
		rec.markDenied(tool)
	}
	replyACPPermission(conn, p.logger, msg.ID, params.Options, "reject_once", "reject_always")
}

func replyACPPermission(conn *acpConn, logger *log.Logger, id json.RawMessage, options []acpOption, kinds ...string) {
	outcome := map[string]any{"outcome": "cancelled"}
	if optionID := optionOfKind(options, kinds...); optionID != "" {
		outcome = map[string]any{"outcome": "selected", "optionId": optionID}
	}
	if err := conn.replyResult(id, map[string]any{"outcome": outcome}); err != nil && logger != nil {
		logger.Printf("acp permission reply failed: %v", err)
	}
}

// isAllowedPermissionForRole enforces tool and filesystem permission boundaries per role.
// Returns (allowed, allowAlways). Path-scoped file tools always return allowAlways=false.
func isAllowedPermissionForRole(role MCPRole, tc acpToolCall, spaceDir string) (allowed bool, allowAlways bool) {
	return isAllowedPermissionForRoleWithConfig(role, tc, spaceDir, Config{})
}

func isAllowedPermissionForRoleWithConfig(role MCPRole, tc acpToolCall, spaceDir string, cfg Config) (allowed bool, allowAlways bool) {
	if isRoleMCPToolWithConfig(tc, role, cfg) {
		return true, true
	}
	if role == MCPRoleCoordinator && spaceDir != "" {
		if isAllowedCoordinatorSpaceFileTool(tc, spaceDir) {
			return true, false
		}
	}
	return false, false
}

func isToolInRole(name string, role MCPRole) bool {
	return isToolInRoleWithWorkers(name, role, true)
}

func isToolInRoleWithWorkers(name string, role MCPRole, workersEnabled bool) bool {
	tools := toolsForRoleWithWorkers(role, workersEnabled)
	return slices.ContainsFunc(tools, func(t mcpTool) bool { return t.Name == name })
}

func isSkillMCPToolName(name string) bool {
	return name == "skill_list" || name == "skill_load"
}

func isValidMCPToolName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func matchesMCPServerName(candidate, configured string) bool {
	candidate = strings.TrimSpace(candidate)
	configured = strings.TrimSpace(configured)
	if candidate == "" || configured == "" {
		return false
	}
	if strings.EqualFold(candidate, configured) {
		return true
	}
	lowCand := strings.ToLower(candidate)
	lowCfg := strings.ToLower(configured)
	if rest, ok := strings.CutPrefix(lowCand, lowCfg+"_"); ok && len(rest) >= 4 {
		for _, r := range rest {
			if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')) {
				return false
			}
		}
		return true
	}
	return false
}

func isExtraMCPServerName(candidate string, extras []MCPServerConfig) bool {
	for _, srv := range extras {
		if matchesMCPServerName(candidate, srv.Name) {
			return true
		}
	}
	return false
}

func isExtraMCPToolName(name string, extras []MCPServerConfig) bool {
	if name == "" || len(extras) == 0 {
		return false
	}
	lowName := strings.ToLower(name)
	for _, srv := range extras {
		lowSrv := strings.ToLower(strings.TrimSpace(srv.Name))
		if lowSrv == "" {
			continue
		}
		prefixes := []string{
			"mcp__" + lowSrv + "__",
			"mcp_" + lowSrv + "_",
			lowSrv + "/",
		}
		if flatSrv := strings.ReplaceAll(lowSrv, "-", "_"); flatSrv != lowSrv {
			prefixes = append(prefixes, "mcp__"+flatSrv+"__", "mcp_"+flatSrv+"_")
		}
		for _, prefix := range prefixes {
			if strings.HasPrefix(lowName, prefix) {
				tool := name[len(prefix):]
				if isValidMCPToolName(tool) {
					return true
				}
			}
		}
	}
	return false
}

func isRoleMCPTool(tc acpToolCall, role MCPRole) bool {
	return isRoleMCPToolWithConfig(tc, role, Config{})
}

func isRoleMCPToolWithConfig(tc acpToolCall, role MCPRole, cfg Config) bool {
	if strings.EqualFold(strings.TrimSpace(tc.Kind), "execute") {
		return false
	}
	workersEnabled := cfg.workersEnabled()
	if tc.Name == "call_mcp_tool" {
		checkMap := func(m map[string]any) bool {
			srv, _ := m["ServerName"].(string)
			tool, _ := m["ToolName"].(string)
			tool = strings.TrimSpace(tool)
			if isInternServerName(srv) {
				return isToolInRoleWithWorkers(tool, role, workersEnabled)
			}
			if role == MCPRoleCoordinator && isExtraMCPServerName(srv, cfg.ExtraMCPServers) {
				return isValidMCPToolName(tool)
			}
			return false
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

	fromTitle := false
	name := tc.Name
	if name == "" {
		name = tc.Title
		fromTitle = true
	}
	if name == "" {
		return false
	}
	if isToolInRoleWithWorkers(name, role, workersEnabled) {
		if fromTitle && isSkillMCPToolName(name) {
			return false
		}
		return true
	}
	for _, prefix := range []string{"mcp__intern__", "mcp_intern_", "intern/", "intern_"} {
		if rest, ok := strings.CutPrefix(name, prefix); ok {
			if isToolInRoleWithWorkers(rest, role, workersEnabled) {
				if fromTitle && isSkillMCPToolName(rest) {
					return false
				}
				return true
			}
			// Handle older mcp_intern_reply -> intern_reply form for intern_* tools.
			if isToolInRoleWithWorkers("intern_"+strings.TrimPrefix(rest, "intern_"), role, workersEnabled) {
				return true
			}
		}
	}
	if role == MCPRoleCoordinator && isExtraMCPToolName(name, cfg.ExtraMCPServers) {
		return true
	}
	return false
}

var (
	readFileToolNames  = []string{"read_file", "view_file", "list_dir", "read", "ls"}
	writeFileToolNames = []string{"write_file", "edit_file", "write_to_file", "replace_file_content", "multi_replace_file_content", "write", "edit"}
)

func isAllowedCoordinatorSpaceFileTool(tc acpToolCall, spaceDir string) bool {
	name := strings.ToLower(strings.TrimSpace(tc.Name))
	isRead := slices.Contains(readFileToolNames, name)
	isWrite := slices.Contains(writeFileToolNames, name)
	if !isRead && !isWrite {
		return false
	}
	paths, ok := extractAllToolPaths(tc)
	if !ok || len(paths) == 0 {
		return false
	}
	absSpace, err := filepath.Abs(spaceDir)
	if err != nil {
		return false
	}
	realSpace, err := filepath.EvalSymlinks(absSpace)
	if err != nil {
		return false
	}
	agentsPath := filepath.Join(realSpace, "AGENTS.md")

	for _, pathVal := range paths {
		realTarget, err := resolveRawToolPath(realSpace, pathVal)
		if err != nil {
			return false
		}
		if !isPathWithinDir(realTarget, realSpace) {
			return false
		}
		// Never allow editing AGENTS.md (checked against symlink-resolved path) or the Space root itself.
		if isWrite && (realTarget == agentsPath || realTarget == realSpace) {
			return false
		}
	}
	return true
}

// resolveRawToolPath resolves pathVal relative to realSpace without lexically collapsing ".."
// before symlinks are resolved. Every existing component is resolved via EvalSymlinks before
// any subsequent ".." is applied, and ".." after a non-existent component fails closed.
func resolveRawToolPath(realSpace, pathVal string) (string, error) {
	if strings.ContainsRune(pathVal, 0) {
		return "", errors.New("path contains NUL byte")
	}
	if strings.TrimSpace(pathVal) == "" {
		return "", errors.New("path is empty")
	}
	cur := realSpace
	if filepath.IsAbs(pathVal) {
		cur = string(filepath.Separator)
	}
	parts := strings.FieldsFunc(pathVal, func(r rune) bool {
		return r == '/' || r == '\\'
	})
	var suffix []string
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(suffix) > 0 {
				return "", errors.New("cannot traverse .. through non-existent path component")
			}
			cur = filepath.Dir(cur)
			continue
		}
		if len(suffix) > 0 {
			suffix = append(suffix, part)
			continue
		}
		next := filepath.Join(cur, part)
		_, err := os.Lstat(next)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				suffix = append(suffix, part)
				continue
			}
			return "", err
		}
		realNext, err := filepath.EvalSymlinks(next)
		if err != nil {
			return "", err
		}
		cur = realNext
	}
	for _, s := range suffix {
		cur = filepath.Join(cur, s)
	}
	return filepath.Clean(cur), nil
}

func isPathLikeKey(k string) bool {
	low := strings.ToLower(strings.TrimSpace(k))
	switch low {
	case "path", "targetfile", "target_file", "filepath", "file_path",
		"directorypath", "directory_path", "dir", "directory", "file",
		"source", "src", "dest", "destination", "paths", "files",
		"uri", "cwd", "workdir", "root":
		return true
	}
	return strings.Contains(low, "path") || strings.Contains(low, "file") || strings.HasSuffix(low, "dir")
}

// extractAllToolPaths extracts every path-like value across both Args and RawInput
// (including nested objects/arrays), preventing multi-key and nested-key bypasses.
func extractAllToolPaths(tc acpToolCall) ([]string, bool) {
	var out []string
	ok := true
	var collect func(m map[string]any)
	collect = func(m map[string]any) {
		for k, v := range m {
			if !isPathLikeKey(k) {
				switch nested := v.(type) {
				case map[string]any:
					collect(nested)
				case []any:
					for _, elem := range nested {
						if sub, isMap := elem.(map[string]any); isMap {
							collect(sub)
						}
					}
				}
				continue
			}
			switch val := v.(type) {
			case string:
				if s := strings.TrimSpace(val); s != "" {
					out = append(out, s)
				}
			case []any:
				for _, elem := range val {
					if s, isStr := elem.(string); isStr {
						if trimmed := strings.TrimSpace(s); trimmed != "" {
							out = append(out, trimmed)
						}
					} else {
						ok = false
					}
				}
			case []string:
				for _, s := range val {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						out = append(out, trimmed)
					}
				}
			case bool, nil:
				// Boolean flags like EmptyFile are not filesystem paths.
			default:
				ok = false
			}
		}
	}
	if len(tc.Args) > 0 {
		collect(tc.Args)
	}
	if len(tc.RawInput) > 0 {
		var raw map[string]any
		if err := json.Unmarshal(tc.RawInput, &raw); err != nil {
			return nil, false
		}
		collect(raw)
	}
	return out, ok
}
