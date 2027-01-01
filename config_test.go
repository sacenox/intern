package main

import (
	"os"
	"path/filepath"
	"strings"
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

func TestConfigWorkersEnabledPersonaAndExtraMCPServers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.Unsetenv("INTERN_WORKERS_ENABLED")
	_ = os.Unsetenv("INTERN_PERSONA_FILE")

	// Default config keeps workers enabled and persona empty.
	defCfg, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !defCfg.workersEnabled() || defCfg.PersonaText != "" || len(defCfg.ExtraMCPServers) != 0 {
		t.Fatalf("unexpected defaults: workersEnabled=%v persona=%q extras=%v", defCfg.workersEnabled(), defCfg.PersonaText, defCfg.ExtraMCPServers)
	}

	personaPath := filepath.Join(home, "red-persona.md")
	if err := os.WriteFile(personaPath, []byte("\nYou are Red, a chaotic shitposter.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	rawCfg := `{
		"workers_enabled": false,
		"persona_file": "~/red-persona.md",
		"extra_mcp_servers": [
			{
				"name": "websearch",
				"command": "npx",
				"args": ["-y", "websearch-mcp"],
				"env": {"Z_KEY": "z", "A_KEY": "a"}
			}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(rawCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(cfgPath, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.workersEnabled() {
		t.Fatal("expected workers_enabled=false from config.json")
	}
	if cfg.PersonaFile != personaPath {
		t.Fatalf("PersonaFile = %q, want %q", cfg.PersonaFile, personaPath)
	}
	if cfg.PersonaText != "You are Red, a chaotic shitposter." {
		t.Fatalf("PersonaText = %q", cfg.PersonaText)
	}
	if len(cfg.ExtraMCPServers) != 1 || cfg.ExtraMCPServers[0].Name != "websearch" {
		t.Fatalf("ExtraMCPServers = %+v", cfg.ExtraMCPServers)
	}

	// Env overrides for INTERN_WORKERS_ENABLED and INTERN_PERSONA_FILE.
	altPersona := filepath.Join(t.TempDir(), "alt.md")
	if err := os.WriteFile(altPersona, []byte("Alternate persona"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INTERN_WORKERS_ENABLED", "true")
	t.Setenv("INTERN_PERSONA_FILE", altPersona)
	envCfg, err := loadConfig(cfgPath, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !envCfg.workersEnabled() || envCfg.PersonaText != "Alternate persona" {
		t.Fatalf("env overrides failed: workers=%v persona=%q", envCfg.workersEnabled(), envCfg.PersonaText)
	}

	// Invalid INTERN_WORKERS_ENABLED fails cleanly.
	t.Setenv("INTERN_WORKERS_ENABLED", "notabool")
	if _, err := loadConfig(cfgPath, Config{}); err == nil {
		t.Fatal("expected invalid INTERN_WORKERS_ENABLED error")
	}
	_ = os.Unsetenv("INTERN_WORKERS_ENABLED")
	_ = os.Unsetenv("INTERN_PERSONA_FILE")

	// Missing, non-UTF-8, or oversized persona files fail loadConfig.
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{PersonaFile: filepath.Join(t.TempDir(), "nope.md")}); err == nil {
		t.Fatal("expected error for missing persona_file")
	}
	badUTF8 := filepath.Join(t.TempDir(), "bad.bin")
	if err := os.WriteFile(badUTF8, []byte{0xff, 0xfe, 0x00}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{PersonaFile: badUTF8}); err == nil {
		t.Fatal("expected error for non-UTF-8 persona_file")
	}
	tooBig := filepath.Join(t.TempDir(), "huge.md")
	if err := os.WriteFile(tooBig, []byte(strings.Repeat("a", maxPersonaFileBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{PersonaFile: tooBig}); err == nil {
		t.Fatal("expected error for oversized persona_file")
	}

	// ExtraMCPServers validation: reject reserved "intern", duplicates, empty name/command, invalid names.
	badServers := [][]MCPServerConfig{
		{{Name: "", Command: "cmd"}},
		{{Name: "intern", Command: "cmd"}},
		{{Name: "INTERN", Command: "cmd"}},
		{{Name: "intern_deadbeef", Command: "cmd"}},
		{{Name: "bad__name", Command: "cmd"}},
		{{Name: "bad name", Command: "cmd"}},
		{{Name: "websearch", Command: ""}},
		{{Name: "websearch", Command: "a"}, {Name: "WebSearch", Command: "b"}},
	}
	for _, servers := range badServers {
		if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{ExtraMCPServers: servers}); err == nil {
			t.Errorf("expected validation error for ExtraMCPServers=%+v", servers)
		}
	}
}

func TestConfigIgnoredUsers(t *testing.T) {
	ch := IrvcChannel{ID: 10, Type: "text", Name: "shitposting"}
	dm := IrvcChannel{ID: 11, Type: "dm", Name: "intern"}

	cfg := Config{
		AllowedChannels: []string{"shitposting"},
		AllowedDMUsers:  []string{"*"},
		IgnoredUsers:    []string{"Intern", "@other-bot"},
	}
	if cfg.allowsEvent("mention", ch, "intern") {
		t.Fatal("expected case-insensitive ignored user rejected in channel")
	}
	if cfg.allowsEvent("mention", ch, "OTHER-BOT") {
		t.Fatal("expected @-prefixed ignored user rejected in channel")
	}
	if cfg.allowsEvent("dm", dm, "intern") {
		t.Fatal("expected ignored user rejected in DM")
	}
	if !cfg.allowsEvent("mention", ch, "xonecas") {
		t.Fatal("expected non-ignored user allowed in channel")
	}

	t.Setenv("INTERN_IGNORED_USERS", " intern , @helper ")
	loaded, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.isIgnoredUser("INTERN") || !loaded.isIgnoredUser("helper") || loaded.isIgnoredUser("alice") {
		t.Fatalf("unexpected INTERN_IGNORED_USERS matching: %v", loaded.IgnoredUsers)
	}
}

func TestConfigReplyMode(t *testing.T) {
	_ = os.Unsetenv("INTERN_REPLY_MODE")

	// Default (unset) resolves to "thread".
	defCfg, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{})
	if err != nil {
		t.Fatal(err)
	}
	if defCfg.ReplyMode != "" || defCfg.replyMode() != "thread" {
		t.Fatalf("default ReplyMode = %q (%q), want \"\" (thread)", defCfg.ReplyMode, defCfg.replyMode())
	}

	// Explicit "thread" and "channel" via config.json.
	for _, want := range []string{"thread", "channel"} {
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(`{"reply_mode":"`+strings.ToUpper(want)+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := loadConfig(cfgPath, Config{})
		if err != nil {
			t.Fatalf("loadConfig(%q) error: %v", want, err)
		}
		if cfg.ReplyMode != want || cfg.replyMode() != want {
			t.Fatalf("ReplyMode = %q (%q), want %q", cfg.ReplyMode, cfg.replyMode(), want)
		}
	}

	// INTERN_REPLY_MODE env overrides config.json.
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"reply_mode":"thread"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INTERN_REPLY_MODE", "channel")
	envCfg, err := loadConfig(cfgPath, Config{})
	if err != nil {
		t.Fatal(err)
	}
	if envCfg.replyMode() != "channel" {
		t.Fatalf("INTERN_REPLY_MODE override = %q, want channel", envCfg.replyMode())
	}

	// Unknown value fails validation.
	t.Setenv("INTERN_REPLY_MODE", "inline")
	if _, err := loadConfig(cfgPath, Config{}); err == nil {
		t.Fatal("expected error for invalid INTERN_REPLY_MODE")
	}
	_ = os.Unsetenv("INTERN_REPLY_MODE")
	if _, err := loadConfig(filepath.Join(t.TempDir(), "missing.json"), Config{ReplyMode: "bogus"}); err == nil {
		t.Fatal("expected error for invalid ReplyMode override")
	}
}
