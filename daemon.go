package main

import (
	"context"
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
	AllowedChannels []string `json:"allowedChannels,omitempty"`
	AllowedDMUsers  []string `json:"allowedDmUsers,omitempty"`
	Total           int      `json:"totalEvents"`
	Unread          int      `json:"unreadEvents"`
	Cursor          int64    `json:"cursor"`
	Sessions        int      `json:"sessions"`
	LastError       string   `json:"lastError,omitempty"`
}

type Daemon struct {
	cfg          Config
	irvc         *IrvcClient
	queue        *EventQueue
	channelState *ChannelStore
	acp          *acpManager
	logger       *log.Logger
	localPaths   []string
	hostname     string
	mu           sync.RWMutex
	connected    bool
	self         IrvcUser
	lastError    string
	channels     map[int64]IrvcChannel
	ws           *wsConn
}

func runDaemon(cfg Config, configPath string) error {
	if cfg.IrvcURL == "" {
		return errors.New("irvc_url is required: set INTERN_IRVC_URL, --irvc-url, or config.json")
	}
	if cfg.Token == "" {
		return errors.New("INTERN_IRVC_TOKEN is required in the environment")
	}
	q, err := openEventQueue(cfg.StateDir)
	if err != nil {
		return err
	}
	cs, err := openChannelStore(cfg.StateDir)
	if err != nil {
		return err
	}
	hostname, _ := os.Hostname()
	logger := log.New(os.Stderr, "", log.LstdFlags)
	d := &Daemon{
		cfg:          cfg,
		irvc:         newIrvcClient(cfg.IrvcURL, cfg.Token),
		queue:        q,
		channelState: cs,
		logger:       logger,
		localPaths:   localPrivatePaths(cfg.ReposDir),
		hostname:     hostname,
		channels:     map[int64]IrvcChannel{},
	}
	mgr, err := newACPManager(d, configPath)
	if err != nil {
		return err
	}
	d.acp = mgr

	ln, err := listenUnix(cfg.SocketPath)
	if err != nil {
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

	srv := &http.Server{Handler: mux}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	d.acp.start(ctx)
	go d.connectLoop(ctx)
	go func() {
		<-ctx.Done()
		d.closeWS()
		d.acp.close()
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
		if ch.Type != "dm" || ch.Unread <= 0 {
			continue
		}
		msgs, _, err := d.irvc.Messages(ch.ID, 0)
		if err != nil {
			continue
		}
		var picked []IrvcMessage
		for i := len(msgs) - 1; i >= 0 && len(picked) < ch.Unread; i-- {
			if msgs[i].UserID != me.ID {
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
		if !m.Unread || m.Kind != "direct" || m.Message.UserID == me.ID {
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
		}
	case "channel_delete":
		d.mu.Lock()
		delete(d.channels, ev.ChannelID)
		d.mu.Unlock()
	case "message":
		if ev.Message == nil || ev.Message.UserID == me.ID {
			return
		}
		ch, ok := d.lookupChannel(ev.Message.ChannelID)
		if !ok {
			return
		}
		if d.channelState != nil && ev.Message.ThreadRootID > 0 && d.cfg.allowsChannelOrDM(ch, ev.Message.Username) {
			if err := d.channelState.NoteThreadActivity(ch.ID, ev.Message.ThreadRootID, ev.Message.ID); err != nil {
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
	ev, added, err := d.queue.Append(QueueEvent{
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
	})
	if err != nil {
		d.logger.Printf("enqueue error: %v", err)
		return
	}
	if added {
		d.logger.Printf("queued %s #%d channel=%d(%s) msg=%d by=%s", ev.Kind, ev.Seq, ev.ChannelID, ev.ChannelName, ev.MessageID, ev.Author)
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
	return "shared"
}

func (d *Daemon) allowedTargetChannel(channelID int64) error {
	ch, ok := d.lookupChannel(channelID)
	if !ok {
		return fmt.Errorf("channel %d not found", channelID)
	}
	if !d.cfg.allowsChannelOrDM(ch, ch.Name) {
		return fmt.Errorf("channel %d (%s) is not allowed by configuration", ch.ID, ch.Name)
	}
	return nil
}

func (d *Daemon) turnFromRequest(r *http.Request) (*activeTurn, error) {
	id := strings.TrimSpace(r.Header.Get(turnHeader))
	if turn := d.acp.activeTurnForThread(id); turn != nil {
		return turn, nil
	}
	return nil, fmt.Errorf("turn %q is not active: pass the turn value from the latest EVENT header", id)
}

func (d *Daemon) checkContent(channelID int64, body string) error {
	scope := d.channelScopeByID(channelID)
	var secrets []string
	if d.cfg.Token != "" {
		secrets = append(secrets, d.cfg.Token)
	}
	return checkOutboundContent(scope, body, secrets, d.localPaths, d.hostname)
}

func (d *Daemon) postTurnReply(turn *activeTurn, body, mode string) (IrvcMessage, error) {
	if msg, ok := turn.alreadyPosted(body); ok {
		return msg, nil
	}
	ev, workStarted := turn.snapshot()
	if err := d.checkContent(ev.ChannelID, body); err != nil {
		return IrvcMessage{}, err
	}
	latestID := d.latestChannelMessageID(ev.ChannelID)
	target, err := resolveReplyTarget(ev, workStarted, mode, latestID)
	if err != nil {
		return IrvcMessage{}, err
	}
	msg, err := d.irvc.SendMessage(target.ChannelID, body, target.ReplyToID, target.ThreadRootID)
	if err != nil {
		return IrvcMessage{}, err
	}
	d.recordPosted(msg)
	turn.markReplied(target.StartedWork)
	turn.notePosted(body, msg)
	return msg, nil
}

func (d *Daemon) recordPosted(msg IrvcMessage) {
	if err := d.irvc.MarkRead(msg.ChannelID); err != nil {
		d.logger.Printf("mark channel %d read failed: %v", msg.ChannelID, err)
	}
	if err := d.channelState.MarkSeen(msg.ChannelID, msg.ID, msg.CreatedAt); err != nil {
		d.logger.Printf("channel state error: %v", err)
	}
}

func (d *Daemon) postFailureNotice(turn *activeTurn, cause error) error {
	body := fmt.Sprintf("I could not finish this request: %v", cause)
	var fromAgent agentError
	exposesAgent := errors.As(cause, &fromAgent) && d.channelScopeByID(turn.event.ChannelID) == "shared"
	if exposesAgent || d.checkContent(turn.event.ChannelID, body) != nil {
		body = "I could not finish this request: the agent reported an error. Details are in the intern daemon log."
	}
	_, err := d.postTurnReply(turn, body, "")
	return err
}

const pickupReaction = "👍"

func (d *Daemon) ensureReaction(messageID int64, reaction string) (msg IrvcMessage, existed bool, err error) {
	msg, err = d.irvc.ToggleReaction(messageID, reaction)
	if err != nil {
		return IrvcMessage{}, false, err
	}
	d.mu.RLock()
	self := d.self.Username
	d.mu.RUnlock()
	if slices.Contains(msg.Reactions[reaction], self) {
		return msg, false, nil
	}
	msg, err = d.irvc.ToggleReaction(messageID, reaction)
	return msg, true, err
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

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
	st.Total, st.Unread, st.Cursor = d.queue.Stats()
	if d.acp != nil && d.acp.sessions != nil {
		st.Sessions = d.acp.sessions.Count()
	}
	writeJSON(w, http.StatusOK, st)
}

func (d *Daemon) handleChannels(w http.ResponseWriter, _ *http.Request) {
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

func (d *Daemon) resolveChannelParam(r *http.Request, explicit int64) (int64, error) {
	turn, err := d.turnFromRequest(r)
	if err != nil {
		return 0, err
	}
	if explicit <= 0 {
		return turn.event.ChannelID, nil
	}
	return explicit, d.allowedTargetChannel(explicit)
}

func (d *Daemon) handleHistory(w http.ResponseWriter, r *http.Request) {
	rawCh, _ := strconv.ParseInt(r.URL.Query().Get("channel"), 10, 64)
	chID, err := d.resolveChannelParam(r, rawCh)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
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
	chID, err := d.resolveChannelParam(r, rawCh)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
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
	turn, err := d.turnFromRequest(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	msgID, _ := strconv.ParseInt(r.URL.Query().Get("message"), 10, 64)
	if msgID <= 0 {
		msgID = turn.event.ThreadRootID
	}
	if msgID <= 0 {
		msgID = turn.event.MessageID
	}
	root, replies, err := d.irvc.Thread(msgID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if err := d.allowedTargetChannel(root.ChannelID); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"root": root, "replies": replies})
}

func (d *Daemon) handleReply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChannelID int64  `json:"channelId,omitempty"`
		Body      string `json:"body"`
		Mode      string `json:"mode,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Body) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("body is required"))
		return
	}

	turn, err := d.turnFromRequest(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.ChannelID == 0 || req.ChannelID == turn.event.ChannelID {
		msg, err := d.postTurnReply(turn, req.Body, req.Mode)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, msg)
		return
	}

	chID, err := d.resolveChannelParam(r, req.ChannelID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := d.checkContent(chID, req.Body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	msg, err := d.irvc.SendMessage(chID, req.Body, 0, 0)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	d.recordPosted(msg)
	writeJSON(w, http.StatusOK, msg)
}

func (d *Daemon) handleReact(w http.ResponseWriter, r *http.Request) {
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
	turn, err := d.turnFromRequest(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	msgID := req.MessageID
	if msgID <= 0 {
		msgID = turn.event.MessageID
	}
	var msg IrvcMessage
	if msgID == turn.event.MessageID && reaction == pickupReaction {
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
	var req struct {
		ChannelID int64  `json:"channelId,omitempty"`
		Path      string `json:"path"`
		Caption   string `json:"caption,omitempty"`
		Mode      string `json:"mode,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("path is required"))
		return
	}

	turn, err := d.turnFromRequest(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	chID, err := d.resolveChannelParam(r, req.ChannelID)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if err := d.checkContent(chID, req.Caption); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ev, workStarted := turn.snapshot()
	target := replyTarget{ChannelID: chID}
	if chID == ev.ChannelID {
		target, err = resolveReplyTarget(ev, workStarted, req.Mode, d.latestChannelMessageID(chID))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}

	mediaURL, err := d.irvc.Upload(req.Path)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	body := fmt.Sprintf("![%s](%s)", filepath.Base(req.Path), mediaURL)
	if caption := strings.TrimSpace(req.Caption); caption != "" {
		body = caption + "\n" + body
	}
	msg, err := d.irvc.SendMessage(target.ChannelID, body, target.ReplyToID, target.ThreadRootID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	d.recordPosted(msg)
	if chID == ev.ChannelID {
		turn.markReplied(target.StartedWork)
	}
	writeJSON(w, http.StatusOK, map[string]any{"url": mediaURL, "message": msg})
}
