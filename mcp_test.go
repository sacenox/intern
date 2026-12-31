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
