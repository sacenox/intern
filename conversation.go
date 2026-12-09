package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	defaultContextInitialLimit = 50
	defaultContextMaxMessages  = 200
	defaultInitialMaxThreads   = 5
	watchBodyPreviewLimit      = 200
)

type ChannelCursor struct {
	LastSeenID    int64           `json:"lastSeenId"`
	LastSeenAt    int64           `json:"lastSeenAt,omitempty"`
	ActiveThreads map[int64]int64 `json:"activeThreads,omitempty"`
}

type ChannelStore struct {
	mu      sync.Mutex
	path    string
	cursors map[int64]ChannelCursor
}

type CatchupThread struct {
	Root    IrvcMessage   `json:"root"`
	Replies []IrvcMessage `json:"replies"`
}

type CatchupResult struct {
	ChannelID     int64           `json:"channelId"`
	ChannelName   string          `json:"channelName,omitempty"`
	SinceID       int64           `json:"sinceId"`
	LatestID      int64           `json:"latestId"`
	Messages      []IrvcMessage   `json:"messages"`
	Threads       []CatchupThread `json:"threads,omitempty"`
	TotalMessages int             `json:"totalMessages"`
	HasOlder      bool            `json:"hasOlder,omitempty"`
	Truncated     bool            `json:"truncated,omitempty"`
}

type catchupOpts struct {
	ChannelID           int64
	SinceID             int64
	HasExplicitSince    bool
	MaxID               int64
	TriggerThreadRootID int64
	Limit               int
	Peek                bool
}

func openChannelStore(stateDir string) (*ChannelStore, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}
	s := &ChannelStore{
		path:    filepath.Join(stateDir, "channels.json"),
		cursors: map[int64]ChannelCursor{},
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *ChannelStore) load() error {
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read %s: %w", s.path, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var loaded map[string]ChannelCursor
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return fmt.Errorf("parse %s: %w", s.path, err)
	}
	for k, v := range loaded {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		s.cursors[id] = cloneCursor(v)
	}
	return nil
}

func cloneCursor(c ChannelCursor) ChannelCursor {
	out := ChannelCursor{
		LastSeenID: c.LastSeenID,
		LastSeenAt: c.LastSeenAt,
	}
	if len(c.ActiveThreads) > 0 {
		out.ActiveThreads = make(map[int64]int64, len(c.ActiveThreads))
		for k, v := range c.ActiveThreads {
			out.ActiveThreads[k] = v
		}
	}
	return out
}

func (s *ChannelStore) saveLocked() error {
	serializable := make(map[string]ChannelCursor, len(s.cursors))
	for id, cur := range s.cursors {
		serializable[strconv.FormatInt(id, 10)] = cur
	}
	raw, err := json.MarshalIndent(serializable, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("rename %s: %w", s.path, err)
	}
	return nil
}

func (s *ChannelStore) Get(channelID int64) ChannelCursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneCursor(s.cursors[channelID])
}

func (s *ChannelStore) NoteThreadActivity(channelID, threadRootID, messageID int64) error {
	if channelID <= 0 || threadRootID <= 0 || messageID <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.cursors[channelID]
	if messageID <= cur.LastSeenID {
		return nil
	}
	if cur.ActiveThreads == nil {
		cur.ActiveThreads = map[int64]int64{}
	}
	if messageID <= cur.ActiveThreads[threadRootID] {
		return nil
	}
	cur.ActiveThreads[threadRootID] = messageID
	s.cursors[channelID] = cur
	return s.saveLocked()
}

func (s *ChannelStore) MarkSeen(channelID, messageID, createdAt int64) error {
	if channelID <= 0 || messageID <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.cursors[channelID]
	changed := false
	if messageID > cur.LastSeenID {
		cur.LastSeenID = messageID
		changed = true
	}
	if createdAt > cur.LastSeenAt {
		cur.LastSeenAt = createdAt
		changed = true
	}
	for rootID, latestID := range cur.ActiveThreads {
		if latestID <= cur.LastSeenID {
			delete(cur.ActiveThreads, rootID)
			changed = true
		}
	}
	if len(cur.ActiveThreads) == 0 && cur.ActiveThreads != nil {
		cur.ActiveThreads = nil
	}
	if !changed {
		return nil
	}
	s.cursors[channelID] = cur
	return s.saveLocked()
}

type messageFetcher interface {
	Messages(channelID int64, before int64) ([]IrvcMessage, bool, error)
}

type threadFetcher interface {
	messageFetcher
	Thread(messageID int64) (IrvcMessage, []IrvcMessage, error)
}

func fetchMessagesPaginated(src messageFetcher, channelID, before, sinceID int64, maxMsgs int) (msgs []IrvcMessage, scanned []IrvcMessage, hasOlder bool, truncated bool, err error) {
	if maxMsgs <= 0 {
		maxMsgs = defaultContextMaxMessages
	}
	cursorBefore := before
	seen := map[int64]bool{}
	var pages [][]IrvcMessage
	unreadCount := 0
	for {
		page, pageHasMore, err := src.Messages(channelID, cursorBefore)
		if err != nil {
			return nil, nil, false, false, err
		}
		if len(page) == 0 {
			break
		}
		var clean []IrvcMessage
		oldestID := int64(0)
		for _, m := range page {
			if oldestID == 0 || m.ID < oldestID {
				oldestID = m.ID
			}
			if seen[m.ID] {
				continue
			}
			seen[m.ID] = true
			clean = append(clean, m)
		}
		if len(clean) == 0 {
			break
		}
		pages = append(pages, clean)

		reachedSince := false
		for _, m := range clean {
			if sinceID > 0 {
				if m.ID > sinceID {
					unreadCount++
				} else {
					reachedSince = true
				}
			} else {
				unreadCount++
			}
		}

		if reachedSince {
			hasOlder = pageHasMore || oldestID <= sinceID
			break
		}
		if !pageHasMore {
			hasOlder = false
			break
		}
		if unreadCount >= maxMsgs {
			hasOlder = true
			if sinceID > 0 {
				truncated = true
			}
			break
		}
		if oldestID <= 1 || (cursorBefore > 0 && oldestID >= cursorBefore) {
			hasOlder = pageHasMore
			break
		}
		cursorBefore = oldestID
	}

	for i := len(pages) - 1; i >= 0; i-- {
		scanned = append(scanned, pages[i]...)
	}
	sort.Slice(scanned, func(i, j int) bool { return scanned[i].ID < scanned[j].ID })

	for _, m := range scanned {
		if sinceID > 0 && m.ID <= sinceID {
			continue
		}
		msgs = append(msgs, m)
	}
	if len(msgs) > maxMsgs {
		msgs = msgs[len(msgs)-maxMsgs:]
		hasOlder = true
		if sinceID > 0 {
			truncated = true
		}
	}
	return msgs, scanned, hasOlder, truncated, nil
}

func (d *Daemon) catchUpChannel(opts catchupOpts) (CatchupResult, error) {
	return catchUpChannelWith(d.irvc, d.channelState, d.cfg, d.channelName(opts.ChannelID), opts)
}

func (d *Daemon) channelName(channelID int64) string {
	d.mu.RLock()
	ch, ok := d.channels[channelID]
	d.mu.RUnlock()
	if ok {
		return ch.Name
	}
	return ""
}

func catchUpChannelWith(src threadFetcher, store *ChannelStore, cfg Config, channelName string, opts catchupOpts) (CatchupResult, error) {
	var cur ChannelCursor
	if store != nil {
		cur = store.Get(opts.ChannelID)
	}
	sinceID := cur.LastSeenID
	sinceAt := cur.LastSeenAt
	if opts.HasExplicitSince {
		sinceID = opts.SinceID
		if sinceID != cur.LastSeenID {
			sinceAt = 0
		}
	}

	limit := opts.Limit
	if limit <= 0 {
		if sinceID > 0 {
			limit = cfg.contextMaxMessages()
		} else {
			limit = cfg.contextInitialLimit()
		}
	}

	var before int64
	if opts.MaxID > 0 {
		before = opts.MaxID + 1
	}

	msgs, scanned, hasOlder, truncated, err := fetchMessagesPaginated(src, opts.ChannelID, before, sinceID, limit)
	if err != nil {
		return CatchupResult{}, err
	}

	candidateSet := map[int64]bool{}
	for rootID, latestID := range cur.ActiveThreads {
		if latestID > sinceID && (opts.MaxID == 0 || rootID <= opts.MaxID) {
			candidateSet[rootID] = true
		}
	}
	if opts.TriggerThreadRootID > 0 {
		candidateSet[opts.TriggerThreadRootID] = true
	}

	if sinceID > 0 {
		for _, m := range scanned {
			if m.ThreadCount <= 0 {
				continue
			}
			if m.ID > sinceID || (sinceAt > 0 && m.ThreadLastAt >= sinceAt) || sinceAt == 0 {
				candidateSet[m.ID] = true
			}
		}
	} else {
		var threaded []IrvcMessage
		for _, m := range msgs {
			if m.ThreadCount > 0 {
				threaded = append(threaded, m)
			}
		}
		sort.Slice(threaded, func(i, j int) bool {
			if threaded[i].ThreadLastAt != threaded[j].ThreadLastAt {
				return threaded[i].ThreadLastAt > threaded[j].ThreadLastAt
			}
			return threaded[i].ID > threaded[j].ID
		})
		for i, m := range threaded {
			if i >= defaultInitialMaxThreads {
				break
			}
			candidateSet[m.ID] = true
		}
	}

	rootIDs := make([]int64, 0, len(candidateSet))
	for rootID := range candidateSet {
		rootIDs = append(rootIDs, rootID)
	}
	sort.Slice(rootIDs, func(i, j int) bool { return rootIDs[i] < rootIDs[j] })

	var threads []CatchupThread
	totalReplies := 0
	for _, rootID := range rootIDs {
		root, replies, err := src.Thread(rootID)
		if err != nil {
			continue
		}
		var filtered []IrvcMessage
		for _, r := range replies {
			if sinceID > 0 && r.ID <= sinceID {
				continue
			}
			if opts.MaxID > 0 && r.ID > opts.MaxID {
				continue
			}
			filtered = append(filtered, r)
		}
		includeOlderRoot := rootID == opts.TriggerThreadRootID && sinceID > 0 && root.ID < sinceID
		if len(filtered) > 0 || includeOlderRoot {
			threads = append(threads, CatchupThread{
				Root:    root,
				Replies: filtered,
			})
			totalReplies += len(filtered)
		}
	}

	latestID := sinceID
	latestAt := sinceAt
	updateLatest := func(m IrvcMessage) {
		if m.ID > latestID {
			latestID = m.ID
		}
		if m.CreatedAt > latestAt {
			latestAt = m.CreatedAt
		}
	}
	for _, m := range msgs {
		updateLatest(m)
	}
	for _, th := range threads {
		for _, r := range th.Replies {
			updateLatest(r)
		}
	}

	if !opts.Peek && store != nil && latestID > cur.LastSeenID {
		_ = store.MarkSeen(opts.ChannelID, latestID, latestAt)
	}

	if msgs == nil {
		msgs = []IrvcMessage{}
	}
	return CatchupResult{
		ChannelID:     opts.ChannelID,
		ChannelName:   channelName,
		SinceID:       sinceID,
		LatestID:      latestID,
		Messages:      msgs,
		Threads:       threads,
		TotalMessages: len(msgs) + totalReplies,
		HasOlder:      hasOlder,
		Truncated:     truncated,
	}, nil
}

func watchBodyTruncated(body string) bool {
	collapsed := strings.Join(strings.Fields(body), " ")
	return len([]rune(collapsed)) > watchBodyPreviewLimit
}

func shouldEmitWatchContext(ev QueueEvent, res CatchupResult) bool {
	if watchBodyTruncated(ev.Body) && res.TotalMessages > 0 {
		return true
	}
	for _, m := range res.Messages {
		if m.ID != ev.MessageID {
			return true
		}
	}
	for _, th := range res.Threads {
		if ev.ThreadRootID > 0 && th.Root.ID == ev.ThreadRootID && res.SinceID > 0 && th.Root.ID < res.SinceID {
			return true
		}
		for _, r := range th.Replies {
			if r.ID != ev.MessageID {
				return true
			}
		}
	}
	return false
}

func formatMessageLine(m IrvcMessage) string {
	var meta []string
	if m.ReplyToID > 0 {
		if m.ReplyTo != nil && m.ReplyTo.Username != "" {
			meta = append(meta, fmt.Sprintf("reply_to=%d(@%s)", m.ReplyToID, m.ReplyTo.Username))
		} else {
			meta = append(meta, fmt.Sprintf("reply_to=%d", m.ReplyToID))
		}
	}
	if m.ThreadRootID > 0 {
		meta = append(meta, fmt.Sprintf("thread=%d", m.ThreadRootID))
	}
	if m.ThreadCount > 0 {
		meta = append(meta, fmt.Sprintf("replies=%d", m.ThreadCount))
	}
	if m.EditedAt > 0 {
		meta = append(meta, "edited")
	}
	body := strings.ReplaceAll(m.Body, "\n", `\n`)
	if len(meta) > 0 {
		return fmt.Sprintf("%d\t%s\t[%s]\t%s", m.ID, m.Username, strings.Join(meta, " "), body)
	}
	return fmt.Sprintf("%d\t%s\t%s", m.ID, m.Username, body)
}

func formatCatchupLines(res CatchupResult) []string {
	topByID := make(map[int64]bool, len(res.Messages))
	for _, m := range res.Messages {
		topByID[m.ID] = true
	}
	threadsByRoot := make(map[int64]CatchupThread, len(res.Threads))
	var olderThreads []CatchupThread
	for _, th := range res.Threads {
		if topByID[th.Root.ID] {
			threadsByRoot[th.Root.ID] = th
		} else {
			olderThreads = append(olderThreads, th)
		}
	}

	var lines []string
	for _, th := range olderThreads {
		lines = append(lines, formatThreadRootHeader(th.Root))
		for _, r := range th.Replies {
			lines = append(lines, "  "+formatMessageLine(r))
		}
	}
	for _, m := range res.Messages {
		lines = append(lines, formatMessageLine(m))
		if th, ok := threadsByRoot[m.ID]; ok {
			for _, r := range th.Replies {
				lines = append(lines, "  "+formatMessageLine(r))
			}
		}
	}
	return lines
}

func formatThreadRootHeader(root IrvcMessage) string {
	body := strings.ReplaceAll(root.Body, "\n", `\n`)
	return fmt.Sprintf("%d\t%s\t[thread_root replies=%d]\t%s", root.ID, root.Username, root.ThreadCount, body)
}

func formatContextBlock(res CatchupResult) string {
	lines := formatCatchupLines(res)
	if len(lines) == 0 {
		return ""
	}
	var b strings.Builder
	chName := quoteSingleLine(res.ChannelName, 60)
	fmt.Fprintf(&b, "CONTEXT channel=%d(%s) since=%d latest=%d messages=%d",
		res.ChannelID, chName, res.SinceID, res.LatestID, res.TotalMessages)
	if len(res.Threads) > 0 {
		fmt.Fprintf(&b, " threads=%d", len(res.Threads))
	}
	if res.Truncated {
		b.WriteString(" truncated=true")
	}
	b.WriteByte('\n')
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if res.Truncated && len(res.Messages) > 0 {
		fmt.Fprintf(&b, "... more unread messages exist; call intern_history(channel_id=%d, before=%d, since=%d)\n",
			res.ChannelID, res.Messages[0].ID, res.SinceID)
	}
	b.WriteString("END CONTEXT\n")
	return b.String()
}

func quoteSingleLine(raw string, maxChars int) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	runes := []rune(collapsed)
	if len(runes) > maxChars {
		collapsed = string(runes[:maxChars]) + "..."
	}
	collapsed = strings.ReplaceAll(collapsed, `\`, `\\`)
	collapsed = strings.ReplaceAll(collapsed, `"`, `\"`)
	return `"` + collapsed + `"`
}
