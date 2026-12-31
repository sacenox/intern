package main

import (
	"os"
	"path/filepath"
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

func TestConfigSkillDirsAndTildeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("INTERN_SKILL_DIRS", "")

	// Default config has no skill_dirs.
	defCfg, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if len(defCfg.SkillDirs) != 0 {
		t.Fatalf("default SkillDirs = %v, want empty", defCfg.SkillDirs)
	}

	// Unset env var so config.json takes effect.
	_ = os.Unsetenv("INTERN_SKILL_DIRS")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"skill_dirs":["~/my-skills", " /opt/shared-skills ", ""]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath, Config{})
	if err != nil {
		t.Fatal(err)
	}
	wantFromFile := []string{filepath.Join(home, "my-skills"), "/opt/shared-skills"}
	if len(cfg.SkillDirs) != len(wantFromFile) || cfg.SkillDirs[0] != wantFromFile[0] || cfg.SkillDirs[1] != wantFromFile[1] {
		t.Fatalf("config.json SkillDirs = %v, want %v", cfg.SkillDirs, wantFromFile)
	}

	// INTERN_SKILL_DIRS overrides config.json with trimmed comma-separated entries and ~/ expansion.
	t.Setenv("INTERN_SKILL_DIRS", " ~/env-skills , /srv/skills , ")
	envCfg, err := loadConfig(cfgPath, Config{})
	if err != nil {
		t.Fatal(err)
	}
	wantFromEnv := []string{filepath.Join(home, "env-skills"), "/srv/skills"}
	if len(envCfg.SkillDirs) != len(wantFromEnv) || envCfg.SkillDirs[0] != wantFromEnv[0] || envCfg.SkillDirs[1] != wantFromEnv[1] {
		t.Fatalf("env SkillDirs = %v, want %v", envCfg.SkillDirs, wantFromEnv)
	}
}
