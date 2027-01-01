package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var mentionRe = regexp.MustCompile(`(?:^|[^\w-])@([\w-]+)`)

type DaemonStatus struct {
	Connected       bool     `json:"connected"`
	IrvcURL         string   `json:"irvcUrl"`
	BotUser         string   `json:"botUser"`
	BotID           int64    `json:"botId"`
	ReposDir        string   `json:"reposDir"`
	UIURL           string   `json:"uiUrl,omitempty"`
	AllowedChannels []string `json:"allowedChannels,omitempty"`
	AllowedDMUsers  []string `json:"allowedDmUsers,omitempty"`
	Spaces          int      `json:"spaces"`
	Workers         int      `json:"workers"`
	ActiveWorkers   int      `json:"activeWorkers"`
	PendingInbox    int      `json:"pendingInbox"`
	Total           int      `json:"totalEvents"`
	Unread          int      `json:"unreadEvents"`
	Sessions        int      `json:"sessions"`
	LastError       string   `json:"lastError,omitempty"`
}

type mcpPrincipal struct {
	Role     MCPRole
	SpaceID  string
	WorkerID string
}

type Daemon struct {
	cfg        Config
	irvc       *IrvcClient
	store      *Store
	spaces     *SpaceManager
	habitats   *HabitatManager
	skills     *SkillManager
	runtime    *Runtime
	logger     *log.Logger
	localPaths []string
	hostname   string
	mu         sync.RWMutex
	connected  bool
	self       IrvcUser
	lastError  string
	channels   map[int64]IrvcChannel
	ws         *wsConn

	tokensMu sync.RWMutex
	tokens   map[string]mcpPrincipal

	uiHub *uiEventHub
	uiSrv *uiServer
}

func runDaemon(cfg Config, configPath string) error {
	if cfg.IrvcURL == "" {
		return errors.New("irvc_url is required: set INTERN_IRVC_URL, --irvc-url, or config.json")
	}
	if cfg.Token == "" {
		return errors.New("INTERN_IRVC_TOKEN is required in the environment")
	}
	store, err := openStore(cfg.StateDir)
	if err != nil {
		return err
	}
	defer store.Close()

	spaces := newSpaceManager(cfg.StateDir, cfg.ReposDir)
	habitats := newHabitatManager(cfg.StateDir, cfg.ReposDir, spaces)
	hostname, _ := os.Hostname()
	logger := log.New(os.Stderr, "", log.LstdFlags)
	skills := newSkillManager(cfg.SkillDirs, logger)
	_ = skills.Discover()
	privatePaths := make([]string, 0, 4+len(cfg.SkillDirs))
	privatePaths = append(privatePaths, cfg.ReposDir, cfg.StateDir, cfg.SocketPath, cfg.PersonaFile)
	privatePaths = append(privatePaths, cfg.SkillDirs...)
	d := &Daemon{
		cfg:        cfg,
		irvc:       newIrvcClient(cfg.IrvcURL, cfg.Token),
		store:      store,
		spaces:     spaces,
		habitats:   habitats,
		skills:     skills,
		logger:     logger,
		localPaths: localPrivatePaths(privatePaths...),
		hostname:   hostname,
		channels:   map[int64]IrvcChannel{},
		tokens:     map[string]mcpPrincipal{},
		uiHub:      newUIEventHub(250 * time.Millisecond),
	}
	d.runtime = newRuntime(d, store, spaces, habitats, configPath)

	var uiLn net.Listener
	if cfg.UIAddr != "" {
		uiSrv, lnUI, err := startUIServer(d, cfg.UIAddr)
		if err != nil {
			return err
		}
		d.uiSrv = uiSrv
		uiLn = lnUI
	}

	ln, err := listenUnix(cfg.SocketPath)
	if err != nil {
		if uiLn != nil {
			_ = uiLn.Close()
		}
		return err
	}
	defer func() {
		ln.Close()
		os.Remove(cfg.SocketPath)
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", d.handleStatus)
	mux.HandleFunc("GET /channels", d.handleChannels)
	mux.HandleFunc("GET /history", d.handleHistory)
	mux.HandleFunc("GET /catchup", d.handleCatchup)
	mux.HandleFunc("GET /thread", d.handleThread)
	mux.HandleFunc("POST /reply", d.handleReply)
	mux.HandleFunc("POST /react", d.handleReact)
	mux.HandleFunc("POST /upload", d.handleUpload)

	// Space & Worker endpoints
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

	// Read-only skills endpoints (accessible to both coordinator and worker tokens)
	mux.HandleFunc("GET /skills", d.handleSkillsList)
	mux.HandleFunc("GET /skills/load", d.handleSkillsLoad)

	srv := &http.Server{Handler: mux}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Populate bot identity before starting recovered Space turns so ensureReaction
	// knows our username immediately and never double-toggles pickup reactions.
	if me, err := d.irvc.Me(); err == nil {
		d.mu.Lock()
		d.self = me
		d.mu.Unlock()
	}

	if err := d.runtime.Start(ctx); err != nil {
		if uiLn != nil {
			_ = uiLn.Close()
		}
		d.Close()
		return err
	}
	if d.uiSrv != nil && uiLn != nil {
		logger.Printf("intern web UI listening on %s", d.uiSrv.URL())
		go func() {
			if err := d.uiSrv.Serve(uiLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Printf("intern web UI server error: %v", err)
			}
		}()
	}
	go d.connectLoop(ctx)
	go func() {
		<-ctx.Done()
		d.Close()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	logger.Printf("intern daemon listening on %s (irvc=%s, acp=%s)", cfg.SocketPath, cfg.IrvcURL, strings.Join(cfg.ACPCommand, " "))
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// Close gracefully stops the WebSocket loop, runtime actors, SSE streams, and local UI HTTP server.
func (d *Daemon) Close() {
	if d == nil {
		return
	}
	d.closeWS()
	if d.runtime != nil {
		d.runtime.Close()
	}
	if d.uiHub != nil {
		d.uiHub.Close()
	}
	if d.uiSrv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = d.uiSrv.Shutdown(shutCtx)
	}
}

func (d *Daemon) notifyUI(reason string) {
	if d == nil || d.uiHub == nil {
		return
	}
	d.uiHub.Notify(reason)
}

func (d *Daemon) recordGuardrailBlock(spaceID string, threadRootID int64, reason string) {
	if d == nil || d.store == nil || spaceID == "" {
		return
	}
	_ = d.store.RecordGuardrailBlock(spaceID, threadRootID, d.redactSecrets(reason))
	d.notifyUI("guardrail")
}

func (d *Daemon) redactSecrets(s string) string {
	if d == nil || s == "" {
		return s
	}
	if tok := strings.TrimSpace(d.cfg.Token); len(tok) >= 8 {
		s = strings.ReplaceAll(s, tok, "[REDACTED]")
	}
	d.tokensMu.RLock()
	for tok := range d.tokens {
		if len(tok) >= 8 {
			s = strings.ReplaceAll(s, tok, "[REDACTED]")
		}
	}
	d.tokensMu.RUnlock()
	return s
}

func (d *Daemon) issueMCPToken(role MCPRole, spaceID, workerID string) string {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	tok := hex.EncodeToString(raw[:])
	d.tokensMu.Lock()
	if d.tokens == nil {
		d.tokens = map[string]mcpPrincipal{}
	}
	d.tokens[tok] = mcpPrincipal{
		Role:     role,
		SpaceID:  spaceID,
		WorkerID: workerID,
	}
	d.tokensMu.Unlock()
	return tok
}

func (d *Daemon) revokeMCPToken(tok string) {
	if tok == "" {
		return
	}
	d.tokensMu.Lock()
	delete(d.tokens, tok)
	d.tokensMu.Unlock()
}

func listenUnix(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create socket dir: %w", err)
	}
	if _, err := os.Stat(path); err == nil {
		conn, err := net.DialTimeout("unix", path, 300*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil, fmt.Errorf("another intern daemon is already listening on %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("remove stale socket %s: %w", path, err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("chmod %s: %w", path, err)
	}
	return ln, nil
}

func (d *Daemon) setConnected(ok bool, errMsg string, ws *wsConn) {
	d.mu.Lock()
	d.connected = ok
	d.lastError = errMsg
	d.ws = ws
	d.mu.Unlock()
	d.notifyUI("connection")
}

func (d *Daemon) closeWS() {
	d.mu.Lock()
	ws := d.ws
	d.ws = nil
	d.connected = false
	d.mu.Unlock()
	if ws != nil {
		_ = ws.Close()
	}
	d.notifyUI("connection")
}

func (d *Daemon) connectLoop(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := d.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		if err != nil {
			d.setConnected(false, err.Error(), nil)
			d.logger.Printf("irvc disconnected: %v (retrying in %s)", err, backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}
}

func (d *Daemon) runOnce(ctx context.Context) error {
	me, err := d.irvc.Me()
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.self = me
	d.mu.Unlock()

	ws, err := d.irvc.DialWS()
	if err != nil {
		return err
	}
	defer func() {
		d.closeWS()
		_ = ws.Close()
	}()

	d.setConnected(true, "", ws)
	d.logger.Printf("connected to %s as @%s (id=%d)", d.cfg.IrvcURL, me.Username, me.ID)

	if err := d.catchUp(me); err != nil {
		d.logger.Printf("catch-up warning: %v", err)
	}

	stopPing := make(chan struct{})
	defer close(stopPing)
	go func() {
		ticker := time.NewTicker(20 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopPing:
				return
			case <-ctx.Done():
				_ = ws.Close()
				return
			case <-ticker.C:
				if err := ws.WriteText([]byte(`{"type":"ping"}`)); err != nil {
					_ = ws.Close()
					return
				}
			}
		}
	}()

	for {
		raw, err := ws.ReadText()
		if err != nil {
			return err
		}
		var ev IrvcWSEvent
		if err := json.Unmarshal(raw, &ev); err != nil {
			continue
		}
		d.handleWSEvent(me, ev)
	}
}

func (d *Daemon) refreshChannels() ([]IrvcChannel, error) {
	chs, err := d.irvc.Channels()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	m := make(map[int64]IrvcChannel, len(chs))
	for _, ch := range chs {
		m[ch.ID] = ch
	}
	d.channels = m
	d.mu.Unlock()
	return chs, nil
}

func (d *Daemon) lookupChannel(id int64) (IrvcChannel, bool) {
	d.mu.RLock()
	ch, ok := d.channels[id]
	d.mu.RUnlock()
	if ok {
		return ch, true
	}
	if _, err := d.refreshChannels(); err != nil {
		return IrvcChannel{}, false
	}
	d.mu.RLock()
	ch, ok = d.channels[id]
	d.mu.RUnlock()
	return ch, ok
}

func (d *Daemon) catchUp(me IrvcUser) error {
	chs, err := d.refreshChannels()
	if err != nil {
		return err
	}
	for _, ch := range chs {
		if d.cfg.allowsChannelOrDM(ch, ch.Name) {
			if _, err := d.runtime.EnsureSpace(ch); err != nil {
				d.logger.Printf("ensure space for channel %d(%s) failed: %v", ch.ID, ch.Name, err)
			}
		}
		if ch.Type != "dm" || ch.Unread <= 0 || len(d.cfg.AllowedDMUsers) == 0 {
			continue
		}
		msgs, _, err := d.irvc.Messages(ch.ID, 0)
		if err != nil {
			continue
		}
		var picked []IrvcMessage
		for i := len(msgs) - 1; i >= 0 && len(picked) < ch.Unread; i-- {
			if msgs[i].UserID != me.ID && !d.cfg.isIgnoredUser(msgs[i].Username) {
				picked = append(picked, msgs[i])
			}
		}
		for i := len(picked) - 1; i >= 0; i-- {
			d.enqueueMessage("dm", ch, picked[i])
		}
	}

	mentions, err := d.irvc.Mentions()
	if err != nil {
		return err
	}
	for i := len(mentions) - 1; i >= 0; i-- {
		m := mentions[i]
		if !m.Unread || m.Kind != "direct" || m.Message.UserID == me.ID || d.cfg.isIgnoredUser(m.Message.Username) {
			continue
		}
		kind := "mention"
		if m.Channel.Type == "dm" {
			kind = "dm"
		}
		d.enqueueMessage(kind, m.Channel, m.Message)
	}
	return nil
}

func (d *Daemon) handleWSEvent(me IrvcUser, ev IrvcWSEvent) {
	switch ev.Type {
	case "channel":
		if ev.Channel != nil {
			d.mu.Lock()
			d.channels[ev.Channel.ID] = *ev.Channel
			d.mu.Unlock()
			if d.cfg.allowsChannelOrDM(*ev.Channel, ev.Channel.Name) {
				_, _ = d.runtime.EnsureSpace(*ev.Channel)
			}
		}
	case "channel_delete":
		d.mu.Lock()
		delete(d.channels, ev.ChannelID)
		d.mu.Unlock()
	case "message":
		if ev.Message == nil || ev.Message.UserID == me.ID || d.cfg.isIgnoredUser(ev.Message.Username) {
			return
		}
		ch, ok := d.lookupChannel(ev.Message.ChannelID)
		if !ok {
			return
		}
		if d.store != nil && ev.Message.ThreadRootID > 0 && d.cfg.allowsChannelOrDM(ch, ev.Message.Username) {
			_, _ = d.runtime.EnsureSpace(ch)
			if err := d.store.NoteThreadActivity(ch.ID, ev.Message.ThreadRootID, ev.Message.ID); err != nil {
				d.logger.Printf("channel state error: %v", err)
			}
		}
		if ch.Type == "dm" {
			d.enqueueMessage("dm", ch, *ev.Message)
			return
		}
		if mentionsUser(ev.Message.Body, me.Username) {
			d.enqueueMessage("mention", ch, *ev.Message)
		}
	}
}

func mentionsUser(body, username string) bool {
	if strings.HasPrefix(body, "/me ") {
		return false
	}
	want := strings.ToLower(username)
	for _, m := range mentionRe.FindAllStringSubmatch(body, -1) {
		if strings.ToLower(m[1]) == want {
			return true
		}
	}
	return false
}

func (d *Daemon) enqueueMessage(kind string, ch IrvcChannel, msg IrvcMessage) {
	if !d.cfg.allowsEvent(kind, ch, msg.Username) {
		return
	}
	ev := QueueEvent{
		Kind:         kind,
		ChannelID:    ch.ID,
		ChannelType:  ch.Type,
		ChannelName:  ch.Name,
		Scope:        d.cfg.channelScope(ch),
		MessageID:    msg.ID,
		ReplyToID:    msg.ReplyToID,
		ThreadRootID: msg.ThreadRootID,
		Author:       msg.Username,
		Body:         msg.Body,
		CreatedAt:    msg.CreatedAt,
	}
	if err := d.runtime.EnqueueIRVCMessage(ch, ev); err != nil {
		d.logger.Printf("enqueue error: %v", err)
	}
}

func (d *Daemon) sendTyping(channelID int64) error {
	d.mu.RLock()
	ws := d.ws
	d.mu.RUnlock()
	if ws == nil {
		return errors.New("not connected to irvc")
	}
	payload, _ := json.Marshal(map[string]any{"type": "typing", "channelId": channelID})
	return ws.WriteText(payload)
}

func (d *Daemon) latestChannelMessageID(channelID int64) int64 {
	msgs, _, err := d.irvc.Messages(channelID, 0)
	if err != nil || len(msgs) == 0 {
		return 0
	}
	return msgs[len(msgs)-1].ID
}

func (d *Daemon) channelScopeByID(channelID int64) string {
	if ch, ok := d.lookupChannel(channelID); ok {
		return d.cfg.channelScope(ch)
	}
	if d.store != nil {
		if sp, ok, err := d.store.GetSpaceByChannel(channelID); err == nil && ok && sp.Scope != "" {
			return sp.Scope
		}
	}
	return "shared"
}

func (d *Daemon) checkContent(channelID int64, body string) error {
	scope := d.channelScopeByID(channelID)
	var secrets []string
	if d.cfg.Token != "" {
		secrets = append(secrets, d.cfg.Token)
	}
	d.tokensMu.RLock()
	for tok := range d.tokens {
		secrets = append(secrets, tok)
	}
	d.tokensMu.RUnlock()
	return checkOutboundContent(scope, body, secrets, d.localPaths, d.hostname)
}

func (d *Daemon) resolveSpaceTarget(turn *spaceTurn, mode string, explicitThreadRootID, explicitReplyToID int64) (replyTarget, error) {
	if d.cfg.replyMode() == "channel" && !turn.space.IsDM {
		return replyTarget{ChannelID: turn.space.ChannelID}, nil
	}
	ev, _, workStarted := turn.snapshotAnchor()
	if explicitThreadRootID > 0 || explicitReplyToID > 0 {
		return replyTarget{
			ChannelID:    turn.space.ChannelID,
			ThreadRootID: explicitThreadRootID,
			ReplyToID:    explicitReplyToID,
			StartedWork:  explicitThreadRootID > 0,
		}, nil
	}
	if ev.MessageID == 0 && ev.ThreadRootID == 0 {
		return replyTarget{ChannelID: turn.space.ChannelID}, nil
	}
	latestID := d.latestChannelMessageID(turn.space.ChannelID)
	return resolveReplyTargetWithPolicy(ev, workStarted, mode, latestID, d.cfg.replyMode())
}

func (d *Daemon) postSpaceTurnReply(turn *spaceTurn, body, mode string, explicitThreadRootID, explicitReplyToID int64) (IrvcMessage, error) {
	if d.cfg.replyMode() == "channel" && !turn.space.IsDM {
		explicitThreadRootID = 0
		explicitReplyToID = 0
	}
	dedupKey := fmt.Sprintf("%d:%d:%s", explicitThreadRootID, explicitReplyToID, strings.TrimSpace(body))
	if msg, ok := turn.alreadyPosted(dedupKey); ok {
		return msg, nil
	}
	if err := d.checkContent(turn.space.ChannelID, body); err != nil {
		_, threadRootID, _ := turn.originSnapshot()
		if explicitThreadRootID > 0 {
			threadRootID = explicitThreadRootID
		}
		d.recordGuardrailBlock(turn.space.SpaceID, threadRootID, err.Error())
		return IrvcMessage{}, err
	}
	target, err := d.resolveSpaceTarget(turn, mode, explicitThreadRootID, explicitReplyToID)
	if err != nil {
		return IrvcMessage{}, err
	}
	msg, err := d.irvc.SendMessage(target.ChannelID, body, target.ReplyToID, target.ThreadRootID)
	if err != nil {
		return IrvcMessage{}, err
	}
	d.recordPosted(msg)
	turn.markReplied(target.StartedWork, target.ThreadRootID)
	turn.notePosted(dedupKey, msg)
	return msg, nil
}

func (d *Daemon) recordPosted(msg IrvcMessage) {
	if err := d.irvc.MarkRead(msg.ChannelID); err != nil {
		d.logger.Printf("mark channel %d read failed: %v", msg.ChannelID, err)
	}
	if d.store != nil {
		if err := d.store.MarkSeen(msg.ChannelID, msg.ID, msg.CreatedAt); err != nil {
			d.logger.Printf("channel state error: %v", err)
		}
	}
}

func (d *Daemon) postSpaceFailureNotice(turn *spaceTurn, cause error) error {
	body := fmt.Sprintf("I could not finish this request: %v", cause)
	var fromAgent agentError
	exposesAgent := errors.As(cause, &fromAgent) && d.channelScopeByID(turn.space.ChannelID) == "shared"
	if exposesAgent || d.checkContent(turn.space.ChannelID, body) != nil {
		body = "I could not finish this request: the agent reported an error. Details are in the intern daemon log."
	}
	_, err := d.postSpaceTurnReply(turn, body, "", 0, 0)
	return err
}

const pickupReaction = "👍"

func (d *Daemon) ensureReaction(messageID int64, reaction string) (msg IrvcMessage, existed bool, err error) {
	d.mu.RLock()
	self := d.self.Username
	d.mu.RUnlock()
	if self == "" && d.irvc != nil {
		if me, merr := d.irvc.Me(); merr == nil {
			d.mu.Lock()
			d.self = me
			d.mu.Unlock()
			self = me.Username
		}
	}
	msg, err = d.irvc.ToggleReaction(messageID, reaction)
	if err != nil {
		return IrvcMessage{}, false, err
	}
	if self != "" && slices.Contains(msg.Reactions[reaction], self) {
		return msg, false, nil
	}
	msg, err = d.irvc.ToggleReaction(messageID, reaction)
	return msg, true, err
}

// --- HTTP API Helpers & Bearer Token Auth ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// authenticateMCPRequest validates the per-agent Bearer token, fails closed with 403 on
// missing/invalid tokens, rejects any header mismatch against token claims, and verifies
// worker-to-space ownership for worker principals.
func (d *Daemon) authenticateMCPRequest(r *http.Request) (mcpPrincipal, error) {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	tok, ok := strings.CutPrefix(auth, "Bearer ")
	tok = strings.TrimSpace(tok)
	if !ok || tok == "" {
		return mcpPrincipal{}, errors.New("forbidden: missing bearer token")
	}
	d.tokensMu.RLock()
	p, exists := d.tokens[tok]
	d.tokensMu.RUnlock()
	if !exists {
		return mcpPrincipal{}, errors.New("forbidden: invalid bearer token")
	}
	if hdrRole := strings.ToLower(strings.TrimSpace(r.Header.Get(roleHeader))); hdrRole != "" && hdrRole != string(p.Role) {
		return mcpPrincipal{}, errors.New("forbidden: role header does not match token")
	}
	if hdrSpace := strings.TrimSpace(r.Header.Get(spaceHeader)); hdrSpace != "" && hdrSpace != p.SpaceID {
		return mcpPrincipal{}, errors.New("forbidden: space header does not match token")
	}
	if hdrWorker := strings.TrimSpace(r.Header.Get(workerHeader)); hdrWorker != "" && hdrWorker != p.WorkerID {
		return mcpPrincipal{}, errors.New("forbidden: worker header does not match token")
	}
	if p.Role == MCPRoleWorker {
		if p.WorkerID == "" || p.SpaceID == "" {
			return mcpPrincipal{}, errors.New("forbidden: invalid worker principal")
		}
		if d.store == nil {
			return mcpPrincipal{}, errors.New("forbidden: store unavailable")
		}
		w, err := d.store.GetWorker(p.WorkerID)
		if err != nil || w.SpaceID != p.SpaceID || w.State == WorkerStateArchived {
			return mcpPrincipal{}, errors.New("forbidden: worker does not belong to this Space or is archived")
		}
	}
	return p, nil
}

func (d *Daemon) requireCoordinator(r *http.Request) (mcpPrincipal, error) {
	p, err := d.authenticateMCPRequest(r)
	if err != nil {
		return mcpPrincipal{}, err
	}
	if p.Role != MCPRoleCoordinator {
		return mcpPrincipal{}, errors.New("forbidden: this endpoint is restricted to the Space coordinator")
	}
	return p, nil
}

func (d *Daemon) resolveSpaceFromPrincipal(p mcpPrincipal, r *http.Request) (SpaceRecord, *spaceTurn, error) {
	turnID := strings.TrimSpace(r.Header.Get(turnHeader))
	if p.Role == MCPRoleCoordinator {
		if turn, err := d.runtime.activeSpaceTurn(p.SpaceID, turnID); err == nil {
			return turn.space, turn, nil
		} else if turnID != "" {
			return SpaceRecord{}, nil, err
		}
	}
	if p.SpaceID == "" {
		return SpaceRecord{}, nil, errors.New("space context is required")
	}
	sp, err := d.store.GetSpace(p.SpaceID)
	if err != nil {
		return SpaceRecord{}, nil, fmt.Errorf("unknown space %q", p.SpaceID)
	}
	return sp, nil, nil
}

func (d *Daemon) turnFromCoordinatorRequest(r *http.Request) (*spaceTurn, int, error) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		return nil, http.StatusForbidden, err
	}
	turnID := strings.TrimSpace(r.Header.Get(turnHeader))
	turn, err := d.runtime.activeSpaceTurn(p.SpaceID, turnID)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	return turn, http.StatusOK, nil
}

// --- Existing IRVC HTTP Endpoints (Scoped to Space) ---

func (d *Daemon) handleStatus(w http.ResponseWriter, _ *http.Request) {
	d.mu.RLock()
	st := DaemonStatus{
		Connected:       d.connected,
		IrvcURL:         d.cfg.IrvcURL,
		BotUser:         d.self.Username,
		BotID:           d.self.ID,
		ReposDir:        d.cfg.ReposDir,
		AllowedChannels: d.cfg.AllowedChannels,
		AllowedDMUsers:  d.cfg.AllowedDMUsers,
		LastError:       d.lastError,
	}
	d.mu.RUnlock()
	if d.uiSrv != nil {
		st.UIURL = d.uiSrv.URL()
	}
	if d.store != nil {
		if stats, err := d.store.Stats(); err == nil {
			st.Spaces = stats.Spaces
			st.Workers = stats.TotalWorkers
			st.ActiveWorkers = stats.ActiveWorkers
			st.PendingInbox = stats.PendingInbox
			st.Total = stats.TotalEvents
			st.Unread = stats.UnreadEvents
			st.Sessions = stats.Sessions
		}
	}
	writeJSON(w, http.StatusOK, st)
}

func (d *Daemon) handleChannels(w http.ResponseWriter, r *http.Request) {
	if _, err := d.requireCoordinator(r); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	chs, err := d.refreshChannels()
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	allowed := make([]IrvcChannel, 0, len(chs))
	for _, ch := range chs {
		if d.cfg.allowsChannelOrDM(ch, ch.Name) {
			allowed = append(allowed, ch)
		}
	}
	writeJSON(w, http.StatusOK, allowed)
}

func (d *Daemon) resolveSpaceChannelParam(r *http.Request, explicit int64) (int64, int, error) {
	turn, status, err := d.turnFromCoordinatorRequest(r)
	if err != nil {
		return 0, status, err
	}
	if explicit <= 0 || explicit == turn.space.ChannelID {
		return turn.space.ChannelID, http.StatusOK, nil
	}
	return 0, http.StatusForbidden, fmt.Errorf("channel %d does not belong to this Space (%s, channel %d)", explicit, turn.space.SpaceID, turn.space.ChannelID)
}

func (d *Daemon) handleHistory(w http.ResponseWriter, r *http.Request) {
	rawCh, _ := strconv.ParseInt(r.URL.Query().Get("channel"), 10, 64)
	chID, status, err := d.resolveSpaceChannelParam(r, rawCh)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if limit <= 0 {
		if since > 0 {
			limit = d.cfg.contextMaxMessages()
		} else {
			limit = 30
		}
	}
	if limit > 500 {
		limit = 500
	}
	msgs, _, hasMore, _, err := fetchMessagesPaginated(d.irvc, chID, before, since, limit)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if msgs == nil {
		msgs = []IrvcMessage{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "hasMore": hasMore})
}

func (d *Daemon) handleCatchup(w http.ResponseWriter, r *http.Request) {
	rawCh, _ := strconv.ParseInt(r.URL.Query().Get("channel"), 10, 64)
	chID, status, err := d.resolveSpaceChannelParam(r, rawCh)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	opts := catchupOpts{
		ChannelID: chID,
		Peek:      r.URL.Query().Get("peek") == "1" || r.URL.Query().Get("peek") == "true",
	}
	if rawSince := strings.TrimSpace(r.URL.Query().Get("since")); rawSince != "" {
		sinceID, err := strconv.ParseInt(rawSince, 10, 64)
		if err != nil || sinceID < 0 {
			writeErr(w, http.StatusBadRequest, errors.New("since must be a non-negative integer"))
			return
		}
		opts.SinceID = sinceID
		opts.HasExplicitSince = true
	}
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 {
			writeErr(w, http.StatusBadRequest, errors.New("limit must be a positive integer"))
			return
		}
		if limit > 500 {
			limit = 500
		}
		opts.Limit = limit
	}
	res, err := d.catchUpChannel(opts)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (d *Daemon) handleThread(w http.ResponseWriter, r *http.Request) {
	turn, status, err := d.turnFromCoordinatorRequest(r)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	ev, _, _ := turn.snapshotAnchor()
	msgID, _ := strconv.ParseInt(r.URL.Query().Get("message"), 10, 64)
	if msgID <= 0 {
		msgID = ev.ThreadRootID
	}
	if msgID <= 0 {
		msgID = ev.MessageID
	}
	root, replies, err := d.irvc.Thread(msgID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if root.ChannelID != turn.space.ChannelID {
		writeErr(w, http.StatusForbidden, fmt.Errorf("thread %d does not belong to this Space's channel", msgID))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"root": root, "replies": replies})
}

func (d *Daemon) handleReply(w http.ResponseWriter, r *http.Request) {
	turn, status, err := d.turnFromCoordinatorRequest(r)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	var req struct {
		ChannelID    int64  `json:"channelId,omitempty"`
		Body         string `json:"body"`
		Mode         string `json:"mode,omitempty"`
		ThreadRootID int64  `json:"threadRootId,omitempty"`
		ReplyToID    int64  `json:"replyToId,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Body) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("body is required"))
		return
	}
	if req.ChannelID != 0 && req.ChannelID != turn.space.ChannelID {
		writeErr(w, http.StatusForbidden, fmt.Errorf("channel %d does not belong to this Space (%s, channel %d)",
			req.ChannelID, turn.space.SpaceID, turn.space.ChannelID))
		return
	}
	msg, err := d.postSpaceTurnReply(turn, req.Body, req.Mode, req.ThreadRootID, req.ReplyToID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, msg)
}

func (d *Daemon) handleReact(w http.ResponseWriter, r *http.Request) {
	turn, status, err := d.turnFromCoordinatorRequest(r)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	var req struct {
		MessageID int64  `json:"messageId,omitempty"`
		Reaction  string `json:"reaction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	reaction, err := normalizeReaction(req.Reaction)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ev, _, _ := turn.snapshotAnchor()
	msgID := req.MessageID
	if msgID <= 0 {
		msgID = ev.MessageID
	}
	if msgID <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("message_id is required"))
		return
	}
	// Verify explicit message_id belongs to this Space's channel (matching handleThread).
	if msgID != ev.MessageID {
		root, _, terr := d.irvc.Thread(msgID)
		if terr != nil {
			writeErr(w, http.StatusBadGateway, terr)
			return
		}
		if root.ChannelID != turn.space.ChannelID {
			writeErr(w, http.StatusForbidden, fmt.Errorf("message %d does not belong to this Space's channel", msgID))
			return
		}
	}
	var msg IrvcMessage
	if msgID == ev.MessageID && reaction == pickupReaction {
		msg, _, err = d.ensureReaction(msgID, reaction)
	} else {
		msg, err = d.irvc.ToggleReaction(msgID, reaction)
	}
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	turn.markReacted()
	writeJSON(w, http.StatusOK, msg)
}

func (d *Daemon) handleUpload(w http.ResponseWriter, r *http.Request) {
	turn, status, err := d.turnFromCoordinatorRequest(r)
	if err != nil {
		writeErr(w, status, err)
		return
	}
	var req struct {
		ChannelID    int64  `json:"channelId,omitempty"`
		Path         string `json:"path"`
		Caption      string `json:"caption,omitempty"`
		Mode         string `json:"mode,omitempty"`
		ThreadRootID int64  `json:"threadRootId,omitempty"`
		ReplyToID    int64  `json:"replyToId,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}
	if req.ChannelID != 0 && req.ChannelID != turn.space.ChannelID {
		writeErr(w, http.StatusForbidden, fmt.Errorf("channel %d does not belong to this Space (%s, channel %d)",
			req.ChannelID, turn.space.SpaceID, turn.space.ChannelID))
		return
	}
	resolvedPath, err := d.runtime.resolveUploadPath(turn.space.SpaceID, req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// Pre-check caption and filename before uploading media to IRVC.
	previewBody := fmt.Sprintf("![%s](media)", filepath.Base(resolvedPath))
	if caption := strings.TrimSpace(req.Caption); caption != "" {
		previewBody = caption + "\n" + previewBody
	}
	if err := d.checkContent(turn.space.ChannelID, previewBody); err != nil {
		_, threadRootID, _ := turn.originSnapshot()
		if req.ThreadRootID > 0 {
			threadRootID = req.ThreadRootID
		}
		d.recordGuardrailBlock(turn.space.SpaceID, threadRootID, err.Error())
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	target, err := d.resolveSpaceTarget(turn, req.Mode, req.ThreadRootID, req.ReplyToID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}

	mediaURL, err := d.irvc.Upload(resolvedPath)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	body := fmt.Sprintf("![%s](%s)", filepath.Base(resolvedPath), mediaURL)
	if caption := strings.TrimSpace(req.Caption); caption != "" {
		body = caption + "\n" + body
	}
	if err := d.checkContent(turn.space.ChannelID, body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	msg, err := d.irvc.SendMessage(target.ChannelID, body, target.ReplyToID, target.ThreadRootID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	d.recordPosted(msg)
	turn.markReplied(target.StartedWork, target.ThreadRootID)
	writeJSON(w, http.StatusOK, map[string]any{"url": mediaURL, "message": msg})
}

// --- Space Endpoints ---

func (d *Daemon) handleSpaceContext(w http.ResponseWriter, r *http.Request) {
	p, err := d.authenticateMCPRequest(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	sp, _, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("memory_offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("memory_limit"))
	mem, memBytes, memTrunc, memWarn, err := d.spaces.ReadMemory(sp.SpaceID, offset, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	files, err := d.spaces.ListSpaceFiles(sp.SpaceID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	info := SpaceInfo{
		SpaceID:     sp.SpaceID,
		ChannelID:   sp.ChannelID,
		ChannelName: sp.ChannelName,
		IsDM:        sp.IsDM,
		Scope:       sp.Scope,
		InputsRev:   sp.InputsRev,
	}
	resp := map[string]any{
		"space":           info,
		"brief":           RenderSpaceBrief(info, files),
		"memory":          mem,
		"memoryBytes":     memBytes,
		"memoryTruncated": memTrunc,
		"files":           files,
	}
	if p.Role == MCPRoleCoordinator && d.cfg.workersEnabled() {
		resp["repos"] = DiscoverRepos(d.cfg.ReposDir)
	}
	if memWarn != "" {
		resp["memoryWarning"] = memWarn
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleSpaceMemoryWrite(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	sp, turn, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Content string `json:"content"`
		Mode    string `json:"mode,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	total, warn, err := d.spaces.WriteMemory(sp.SpaceID, req.Content, req.Mode)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if turn != nil {
		turn.markHousekeeping()
	}
	d.notifyUI("memory")
	resp := map[string]any{
		"bytes": total,
	}
	if warn != "" {
		resp["warning"] = warn
	}
	writeJSON(w, http.StatusOK, resp)
}

func (d *Daemon) handleSpaceFileRead(w http.ResponseWriter, r *http.Request) {
	p, err := d.authenticateMCPRequest(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	sp, _, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	rel := r.URL.Query().Get("path")
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	content, total, trunc, err := d.spaces.ReadSpaceFile(sp.SpaceID, rel, offset, limit)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":      rel,
		"content":   content,
		"bytes":     total,
		"truncated": trunc,
	})
}

func (d *Daemon) handleSpaceFileWrite(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	sp, turn, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	normRel, n, err := d.spaces.WriteSpaceFile(sp.SpaceID, req.Path, req.Content)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if turn != nil {
		turn.markHousekeeping()
	}
	d.notifyUI("file")
	writeJSON(w, http.StatusOK, map[string]any{
		"path":  normRel,
		"bytes": n,
	})
}

// --- Worker Delegation Endpoints ---

func (d *Daemon) requireWorkersEnabled(w http.ResponseWriter) bool {
	if !d.cfg.workersEnabled() {
		writeErr(w, http.StatusForbidden, errors.New("workers are disabled in this intern configuration (workers_enabled=false)"))
		return false
	}
	return true
}

func (d *Daemon) handleWorkerStart(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, turn, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Title   string   `json:"title"`
		Prompt  string   `json:"prompt"`
		Project string   `json:"project,omitempty"`
		Files   []string `json:"files,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	worker, err := d.runtime.StartWorker(sp.SpaceID, turn, req.Title, req.Prompt, req.Project, req.Files)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"worker": worker,
		"note":   "Worker started and enrolled in automatic_wait. You will be woken once all enrolled workers finish (or immediately on failure/question).",
	})
}

func (d *Daemon) handleWorkerSend(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, turn, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Worker  string   `json:"worker"`
		Message string   `json:"message"`
		Files   []string `json:"files,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	worker, err := d.runtime.SendWorker(sp.SpaceID, turn, req.Worker, req.Message, req.Files)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"worker": worker,
		"note":   "Message queued and worker enrolled in automatic_wait.",
	})
}

func (d *Daemon) handleWorkerRead(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, _, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	workerID := strings.TrimSpace(r.URL.Query().Get("worker"))
	if workerID == "" {
		writeErr(w, http.StatusBadRequest, errors.New("worker is required"))
		return
	}
	worker, err := d.store.GetWorker(workerID)
	if err != nil || worker.SpaceID != sp.SpaceID {
		writeErr(w, http.StatusNotFound, fmt.Errorf("worker %q not found in this Space", workerID))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	msgs, total, trunc, err := d.store.ReadWorkerMessages(workerID, limit, offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"worker":        worker,
		"messages":      msgs,
		"totalMessages": total,
		"truncated":     trunc,
	})
}

func (d *Daemon) handleWorkerList(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, _, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	inc := r.URL.Query().Get("include_archived") == "1" || r.URL.Query().Get("include_archived") == "true"
	workers, err := d.store.ListWorkers(sp.SpaceID, inc)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if workers == nil {
		workers = []WorkerRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"workers": workers})
}

func (d *Daemon) handleWorkerSearch(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, _, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	fileFilter := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("file")))
	candidates, err := d.store.SearchWorkers(sp.SpaceID, query)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	type searchMatch struct {
		Worker       WorkerRecord `json:"worker"`
		ChangedFiles []string     `json:"changedFiles,omitempty"`
	}
	matches := []searchMatch{}
	for _, wk := range candidates {
		changed := ChangedFilesInWorktree(wk.WorktreePath)
		if fileFilter != "" {
			hit := false
			for _, f := range changed {
				if strings.Contains(strings.ToLower(f), fileFilter) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		matches = append(matches, searchMatch{Worker: wk, ChangedFiles: changed})
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": matches})
}

func (d *Daemon) handleWorkerAnswer(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, turn, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Worker     string `json:"worker"`
		QuestionID string `json:"question_id"`
		Answer     string `json:"answer"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid json"))
		return
	}
	worker, err := d.runtime.AnswerWorker(sp.SpaceID, turn, req.Worker, req.QuestionID, req.Answer)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"worker": worker,
		"note":   "Answer delivered and worker re-enrolled in automatic_wait.",
	})
}

func (d *Daemon) handleWorkerStop(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, _, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Worker string `json:"worker"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Worker) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("worker is required"))
		return
	}
	worker, err := d.runtime.StopWorker(sp.SpaceID, req.Worker)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"worker": worker})
}

func (d *Daemon) handleWorkerArchive(w http.ResponseWriter, r *http.Request) {
	p, err := d.requireCoordinator(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	sp, turn, err := d.resolveSpaceFromPrincipal(p, r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Worker string `json:"worker"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Worker) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("worker is required"))
		return
	}
	worker, err := d.runtime.ArchiveWorker(sp.SpaceID, turn, req.Worker)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"worker": worker})
}

func (d *Daemon) handleWorkerAsk(w http.ResponseWriter, r *http.Request) {
	p, err := d.authenticateMCPRequest(r)
	if err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	if p.Role != MCPRoleWorker {
		writeErr(w, http.StatusForbidden, errors.New("forbidden: worker_ask is only available to workers"))
		return
	}
	if !d.requireWorkersEnabled(w) {
		return
	}
	wt, err := d.runtime.activeWorkerTurn(p.WorkerID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	var req struct {
		Question string   `json:"question"`
		Choices  []string `json:"choices,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Question) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("question is required"))
		return
	}
	q := &PendingQuestion{
		ID:        newRandomID("q"),
		Question:  strings.TrimSpace(req.Question),
		Choices:   req.Choices,
		CreatedAt: time.Now().Unix(),
	}
	wt.setPendingQuestion(q)
	d.notifyUI("worker_ask")
	writeJSON(w, http.StatusOK, map[string]any{
		"question_id": q.ID,
		"note":        "Question recorded. End your turn immediately now; the Space coordinator will be woken urgently and will reply in your next turn.",
	})
}

// --- Read-Only Skills Endpoints ---

func (d *Daemon) handleSkillsList(w http.ResponseWriter, r *http.Request) {
	if _, err := d.authenticateMCPRequest(r); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	list := []SkillSummary{}
	if d.skills != nil {
		list = d.skills.List()
	}
	writeJSON(w, http.StatusOK, list)
}

func (d *Daemon) handleSkillsLoad(w http.ResponseWriter, r *http.Request) {
	if _, err := d.authenticateMCPRequest(r); err != nil {
		writeErr(w, http.StatusForbidden, err)
		return
	}
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		writeErr(w, http.StatusBadRequest, errors.New("name is required"))
		return
	}
	file := strings.TrimSpace(r.URL.Query().Get("file"))
	if d.skills == nil {
		writeErr(w, http.StatusNotFound, fmt.Errorf("skill %q not found", name))
		return
	}
	content, normFile, err := d.skills.Load(name, file)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errSkillNotFound) {
			status = http.StatusNotFound
		}
		writeErr(w, status, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":    name,
		"file":    normFile,
		"content": content,
	})
}
