package main

import (
	"testing"
)

func TestEventQueueAppendDedupAndOutOfOrderAck(t *testing.T) {
	dir := t.TempDir()
	q, err := openEventQueue(dir)
	if err != nil {
		t.Fatalf("openEventQueue: %v", err)
	}

	ev1, added, err := q.Append(QueueEvent{
		Kind:        "mention",
		ChannelID:   54,
		ChannelType: "text",
		ChannelName: "irvc-dev",
		MessageID:   10,
		Author:      "sean",
		Body:        "@intern check tests",
	})
	if err != nil || !added || ev1.Seq != 1 {
		t.Fatalf("first append: ev=%+v added=%v err=%v", ev1, added, err)
	}

	_, added, err = q.Append(QueueEvent{
		Kind:      "mention",
		ChannelID: 54,
		MessageID: 10,
		Author:    "sean",
		Body:      "duplicate",
	})
	if err != nil || added {
		t.Fatalf("duplicate append should be skipped: added=%v err=%v", added, err)
	}

	ev2, added, err := q.Append(QueueEvent{
		Kind:        "dm",
		ChannelID:   55,
		ChannelType: "dm",
		ChannelName: "sean",
		MessageID:   11,
		Author:      "sean",
		Body:        "hello\nworld",
	})
	if err != nil || !added || ev2.Seq != 2 {
		t.Fatalf("second append: ev=%+v added=%v err=%v", ev2, added, err)
	}

	if err := q.Advance(2); err != nil {
		t.Fatalf("Advance out-of-order 2: %v", err)
	}
	total, unread, cursor := q.Stats()
	if total != 2 || unread != 1 || cursor != 0 {
		t.Fatalf("expected cursor 0 while seq 1 pending: total=%d unread=%d cursor=%d", total, unread, cursor)
	}

	restarted, err := openEventQueue(dir)
	if err != nil {
		t.Fatalf("reopen with pending gap: %v", err)
	}
	backlog, _, unsub := restarted.BacklogAndSubscribe("")
	unsub()
	if len(backlog) != 1 || backlog[0].Seq != 1 {
		t.Fatalf("restart must replay only the unacked event: %+v", backlog)
	}

	if err := q.Advance(1); err != nil {
		t.Fatalf("Advance 1: %v", err)
	}
	reopened, err := openEventQueue(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	total, unread, cursor = reopened.Stats()
	if total != 2 || unread != 0 || cursor != 2 {
		t.Fatalf("stats after contiguous ack + reopen: total=%d unread=%d cursor=%d", total, unread, cursor)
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

func TestConfigAllowsEventAndGlobs(t *testing.T) {
	irvcDev := IrvcChannel{ID: 54, Type: "text", Name: "irvc-dev"}
	gameDev := IrvcChannel{ID: 73, Type: "text", Name: "group-game-dev"}
	general := IrvcChannel{ID: 1, Type: "text", Name: "general"}
	dmCh := IrvcChannel{ID: 55, Type: "dm", Name: "sean"}

	closed := Config{}
	if closed.allowsEvent("mention", general, "bob") || closed.allowsEvent("dm", dmCh, "bob") {
		t.Fatal("unset allowlists must fail closed")
	}

	wildcard := Config{AllowedChannels: []string{"*"}, AllowedDMUsers: []string{"*"}}
	if !wildcard.allowsEvent("mention", general, "bob") || !wildcard.allowsEvent("dm", dmCh, "bob") {
		t.Fatal("wildcard * should allow all")
	}

	scoped := Config{
		AllowedChannels: []string{"*-dev"},
		AllowedDMUsers:  []string{"sean"},
	}
	if !scoped.allowsEvent("mention", irvcDev, "bob") || !scoped.allowsEvent("mention", gameDev, "bob") {
		t.Fatal("expected *-dev glob to match irvc-dev and group-game-dev")
	}
	if scoped.allowsEvent("mention", general, "sean") {
		t.Fatal("expected #general denied by *-dev")
	}
	if !scoped.allowsEvent("dm", dmCh, "Sean") {
		t.Fatal("expected sean DM allowed")
	}
	if scoped.allowsEvent("dm", dmCh, "bob") {
		t.Fatal("expected bob DM denied")
	}

	none := Config{AllowedChannels: []string{}, AllowedDMUsers: []string{}}
	if none.allowsEvent("mention", irvcDev, "sean") || none.allowsEvent("dm", dmCh, "sean") {
		t.Fatal("empty non-nil allowlists should deny all")
	}

	scoped.ChannelScopes = map[string]string{"#irvc-dev": "private"}
	if got := scoped.channelScope(irvcDev); got != "private" {
		t.Fatalf("expected override scope private, got %q", got)
	}
	if got := scoped.channelScope(gameDev); got != "shared" {
		t.Fatalf("expected default text scope shared, got %q", got)
	}
	if got := scoped.channelScope(dmCh); got != "private" {
		t.Fatalf("expected default dm scope private, got %q", got)
	}
}
