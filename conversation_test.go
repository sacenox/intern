package main

import (
	"fmt"
	"strings"
	"testing"
)

type stubIrvc struct {
	messages map[int64][]IrvcMessage
	threads  map[int64][]IrvcMessage
	pageSize int
}

func (s *stubIrvc) Messages(channelID int64, before int64) ([]IrvcMessage, bool, error) {
	all := s.messages[channelID]
	var filtered []IrvcMessage
	for _, m := range all {
		if before > 0 && m.ID >= before {
			continue
		}
		filtered = append(filtered, m)
	}
	pageSize := s.pageSize
	if pageSize <= 0 {
		pageSize = 3
	}
	hasMore := false
	if len(filtered) > pageSize {
		hasMore = true
		filtered = filtered[len(filtered)-pageSize:]
	}
	return filtered, hasMore, nil
}

func (s *stubIrvc) Thread(messageID int64) (IrvcMessage, []IrvcMessage, error) {
	for _, list := range s.messages {
		for _, m := range list {
			if m.ID == messageID {
				return m, s.threads[messageID], nil
			}
		}
	}
	return IrvcMessage{}, nil, fmt.Errorf("thread %d not found", messageID)
}

func TestStoreCursorPersistenceAndPruning(t *testing.T) {
	dir := t.TempDir()
	store, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	if _, err := store.UpsertSpace(73, "group-game-dev", false, "shared"); err != nil {
		t.Fatalf("UpsertSpace: %v", err)
	}
	if err := store.MarkSeen(73, 100, 1000); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}
	if err := store.NoteThreadActivity(73, 50, 99); err != nil {
		t.Fatalf("NoteThreadActivity old: %v", err)
	}
	if cur := store.GetCursor(73); len(cur.ActiveThreads) != 0 {
		t.Fatalf("expected old thread activity ignored, got %+v", cur.ActiveThreads)
	}
	if err := store.NoteThreadActivity(73, 50, 105); err != nil {
		t.Fatalf("NoteThreadActivity 105: %v", err)
	}
	if err := store.NoteThreadActivity(73, 60, 120); err != nil {
		t.Fatalf("NoteThreadActivity 120: %v", err)
	}
	_ = store.Close()

	reloaded, err := openStore(dir)
	if err != nil {
		t.Fatalf("reload openStore: %v", err)
	}
	defer reloaded.Close()

	cur := reloaded.GetCursor(73)
	if cur.LastSeenID != 100 || cur.LastSeenAt != 1000 {
		t.Fatalf("unexpected reloaded cursor: %+v", cur)
	}
	if cur.ActiveThreads[50] != 105 || cur.ActiveThreads[60] != 120 {
		t.Fatalf("unexpected reloaded active threads: %+v", cur.ActiveThreads)
	}

	if err := reloaded.MarkSeen(73, 110, 1100); err != nil {
		t.Fatalf("MarkSeen 110: %v", err)
	}
	cur = reloaded.GetCursor(73)
	if cur.LastSeenID != 110 {
		t.Fatalf("expected LastSeenID 110, got %d", cur.LastSeenID)
	}
	if _, ok := cur.ActiveThreads[50]; ok {
		t.Fatalf("expected thread 50 pruned after cursor passed 105: %+v", cur.ActiveThreads)
	}
	if cur.ActiveThreads[60] != 120 {
		t.Fatalf("expected thread 60 kept until 120: %+v", cur.ActiveThreads)
	}
	if err := reloaded.MarkSeen(73, 90, 900); err != nil {
		t.Fatalf("MarkSeen monotonic check: %v", err)
	}
	if got := reloaded.GetCursor(73).LastSeenID; got != 110 {
		t.Fatalf("cursor moved backwards to %d", got)
	}
}

func TestFetchMessagesPaginatedAndCatchup(t *testing.T) {
	src := &stubIrvc{
		pageSize: 3,
		messages: map[int64][]IrvcMessage{
			73: {
				{ID: 1, ChannelID: 73, Username: "sean", Body: "root one", CreatedAt: 100, ThreadCount: 2, ThreadLastAt: 220},
				{ID: 2, ChannelID: 73, Username: "jmoiron", Body: "two", CreatedAt: 110},
				{ID: 3, ChannelID: 73, Username: "sean", Body: "three", CreatedAt: 120},
				{ID: 4, ChannelID: 73, Username: "jmoiron", Body: "four", CreatedAt: 130},
				{ID: 5, ChannelID: 73, Username: "sean", Body: "five", CreatedAt: 140},
				{ID: 6, ChannelID: 73, Username: "jmoiron", Body: "six", CreatedAt: 150},
				{ID: 7, ChannelID: 73, Username: "sean", Body: "seven", CreatedAt: 160, ThreadCount: 1, ThreadLastAt: 170},
				{ID: 8, ChannelID: 73, Username: "sean", Body: "@intern catch up", CreatedAt: 180},
			},
		},
		threads: map[int64][]IrvcMessage{
			1: {
				{ID: 10, ChannelID: 73, Username: "jmoiron", Body: "reply on old root", CreatedAt: 220, ThreadRootID: 1},
			},
			7: {
				{ID: 9, ChannelID: 73, Username: "jmoiron", Body: "reply on seven", CreatedAt: 170, ThreadRootID: 7},
			},
		},
	}

	dir := t.TempDir()
	store, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer store.Close()
	if _, err := store.UpsertSpace(73, "group-game-dev", false, "shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkSeen(73, 2, 110); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}
	if err := store.NoteThreadActivity(73, 1, 10); err != nil {
		t.Fatalf("NoteThreadActivity: %v", err)
	}

	peekRes, err := catchUpChannelWith(src, store, Config{}, "group-game-dev", catchupOpts{
		ChannelID: 73,
		Peek:      true,
	})
	if err != nil {
		t.Fatalf("catchUpChannelWith peek: %v", err)
	}
	if len(peekRes.Messages) != 6 || peekRes.Messages[0].ID != 3 || peekRes.Messages[5].ID != 8 {
		t.Fatalf("expected messages 3..8 across multiple pages, got %+v", peekRes.Messages)
	}
	if len(peekRes.Threads) != 2 {
		t.Fatalf("expected 2 active threads (root 1 and root 7), got %+v", peekRes.Threads)
	}
	if peekRes.TotalMessages != 8 || peekRes.LatestID != 10 {
		t.Fatalf("expected total=8 latest=10, got total=%d latest=%d", peekRes.TotalMessages, peekRes.LatestID)
	}
	if store.GetCursor(73).LastSeenID != 2 {
		t.Fatalf("peek should not advance cursor, got %d", store.GetCursor(73).LastSeenID)
	}

	block := formatContextBlock(peekRes)
	for _, want := range []string{
		`CONTEXT channel=73("group-game-dev") since=2 latest=10 messages=8 threads=2`,
		`1	sean	[thread_root replies=2]	root one`,
		`  10	jmoiron	[thread=1]	reply on old root`,
		`7	sean	[replies=1]	seven`,
		`  9	jmoiron	[thread=7]	reply on seven`,
		`END CONTEXT`,
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("context block missing %q:\n%s", want, block)
		}
	}

	res, err := catchUpChannelWith(src, store, Config{}, "group-game-dev", catchupOpts{
		ChannelID: 73,
	})
	if err != nil {
		t.Fatalf("catchUpChannelWith: %v", err)
	}
	if res.LatestID != 10 || store.GetCursor(73).LastSeenID != 10 {
		t.Fatalf("expected cursor advanced to 10, got %d", store.GetCursor(73).LastSeenID)
	}
	if len(store.GetCursor(73).ActiveThreads) != 0 {
		t.Fatalf("expected active threads cleared, got %+v", store.GetCursor(73).ActiveThreads)
	}

	emptyRes, err := catchUpChannelWith(src, store, Config{}, "group-game-dev", catchupOpts{
		ChannelID: 73,
	})
	if err != nil {
		t.Fatalf("second catchup: %v", err)
	}
	if emptyRes.TotalMessages != 0 || len(emptyRes.Messages) != 0 || len(emptyRes.Threads) != 0 {
		t.Fatalf("expected 0 unread messages on second catchup, got %+v", emptyRes)
	}
}

func TestCatchupTruncation(t *testing.T) {
	var msgs []IrvcMessage
	for i := int64(1); i <= 12; i++ {
		msgs = append(msgs, IrvcMessage{
			ID:        i,
			ChannelID: 1,
			Username:  "alice",
			Body:      fmt.Sprintf("msg %d", i),
			CreatedAt: 100 + i,
		})
	}
	src := &stubIrvc{pageSize: 3, messages: map[int64][]IrvcMessage{1: msgs}}
	dir := t.TempDir()
	store, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer store.Close()
	if _, err := store.UpsertSpace(1, "general", false, "shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkSeen(1, 1, 101); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}

	res, err := catchUpChannelWith(src, store, Config{ContextMaxMessages: 5}, "general", catchupOpts{
		ChannelID: 1,
	})
	if err != nil {
		t.Fatalf("catchUpChannelWith: %v", err)
	}
	if !res.Truncated || !res.HasOlder {
		t.Fatalf("expected truncated=true hasOlder=true, got %+v", res)
	}
	if len(res.Messages) != 5 || res.Messages[0].ID != 8 || res.Messages[4].ID != 12 {
		t.Fatalf("expected newest 5 messages (8..12), got %+v", res.Messages)
	}
	block := formatContextBlock(res)
	if !strings.Contains(block, "truncated=true") || !strings.Contains(block, "intern_history(channel_id=1, before=8, since=1)") {
		t.Fatalf("expected truncation hint in context block:\n%s", block)
	}
}

func TestShouldEmitWatchContext(t *testing.T) {
	shortEv := QueueEvent{MessageID: 5, Body: "short ping"}
	onlySelf := CatchupResult{
		SinceID:       4,
		LatestID:      5,
		Messages:      []IrvcMessage{{ID: 5, Body: "short ping"}},
		TotalMessages: 1,
	}
	if shouldEmitWatchContext(shortEv, onlySelf) {
		t.Fatalf("expected no context block for single short event")
	}

	withMissed := CatchupResult{
		SinceID:       2,
		LatestID:      5,
		Messages:      []IrvcMessage{{ID: 3, Body: "earlier"}, {ID: 5, Body: "short ping"}},
		TotalMessages: 2,
	}
	if !shouldEmitWatchContext(shortEv, withMissed) {
		t.Fatalf("expected context block when missed messages exist")
	}

	longBody := strings.Repeat("word ", 60)
	longEv := QueueEvent{MessageID: 6, Body: longBody}
	onlyLongSelf := CatchupResult{
		SinceID:       5,
		LatestID:      6,
		Messages:      []IrvcMessage{{ID: 6, Body: longBody}},
		TotalMessages: 1,
	}
	if !shouldEmitWatchContext(longEv, onlyLongSelf) {
		t.Fatalf("expected context block when event body is truncated")
	}

	olderThreadEv := QueueEvent{MessageID: 20, ThreadRootID: 5, Body: "@intern merge"}
	olderThreadRes := CatchupResult{
		SinceID:  15,
		LatestID: 20,
		Threads: []CatchupThread{
			{
				Root:    IrvcMessage{ID: 5, Body: "original task"},
				Replies: []IrvcMessage{{ID: 20, ThreadRootID: 5, Body: "@intern merge"}},
			},
		},
		TotalMessages: 1,
	}
	if !shouldEmitWatchContext(olderThreadEv, olderThreadRes) {
		t.Fatalf("expected context block for mention inside older thread")
	}
}

func TestFreshSessionRecentWindowIncludesThreads(t *testing.T) {
	src := &stubIrvc{
		pageSize: 5,
		messages: map[int64][]IrvcMessage{
			54: {
				{ID: 100, ChannelID: 54, Username: "sean", Body: "@intern list issues", CreatedAt: 100, ThreadCount: 1, ThreadLastAt: 101},
				{ID: 102, ChannelID: 54, Username: "sean", Body: "@intern update the threads issue", CreatedAt: 102},
			},
		},
		threads: map[int64][]IrvcMessage{
			100: {
				{ID: 101, ChannelID: 54, Username: "intern", Body: "Open: #37 Add threads view", CreatedAt: 101, ThreadRootID: 100},
			},
		},
	}
	dir := t.TempDir()
	store, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer store.Close()
	if _, err := store.UpsertSpace(54, "irvc-dev", false, "shared"); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkSeen(54, 101, 101); err != nil {
		t.Fatalf("MarkSeen: %v", err)
	}

	res, err := catchUpChannelWith(src, store, Config{}, "irvc-dev", catchupOpts{
		ChannelID:        54,
		HasExplicitSince: true,
		SinceID:          0,
		Limit:            freshSessionRecentLimit,
	})
	if err != nil {
		t.Fatalf("catchUpChannelWith fresh: %v", err)
	}
	block := formatContextBlock(res)
	for _, want := range []string{
		`100	sean	[replies=1]	@intern list issues`,
		`  101	intern	[thread=100]	Open: #37 Add threads view`,
		`102	sean	@intern update the threads issue`,
	} {
		if !strings.Contains(block, want) {
			t.Fatalf("fresh window missing %q:\n%s", want, block)
		}
	}
	if store.GetCursor(54).LastSeenID != 102 {
		t.Fatalf("expected cursor advanced to 102, got %d", store.GetCursor(54).LastSeenID)
	}
}
