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
	want := `EVENT dm #2 channel=2("alice") msg=11 by="alice" "hello world"`
	if line != want {
		t.Fatalf("formatWatchLine:\n got: %s\nwant: %s", line, want)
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
}
