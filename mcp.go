package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpTool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema any    `json:"inputSchema"`
}

var turnProperty = map[string]any{
	"type":        "string",
	"description": "The turn value copied verbatim from the latest EVENT header",
}

var mcpTools = []mcpTool{
	{
		Name:        "intern_reply",
		Description: "Send a Markdown message to irvc and mark the channel read. Channel replies automatically thread under the requesting message; DM quoting and shared-channel privacy checks are enforced automatically.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn": turnProperty,
				"body": map[string]any{"type": "string", "description": "Markdown message body"},
				"mode": map[string]any{
					"type":        "string",
					"enum":        []string{"direct", "thread"},
					"description": "Reply placement for top-level DMs: \"direct\" (default, inline) or \"thread\" (open a work thread). Channel replies and existing threads always stay threaded automatically.",
				},
				"channel_id": map[string]any{"type": "integer", "description": "Optional channel or DM id (defaults to the active request channel)"},
			},
			"required": []string{"turn", "body"},
		},
	},
	{
		Name:        "intern_upload",
		Description: "Upload an image or video file to irvc with an optional caption. Defaults to a work thread on the requesting message in shared channels and enforces shared-channel privacy checks.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":    turnProperty,
				"path":    map[string]any{"type": "string", "description": "Absolute local file path"},
				"caption": map[string]any{"type": "string", "description": "Optional text caption"},
				"mode": map[string]any{
					"type":        "string",
					"enum":        []string{"thread", "direct"},
					"description": "Placement for top-level requests (defaults to \"thread\" in shared channels, \"direct\" in DMs)",
				},
				"channel_id": map[string]any{"type": "integer", "description": "Optional channel or DM id (defaults to the active request channel)"},
			},
			"required": []string{"turn", "path"},
		},
	},
	{
		Name:        "intern_react",
		Description: "Toggle a reaction on an irvc message using a standard Unicode emoji (such as 👍, 👎, ❤️, 😂) or custom :name: emoji.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":       turnProperty,
				"reaction":   map[string]any{"type": "string", "description": "Unicode emoji (such as 👍) or custom :name: emoji"},
				"message_id": map[string]any{"type": "integer", "description": "Optional message id (defaults to the triggering message)"},
			},
			"required": []string{"turn", "reaction"},
		},
	},
	{
		Name:        "intern_catchup",
		Description: "Read unread messages and active thread replies in an irvc channel or DM since intern last saw it.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":       turnProperty,
				"channel_id": map[string]any{"type": "integer", "description": "Optional channel or DM id (defaults to the active request channel)"},
				"since":      map[string]any{"type": "integer", "description": "Optional message id override instead of stored last-seen cursor"},
				"limit":      map[string]any{"type": "integer", "description": "Optional max top-level messages to return (up to 500)"},
				"peek":       map[string]any{"type": "boolean", "description": "If true, read without advancing the stored cursor"},
			},
			"required": []string{"turn"},
		},
	},
	{
		Name:        "intern_history",
		Description: "Read recent messages from an irvc channel or DM.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":       turnProperty,
				"channel_id": map[string]any{"type": "integer", "description": "Optional channel or DM id (defaults to the active request channel)"},
				"limit":      map[string]any{"type": "integer", "description": "Number of recent messages (default 30, max 500)"},
				"before":     map[string]any{"type": "integer", "description": "Optional message id cursor for older messages"},
				"since":      map[string]any{"type": "integer", "description": "Optional message id floor to return only newer messages"},
			},
			"required": []string{"turn"},
		},
	},
	{
		Name:        "intern_thread",
		Description: "Read a thread root message and all replies in that thread.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":       turnProperty,
				"message_id": map[string]any{"type": "integer", "description": "Optional root message id (defaults to the active thread or triggering message)"},
			},
			"required": []string{"turn"},
		},
	},
	{
		Name:        "intern_channels",
		Description: "List allowed irvc channels and DMs visible to the bot, including unread counts.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "intern_status",
		Description: "Return intern daemon connection state, bot identity, repos directory, and active session count.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
}

func runMCP(client *DaemonClient, in io.Reader, out io.Writer) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				ID:      json.RawMessage("null"),
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}
		resp := handleMCPRequest(client, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func handleMCPRequest(client *DaemonClient, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		proto := params.ProtocolVersion
		if proto == "" {
			proto = "2024-11-05"
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": proto,
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "intern", "version": "0.2.0"},
			},
		}
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": mcpTools},
		}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid params"},
			}
		}
		text, isErr := callMCPTool(client, params.Name, params.Arguments)
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]string{{"type": "text", "text": text}},
				"isError": isErr,
			},
		}
	default:
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}
	}
}

func deliveryResult(msg IrvcMessage) map[string]any {
	return map[string]any{
		"delivered": msg,
		"note":      "Delivered to the chat. Do not send a message that only confirms this.",
	}
}

func callMCPTool(client *DaemonClient, name string, rawArgs json.RawMessage) (string, bool) {
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage("{}")
	}
	var routing struct {
		Turn string `json:"turn"`
	}
	if err := json.Unmarshal(rawArgs, &routing); err != nil {
		return err.Error(), true
	}
	client = client.withTurn(routing.Turn)
	var out any
	var err error
	switch name {
	case "intern_reply":
		var args struct {
			ChannelID int64  `json:"channel_id"`
			Body      string `json:"body"`
			Mode      string `json:"mode"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var msg IrvcMessage
			msg, err = client.Reply(args.ChannelID, args.Body, args.Mode)
			out = deliveryResult(msg)
		}
	case "intern_upload":
		var args struct {
			ChannelID int64  `json:"channel_id"`
			Path      string `json:"path"`
			Caption   string `json:"caption"`
			Mode      string `json:"mode"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var msg IrvcMessage
			_, msg, err = client.Upload(args.ChannelID, args.Path, args.Caption, args.Mode)
			out = deliveryResult(msg)
		}
	case "intern_react":
		var args struct {
			MessageID int64  `json:"message_id"`
			Reaction  string `json:"reaction"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.React(args.MessageID, args.Reaction)
		}
	case "intern_catchup":
		var args struct {
			ChannelID int64  `json:"channel_id"`
			Since     *int64 `json:"since"`
			Limit     int    `json:"limit"`
			Peek      bool   `json:"peek"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var since int64
			hasSince := args.Since != nil
			if hasSince {
				since = *args.Since
			}
			out, err = client.Catchup(args.ChannelID, since, hasSince, args.Limit, args.Peek)
		}
	case "intern_history":
		var args struct {
			ChannelID int64 `json:"channel_id"`
			Limit     int   `json:"limit"`
			Before    int64 `json:"before"`
			Since     int64 `json:"since"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var msgs []IrvcMessage
			var hasMore bool
			msgs, hasMore, err = client.History(args.ChannelID, args.Limit, args.Before, args.Since)
			out = map[string]any{"messages": msgs, "hasMore": hasMore}
		}
	case "intern_thread":
		var args struct {
			MessageID int64 `json:"message_id"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var root IrvcMessage
			var replies []IrvcMessage
			root, replies, err = client.Thread(args.MessageID)
			out = map[string]any{"root": root, "replies": replies}
		}
	case "intern_channels":
		out, err = client.Channels()
	case "intern_status":
		out, err = client.Status()
	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
	if err != nil {
		return err.Error(), true
	}
	raw, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err.Error(), true
	}
	return string(raw), false
}
