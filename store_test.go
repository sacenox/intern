package main

import (
	"strings"
	"testing"
)

func TestStoreIRVCDedupAndCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	st, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer st.Close()

	sp, err := st.UpsertSpace(54, "alpha-dev", false, "shared")
	if err != nil {
		t.Fatalf("UpsertSpace: %v", err)
	}
	if sp.SpaceID != "ch-54" {
		t.Fatalf("spaceID = %q, want ch-54", sp.SpaceID)
	}

	ev := QueueEvent{
		Kind:        "mention",
		ChannelID:   54,
		ChannelType: "text",
		ChannelName: "alpha-dev",
		Scope:       "shared",
		MessageID:   100,
		Author:      "alice",
		Body:        "@intern hello",
		CreatedAt:   1000,
	}
	id1, added, err := st.EnqueueIRVCMessage(sp.SpaceID, ev)
	if err != nil || !added || id1 <= 0 {
		t.Fatalf("first EnqueueIRVCMessage: id=%d added=%v err=%v", id1, added, err)
	}
	_, added2, err := st.EnqueueIRVCMessage(sp.SpaceID, ev)
	if err != nil || added2 {
		t.Fatalf("duplicate message should be skipped: added=%v err=%v", added2, err)
	}

	// Claim turn marks item handed.
	batch, err := st.ClaimNextTurn(TargetSpace, sp.SpaceID)
	if err != nil || len(batch) != 1 || batch[0].Status != InboxStatusHanded {
		t.Fatalf("ClaimNextTurn: batch=%+v err=%v", batch, err)
	}

	// Simulate crash and reopen: handed item resets to waiting and replays.
	_ = st.Close()
	st2, err := openStore(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()

	// Dedup persists across restarts.
	_, added3, err := st2.EnqueueIRVCMessage(sp.SpaceID, ev)
	if err != nil || added3 {
		t.Fatalf("duplicate after restart should be skipped: added=%v err=%v", added3, err)
	}

	spaces, workers, err := st2.RecoverOnStartup()
	if err != nil || len(spaces) != 1 || spaces[0] != sp.SpaceID || len(workers) != 0 {
		t.Fatalf("RecoverOnStartup: spaces=%v workers=%v err=%v", spaces, workers, err)
	}
	batch2, err := st2.ClaimNextTurn(TargetSpace, sp.SpaceID)
	if err != nil || len(batch2) != 1 || batch2[0].ID != id1 {
		t.Fatalf("replay ClaimNextTurn: batch=%+v err=%v", batch2, err)
	}
	if err := st2.MarkInboxHeard([]int64{batch2[0].ID}); err != nil {
		t.Fatalf("MarkInboxHeard: %v", err)
	}
	stats, err := st2.Stats()
	if err != nil || stats.TotalEvents != 1 || stats.UnreadEvents != 0 {
		t.Fatalf("Stats after heard: %+v err=%v", stats, err)
	}
}

func TestStoreParallelWorkersWaitBatchingAndMessages(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatalf("openStore: %v", err)
	}
	defer st.Close()

	sp, err := st.UpsertSpace(54, "alpha-dev", false, "shared")
	if err != nil {
		t.Fatal(err)
	}

	w1, _, err := st.CreateWorkerAndEnroll(WorkerRecord{
		SpaceID:         sp.SpaceID,
		Title:           "check-a",
		Project:         "repo-a",
		OriginChannelID: 54,
		OriginMessageID: 10,
	}, "inspect repo-a", nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	w2, _, err := st.CreateWorkerAndEnroll(WorkerRecord{
		SpaceID:         sp.SpaceID,
		Title:           "check-b",
		Project:         "repo-b",
		OriginChannelID: 54,
		OriginMessageID: 10,
	}, "inspect repo-b", nil, 6)
	if err != nil {
		t.Fatal(err)
	}

	if active, err := st.CountActiveWorkers(sp.SpaceID); err != nil || active != 2 {
		t.Fatalf("CountActiveWorkers = %d (%v), want 2", active, err)
	}

	// Claim and complete w1 -> silent shrink (wokeSpace=false), quiet worker_done queued.
	b1, err := st.ClaimNextTurn(TargetWorker, w1.ID)
	if err != nil || len(b1) != 1 {
		t.Fatalf("claim w1: %+v %v", b1, err)
	}
	woke, _, err := st.CompleteWorkerTurn(w1.ID, []int64{b1[0].ID}, WorkerStateIdle, "full report A "+strings.Repeat("x", 5000), "report A ok", "", nil)
	if err != nil || woke {
		t.Fatalf("w1 completion should not wake yet: woke=%v err=%v", woke, err)
	}
	if spBatch, err := st.ClaimNextTurn(TargetSpace, sp.SpaceID); err != nil || len(spBatch) != 0 {
		t.Fatalf("space should remain idle while w2 runs: %+v %v", spBatch, err)
	}

	// Claim and complete w2 -> wakes space ONCE with wait_over; w1's quiet worker_done withdrawn!
	b2, err := st.ClaimNextTurn(TargetWorker, w2.ID)
	if err != nil || len(b2) != 1 {
		t.Fatalf("claim w2: %+v %v", b2, err)
	}
	woke, _, err = st.CompleteWorkerTurn(w2.ID, []int64{b2[0].ID}, WorkerStateIdle, "full report B", "report B ok", "", nil)
	if err != nil || !woke {
		t.Fatalf("w2 completion should wake space: woke=%v err=%v", woke, err)
	}

	spBatch, err := st.ClaimNextTurn(TargetSpace, sp.SpaceID)
	if err != nil || len(spBatch) != 1 || spBatch[0].Kind != InboxKindWaitOver {
		t.Fatalf("expected single deduplicated wait_over, got %+v (%v)", spBatch, err)
	}

	// Byte-budgeted worker_read truncates > 4KB message.
	msgs, total, trunc, err := st.ReadWorkerMessages(w1.ID, 3, 0)
	if err != nil || total != 2 || len(msgs) != 2 || !trunc {
		t.Fatalf("ReadWorkerMessages: len=%d total=%d trunc=%v err=%v", len(msgs), total, trunc, err)
	}
	if len(msgs[1].Body) > 4*1024 {
		t.Fatalf("expected message truncated to <= 4KB, got %d bytes", len(msgs[1].Body))
	}

	// Search works across workers.
	found, err := st.SearchWorkers(sp.SpaceID, "report B")
	if err != nil || len(found) != 1 || found[0].ID != w2.ID {
		t.Fatalf("SearchWorkers: %+v (%v)", found, err)
	}

	// Archiving idle worker succeeds; re-sending to archived fails.
	if _, _, err := st.ArchiveWorker(w1.ID); err != nil {
		t.Fatalf("ArchiveWorker w1: %v", err)
	}
	if _, _, err := st.EnqueueWorkerSendAndEnroll(w1.ID, "more", nil, 6); err == nil {
		t.Fatal("expected error sending to archived worker")
	}
}

func TestStoreWorkerQuestionAndArchiveGuard(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sp, _ := st.UpsertSpace(55, "alice", true, "private")
	w, _, err := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "deploy"}, "check deploy", nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := st.ClaimNextTurn(TargetWorker, w.ID)
	woke, _, err := st.CompleteWorkerTurn(w.ID, []int64{b[0].ID}, WorkerStateWaitingAnswer, "", "need env", "", &PendingQuestion{
		ID:       "q-42",
		Question: "Staging or prod?",
		Choices:  []string{"staging", "prod"},
	})
	if err != nil || !woke {
		t.Fatalf("worker question must wake space urgently: woke=%v err=%v", woke, err)
	}
	// worker_send must be rejected while waiting_answer.
	if _, _, err := st.EnqueueWorkerSendAndEnroll(w.ID, "ignored", nil, 6); err == nil || !strings.Contains(err.Error(), "worker_answer") {
		t.Fatalf("expected worker_send rejected while waiting_answer, got %v", err)
	}
	// Archive must refuse while waiting_answer.
	if _, _, err := st.ArchiveWorker(w.ID); err == nil {
		t.Fatal("expected archive refused while waiting_answer")
	}
	// Answer re-enrolls and queues worker_answer.
	w2, _, err := st.AnswerWorkerAndEnroll(w.ID, "q-42", "staging")
	if err != nil || w2.PendingQuestion != nil || w2.State != WorkerStateRunning {
		t.Fatalf("AnswerWorkerAndEnroll: %+v (%v)", w2, err)
	}
	wb, err := st.ClaimNextTurn(TargetWorker, w.ID)
	if err != nil || len(wb) != 1 || wb[0].Kind != InboxKindWorkerAnswer {
		t.Fatalf("expected worker_answer inbox item, got %+v (%v)", wb, err)
	}
}

func TestStoreQueuedWorkerSendDeferredWaitAndUnenrolledFailures(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sp, _ := st.UpsertSpace(60, "dev", false, "shared")
	w, _, err := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "multi"}, "turn 1", nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := st.ClaimNextTurn(TargetWorker, w.ID)
	if err != nil || len(b1) != 1 {
		t.Fatalf("claim turn 1: %+v %v", b1, err)
	}
	// Queue a second message while turn 1 is still running.
	if _, _, err := st.EnqueueWorkerSendAndEnroll(w.ID, "turn 2", nil, 6); err != nil {
		t.Fatal(err)
	}
	// Completing turn 1 must NOT transition to idle or wake Space while turn 2 is waiting!
	woke, _, err := st.CompleteWorkerTurn(w.ID, []int64{b1[0].ID}, WorkerStateIdle, "out 1", "turn 1 done", "", nil)
	if err != nil || woke {
		t.Fatalf("turn 1 completion with queued turn 2 must not wake Space: woke=%v err=%v", woke, err)
	}
	gotW, _ := st.GetWorker(w.ID)
	if gotW.State != WorkerStateRunning {
		t.Fatalf("worker state = %s, want running while turn 2 is queued", gotW.State)
	}
	// Now turn 2 fails -> must wake Space immediately.
	b2, err := st.ClaimNextTurn(TargetWorker, w.ID)
	if err != nil || len(b2) != 1 {
		t.Fatalf("claim turn 2: %+v %v", b2, err)
	}
	woke, _, err = st.CompleteWorkerTurn(w.ID, []int64{b2[0].ID}, WorkerStateFailed, "", "boom", "boom", nil)
	if err != nil || !woke {
		t.Fatalf("turn 2 failure must wake Space: woke=%v err=%v", woke, err)
	}

	// Un-enrolled worker failure must still wake Space so failures are never silently dropped.
	w2, _, err := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "unenrolled"}, "go", nil, 6)
	if err != nil {
		t.Fatal(err)
	}
	// Clear wait manually to simulate un-enrolled state, then fail.
	ub, _ := st.ClaimNextTurn(TargetWorker, w2.ID)
	_, _ = st.db.Exec(`DELETE FROM waits WHERE space_id = ?`, sp.SpaceID)
	woke, _, err = st.CompleteWorkerTurn(w2.ID, []int64{ub[0].ID}, WorkerStateFailed, "", "crash", "crash", nil)
	if err != nil || !woke {
		t.Fatalf("un-enrolled worker failure must still wake Space: woke=%v err=%v", woke, err)
	}
}

func TestStoreStopIdleWorkerAndCompareClearSession(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sp, _ := st.UpsertSpace(61, "dev", false, "shared")
	// Compare-and-clear must not clobber a newer session ID.
	if err := st.SetSpaceSession(sp.SpaceID, "sess-new", 100); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearSpaceSessionIfMatch(sp.SpaceID, "sess-old"); err != nil {
		t.Fatal(err)
	}
	spAfter, _ := st.GetSpace(sp.SpaceID)
	if spAfter.SessionID != "sess-new" {
		t.Fatalf("ClearSpaceSessionIfMatch clobbered newer session: %q", spAfter.SessionID)
	}

	// StopIdleOrWaitingWorker reconciles wait and wakes Space when last sibling is stopped.
	w1, _, _ := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "w1"}, "p1", nil, 6)
	w2, _, _ := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "w2"}, "p2", nil, 6)
	b1, _ := st.ClaimNextTurn(TargetWorker, w1.ID)
	woke1, _, _ := st.CompleteWorkerTurn(w1.ID, []int64{b1[0].ID}, WorkerStateIdle, "done", "done", "", nil)
	if woke1 {
		t.Fatal("w1 completion should shrink silently while w2 is enrolled")
	}
	stopped, woke2, err := st.StopIdleOrWaitingWorker(w2.ID)
	if err != nil || !woke2 || stopped.State != WorkerStateStopped {
		t.Fatalf("StopIdleOrWaitingWorker should wake Space for buffered w1: state=%s woke=%v err=%v", stopped.State, woke2, err)
	}
}

func TestStoreQueuedSendRespectsWaitingAnswerStopAndConcurrencyCap(t *testing.T) {
	st, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	sp, _ := st.UpsertSpace(62, "dev", false, "shared")

	// 1. Queued worker_send during a running turn must NOT run while worker is waiting_answer.
	w1, _, err := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "ask-with-queued"}, "turn 1", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	b1, err := st.ClaimNextTurn(TargetWorker, w1.ID)
	if err != nil || len(b1) != 1 {
		t.Fatalf("claim w1 turn 1: %+v %v", b1, err)
	}
	if _, _, err := st.EnqueueWorkerSendAndEnroll(w1.ID, "queued follow-up", nil, 2); err != nil {
		t.Fatal(err)
	}
	woke, _, err := st.CompleteWorkerTurn(w1.ID, []int64{b1[0].ID}, WorkerStateWaitingAnswer, "", "need choice", "", &PendingQuestion{
		ID:       "q-99",
		Question: "A or B?",
	})
	if err != nil || !woke {
		t.Fatalf("expected waiting_answer wake: woke=%v err=%v", woke, err)
	}
	// ClaimNextTurn must return empty until worker_answer arrives.
	if claimed, err := st.ClaimNextTurn(TargetWorker, w1.ID); err != nil || len(claimed) != 0 {
		t.Fatalf("expected waiting_answer worker not to claim queued worker_message, got %+v (%v)", claimed, err)
	}
	// Once answered, both the queued follow-up and the answer are claimable together.
	if _, _, err := st.AnswerWorkerAndEnroll(w1.ID, "q-99", "A"); err != nil {
		t.Fatal(err)
	}
	claimed, err := st.ClaimNextTurn(TargetWorker, w1.ID)
	if err != nil || len(claimed) != 2 {
		t.Fatalf("expected answer + queued message claimed after AnswerWorkerAndEnroll, got %+v (%v)", claimed, err)
	}

	// 2. Stopping an active turn withdraws queued follow-ups so the worker stays stopped.
	if _, _, err := st.EnqueueWorkerSendAndEnroll(w1.ID, "should be withdrawn", nil, 2); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CompleteWorkerTurn(w1.ID, []int64{claimed[0].ID, claimed[1].ID}, WorkerStateStopped, "", "Stopped.", "", nil); err != nil {
		t.Fatal(err)
	}
	if afterStop, err := st.ClaimNextTurn(TargetWorker, w1.ID); err != nil || len(afterStop) != 0 {
		t.Fatalf("stopped worker must not resurrect on queued message: %+v (%v)", afterStop, err)
	}

	// 3. Reactivating a stopped/idle worker via worker_send enforces maxConcurrent cap,
	// while sending to an already-running worker is still allowed.
	w2, _, err := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "active-1"}, "go", nil, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.CreateWorkerAndEnroll(WorkerRecord{SpaceID: sp.SpaceID, Title: "active-2"}, "go", nil, 2); err != nil {
		t.Fatal(err)
	}
	// Cap is 2 and 2 workers are active; reactivating stopped w1 must fail.
	if _, _, err := st.EnqueueWorkerSendAndEnroll(w1.ID, "overflow", nil, 2); err == nil || !strings.Contains(err.Error(), "concurrency cap") {
		t.Fatalf("expected concurrency cap error reactivating stopped worker, got %v", err)
	}
	// Sending a follow-up to already-running w2 still succeeds.
	if _, _, err := st.EnqueueWorkerSendAndEnroll(w2.ID, "more for running", nil, 2); err != nil {
		t.Fatalf("expected follow-up to already-running worker allowed at cap, got %v", err)
	}
}
