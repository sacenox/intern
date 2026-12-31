package main

import (
	"testing"
)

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
