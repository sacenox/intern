package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	Watchers        int64    `json:"watchers"`
	LastError       string   `json:"lastError,omitempty"`
}

type ActiveContext struct {
	HasEvent     bool   `json:"hasEvent"`
	Kind         string `json:"kind,omitempty"`
	ChannelID    int64  `json:"channelId,omitempty"`
	ChannelType  string `json:"channelType,omitempty"`
	ChannelName  string `json:"channelName,omitempty"`
	Scope        string `json:"scope,omitempty"`
	MessageID    int64  `json:"messageId,omitempty"`
	ThreadRootID int64  `json:"threadRootId,omitempty"`
	Author       string `json:"author,omitempty"`
	CoAuthor     string `json:"coAuthor,omitempty"`
	AgeSec       int64  `json:"ageSec,omitempty"`
}

type Daemon struct {
	cfg         Config
	irvc        *IrvcClient
	queue       *EventQueue
	approvals   *approvalHub
	logger      *log.Logger
	watchers    atomic.Int64
	mu          sync.RWMutex
	connected   bool
	self        IrvcUser
	lastError   string
	channels    map[int64]IrvcChannel
	ws          *wsConn
	lastEvent   QueueEvent
	lastEventAt time.Time
}

func runDaemon(cfg Config) error {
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
	logger := log.New(os.Stderr, "", log.LstdFlags)
	d := &Daemon{
		cfg:       cfg,
		irvc:      newIrvcClient(cfg.IrvcURL, cfg.Token),
		queue:     q,
		approvals: newApprovalHub(),
		logger:    logger,
		channels:  map[int64]IrvcChannel{},
	}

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
	mux.HandleFunc("GET /active", d.handleActive)
	mux.HandleFunc("GET /watch", d.handleWatch)
	mux.HandleFunc("GET /channels", d.handleChannels)
	mux.HandleFunc("GET /history", d.handleHistory)
	mux.HandleFunc("GET /thread", d.handleThread)
	mux.HandleFunc("POST /reply", d.handleReply)
	mux.HandleFunc("POST /react", d.handleReact)
	mux.HandleFunc("POST /upload", d.handleUpload)
	mux.HandleFunc("POST /read", d.handleRead)
	mux.HandleFunc("POST /typing", d.handleTyping)
	mux.HandleFunc("POST /approve", d.handleApprove)

	srv := &http.Server{Handler: mux}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go d.connectLoop(ctx)
	go func() {
		<-ctx.Done()
		d.closeWS()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()

	logger.Printf("intern daemon listening on %s (irvc=%s)", cfg.SocketPath, cfg.IrvcURL)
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

func (d *Daemon) recordActiveEvent(ev QueueEvent) {
	d.mu.Lock()
	d.lastEvent = ev
	d.lastEventAt = time.Now()
	d.mu.Unlock()
}

func (d *Daemon) activeApprovalTarget() (int64, int64) {
	d.mu.RLock()
	ev := d.lastEvent
	at := d.lastEventAt
	d.mu.RUnlock()
	if ev.ChannelID <= 0 || at.IsZero() || time.Since(at) > 15*time.Minute {
		return 0, 0
	}
	return ev.ChannelID, ev.ThreadRootID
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
		err := d.runOnce(ctx)
		if ctx.Err() != nil {
			return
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
	case "message_edit":
		if ev.Message != nil {
			d.approvals.resolveByReaction(*ev.Message, me.Username, d.cfg.canApprove)
		}
	case "message":
		if ev.Message == nil || ev.Message.UserID == me.ID {
			return
		}
		ch, ok := d.lookupChannel(ev.Message.ChannelID)
		if !ok {
			return
		}
		if d.approvals.resolveByReply(ch, *ev.Message, me.Username, d.cfg.canApprove) {
			return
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
	st.Watchers = d.watchers.Load()
	writeJSON(w, http.StatusOK, st)
}

func (d *Daemon) handleActive(w http.ResponseWriter, _ *http.Request) {
	d.mu.RLock()
	ev := d.lastEvent
	at := d.lastEventAt
	d.mu.RUnlock()
	if ev.ChannelID <= 0 || at.IsZero() || time.Since(at) > 30*time.Minute {
		writeJSON(w, http.StatusOK, ActiveContext{HasEvent: false})
		return
	}
	writeJSON(w, http.StatusOK, ActiveContext{
		HasEvent:     true,
		Kind:         ev.Kind,
		ChannelID:    ev.ChannelID,
		ChannelType:  ev.ChannelType,
		ChannelName:  ev.ChannelName,
		Scope:        ev.Scope,
		MessageID:    ev.MessageID,
		ThreadRootID: ev.ThreadRootID,
		Author:       ev.Author,
		CoAuthor:     d.cfg.coAuthorFor(ev.Author),
		AgeSec:       int64(time.Since(at).Seconds()),
	})
}

func (d *Daemon) handleWatch(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	once := r.URL.Query().Get("once") == "1"
	channelFilter := strings.TrimSpace(r.URL.Query().Get("channel"))

	d.watchers.Add(1)
	defer d.watchers.Add(-1)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	backlog, ch, unsub := d.queue.BacklogAndSubscribe(channelFilter)
	defer unsub()

	var lastSeq int64
	emit := func(ev QueueEvent) error {
		if ev.Seq <= lastSeq {
			return nil
		}
		if _, err := io.WriteString(w, formatWatchLine(ev)+"\n"); err != nil {
			return err
		}
		flusher.Flush()
		lastSeq = ev.Seq
		d.recordActiveEvent(ev)
		return d.queue.Advance(ev.Seq)
	}

	if len(backlog) > 0 {
		for _, ev := range backlog {
			if err := emit(ev); err != nil {
				return
			}
		}
		if once {
			return
		}
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if !matchesChannel(ev, channelFilter) {
				continue
			}
			if err := emit(ev); err != nil {
				return
			}
			if once {
				return
			}
		}
	}
}

func (d *Daemon) handleChannels(w http.ResponseWriter, _ *http.Request) {
	chs, err := d.refreshChannels()
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, chs)
}

func (d *Daemon) handleHistory(w http.ResponseWriter, r *http.Request) {
	chID, err := strconv.ParseInt(r.URL.Query().Get("channel"), 10, 64)
	if err != nil || chID <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("channel must be a positive integer"))
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 100 {
		limit = 30
	}
	before, _ := strconv.ParseInt(r.URL.Query().Get("before"), 10, 64)
	msgs, hasMore, err := d.irvc.Messages(chID, before)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs, "hasMore": hasMore})
}

func (d *Daemon) handleThread(w http.ResponseWriter, r *http.Request) {
	msgID, err := strconv.ParseInt(r.URL.Query().Get("message"), 10, 64)
	if err != nil || msgID <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("message must be a positive integer"))
		return
	}
	root, replies, err := d.irvc.Thread(msgID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"root": root, "replies": replies})
}

func (d *Daemon) handleReply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChannelID    int64  `json:"channelId"`
		Body         string `json:"body"`
		ReplyToID    int64  `json:"replyToId,omitempty"`
		ThreadRootID int64  `json:"threadRootId,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChannelID <= 0 || strings.TrimSpace(req.Body) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("channelId and body are required"))
		return
	}
	msg, err := d.irvc.SendMessage(req.ChannelID, req.Body, req.ReplyToID, req.ThreadRootID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	_ = d.irvc.MarkRead(req.ChannelID)
	writeJSON(w, http.StatusOK, msg)
}

func (d *Daemon) handleReact(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MessageID int64  `json:"messageId"`
		Reaction  string `json:"reaction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MessageID <= 0 || strings.TrimSpace(req.Reaction) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("messageId and reaction (+1, -1, heart, laugh) are required"))
		return
	}
	msg, err := d.irvc.ToggleReaction(req.MessageID, req.Reaction)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, msg)
}

func (d *Daemon) handleUpload(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChannelID    int64  `json:"channelId"`
		Path         string `json:"path"`
		Caption      string `json:"caption"`
		ReplyToID    int64  `json:"replyToId,omitempty"`
		ThreadRootID int64  `json:"threadRootId,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChannelID <= 0 || strings.TrimSpace(req.Path) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("channelId and path are required"))
		return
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
	msg, err := d.irvc.SendMessage(req.ChannelID, body, req.ReplyToID, req.ThreadRootID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	_ = d.irvc.MarkRead(req.ChannelID)
	writeJSON(w, http.StatusOK, map[string]any{"url": mediaURL, "message": msg})
}

func (d *Daemon) handleRead(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChannelID int64 `json:"channelId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChannelID <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("channelId is required"))
		return
	}
	if err := d.irvc.MarkRead(req.ChannelID); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (d *Daemon) handleTyping(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChannelID int64 `json:"channelId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ChannelID <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("channelId is required"))
		return
	}
	d.mu.RLock()
	ws := d.ws
	d.mu.RUnlock()
	if ws == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("not connected to irvc"))
		return
	}
	payload, _ := json.Marshal(map[string]any{"type": "typing", "channelId": req.ChannelID})
	if err := ws.WriteText(payload); err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
