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
	EventSeq     int64  `json:"eventSeq,omitempty"`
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
	cfg          Config
	irvc         *IrvcClient
	queue        *EventQueue
	channelState *ChannelStore
	traces       *TraceStore
	approvals    *approvalHub
	logger       *log.Logger
	watchers     atomic.Int64
	mu           sync.RWMutex
	connected    bool
	self         IrvcUser
	lastError    string
	channels     map[int64]IrvcChannel
	ws           *wsConn
	lastEvent    QueueEvent
	lastEventAt  time.Time
}

type runningDaemon struct {
	daemon   *Daemon
	ln       net.Listener
	srv      *http.Server
	uiSrv    *http.Server
	cancel   context.CancelFunc
	done     chan struct{}
	serveErr error
	once     sync.Once
}

func startDaemon(cfg Config) (*runningDaemon, error) {
	if cfg.IrvcURL == "" {
		return nil, errors.New("irvc_url is required: set INTERN_IRVC_URL, --irvc-url, or config.json")
	}
	token, err := cfg.resolveToken()
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("irvc token is required: run \"intern login\" or set INTERN_IRVC_TOKEN")
	}
	cfg.Token = token
	q, err := openEventQueue(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	cs, err := openChannelStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	tr, err := openTraceStore(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	logger := log.New(os.Stderr, "", log.LstdFlags)
	d := &Daemon{
		cfg:          cfg,
		irvc:         newIrvcClient(cfg.IrvcURL, cfg.Token),
		queue:        q,
		channelState: cs,
		traces:       tr,
		approvals:    newApprovalHub(),
		logger:       logger,
		channels:     map[int64]IrvcChannel{},
	}

	ln, err := listenUnix(cfg.SocketPath)
	if err != nil {
		return nil, err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", d.handleStatus)
	mux.HandleFunc("GET /active", d.handleActive)
	mux.HandleFunc("GET /watch", d.handleWatch)
	mux.HandleFunc("GET /channels", d.handleChannels)
	mux.HandleFunc("GET /history", d.handleHistory)
	mux.HandleFunc("GET /catchup", d.handleCatchup)
	mux.HandleFunc("GET /thread", d.handleThread)
	mux.HandleFunc("POST /reply", d.handleReply)
	mux.HandleFunc("POST /react", d.handleReact)
	mux.HandleFunc("POST /upload", d.handleUpload)
	mux.HandleFunc("POST /read", d.handleRead)
	mux.HandleFunc("POST /typing", d.handleTyping)
	mux.HandleFunc("POST /approve", d.handleApprove)
	mux.HandleFunc("POST /ack", d.handleAck)
	mux.HandleFunc("POST /traces", d.handlePostTrace)
	mux.HandleFunc("GET /traces", d.handleGetTraces)
	mux.HandleFunc("GET /traces/stream", d.handleTracesStream)

	srv := &http.Server{Handler: mux}
	ctx, cancel := context.WithCancel(context.Background())

	var uiSrv *http.Server
	if addr := strings.TrimSpace(cfg.UIListen); addr != "" {
		uiLn, err := net.Listen("tcp", addr)
		if err != nil {
			cancel()
			_ = ln.Close()
			_ = os.Remove(cfg.SocketPath)
			return nil, fmt.Errorf("listen ui %s: %w", addr, err)
		}
		uiSrv = &http.Server{Handler: newDaemonUIHandler(d)}
		go func() {
			logger.Printf("intern ui listening on http://%s", uiLn.Addr().String())
			if err := uiSrv.Serve(uiLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Printf("ui server error: %v", err)
			}
		}()
	}

	rd := &runningDaemon{
		daemon: d,
		ln:     ln,
		srv:    srv,
		uiSrv:  uiSrv,
		cancel: cancel,
		done:   make(chan struct{}),
	}

	go d.connectLoop(ctx)
	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			rd.serveErr = err
		}
		close(rd.done)
	}()

	logger.Printf("intern daemon listening on %s (irvc=%s)", cfg.SocketPath, cfg.IrvcURL)
	return rd, nil
}

func (rd *runningDaemon) Close() error {
	rd.once.Do(func() {
		rd.cancel()
		rd.daemon.closeWS()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = rd.srv.Shutdown(shutCtx)
		if rd.uiSrv != nil {
			_ = rd.uiSrv.Shutdown(shutCtx)
		}
		_ = rd.ln.Close()
		_ = os.Remove(rd.daemon.cfg.SocketPath)
		<-rd.done
	})
	return rd.serveErr
}

func runDaemon(cfg Config) error {
	rd, err := startDaemon(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	select {
	case <-ctx.Done():
		return rd.Close()
	case <-rd.done:
		return rd.Close()
	}
}

func socketListening(path string) bool {
	conn, err := net.DialTimeout("unix", path, 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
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
		if d.channelState != nil && ev.Message.ThreadRootID > 0 && d.cfg.allowsChannelOrDM(ch, ev.Message.Username) {
			if err := d.channelState.NoteThreadActivity(ch.ID, ev.Message.ThreadRootID, ev.Message.ID); err != nil {
				d.logger.Printf("channel state error: %v", err)
			}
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

func (d *Daemon) activeEventSnapshot() (QueueEvent, time.Time, bool) {
	d.mu.RLock()
	ev := d.lastEvent
	at := d.lastEventAt
	d.mu.RUnlock()
	if ev.ChannelID <= 0 || at.IsZero() || time.Since(at) > 30*time.Minute {
		return QueueEvent{}, time.Time{}, false
	}
	return ev, at, true
}

func (d *Daemon) recordTrace(entry TraceEntry) (TraceEntry, error) {
	if d.traces == nil {
		return entry, nil
	}
	if entry.EventSeq == 0 {
		if ev, _, ok := d.activeEventSnapshot(); ok {
			entry.EventSeq = ev.Seq
			if entry.ChannelID == 0 {
				entry.ChannelID = ev.ChannelID
			}
			if entry.ChannelName == "" {
				entry.ChannelName = ev.ChannelName
			}
			if entry.MessageID == 0 {
				entry.MessageID = ev.MessageID
			}
			if entry.Author == "" {
				entry.Author = ev.Author
			}
		}
	}
	return d.traces.Append(entry, d.cfg.Token)
}

func (d *Daemon) handleActive(w http.ResponseWriter, _ *http.Request) {
	ev, at, ok := d.activeEventSnapshot()
	if !ok {
		writeJSON(w, http.StatusOK, ActiveContext{HasEvent: false})
		return
	}
	writeJSON(w, http.StatusOK, ActiveContext{
		HasEvent:     true,
		EventSeq:     ev.Seq,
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

func (d *Daemon) handlePostTrace(w http.ResponseWriter, r *http.Request) {
	var entry TraceEntry
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&entry); err != nil {
		writeErr(w, http.StatusBadRequest, errors.New("invalid trace json"))
		return
	}
	if strings.TrimSpace(entry.Source) == "" {
		entry.Source = requestTraceSource(r, "daemon")
	}
	saved, err := d.recordTrace(entry)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (d *Daemon) handleGetTraces(w http.ResponseWriter, r *http.Request) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events := d.queue.Events()
	if events == nil {
		events = []QueueEvent{}
	}
	var traces []TraceEntry
	if d.traces != nil {
		traces = d.traces.List(since, limit)
	} else {
		traces = []TraceEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"events": events,
		"traces": traces,
	})
}

func (d *Daemon) handleTracesStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	evCh, unsubEv := d.queue.SubscribeAll()
	defer unsubEv()
	trCh, unsubTr := d.traces.Subscribe()
	defer unsubTr()

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-evCh:
			if writeSSE(w, "event", ev) != nil {
				return
			}
			flusher.Flush()
		case tr := <-trCh:
			if writeSSE(w, "trace", tr) != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSE(w io.Writer, event string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
	return err
}

func requestTraceSource(r *http.Request, fallback string) string {
	if s := strings.TrimSpace(r.Header.Get("X-Intern-Source")); s != "" {
		return s
	}
	return fallback
}

func (d *Daemon) channelLabel(channelID int64) string {
	d.mu.RLock()
	ch, ok := d.channels[channelID]
	d.mu.RUnlock()
	if !ok {
		return fmt.Sprintf("channel %d", channelID)
	}
	if ch.Type == "dm" {
		return "DM " + ch.Name
	}
	return "#" + ch.Name
}

func (d *Daemon) botUsername() string {
	d.mu.RLock()
	name := d.self.Username
	d.mu.RUnlock()
	return name
}

func (d *Daemon) handleAck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Seqs []int64 `json:"seqs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Seqs) == 0 {
		writeErr(w, http.StatusBadRequest, errors.New("seqs is required"))
		return
	}
	if err := d.queue.Ack(req.Seqs...); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (d *Daemon) handleWatch(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, errors.New("streaming unsupported"))
		return
	}
	once := r.URL.Query().Get("once") == "1"
	noAck := r.URL.Query().Get("ack") == "0" || r.URL.Query().Get("ack") == "false"
	channelFilter := strings.TrimSpace(r.URL.Query().Get("channel"))
	includeContext := d.cfg.watchContextEnabled()
	switch strings.TrimSpace(r.URL.Query().Get("context")) {
	case "0", "false":
		includeContext = false
	case "1", "true":
		includeContext = true
	}

	d.watchers.Add(1)
	defer d.watchers.Add(-1)

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	backlog, ch, unsub := d.queue.BacklogAndSubscribe(channelFilter)
	defer unsub()

	var lastSeq int64
	emit := func(ev QueueEvent, maxContextID int64) error {
		if ev.Seq <= lastSeq {
			return nil
		}
		if _, err := io.WriteString(w, formatWatchLine(ev)+"\n"); err != nil {
			return err
		}
		if includeContext {
			res, err := d.catchUpChannel(catchupOpts{
				ChannelID:           ev.ChannelID,
				MaxID:               maxContextID,
				TriggerThreadRootID: ev.ThreadRootID,
			})
			if err == nil {
				if d.channelState != nil && ev.MessageID > res.LatestID {
					_ = d.channelState.MarkSeen(ev.ChannelID, ev.MessageID, ev.CreatedAt)
				}
				if shouldEmitWatchContext(ev, res, d.botUsername()) {
					if block := formatContextBlock(res); block != "" {
						if _, err := io.WriteString(w, block); err != nil {
							return err
						}
					}
				}
			} else if d.channelState != nil {
				_ = d.channelState.MarkSeen(ev.ChannelID, ev.MessageID, ev.CreatedAt)
			}
		}
		flusher.Flush()
		lastSeq = ev.Seq
		d.recordActiveEvent(ev)
		if noAck {
			return nil
		}
		return d.queue.Ack(ev.Seq)
	}

	if len(backlog) > 0 {
		for i, ev := range backlog {
			var maxID int64
			for j := i + 1; j < len(backlog); j++ {
				if backlog[j].ChannelID == ev.ChannelID && backlog[j].MessageID > ev.MessageID {
					maxID = ev.MessageID
					break
				}
			}
			if err := emit(ev, maxID); err != nil {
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
			if err := emit(ev, 0); err != nil {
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
	chID, err := strconv.ParseInt(r.URL.Query().Get("channel"), 10, 64)
	if err != nil || chID <= 0 {
		writeErr(w, http.StatusBadRequest, errors.New("channel must be a positive integer"))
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
	start := time.Now()
	src := requestTraceSource(r, "daemon")
	tool := "intern reply"
	if src == "mcp" {
		tool = "intern_reply"
	}
	msg, err := d.irvc.SendMessage(req.ChannelID, req.Body, req.ReplyToID, req.ThreadRootID)
	if err != nil {
		_, _ = d.recordTrace(TraceEntry{
			Source:     src,
			Category:   "effect",
			Kind:       "chat",
			Tool:       tool,
			Summary:    "reply " + d.channelLabel(req.ChannelID),
			Status:     "error",
			DurationMs: time.Since(start).Milliseconds(),
			Output:     err.Error(),
		})
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	_ = d.irvc.MarkRead(req.ChannelID)
	_, _ = d.recordTrace(TraceEntry{
		Source:     src,
		Category:   "effect",
		Kind:       "chat",
		Tool:       tool,
		Summary:    fmt.Sprintf("reply %s: %s", d.channelLabel(req.ChannelID), compactSingleLine(req.Body, 64)),
		Status:     "ok",
		DurationMs: time.Since(start).Milliseconds(),
		Output:     req.Body,
	})
	writeJSON(w, http.StatusOK, msg)
}

func (d *Daemon) handleReact(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MessageID int64  `json:"messageId"`
		Reaction  string `json:"reaction"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.MessageID <= 0 || strings.TrimSpace(req.Reaction) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("messageId and reaction (Unicode emoji or :name:) are required"))
		return
	}
	start := time.Now()
	src := requestTraceSource(r, "daemon")
	tool := "intern react"
	if src == "mcp" {
		tool = "intern_react"
	}
	msg, err := d.irvc.ToggleReaction(req.MessageID, req.Reaction)
	if err != nil {
		_, _ = d.recordTrace(TraceEntry{
			Source:     src,
			Category:   "effect",
			Kind:       "chat",
			Tool:       tool,
			Summary:    fmt.Sprintf("react %s on msg #%d", req.Reaction, req.MessageID),
			Status:     "error",
			DurationMs: time.Since(start).Milliseconds(),
			Output:     err.Error(),
		})
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	_, _ = d.recordTrace(TraceEntry{
		Source:     src,
		Category:   "effect",
		Kind:       "chat",
		Tool:       tool,
		Summary:    fmt.Sprintf("react %s on msg #%d", req.Reaction, req.MessageID),
		Status:     "ok",
		DurationMs: time.Since(start).Milliseconds(),
	})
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
	start := time.Now()
	src := requestTraceSource(r, "daemon")
	tool := "intern upload"
	if src == "mcp" {
		tool = "intern_upload"
	}
	mediaURL, err := d.irvc.Upload(req.Path)
	if err != nil {
		_, _ = d.recordTrace(TraceEntry{
			Source:     src,
			Category:   "effect",
			Kind:       "chat",
			Tool:       tool,
			Summary:    fmt.Sprintf("upload %s to %s", filepath.Base(req.Path), d.channelLabel(req.ChannelID)),
			Command:    req.Path,
			Status:     "error",
			DurationMs: time.Since(start).Milliseconds(),
			Output:     err.Error(),
		})
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	body := fmt.Sprintf("![%s](%s)", filepath.Base(req.Path), mediaURL)
	if caption := strings.TrimSpace(req.Caption); caption != "" {
		body = caption + "\n" + body
	}
	msg, err := d.irvc.SendMessage(req.ChannelID, body, req.ReplyToID, req.ThreadRootID)
	if err != nil {
		_, _ = d.recordTrace(TraceEntry{
			Source:     src,
			Category:   "effect",
			Kind:       "chat",
			Tool:       tool,
			Summary:    fmt.Sprintf("upload %s to %s", filepath.Base(req.Path), d.channelLabel(req.ChannelID)),
			Command:    req.Path,
			Status:     "error",
			DurationMs: time.Since(start).Milliseconds(),
			Output:     err.Error(),
		})
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	_ = d.irvc.MarkRead(req.ChannelID)
	fullMediaURL := mediaURL
	if strings.HasPrefix(mediaURL, "/") && d.cfg.IrvcURL != "" {
		fullMediaURL = d.cfg.IrvcURL + mediaURL
	}
	_, _ = d.recordTrace(TraceEntry{
		Source:     src,
		Category:   "effect",
		Kind:       "chat",
		Tool:       tool,
		Summary:    fmt.Sprintf("upload %s to %s", filepath.Base(req.Path), d.channelLabel(req.ChannelID)),
		Command:    req.Path,
		Status:     "ok",
		DurationMs: time.Since(start).Milliseconds(),
		Links:      []TraceLink{{Label: filepath.Base(req.Path), URL: fullMediaURL, Kind: "media"}},
		Output:     req.Caption,
	})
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
	if d.channelState != nil {
		var latestID, latestAt int64
		if msgs, _, err := d.irvc.Messages(req.ChannelID, 0); err == nil && len(msgs) > 0 {
			latest := msgs[len(msgs)-1]
			latestID = latest.ID
			latestAt = latest.CreatedAt
		}
		cur := d.channelState.Get(req.ChannelID)
		for _, activeID := range cur.ActiveThreads {
			if activeID > latestID {
				latestID = activeID
			}
		}
		if latestID > 0 {
			_ = d.channelState.MarkSeen(req.ChannelID, latestID, latestAt)
		}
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
