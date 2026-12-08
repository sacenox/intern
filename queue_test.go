package main

import (
	"testing"
)

func TestEventQueueAppendDedupAndCursor(t *testing.T) {
	dir := t.TempDir()
	q, err := openEventQueue(dir)
	if err != nil {
		t.Fatalf("openEventQueue: %v", err)
	}

	ev1, added, err := q.Append(QueueEvent{
		Kind:        "mention",
		ChannelID:   1,
		ChannelType: "text",
		ChannelName: "general",
		MessageID:   10,
		Author:      "alice",
		Body:        "@intern check tests",
	})
	if err != nil || !added || ev1.Seq != 1 {
		t.Fatalf("first append: ev=%+v added=%v err=%v", ev1, added, err)
	}

	_, added, err = q.Append(QueueEvent{
		Kind:      "mention",
		ChannelID: 1,
		MessageID: 10,
		Author:    "alice",
		Body:      "duplicate",
	})
	if err != nil || added {
		t.Fatalf("duplicate append should be skipped: added=%v err=%v", added, err)
	}

	ev2, added, err := q.Append(QueueEvent{
		Kind:        "dm",
		ChannelID:   2,
		ChannelType: "dm",
		ChannelName: "alice",
		MessageID:   11,
		Author:      "alice",
		Body:        "hello\nworld",
	})
	if err != nil || !added || ev2.Seq != 2 {
		t.Fatalf("second append: ev=%+v added=%v err=%v", ev2, added, err)
	}

	if err := q.Advance(1); err != nil {
		t.Fatalf("Advance: %v", err)
	}

	reopened, err := openEventQueue(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	total, unread, cursor := reopened.Stats()
	if total != 2 || unread != 1 || cursor != 1 {
		t.Fatalf("stats after reopen: total=%d unread=%d cursor=%d", total, unread, cursor)
	}

	backlog, _, unsub := reopened.BacklogAndSubscribe("")
	defer unsub()
	if len(backlog) != 1 || backlog[0].Seq != 2 {
		t.Fatalf("unexpected backlog: %+v", backlog)
	}
	line := formatWatchLine(backlog[0])
	want := `EVENT dm #2 channel=2("alice") scope=private msg=11 by="alice" "hello world"`
	if line != want {
		t.Fatalf("formatWatchLine:\n got: %s\nwant: %s", line, want)
	}

	threadLine := formatWatchLine(QueueEvent{
		Seq:          3,
		Kind:         "mention",
		ChannelID:    1,
		ChannelType:  "text",
		ChannelName:  "dev",
		Scope:        "shared",
		MessageID:    25,
		ReplyToID:    20,
		ThreadRootID: 15,
		Author:       "alice",
		Body:         "@intern check",
	})
	wantThread := `EVENT mention #3 channel=1("dev") scope=shared msg=25 reply_to=20 thread=15 by="alice" "@intern check"`
	if threadLine != wantThread {
		t.Fatalf("formatWatchLine thread:\n got: %s\nwant: %s", threadLine, wantThread)
	}
}

func TestMentionsUser(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{"@intern hi", true},
		{"hey @INTERN, look", true},
		{"email@intern.io", false},
		{"/me pokes @intern", false},
		{"@intern-dev hi", false},
		{"hello world", false},
	}
	for _, tc := range cases {
		if got := mentionsUser(tc.body, "intern"); got != tc.want {
			t.Errorf("mentionsUser(%q): got %v, want %v", tc.body, got, tc.want)
		}
	}
}

func TestConfigAllowsEvent(t *testing.T) {
	devCh := IrvcChannel{ID: 54, Type: "text", Name: "dev"}
	offCh := IrvcChannel{ID: 6, Type: "text", Name: "random"}
	dmCh := IrvcChannel{ID: 55, Type: "dm", Name: "alice"}

	open := Config{}
	if !open.allowsEvent("mention", offCh, "bob") || !open.allowsEvent("dm", dmCh, "bob") {
		t.Fatal("nil allowlists should allow all")
	}

	scoped := Config{
		AllowedChannels: []string{"#dev"},
		AllowedDMUsers:  []string{"alice"},
	}
	if !scoped.allowsEvent("mention", devCh, "bob") {
		t.Fatal("expected #dev mention allowed")
	}
	if scoped.allowsEvent("mention", offCh, "alice") {
		t.Fatal("expected #random mention denied")
	}
	if !scoped.allowsEvent("dm", dmCh, "Alice") {
		t.Fatal("expected alice DM allowed")
	}
	if scoped.allowsEvent("dm", dmCh, "bob") {
		t.Fatal("expected bob DM denied")
	}

	none := Config{AllowedChannels: []string{}, AllowedDMUsers: []string{}}
	if none.allowsEvent("mention", devCh, "alice") || none.allowsEvent("dm", dmCh, "alice") {
		t.Fatal("empty non-nil allowlists should deny all")
	}

	scoped.ChannelScopes = map[string]string{"#dev": "internal"}
	if got := scoped.channelScope(devCh); got != "internal" {
		t.Fatalf("expected override scope internal, got %q", got)
	}
	if got := scoped.channelScope(offCh); got != "shared" {
		t.Fatalf("expected default text scope shared, got %q", got)
	}
	if got := scoped.channelScope(dmCh); got != "private" {
		t.Fatalf("expected default dm scope private, got %q", got)
	}
}

func TestEventQueueOutOfOrderAckAndCompaction(t *testing.T) {
	dir := t.TempDir()
	q, err := openEventQueue(dir)
	if err != nil {
		t.Fatalf("openEventQueue: %v", err)
	}
	_, _, _ = q.Append(QueueEvent{Kind: "mention", ChannelID: 1, ChannelName: "general", MessageID: 10, Author: "alice", Body: "one"})
	_, _, _ = q.Append(QueueEvent{Kind: "dm", ChannelID: 2, ChannelType: "dm", ChannelName: "alice", MessageID: 11, Author: "alice", Body: "two"})
	_, _, _ = q.Append(QueueEvent{Kind: "mention", ChannelID: 1, ChannelName: "general", MessageID: 12, Author: "alice", Body: "three"})

	if err := q.Ack(2); err != nil {
		t.Fatalf("Ack(2): %v", err)
	}
	total, unread, cursor := q.Stats()
	if total != 3 || unread != 2 || cursor != 0 {
		t.Fatalf("after Ack(2): total=%d unread=%d cursor=%d", total, unread, cursor)
	}

	reopened, err := openEventQueue(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	total, unread, cursor = reopened.Stats()
	if total != 3 || unread != 2 || cursor != 0 {
		t.Fatalf("after reopen: total=%d unread=%d cursor=%d", total, unread, cursor)
	}
	dmBacklog, _, unsubDM := reopened.BacklogAndSubscribe("alice")
	unsubDM()
	if len(dmBacklog) != 0 {
		t.Fatalf("expected alice backlog empty after Ack(2), got %+v", dmBacklog)
	}
	genBacklog, _, unsubGen := reopened.BacklogAndSubscribe("general")
	unsubGen()
	if len(genBacklog) != 2 || genBacklog[0].Seq != 1 || genBacklog[1].Seq != 3 {
		t.Fatalf("expected general backlog [1,3], got %+v", genBacklog)
	}

	if err := reopened.Ack(1); err != nil {
		t.Fatalf("Ack(1): %v", err)
	}
	total, unread, cursor = reopened.Stats()
	if total != 3 || unread != 1 || cursor != 2 {
		t.Fatalf("expected cursor compacted to 2 after Ack(1): total=%d unread=%d cursor=%d", total, unread, cursor)
	}
}
