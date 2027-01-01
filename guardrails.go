package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

var (
	unixHomePathRe = regexp.MustCompile(`(?i)/(?:home|users)/[a-z0-9._-]+(?:/|\b)`)
	secretTokenRe  = regexp.MustCompile(`\b(?:irvc_[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|AIza[0-9A-Za-z_-]{20,}|sk-[A-Za-z0-9_-]{20,})\b`)
	customEmojiRe  = regexp.MustCompile(`^:[a-zA-Z0-9_+-]+:$`)
)

type replyTarget struct {
	ChannelID    int64
	ReplyToID    int64
	ThreadRootID int64
	StartedWork  bool
}

func resolveReplyTarget(ev QueueEvent, workThreadStarted bool, mode string, latestMsgID int64) (replyTarget, error) {
	return resolveReplyTargetWithPolicy(ev, workThreadStarted, mode, latestMsgID, "thread")
}

func resolveReplyTargetWithPolicy(ev QueueEvent, workThreadStarted bool, mode string, latestMsgID int64, replyMode string) (replyTarget, error) {
	if strings.EqualFold(strings.TrimSpace(replyMode), "channel") && ev.ChannelType != "dm" {
		return replyTarget{
			ChannelID: ev.ChannelID,
		}, nil
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "" && mode != "direct" && mode != "thread" {
		return replyTarget{}, fmt.Errorf("invalid mode %q: use \"direct\" or \"thread\"", mode)
	}
	if ev.ThreadRootID > 0 {
		return replyTarget{
			ChannelID:    ev.ChannelID,
			ThreadRootID: ev.ThreadRootID,
		}, nil
	}
	if ev.ChannelType != "dm" {
		return replyTarget{
			ChannelID:    ev.ChannelID,
			ThreadRootID: ev.MessageID,
			StartedWork:  true,
		}, nil
	}
	effectiveMode := mode
	if effectiveMode == "" {
		if workThreadStarted {
			effectiveMode = "thread"
		} else {
			effectiveMode = "direct"
		}
	}
	if effectiveMode == "thread" {
		return replyTarget{
			ChannelID:    ev.ChannelID,
			ThreadRootID: ev.MessageID,
			StartedWork:  true,
		}, nil
	}
	var replyTo int64
	if latestMsgID > ev.MessageID {
		replyTo = ev.MessageID
	}
	return replyTarget{
		ChannelID: ev.ChannelID,
		ReplyToID: replyTo,
	}, nil
}

func localPrivatePaths(extraPaths ...string) []string {
	seen := map[string]struct{}{}
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		cleaned := filepath.Clean(p)
		if len(cleaned) <= 3 || cleaned == "/" {
			return
		}
		if _, ok := seen[cleaned]; ok {
			return
		}
		seen[cleaned] = struct{}{}
		out = append(out, cleaned)
	}
	for _, p := range extraPaths {
		add(p)
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(home)
	}
	return out
}

func checkOutboundContent(scope, body string, secrets, localPaths []string, hostname string) error {
	for _, s := range secrets {
		s = strings.TrimSpace(s)
		if len(s) >= 8 && strings.Contains(body, s) {
			return errors.New("blocked: message contains a configured secret token; remove it and retry")
		}
	}
	if secretTokenRe.MatchString(body) {
		return errors.New("blocked: message appears to contain an API key or bearer token; remove it and retry")
	}
	if scope != "shared" {
		return nil
	}
	for _, p := range localPaths {
		if strings.Contains(body, p) {
			return fmt.Errorf("blocked in shared channel: message contains local path %q; remove local machine paths and retry", p)
		}
	}
	if m := unixHomePathRe.FindString(body); m != "" {
		return fmt.Errorf("blocked in shared channel: message contains local path %q; remove local machine paths and retry", m)
	}
	host := strings.TrimSpace(hostname)
	if len(host) >= 5 && !strings.EqualFold(host, "localhost") {
		if containsWord(body, host) {
			return fmt.Errorf("blocked in shared channel: message contains local hostname %q; remove host details and retry", host)
		}
	}
	return nil
}

func containsWord(text, word string) bool {
	if word == "" {
		return false
	}
	re, err := regexp.Compile(`(?i)(?:^|[^a-z0-9_-])` + regexp.QuoteMeta(word) + `(?:$|[^a-z0-9_-])`)
	if err != nil {
		return false
	}
	return re.FindStringIndex(text) != nil
}

func normalizeReaction(raw string) (string, error) {
	r := strings.TrimSpace(raw)
	switch strings.ToLower(r) {
	case "+1", "thumbsup":
		return "👍", nil
	case "-1", "thumbsdown":
		return "👎", nil
	case "heart":
		return "❤️", nil
	case "laugh", "joy":
		return "😂", nil
	}
	if r == "" {
		return "", errors.New("reaction is required: pass a Unicode emoji (such as 👍) or :custom: name")
	}
	if customEmojiRe.MatchString(r) {
		return r, nil
	}
	hasNonASCII := false
	for _, ch := range r {
		if unicode.IsSpace(ch) {
			return "", fmt.Errorf("invalid reaction %q: pass a single Unicode emoji (such as 👍) or :custom: name", raw)
		}
		if ch > 127 {
			hasNonASCII = true
		}
	}
	if !hasNonASCII {
		return "", fmt.Errorf("invalid reaction %q: pass a Unicode emoji (such as 👍) or :custom: name", raw)
	}
	return r, nil
}
