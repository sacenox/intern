package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rem := b.max - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func formatPRFooter(ctx ActiveContext) string {
	if !ctx.HasEvent {
		return "\n\n---\nOpened via intern"
	}
	loc := "#" + ctx.ChannelName
	if ctx.ChannelType == "dm" {
		loc = "DM"
	}
	if ctx.ThreadRootID > 0 {
		return fmt.Sprintf("\n\n---\nRequested by @%s in %s (thread #%d, msg #%d) via intern", ctx.Author, loc, ctx.ThreadRootID, ctx.MessageID)
	}
	return fmt.Sprintf("\n\n---\nRequested by @%s in %s (msg #%d) via intern", ctx.Author, loc, ctx.MessageID)
}

func appendPRFooter(body string, ctx ActiveContext) string {
	trimmed := strings.TrimRight(body, " \t\r\n")
	if strings.Contains(trimmed, "via intern") {
		return trimmed
	}
	footer := formatPRFooter(ctx)
	if trimmed == "" {
		return strings.TrimLeft(footer, "\n")
	}
	return trimmed + footer
}

func runCommitCommand(client *DaemonClient, cfg Config, args []string) error {
	var repoDir string
	var coAuthor string
	var noCoAuthor bool
	var gitArgs []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--repo":
			if i+1 >= len(args) {
				return errors.New("--repo requires a path")
			}
			repoDir = args[i+1]
			i++
		case strings.HasPrefix(arg, "--repo="):
			repoDir = strings.TrimPrefix(arg, "--repo=")
		case arg == "--co-author":
			if i+1 >= len(args) {
				return errors.New("--co-author requires a value like \"Name <email>\"")
			}
			coAuthor = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--co-author="):
			coAuthor = strings.TrimSpace(strings.TrimPrefix(arg, "--co-author="))
		case arg == "--no-co-author":
			noCoAuthor = true
		default:
			gitArgs = append(gitArgs, arg)
		}
	}

	if !noCoAuthor && coAuthor == "" && client != nil {
		if ctx, err := client.Active(); err == nil && ctx.HasEvent {
			coAuthor = strings.TrimSpace(ctx.CoAuthor)
			if coAuthor == "" {
				coAuthor = cfg.coAuthorFor(ctx.Author)
			}
		}
	}

	cmdArgs := []string{}
	if repoDir != "" {
		cmdArgs = append(cmdArgs, "-C", repoDir)
	}
	cmdArgs = append(cmdArgs, "commit")
	if !noCoAuthor && coAuthor != "" && !hasCoAuthorArg(gitArgs) {
		cmdArgs = append(cmdArgs, "--trailer", "Co-Authored-By: "+coAuthor)
	}
	cmdArgs = append(cmdArgs, gitArgs...)

	start := time.Now()
	outBuf := &cappedBuffer{max: maxTraceOutputBytes * 2}
	cmd := exec.Command("git", cmdArgs...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = io.MultiWriter(os.Stdout, outBuf)
	cmd.Stderr = io.MultiWriter(os.Stderr, outBuf)
	runErr := cmd.Run()

	if client != nil {
		status := "ok"
		var exitCode *int
		if runErr != nil {
			status = "error"
			if ee, ok := runErr.(*exec.ExitError); ok {
				code := ee.ExitCode()
				exitCode = &code
			}
		}
		summary := "git commit"
		if runErr == nil {
			if head := gitCommitSummary(repoDir); head != "" {
				summary = "git commit " + head
			}
		}
		cwd := repoDir
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		_ = client.RecordTrace(TraceEntry{
			Source:     "commit",
			Category:   "effect",
			Kind:       "git",
			Tool:       "intern commit",
			Summary:    summary,
			Command:    "git " + strings.Join(cmdArgs, " "),
			Cwd:        cwd,
			Status:     status,
			ExitCode:   exitCode,
			DurationMs: time.Since(start).Milliseconds(),
			Output:     outBuf.String(),
		})
	}
	return runErr
}

func gitCommitSummary(repoDir string) string {
	args := []string{}
	if repoDir != "" {
		args = append(args, "-C", repoDir)
	}
	args = append(args, "log", "-1", "--format=%h %s")
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		return ""
	}
	return compactSingleLine(string(out), 80)
}

func hasCoAuthorArg(args []string) bool {
	for _, a := range args {
		if strings.Contains(strings.ToLower(a), "co-authored-by:") {
			return true
		}
	}
	return false
}

func runPRCommand(client *DaemonClient, args []string) error {
	var repoDir string
	var bodyText string
	var bodyFile string
	var hasBody bool
	var ghArgs []string

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--repo-dir":
			if i+1 >= len(args) {
				return errors.New("--repo-dir requires a path")
			}
			repoDir = args[i+1]
			i++
		case strings.HasPrefix(arg, "--repo-dir="):
			repoDir = strings.TrimPrefix(arg, "--repo-dir=")
		case arg == "--body" || arg == "-b":
			if i+1 >= len(args) {
				return fmt.Errorf("%s requires a value", arg)
			}
			bodyText = args[i+1]
			hasBody = true
			i++
		case strings.HasPrefix(arg, "--body="):
			bodyText = strings.TrimPrefix(arg, "--body=")
			hasBody = true
		case arg == "--body-file" || arg == "-F":
			if i+1 >= len(args) {
				return fmt.Errorf("%s requires a path", arg)
			}
			bodyFile = args[i+1]
			hasBody = true
			i++
		case strings.HasPrefix(arg, "--body-file="):
			bodyFile = strings.TrimPrefix(arg, "--body-file=")
			hasBody = true
		default:
			ghArgs = append(ghArgs, arg)
		}
	}

	if bodyFile != "" {
		var raw []byte
		var err error
		if bodyFile == "-" {
			raw, err = io.ReadAll(os.Stdin)
		} else {
			raw, err = os.ReadFile(bodyFile)
		}
		if err != nil {
			return fmt.Errorf("read body file %s: %w", bodyFile, err)
		}
		bodyText = string(raw)
	}
	if !hasBody {
		bodyText = ""
	}

	var ctx ActiveContext
	if client != nil {
		if c, err := client.Active(); err == nil {
			ctx = c
		}
	}
	finalBody := appendPRFooter(bodyText, ctx)

	cmdArgs := append([]string{"pr", "create"}, ghArgs...)
	cmdArgs = append(cmdArgs, "--body-file", "-")

	start := time.Now()
	outBuf := &cappedBuffer{max: maxTraceOutputBytes * 2}
	cmd := exec.Command("gh", cmdArgs...)
	if repoDir != "" {
		cmd.Dir = repoDir
	}
	cmd.Stdin = strings.NewReader(finalBody + "\n")
	cmd.Stdout = io.MultiWriter(os.Stdout, outBuf)
	cmd.Stderr = io.MultiWriter(os.Stderr, outBuf)
	runErr := cmd.Run()

	if client != nil {
		status := "ok"
		var exitCode *int
		if runErr != nil {
			status = "error"
			if ee, ok := runErr.(*exec.ExitError); ok {
				code := ee.ExitCode()
				exitCode = &code
			}
		}
		cwd := repoDir
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		entry := TraceEntry{
			Source:     "pr",
			Category:   "effect",
			Kind:       "github",
			Tool:       "intern pr",
			Command:    "gh " + strings.Join(cmdArgs, " "),
			Cwd:        cwd,
			Status:     status,
			ExitCode:   exitCode,
			DurationMs: time.Since(start).Milliseconds(),
			Output:     outBuf.String(),
		}
		classifyTrace(&entry)
		_ = client.RecordTrace(entry)
	}
	return runErr
}

func blockedGitToolReason(cmdLine string) string {
	for _, seg := range splitShellSegments(cmdLine) {
		fields := strings.Fields(seg)
		for len(fields) > 0 && isEnvAssignment(fields[0]) {
			fields = fields[1:]
		}
		if len(fields) < 2 {
			continue
		}
		bin := filepath.Base(fields[0])
		if bin == "intern" {
			continue
		}
		if bin == "git" && isGitCommitInvocation(fields[1:]) {
			return "Use 'intern commit' instead of raw 'git commit' so Co-Authored-By trailers are added deterministically."
		}
		if bin == "gh" && isGhPRCreateInvocation(fields[1:]) {
			return "Use 'intern pr' instead of raw 'gh pr create' so PR footers are added deterministically."
		}
	}
	return ""
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9' && i > 0) || c == '_') {
			return false
		}
	}
	return true
}

func splitShellSegments(raw string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(raw) {
				cur.WriteByte(ch)
				i++
				cur.WriteByte(raw[i])
				continue
			}
			if ch == quote {
				quote = 0
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			cur.WriteByte(ch)
			continue
		}
		if ch == ';' || ch == '\n' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		if (ch == '&' || ch == '|') && i+1 < len(raw) && raw[i+1] == ch {
			out = append(out, cur.String())
			cur.Reset()
			i++
			continue
		}
		if ch == '|' {
			out = append(out, cur.String())
			cur.Reset()
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func isGitCommitInvocation(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		return a == "commit"
	}
	return false
}

func isGhPRCreateInvocation(args []string) bool {
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-R" || a == "--repo" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		pos = append(pos, a)
		if len(pos) == 2 {
			break
		}
	}
	return len(pos) == 2 && pos[0] == "pr" && pos[1] == "create"
}
