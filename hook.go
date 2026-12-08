package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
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
	inACP := os.Getenv("INTERN_ACP") == "1"
	if inACP && !opts.EnforceGitTools {
		return encodeHookJSON(out, map[string]any{})
	}
	raw, err := io.ReadAll(io.LimitReader(in, 1024*1024))
	if err != nil {
		if inACP {
			return encodeHookJSON(out, map[string]any{})
		}
		return encodeHookJSON(out, preToolHookOutput{Decision: "ask"})
	}
	var input preToolHookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		if inACP {
			return encodeHookJSON(out, map[string]any{})
		}
		return encodeHookJSON(out, preToolHookOutput{Decision: "ask"})
	}

	var args map[string]any
	if len(input.ToolCall.Args) > 0 {
		_ = json.Unmarshal(input.ToolCall.Args, &args)
	}

	cmd := extractCommandString(args)
	if opts.EnforceGitTools && cmd != "" {
		if reason := blockedGitToolReason(cmd); reason != "" {
			if client != nil {
				_ = client.RecordTrace(TraceEntry{
					Source:   "hook:pre",
					Category: "error",
					Kind:     "approval",
					Tool:     input.ToolCall.Name,
					Summary:  "denied by enforce_git_tools: " + compactSingleLine(cmd, 64),
					Command:  cmd,
					Cwd:      input.Cwd,
					Status:   "denied",
					Output:   reason,
				})
			}
			return encodeHookJSON(out, preToolHookOutput{
				Decision: "deny",
				Reason:   reason,
			})
		}
	}
	if inACP {
		return encodeHookJSON(out, map[string]any{})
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

type postToolHookInput struct {
	ToolCall struct {
		ID   string          `json:"id"`
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	} `json:"toolCall"`
	ToolName     string          `json:"tool_name"`
	Tool         string          `json:"tool"`
	ToolInput    json.RawMessage `json:"tool_input"`
	Args         json.RawMessage `json:"args"`
	ToolResponse json.RawMessage `json:"toolResponse"`
	ToolRespAlt  json.RawMessage `json:"tool_response"`
	Result       json.RawMessage `json:"result"`
	Output       json.RawMessage `json:"output"`
	Error        string          `json:"error"`
	Cwd          string          `json:"cwd"`
	ExitCode     *int            `json:"exitCode"`
	ExitCodeAlt  *int            `json:"exit_code"`
	DurationMs   int64           `json:"durationMs"`
	DurationAlt  int64           `json:"duration_ms"`
}

func runPostToolHook(client *DaemonClient, in io.Reader, out io.Writer) error {
	if os.Getenv("INTERN_ACP") == "1" {
		return encodeHookJSON(out, map[string]any{})
	}
	raw, err := io.ReadAll(io.LimitReader(in, 2*1024*1024))
	if err != nil {
		return encodeHookJSON(out, map[string]any{})
	}
	var input postToolHookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		return encodeHookJSON(out, map[string]any{})
	}

	toolName := strings.TrimSpace(input.ToolCall.Name)
	if toolName == "" {
		toolName = strings.TrimSpace(input.ToolName)
	}
	if toolName == "" {
		toolName = strings.TrimSpace(input.Tool)
	}
	if toolName == "" {
		return encodeHookJSON(out, map[string]any{})
	}

	rawArgs := input.ToolCall.Args
	if len(rawArgs) == 0 {
		rawArgs = input.ToolInput
	}
	if len(rawArgs) == 0 {
		rawArgs = input.Args
	}
	var args map[string]any
	if len(rawArgs) > 0 {
		_ = json.Unmarshal(rawArgs, &args)
	}

	cmd := extractToolTarget(toolName, args)
	cwd := strings.TrimSpace(input.Cwd)
	if cwd == "" {
		if v, ok := args["Cwd"].(string); ok {
			cwd = strings.TrimSpace(v)
		}
	}

	respRaw := input.ToolResponse
	if len(respRaw) == 0 {
		respRaw = input.ToolRespAlt
	}
	if len(respRaw) == 0 {
		respRaw = input.Result
	}
	if len(respRaw) == 0 {
		respRaw = input.Output
	}
	outputText, respExit, respErr := parseHookResponse(respRaw)

	exitCode := input.ExitCode
	if exitCode == nil {
		exitCode = input.ExitCodeAlt
	}
	if exitCode == nil {
		exitCode = respExit
	}
	errMsg := strings.TrimSpace(input.Error)
	if errMsg == "" {
		errMsg = respErr
	}
	if exitCode == nil && errMsg != "" {
		exitCode = parseExitCodeFromError(errMsg)
	}

	status := "ok"
	if errMsg != "" || (exitCode != nil && *exitCode != 0) {
		status = "error"
	}
	if errMsg != "" {
		if outputText == "" {
			outputText = errMsg
		} else if !strings.Contains(outputText, errMsg) {
			outputText = errMsg + "\n" + outputText
		}
	}

	durMs := input.DurationMs
	if durMs == 0 {
		durMs = input.DurationAlt
	}

	entry := TraceEntry{
		Source:     "hook:post",
		Tool:       toolName,
		Command:    cmd,
		Cwd:        cwd,
		Status:     status,
		ExitCode:   exitCode,
		DurationMs: durMs,
		Output:     outputText,
	}
	classifyTrace(&entry)

	if client != nil {
		_ = client.RecordTrace(entry)
	}
	return encodeHookJSON(out, map[string]any{})
}

func extractToolTarget(toolName string, args map[string]any) string {
	if cmd := extractCommandString(args); cmd != "" {
		return cmd
	}
	if strings.EqualFold(toolName, "call_mcp_tool") {
		srv, _ := args["ServerName"].(string)
		tn, _ := args["ToolName"].(string)
		if srv != "" && tn != "" {
			return srv + "/" + tn
		}
		if tn != "" {
			return tn
		}
	}
	if strings.EqualFold(toolName, "invoke_subagent") {
		role, _ := args["Role"].(string)
		typ, _ := args["TypeName"].(string)
		if role != "" && typ != "" {
			return fmt.Sprintf("%s (%s)", role, typ)
		}
		if role != "" {
			return role
		}
		if typ != "" {
			return typ
		}
	}
	for _, key := range []string{"Path", "TargetFile", "path", "file_path", "Uri", "url", "query", "SearchPath", "DirectoryPath"} {
		if v, ok := args[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseHookResponse(raw json.RawMessage) (string, *int, string) {
	if len(raw) == 0 {
		return "", nil, ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s), nil, ""
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return strings.TrimSpace(string(raw)), nil, ""
	}
	var exitCode *int
	for _, k := range []string{"exitCode", "exit_code", "code"} {
		if v, ok := obj[k].(float64); ok {
			n := int(v)
			exitCode = &n
			break
		}
	}
	var errMsg string
	if v, ok := obj["error"].(string); ok {
		errMsg = strings.TrimSpace(v)
	}
	var parts []string
	for _, k := range []string{"output", "stdout", "stderr", "content", "text", "result", "message"} {
		if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
			parts = append(parts, strings.TrimSpace(v))
		}
	}
	return strings.Join(parts, "\n"), exitCode, errMsg
}

func runStopHook(client *DaemonClient, in io.Reader, out io.Writer) error {
	if os.Getenv("INTERN_ACP") == "1" {
		return encodeHookJSON(out, stopHookOutput{})
	}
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
