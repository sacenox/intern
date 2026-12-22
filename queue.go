package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type QueueEvent struct {
	Seq          int64  `json:"seq"`
	Kind         string `json:"kind"`
	ChannelID    int64  `json:"channelId"`
	ChannelType  string `json:"channelType"`
	ChannelName  string `json:"channelName"`
	Scope        string `json:"scope,omitempty"`
	MessageID    int64  `json:"messageId"`
	ReplyToID    int64  `json:"replyToId,omitempty"`
	ThreadRootID int64  `json:"threadRootId,omitempty"`
	Author       string `json:"author"`
	Body         string `json:"body"`
	CreatedAt    int64  `json:"createdAt"`
}

type EventQueue struct {
	mu          sync.Mutex
	eventsPath  string
	cursorPath  string
	events      []QueueEvent
	seenMsgIDs  map[int64]bool
	acked       map[int64]bool
	cursor      int64
	subscribers map[chan QueueEvent]struct{}
}

func openEventQueue(stateDir string) (*EventQueue, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}
	q := &EventQueue{
		eventsPath:  filepath.Join(stateDir, "events.jsonl"),
		cursorPath:  filepath.Join(stateDir, "cursor"),
		seenMsgIDs:  map[int64]bool{},
		acked:       map[int64]bool{},
		subscribers: map[chan QueueEvent]struct{}{},
	}
	if err := q.load(); err != nil {
		return nil, err
	}
	return q, nil
}

func (q *EventQueue) load() error {
	loaded, err := readEventsFile(q.eventsPath)
	if err != nil {
		return err
	}
	for _, ev := range loaded {
		q.events = append(q.events, ev)
		q.seenMsgIDs[ev.MessageID] = true
	}

	if raw, err := os.ReadFile(q.cursorPath); err == nil {
		for i, field := range strings.Fields(string(raw)) {
			n, err := strconv.ParseInt(field, 10, 64)
			if err != nil {
				return fmt.Errorf("parse %s: %w", q.cursorPath, err)
			}
			if i == 0 {
				q.cursor = n
			} else {
				q.acked[n] = true
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", q.cursorPath, err)
	}
	return nil
}

func readEventsFile(path string) ([]QueueEvent, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	var out []QueueEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev QueueEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		out = append(out, ev)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}
	return out, nil
}

func (q *EventQueue) Append(ev QueueEvent) (QueueEvent, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.seenMsgIDs[ev.MessageID] {
		return QueueEvent{}, false, nil
	}
	ev.Seq = int64(len(q.events)) + 1
	raw, err := json.Marshal(ev)
	if err != nil {
		return QueueEvent{}, false, err
	}
	raw = append(raw, '\n')
	f, err := os.OpenFile(q.eventsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return QueueEvent{}, false, fmt.Errorf("open %s: %w", q.eventsPath, err)
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return QueueEvent{}, false, fmt.Errorf("write %s: %w", q.eventsPath, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return QueueEvent{}, false, fmt.Errorf("sync %s: %w", q.eventsPath, err)
	}
	if err := f.Close(); err != nil {
		return QueueEvent{}, false, fmt.Errorf("close %s: %w", q.eventsPath, err)
	}
	q.events = append(q.events, ev)
	q.seenMsgIDs[ev.MessageID] = true
	for ch := range q.subscribers {
		select {
		case ch <- ev:
		default:
		}
	}
	return ev, true, nil
}

func (q *EventQueue) Advance(seq int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if seq <= q.cursor {
		return nil
	}
	q.acked[seq] = true
	for q.acked[q.cursor+1] {
		q.cursor++
		delete(q.acked, q.cursor)
	}
	fields := []string{strconv.FormatInt(q.cursor, 10)}
	for _, n := range slices.Sorted(maps.Keys(q.acked)) {
		fields = append(fields, strconv.FormatInt(n, 10))
	}
	tmp := q.cursorPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(fields, " ")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, q.cursorPath)
}

func (q *EventQueue) BacklogAndSubscribe(channelFilter string) ([]QueueEvent, chan QueueEvent, func()) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var backlog []QueueEvent
	for _, ev := range q.events {
		if ev.Seq > q.cursor && !q.acked[ev.Seq] && matchesChannel(ev, channelFilter) {
			backlog = append(backlog, ev)
		}
	}
	ch := make(chan QueueEvent, 64)
	q.subscribers[ch] = struct{}{}
	unsub := func() {
		q.mu.Lock()
		delete(q.subscribers, ch)
		q.mu.Unlock()
	}
	return backlog, ch, unsub
}

func (q *EventQueue) Stats() (total int, unread int, cursor int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	total = len(q.events)
	cursor = q.cursor
	for _, ev := range q.events {
		if ev.Seq > q.cursor && !q.acked[ev.Seq] {
			unread++
		}
	}
	return total, unread, cursor
}

func matchesChannel(ev QueueEvent, filter string) bool {
	if filter == "" {
		return true
	}
	if strconv.FormatInt(ev.ChannelID, 10) == filter {
		return true
	}
	return strings.EqualFold(ev.ChannelName, strings.TrimPrefix(filter, "#"))
}
