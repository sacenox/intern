package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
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
	didHousekeeping    bool
	workThreadStarted  bool
	deniedTool         string
	posted             map[string]IrvcMessage
}

func (t *spaceTurn) markReplied(startedWork bool, threadRootID int64) {
	t.mu.Lock()
	t.replied = true
	if startedWork {
		t.workThreadStarted = true
		if threadRootID > 0 {
			t.originThreadRootID = threadRootID
		}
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

func (t *spaceTurn) markHousekeeping() {
	t.mu.Lock()
	t.didHousekeeping = true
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

func (t *spaceTurn) hasHousekeeping() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.didHousekeeping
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

func (t *spaceTurn) originSnapshot() (channelID, threadRootID, messageID int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.originChannelID, t.originThreadRootID, t.originMessageID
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
	cancel          context.CancelFunc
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
	cancel := wt.cancel
	wt.mu.Unlock()
	if cancel != nil {
		cancel()
	}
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
	startMu    sync.Mutex

	mu                sync.Mutex
	closed            bool
	spaceProcs        map[string]*acpAgentProc
	workerProcs       map[string]*acpAgentProc
	evictingSpaces    map[string]chan struct{}
	evictingWorkers   map[string]chan struct{}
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
		evictingSpaces:    map[string]chan struct{}{},
		evictingWorkers:   map[string]chan struct{}{},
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
	// Mark closed first so no new actors or ACP subprocesses can be registered during shutdown.
	rt.mu.Lock()
	rt.closed = true
	var cancels []context.CancelFunc
	for _, wt := range rt.activeWorkerTurns {
		if wt.cancel != nil {
			cancels = append(cancels, wt.cancel)
		}
	}
	var activeProcs []*acpAgentProc
	for _, p := range rt.spaceProcs {
		activeProcs = append(activeProcs, p)
	}
	for _, p := range rt.workerProcs {
		activeProcs = append(activeProcs, p)
	}
	rt.mu.Unlock()

	for _, cancel := range cancels {
		cancel()
	}
	for _, p := range activeProcs {
		p.CancelActive()
	}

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
	var procs []*acpAgentProc
	for _, p := range rt.spaceProcs {
		procs = append(procs, p)
	}
	for _, p := range rt.workerProcs {
		procs = append(procs, p)
	}
	rt.spaceProcs = map[string]*acpAgentProc{}
	rt.workerProcs = map[string]*acpAgentProc{}
	rt.mu.Unlock()

	// Shut down all ACP subprocesses in parallel so shutdown latency does not multiply by proc count.
	var closeWG sync.WaitGroup
	for _, p := range procs {
		proc := p
		closeWG.Go(func() {
			rt.daemon.revokeMCPToken(proc.mcpToken)
			proc.Close()
		})
	}
	closeWG.Wait()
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
	rt.daemon.notifyUI("space")
	return sp, nil
}

func (rt *Runtime) refreshSpaceFiles(sp *SpaceRecord) error {
	var repos []string
	if rt.daemon.cfg.workersEnabled() {
		repos = DiscoverRepos(rt.daemon.cfg.ReposDir)
	}
	var skills []SkillSummary
	if rt.daemon.skills != nil {
		skills = rt.daemon.skills.List()
	}
	info := SpaceInfo{
		SpaceID:     sp.SpaceID,
		ChannelID:   sp.ChannelID,
		ChannelName: sp.ChannelName,
		IsDM:        sp.IsDM,
		Scope:       sp.Scope,
		InputsRev:   sp.InputsRev,
	}
	changed, _, err := rt.spaces.EnsureSpaceDirWithOptions(info, repos, skills, SpaceRenderOptions{
		WorkersEnabled: rt.daemon.cfg.workersEnabled(),
		PersonaText:    rt.daemon.cfg.PersonaText,
	})
	if err != nil {
		return err
	}
	if changed {
		rev, err := rt.store.BumpSpaceInputsRev(sp.SpaceID)
		if err == nil {
			sp.InputsRev = rev
			if sp.SessionID != "" {
				_, _ = rt.store.EnqueueInbox(TargetSpace, sp.SpaceID, InboxKindSystemNote, SystemNotePayload{
					Note:      fmt.Sprintf("AGENTS.md updated to revision %d (config, repositories, or skills changed). Re-read AGENTS.md if needed.", rev),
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
		rt.daemon.notifyUI("inbox")
		rt.notifySpace(sp.SpaceID)
	}
	return nil
}

func (rt *Runtime) notifySpace(spaceID string) {
	if rt.runCtx == nil || rt.runCtx.Err() != nil {
		return
	}
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return
	}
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
	if rt.closed {
		rt.mu.Unlock()
		return
	}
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

func (rt *Runtime) spaceProcFor(ctx context.Context, spaceID string) (*acpAgentProc, error) {
	for {
		rt.mu.Lock()
		if rt.closed {
			rt.mu.Unlock()
			return nil, errors.New("runtime is shutting down")
		}
		if waitCh, evicting := rt.evictingSpaces[spaceID]; evicting {
			rt.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if p, ok := rt.spaceProcs[spaceID]; ok {
			rt.mu.Unlock()
			return p, nil
		}
		spaceDir := rt.spaces.SpaceDir(spaceID)
		tok := rt.daemon.issueMCPToken(MCPRoleCoordinator, spaceID, "")
		p := newACPAgentProc(
			MCPRoleCoordinator,
			"space:"+spaceID,
			spaceID,
			"",
			spaceDir,
			spaceDir,
			rt.configPath,
			rt.exePath,
			tok,
			rt.daemon.cfg,
			rt.daemon.logger,
		)
		rt.spaceProcs[spaceID] = p
		rt.mu.Unlock()
		return p, nil
	}
}

func (rt *Runtime) workerProcFor(ctx context.Context, w WorkerRecord) (*acpAgentProc, error) {
	for {
		rt.mu.Lock()
		if rt.closed {
			rt.mu.Unlock()
			return nil, errors.New("runtime is shutting down")
		}
		if waitCh, evicting := rt.evictingWorkers[w.ID]; evicting {
			rt.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		if p, ok := rt.workerProcs[w.ID]; ok {
			rt.mu.Unlock()
			return p, nil
		}
		spaceDir := rt.spaces.SpaceDir(w.SpaceID)
		tok := rt.daemon.issueMCPToken(MCPRoleWorker, w.SpaceID, w.ID)
		p := newACPAgentProc(
			MCPRoleWorker,
			"worker:"+w.ID,
			w.SpaceID,
			w.ID,
			w.WorktreePath,
			spaceDir,
			rt.configPath,
			rt.exePath,
			tok,
			rt.daemon.cfg,
			rt.daemon.logger,
		)
		rt.workerProcs[w.ID] = p
		rt.mu.Unlock()
		return p, nil
	}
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
			if rt.spaceWake[spaceID] && !rt.closed {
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

func (rt *Runtime) activeWorkerCount(spaceID string) int {
	activeWorkers, _ := rt.store.CountActiveWorkers(spaceID)
	if ws, werr := rt.store.GetWaitState(spaceID); werr == nil && len(ws.WaitingWorkers) > activeWorkers {
		activeWorkers = len(ws.WaitingWorkers)
	}
	return activeWorkers
}

func (rt *Runtime) executeSpaceTurn(ctx context.Context, spaceID string, batch []InboxItem) {
	var inboxIDs []int64
	for _, item := range batch {
		inboxIDs = append(inboxIDs, item.ID)
	}
	sp, err := rt.store.GetSpace(spaceID)
	if err != nil {
		rt.daemon.logger.Printf("space %s load error: %v (requeuing inbox)", spaceID, err)
		_ = rt.store.RequeueInbox(inboxIDs)
		return
	}
	if err := rt.refreshSpaceFiles(&sp); err != nil {
		rt.daemon.logger.Printf("space %s refresh files warning: %v", spaceID, err)
	}

	var irvcEvents []QueueEvent
	var waitOvers []WaitOverPayload
	var workerDones []WorkerDonePayload
	var systemNotes []SystemNotePayload

	for _, item := range batch {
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
	rt.daemon.notifyUI("space_turn_start")
	defer func() {
		rt.mu.Lock()
		delete(rt.activeSpaceByID, sp.SpaceID)
		delete(rt.activeSpaceByTurn, turn.turnID)
		rt.mu.Unlock()
		rt.daemon.notifyUI("space_turn_end")
	}()

	proc, err := rt.spaceProcFor(ctx, sp.SpaceID)
	if err != nil {
		if ctx.Err() == nil {
			_ = rt.store.RequeueInbox(inboxIDs)
		}
		return
	}
	sessionID, fresh, needsPlainInstructions, err := proc.AcquireSession(ctx, sp.SessionID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		rt.daemon.logger.Printf("space %s session error: %v", sp.SpaceID, err)
		_ = rt.store.MarkInboxHeard(inboxIDs)
		if len(irvcEvents) > 0 || (rt.activeWorkerCount(sp.SpaceID) == 0 && !turn.hasResponded() && turn.originMessageID > 0) {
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

	promptText, pendingSeen := rt.buildCoordinatorPrompt(sp, turn.turnID, irvcEvents, waitOvers, workerDones, systemNotes, fresh, needsPlainInstructions)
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
			rt.mu.Lock()
			if rt.spaceProcs[sp.SpaceID] == proc {
				delete(rt.spaceProcs, sp.SpaceID)
			}
			rt.mu.Unlock()
			rt.daemon.revokeMCPToken(proc.mcpToken)
			_ = rt.store.ClearSpaceSessionIfMatch(sp.SpaceID, sessionID)
		}
		_ = rt.store.MarkInboxHeard(inboxIDs)
		if len(irvcEvents) > 0 || (rt.activeWorkerCount(sp.SpaceID) == 0 && !turn.hasResponded() && turn.originMessageID > 0) {
			if nerr := rt.daemon.postSpaceFailureNotice(turn, err); nerr != nil {
				rt.daemon.logger.Printf("failure notice not posted (%s): %v", sp.SpaceID, nerr)
			}
		}
		return
	}

	activeWorkers := rt.activeWorkerCount(sp.SpaceID)
	action := ShouldFallbackReply(FallbackInput{
		HasUserEvent:        len(irvcEvents) > 0,
		HasRepliedOrReacted: turn.hasResponded(),
		DispatchedWork:      turn.didDispatchWork(),
		DidHousekeeping:     turn.hasHousekeeping(),
		ActiveWorkers:       activeWorkers,
		AssistantText:       assistantText,
		StopReason:          stopReason,
		DeniedTool:          deniedTool,
	})

	markSeen := true
	switch action {
	case FallbackPostText:
		if err := rt.postCoordinatorFallback(ctx, proc, turn, assistantText); err != nil && ctx.Err() == nil {
			markSeen = false
			rt.daemon.logger.Printf("space %s fallback reply failed: %v", sp.SpaceID, err)
			_ = rt.daemon.postSpaceFailureNotice(turn, err)
		}
	case FallbackError:
		markSeen = false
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

	if markSeen {
		for _, seen := range pendingSeen {
			if merr := rt.store.MarkSeen(seen.ChannelID, seen.MessageID, seen.CreatedAt); merr != nil {
				rt.daemon.logger.Printf("space %s mark seen error: %v", sp.SpaceID, merr)
			}
		}
	}
	_ = rt.store.MarkInboxHeard(inboxIDs)
	_ = rt.store.SetSpaceSession(sp.SpaceID, sessionID, time.Now().Unix())
}

func (rt *Runtime) postCoordinatorFallback(ctx context.Context, proc *acpAgentProc, turn *spaceTurn, text string) error {
	blocked := rt.daemon.checkContent(turn.space.ChannelID, text)
	if blocked != nil {
		_, threadRootID, _ := turn.originSnapshot()
		rt.daemon.recordGuardrailBlock(turn.space.SpaceID, threadRootID, blocked.Error())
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

type seenCursorUpdate struct {
	ChannelID int64
	MessageID int64
	CreatedAt int64
}

func (rt *Runtime) buildCoordinatorPrompt(
	sp SpaceRecord,
	turnID string,
	irvcEvents []QueueEvent,
	waitOvers []WaitOverPayload,
	workerDones []WorkerDonePayload,
	systemNotes []SystemNotePayload,
	isFresh, includeInstructions bool,
) (string, []seenCursorUpdate) {
	var b strings.Builder
	var pendingSeen []seenCursorUpdate
	if includeInstructions {
		inst := coordinatorInstructionsWithOptions(rt.daemon.cfg.workersEnabled(), rt.daemon.cfg.PersonaText, rt.daemon.cfg.replyMode())
		b.WriteString("INSTRUCTIONS\n" + inst + "\nEND INSTRUCTIONS\n\n")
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
			Peek:                true,
		}
		if isFresh {
			opts.HasExplicitSince = true
			opts.SinceID = 0
			if rt.daemon.cfg.ContextInitialLimit > 0 {
				opts.Limit = rt.daemon.cfg.ContextInitialLimit
			} else {
				opts.Limit = freshSessionRecentLimit
			}
		}
		seen := seenCursorUpdate{
			ChannelID: ev.ChannelID,
			MessageID: ev.MessageID,
			CreatedAt: ev.CreatedAt,
		}
		res, err := rt.daemon.catchUpChannel(opts)
		if err == nil {
			if res.LatestID > seen.MessageID {
				seen.MessageID = res.LatestID
			}
			if res.LatestAt > seen.CreatedAt {
				seen.CreatedAt = res.LatestAt
			}
			if shouldEmitWatchContext(ev, res) {
				if block := formatContextBlock(res); block != "" {
					b.WriteString(block)
				}
			}
		} else if rt.daemon.logger != nil {
			rt.daemon.logger.Printf("space %s catchup channel %d warning: %v", sp.SpaceID, ev.ChannelID, err)
		}
		pendingSeen = append(pendingSeen, seen)
		b.WriteByte('\n')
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
	return strings.TrimSpace(b.String()) + "\n", pendingSeen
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
			if rt.workerWake[workerID] && !rt.closed {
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
	var inboxIDs []int64
	for _, it := range batch {
		inboxIDs = append(inboxIDs, it.ID)
	}
	w, err := rt.store.GetWorker(workerID)
	if err != nil {
		rt.daemon.logger.Printf("worker %s load error: %v (requeuing inbox)", workerID, err)
		_ = rt.store.RequeueInbox(inboxIDs)
		return
	}
	if w.State == WorkerStateArchived {
		_ = rt.store.MarkInboxHeard(inboxIDs)
		return
	}
	_ = rt.store.SetWorkerState(w.ID, WorkerStateRunning)
	rt.daemon.notifyUI("worker_running")

	sp, err := rt.store.GetSpace(w.SpaceID)
	if err != nil {
		rt.daemon.logger.Printf("worker %s missing space %s: %v (requeuing inbox)", w.ID, w.SpaceID, err)
		_ = rt.store.RequeueInbox(inboxIDs)
		return
	}

	// Register cancellable workerTurn BEFORE AcquireSession so StopWorker cancels session setup immediately.
	turnCtx, turnCancel := context.WithCancel(ctx)
	defer turnCancel()
	wturn := &workerTurn{worker: w, cancel: turnCancel}
	rt.mu.Lock()
	rt.activeWorkerTurns[w.ID] = wturn
	rt.mu.Unlock()
	defer func() {
		rt.mu.Lock()
		delete(rt.activeWorkerTurns, w.ID)
		rt.mu.Unlock()
	}()

	proc, err := rt.workerProcFor(turnCtx, w)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if wturn.isStopped() {
			woke, spaceID, cerr := rt.store.CompleteWorkerTurn(w.ID, inboxIDs, WorkerStateStopped, "", "Stopped by Space coordinator.", "", nil)
			if cerr == nil && woke {
				rt.notifySpace(spaceID)
			}
			return
		}
		_ = rt.store.RequeueInbox(inboxIDs)
		return
	}

	sessionID, fresh, needsPlainInstructions, err := proc.AcquireSession(turnCtx, w.SessionID)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		if wturn.isStopped() {
			woke, spaceID, cerr := rt.store.CompleteWorkerTurn(w.ID, inboxIDs, WorkerStateStopped, "", "Stopped by Space coordinator.", "", nil)
			if cerr == nil && woke {
				rt.notifySpace(spaceID)
			}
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

	promptText := rt.buildWorkerPrompt(sp, w, batch, fresh, needsPlainInstructions)
	_, assistantText, deniedTool, err := proc.Prompt(turnCtx, promptText)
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
			rt.daemon.revokeMCPToken(proc.mcpToken)
			_ = rt.store.ClearWorkerSessionIfMatch(w.ID, sessionID)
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

	if sessionID != "" {
		_ = rt.store.SetWorkerSession(w.ID, sessionID, time.Now().Unix())
	}
	woke, spaceID, cerr := rt.store.CompleteWorkerTurn(w.ID, inboxIDs, nextState, assistantText, summary, errMsg, pq)
	if cerr != nil {
		rt.daemon.logger.Printf("worker %s complete error: %v", w.ID, cerr)
		return
	}
	rt.daemon.notifyUI("worker_complete")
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
		if rt.daemon.skills != nil {
			if skillsBlock := RenderSkillsIndex(rt.daemon.skills.List()); skillsBlock != "" {
				b.WriteString(skillsBlock)
				b.WriteByte('\n')
			}
		}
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

	rt.startMu.Lock()
	defer rt.startMu.Unlock()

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

	rollbackHabitat := func() {
		_ = rt.habitats.CleanupHabitat(project, habitatPath)
		if project != "" && branch != "" {
			rt.habitats.DeleteBranch(project, branch)
		}
	}

	copied, err := rt.habitats.CopySpaceFilesToWorker(spaceID, habitatPath, files)
	if err != nil {
		rollbackHabitat()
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
		rec.OriginChannelID, rec.OriginThreadRootID, rec.OriginMessageID = turn.originSnapshot()
	}

	created, _, err := rt.store.CreateWorkerAndEnroll(rec, prompt, copied, rt.daemon.cfg.MaxConcurrentWorkers)
	if err != nil {
		rollbackHabitat()
		return WorkerRecord{}, err
	}
	if turn != nil {
		turn.markDispatchedWork()
	}
	rt.daemon.notifyUI("worker_start")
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
	if w.State == WorkerStateWaitingAnswer {
		qid := ""
		if w.PendingQuestion != nil {
			qid = w.PendingQuestion.ID
		}
		return WorkerRecord{}, fmt.Errorf("worker %s is waiting for an answer to question %q; call worker_answer instead of worker_send", workerID, qid)
	}
	copied, err := rt.habitats.CopySpaceFilesToWorker(spaceID, w.WorktreePath, files)
	if err != nil {
		return WorkerRecord{}, err
	}
	updated, _, err := rt.store.EnqueueWorkerSendAndEnroll(workerID, message, copied, rt.daemon.cfg.MaxConcurrentWorkers)
	if err != nil {
		return WorkerRecord{}, err
	}
	if turn != nil {
		turn.markDispatchedWork()
	}
	rt.daemon.notifyUI("worker_send")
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
	rt.daemon.notifyUI("worker_answer")
	rt.notifyWorker(workerID)
	return updated, nil
}

func (rt *Runtime) StopWorker(spaceID string, workerID string) (WorkerRecord, error) {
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
		if proc != nil {
			proc.CancelActive()
		}
		rt.daemon.notifyUI("worker_stop")
		return rt.store.GetWorker(workerID)
	}

	// No active in-memory turn: atomically mark stopped, increment seq, clear pending question,
	// withdraw waiting inbox items, and reconcile automatic_wait so enrolled siblings never wedge.
	updated, wokeSpace, err := rt.store.StopIdleOrWaitingWorker(workerID)
	if err != nil {
		return WorkerRecord{}, err
	}
	rt.daemon.notifyUI("worker_stop")
	if wokeSpace {
		rt.notifySpace(spaceID)
	}
	return updated, nil
}

func (rt *Runtime) ArchiveWorker(spaceID string, turn *spaceTurn, workerID string) (WorkerRecord, error) {
	w, err := rt.store.GetWorker(workerID)
	if err != nil {
		return WorkerRecord{}, fmt.Errorf("worker %q not found", workerID)
	}
	if w.SpaceID != spaceID {
		return WorkerRecord{}, fmt.Errorf("worker %q does not belong to this Space", workerID)
	}
	archived, wokeSpace, err := rt.store.ArchiveWorker(workerID)
	if err != nil {
		return WorkerRecord{}, err
	}

	var evictCh chan struct{}
	rt.mu.Lock()
	proc := rt.workerProcs[workerID]
	delete(rt.workerProcs, workerID)
	delete(rt.workerRunning, workerID)
	delete(rt.workerWake, workerID)
	evictCh = rt.evictingWorkers[workerID]
	rt.mu.Unlock()
	if proc != nil {
		rt.daemon.revokeMCPToken(proc.mcpToken)
		proc.Close()
	}
	if evictCh != nil {
		<-evictCh
	}

	if err := rt.habitats.CleanupHabitat(archived.Project, archived.WorktreePath); err != nil {
		rt.daemon.logger.Printf("worker %s habitat cleanup warning: %v", workerID, err)
	}
	if turn != nil {
		turn.markHousekeeping()
	}
	rt.daemon.notifyUI("worker_archive")
	if wokeSpace {
		rt.notifySpace(spaceID)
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

	type evictEntry struct {
		id        string
		proc      *acpAgentProc
		sessionID string
		doneCh    chan struct{}
	}
	var idleSpaces []evictEntry
	var idleWorkers []evictEntry

	rt.mu.Lock()
	for id, p := range rt.spaceProcs {
		if !rt.spaceRunning[id] && !p.IsBusy() && p.LastUsed().Before(cutoff) {
			ch := make(chan struct{})
			rt.evictingSpaces[id] = ch
			delete(rt.spaceProcs, id)
			idleSpaces = append(idleSpaces, evictEntry{id: id, proc: p, sessionID: p.SessionID(), doneCh: ch})
		}
	}
	for id, p := range rt.workerProcs {
		if !rt.workerRunning[id] && !p.IsBusy() && p.LastUsed().Before(cutoff) {
			ch := make(chan struct{})
			rt.evictingWorkers[id] = ch
			delete(rt.workerProcs, id)
			idleWorkers = append(idleWorkers, evictEntry{id: id, proc: p, sessionID: p.SessionID(), doneCh: ch})
		}
	}
	rt.mu.Unlock()

	for _, item := range idleSpaces {
		item.proc.CloseIdle(ctx)
		rt.daemon.revokeMCPToken(item.proc.mcpToken)
		_ = rt.store.ClearSpaceSessionIfMatch(item.id, item.sessionID)
		rt.mu.Lock()
		delete(rt.evictingSpaces, item.id)
		close(item.doneCh)
		rt.mu.Unlock()
	}
	for _, item := range idleWorkers {
		item.proc.CloseIdle(ctx)
		rt.daemon.revokeMCPToken(item.proc.mcpToken)
		_ = rt.store.ClearWorkerSessionIfMatch(item.id, item.sessionID)
		rt.mu.Lock()
		delete(rt.evictingWorkers, item.id)
		close(item.doneCh)
		rt.mu.Unlock()
	}
	if len(idleSpaces) > 0 || len(idleWorkers) > 0 {
		rt.daemon.notifyUI("evict")
	}
}

type DaemonProcInfo struct {
	PID       int    `json:"pid"`
	Role      string `json:"role"`
	Target    string `json:"target"`
	SpaceID   string `json:"spaceId"`
	WorkerID  string `json:"workerId,omitempty"`
	StartedAt int64  `json:"startedAt"`
	UptimeSec int64  `json:"uptimeSec"`
	RSSBytes  int64  `json:"rssBytes,omitempty"`
	State     string `json:"state"`
}

func (rt *Runtime) ActiveProcs() []DaemonProcInfo {
	if rt == nil {
		return []DaemonProcInfo{}
	}
	rt.mu.Lock()
	procs := make([]*acpAgentProc, 0, len(rt.spaceProcs)+len(rt.workerProcs))
	for _, p := range rt.spaceProcs {
		procs = append(procs, p)
	}
	for _, p := range rt.workerProcs {
		procs = append(procs, p)
	}
	rt.mu.Unlock()

	var snaps []acpProcSnapshot
	for _, p := range procs {
		if snap, ok := p.ProcSnapshot(); ok {
			snaps = append(snaps, snap)
		}
	}

	now := time.Now()
	ttl := time.Duration(rt.daemon.cfg.SessionIdleTTLSec) * time.Second
	out := make([]DaemonProcInfo, 0, len(snaps))
	for _, s := range snaps {
		target := s.SpaceID
		if s.Role == MCPRoleCoordinator {
			if rt.store != nil {
				if sp, err := rt.store.GetSpace(s.SpaceID); err == nil {
					target = formatSpaceDisplayName(sp)
				}
			}
		} else {
			target = s.WorkerID
			if rt.store != nil {
				if w, err := rt.store.GetWorker(s.WorkerID); err == nil {
					proj := w.Project
					if proj == "" {
						proj = "scratch"
					}
					target = fmt.Sprintf("%s · %s", w.ID, proj)
				}
			}
		}
		state := "running"
		if !s.Busy {
			rem := max(ttl-now.Sub(s.LastUsed), 0)
			mins := int(rem.Round(time.Minute) / time.Minute)
			state = fmt.Sprintf("idle · TTL %dm", mins)
		}
		uptime := int64(max(now.Sub(s.StartedAt), 0) / time.Second)
		out = append(out, DaemonProcInfo{
			PID:       s.PID,
			Role:      string(s.Role),
			Target:    target,
			SpaceID:   s.SpaceID,
			WorkerID:  s.WorkerID,
			StartedAt: s.StartedAt.Unix(),
			UptimeSec: uptime,
			RSSBytes:  readProcRSSBytes(s.PID),
			State:     state,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Role != out[j].Role {
			return out[i].Role < out[j].Role
		}
		return out[i].PID < out[j].PID
	})
	return out
}

func formatSpaceDisplayName(sp SpaceRecord) string {
	name := strings.TrimSpace(sp.ChannelName)
	if name == "" {
		return sp.SpaceID
	}
	if sp.IsDM {
		return "@" + strings.TrimPrefix(name, "@")
	}
	return "#" + strings.TrimPrefix(name, "#")
}

func readProcRSSBytes(pid int) int64 {
	if pid <= 0 {
		return 0
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/statm", pid))
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || pages <= 0 {
		return 0
	}
	return pages * int64(os.Getpagesize())
}

// resolveUploadPath strictly restricts uploads to symlink-free relative files inside <space_dir>/files/.
func (rt *Runtime) resolveUploadPath(spaceID, rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) {
		return "", fmt.Errorf("upload path %q must be a relative path inside this Space's files/ directory", rawPath)
	}
	full, _, err := rt.spaces.ResolveSpaceFile(spaceID, p, false)
	if err != nil {
		return "", fmt.Errorf("upload path %q must be a regular symlink-free file inside Space files/: %w", rawPath, err)
	}
	return full, nil
}
