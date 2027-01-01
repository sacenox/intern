package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxPersonaFileBytes = 64 * 1024

type MCPServerConfig struct {
	Name    string            `json:"name"`
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

type Config struct {
	IrvcURL              string            `json:"irvc_url"`
	ReposDir             string            `json:"repos_dir"`
	SocketPath           string            `json:"socket_path"`
	StateDir             string            `json:"state_dir"`
	AllowedChannels      []string          `json:"allowed_channels,omitempty"`
	AllowedDMUsers       []string          `json:"allowed_dm_users,omitempty"`
	IgnoredUsers         []string          `json:"ignored_users,omitempty"`
	ChannelScopes        map[string]string `json:"channel_scopes,omitempty"`
	SkillDirs            []string          `json:"skill_dirs,omitempty"`
	PersonaFile          string            `json:"persona_file,omitempty"`
	WorkersEnabled       *bool             `json:"workers_enabled,omitempty"`
	ReplyMode            string            `json:"reply_mode,omitempty"`
	ExtraMCPServers      []MCPServerConfig `json:"extra_mcp_servers,omitempty"`
	ContextInitialLimit  int               `json:"context_initial_limit,omitempty"`
	ContextMaxMessages   int               `json:"context_max_messages,omitempty"`
	ACPCommand           []string          `json:"acp_command,omitempty"`
	ACPModel             string            `json:"acp_model,omitempty"`
	ACPThoughtLevel      string            `json:"acp_thought_level,omitempty"`
	ACPMode              string            `json:"acp_mode,omitempty"`
	SessionIdleTTLSec    int               `json:"session_idle_ttl_sec,omitempty"`
	MaxConcurrentWorkers int               `json:"max_concurrent_workers,omitempty"`
	UIAddr               string            `json:"ui_addr,omitempty"`
	Token                string            `json:"-"`
	PersonaText          string            `json:"-"`
}

func configDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); v != "" {
		return filepath.Join(v, "intern")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "intern")
}

func defaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); v != "" {
		return filepath.Join(v, "intern")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "intern")
}

func defaultSocketPath() string {
	if v := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); v != "" {
		return filepath.Join(v, "intern.sock")
	}
	return filepath.Join(defaultStateDir(), "intern.sock")
}

func defaultConfigPath() string {
	return filepath.Join(configDir(), "config.json")
}

func loadConfig(path string, overrides Config) (Config, error) {
	cfg := Config{
		SocketPath: defaultSocketPath(),
		StateDir:   defaultStateDir(),
	}
	if path == "" {
		path = strings.TrimSpace(os.Getenv("INTERN_CONFIG"))
	}
	if path == "" {
		path = defaultConfigPath()
	}
	if data, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}

	if v := strings.TrimSpace(os.Getenv("INTERN_IRVC_URL")); v != "" {
		cfg.IrvcURL = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_REPOS_DIR")); v != "" {
		cfg.ReposDir = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_SOCKET")); v != "" {
		cfg.SocketPath = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_STATE_DIR")); v != "" {
		cfg.StateDir = v
	}
	if v, ok := os.LookupEnv("INTERN_ALLOWED_CHANNELS"); ok {
		cfg.AllowedChannels = splitCSV(v)
	}
	if v, ok := os.LookupEnv("INTERN_ALLOWED_DM_USERS"); ok {
		cfg.AllowedDMUsers = splitCSV(v)
	}
	if v, ok := os.LookupEnv("INTERN_IGNORED_USERS"); ok {
		cfg.IgnoredUsers = splitCSV(v)
	}
	if v, ok := os.LookupEnv("INTERN_SKILL_DIRS"); ok {
		cfg.SkillDirs = splitCSV(v)
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_PERSONA_FILE")); v != "" {
		cfg.PersonaFile = v
	}
	if v, ok := os.LookupEnv("INTERN_WORKERS_ENABLED"); ok {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			b, err := strconv.ParseBool(trimmed)
			if err != nil {
				return Config{}, fmt.Errorf("invalid INTERN_WORKERS_ENABLED %q: %w", trimmed, err)
			}
			cfg.WorkersEnabled = &b
		}
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_REPLY_MODE")); v != "" {
		cfg.ReplyMode = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_CONTEXT_INITIAL_LIMIT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.ContextInitialLimit = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_CONTEXT_MAX_MESSAGES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.ContextMaxMessages = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_ACP_COMMAND")); v != "" {
		cfg.ACPCommand = strings.Fields(v)
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_ACP_MODEL")); v != "" {
		cfg.ACPModel = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_ACP_THOUGHT_LEVEL")); v != "" {
		cfg.ACPThoughtLevel = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_ACP_MODE")); v != "" {
		cfg.ACPMode = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_SESSION_IDLE_TTL_SEC")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.SessionIdleTTLSec = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_MAX_CONCURRENT_WORKERS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxConcurrentWorkers = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_UI_ADDR")); v != "" {
		cfg.UIAddr = v
	}
	cfg.Token = strings.TrimSpace(os.Getenv("INTERN_IRVC_TOKEN"))

	if overrides.IrvcURL != "" {
		cfg.IrvcURL = overrides.IrvcURL
	}
	if overrides.ReposDir != "" {
		cfg.ReposDir = overrides.ReposDir
	}
	if overrides.SocketPath != "" {
		cfg.SocketPath = overrides.SocketPath
	}
	if overrides.StateDir != "" {
		cfg.StateDir = overrides.StateDir
	}
	if len(overrides.SkillDirs) > 0 {
		cfg.SkillDirs = overrides.SkillDirs
	}
	if len(overrides.IgnoredUsers) > 0 {
		cfg.IgnoredUsers = overrides.IgnoredUsers
	}
	if overrides.PersonaFile != "" {
		cfg.PersonaFile = overrides.PersonaFile
	}
	if overrides.WorkersEnabled != nil {
		b := *overrides.WorkersEnabled
		cfg.WorkersEnabled = &b
	}
	if overrides.ReplyMode != "" {
		cfg.ReplyMode = overrides.ReplyMode
	}
	if len(overrides.ExtraMCPServers) > 0 {
		cfg.ExtraMCPServers = overrides.ExtraMCPServers
	}
	if len(overrides.ACPCommand) > 0 {
		cfg.ACPCommand = overrides.ACPCommand
	}
	if overrides.ACPModel != "" {
		cfg.ACPModel = overrides.ACPModel
	}
	if overrides.ACPThoughtLevel != "" {
		cfg.ACPThoughtLevel = overrides.ACPThoughtLevel
	}
	if overrides.ACPMode != "" {
		cfg.ACPMode = overrides.ACPMode
	}
	if overrides.UIAddr != "" {
		cfg.UIAddr = overrides.UIAddr
	}

	cfg.IrvcURL = strings.TrimRight(strings.TrimSpace(cfg.IrvcURL), "/")
	if cfg.SocketPath == "" {
		cfg.SocketPath = defaultSocketPath()
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir()
	}
	if len(cfg.ACPCommand) == 0 {
		cfg.ACPCommand = []string{"agy", "acp"}
	}
	cfg.ACPMode = strings.TrimSpace(cfg.ACPMode)
	if cfg.ACPMode == "" {
		cfg.ACPMode = "auto"
	}
	cfg.ACPModel = strings.TrimSpace(cfg.ACPModel)
	cfg.ACPThoughtLevel = strings.TrimSpace(cfg.ACPThoughtLevel)
	if cfg.SessionIdleTTLSec <= 0 {
		cfg.SessionIdleTTLSec = 3600
	}
	if cfg.MaxConcurrentWorkers <= 0 {
		cfg.MaxConcurrentWorkers = 6
	}
	cfg.SkillDirs = normalizeSkillDirs(cfg.SkillDirs)
	cfg.PersonaFile = expandUserPath(cfg.PersonaFile)
	if cfg.PersonaFile != "" {
		personaText, err := loadPersonaFile(cfg.PersonaFile)
		if err != nil {
			return Config{}, err
		}
		cfg.PersonaText = personaText
	}
	if err := validateExtraMCPServers(cfg.ExtraMCPServers); err != nil {
		return Config{}, err
	}
	cfg.ReplyMode = strings.ToLower(strings.TrimSpace(cfg.ReplyMode))
	switch cfg.ReplyMode {
	case "", "thread", "channel":
	default:
		return Config{}, fmt.Errorf("invalid reply_mode %q: use \"thread\" or \"channel\"", cfg.ReplyMode)
	}
	cfg.UIAddr = strings.TrimSpace(cfg.UIAddr)
	if cfg.UIAddr != "" {
		if err := validateLoopbackAddr(cfg.UIAddr); err != nil {
			return Config{}, fmt.Errorf("invalid ui_addr %q: %w", cfg.UIAddr, err)
		}
	}
	return cfg, nil
}

// validateLoopbackAddr ensures the local web UI bind address strictly targets loopback
// (127.0.0.1, ::1, or localhost) with a valid TCP port (0..65535).
func validateLoopbackAddr(addr string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("must be host:port (for example 127.0.0.1:7842): %w", err)
	}
	if host == "" {
		return errors.New("host is required and must be loopback (127.0.0.1, ::1, or localhost)")
	}
	if !isStrictTCPPort(portStr, true) {
		return fmt.Errorf("invalid port %q", portStr)
	}
	if host == "127.0.0.1" || host == "::1" || strings.EqualFold(host, "localhost") {
		return nil
	}
	return fmt.Errorf("host %q is not loopback; only 127.0.0.1, ::1, or localhost is allowed", host)
}

func isStrictTCPPort(raw string, allowZero bool) bool {
	if raw == "" {
		return false
	}
	if raw == "0" {
		return allowZero
	}
	if raw[0] == '0' {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	p, err := strconv.Atoi(raw)
	return err == nil && p >= 1 && p <= 65535
}

func splitCSV(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (c Config) workersEnabled() bool {
	if c.WorkersEnabled == nil {
		return true
	}
	return *c.WorkersEnabled
}

func (c Config) replyMode() string {
	if strings.EqualFold(strings.TrimSpace(c.ReplyMode), "channel") {
		return "channel"
	}
	return "thread"
}

func (c Config) isIgnoredUser(username string) bool {
	target := strings.TrimPrefix(strings.TrimSpace(username), "@")
	if target == "" || len(c.IgnoredUsers) == 0 {
		return false
	}
	for _, u := range c.IgnoredUsers {
		trimmed := strings.TrimPrefix(strings.TrimSpace(u), "@")
		if trimmed != "" && strings.EqualFold(trimmed, target) {
			return true
		}
	}
	return false
}

func loadPersonaFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read persona_file %s: %w", path, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat persona_file %s: %w", path, err)
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("persona_file %s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPersonaFileBytes+1))
	if err != nil {
		return "", fmt.Errorf("read persona_file %s: %w", path, err)
	}
	if len(data) > maxPersonaFileBytes {
		return "", fmt.Errorf("persona_file %s exceeds maximum size of %d bytes", path, maxPersonaFileBytes)
	}
	if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		return "", fmt.Errorf("persona_file %s must be valid UTF-8 text", path)
	}
	return strings.TrimSpace(string(data)), nil
}

func validateExtraMCPServers(servers []MCPServerConfig) error {
	seen := make(map[string]struct{}, len(servers))
	for i := range servers {
		name := strings.TrimSpace(servers[i].Name)
		if name == "" {
			return fmt.Errorf("extra_mcp_servers[%d]: name is required", i)
		}
		if strings.ContainsAny(name, " \t\r\n/") || strings.Contains(name, "__") {
			return fmt.Errorf("extra_mcp_servers[%d]: invalid server name %q", i, name)
		}
		if isInternServerName(name) {
			return fmt.Errorf("extra_mcp_servers[%d]: server name %q is reserved for built-in intern MCP", i, name)
		}
		low := strings.ToLower(name)
		if _, dup := seen[low]; dup {
			return fmt.Errorf("extra_mcp_servers[%d]: duplicate server name %q", i, name)
		}
		seen[low] = struct{}{}

		cmd := strings.TrimSpace(servers[i].Command)
		if cmd == "" {
			return fmt.Errorf("extra_mcp_servers[%d] (%s): command is required", i, name)
		}
		servers[i].Name = name
		servers[i].Command = cmd
	}
	return nil
}

func (c Config) allowsEvent(kind string, ch IrvcChannel, author string) bool {
	if c.isIgnoredUser(author) {
		return false
	}
	if kind == "dm" || ch.Type == "dm" {
		if len(c.AllowedDMUsers) == 0 {
			return false
		}
		target := author
		if target == "" {
			target = ch.Name
		}
		targetLower := strings.ToLower(target)
		for _, u := range c.AllowedDMUsers {
			trimmed := strings.TrimSpace(u)
			if trimmed == "" {
				continue
			}
			if trimmed == "*" || strings.EqualFold(trimmed, target) {
				return true
			}
			if strings.Contains(trimmed, "*") && matchGlob(strings.ToLower(trimmed), targetLower) {
				return true
			}
		}
		return false
	}
	if len(c.AllowedChannels) == 0 {
		return false
	}
	idStr := strconv.FormatInt(ch.ID, 10)
	chLower := strings.ToLower(ch.Name)
	for _, allowed := range c.AllowedChannels {
		trimmed := strings.TrimPrefix(strings.TrimSpace(allowed), "#")
		if trimmed == "" {
			continue
		}
		if trimmed == "*" || trimmed == idStr || strings.EqualFold(trimmed, ch.Name) {
			return true
		}
		if strings.Contains(trimmed, "*") && matchGlob(strings.ToLower(trimmed), chLower) {
			return true
		}
	}
	return false
}

func (c Config) channelScope(ch IrvcChannel) string {
	idStr := strconv.FormatInt(ch.ID, 10)
	for k, v := range c.ChannelScopes {
		trimmed := strings.TrimPrefix(strings.TrimSpace(k), "#")
		if trimmed == idStr || strings.EqualFold(trimmed, ch.Name) {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	if ch.Type == "dm" {
		return "private"
	}
	return "shared"
}

func (c Config) allowsChannel(ch IrvcChannel) bool {
	return c.allowsEvent("mention", ch, "")
}

func (c Config) allowsChannelOrDM(ch IrvcChannel, author string) bool {
	if ch.Type == "dm" {
		return c.allowsEvent("dm", ch, author)
	}
	return c.allowsChannel(ch)
}

func (c Config) contextInitialLimit() int {
	if c.ContextInitialLimit > 0 {
		return c.ContextInitialLimit
	}
	return defaultContextInitialLimit
}

func (c Config) contextMaxMessages() int {
	if c.ContextMaxMessages > 0 {
		return c.ContextMaxMessages
	}
	return defaultContextMaxMessages
}

func matchGlob(pattern, text string) bool {
	p, t := 0, 0
	starIdx, matchIdx := -1, 0
	for t < len(text) {
		if p < len(pattern) && pattern[p] == text[t] {
			p++
			t++
		} else if p < len(pattern) && pattern[p] == '*' {
			starIdx = p
			matchIdx = t
			p++
		} else if starIdx != -1 {
			p = starIdx + 1
			matchIdx++
			t = matchIdx
		} else {
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}
