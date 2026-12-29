package main

import (
	"encoding/json"
	"testing"
)

func TestIsInternToolRejectsLookalikes(t *testing.T) {
	cases := []struct {
		call acpToolCall
		want bool
	}{
		{acpToolCall{Name: "intern_reply"}, true},
		{acpToolCall{Name: "intern_intern_reply"}, true},
		{acpToolCall{Name: "mcp__intern__intern_reply"}, true},
		{acpToolCall{Title: "intern/intern_reply"}, true},
		{acpToolCall{Name: "shell", Title: "intern_reply"}, false},
		{acpToolCall{Title: "intern_x; echo hi", Kind: "execute"}, false},
		{acpToolCall{Title: "intern_reply; echo hi"}, false},
		{acpToolCall{Name: "execute", Title: "execute"}, false},
		{acpToolCall{}, false},
	}
	for _, tc := range cases {
		if got := isInternTool(tc.call); got != tc.want {
			t.Errorf("isInternTool(%+v) = %v, want %v", tc.call, got, tc.want)
		}
	}
}

func TestSessionSettingCall(t *testing.T) {
	parse := func(raw string) acpSessionState {
		var state acpSessionState
		if err := json.Unmarshal([]byte(raw), &state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	options := parse(`{"sessionId":"s","configOptions":[
		{"id":"model","category":"model","currentValue":"a/b"},
		{"id":"effort","category":"thought_level","currentValue":"default"},
		{"id":"agent","category":"mode","currentValue":"build"}]}`)
	modes := parse(`{"sessionId":"s","modes":{"currentModeId":"ask"}}`)

	method, params, err := sessionSettingCall(options, "mode", "plan")
	if err != nil || method != "session/set_config_option" || params["configId"] != "agent" || params["value"] != "plan" {
		t.Fatalf("config option mode: %s %v %v", method, params, err)
	}
	if method, _, err := sessionSettingCall(options, "model", "a/b"); err != nil || method != "" {
		t.Fatalf("current value needs no call: %s %v", method, err)
	}
	method, params, err = sessionSettingCall(options, "thought_level", "high")
	if err != nil || method != "session/set_config_option" || params["configId"] != "effort" || params["value"] != "high" {
		t.Fatalf("config option thought_level: %s %v %v", method, params, err)
	}
	options.applyConfigUpdate(json.RawMessage(`{"configOptions":[
		{"id":"model","category":"model","currentValue":"c/d"},
		{"id":"effort","category":"thought_level","currentValue":"high"}]}`))
	if method, _, err := sessionSettingCall(options, "thought_level", "high"); err != nil || method != "" {
		t.Fatalf("updated current value needs no call: %s %v", method, err)
	}
	options.applyConfigUpdate(json.RawMessage(`{"configOptions":[
		{"id":"model","category":"model","currentValue":"c/e"}]}`))
	if _, _, err := sessionSettingCall(options, "thought_level", "high"); err == nil {
		t.Fatal("expected an error when updated configOptions drop thought_level")
	}
	method, params, err = sessionSettingCall(modes, "mode", "code")
	if err != nil || method != "session/set_mode" || params["modeId"] != "code" {
		t.Fatalf("session mode: %s %v %v", method, params, err)
	}
	if _, _, err := sessionSettingCall(modes, "model", "a/b"); err == nil {
		t.Fatal("expected an error when the agent offers no model setting")
	}
}

func TestAssistantTextKeepsFinalMessage(t *testing.T) {
	turn := &activeTurn{}
	turn.appendText("m1", "Let me ")
	turn.appendText("m1", "check.")
	turn.endText()
	if got := turn.assistantText(); got != "Let me check." {
		t.Fatalf("text before a tool call must survive a silent finish: %q", got)
	}
	turn.appendText("m1", "The answer ")
	turn.appendText("m1", "is 4.")
	if got := turn.assistantText(); got != "The answer is 4." {
		t.Fatalf("got %q", got)
	}
}
