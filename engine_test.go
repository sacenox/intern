package main

import (
	"encoding/json"
	"testing"
)

func TestReconcileWaitParallelBatchedFanOut(t *testing.T) {
	ws := WaitState{}
	ws = EnrollWorkerInWait(ws, "w-1", 0)
	ws = EnrollWorkerInWait(ws, "w-2", 0)
	ws = EnrollWorkerInWait(ws, "w-3", 0)

	workers := map[string]WorkerSnapshot{
		"w-1": {ID: "w-1", Title: "one", State: WorkerStateRunning, Seq: 0},
		"w-2": {ID: "w-2", Title: "two", State: WorkerStateRunning, Seq: 0},
		"w-3": {ID: "w-3", Title: "three", State: WorkerStateRunning, Seq: 0},
	}

	// 1 of 3 finishes cleanly: shrink silently (Wake=false).
	workers["w-1"] = WorkerSnapshot{ID: "w-1", Title: "one", State: WorkerStateIdle, Seq: 1, LastSummary: "done 1"}
	r1 := ReconcileWait(ws, workers)
	if r1.Wake {
		t.Fatalf("expected silent shrink when 1 of 3 finishes, got wake (%+v)", r1)
	}
	if len(r1.NextWait.WaitingWorkers) != 2 || len(r1.NextWait.Completed) != 1 {
		t.Fatalf("unexpected wait after w-1: %+v", r1.NextWait)
	}

	// 2 of 3 finishes cleanly: still shrink silently.
	workers["w-2"] = WorkerSnapshot{ID: "w-2", Title: "two", State: WorkerStateIdle, Seq: 1, LastSummary: "done 2"}
	r2 := ReconcileWait(r1.NextWait, workers)
	if r2.Wake {
		t.Fatalf("expected silent shrink when 2 of 3 finish, got wake (%+v)", r2)
	}
	if len(r2.NextWait.WaitingWorkers) != 1 || len(r2.NextWait.Completed) != 2 {
		t.Fatalf("unexpected wait after w-2: %+v", r2.NextWait)
	}

	// 3 of 3 finishes cleanly: wake ONCE with all 3 completed summaries.
	workers["w-3"] = WorkerSnapshot{ID: "w-3", Title: "three", State: WorkerStateIdle, Seq: 1, LastSummary: "done 3"}
	r3 := ReconcileWait(r2.NextWait, workers)
	if !r3.Wake || r3.Reason != WaitWakeAllDone {
		t.Fatalf("expected all_done wake on final worker, got %+v", r3)
	}
	if len(r3.Completed) != 3 {
		t.Fatalf("expected all 3 completed workers in single wake, got %+v", r3.Completed)
	}
	if len(r3.NextWait.WaitingWorkers) != 0 || len(r3.NextWait.Completed) != 0 {
		t.Fatalf("expected wait cleared after all_done, got %+v", r3.NextWait)
	}
	for _, id := range []string{"w-1", "w-2", "w-3"} {
		if r3.CoveredWorkerSeq[id] != 1 {
			t.Fatalf("expected %s covered at seq 1, got %+v", id, r3.CoveredWorkerSeq)
		}
	}
}

func TestReconcileWaitUrgentFailureAndQuestionDedup(t *testing.T) {
	ws := WaitState{}
	ws = EnrollWorkerInWait(ws, "w-1", 0)
	ws = EnrollWorkerInWait(ws, "w-2", 0)

	workers := map[string]WorkerSnapshot{
		"w-1": {
			ID: "w-1", Title: "one", State: WorkerStateWaitingAnswer, Seq: 1,
			PendingQuestion: &PendingQuestion{ID: "q-1", Question: "Use Postgres or SQLite?"},
		},
		"w-2": {ID: "w-2", Title: "two", State: WorkerStateRunning, Seq: 0},
	}

	// First reconcile: urgent wake for question q-1; both workers stay enrolled.
	r1 := ReconcileWait(ws, workers)
	if !r1.Wake || r1.Reason != WaitWakeWorkerQuestion {
		t.Fatalf("expected urgent question wake, got %+v", r1)
	}
	if len(r1.Questions) != 1 || r1.Questions[0].PendingQuestion.ID != "q-1" {
		t.Fatalf("unexpected questions: %+v", r1.Questions)
	}
	if len(r1.NextWait.WaitingWorkers) != 2 {
		t.Fatalf("expected both workers kept enrolled, got %+v", r1.NextWait.WaitingWorkers)
	}

	// Second reconcile while q-1 is still unanswered: must NOT re-wake!
	r2 := ReconcileWait(r1.NextWait, workers)
	if r2.Wake {
		t.Fatalf("must not re-wake on already reported question q-1: %+v", r2)
	}

	// Sibling w-2 fails: urgent wake for failure while w-1 stays enrolled.
	workers["w-2"] = WorkerSnapshot{ID: "w-2", Title: "two", State: WorkerStateFailed, Seq: 1, LastError: "build failed"}
	r3 := ReconcileWait(r2.NextWait, workers)
	if !r3.Wake || r3.Reason != WaitWakeWorkerFailed {
		t.Fatalf("expected urgent failure wake, got %+v", r3)
	}
	if len(r3.Failed) != 1 || r3.Failed[0].WorkerID != "w-2" {
		t.Fatalf("unexpected failed list: %+v", r3.Failed)
	}
	if len(r3.NextWait.WaitingWorkers) != 1 || r3.NextWait.WaitingWorkers[0] != "w-1" {
		t.Fatalf("expected w-1 still enrolled, got %+v", r3.NextWait.WaitingWorkers)
	}

	// Coordinator answers w-1 -> re-enrolls after seq 1, clears reported question.
	wsAfterAnswer := EnrollWorkerInWait(r3.NextWait, "w-1", 1)
	if _, ok := wsAfterAnswer.ReportedQuestions["w-1"]; ok {
		t.Fatalf("expected reported question cleared on re-enroll")
	}
	// w-1 finishes at seq 2 -> all_done wake.
	workers["w-1"] = WorkerSnapshot{ID: "w-1", Title: "one", State: WorkerStateIdle, Seq: 2, LastSummary: "done"}
	r4 := ReconcileWait(wsAfterAnswer, workers)
	if !r4.Wake || r4.Reason != WaitWakeAllDone || len(r4.Completed) != 1 {
		t.Fatalf("expected final all_done for w-1, got %+v", r4)
	}
}

func TestCoversAndDecideNextStepDeduplication(t *testing.T) {
	done1, _ := json.Marshal(WorkerDonePayload{WorkerID: "w-1", Seq: 1, Summary: "done 1"})
	done2, _ := json.Marshal(WorkerDonePayload{WorkerID: "w-2", Seq: 2, Summary: "done 2"})
	waitOver, _ := json.Marshal(WaitOverPayload{
		Reason: WaitWakeAllDone,
		Completed: []CompletedWorkerRecord{
			{WorkerID: "w-1", Seq: 1, Summary: "done 1"},
		},
		CoveredWorkerSeq: map[string]int64{"w-1": 1},
	})

	itemDone1 := InboxItem{ID: 1, Kind: InboxKindWorkerDone, Status: InboxStatusWaiting, PayloadJSON: string(done1), StartsTurn: false}
	itemDone2 := InboxItem{ID: 2, Kind: InboxKindWorkerDone, Status: InboxStatusWaiting, PayloadJSON: string(done2), StartsTurn: false}
	itemWait := InboxItem{ID: 3, Kind: InboxKindWaitOver, Status: InboxStatusWaiting, PayloadJSON: string(waitOver), StartsTurn: true}

	// Quiet notices alone must not start a turn.
	if dec := DecideNextStep(false, []InboxItem{itemDone1}); dec.Action != StepIdle {
		t.Fatalf("quiet worker_done must not start turn: %+v", dec)
	}

	// Running actor must remain idle.
	if dec := DecideNextStep(true, []InboxItem{itemWait}); dec.Action != StepIdle {
		t.Fatalf("running actor must not start turn: %+v", dec)
	}

	// With wait_over present, covered worker_done (w-1) is withdrawn while uncovered (w-2) is kept.
	dec := DecideNextStep(false, []InboxItem{itemDone1, itemDone2, itemWait})
	if dec.Action != StepStartTurn {
		t.Fatalf("expected start_turn, got %+v", dec)
	}
	if len(dec.Withdraw) != 1 || dec.Withdraw[0].ID != 1 {
		t.Fatalf("expected item 1 withdrawn as covered, got %+v", dec.Withdraw)
	}
	if len(dec.Deliver) != 2 || dec.Deliver[0].ID != 2 || dec.Deliver[1].ID != 3 {
		t.Fatalf("expected items 2 and 3 delivered, got %+v", dec.Deliver)
	}

	// Multiple waiting IRVC messages must be delivered one per turn so each gets its own reply thread.
	irvc1 := InboxItem{ID: 10, Kind: InboxKindIRVCMessage, Status: InboxStatusWaiting, StartsTurn: true}
	irvc2 := InboxItem{ID: 11, Kind: InboxKindIRVCMessage, Status: InboxStatusWaiting, StartsTurn: true}
	note := InboxItem{ID: 12, Kind: InboxKindSystemNote, Status: InboxStatusWaiting, StartsTurn: false}
	dec2 := DecideNextStep(false, []InboxItem{irvc1, irvc2, note})
	if dec2.Action != StepStartTurn || len(dec2.Deliver) != 2 || dec2.Deliver[0].ID != 10 || dec2.Deliver[1].ID != 12 {
		t.Fatalf("expected first IRVC message + system note only, got %+v", dec2)
	}
}

func TestShouldFallbackReplyQuietAutonomousTurns(t *testing.T) {
	cases := []struct {
		name string
		in   FallbackInput
		want FallbackAction
	}{
		{
			name: "already replied",
			in:   FallbackInput{HasUserEvent: true, HasRepliedOrReacted: true, AssistantText: "hi"},
			want: FallbackNone,
		},
		{
			name: "autonomous turn only dispatches worker",
			in:   FallbackInput{HasUserEvent: false, DispatchedWork: true, ActiveWorkers: 1, AssistantText: "Dispatching next worker."},
			want: FallbackNone,
		},
		{
			name: "autonomous turn answers worker silently",
			in:   FallbackInput{HasUserEvent: false, DispatchedWork: true, ActiveWorkers: 1, AssistantText: ""},
			want: FallbackNone,
		},
		{
			name: "autonomous turn produces final text with no active workers",
			in:   FallbackInput{HasUserEvent: false, DispatchedWork: false, ActiveWorkers: 0, AssistantText: "All checks passed.", StopReason: "end_turn"},
			want: FallbackPostText,
		},
		{
			name: "autonomous turn pure housekeeping stays quiet",
			in:   FallbackInput{HasUserEvent: false, DidHousekeeping: true, ActiveWorkers: 0, AssistantText: "Archived worker and updated MEMORY.md.", StopReason: "end_turn"},
			want: FallbackNone,
		},
		{
			name: "autonomous turn denied tool with no active workers reports error",
			in:   FallbackInput{HasUserEvent: false, DeniedTool: "run_command", ActiveWorkers: 0, StopReason: "cancelled"},
			want: FallbackError,
		},
		{
			name: "autonomous turn with active workers still running stays quiet",
			in:   FallbackInput{HasUserEvent: false, DispatchedWork: false, ActiveWorkers: 2, AssistantText: "Still waiting."},
			want: FallbackNone,
		},
		{
			name: "user turn dispatches worker silently with pickup reaction",
			in:   FallbackInput{HasUserEvent: true, DispatchedWork: true, ActiveWorkers: 1, AssistantText: "", StopReason: "end_turn"},
			want: FallbackNone,
		},
		{
			name: "user turn dispatches worker with brief ack text",
			in:   FallbackInput{HasUserEvent: true, DispatchedWork: true, ActiveWorkers: 1, AssistantText: "On it!", StopReason: "end_turn"},
			want: FallbackPostText,
		},
		{
			name: "user turn with no reply and no dispatch is error",
			in:   FallbackInput{HasUserEvent: true, DispatchedWork: false, AssistantText: "", StopReason: "end_turn"},
			want: FallbackError,
		},
		{
			name: "user turn cancelled with denied tool is error",
			in:   FallbackInput{HasUserEvent: true, AssistantText: "partial", StopReason: "cancelled", DeniedTool: "run_command"},
			want: FallbackError,
		},
		{
			name: "user turn plain text fallback",
			in:   FallbackInput{HasUserEvent: true, AssistantText: "Hello!", StopReason: "end_turn"},
			want: FallbackPostText,
		},
	}
	for _, tc := range cases {
		if got := ShouldFallbackReply(tc.in); got != tc.want {
			t.Errorf("%s: ShouldFallbackReply(%+v) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}
