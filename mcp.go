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

type MCPConfig struct {
	Role            MCPRole
	SpaceID         string
	WorkerID        string
	WorkersDisabled bool
	PersonaText     string
	ReplyMode       string
}

var turnProperty = map[string]any{
	"type":        "string",
	"description": "The turn value copied verbatim from the latest EVENT header (optional when running inside a scoped Space MCP session)",
}

var coordinatorMCPTools = []mcpTool{
	{
		Name:        "intern_reply",
		Description: "Send a Markdown message to this Space's irvc channel/DM and mark it read. Supports explicit thread_root_id or reply_to for autonomous worker wakeups. Enforces privacy guardrails.",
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
				"thread_root_id": map[string]any{"type": "integer", "description": "Optional explicit IRVC thread root message id (useful on autonomous wakeups)"},
				"reply_to":       map[string]any{"type": "integer", "description": "Optional explicit IRVC message id to quote/reply to"},
				"channel_id":     map[string]any{"type": "integer", "description": "Optional channel id (must match this Space's channel)"},
			},
			"required": []string{"body"},
		},
	},
	{
		Name:        "intern_upload",
		Description: "Upload an image or video file to this Space's irvc channel/DM with an optional caption. Enforces shared-channel privacy checks.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":    turnProperty,
				"path":    map[string]any{"type": "string", "description": "Relative file path inside this Space's files/ directory"},
				"caption": map[string]any{"type": "string", "description": "Optional text caption"},
				"mode": map[string]any{
					"type":        "string",
					"enum":        []string{"thread", "direct"},
					"description": "Placement for top-level requests (defaults to \"thread\" in shared channels, \"direct\" in DMs)",
				},
				"thread_root_id": map[string]any{"type": "integer", "description": "Optional explicit IRVC thread root message id"},
				"reply_to":       map[string]any{"type": "integer", "description": "Optional explicit IRVC message id to quote/reply to"},
				"channel_id":     map[string]any{"type": "integer", "description": "Optional channel id (must match this Space's channel)"},
			},
			"required": []string{"path"},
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
			"required": []string{"reaction"},
		},
	},
	{
		Name:        "intern_catchup",
		Description: "Read unread messages and active thread replies in this Space's irvc channel or DM since intern last saw it.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":       turnProperty,
				"channel_id": map[string]any{"type": "integer", "description": "Optional channel id (defaults to this Space's channel)"},
				"since":      map[string]any{"type": "integer", "description": "Optional message id override instead of stored last-seen cursor"},
				"limit":      map[string]any{"type": "integer", "description": "Optional max top-level messages to return (up to 500)"},
				"peek":       map[string]any{"type": "boolean", "description": "If true, read without advancing the stored cursor"},
			},
		},
	},
	{
		Name:        "intern_history",
		Description: "Read recent messages from this Space's irvc channel or DM.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":       turnProperty,
				"channel_id": map[string]any{"type": "integer", "description": "Optional channel id (defaults to this Space's channel)"},
				"limit":      map[string]any{"type": "integer", "description": "Number of recent messages (default 30, max 500)"},
				"before":     map[string]any{"type": "integer", "description": "Optional message id cursor for older messages"},
				"since":      map[string]any{"type": "integer", "description": "Optional message id floor to return only newer messages"},
			},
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
		Description: "Return intern daemon connection state, bot identity, repos directory, spaces, active workers, and session count.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "space_context",
		Description: "Read this Space's metadata, scope, discovered repositories, paginated MEMORY.md, and files/ listing.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"memory_offset": map[string]any{"type": "integer", "description": "Byte offset into MEMORY.md (default 0)"},
				"memory_limit":  map[string]any{"type": "integer", "description": "Max bytes of MEMORY.md to return (default 65536, max 262144)"},
			},
		},
	},
	{
		Name:        "space_memory_write",
		Description: "Write or append to this Space's durable MEMORY.md (soft warning at 24 KB, hard cap 256 KB).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{"type": "string", "description": "UTF-8 Markdown content"},
				"mode": map[string]any{
					"type":        "string",
					"enum":        []string{"replace", "append"},
					"description": "Write mode: \"replace\" (default) or \"append\"",
				},
			},
			"required": []string{"content"},
		},
	},
	{
		Name:        "space_file_read",
		Description: "Read a UTF-8 text file from this Space's files/ folder with optional offset/limit pagination.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "Relative path inside files/"},
				"offset": map[string]any{"type": "integer", "description": "Byte offset (default 0)"},
				"limit":  map[string]any{"type": "integer", "description": "Max bytes (default 65536, max 262144)"},
			},
			"required": []string{"path"},
		},
	},
	{
		Name:        "space_file_write",
		Description: "Write a UTF-8 text/Markdown artifact into this Space's files/ folder.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string", "description": "Relative path inside files/"},
				"content": map[string]any{"type": "string", "description": "UTF-8 file content"},
			},
			"required": []string{"path", "content"},
		},
	},
	{
		Name:        "worker_start",
		Description: "Spawn an isolated worker in a git worktree (when project is specified) or empty scratch folder (when project is omitted) and enroll it in the Space's automatic_wait. Parallel calls batch into a single wake when all finish.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":    turnProperty,
				"title":   map[string]any{"type": "string", "description": "Short topic title for this reusable worker (e.g. \"fix-ws-reconnect\")"},
				"prompt":  map[string]any{"type": "string", "description": "Detailed task instructions for the worker"},
				"project": map[string]any{"type": "string", "description": "Optional repository name directly under repos_dir; creates an isolated git worktree"},
				"files": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional relative file paths from Space files/ to copy into the worker's .space-inputs/",
				},
			},
			"required": []string{"title", "prompt"},
		},
	},
	{
		Name:        "worker_send",
		Description: "Send a follow-up message to an existing non-archived worker and enroll it in the Space's automatic_wait.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":    turnProperty,
				"worker":  map[string]any{"type": "string", "description": "Worker ID"},
				"message": map[string]any{"type": "string", "description": "Follow-up instructions or feedback"},
				"files": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional relative file paths from Space files/ to copy into the worker's .space-inputs/",
				},
			},
			"required": []string{"worker", "message"},
		},
	},
	{
		Name:        "worker_read",
		Description: "Read a worker's transcript with byte budgeting (default 3 latest messages, max 4 KB/msg, 20 KB total).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"worker": map[string]any{"type": "string", "description": "Worker ID"},
				"limit":  map[string]any{"type": "integer", "description": "Max messages to return (default 3, max 50)"},
				"offset": map[string]any{"type": "integer", "description": "Offset from most recent message (default 0)"},
			},
			"required": []string{"worker"},
		},
	},
	{
		Name:        "worker_list",
		Description: "List workers in this Space with state, project, branch, pending question, and 1-line summary.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"include_archived": map[string]any{"type": "boolean", "description": "Include archived workers (default false)"},
			},
		},
	},
	{
		Name:        "worker_search",
		Description: "Search open and archived workers in this Space by text query and/or changed file substring.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string", "description": "Substring to match in title, project, summary, or messages"},
				"file":  map[string]any{"type": "string", "description": "Substring to match in changed files in a worker's git worktree"},
			},
		},
	},
	{
		Name:        "worker_answer",
		Description: "Answer a worker's pending worker_ask question and re-enroll the worker in the Space's automatic_wait.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":        turnProperty,
				"worker":      map[string]any{"type": "string", "description": "Worker ID"},
				"question_id": map[string]any{"type": "string", "description": "Pending question ID"},
				"answer":      map[string]any{"type": "string", "description": "Answer text for the worker"},
			},
			"required": []string{"worker", "question_id", "answer"},
		},
	},
	{
		Name:        "worker_stop",
		Description: "Cancel an active worker's current turn.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":   turnProperty,
				"worker": map[string]any{"type": "string", "description": "Worker ID"},
			},
			"required": []string{"worker"},
		},
	},
	{
		Name:        "worker_archive",
		Description: "Archive an idle/stopped/failed worker and clean up its worktree or scratch directory safely. Refuses if active or waiting.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"worker": map[string]any{"type": "string", "description": "Worker ID"},
			},
			"required": []string{"worker"},
		},
	},
	{
		Name:        "skill_list",
		Description: "List configured skills with their names, descriptions, and optional helper files.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "skill_load",
		Description: "Read a skill's SKILL.md instructions (or an optional relative helper file inside that skill).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Skill name from skill_list or the Available skills index"},
				"file": map[string]any{"type": "string", "description": "Optional relative helper file path within the skill (omit to read SKILL.md)"},
			},
			"required": []string{"name"},
		},
	},
}

var workerMCPTools = []mcpTool{
	{
		Name:        "space_context",
		Description: "Read-only view of this Space's name, scope, brief summary, paginated MEMORY.md, and files/ listing.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"memory_offset": map[string]any{"type": "integer", "description": "Byte offset into MEMORY.md (default 0)"},
				"memory_limit":  map[string]any{"type": "integer", "description": "Max bytes of MEMORY.md to return (default 65536, max 262144)"},
			},
		},
	},
	{
		Name:        "space_file_read",
		Description: "Read a UTF-8 text file from this Space's files/ folder with optional offset/limit pagination.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string", "description": "Relative path inside files/"},
				"offset": map[string]any{"type": "integer", "description": "Byte offset (default 0)"},
				"limit":  map[string]any{"type": "integer", "description": "Max bytes (default 65536, max 262144)"},
			},
			"required": []string{"path"},
		},
	},
	{
		Name:        "worker_ask",
		Description: "Ask the Space coordinator a question when blocked on a requirement or decision. Immediately wakes the coordinator; end your turn right after calling this.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"question": map[string]any{"type": "string", "description": "Clear, concise question for the Space coordinator"},
				"choices": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Optional concrete options to choose from",
				},
			},
			"required": []string{"question"},
		},
	},
	{
		Name:        "skill_list",
		Description: "List configured skills with their names, descriptions, and optional helper files.",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{},
		},
	},
	{
		Name:        "skill_load",
		Description: "Read a skill's SKILL.md instructions (or an optional relative helper file inside that skill).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Skill name from skill_list or the Available skills index"},
				"file": map[string]any{"type": "string", "description": "Optional relative helper file path within the skill (omit to read SKILL.md)"},
			},
			"required": []string{"name"},
		},
	},
}

func toolsForRole(role MCPRole) []mcpTool {
	return toolsForRoleWithWorkers(role, true)
}

func toolsForRoleWithWorkers(role MCPRole, workersEnabled bool) []mcpTool {
	if role == MCPRoleWorker {
		return workerMCPTools
	}
	if workersEnabled {
		return coordinatorMCPTools
	}
	out := make([]mcpTool, 0, len(coordinatorMCPTools))
	for _, t := range coordinatorMCPTools {
		if strings.HasPrefix(t.Name, "worker_") {
			continue
		}
		out = append(out, t)
	}
	return out
}

func toolsForMCPConfig(cfg MCPConfig) []mcpTool {
	base := toolsForRoleWithWorkers(cfg.Role, !cfg.WorkersDisabled)
	if cfg.Role == MCPRoleWorker || !strings.EqualFold(strings.TrimSpace(cfg.ReplyMode), "channel") {
		return base
	}
	out := make([]mcpTool, len(base))
	copy(out, base)
	for i, tool := range out {
		switch tool.Name {
		case "intern_reply":
			out[i] = mcpTool{
				Name:        "intern_reply",
				Description: "Send a Markdown message directly to this Space's irvc channel (no threads or reply-to links) and mark it read. Enforces privacy guardrails.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"turn":       turnProperty,
						"body":       map[string]any{"type": "string", "description": "Markdown message body"},
						"channel_id": map[string]any{"type": "integer", "description": "Optional channel id (must match this Space's channel)"},
					},
					"required": []string{"body"},
				},
			}
		case "intern_upload":
			out[i] = mcpTool{
				Name:        "intern_upload",
				Description: "Upload an image or video file directly to this Space's irvc channel (no threads or reply-to links) with an optional caption. Enforces shared-channel privacy checks.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"turn":       turnProperty,
						"path":       map[string]any{"type": "string", "description": "Relative file path inside this Space's files/ directory"},
						"caption":    map[string]any{"type": "string", "description": "Optional text caption"},
						"channel_id": map[string]any{"type": "integer", "description": "Optional channel id (must match this Space's channel)"},
					},
					"required": []string{"path"},
				},
			}
		}
	}
	return out
}

func mcpInstructionsForRole(role MCPRole) string {
	return mcpInstructionsForConfig(MCPConfig{Role: role})
}

func mcpInstructionsForConfig(cfg MCPConfig) string {
	if cfg.Role == MCPRoleWorker {
		return workerInstructions
	}
	return coordinatorInstructionsWithOptions(!cfg.WorkersDisabled, cfg.PersonaText, cfg.ReplyMode)
}

func runMCP(client *DaemonClient, cfg MCPConfig, in io.Reader, out io.Writer) error {
	if cfg.Role == "" {
		cfg.Role = MCPRoleCoordinator
	}
	scopedClient := client.withScope(cfg.Role, cfg.SpaceID, cfg.WorkerID)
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
		resp := handleMCPRequest(scopedClient, cfg, req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return sc.Err()
}

func handleMCPRequest(client *DaemonClient, cfg MCPConfig, req rpcRequest) rpcResponse {
	if cfg.Role == "" {
		cfg.Role = MCPRoleCoordinator
	}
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
				"serverInfo":      map[string]any{"name": "intern", "version": "0.3.0"},
				"instructions":    mcpInstructionsForConfig(cfg),
			},
		}
	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}
	case "tools/list":
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result:  map[string]any{"tools": toolsForMCPConfig(cfg)},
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
		text, isErr := callMCPToolWithConfig(client, cfg, params.Name, params.Arguments)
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

func callMCPTool(client *DaemonClient, role MCPRole, name string, rawArgs json.RawMessage) (string, bool) {
	return callMCPToolWithConfig(client, MCPConfig{Role: role}, name, rawArgs)
}

func callMCPToolWithConfig(client *DaemonClient, cfg MCPConfig, name string, rawArgs json.RawMessage) (string, bool) {
	role := cfg.Role
	if role == "" {
		role = MCPRoleCoordinator
	}
	if cfg.WorkersDisabled && strings.HasPrefix(name, "worker_") {
		return fmt.Sprintf("tool %q is disabled because workers_enabled is false", name), true
	}
	if !isToolInRoleWithWorkers(name, role, !cfg.WorkersDisabled) {
		return fmt.Sprintf("tool %q is not available for role %q", name, role), true
	}
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage("{}")
	}
	var routing struct {
		Turn string `json:"turn"`
	}
	if err := json.Unmarshal(rawArgs, &routing); err != nil {
		return err.Error(), true
	}
	if routing.Turn != "" {
		client = client.withTurn(routing.Turn)
	}
	var out any
	var err error
	switch name {
	case "intern_reply":
		var args struct {
			ChannelID    int64  `json:"channel_id"`
			Body         string `json:"body"`
			Mode         string `json:"mode"`
			ThreadRootID int64  `json:"thread_root_id"`
			ReplyTo      int64  `json:"reply_to"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var msg IrvcMessage
			msg, err = client.Reply(args.ChannelID, args.Body, args.Mode, args.ThreadRootID, args.ReplyTo)
			out = deliveryResult(msg)
		}
	case "intern_upload":
		var args struct {
			ChannelID    int64  `json:"channel_id"`
			Path         string `json:"path"`
			Caption      string `json:"caption"`
			Mode         string `json:"mode"`
			ThreadRootID int64  `json:"thread_root_id"`
			ReplyTo      int64  `json:"reply_to"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var msg IrvcMessage
			_, msg, err = client.Upload(args.ChannelID, args.Path, args.Caption, args.Mode, args.ThreadRootID, args.ReplyTo)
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
	case "space_context":
		var args struct {
			MemoryOffset int `json:"memory_offset"`
			MemoryLimit  int `json:"memory_limit"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.SpaceContext(args.MemoryOffset, args.MemoryLimit)
		}
	case "space_memory_write":
		var args struct {
			Content string `json:"content"`
			Mode    string `json:"mode"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.SpaceMemoryWrite(args.Content, args.Mode)
		}
	case "space_file_read":
		var args struct {
			Path   string `json:"path"`
			Offset int    `json:"offset"`
			Limit  int    `json:"limit"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.SpaceFileRead(args.Path, args.Offset, args.Limit)
		}
	case "space_file_write":
		var args struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.SpaceFileWrite(args.Path, args.Content)
		}
	case "worker_start":
		var args struct {
			Title   string   `json:"title"`
			Prompt  string   `json:"prompt"`
			Project string   `json:"project"`
			Files   []string `json:"files"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerStart(args.Title, args.Prompt, args.Project, args.Files)
		}
	case "worker_send":
		var args struct {
			Worker  string   `json:"worker"`
			Message string   `json:"message"`
			Files   []string `json:"files"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerSend(args.Worker, args.Message, args.Files)
		}
	case "worker_read":
		var args struct {
			Worker string `json:"worker"`
			Limit  int    `json:"limit"`
			Offset int    `json:"offset"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerRead(args.Worker, args.Limit, args.Offset)
		}
	case "worker_list":
		var args struct {
			IncludeArchived bool `json:"include_archived"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerList(args.IncludeArchived)
		}
	case "worker_search":
		var args struct {
			Query string `json:"query"`
			File  string `json:"file"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerSearch(args.Query, args.File)
		}
	case "worker_answer":
		var args struct {
			Worker     string `json:"worker"`
			QuestionID string `json:"question_id"`
			Answer     string `json:"answer"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerAnswer(args.Worker, args.QuestionID, args.Answer)
		}
	case "worker_stop":
		var args struct {
			Worker string `json:"worker"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerStop(args.Worker)
		}
	case "worker_archive":
		var args struct {
			Worker string `json:"worker"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerArchive(args.Worker)
		}
	case "worker_ask":
		var args struct {
			Question string   `json:"question"`
			Choices  []string `json:"choices"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			out, err = client.WorkerAsk(args.Question, args.Choices)
		}
	case "skill_list":
		out, err = client.SkillList()
	case "skill_load":
		var args struct {
			Name string `json:"name"`
			File string `json:"file"`
		}
		if err = json.Unmarshal(rawArgs, &args); err == nil {
			var content string
			content, err = client.SkillLoad(args.Name, args.File)
			if err == nil {
				return content, false
			}
		}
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
