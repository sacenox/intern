package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type spaceTurn struct {
	mu                 sync.Mutex
	turnID             string
	space              SpaceRecord
	primaryEvent       *QueueEvent
	originChannelID    int64
	originThreadRootID int64
	originMessageID    int64
	replied            bool
	reacted            bool
	dispatchedWork     bool
	workThreadStarted  bool
	deniedTool         string
	posted             map[string]IrvcMessage
}

func (t *spaceTurn) markReplied(startedWork bool) {
	t.mu.Lock()
	t.replied = true
	if startedWork {
		t.workThreadStarted = true
	}
	t.mu.Unlock()
}

func (t *spaceTurn) markReacted() {
	t.mu.Lock()
	t.reacted = true
	t.mu.Unlock()
}

func (t *spaceTurn) markDispatchedWork() {
	t.mu.Lock()
	t.dispatchedWork = true
	t.mu.Unlock()
}

func (t *spaceTurn) markDenied(tool string) {
	t.mu.Lock()
	t.deniedTool = tool
	t.mu.Unlock()
}

func (t *spaceTurn) hasResponded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.replied || t.reacted
}

func (t *spaceTurn) didDispatchWork() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.dispatchedWork
}

func (t *spaceTurn) alreadyPosted(key string) (IrvcMessage, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	msg, ok := t.posted[key]
	return msg, ok
}

func (t *spaceTurn) notePosted(key string, msg IrvcMessage) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.posted == nil {
		t.posted = map[string]IrvcMessage{}
	}
	t.posted[key] = msg
}

func (t *spaceTurn) snapshotAnchor() (ev QueueEvent, hasPrimary bool, workStarted bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.primaryEvent != nil {
		return *t.primaryEvent, true, t.workThreadStarted
	}
	chType := "text"
	if t.space.IsDM {
		chType = "dm"
	}
	return QueueEvent{
		ChannelID:    t.space.ChannelID,
		ChannelType:  chType,
		ChannelName:  t.space.ChannelName,
		Scope:        t.space.Scope,
		MessageID:    t.originMessageID,
		ThreadRootID: t.originThreadRootID,
	}, false, t.workThreadStarted
}

type workerTurn struct {
	mu              sync.Mutex
	worker          WorkerRecord
	pendingQuestion *PendingQuestion
	stopped         bool
}

func (wt *workerTurn) setPendingQuestion(q *PendingQuestion) {
	wt.mu.Lock()
	wt.pendingQuestion = q
	wt.mu.Unlock()
}

func (wt *workerTurn) getPendingQuestion() *PendingQuestion {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	return wt.pendingQuestion
}

func (wt *workerTurn) markStopped() {
	wt.mu.Lock()
	wt.stopped = true
	wt.mu.Unlock()
}

func (wt *workerTurn) isStopped() bool {
	wt.mu.Lock()
	defer wt.mu.Unlock()
	return wt.stopped
}

type Runtime struct {
	daemon     *Daemon
	store      *Store
	spaces     *SpaceManager
	habitats   *HabitatManager
	configPath string
	exePath    string
	runCtx     context.Context
	wg         sync.WaitGroup

	mu                sync.Mutex
	spaceProcs        map[string]*acpAgentProc
	workerProcs       map[string]*acpAgentProc
	spaceRunning      map[string]bool
	spaceWake         map[string]bool
	workerRunning     map[string]bool
	workerWake        map[string]bool
	activeSpaceByID   map[string]*spaceTurn
	activeSpaceByTurn map[string]*spaceTurn
	activeWorkerTurns map[string]*workerTurn
}

func newRuntime(d *Daemon, store *Store, spaces *SpaceManager, habitats *HabitatManager, configPath string) *Runtime {
	return &Runtime{
		daemon:            d,
		store:             store,
		spaces:            spaces,
		habitats:          habitats,
		configPath:        configPath,
		exePath:           resolveSelfExecutable(),
		spaceProcs:        map[string]*acpAgentProc{},
		workerProcs:       map[string]*acpAgentProc{},
		spaceRunning:      map[string]bool{},
		spaceWake:         map[string]bool{},
		workerRunning:     map[string]bool{},
		workerWake:        map[string]bool{},
		activeSpaceByID:   map[string]*spaceTurn{},
		activeSpaceByTurn: map[string]*spaceTurn{},
		activeWorkerTurns: map[string]*workerTurn{},
	}
}

func (rt *Runtime) Start(ctx context.Context) error {
	rt.runCtx = ctx
	spacesToWake, workersToWake, err := rt.store.RecoverOnStartup()
	if err != nil {
		return fmt.Errorf("recover sqlite state: %w", err)
	}
	go rt.evictLoop(ctx)
	for _, wid := range workersToWake {
		rt.notifyWorker(wid)
	}
	for _, sid := range spacesToWake {
		rt.notifySpace(sid)
	}
	return nil
}

func (rt *Runtime) Close() {
	// Cancel all active turns first so ACP processes stop promptly.
	rt.mu.Lock()
	for _, p := range rt.spaceProcs {
		p.CancelActive()
	}
	for _, p := range rt.workerProcs {
		p.CancelActive()
	}
	rt.mu.Unlock()

	done := make(chan struct{})
	go func() {
		rt.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(acpCancelTimeout):
	}

	rt.mu.Lock()
	sProcs := rt.spaceProcs
	wProcs := rt.workerProcs
	rt.spaceProcs = map[string]*acpAgentProc{}
	rt.workerProcs = map[string]*acpAgentProc{}
	rt.mu.Unlock()

	for _, p := range sProcs {
		p.Close()
	}
	for _, p := range wProcs {
		p.Close()
	}
}

func (rt *Runtime) EnsureSpace(ch IrvcChannel) (SpaceRecord, error) {
	isDM := ch.Type == "dm"
	scope := rt.daemon.cfg.channelScope(ch)
	sp, err := rt.store.UpsertSpace(ch.ID, ch.Name, isDM, scope)
	if err != nil {
		return SpaceRecord{}, err
	}
	if err := rt.refreshSpaceFiles(&sp); err != nil {
		return SpaceRecord{}, err
	}
	return sp, nil
}

func (rt *Runtime) refreshSpaceFiles(sp *SpaceRecord) error {
	repos := DiscoverRepos(rt.daemon.cfg.ReposDir)
	info := SpaceInfo{
		SpaceID:     sp.SpaceID,
		ChannelID:   sp.ChannelID,
		ChannelName: sp.ChannelName,
		IsDM:        sp.IsDM,
		Scope:       sp.Scope,
		InputsRev:   sp.InputsRev,
	}
	changed, _, err := rt.spaces.EnsureSpaceDir(info, repos)
	if err != nil {
		return err
	}
	if changed {
		rev, err := rt.store.BumpSpaceInputsRev(sp.SpaceID)
		if err == nil {
			sp.InputsRev = rev
			if sp.SessionID != "" {
				_, _ = rt.store.EnqueueInbox(TargetSpace, sp.SpaceID, InboxKindSystemNote, SystemNotePayload{
					Note:      fmt.Sprintf("AGENTS.md updated to revision %d (config or repositories changed). Re-read AGENTS.md if needed.", rev),
					InputsRev: rev,
				}, false)
			}
		}
	}
	return nil
}

func (rt *Runtime) EnqueueIRVCMessage(ch IrvcChannel, ev QueueEvent) error {
	sp, err := rt.EnsureSpace(ch)
	if err != nil {
		return err
	}
	inboxID, added, err := rt.store.EnqueueIRVCMessage(sp.SpaceID, ev)
	if err != nil {
		return err
	}
	if added {
		rt.daemon.logger.Printf("queued %s inbox=%d space=%s channel=%d(%s) msg=%d by=%s",
			ev.Kind, inboxID, sp.SpaceID, ev.ChannelID, ev.ChannelName, ev.MessageID, ev.Author)
		rt.notifySpace(sp.SpaceID)
	}
	return nil
}

func (rt *Runtime) notifySpace(spaceID string) {
	if rt.runCtx == nil || rt.runCtx.Err() != nil {
		return
	}
	rt.mu.Lock()
	if rt.spaceRunning[spaceID] {
		rt.spaceWake[spaceID] = true
		rt.mu.Unlock()
		return
	}
	rt.spaceRunning[spaceID] = true
	rt.spaceWake[spaceID] = false
	rt.mu.Unlock()

	rt.wg.Go(func() {
		rt.runSpaceActor(rt.runCtx, spaceID)
	})
}

func (rt *Runtime) notifyWorker(workerID string) {
	if rt.runCtx == nil || rt.runCtx.Err() != nil {
		return
	}
	rt.mu.Lock()
	if rt.workerRunning[workerID] {
		rt.workerWake[workerID] = true
		rt.mu.Unlock()
		return
	}
	rt.workerRunning[workerID] = true
	rt.workerWake[workerID] = false
	rt.mu.Unlock()

	rt.wg.Go(func() {
		rt.runWorkerActor(rt.runCtx, workerID)
	})
}

func (rt *Runtime) spaceProcFor(spaceID string) *acpAgentProc {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if p, ok := rt.spaceProcs[spaceID]; ok {
		return p
	}
	spaceDir := rt.spaces.SpaceDir(spaceID)
	p := newACPAgentProc(
		MCPRoleCoordinator,
		"space:"+spaceID,
		spaceID,
		"",
		spaceDir,
		spaceDir,
		rt.configPath,
		rt.exePath,
		rt.daemon.cfg,
		rt.daemon.logger,
	)
	rt.spaceProcs[spaceID] = p
	return p
}

func (rt *Runtime) workerProcFor(w WorkerRecord) *acpAgentProc {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if p, ok := rt.workerProcs[w.ID]; ok {
		return p
	}
	spaceDir := rt.spaces.SpaceDir(w.SpaceID)
	p := newACPAgentProc(
		MCPRoleWorker,
		"worker:"+w.ID,
		w.SpaceID,
		w.ID,
		w.WorktreePath,
		spaceDir,
		rt.configPath,
		rt.exePath,
		rt.daemon.cfg,
		rt.daemon.logger,
	)
	rt.workerProcs[w.ID] = p
	return p
}

func (rt *Runtime) activeSpaceTurn(spaceID, turnID string) (*spaceTurn, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if turnID != "" {
		turn, ok := rt.activeSpaceByTurn[turnID]
		if !ok {
			return nil, fmt.Errorf("turn %q is not active: pass the turn value from the latest EVENT header", turnID)
		}
		if spaceID != "" && turn.space.SpaceID != spaceID {
			return nil, fmt.Errorf("turn %q does not belong to space %s", turnID, spaceID)
		}
		return turn, nil
	}
	if spaceID != "" {
		if turn, ok := rt.activeSpaceByID[spaceID]; ok {
			return turn, nil
		}
		return nil, fmt.Errorf("space %s has no active turn", spaceID)
	}
	return nil, errors.New("turn is required: pass the turn value from the latest EVENT header")
}

func (rt *Runtime) activeWorkerTurn(workerID string) (*workerTurn, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	wt, ok := rt.activeWorkerTurns[workerID]
	if !ok {
		return nil, fmt.Errorf("worker %q has no active turn", workerID)
	}
	return wt, nil
}

func (rt *Runtime) runSpaceActor(ctx context.Context, spaceID string) {
	for {
		if ctx.Err() != nil {
			rt.finishSpaceActor(spaceID)
			return
		}
		batch, err := rt.store.ClaimNextTurn(TargetSpace, spaceID)
		if err != nil {
			rt.daemon.logger.Printf("space %s claim inbox error: %v", spaceID, err)
			rt.finishSpaceActor(spaceID)
			return
		}
		if len(batch) == 0 {
			rt.mu.Lock()
			if rt.spaceWake[spaceID] {
				rt.spaceWake[spaceID] = false
				rt.mu.Unlock()
				continue
			}
			rt.spaceRunning[spaceID] = false
			rt.mu.Unlock()
			return
		}
		rt.executeSpaceTurn(ctx, spaceID, batch)
		if ctx.Err() != nil {
			rt.finishSpaceActor(spaceID)
			return
		}
	}
}

func (rt *Runtime) finishSpaceActor(spaceID string) {
	rt.mu.Lock()
	rt.spaceRunning[spaceID] = false
	rt.spaceWake[spaceID] = false
	rt.mu.Unlock()
}

func (rt *Runtime) executeSpaceTurn(ctx context.Context, spaceID string, batch []InboxItem) {
	sp, err := rt.store.GetSpace(spaceID)
	if err != nil {
		rt.daemon.logger.Printf("space %s load error: %v", spaceID, err)
		return
	}
	if err := rt.refreshSpaceFiles(&sp); err != nil {
		rt.daemon.logger.Printf("space %s refresh files warning: %v", spaceID, err)
	}

	var inboxIDs []int64
	var irvcEvents []QueueEvent
	var waitOvers []WaitOverPayload
	var workerDones []WorkerDonePayload
	var systemNotes []SystemNotePayload

	for _, item := range batch {
		inboxIDs = append(inboxIDs, item.ID)
		switch item.Kind {
		case InboxKindIRVCMessage:
			var ev QueueEvent
			if json.Unmarshal([]byte(item.PayloadJSON), &ev) == nil {
				irvcEvents = append(irvcEvents, ev)
			}
		case InboxKindWaitOver:
			var wp WaitOverPayload
			if json.Unmarshal([]byte(item.PayloadJSON), &wp) == nil {
				waitOvers = append(waitOvers, wp)
			}
		case InboxKindWorkerDone:
			var dp WorkerDonePayload
			if json.Unmarshal([]byte(item.PayloadJSON), &dp) == nil {
				workerDones = append(workerDones, dp)
			}
		case InboxKindSystemNote:
			var np SystemNotePayload
			if json.Unmarshal([]byte(item.PayloadJSON), &np) == nil {
				systemNotes = append(systemNotes, np)
			}
		}
	}

	retry := false
	for _, ev := range irvcEvents {
		_, existed, err := rt.daemon.ensureReaction(ev.MessageID, pickupReaction)
		if err != nil {
			rt.daemon.logger.Printf("pickup react failed (msg=%d): %v", ev.MessageID, err)
		}
		if existed {
			retry = true
		}
	}

	turn := &spaceTurn{
		space:           sp,
		originChannelID: sp.ChannelID,
	}
	if len(irvcEvents) > 0 {
		ev := irvcEvents[len(irvcEvents)-1]
		turn.primaryEvent = &ev
		turn.turnID = fmt.Sprintf("%s:%d", sp.SpaceID, ev.MessageID)
		turn.originMessageID = ev.MessageID
		if ev.ThreadRootID > 0 {
			turn.originThreadRootID = ev.ThreadRootID
		} else if ev.ChannelType != "dm" {
			turn.originThreadRootID = ev.MessageID
		}
	} else {
		turn.turnID = fmt.Sprintf("%s:wake-%d", sp.SpaceID, batch[0].ID)
		turn.originThreadRootID, turn.originMessageID = originFromWakeups(waitOvers, workerDones)
	}

	var stopTyping context.CancelFunc
	if len(irvcEvents) > 0 {
		var typingCtx context.Context
		typingCtx, stopTyping = context.WithCancel(ctx)
		go rt.typingLoop(typingCtx, sp.ChannelID)
		defer stopTyping()
	}

	rt.mu.Lock()
	rt.activeSpaceByID[sp.SpaceID] = turn
	rt.activeSpaceByTurn[turn.turnID] = turn
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		delete(rt.activeSpaceByID, sp.SpaceID)
		delete(rt.activeSpaceByTurn, turn.turnID)
		rt.mu.Unlock()
	}()

	proc := rt.spaceProcFor(sp.SpaceID)
	sessionID, fresh, needsPlainInstructions, err := proc.AcquireSession(ctx, sp.SessionID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		rt.daemon.logger.Printf("space %s session error: %v", sp.SpaceID, err)
		_ = rt.store.MarkInboxHeard(inboxIDs)
		if len(irvcEvents) > 0 {
			if nerr := rt.daemon.postSpaceFailureNotice(turn, err); nerr != nil {
				rt.daemon.logger.Printf("failure notice not posted (%s): %v", sp.SpaceID, nerr)
			}
		}
		return
	}
	// Persist session ID immediately so mid-turn restarts can resume it.
	if err := rt.store.SetSpaceSession(sp.SpaceID, sessionID, time.Now().Unix()); err != nil {
		rt.daemon.logger.Printf("save space session %s failed: %v", sp.SpaceID, err)
	}

	promptText := rt.buildCoordinatorPrompt(sp, turn.turnID, irvcEvents, waitOvers, workerDones, systemNotes, fresh, needsPlainInstructions, retry)
	stopReason, assistantText, deniedTool, err := proc.Prompt(ctx, promptText)
	if ctx.Err() != nil {
		return
	}
	if deniedTool != "" {
		turn.markDenied(deniedTool)
	}
	if err != nil {
		rt.daemon.logger.Printf("space %s turn failed: %v", sp.SpaceID, err)
		if !proc.Alive() {
			// Subprocess crashed unexpectedly mid-turn: drop the dead proc and clear
			// the crashed session ID so the next turn recovers immediately with a fresh session.
			rt.mu.Lock()
			if rt.spaceProcs[sp.SpaceID] == proc {
				delete(rt.spaceProcs, sp.SpaceID)
			}
			rt.mu.Unlock()
			_ = rt.store.SetSpaceSession(sp.SpaceID, "", 0)
		}
		_ = rt.store.MarkInboxHeard(inboxIDs)
		if len(irvcEvents) > 0 || (!turn.hasResponded() && turn.originMessageID > 0) {
			if nerr := rt.daemon.postSpaceFailureNotice(turn, err); nerr != nil {
				rt.daemon.logger.Printf("failure notice not posted (%s): %v", sp.SpaceID, nerr)
			}
		}
		return
	}

	activeWorkers, _ := rt.store.CountActiveWorkers(sp.SpaceID)
	if ws, werr := rt.store.GetWaitState(sp.SpaceID); werr == nil && len(ws.WaitingWorkers) > activeWorkers {
		activeWorkers = len(ws.WaitingWorkers)
	}

	action := ShouldFallbackReply(FallbackInput{
		HasUserEvent:        len(irvcEvents) > 0,
		HasRepliedOrReacted: turn.hasResponded(),
		DispatchedWork:      turn.didDispatchWork(),
		ActiveWorkers:       activeWorkers,
		AssistantText:       assistantText,
		StopReason:          stopReason,
		DeniedTool:          deniedTool,
	})

	switch action {
	case FallbackPostText:
		if err := rt.postCoordinatorFallback(ctx, proc, turn, assistantText); err != nil && ctx.Err() == nil {
			rt.daemon.logger.Printf("space %s fallback reply failed: %v", sp.SpaceID, err)
			_ = rt.daemon.postSpaceFailureNotice(turn, err)
		}
	case FallbackError:
		var stopErr error
		if deniedTool != "" {
			stopErr = fmt.Errorf("the agent asked for permission to use %s, which intern denies; delegate repo/shell work via worker_start or allow it in the agent's configuration", deniedTool)
		} else {
			stopErr = fmt.Errorf("the agent stopped (%s) without a reply", stopReason)
		}
		if nerr := rt.daemon.postSpaceFailureNotice(turn, stopErr); nerr != nil {
			rt.daemon.logger.Printf("failure notice not posted (%s): %v", sp.SpaceID, nerr)
		}
	}

	_ = rt.store.MarkInboxHeard(inboxIDs)
	_ = rt.store.SetSpaceSession(sp.SpaceID, sessionID, time.Now().Unix())
}

func (rt *Runtime) postCoordinatorFallback(ctx context.Context, proc *acpAgentProc, turn *spaceTurn, text string) error {
	blocked := rt.daemon.checkContent(turn.space.ChannelID, text)
	if blocked != nil {
		rt.daemon.logger.Printf("fallback reply blocked (%s): %v; prompting rewrite", turn.space.SpaceID, blocked)
		_, rewritten, _, err := proc.Prompt(ctx, fmt.Sprintf(
			"Your previous reply was not posted because: %v. Rewrite it cleanly and send it with intern_reply(turn=%q).",
			blocked, turn.turnID))
		if err != nil {
			return err
		}
		if turn.hasResponded() {
			return nil
		}
		text = rewritten
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("empty fallback reply after rewrite")
	}
	_, err := rt.daemon.postSpaceTurnReply(turn, text, "", 0, 0)
	return err
}

func originFromWakeups(waitOvers []WaitOverPayload, dones []WorkerDonePayload) (threadRootID, msgID int64) {
	for _, wp := range waitOvers {
		for _, q := range wp.Questions {
			if q.OriginThreadRootID > 0 || q.OriginMessageID > 0 {
				return q.OriginThreadRootID, q.OriginMessageID
			}
		}
		for _, f := range wp.Failed {
			if f.OriginThreadRootID > 0 || f.OriginMessageID > 0 {
				return f.OriginThreadRootID, f.OriginMessageID
			}
		}
		for _, c := range wp.Completed {
			if c.OriginThreadRootID > 0 || c.OriginMessageID > 0 {
				return c.OriginThreadRootID, c.OriginMessageID
			}
		}
	}
	for _, d := range dones {
		if d.OriginThreadRootID > 0 || d.OriginMessageID > 0 {
			return d.OriginThreadRootID, d.OriginMessageID
		}
	}
	return 0, 0
}

func (rt *Runtime) buildCoordinatorPrompt(
	sp SpaceRecord,
	turnID string,
	irvcEvents []QueueEvent,
	waitOvers []WaitOverPayload,
	workerDones []WorkerDonePayload,
	systemNotes []SystemNotePayload,
	isFresh, includeInstructions, retry bool,
) string {
	var b strings.Builder
	if includeInstructions {
		b.WriteString("INSTRUCTIONS\n" + coordinatorInstructions + "\nEND INSTRUCTIONS\n\n")
	}
	for _, note := range systemNotes {
		fmt.Fprintf(&b, "SYSTEM NOTE: %s\n\n", note.Note)
	}
	for _, ev := range irvcEvents {
		b.WriteString(formatSpaceEventHeader(sp.SpaceID, turnID, ev))
		b.WriteByte('\n')
		opts := catchupOpts{
			ChannelID:           ev.ChannelID,
			TriggerThreadRootID: ev.ThreadRootID,
		}
		if isFresh {
			opts.HasExplicitSince = true
			opts.SinceID = 0
			opts.Limit = freshSessionRecentLimit
		}
		res, err := rt.daemon.catchUpChannel(opts)
		if err == nil {
			if ev.MessageID > res.LatestID {
				_ = rt.store.MarkSeen(ev.ChannelID, ev.MessageID, ev.CreatedAt)
			}
			if shouldEmitWatchContext(ev, res) {
				if block := formatContextBlock(res); block != "" {
					b.WriteString(block)
				}
			}
		} else {
			_ = rt.store.MarkSeen(ev.ChannelID, ev.MessageID, ev.CreatedAt)
		}
		b.WriteByte('\n')
	}
	if retry && len(irvcEvents) > 0 {
		b.WriteString("This EVENT is a retry after intern restarted. Finish it without repeating messages you already sent.\n\n")
	}
	for _, wp := range waitOvers {
		fmt.Fprintf(&b, "WORKER UPDATE turn=%s space=%s reason=%s\n", turnID, sp.SpaceID, wp.Reason)
		for _, q := range wp.Questions {
			fmt.Fprintf(&b, "- QUESTION worker=%s title=%q project=%q question_id=%s", q.ID, q.Title, q.Project, q.PendingQuestion.ID)
			if q.OriginThreadRootID > 0 {
				fmt.Fprintf(&b, " origin_thread=%d", q.OriginThreadRootID)
			}
			if q.OriginMessageID > 0 {
				fmt.Fprintf(&b, " origin_msg=%d", q.OriginMessageID)
			}
			fmt.Fprintf(&b, "\n  Question: %s\n", q.PendingQuestion.Question)
			if len(q.PendingQuestion.Choices) > 0 {
				fmt.Fprintf(&b, "  Choices: %s\n", strings.Join(q.PendingQuestion.Choices, ", "))
			}
		}
		for _, f := range wp.Failed {
			fmt.Fprintf(&b, "- FAILED worker=%s title=%q project=%q", f.WorkerID, f.Title, f.Project)
			if f.OriginThreadRootID > 0 {
				fmt.Fprintf(&b, " origin_thread=%d", f.OriginThreadRootID)
			}
			if f.OriginMessageID > 0 {
				fmt.Fprintf(&b, " origin_msg=%d", f.OriginMessageID)
			}
			fmt.Fprintf(&b, " error=%q\n", f.Error)
		}
		for _, c := range wp.Completed {
			fmt.Fprintf(&b, "- COMPLETED worker=%s title=%q project=%q state=%s", c.WorkerID, c.Title, c.Project, c.State)
			if c.OriginThreadRootID > 0 {
				fmt.Fprintf(&b, " origin_thread=%d", c.OriginThreadRootID)
			}
			if c.OriginMessageID > 0 {
				fmt.Fprintf(&b, " origin_msg=%d", c.OriginMessageID)
			}
			fmt.Fprintf(&b, " summary=%q\n", c.Summary)
		}
		if len(wp.StillWaiting) > 0 {
			fmt.Fprintf(&b, "- STILL RUNNING: %s\n", strings.Join(wp.StillWaiting, ", "))
		}
		b.WriteString("Use worker_read(worker) if you need full output, worker_answer to answer questions you can resolve from MEMORY.md/context, or intern_reply to update the user in irvc.\nEND WORKER UPDATE\n\n")
	}
	for _, dp := range workerDones {
		fmt.Fprintf(&b, "WORKER DONE worker=%s title=%q state=%s summary=%q\n", dp.WorkerID, dp.Title, dp.State, dp.Summary)
	}
	return strings.TrimSpace(b.String()) + "\n"
}

func formatSpaceEventHeader(spaceID, turnID string, ev QueueEvent) string {
	scope := ev.Scope
	if scope == "" {
		if ev.ChannelType == "dm" {
			scope = "private"
		} else {
			scope = "shared"
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "EVENT %s turn=%s space=%s channel=%d(%q) scope=%s msg=%d",
		ev.Kind, turnID, spaceID, ev.ChannelID, ev.ChannelName, scope, ev.MessageID)
	if ev.ReplyToID > 0 {
		fmt.Fprintf(&b, " reply_to=%d", ev.ReplyToID)
	}
	if ev.ThreadRootID > 0 {
		fmt.Fprintf(&b, " thread=%d", ev.ThreadRootID)
	}
	fmt.Fprintf(&b, " by=%q\n%s", ev.Author, ev.Body)
	return b.String()
}

func (rt *Runtime) typingLoop(ctx context.Context, channelID int64) {
	_ = rt.daemon.sendTyping(channelID)
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = rt.daemon.sendTyping(channelID)
		}
	}
}

// --- Worker Actor ---

func (rt *Runtime) runWorkerActor(ctx context.Context, workerID string) {
	for {
		if ctx.Err() != nil {
			rt.finishWorkerActor(workerID)
			return
		}
		batch, err := rt.store.ClaimNextTurn(TargetWorker, workerID)
		if err != nil {
			rt.daemon.logger.Printf("worker %s claim inbox error: %v", workerID, err)
			rt.finishWorkerActor(workerID)
			return
		}
		if len(batch) == 0 {
			rt.mu.Lock()
			if rt.workerWake[workerID] {
				rt.workerWake[workerID] = false
				rt.mu.Unlock()
				continue
			}
			rt.workerRunning[workerID] = false
			rt.mu.Unlock()
			return
		}
		rt.executeWorkerTurn(ctx, workerID, batch)
		if ctx.Err() != nil {
			rt.finishWorkerActor(workerID)
			return
		}
	}
}

func (rt *Runtime) finishWorkerActor(workerID string) {
	rt.mu.Lock()
	rt.workerRunning[workerID] = false
	rt.workerWake[workerID] = false
	rt.mu.Unlock()
}

func (rt *Runtime) executeWorkerTurn(ctx context.Context, workerID string, batch []InboxItem) {
	w, err := rt.store.GetWorker(workerID)
	if err != nil || w.State == WorkerStateArchived {
		var ids []int64
		for _, it := range batch {
			ids = append(ids, it.ID)
		}
		_ = rt.store.MarkInboxHeard(ids)
		return
	}
	_ = rt.store.SetWorkerState(w.ID, WorkerStateRunning)

	sp, err := rt.store.GetSpace(w.SpaceID)
	if err != nil {
		rt.daemon.logger.Printf("worker %s missing space %s: %v", w.ID, w.SpaceID, err)
		return
	}

	var inboxIDs []int64
	for _, it := range batch {
		inboxIDs = append(inboxIDs, it.ID)
	}

	proc := rt.workerProcFor(w)
	sessionID, fresh, needsPlainInstructions, err := proc.AcquireSession(ctx, w.SessionID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		rt.daemon.logger.Printf("worker %s session error: %v", w.ID, err)
		woke, spaceID, cerr := rt.store.CompleteWorkerTurn(w.ID, inboxIDs, WorkerStateFailed, "", err.Error(), err.Error(), nil)
		if cerr == nil && woke {
			rt.notifySpace(spaceID)
		}
		return
	}
	_ = rt.store.SetWorkerSession(w.ID, sessionID, time.Now().Unix())

	wturn := &workerTurn{worker: w}
	rt.mu.Lock()
	rt.activeWorkerTurns[w.ID] = wturn
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		delete(rt.activeWorkerTurns, w.ID)
		rt.mu.Unlock()
	}()

	promptText := rt.buildWorkerPrompt(sp, w, batch, fresh, needsPlainInstructions)
	_, assistantText, deniedTool, err := proc.Prompt(ctx, promptText)
	if ctx.Err() != nil {
		return
	}

	var nextState WorkerState
	var summary, errMsg string
	var pq *PendingQuestion

	switch {
	case wturn.isStopped():
		nextState = WorkerStateStopped
		summary = "Stopped by Space coordinator."
	case wturn.getPendingQuestion() != nil:
		pq = wturn.getPendingQuestion()
		nextState = WorkerStateWaitingAnswer
		summary = "Question: " + pq.Question
	case err != nil:
		nextState = WorkerStateFailed
		errMsg = err.Error()
		summary = "Failed: " + err.Error()
		if !proc.Alive() {
			rt.mu.Lock()
			if rt.workerProcs[w.ID] == proc {
				delete(rt.workerProcs, w.ID)
			}
			rt.mu.Unlock()
			sessionID = ""
		}
	case deniedTool != "" && assistantText == "":
		nextState = WorkerStateFailed
		errMsg = fmt.Sprintf("the agent asked for permission to use %s, which intern denies", deniedTool)
		summary = errMsg
	default:
		nextState = WorkerStateIdle
		summary = assistantText
		if summary == "" {
			summary = "Completed."
		}
	}

	_ = rt.store.SetWorkerSession(w.ID, sessionID, time.Now().Unix())
	woke, spaceID, cerr := rt.store.CompleteWorkerTurn(w.ID, inboxIDs, nextState, assistantText, summary, errMsg, pq)
	if cerr != nil {
		rt.daemon.logger.Printf("worker %s complete error: %v", w.ID, cerr)
		return
	}
	if woke {
		rt.notifySpace(spaceID)
	}
}

func (rt *Runtime) buildWorkerPrompt(sp SpaceRecord, w WorkerRecord, batch []InboxItem, isFresh, includeInstructions bool) string {
	var b strings.Builder
	if includeInstructions {
		b.WriteString("INSTRUCTIONS\n" + workerInstructions + "\nEND INSTRUCTIONS\n\n")
	}
	if isFresh {
		files, _ := rt.spaces.ListSpaceFiles(sp.SpaceID)
		brief := RenderSpaceBrief(SpaceInfo{
			SpaceID:     sp.SpaceID,
			ChannelID:   sp.ChannelID,
			ChannelName: sp.ChannelName,
			IsDM:        sp.IsDM,
			Scope:       sp.Scope,
			InputsRev:   sp.InputsRev,
		}, files)
		b.WriteString(brief)
		b.WriteByte('\n')
		if w.Project != "" {
			fmt.Fprintf(&b, "Workspace: isolated git worktree for project %q on branch %q.\n\n", w.Project, w.Branch)
		} else {
			b.WriteString("Workspace: isolated scratch folder.\n\n")
		}
	}

	for _, item := range batch {
		switch item.Kind {
		case InboxKindWorkerMessage:
			var p WorkerMessagePayload
			if json.Unmarshal([]byte(item.PayloadJSON), &p) == nil {
				b.WriteString("From Space coordinator (not directly from the human):\n")
				b.WriteString(p.Message)
				b.WriteByte('\n')
				if len(p.Files) > 0 {
					fmt.Fprintf(&b, "\nCopied Space input files into your workspace: %s\n", strings.Join(p.Files, ", "))
				}
				b.WriteByte('\n')
			}
		case InboxKindWorkerAnswer:
			var p WorkerAnswerPayload
			if json.Unmarshal([]byte(item.PayloadJSON), &p) == nil {
				fmt.Fprintf(&b, "Answer from Space coordinator (not directly from the human) to question %s:\n%s\n\n", p.QuestionID, p.Answer)
			}
		}
	}
	return strings.TrimSpace(b.String()) + "\n"
}

// --- Coordinator Delegation Actions ---

func (rt *Runtime) StartWorker(spaceID string, turn *spaceTurn, title, prompt, project string, files []string) (WorkerRecord, error) {
	title = strings.TrimSpace(title)
	prompt = strings.TrimSpace(prompt)
	project = strings.TrimSpace(project)
	if title == "" {
		return WorkerRecord{}, errors.New("title is required")
	}
	if prompt == "" {
		return WorkerRecord{}, errors.New("prompt is required")
	}
	active, err := rt.store.CountActiveWorkers(spaceID)
	if err != nil {
		return WorkerRecord{}, err
	}
	if active >= rt.daemon.cfg.MaxConcurrentWorkers {
		return WorkerRecord{}, fmt.Errorf("concurrency cap reached: %d/%d active workers in this Space", active, rt.daemon.cfg.MaxConcurrentWorkers)
	}

	workerID := newRandomID("w")
	var habitatPath, branch string
	if project != "" {
		habitatPath, branch, err = rt.habitats.CreateRepoWorktree(workerID, project, title)
		if err != nil {
			return WorkerRecord{}, err
		}
	} else {
		habitatPath, err = rt.habitats.CreateScratchDir(workerID)
		if err != nil {
			return WorkerRecord{}, err
		}
	}

	copied, err := rt.habitats.CopySpaceFilesToWorker(spaceID, habitatPath, files)
	if err != nil {
		_ = rt.habitats.CleanupHabitat(project, habitatPath)
		return WorkerRecord{}, err
	}

	rec := WorkerRecord{
		ID:           workerID,
		SpaceID:      spaceID,
		Title:        title,
		Project:      project,
		WorktreePath: habitatPath,
		Branch:       branch,
		State:        WorkerStateRunning,
	}
	if turn != nil {
		rec.OriginChannelID = turn.originChannelID
		rec.OriginThreadRootID = turn.originThreadRootID
		rec.OriginMessageID = turn.originMessageID
	}

	created, _, err := rt.store.CreateWorkerAndEnroll(rec, prompt, copied)
	if err != nil {
		_ = rt.habitats.CleanupHabitat(project, habitatPath)
		return WorkerRecord{}, err
	}
	if turn != nil {
		turn.markDispatchedWork()
	}
	rt.notifyWorker(created.ID)
	return created, nil
}

func (rt *Runtime) SendWorker(spaceID string, turn *spaceTurn, workerID, message string, files []string) (WorkerRecord, error) {
	message = strings.TrimSpace(message)
	if workerID == "" || message == "" {
		return WorkerRecord{}, errors.New("worker and message are required")
	}
	w, err := rt.store.GetWorker(workerID)
	if err != nil {
		return WorkerRecord{}, fmt.Errorf("worker %q not found", workerID)
	}
	if w.SpaceID != spaceID {
		return WorkerRecord{}, fmt.Errorf("worker %q does not belong to this Space", workerID)
	}
	copied, err := rt.habitats.CopySpaceFilesToWorker(spaceID, w.WorktreePath, files)
	if err != nil {
		return WorkerRecord{}, err
	}
	updated, _, err := rt.store.EnqueueWorkerSendAndEnroll(workerID, message, copied)
	if err != nil {
		return WorkerRecord{}, err
	}
	if turn != nil {
		turn.markDispatchedWork()
	}
	rt.notifyWorker(workerID)
	return updated, nil
}

func (rt *Runtime) AnswerWorker(spaceID string, turn *spaceTurn, workerID, questionID, answer string) (WorkerRecord, error) {
	answer = strings.TrimSpace(answer)
	if workerID == "" || answer == "" {
		return WorkerRecord{}, errors.New("worker and answer are required")
	}
	w, err := rt.store.GetWorker(workerID)
	if err != nil {
		return WorkerRecord{}, fmt.Errorf("worker %q not found", workerID)
	}
	if w.SpaceID != spaceID {
		return WorkerRecord{}, fmt.Errorf("worker %q does not belong to this Space", workerID)
	}
	updated, _, err := rt.store.AnswerWorkerAndEnroll(workerID, questionID, answer)
	if err != nil {
		return WorkerRecord{}, err
	}
	if turn != nil {
		turn.markDispatchedWork()
	}
	rt.notifyWorker(workerID)
	return updated, nil
}

func (rt *Runtime) StopWorker(spaceID string, turn *spaceTurn, workerID string) (WorkerRecord, error) {
	w, err := rt.store.GetWorker(workerID)
	if err != nil {
		return WorkerRecord{}, fmt.Errorf("worker %q not found", workerID)
	}
	if w.SpaceID != spaceID {
		return WorkerRecord{}, fmt.Errorf("worker %q does not belong to this Space", workerID)
	}
	rt.mu.Lock()
	wt := rt.activeWorkerTurns[workerID]
	proc := rt.workerProcs[workerID]
	rt.mu.Unlock()

	if wt != nil {
		wt.markStopped()
	}
	if proc != nil {
		proc.CancelActive()
	}
	if wt == nil && w.State.IsActive() {
		_ = rt.store.SetWorkerState(workerID, WorkerStateStopped)
	}
	if turn != nil {
		turn.markDispatchedWork()
	}
	return rt.store.GetWorker(workerID)
}

func (rt *Runtime) ArchiveWorker(spaceID, workerID string) (WorkerRecord, error) {
	w, err := rt.store.GetWorker(workerID)
	if err != nil {
		return WorkerRecord{}, fmt.Errorf("worker %q not found", workerID)
	}
	if w.SpaceID != spaceID {
		return WorkerRecord{}, fmt.Errorf("worker %q does not belong to this Space", workerID)
	}
	archived, err := rt.store.ArchiveWorker(workerID)
	if err != nil {
		return WorkerRecord{}, err
	}

	rt.mu.Lock()
	proc := rt.workerProcs[workerID]
	delete(rt.workerProcs, workerID)
	rt.mu.Unlock()
	if proc != nil {
		proc.Close()
	}

	if err := rt.habitats.CleanupHabitat(archived.Project, archived.WorktreePath); err != nil {
		rt.daemon.logger.Printf("worker %s habitat cleanup warning: %v", workerID, err)
	}
	return archived, nil
}

// --- Idle Eviction ---

func (rt *Runtime) evictLoop(ctx context.Context) {
	ttl := time.Duration(rt.daemon.cfg.SessionIdleTTLSec) * time.Second
	interval := min(ttl, 5*time.Minute)
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rt.evictIdle(ctx)
		}
	}
}

func (rt *Runtime) evictIdle(ctx context.Context) {
	ttl := time.Duration(rt.daemon.cfg.SessionIdleTTLSec) * time.Second
	cutoff := time.Now().Add(-ttl)

	var idleSpaces []struct {
		id   string
		proc *acpAgentProc
	}
	var idleWorkers []struct {
		id   string
		proc *acpAgentProc
	}

	rt.mu.Lock()
	for id, p := range rt.spaceProcs {
		if !rt.spaceRunning[id] && !p.IsBusy() && p.LastUsed().Before(cutoff) {
			idleSpaces = append(idleSpaces, struct {
				id   string
				proc *acpAgentProc
			}{id, p})
			delete(rt.spaceProcs, id)
		}
	}
	for id, p := range rt.workerProcs {
		if !rt.workerRunning[id] && !p.IsBusy() && p.LastUsed().Before(cutoff) {
			idleWorkers = append(idleWorkers, struct {
				id   string
				proc *acpAgentProc
			}{id, p})
			delete(rt.workerProcs, id)
		}
	}
	rt.mu.Unlock()

	for _, item := range idleSpaces {
		item.proc.CloseIdle(ctx)
		_ = rt.store.SetSpaceSession(item.id, "", 0)
	}
	for _, item := range idleWorkers {
		item.proc.CloseIdle(ctx)
		_ = rt.store.SetWorkerSession(item.id, "", 0)
	}
}

// resolveUploadPath resolves a relative or absolute upload path safely for a Space.
func (rt *Runtime) resolveUploadPath(spaceID, rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(p) {
		return p, nil
	}
	// Try <space_dir>/files/<p> first (symlink-safe).
	if full, _, err := rt.spaces.ResolveSpaceFile(spaceID, p, false); err == nil {
		return full, nil
	}
	// Try <space_dir>/<p> (e.g. if relative to coordinator cwd).
	candidate := filepath.Clean(filepath.Join(rt.spaces.SpaceDir(spaceID), p))
	if isPathWithinDir(candidate, rt.spaces.SpaceDir(spaceID)) {
		if st, err := os.Lstat(candidate); err == nil && st.Mode().IsRegular() {
			return candidate, nil
		}
	}
	// Fallback to <repos_dir>/<p> if repos_dir is configured.
	if rt.daemon.cfg.ReposDir != "" {
		repoCand := filepath.Clean(filepath.Join(rt.daemon.cfg.ReposDir, p))
		if isPathWithinDir(repoCand, rt.daemon.cfg.ReposDir) {
			if st, err := os.Stat(repoCand); err == nil && st.Mode().IsRegular() {
				return repoCand, nil
			}
		}
	}
	return "", fmt.Errorf("upload file %q not found", rawPath)
}
