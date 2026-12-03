package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type preToolHookInput struct {
	ToolCall struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"toolCall"`
	Cwd string `json:"cwd"`
}

type preToolHookOutput struct {
	Decision            string   `json:"decision"`
	Reason              string   `json:"reason,omitempty"`
	PermissionOverrides []string `json:"permissionOverrides,omitempty"`
}

type stopHookInput struct {
	TerminationReason  string `json:"terminationReason"`
	FullyIdle          bool   `json:"fullyIdle"`
	ContinuationActive bool   `json:"continuationActive"`
}

type stopHookOutput struct {
	Decision string `json:"decision,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type preToolHookOpts struct {
	All             bool
	TimeoutSec      int
	Channel         string
	AllowDecision   string
	Allow           []string
	Ask             []string
	EnforceGitTools bool
}

func runPreToolHook(client *DaemonClient, opts preToolHookOpts, in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(in, 1024*1024))
	if err != nil {
		return encodeHookJSON(out, preToolHookOutput{Decision: "ask"})
	}
	var input preToolHookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return encodeHookJSON(out, preToolHookOutput{Decision: "ask"})
	}

	var args map[string]any
	if len(input.ToolCall.Args) > 0 {
		_ = json.Unmarshal(input.ToolCall.Args, &args)
	}

	cmd := extractCommandString(args)
	if opts.EnforceGitTools && cmd != "" {
		if reason := blockedGitToolReason(cmd); reason != "" {
			return encodeHookJSON(out, preToolHookOutput{
				Decision: "deny",
				Reason:   reason,
			})
		}
	}

	bypass, _ := args["BypassSandbox"].(bool)
	if !opts.All && !bypass {
		return encodeHookJSON(out, preToolHookOutput{Decision: "allow"})
	}

	if cmd == "" {
		cmd = string(input.ToolCall.Args)
	}
	if commandAutoAllowed(cmd, opts.Allow, opts.Ask) {
		return encodeHookJSON(out, allowHookOutput(opts.AllowDecision, "Allowed by intern approval_allow rule", cmd))
	}
	summary, _ := args["toolSummary"].(string)

	st, err := client.Status()
	if err != nil || !st.Connected {
		return encodeHookJSON(out, preToolHookOutput{
			Decision: "ask",
			Reason:   "intern daemon unavailable",
		})
	}

	res, err := client.Approve(ApprovalRequest{
		Command:    cmd,
		Tool:       input.ToolCall.Name,
		Reason:     summary,
		Cwd:        input.Cwd,
		Channel:    opts.Channel,
		TimeoutSec: opts.TimeoutSec,
	})
	if err != nil {
		return encodeHookJSON(out, preToolHookOutput{
			Decision: "ask",
			Reason:   fmt.Sprintf("chat approval failed: %v", err),
		})
	}

	switch res.Status {
	case "approved":
		return encodeHookJSON(out, allowHookOutput(opts.AllowDecision, fmt.Sprintf("Approved in chat by @%s", res.By), cmd))
	case "denied":
		return encodeHookJSON(out, preToolHookOutput{
			Decision: "deny",
			Reason:   fmt.Sprintf("Denied in chat by @%s", res.By),
		})
	default:
		return encodeHookJSON(out, preToolHookOutput{
			Decision: "ask",
			Reason:   "Chat approval timed out; prompting locally",
		})
	}
}

func runStopHook(client *DaemonClient, in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(in, 1024*1024))
	if err != nil {
		return encodeHookJSON(out, stopHookOutput{})
	}
	var input stopHookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return encodeHookJSON(out, stopHookOutput{})
	}
	if input.ContinuationActive || input.TerminationReason != "NO_TOOL_CALL" {
		return encodeHookJSON(out, stopHookOutput{})
	}
	st, err := client.Status()
	if err != nil || !st.Connected || st.Watchers > 0 {
		return encodeHookJSON(out, stopHookOutput{})
	}
	return encodeHookJSON(out, stopHookOutput{
		Decision: "continue",
		Reason:   "No active intern watch process. Start intern watch --once in the background before ending your turn.",
	})
}

func allowHookOutput(allowDecision, reason, cmd string) preToolHookOutput {
	decision := strings.TrimSpace(allowDecision)
	if decision == "" {
		decision = "allow"
	}
	reply := preToolHookOutput{
		Decision: decision,
		Reason:   reason,
	}
	if singleLine := strings.TrimSpace(cmd); singleLine != "" && !strings.ContainsAny(singleLine, "\r\n)") {
		reply.PermissionOverrides = []string{fmt.Sprintf("command(%s)", singleLine)}
	}
	return reply
}

func extractCommandString(args map[string]any) string {
	for _, key := range []string{"CommandLine", "command", "cmd"} {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func encodeHookJSON(out io.Writer, v any) error {
	return json.NewEncoder(out).Encode(v)
}
