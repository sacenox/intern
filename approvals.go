package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ApprovalRequest struct {
	Command    string `json:"command"`
	Tool       string `json:"tool,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Cwd        string `json:"cwd,omitempty"`
	Channel    string `json:"channel,omitempty"`
	TimeoutSec int    `json:"timeoutSec,omitempty"`
}

type ApprovalResult struct {
	Status    string `json:"status"`
	By        string `json:"by,omitempty"`
	MessageID int64  `json:"messageId,omitempty"`
	ChannelID int64  `json:"channelId,omitempty"`
}

type pendingApproval struct {
	messageID      int64
	channelID      int64
	promptBody     string
	allowAnyMember bool
	done           chan ApprovalResult
}

type approvalHub struct {
	mu    sync.Mutex
	byMsg map[int64]*pendingApproval
}

func newApprovalHub() *approvalHub {
	return &approvalHub{byMsg: map[int64]*pendingApproval{}}
}

func (h *approvalHub) register(msgID, chID int64, body string, allowAnyMember bool) *pendingApproval {
	p := &pendingApproval{
		messageID:      msgID,
		channelID:      chID,
		promptBody:     body,
		allowAnyMember: allowAnyMember,
		done:           make(chan ApprovalResult, 1),
	}
	h.mu.Lock()
	h.byMsg[msgID] = p
	h.mu.Unlock()
	return p
}

func (h *approvalHub) remove(msgID int64) {
	h.mu.Lock()
	delete(h.byMsg, msgID)
	h.mu.Unlock()
}

func (h *approvalHub) resolveByReaction(msg IrvcMessage, botUser string, canApprove func(string) bool) bool {
	h.mu.Lock()
	p, ok := h.byMsg[msg.ID]
	if !ok {
		h.mu.Unlock()
		return false
	}
	authorized := func(u string) bool {
		if botUser != "" && strings.EqualFold(u, botUser) {
			return false
		}
		return p.allowAnyMember || canApprove(u)
	}
	var status, by string
	for _, key := range []string{"+1", "👍"} {
		for _, u := range msg.Reactions[key] {
			if authorized(u) {
				status = "approved"
				by = u
				break
			}
		}
		if status != "" {
			break
		}
	}
	if status == "" {
		for _, key := range []string{"-1", "👎"} {
			for _, u := range msg.Reactions[key] {
				if authorized(u) {
					status = "denied"
					by = u
					break
				}
			}
			if status != "" {
				break
			}
		}
	}
	if status == "" {
		h.mu.Unlock()
		return false
	}
	delete(h.byMsg, msg.ID)
	h.mu.Unlock()
	p.done <- ApprovalResult{
		Status:    status,
		By:        by,
		MessageID: p.messageID,
		ChannelID: p.channelID,
	}
	return true
}

func (h *approvalHub) resolveByReply(ch IrvcChannel, msg IrvcMessage, botUser string, canApprove func(string) bool) bool {
	status := parseApprovalReply(msg.Body)
	if status == "" || (botUser != "" && strings.EqualFold(msg.Username, botUser)) {
		return false
	}
	h.mu.Lock()
	var target *pendingApproval
	if msg.ReplyToID > 0 {
		if p, ok := h.byMsg[msg.ReplyToID]; ok && p.channelID == ch.ID {
			target = p
		}
	} else if ch.Type == "dm" {
		var matches []*pendingApproval
		for _, p := range h.byMsg {
			if p.channelID == ch.ID {
				matches = append(matches, p)
			}
		}
		if len(matches) == 1 {
			target = matches[0]
		}
	}
	if target == nil || (!target.allowAnyMember && !canApprove(msg.Username)) {
		h.mu.Unlock()
		return false
	}
	delete(h.byMsg, target.messageID)
	h.mu.Unlock()
	target.done <- ApprovalResult{
		Status:    status,
		By:        msg.Username,
		MessageID: target.messageID,
		ChannelID: target.channelID,
	}
	return true
}

func parseApprovalReply(body string) string {
	switch strings.ToLower(strings.TrimSpace(body)) {
	case "y", "yes", "approve", "ok", "+1", "👍":
		return "approved"
	case "n", "no", "deny", "reject", "-1", "👎":
		return "denied"
	default:
		return ""
	}
}

func formatApprovalPrompt(req ApprovalRequest) string {
	tool := strings.TrimSpace(req.Tool)
	if tool == "" {
		tool = "run_command"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Approval requested (`%s`", tool)
	if cwd := strings.TrimSpace(req.Cwd); cwd != "" {
		fmt.Fprintf(&b, ", `%s`", cwd)
	}
	b.WriteString("):")
	if reason := strings.TrimSpace(req.Reason); reason != "" {
		fmt.Fprintf(&b, "\n%s", reason)
	}
	fence := "sh"
	if tool != "run_command" {
		fence = ""
	}
	fmt.Fprintf(&b, "\n```%s\n%s\n```\nReact `👍` to approve or `👎` to deny (or reply `y` or `n`).", fence, strings.TrimSpace(req.Command))
	return b.String()
}

func (d *Daemon) resolveApprovalChannel(override string) (IrvcChannel, int64, error) {
	chs, err := d.refreshChannels()
	if err != nil {
		return IrvcChannel{}, 0, err
	}

	target := strings.TrimSpace(override)
	if target == "" && d.cfg.ApprovalRouting != "dm" {
		if activeChID, activeThreadID := d.activeApprovalTarget(); activeChID > 0 {
			for _, ch := range chs {
				if ch.ID == activeChID {
					return ch, activeThreadID, nil
				}
			}
		}
	}
	if target == "" {
		target = strings.TrimSpace(d.cfg.ApprovalChannel)
	}
	if target == "" {
		if approvers := d.cfg.approvers(); len(approvers) > 0 {
			target = approvers[0]
		}
	}

	if target == "" {
		for _, ch := range chs {
			if ch.Type == "dm" {
				return ch, 0, nil
			}
		}
		return IrvcChannel{}, 0, errors.New("no approval channel configured and no DM channel found")
	}

	if id, err := strconv.ParseInt(target, 10, 64); err == nil && id > 0 {
		for _, ch := range chs {
			if ch.ID == id {
				return ch, 0, nil
			}
		}
		return IrvcChannel{}, 0, fmt.Errorf("approval channel id %d not found", id)
	}

	trimmed := strings.TrimPrefix(target, "#")
	for _, ch := range chs {
		if ch.Type == "dm" && strings.EqualFold(ch.Name, trimmed) {
			return ch, 0, nil
		}
	}
	for _, ch := range chs {
		if strings.EqualFold(ch.Name, trimmed) {
			return ch, 0, nil
		}
	}
	return IrvcChannel{}, 0, fmt.Errorf("approval channel %q not found", target)
}

func (d *Daemon) handleApprove(w http.ResponseWriter, r *http.Request) {
	var req ApprovalRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Command) == "" {
		writeErr(w, http.StatusBadRequest, errors.New("command is required"))
		return
	}
	ch, threadRootID, err := d.resolveApprovalChannel(req.Channel)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = d.cfg.ApprovalTimeoutSec
	}
	if timeoutSec <= 0 {
		timeoutSec = 180
	}

	start := time.Now()
	prompt := formatApprovalPrompt(req)
	msg, err := d.irvc.SendMessage(ch.ID, prompt, 0, threadRootID)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	allowAny := d.cfg.ApprovalAllowChannelMembers && ch.Type != "dm" && d.cfg.allowsChannel(ch)
	p := d.approvals.register(msg.ID, ch.ID, prompt, allowAny)
	defer d.approvals.remove(msg.ID)

	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	var res ApprovalResult
	var suffix string
	select {
	case res = <-p.done:
		if res.Status == "approved" {
			suffix = fmt.Sprintf("Approved by @%s.", res.By)
		} else {
			suffix = fmt.Sprintf("Denied by @%s.", res.By)
		}
	case <-timer.C:
		res = ApprovalResult{Status: "timeout", MessageID: msg.ID, ChannelID: ch.ID}
		suffix = "Timed out waiting for chat approval."
	case <-r.Context().Done():
		_, _ = d.irvc.EditMessage(msg.ID, prompt+"\n\nCanceled.")
		_, _ = d.recordTrace(TraceEntry{
			Source:     "daemon",
			Category:   "approval",
			Kind:       "approval",
			Tool:       req.Tool,
			Summary:    "approval canceled: " + compactSingleLine(req.Command, 64),
			Command:    req.Command,
			Cwd:        req.Cwd,
			Status:     "timeout",
			DurationMs: time.Since(start).Milliseconds(),
		})
		return
	}

	_, _ = d.irvc.EditMessage(msg.ID, prompt+"\n\n"+suffix)
	summary := fmt.Sprintf("approval %s: %s", res.Status, compactSingleLine(req.Command, 64))
	if res.By != "" {
		summary = fmt.Sprintf("%s by @%s: %s", res.Status, res.By, compactSingleLine(req.Command, 64))
	}
	_, _ = d.recordTrace(TraceEntry{
		Source:     "daemon",
		Category:   "approval",
		Kind:       "approval",
		Tool:       req.Tool,
		Summary:    summary,
		Command:    req.Command,
		Cwd:        req.Cwd,
		Status:     res.Status,
		DurationMs: time.Since(start).Milliseconds(),
		Output:     suffix,
	})
	writeJSON(w, http.StatusOK, res)
}
