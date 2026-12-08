package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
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

var mcpTools = []mcpTool{
	{
		Name:        "intern_status",
		Description: "Return intern daemon connection state, bot identity, repos directory, and unread queue counts.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "intern_channels",
		Description: "List irvc channels, DMs, and group chats visible to the bot, including unread counts.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "intern_catchup",
		Description: "Read all unread messages and active thread replies in an irvc channel or DM since intern last saw it, advancing the per-channel read cursor unless peek is true.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel_id": map[string]any{"type": "integer", "description": "Channel or DM id"},
				"since":      map[string]any{"type": "integer", "description": "Optional message id override instead of stored last-seen cursor"},
				"limit":      map[string]any{"type": "integer", "description": "Optional max top-level messages to return (up to 500)"},
				"peek":       map[string]any{"type": "boolean", "description": "If true, read without advancing the stored cursor"},
			},
			"required": []string{"channel_id"},
		},
	},
	{
		Name:        "intern_history",
		Description: "Read recent messages from an irvc channel or DM, paginating automatically across pages when needed.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel_id": map[string]any{"type": "integer", "description": "Channel or DM id"},
				"limit":      map[string]any{"type": "integer", "description": "Number of recent messages (default 30, max 500)"},
				"before":     map[string]any{"type": "integer", "description": "Optional message id cursor for older messages"},
				"since":      map[string]any{"type": "integer", "description": "Optional message id floor to return only newer messages"},
			},
			"required": []string{"channel_id"},
		},
	},
	{
		Name:        "intern_thread",
		Description: "Read a thread root message and all replies in that thread.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message_id": map[string]any{"type": "integer", "description": "Root message id"},
			},
			"required": []string{"message_id"},
		},
	},
	{
		Name:        "intern_reply",
		Description: "Send a Markdown message to an irvc channel or DM and mark the channel read.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel_id":     map[string]any{"type": "integer", "description": "Channel or DM id"},
				"body":           map[string]any{"type": "string", "description": "Markdown message body"},
				"reply_to_id":    map[string]any{"type": "integer", "description": "Optional message id to quote inline"},
				"thread_root_id": map[string]any{"type": "integer", "description": "Optional root message id to post inside a thread"},
			},
			"required": []string{"channel_id", "body"},
		},
	},
	{
		Name:        "intern_react",
		Description: "Toggle a reaction on an irvc message using a standard Unicode emoji (such as 👍, 👎, ❤️, 😂) or custom :name: emoji.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"message_id": map[string]any{"type": "integer", "description": "Message id"},
				"reaction":   map[string]any{"type": "string", "description": "Unicode emoji (such as 👍) or custom :name: emoji"},
			},
			"required": []string{"message_id", "reaction"},
		},
	},
	{
		Name:        "intern_upload",
		Description: "Upload an image or video file to irvc and post it in a channel or DM with an optional caption.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel_id":     map[string]any{"type": "integer", "description": "Channel or DM id"},
				"path":           map[string]any{"type": "string", "description": "Absolute local file path"},
				"caption":        map[string]any{"type": "string", "description": "Optional text caption"},
				"reply_to_id":    map[string]any{"type": "integer", "description": "Optional message id to quote inline"},
				"thread_root_id": map[string]any{"type": "integer", "description": "Optional root message id to post inside a thread"},
			},
			"required": []string{"channel_id", "path"},
		},
	},
	{
		Name:        "intern_mark_read",
		Description: "Mark an irvc channel or DM as read up to its latest message.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel_id": map[string]any{"type": "integer", "description": "Channel or DM id"},
			},
			"required": []string{"channel_id"},
		},
	},
	{
		Name:        "intern_typing",
		Description: "Send a typing indicator in an irvc channel or DM.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel_id": map[string]any{"type": "integer", "description": "Channel or DM id"},
			},
			"required": []string{"channel_id"},
		},
	},
}

func runMCP(client *DaemonClient, in io.Reader, out io.Writer) error {
	mcpClient := client.withSource("mcp")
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
		if len(req.ID) == 0 {
			continue
		}
		resp := handleMCPRequest(mcpClient, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func handleMCPRequest(client *DaemonClient, req rpcRequest) rpcResponse {
	switch req.Method {
	case "initialize":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": "2024-11-05",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "intern", "version": "0.1.0"},
			},
		}
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{"tools": mcpTools}}
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid tool call params"},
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

func callMCPTool(client *DaemonClient, name string, rawArgs json.RawMessage) (string, bool) {
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage("{}")
	}
	start := time.Now()
	var out any
	var err error
	daemonTraced := false
	switch name {
	case "intern_status":
		out, err = client.Status()
	case "intern_channels":
		out, err = client.Channels()
	case "intern_catchup":
		var args struct {
			ChannelID int64  `json:"channel_id"`
			Since     *int64 `json:"since"`
			Limit     int    `json:"limit"`
			Peek      bool   `json:"peek"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var sinceID int64
			hasSince := args.Since != nil
			if hasSince {
				sinceID = *args.Since
			}
			out, err = client.Catchup(args.ChannelID, sinceID, hasSince, args.Limit, args.Peek)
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
	case "intern_reply":
		daemonTraced = true
		var args struct {
			ChannelID    int64  `json:"channel_id"`
			Body         string `json:"body"`
			ReplyToID    int64  `json:"reply_to_id"`
			ThreadRootID int64  `json:"thread_root_id"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.Reply(args.ChannelID, args.Body, args.ReplyToID, args.ThreadRootID)
		}
	case "intern_react":
		daemonTraced = true
		var args struct {
			MessageID int64  `json:"message_id"`
			Reaction  string `json:"reaction"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.React(args.MessageID, args.Reaction)
		}
	case "intern_upload":
		daemonTraced = true
		var args struct {
			ChannelID    int64  `json:"channel_id"`
			Path         string `json:"path"`
			Caption      string `json:"caption"`
			ReplyToID    int64  `json:"reply_to_id"`
			ThreadRootID int64  `json:"thread_root_id"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var u string
			var msg IrvcMessage
			u, msg, err = client.Upload(args.ChannelID, args.Path, args.Caption, args.ReplyToID, args.ThreadRootID)
			out = map[string]any{"url": u, "message": msg}
		}
	case "intern_mark_read":
		var args struct {
			ChannelID int64 `json:"channel_id"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			err = client.MarkRead(args.ChannelID)
			out = map[string]bool{"ok": true}
		}
	case "intern_typing":
		var args struct {
			ChannelID int64 `json:"channel_id"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			err = client.Typing(args.ChannelID)
			out = map[string]bool{"ok": true}
		}
	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
	if !daemonTraced && client != nil {
		status := "ok"
		outText := ""
		if err != nil {
			status = "error"
			outText = err.Error()
		}
		_ = client.RecordTrace(TraceEntry{
			Source:     "mcp",
			Tool:       name,
			Summary:    name + " " + compactSingleLine(string(rawArgs), 64),
			Command:    string(rawArgs),
			Status:     status,
			DurationMs: time.Since(start).Milliseconds(),
			Output:     outText,
		})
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
