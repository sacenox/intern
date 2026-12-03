package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	IrvcURL            string            `json:"irvc_url"`
	ReposDir           string            `json:"repos_dir"`
	SocketPath         string            `json:"socket_path"`
	StateDir           string            `json:"state_dir"`
	AllowedChannels    []string          `json:"allowed_channels,omitempty"`
	AllowedDMUsers     []string          `json:"allowed_dm_users,omitempty"`
	ChannelScopes      map[string]string `json:"channel_scopes,omitempty"`
	ApprovalChannel    string            `json:"approval_channel,omitempty"`
	ApprovalRouting    string            `json:"approval_routing,omitempty"`
	ApprovalUsers      []string          `json:"approval_users,omitempty"`
	ApprovalAllow      []string          `json:"approval_allow,omitempty"`
	ApprovalAsk        []string          `json:"approval_ask,omitempty"`
	ApprovalTimeoutSec int               `json:"approval_timeout_sec,omitempty"`
	Token              string            `json:"-"`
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
	if v := strings.TrimSpace(os.Getenv("INTERN_APPROVAL_CHANNEL")); v != "" {
		cfg.ApprovalChannel = v
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_APPROVAL_ROUTING")); v != "" {
		cfg.ApprovalRouting = strings.ToLower(v)
	}
	if v, ok := os.LookupEnv("INTERN_APPROVAL_USERS"); ok {
		cfg.ApprovalUsers = splitCSV(v)
	}
	if v, ok := os.LookupEnv("INTERN_APPROVAL_ALLOW"); ok {
		cfg.ApprovalAllow = splitCSV(v)
	}
	if v, ok := os.LookupEnv("INTERN_APPROVAL_ASK"); ok {
		cfg.ApprovalAsk = splitCSV(v)
	}
	if v := strings.TrimSpace(os.Getenv("INTERN_APPROVAL_TIMEOUT_SEC")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.ApprovalTimeoutSec = n
		}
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

	cfg.IrvcURL = strings.TrimRight(strings.TrimSpace(cfg.IrvcURL), "/")
	if cfg.SocketPath == "" {
		cfg.SocketPath = defaultSocketPath()
	}
	if cfg.StateDir == "" {
		cfg.StateDir = defaultStateDir()
	}
	if cfg.ApprovalTimeoutSec <= 0 {
		cfg.ApprovalTimeoutSec = 180
	}
	cfg.ApprovalRouting = strings.ToLower(strings.TrimSpace(cfg.ApprovalRouting))
	if cfg.ApprovalRouting == "" {
		cfg.ApprovalRouting = "active"
	}
	return cfg, nil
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

func (c Config) allowsEvent(kind string, ch IrvcChannel, author string) bool {
	if kind == "dm" || ch.Type == "dm" {
		if c.AllowedDMUsers == nil {
			return true
		}
		for _, u := range c.AllowedDMUsers {
			if strings.EqualFold(u, author) {
				return true
			}
		}
		return false
	}
	if c.AllowedChannels == nil {
		return true
	}
	idStr := strconv.FormatInt(ch.ID, 10)
	for _, allowed := range c.AllowedChannels {
		trimmed := strings.TrimPrefix(allowed, "#")
		if trimmed == idStr || strings.EqualFold(trimmed, ch.Name) {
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

func (c Config) approvers() []string {
	if c.ApprovalUsers != nil {
		return c.ApprovalUsers
	}
	return c.AllowedDMUsers
}

func (c Config) canApprove(username string) bool {
	list := c.approvers()
	if list == nil {
		return true
	}
	for _, u := range list {
		if strings.EqualFold(u, username) {
			return true
		}
	}
	return false
}

func commandAutoAllowed(cmd string, allow, ask []string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	for _, pat := range ask {
		if matchesCommandPattern(cmd, pat) {
			return false
		}
	}
	for _, pat := range allow {
		if matchesCommandPattern(cmd, pat) {
			return true
		}
	}
	return false
}

func matchesCommandPattern(cmd, pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	if strings.Contains(pattern, "*") {
		return matchGlob(pattern, cmd)
	}
	return cmd == pattern || strings.HasPrefix(cmd, pattern+" ")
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
