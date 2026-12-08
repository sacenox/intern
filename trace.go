package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const maxTraceOutputBytes = 4096

type TraceLink struct {
	Label string `json:"label"`
	URL   string `json:"url"`
	Kind  string `json:"kind"`
}

type TraceEntry struct {
	Seq         int64       `json:"seq"`
	Timestamp   string      `json:"timestamp"`
	EventSeq    int64       `json:"eventSeq,omitempty"`
	ChannelID   int64       `json:"channelId,omitempty"`
	ChannelName string      `json:"channelName,omitempty"`
	MessageID   int64       `json:"messageId,omitempty"`
	Author      string      `json:"author,omitempty"`
	Source      string      `json:"source"`
	Category    string      `json:"category"`
	Kind        string      `json:"kind"`
	Tool        string      `json:"tool,omitempty"`
	Summary     string      `json:"summary"`
	Command     string      `json:"command,omitempty"`
	Cwd         string      `json:"cwd,omitempty"`
	Status      string      `json:"status"`
	ExitCode    *int        `json:"exitCode,omitempty"`
	DurationMs  int64       `json:"durationMs,omitempty"`
	Links       []TraceLink `json:"links,omitempty"`
	Output      string      `json:"output,omitempty"`
}

type TraceStore struct {
	mu          sync.Mutex
	tracesPath  string
	traces      []TraceEntry
	subscribers map[chan TraceEntry]struct{}
}

var (
	secretIrvcRe       = regexp.MustCompile(`irvc_[A-Za-z0-9_-]{8,}`)
	secretBearerRe     = regexp.MustCompile(`(?i)(Bearer[ \t]+)[A-Za-z0-9._-]{8,}`)
	secretGitHubRe     = regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{10,}\b|\bgithub_pat_[A-Za-z0-9_]{10,}\b`)
	secretSKRe         = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{10,}\b`)
	secretEnvQuotedRe  = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|API_KEY|PASSWORD|PASSWD|AUTH_KEY))=([\'"])([^\'"]+)[\'"]`)
	secretEnvPlainRe   = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|API_KEY|PASSWORD|PASSWD|AUTH_KEY))=([^\s'"` + "`" + `;,&|]+)`)
	urlExtractRe       = regexp.MustCompile(`https?://[^\s<>'"` + "`" + `)\]]+`)
	ghPRURLRe          = regexp.MustCompile(`^https?://github\.com/([^/]+)/([^/]+)/pull/(\d+)`)
	ghIssueURLRe       = regexp.MustCompile(`^https?://github\.com/([^/]+)/([^/]+)/issues/(\d+)`)
	ghRunURLRe         = regexp.MustCompile(`^https?://github\.com/([^/]+)/([^/]+)/actions/runs/(\d+)`)
	ghCommitURLRe      = regexp.MustCompile(`^https?://github\.com/([^/]+)/([^/]+)/commit/([0-9a-fA-F]{7,40})`)
	exitStatusStringRe = regexp.MustCompile(`exit status (\d+)`)
)

func openTraceStore(stateDir string) (*TraceStore, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}
	s := &TraceStore{
		tracesPath:  filepath.Join(stateDir, "traces.jsonl"),
		subscribers: map[chan TraceEntry]struct{}{},
	}
	loaded, err := readTracesFile(s.tracesPath)
	if err != nil {
		return nil, err
	}
	s.traces = loaded
	return s, nil
}

func readTracesFile(path string) ([]TraceEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	defer f.Close()
	var out []TraceEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var tr TraceEntry
		if err := json.Unmarshal([]byte(line), &tr); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		out = append(out, tr)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan %s: %w", path, err)
	}
	return out, nil
}

func (s *TraceStore) Append(entry TraceEntry, extraSecrets ...string) (TraceEntry, error) {
	if strings.TrimSpace(entry.Timestamp) == "" {
		entry.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	entry.Command = scrubSecrets(entry.Command, extraSecrets...)
	entry.Output = truncateOutput(scrubSecrets(entry.Output, extraSecrets...), maxTraceOutputBytes)
	entry.Summary = scrubSecrets(entry.Summary, extraSecrets...)
	entry.Cwd = scrubSecrets(entry.Cwd, extraSecrets...)
	classifyTrace(&entry)
	entry.Summary = scrubSecrets(entry.Summary, extraSecrets...)
	for i := range entry.Links {
		entry.Links[i].URL = scrubSecrets(entry.Links[i].URL, extraSecrets...)
		entry.Links[i].Label = scrubSecrets(entry.Links[i].Label, extraSecrets...)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry.Seq = int64(len(s.traces)) + 1
	raw, err := json.Marshal(entry)
	if err != nil {
		return TraceEntry{}, err
	}
	raw = append(raw, '\n')
	f, err := os.OpenFile(s.tracesPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return TraceEntry{}, fmt.Errorf("open %s: %w", s.tracesPath, err)
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return TraceEntry{}, fmt.Errorf("write %s: %w", s.tracesPath, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return TraceEntry{}, fmt.Errorf("sync %s: %w", s.tracesPath, err)
	}
	if err := f.Close(); err != nil {
		return TraceEntry{}, fmt.Errorf("close %s: %w", s.tracesPath, err)
	}
	s.traces = append(s.traces, entry)
	for ch := range s.subscribers {
		select {
		case ch <- entry:
		default:
		}
	}
	return entry, nil
}

func (s *TraceStore) List(since int64, limit int) []TraceEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []TraceEntry
	for _, tr := range s.traces {
		if tr.Seq > since {
			out = append(out, tr)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	if out == nil {
		return []TraceEntry{}
	}
	return out
}

func (s *TraceStore) Subscribe() (chan TraceEntry, func()) {
	s.mu.Lock()
	ch := make(chan TraceEntry, 64)
	s.subscribers[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subscribers, ch)
		s.mu.Unlock()
	}
}

func scrubSecrets(s string, extra ...string) string {
	if s == "" {
		return ""
	}
	for _, sec := range extra {
		sec = strings.TrimSpace(sec)
		if len(sec) >= 4 {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	if tok := strings.TrimSpace(os.Getenv("INTERN_IRVC_TOKEN")); len(tok) >= 4 {
		s = strings.ReplaceAll(s, tok, "[REDACTED]")
	}
	s = secretEnvQuotedRe.ReplaceAllString(s, `${1}=${2}[REDACTED]${2}`)
	s = secretEnvPlainRe.ReplaceAllString(s, `${1}=[REDACTED]`)
	s = secretIrvcRe.ReplaceAllString(s, `[REDACTED]`)
	s = secretBearerRe.ReplaceAllString(s, `${1}[REDACTED]`)
	s = secretGitHubRe.ReplaceAllString(s, `[REDACTED]`)
	s = secretSKRe.ReplaceAllString(s, `[REDACTED]`)
	return s
}

func truncateOutput(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], "\n") + "\n...[truncated]"
}

func extractLinks(existing []TraceLink, texts ...string) []TraceLink {
	seen := make(map[string]bool, len(existing))
	out := make([]TraceLink, 0, len(existing))
	for _, l := range existing {
		u := strings.TrimSpace(l.URL)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		out = append(out, l)
	}
	for _, text := range texts {
		if text == "" {
			continue
		}
		for _, raw := range urlExtractRe.FindAllString(text, -1) {
			u := strings.TrimRight(raw, ".,;:!?\"'")
			if u == "" || seen[u] {
				continue
			}
			if _, err := url.ParseRequestURI(u); err != nil {
				continue
			}
			seen[u] = true
			out = append(out, describeLink(u))
		}
	}
	return out
}

func describeLink(rawURL string) TraceLink {
	if m := ghPRURLRe.FindStringSubmatch(rawURL); len(m) == 4 {
		return TraceLink{Label: "PR #" + m[3], URL: rawURL, Kind: "github"}
	}
	if m := ghIssueURLRe.FindStringSubmatch(rawURL); len(m) == 4 {
		return TraceLink{Label: "Issue #" + m[3], URL: rawURL, Kind: "github"}
	}
	if m := ghRunURLRe.FindStringSubmatch(rawURL); len(m) == 4 {
		return TraceLink{Label: "Run #" + m[3], URL: rawURL, Kind: "github"}
	}
	if m := ghCommitURLRe.FindStringSubmatch(rawURL); len(m) == 4 {
		sha := m[3]
		if len(sha) > 7 {
			sha = sha[:7]
		}
		return TraceLink{Label: "Commit " + sha, URL: rawURL, Kind: "github"}
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return TraceLink{Label: rawURL, URL: rawURL, Kind: "url"}
	}
	ext := strings.ToLower(path.Ext(parsed.Path))
	if strings.Contains(parsed.Path, "/media/") || ext == ".png" || ext == ".jpg" || ext == ".jpeg" || ext == ".gif" || ext == ".webp" || ext == ".mp4" {
		base := path.Base(parsed.Path)
		if base == "" || base == "/" || base == "." {
			base = "media"
		}
		return TraceLink{Label: base, URL: rawURL, Kind: "media"}
	}
	label := parsed.Host
	if parsed.Path != "" && parsed.Path != "/" {
		p := parsed.Path
		if len(p) > 28 {
			p = p[:28] + "..."
		}
		label += p
	}
	return TraceLink{Label: label, URL: rawURL, Kind: "url"}
}

func classifyTrace(entry *TraceEntry) {
	if strings.TrimSpace(entry.Status) == "" {
		entry.Status = "ok"
	}
	if entry.ExitCode != nil && *entry.ExitCode != 0 && entry.Status == "ok" {
		entry.Status = "error"
	}
	entry.Links = extractLinks(entry.Links, entry.Command, entry.Output, entry.Summary)

	if entry.Category == "" || entry.Kind == "" {
		cat, kind := inferCategoryAndKind(entry)
		if entry.Category == "" {
			entry.Category = cat
		}
		if entry.Kind == "" {
			entry.Kind = kind
		}
	}

	if entry.Status == "error" || entry.Status == "denied" || entry.Status == "timeout" {
		if entry.Category != "effect" && entry.Category != "approval" {
			entry.Category = "error"
		}
	}

	if strings.TrimSpace(entry.Summary) == "" {
		entry.Summary = buildTraceSummary(entry)
	}
}

func inferCategoryAndKind(entry *TraceEntry) (string, string) {
	if entry.Source == "hook:pre" && entry.Status == "denied" {
		return "error", "approval"
	}
	if entry.Source == "commit" {
		return "effect", "git"
	}
	if entry.Source == "pr" {
		return "effect", "github"
	}

	tool := strings.ToLower(strings.TrimSpace(entry.Tool))
	switch tool {
	case "intern_reply", "intern_upload", "intern_react", "intern reply", "intern upload", "intern react":
		return "effect", "chat"
	case "intern_approve", "intern approve":
		return "approval", "approval"
	case "intern commit":
		return "effect", "git"
	case "intern pr":
		return "effect", "github"
	case "call_mcp_tool":
		return "effect", "mcp"
	case "intern_status", "intern_channels", "intern_catchup", "intern_history", "intern_thread", "intern_mark_read", "intern_typing":
		return "read", "mcp"
	case "edit_file", "write_file", "replace_file_content", "multi_replace_file_content", "write_to_file":
		return "milestone", "file"
	case "invoke_subagent", "swarm":
		return "milestone", "subagent"
	case "read_file", "view_file", "view_file_outline", "view_code_item", "grep_search", "find_by_name", "list_dir", "list_resources", "read_resource":
		return "read", "read"
	}

	if entry.Command != "" {
		return classifyCommandLine(entry.Command)
	}
	if entry.Source == "mcp" {
		return "effect", "mcp"
	}
	return "milestone", "command"
}

func classifyCommandLine(cmdLine string) (string, string) {
	bestRank := -1
	bestCat := "milestone"
	bestKind := "command"

	for _, seg := range splitShellSegments(cmdLine) {
		cat, kind, rank := classifyShellSegment(seg)
		if rank > bestRank {
			bestRank = rank
			bestCat = cat
			bestKind = kind
		}
	}
	return bestCat, bestKind
}

func classifyShellSegment(seg string) (string, string, int) {
	fields := strings.Fields(seg)
	for len(fields) > 0 && isEnvAssignment(fields[0]) {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return "read", "read", 0
	}
	bin := filepath.Base(fields[0])
	args := fields[1:]

	switch bin {
	case "intern":
		sub := firstPositional(args, map[string]bool{
			"--config": true, "--irvc-url": true, "--repos-dir": true, "--socket": true, "--state-dir": true, "--token-file": true,
		})
		switch sub {
		case "commit":
			return "effect", "git", 95
		case "pr":
			return "effect", "github", 95
		case "reply", "upload", "react":
			return "effect", "chat", 90
		case "approve":
			return "approval", "approval", 90
		case "status", "active", "channels", "catchup", "history", "thread", "watch":
			return "read", "read", 10
		}
	case "gh":
		pos := positionalArgs(args, map[string]bool{"-R": true, "--repo": true}, 2)
		if len(pos) >= 2 {
			pair := pos[0] + " " + pos[1]
			switch pair {
			case "pr create", "pr merge", "pr review", "pr edit", "pr close", "pr reopen", "pr comment",
				"issue create", "issue close", "issue reopen", "issue comment", "issue edit",
				"release create", "release delete", "run watch", "run rerun", "run cancel":
				return "effect", "github", 100
			case "pr view", "pr list", "pr diff", "pr checks", "pr status",
				"issue view", "issue list", "issue status",
				"run view", "run list", "repo view", "repo list":
				return "read", "read", 15
			}
		}
		if len(pos) >= 1 && (pos[0] == "api" && hasMutatingHTTPFlag(args)) {
			return "effect", "github", 95
		}
		return "read", "read", 15
	case "git":
		sub := firstPositional(args, map[string]bool{
			"-C": true, "-c": true, "--git-dir": true, "--work-tree": true,
		})
		switch sub {
		case "push", "commit", "merge", "rebase", "cherry-pick", "tag", "reset", "revert":
			return "effect", "git", 95
		case "status", "log", "diff", "show", "rev-parse", "ls-files", "remote", "branch", "describe", "blame":
			return "read", "read", 15
		default:
			return "milestone", "git", 45
		}
	case "ssh", "scp", "rsync", "systemctl":
		return "effect", "ssh", 95
	case "curl":
		if hasMutatingHTTPFlag(args) {
			return "effect", "http", 90
		}
		return "read", "read", 15
	case "docker", "kubectl":
		if len(args) > 0 {
			switch args[0] {
			case "push", "apply", "delete", "deploy", "restart", "rollout":
				return "effect", "ssh", 90
			case "ps", "logs", "get", "describe", "inspect":
				return "read", "read", 15
			}
		}
	case "go":
		if len(args) > 0 && (args[0] == "test" || args[0] == "build" || args[0] == "vet" || args[0] == "run") {
			return "milestone", "check", 55
		}
	case "make", "pytest", "cargo", "npm", "pnpm", "yarn", "bun", "agent-browser":
		return "milestone", "check", 55
	case "python", "python3":
		for _, a := range args {
			low := strings.ToLower(a)
			if strings.Contains(low, "verify") || strings.Contains(low, "qa") || strings.Contains(low, "test") {
				return "milestone", "check", 55
			}
		}
		return "milestone", "command", 40
	case "ls", "cat", "head", "tail", "grep", "rg", "find", "fd", "pwd", "which", "stat", "wc", "file", "tree", "env", "printenv", "ps", "ss", "uname":
		return "read", "read", 10
	}
	return "milestone", "command", 40
}

func hasMutatingHTTPFlag(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if (a == "-X" || a == "--request") && i+1 < len(args) {
			m := strings.ToUpper(args[i+1])
			if m == "POST" || m == "PUT" || m == "PATCH" || m == "DELETE" {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-X") && len(a) > 2 {
			m := strings.ToUpper(a[2:])
			if m == "POST" || m == "PUT" || m == "PATCH" || m == "DELETE" {
				return true
			}
		}
		if a == "-d" || a == "--data" || a == "--data-raw" || a == "--data-binary" || a == "-F" || a == "--form" || a == "-T" || a == "--upload-file" {
			return true
		}
	}
	return false
}

func firstPositional(args []string, valueFlags map[string]bool) string {
	pos := positionalArgs(args, valueFlags, 1)
	if len(pos) == 0 {
		return ""
	}
	return pos[0]
}

func positionalArgs(args []string, valueFlags map[string]bool, max int) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if valueFlags[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		out = append(out, a)
		if len(out) >= max {
			break
		}
	}
	return out
}

func buildTraceSummary(entry *TraceEntry) string {
	cmd := compactSingleLine(entry.Command, 96)
	tool := strings.TrimSpace(entry.Tool)
	if entry.Kind == "github" && len(entry.Links) > 0 {
		for _, l := range entry.Links {
			if l.Kind == "github" {
				if cmd != "" {
					prefix := compactCommandPrefix(cmd)
					if prefix != "" {
						return prefix + " -> " + l.Label
					}
				}
				return tool + " -> " + l.Label
			}
		}
	}
	switch strings.ToLower(tool) {
	case "edit_file", "replace_file_content", "multi_replace_file_content":
		if cmd != "" {
			return "edit " + shortPath(cmd)
		}
	case "write_file", "write_to_file":
		if cmd != "" {
			return "write " + shortPath(cmd)
		}
	case "read_file", "view_file":
		if cmd != "" {
			return "read " + shortPath(cmd)
		}
	case "invoke_subagent":
		if cmd != "" {
			return "subagent " + cmd
		}
	case "call_mcp_tool":
		if cmd != "" {
			return "mcp " + cmd
		}
	}
	if cmd != "" {
		return cmd
	}
	if tool != "" {
		return tool
	}
	return "trace"
}

func compactCommandPrefix(cmd string) string {
	fields := strings.Fields(cmd)
	if len(fields) == 0 {
		return ""
	}
	bin := filepath.Base(fields[0])
	if bin == "gh" && len(fields) >= 3 {
		return "gh " + fields[1] + " " + fields[2]
	}
	if bin == "intern" && len(fields) >= 2 {
		return "intern " + fields[1]
	}
	if len(fields) >= 2 {
		return bin + " " + fields[1]
	}
	return bin
}

func compactSingleLine(s string, maxChars int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxChars {
		return string(runes[:maxChars]) + "..."
	}
	return s
}

func shortPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	clean := filepath.Clean(p)
	parts := strings.Split(clean, string(filepath.Separator))
	if len(parts) <= 2 {
		return clean
	}
	return filepath.Join(parts[len(parts)-2], parts[len(parts)-1])
}

func parseExitCodeFromError(errText string) *int {
	m := exitStatusStringRe.FindStringSubmatch(errText)
	if len(m) != 2 {
		return nil
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return nil
	}
	return &n
}
