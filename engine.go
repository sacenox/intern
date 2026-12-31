package main

import (
	"encoding/json"
	"slices"
	"strings"
)

type WorkerState string

const (
	WorkerStateIdle          WorkerState = "idle"
	WorkerStateRunning       WorkerState = "running"
	WorkerStateWaitingAnswer WorkerState = "waiting_answer"
	WorkerStateStopped       WorkerState = "stopped"
	WorkerStateFailed        WorkerState = "failed"
	WorkerStateArchived      WorkerState = "archived"
)

func (s WorkerState) IsActive() bool {
	return s == WorkerStateRunning || s == WorkerStateWaitingAnswer
}

type InboxTargetKind string

const (
	TargetSpace  InboxTargetKind = "space"
	TargetWorker InboxTargetKind = "worker"
)

type InboxKind string

const (
	InboxKindIRVCMessage   InboxKind = "irvc_message"
	InboxKindWorkerDone    InboxKind = "worker_done"
	InboxKindWaitOver      InboxKind = "wait_over"
	InboxKindWorkerMessage InboxKind = "worker_message"
	InboxKindWorkerAnswer  InboxKind = "worker_answer"
	InboxKindSystemNote    InboxKind = "system_note"
)

type InboxStatus string

const (
	InboxStatusWaiting   InboxStatus = "waiting"
	InboxStatusHanded    InboxStatus = "handed"
	InboxStatusHeard     InboxStatus = "heard"
	InboxStatusWithdrawn InboxStatus = "withdrawn"
)

type PendingQuestion struct {
	ID        string   `json:"id"`
	Question  string   `json:"question"`
	Choices   []string `json:"choices,omitempty"`
	CreatedAt int64    `json:"createdAt"`
}

type WorkerSnapshot struct {
	ID                 string           `json:"id"`
	SpaceID            string           `json:"spaceId"`
	Title              string           `json:"title"`
	Project            string           `json:"project,omitempty"`
	State              WorkerState      `json:"state"`
	Seq                int64            `json:"seq"`
	LastSummary        string           `json:"lastSummary,omitempty"`
	LastError          string           `json:"lastError,omitempty"`
	PendingQuestion    *PendingQuestion `json:"pendingQuestion,omitempty"`
	OriginChannelID    int64            `json:"originChannelId,omitempty"`
	OriginThreadRootID int64            `json:"originThreadRootId,omitempty"`
	OriginMessageID    int64            `json:"originMessageId,omitempty"`
}

type CompletedWorkerRecord struct {
	WorkerID           string `json:"workerId"`
	Title              string `json:"title"`
	Project            string `json:"project,omitempty"`
	Seq                int64  `json:"seq"`
	State              string `json:"state"`
	Summary            string `json:"summary,omitempty"`
	Error              string `json:"error,omitempty"`
	OriginChannelID    int64  `json:"originChannelId,omitempty"`
	OriginThreadRootID int64  `json:"originThreadRootId,omitempty"`
	OriginMessageID    int64  `json:"originMessageId,omitempty"`
}

type WaitState struct {
	WaitingWorkers    []string                `json:"waitingWorkers"`
	ReportedQuestions map[string]string       `json:"reportedQuestions"`
	AfterSeqs         map[string]int64        `json:"afterSeqs"`
	Completed         []CompletedWorkerRecord `json:"completed,omitempty"`
}

func cloneWaitState(w WaitState) WaitState {
	out := WaitState{
		WaitingWorkers:    slices.Clone(w.WaitingWorkers),
		ReportedQuestions: make(map[string]string, len(w.ReportedQuestions)),
		AfterSeqs:         make(map[string]int64, len(w.AfterSeqs)),
		Completed:         slices.Clone(w.Completed),
	}
	for k, v := range w.ReportedQuestions {
		out.ReportedQuestions[k] = v
	}
	for k, v := range w.AfterSeqs {
		out.AfterSeqs[k] = v
	}
	return out
}

// EnrollWorkerInWait atomically enrolls (or re-enrolls) workerID into the Space's
// single merged automatic_wait starting after currentSeq.
func EnrollWorkerInWait(w WaitState, workerID string, currentSeq int64) WaitState {
	next := cloneWaitState(w)
	if !slices.Contains(next.WaitingWorkers, workerID) {
		next.WaitingWorkers = append(next.WaitingWorkers, workerID)
	}
	next.AfterSeqs[workerID] = currentSeq
	delete(next.ReportedQuestions, workerID)
	// Drop any stale completed record for this worker if it is being re-dispatched.
	if len(next.Completed) > 0 {
		filtered := next.Completed[:0]
		for _, c := range next.Completed {
			if c.WorkerID != workerID {
				filtered = append(filtered, c)
			}
		}
		next.Completed = filtered
	}
	return next
}

// RemoveWorkerFromWait removes workerID from the Space's automatic_wait (e.g. on archive).
func RemoveWorkerFromWait(w WaitState, workerID string) WaitState {
	next := cloneWaitState(w)
	filtered := make([]string, 0, len(next.WaitingWorkers))
	for _, id := range next.WaitingWorkers {
		if id != workerID {
			filtered = append(filtered, id)
		}
	}
	next.WaitingWorkers = filtered
	delete(next.AfterSeqs, workerID)
	delete(next.ReportedQuestions, workerID)
	if len(next.Completed) > 0 {
		kept := next.Completed[:0]
		for _, c := range next.Completed {
			if c.WorkerID != workerID {
				kept = append(kept, c)
			}
		}
		next.Completed = kept
	}
	return next
}

type WaitWakeReason string

const (
	WaitWakeNone           WaitWakeReason = ""
	WaitWakeAllDone        WaitWakeReason = "all_done"
	WaitWakeWorkerFailed   WaitWakeReason = "worker_failed"
	WaitWakeWorkerQuestion WaitWakeReason = "worker_question"
)

type WaitReconcileResult struct {
	NextWait         WaitState
	Wake             bool
	Reason           WaitWakeReason
	Completed        []CompletedWorkerRecord
	Failed           []CompletedWorkerRecord
	Questions        []WorkerSnapshot
	StillWaiting     []string
	CoveredWorkerSeq map[string]int64
}

// ReconcileWait evaluates the Space's single automatic_wait against current worker snapshots.
//   - Clean completion of 1 of N enrolled workers shrinks the wait silently (Wake=false)
//     and buffers the worker's completion record until all N finish or an urgent wake fires.
//   - Clean completion of the last enrolled worker wakes the coordinator once (all_done)
//     with all buffered + newly completed workers.
//   - Any enrolled worker failing or asking an unreported question wakes the coordinator
//     immediately while keeping remaining siblings enrolled and recording reported question IDs.
func ReconcileWait(w WaitState, workers map[string]WorkerSnapshot) WaitReconcileResult {
	next := cloneWaitState(w)
	if len(next.WaitingWorkers) == 0 {
		return WaitReconcileResult{NextWait: next}
	}

	var stillWaiting []string
	var newlyCompleted []CompletedWorkerRecord
	var failed []CompletedWorkerRecord
	var questions []WorkerSnapshot

	for _, wid := range next.WaitingWorkers {
		snap, ok := workers[wid]
		if !ok || snap.State == WorkerStateArchived {
			delete(next.AfterSeqs, wid)
			delete(next.ReportedQuestions, wid)
			continue
		}
		afterSeq := next.AfterSeqs[wid]

		if snap.State == WorkerStateWaitingAnswer && snap.PendingQuestion != nil {
			if next.ReportedQuestions[wid] != snap.PendingQuestion.ID {
				questions = append(questions, snap)
				next.ReportedQuestions[wid] = snap.PendingQuestion.ID
			}
			stillWaiting = append(stillWaiting, wid)
			continue
		}

		if snap.State == WorkerStateFailed && snap.Seq > afterSeq {
			failed = append(failed, completedRecordFromSnapshot(snap))
			delete(next.AfterSeqs, wid)
			delete(next.ReportedQuestions, wid)
			continue
		}

		if (snap.State == WorkerStateIdle || snap.State == WorkerStateStopped) && snap.Seq > afterSeq {
			newlyCompleted = append(newlyCompleted, completedRecordFromSnapshot(snap))
			delete(next.AfterSeqs, wid)
			delete(next.ReportedQuestions, wid)
			continue
		}

		stillWaiting = append(stillWaiting, wid)
	}

	allCompleted := append(slices.Clone(next.Completed), newlyCompleted...)
	next.WaitingWorkers = stillWaiting

	// Urgent early wakeup on failure or new question.
	if len(failed) > 0 || len(questions) > 0 {
		reason := WaitWakeWorkerFailed
		if len(questions) > 0 {
			reason = WaitWakeWorkerQuestion
		}
		next.Completed = nil
		covered := map[string]int64{}
		for _, c := range allCompleted {
			covered[c.WorkerID] = c.Seq
		}
		for _, f := range failed {
			covered[f.WorkerID] = f.Seq
		}
		return WaitReconcileResult{
			NextWait:         next,
			Wake:             true,
			Reason:           reason,
			Completed:        allCompleted,
			Failed:           failed,
			Questions:        questions,
			StillWaiting:     stillWaiting,
			CoveredWorkerSeq: covered,
		}
	}

	// All enrolled workers finished cleanly: wake once with the full batch.
	if len(stillWaiting) == 0 && len(allCompleted) > 0 {
		next.Completed = nil
		covered := map[string]int64{}
		for _, c := range allCompleted {
			covered[c.WorkerID] = c.Seq
		}
		return WaitReconcileResult{
			NextWait:         next,
			Wake:             true,
			Reason:           WaitWakeAllDone,
			Completed:        allCompleted,
			CoveredWorkerSeq: covered,
		}
	}

	// Still waiting on siblings: shrink silently and buffer completed summaries.
	next.Completed = allCompleted
	return WaitReconcileResult{
		NextWait:     next,
		Wake:         false,
		Reason:       WaitWakeNone,
		StillWaiting: stillWaiting,
	}
}

func completedRecordFromSnapshot(s WorkerSnapshot) CompletedWorkerRecord {
	return CompletedWorkerRecord{
		WorkerID:           s.ID,
		Title:              s.Title,
		Project:            s.Project,
		Seq:                s.Seq,
		State:              string(s.State),
		Summary:            CompactSummary(s.LastSummary, 200),
		Error:              CompactSummary(s.LastError, 200),
		OriginChannelID:    s.OriginChannelID,
		OriginThreadRootID: s.OriginThreadRootID,
		OriginMessageID:    s.OriginMessageID,
	}
}

func CompactSummary(raw string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	if maxRunes <= 0 {
		return collapsed
	}
	r := []rune(collapsed)
	if len(r) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}

type InboxItem struct {
	ID          int64           `json:"id"`
	TargetKind  InboxTargetKind `json:"targetKind"`
	TargetID    string          `json:"targetId"`
	Kind        InboxKind       `json:"kind"`
	Status      InboxStatus     `json:"status"`
	PayloadJSON string          `json:"payloadJson"`
	StartsTurn  bool            `json:"startsTurn"`
	CreatedAt   int64           `json:"createdAt"`
}

type WorkerDonePayload struct {
	WorkerID           string `json:"workerId"`
	Title              string `json:"title"`
	Project            string `json:"project,omitempty"`
	Seq                int64  `json:"seq"`
	State              string `json:"state"`
	Summary            string `json:"summary,omitempty"`
	Error              string `json:"error,omitempty"`
	OriginChannelID    int64  `json:"originChannelId,omitempty"`
	OriginThreadRootID int64  `json:"originThreadRootId,omitempty"`
	OriginMessageID    int64  `json:"originMessageId,omitempty"`
}

type WaitOverPayload struct {
	Reason           WaitWakeReason          `json:"reason"`
	Completed        []CompletedWorkerRecord `json:"completed,omitempty"`
	Failed           []CompletedWorkerRecord `json:"failed,omitempty"`
	Questions        []WorkerSnapshot        `json:"questions,omitempty"`
	StillWaiting     []string                `json:"stillWaiting,omitempty"`
	CoveredWorkerSeq map[string]int64        `json:"coveredWorkerSeq,omitempty"`
}

type SystemNotePayload struct {
	Note      string `json:"note"`
	InputsRev int64  `json:"inputsRev,omitempty"`
}

type WorkerMessagePayload struct {
	Message string   `json:"message"`
	Files   []string `json:"files,omitempty"`
	Sender  string   `json:"sender"`
}

type WorkerAnswerPayload struct {
	QuestionID string `json:"questionId"`
	Answer     string `json:"answer"`
	Sender     string `json:"sender"`
}

// Covers reports whether a wait_over inbox item already covers a worker_done item,
// preventing duplicate completion notices in the same delivery batch.
func Covers(waitOver, candidate InboxItem) bool {
	if waitOver.Kind != InboxKindWaitOver || candidate.Kind != InboxKindWorkerDone {
		return false
	}
	var wp WaitOverPayload
	if json.Unmarshal([]byte(waitOver.PayloadJSON), &wp) != nil {
		return false
	}
	var dp WorkerDonePayload
	if json.Unmarshal([]byte(candidate.PayloadJSON), &dp) != nil {
		return false
	}
	if dp.WorkerID == "" {
		return false
	}
	if coveredSeq, ok := wp.CoveredWorkerSeq[dp.WorkerID]; ok && coveredSeq >= dp.Seq {
		return true
	}
	for _, c := range wp.Completed {
		if c.WorkerID == dp.WorkerID && c.Seq >= dp.Seq {
			return true
		}
	}
	for _, f := range wp.Failed {
		if f.WorkerID == dp.WorkerID && f.Seq >= dp.Seq {
			return true
		}
	}
	return false
}

type StepAction string

const (
	StepIdle      StepAction = "idle"
	StepStartTurn StepAction = "start_turn"
)

type StepDecision struct {
	Action   StepAction
	Deliver  []InboxItem
	Withdraw []InboxItem
}

// DecideNextStep is the pure turn-scheduling function over pending waiting inbox items.
func DecideNextStep(running bool, waiting []InboxItem) StepDecision {
	if running || len(waiting) == 0 {
		return StepDecision{Action: StepIdle}
	}
	hasStarter := false
	for _, item := range waiting {
		if item.Status == InboxStatusWaiting && item.StartsTurn {
			hasStarter = true
			break
		}
	}
	if !hasStarter {
		return StepDecision{Action: StepIdle}
	}

	var waitOvers []InboxItem
	for _, item := range waiting {
		if item.Status == InboxStatusWaiting && item.Kind == InboxKindWaitOver {
			waitOvers = append(waitOvers, item)
		}
	}

	var deliver []InboxItem
	var withdraw []InboxItem
	seenIRVC := false
	for _, item := range waiting {
		if item.Status != InboxStatusWaiting {
			continue
		}
		if item.Kind == InboxKindIRVCMessage {
			// Deliver at most one IRVC user message per Space turn so each user
			// request gets its own deterministic turn, pickup reaction, and reply thread.
			if seenIRVC {
				continue
			}
			seenIRVC = true
		}
		covered := false
		if item.Kind == InboxKindWorkerDone {
			for _, wo := range waitOvers {
				if Covers(wo, item) {
					covered = true
					break
				}
			}
		}
		if covered {
			withdraw = append(withdraw, item)
		} else {
			deliver = append(deliver, item)
		}
	}
	if len(deliver) == 0 {
		return StepDecision{Action: StepIdle, Withdraw: withdraw}
	}
	return StepDecision{
		Action:   StepStartTurn,
		Deliver:  deliver,
		Withdraw: withdraw,
	}
}

type FallbackAction string

const (
	FallbackNone     FallbackAction = "none"
	FallbackPostText FallbackAction = "post_text"
	FallbackError    FallbackAction = "error"
)

type FallbackInput struct {
	HasUserEvent        bool
	HasRepliedOrReacted bool
	DispatchedWork      bool
	DidHousekeeping     bool
	ActiveWorkers       int
	AssistantText       string
	StopReason          string
	DeniedTool          string
}

// ShouldFallbackReply decides whether the Space Coordinator's completed turn should
// post a fallback IRVC message, post an error notice, or stay quiet.
func ShouldFallbackReply(in FallbackInput) FallbackAction {
	if in.HasRepliedOrReacted {
		return FallbackNone
	}
	text := strings.TrimSpace(in.AssistantText)
	if !in.HasUserEvent {
		// Autonomous wake turn: stay quiet when dispatching/answering workers or doing pure housekeeping.
		if in.DispatchedWork {
			return FallbackNone
		}
		if in.DeniedTool != "" && in.ActiveWorkers == 0 {
			return FallbackError
		}
		if in.DidHousekeeping {
			return FallbackNone
		}
		if text != "" && in.ActiveWorkers == 0 && in.StopReason != "cancelled" {
			return FallbackPostText
		}
		return FallbackNone
	}

	// User-triggered turn.
	if in.DispatchedWork {
		// If the coordinator dispatched workers and chose to stay quiet (only 👍 reaction),
		// do not treat that as an error; if it emitted brief acknowledgement text, post it.
		if text != "" && in.StopReason != "cancelled" {
			return FallbackPostText
		}
		if in.DeniedTool != "" {
			return FallbackError
		}
		return FallbackNone
	}
	if text == "" || in.StopReason == "cancelled" {
		return FallbackError
	}
	return FallbackPostText
}
