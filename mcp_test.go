package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMCPRoleIsolationAndFrontLoadedContract(t *testing.T) {
	// Front-loaded coordinator contract must fit within the first 512 bytes.
	if len(CoordinatorContractHeader) > 512 {
		t.Fatalf("CoordinatorContractHeader = %d bytes, want <= 512", len(CoordinatorContractHeader))
	}
	if !strings.HasPrefix(mcpInstructionsForRole(MCPRoleCoordinator), CoordinatorContractHeader) {
		t.Fatal("coordinator MCP instructions must begin with CoordinatorContractHeader")
	}

	client := newDaemonClient("/nonexistent.sock")

	// Coordinator tools/list includes IRVC + Space + Worker delegation tools, NOT worker_ask.
	coordListResp := handleMCPRequest(client, MCPConfig{Role: MCPRoleCoordinator, SpaceID: "ch-54"}, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	coordMap := coordListResp.Result.(map[string]any)
	coordTools := coordMap["tools"].([]mcpTool)
	coordNames := map[string]bool{}
	for _, tool := range coordTools {
		coordNames[tool.Name] = true
	}
	for _, mustHave := range []string{
		"intern_reply", "intern_upload", "intern_react",
		"space_context", "space_memory_write", "space_file_read", "space_file_write",
		"worker_start", "worker_send", "worker_read", "worker_list", "worker_search",
		"worker_answer", "worker_stop", "worker_archive",
		"skill_list", "skill_load",
	} {
		if !coordNames[mustHave] {
			t.Errorf("coordinator missing tool %q", mustHave)
		}
	}
	if coordNames["worker_ask"] {
		t.Error("coordinator must not expose worker_ask")
	}

	// Worker tools/list includes ONLY read-only Space/skill tools + worker_ask.
	workerListResp := handleMCPRequest(client, MCPConfig{Role: MCPRoleWorker, SpaceID: "ch-54", WorkerID: "w-1"}, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("2"),
		Method:  "tools/list",
	})
	workerMap := workerListResp.Result.(map[string]any)
	workerTools := workerMap["tools"].([]mcpTool)
	if len(workerTools) != 5 {
		t.Fatalf("worker must have exactly 5 tools, got %d: %+v", len(workerTools), workerTools)
	}
	workerNames := map[string]bool{}
	for _, tool := range workerTools {
		workerNames[tool.Name] = true
	}
	for _, mustHave := range []string{"space_context", "space_file_read", "worker_ask", "skill_list", "skill_load"} {
		if !workerNames[mustHave] {
			t.Errorf("worker missing tool %q", mustHave)
		}
	}
	for _, forbidden := range []string{"intern_reply", "intern_upload", "worker_start", "space_memory_write", "space_file_write"} {
		if workerNames[forbidden] {
			t.Errorf("worker must NOT expose %q", forbidden)
		}
		text, isErr := callMCPTool(client, MCPRoleWorker, forbidden, json.RawMessage(`{}`))
		if !isErr || !strings.Contains(text, "not available for role") {
			t.Errorf("worker call to %q should be rejected, got isErr=%v text=%q", forbidden, isErr, text)
		}
	}

	// Initialize response includes instructions.
	initResp := handleMCPRequest(client, MCPConfig{Role: MCPRoleCoordinator, SpaceID: "ch-54"}, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("3"),
		Method:  "initialize",
		Params:  json.RawMessage(`{"protocolVersion":"2024-11-05"}`),
	})
	initMap := initResp.Result.(map[string]any)
	inst, _ := initMap["instructions"].(string)
	if !strings.HasPrefix(inst, CoordinatorContractHeader) {
		t.Fatalf("initialize instructions missing front-loaded header: %q", inst)
	}
}

func TestMCPWorkersDisabledAndPersona(t *testing.T) {
	client := newDaemonClient("/nonexistent.sock")
	cfg := MCPConfig{
		Role:            MCPRoleCoordinator,
		SpaceID:         "ch-99",
		WorkersDisabled: true,
		PersonaText:     "You are Red, resident shitposter.",
	}

	listResp := handleMCPRequest(client, cfg, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	tools := listResp.Result.(map[string]any)["tools"].([]mcpTool)
	if len(tools) != 14 {
		t.Fatalf("expected 14 non-worker coordinator tools, got %d", len(tools))
	}
	seen := map[string]bool{}
	for _, tool := range tools {
		if strings.HasPrefix(tool.Name, "worker_") {
			t.Errorf("workers_enabled=false must omit %q", tool.Name)
		}
		seen[tool.Name] = true
	}
	for _, keep := range []string{
		"intern_reply", "intern_upload", "intern_react", "intern_catchup",
		"intern_history", "intern_thread", "intern_channels", "intern_status",
		"space_context", "space_memory_write", "space_file_read", "space_file_write",
		"skill_list", "skill_load",
	} {
		if !seen[keep] {
			t.Errorf("missing non-worker tool %q", keep)
		}
	}

	// Calling a worker tool when disabled must return a clear disabled error.
	callResp := handleMCPRequest(client, cfg, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("2"),
		Method:  "tools/call",
		Params:  json.RawMessage(`{"name":"worker_start","arguments":{"title":"t","prompt":"p"}}`),
	})
	callMap := callResp.Result.(map[string]any)
	isErr, _ := callMap["isError"].(bool)
	content := callMap["content"].([]map[string]string)
	if !isErr || len(content) == 0 || !strings.Contains(content[0]["text"], "workers_enabled is false") {
		t.Fatalf("expected clear disabled error, got %#v", callMap)
	}

	// Initialize instructions must include persona and omit worker delegation & corporate tone.
	initResp := handleMCPRequest(client, cfg, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("3"),
		Method:  "initialize",
		Params:  json.RawMessage(`{"protocolVersion":"2024-11-05"}`),
	})
	inst, _ := initResp.Result.(map[string]any)["instructions"].(string)
	if !strings.Contains(inst, "You are Red, resident shitposter.") {
		t.Fatalf("expected persona in MCP initialize instructions: %q", inst)
	}
	for _, forbidden := range []string{"worker_start", "worker_send", "worker_read", "Space Coordinator", "short, plain, and specific"} {
		if strings.Contains(inst, forbidden) {
			t.Errorf("coordinator instructions with persona+no-workers should not contain %q:\n%s", forbidden, inst)
		}
	}
	for _, required := range []string{"intern_reply", "intern_react", "space_context", "space_memory_write", "scope=shared"} {
		if !strings.Contains(inst, required) {
			t.Errorf("coordinator instructions missing operational rule %q:\n%s", required, inst)
		}
	}

	// ReplyMode="channel" updates instructions and strips threading params from intern_reply/intern_upload schemas.
	chanCfg := cfg
	chanCfg.ReplyMode = "channel"
	chanInit := handleMCPRequest(client, chanCfg, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("4"),
		Method:  "initialize",
		Params:  json.RawMessage(`{"protocolVersion":"2024-11-05"}`),
	})
	chanInst, _ := chanInit.Result.(map[string]any)["instructions"].(string)
	if !strings.Contains(chanInst, "Replies post directly to the channel") {
		t.Fatalf("expected channel reply guidance in instructions:\n%s", chanInst)
	}
	if strings.Contains(chanInst, "thread_root_id") || strings.Contains(chanInst, "reply_to?") {
		t.Fatalf("channel mode instructions should not tell model to pass thread_root_id/reply_to:\n%s", chanInst)
	}
	chanList := handleMCPRequest(client, chanCfg, rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("5"),
		Method:  "tools/list",
	})
	chanTools := chanList.Result.(map[string]any)["tools"].([]mcpTool)
	for _, tool := range chanTools {
		if tool.Name == "intern_reply" || tool.Name == "intern_upload" {
			props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
			for _, omitted := range []string{"mode", "thread_root_id", "reply_to"} {
				if _, ok := props[omitted]; ok {
					t.Errorf("channel mode %s schema should omit %q", tool.Name, omitted)
				}
			}
		}
	}
	// Default toolsForRole(coordinator) must remain unmutated.
	for _, tool := range toolsForRole(MCPRoleCoordinator) {
		if tool.Name == "intern_reply" {
			props := tool.InputSchema.(map[string]any)["properties"].(map[string]any)
			if _, ok := props["thread_root_id"]; !ok {
				t.Fatal("default coordinatorMCPTools intern_reply schema was mutated")
			}
		}
	}
}
