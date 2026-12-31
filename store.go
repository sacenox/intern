package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type QueueEvent struct {
	Seq          int64  `json:"seq,omitempty"`
	Kind         string `json:"kind"`
	ChannelID    int64  `json:"channelId"`
	ChannelType  string `json:"channelType"`
	ChannelName  string `json:"channelName"`
	Scope        string `json:"scope,omitempty"`
	MessageID    int64  `json:"messageId"`
	ReplyToID    int64  `json:"replyToId,omitempty"`
	ThreadRootID int64  `json:"threadRootId,omitempty"`
	Author       string `json:"author"`
	Body         string `json:"body"`
	CreatedAt    int64  `json:"createdAt"`
}

type SpaceRecord struct {
	SpaceID       string
	ChannelID     int64
	ChannelName   string
	IsDM          bool
	Scope         string
	SessionID     string
	InputsRev     int64
	LastSeenID    int64
	LastSeenAt    int64
	ActiveThreads map[int64]int64
	LastUsedAt    int64
	CreatedAt     int64
	UpdatedAt     int64
}

type WorkerRecord struct {
	ID                 string           `json:"id"`
	SpaceID            string           `json:"spaceId"`
	Title              string           `json:"title"`
	Project            string           `json:"project,omitempty"`
	WorktreePath       string           `json:"worktreePath,omitempty"`
	Branch             string           `json:"branch,omitempty"`
	State              WorkerState      `json:"state"`
	SessionID          string           `json:"sessionId,omitempty"`
	OriginChannelID    int64            `json:"originChannelId,omitempty"`
	OriginThreadRootID int64            `json:"originThreadRootId,omitempty"`
	OriginMessageID    int64            `json:"originMessageId,omitempty"`
	Seq                int64            `json:"seq"`
	LastSummary        string           `json:"lastSummary,omitempty"`
	LastError          string           `json:"lastError,omitempty"`
	PendingQuestion    *PendingQuestion `json:"pendingQuestion,omitempty"`
	LastUsedAt         int64            `json:"lastUsedAt,omitempty"`
	CreatedAt          int64            `json:"createdAt"`
	UpdatedAt          int64            `json:"updatedAt"`
	ArchivedAt         int64            `json:"archivedAt,omitempty"`
}

func (w WorkerRecord) Snapshot() WorkerSnapshot {
	return WorkerSnapshot{
		ID:                 w.ID,
		SpaceID:            w.SpaceID,
		Title:              w.Title,
		Project:            w.Project,
		State:              w.State,
		Seq:                w.Seq,
		LastSummary:        w.LastSummary,
		LastError:          w.LastError,
		PendingQuestion:    w.PendingQuestion,
		OriginChannelID:    w.OriginChannelID,
		OriginThreadRootID: w.OriginThreadRootID,
		OriginMessageID:    w.OriginMessageID,
	}
}

type WorkerMessage struct {
	ID        int64  `json:"id"`
	WorkerID  string `json:"workerId"`
	Seq       int64  `json:"seq"`
	Role      string `json:"role"`
	Sender    string `json:"sender"`
	Body      string `json:"body"`
	CreatedAt int64  `json:"createdAt"`
}

type StoreStats struct {
	Spaces        int
	TotalWorkers  int
	ActiveWorkers int
	TotalEvents   int
	UnreadEvents  int
	PendingInbox  int
	Sessions      int
}

type Store struct {
	db   *sql.DB
	path string
}

const schemaSQL = `
CREATE TABLE IF NOT EXISTS spaces (
	space_id TEXT PRIMARY KEY,
	channel_id INTEGER NOT NULL UNIQUE,
	channel_name TEXT NOT NULL,
	is_dm INTEGER NOT NULL,
	scope TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	inputs_rev INTEGER NOT NULL DEFAULT 0,
	last_seen_id INTEGER NOT NULL DEFAULT 0,
	last_seen_at INTEGER NOT NULL DEFAULT 0,
	active_threads_json TEXT NOT NULL DEFAULT '{}',
	last_used_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS workers (
	id TEXT PRIMARY KEY,
	space_id TEXT NOT NULL REFERENCES spaces(space_id),
	title TEXT NOT NULL,
	project TEXT NOT NULL DEFAULT '',
	worktree_path TEXT NOT NULL DEFAULT '',
	branch TEXT NOT NULL DEFAULT '',
	state TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	origin_channel_id INTEGER NOT NULL DEFAULT 0,
	origin_thread_root_id INTEGER NOT NULL DEFAULT 0,
	origin_message_id INTEGER NOT NULL DEFAULT 0,
	seq INTEGER NOT NULL DEFAULT 0,
	last_summary TEXT NOT NULL DEFAULT '',
	last_error TEXT NOT NULL DEFAULT '',
	pending_question_json TEXT NOT NULL DEFAULT '',
	last_used_at INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	archived_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_workers_space_state ON workers(space_id, state);

CREATE TABLE IF NOT EXISTS worker_messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	worker_id TEXT NOT NULL REFERENCES workers(id),
	seq INTEGER NOT NULL,
	role TEXT NOT NULL,
	sender TEXT NOT NULL,
	body TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_worker_messages_worker ON worker_messages(worker_id, id);

CREATE TABLE IF NOT EXISTS inbox (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	target_kind TEXT NOT NULL,
	target_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	status TEXT NOT NULL,
	payload_json TEXT NOT NULL,
	starts_turn INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbox_target_status ON inbox(target_kind, target_id, status, id);

CREATE TABLE IF NOT EXISTS waits (
	space_id TEXT PRIMARY KEY REFERENCES spaces(space_id),
	waiting_workers_json TEXT NOT NULL DEFAULT '[]',
	reported_questions_json TEXT NOT NULL DEFAULT '{}',
	after_seqs_json TEXT NOT NULL DEFAULT '{}',
	completed_workers_json TEXT NOT NULL DEFAULT '[]',
	updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS irvc_seen (
	message_id INTEGER PRIMARY KEY,
	channel_id INTEGER NOT NULL,
	space_id TEXT NOT NULL,
	inbox_id INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS guardrail_blocks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	space_id TEXT NOT NULL,
	thread_root_id INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_guardrail_blocks_space ON guardrail_blocks(space_id, id);
`

func openStore(stateDir string) (*Store, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create state dir %s: %w", stateDir, err)
	}
	dbPath := filepath.Join(stateDir, "intern.db")
	// Pre-create with 0600 permissions if absent.
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("create %s: %w", dbPath, err)
		}
		_ = f.Close()
	}
	dsnParams := url.Values{}
	dsnParams.Add("_pragma", "journal_mode(WAL)")
	dsnParams.Add("_pragma", "synchronous(NORMAL)")
	dsnParams.Add("_pragma", "foreign_keys(1)")
	dsnParams.Add("_pragma", "busy_timeout(5000)")
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: dsnParams.Encode(),
	}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}
	return &Store{db: db, path: dbPath}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func newRandomID(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return prefix + "-" + hex.EncodeToString(b[:])
}

func (s *Store) UpsertSpace(channelID int64, channelName string, isDM bool, scope string) (SpaceRecord, error) {
	spaceID := SpaceIDForChannel(channelID, isDM)
	now := time.Now().Unix()
	isDMInt := 0
	if isDM {
		isDMInt = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO spaces (space_id, channel_id, channel_name, is_dm, scope, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(space_id) DO UPDATE SET
			channel_name = excluded.channel_name,
			scope = excluded.scope,
			updated_at = excluded.updated_at
	`, spaceID, channelID, channelName, isDMInt, scope, now, now)
	if err != nil {
		return SpaceRecord{}, err
	}
	return s.GetSpace(spaceID)
}

func (s *Store) GetSpace(spaceID string) (SpaceRecord, error) {
	row := s.db.QueryRow(`
		SELECT space_id, channel_id, channel_name, is_dm, scope, session_id, inputs_rev,
		       last_seen_id, last_seen_at, active_threads_json, last_used_at, created_at, updated_at
		FROM spaces WHERE space_id = ?
	`, spaceID)
	return scanSpaceRow(row)
}

func (s *Store) GetSpaceByChannel(channelID int64) (SpaceRecord, bool, error) {
	row := s.db.QueryRow(`
		SELECT space_id, channel_id, channel_name, is_dm, scope, session_id, inputs_rev,
		       last_seen_id, last_seen_at, active_threads_json, last_used_at, created_at, updated_at
		FROM spaces WHERE channel_id = ?
	`, channelID)
	rec, err := scanSpaceRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return SpaceRecord{}, false, nil
	}
	if err != nil {
		return SpaceRecord{}, false, err
	}
	return rec, true, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSpaceRow(r rowScanner) (SpaceRecord, error) {
	var rec SpaceRecord
	var isDM int
	var activeJSON string
	err := r.Scan(
		&rec.SpaceID, &rec.ChannelID, &rec.ChannelName, &isDM, &rec.Scope,
		&rec.SessionID, &rec.InputsRev, &rec.LastSeenID, &rec.LastSeenAt,
		&activeJSON, &rec.LastUsedAt, &rec.CreatedAt, &rec.UpdatedAt,
	)
	if err != nil {
		return SpaceRecord{}, err
	}
	rec.IsDM = isDM != 0
	if activeJSON != "" && activeJSON != "{}" {
		_ = json.Unmarshal([]byte(activeJSON), &rec.ActiveThreads)
	}
	return rec, nil
}

func (s *Store) SetSpaceSession(spaceID, sessionID string, lastUsedAt int64) error {
	now := time.Now().Unix()
	if lastUsedAt == 0 && sessionID != "" {
		lastUsedAt = now
	}
	_, err := s.db.Exec(`
		UPDATE spaces SET session_id = ?, last_used_at = ?, updated_at = ?
		WHERE space_id = ?
	`, sessionID, lastUsedAt, now, spaceID)
	return err
}

func (s *Store) ClearSpaceSessionIfMatch(spaceID, expectedSessionID string) error {
	if expectedSessionID == "" {
		return nil
	}
	_, err := s.db.Exec(`
		UPDATE spaces SET session_id = '', last_used_at = 0, updated_at = ?
		WHERE space_id = ? AND session_id = ?
	`, time.Now().Unix(), spaceID, expectedSessionID)
	return err
}

func (s *Store) BumpSpaceInputsRev(spaceID string) (int64, error) {
	now := time.Now().Unix()
	var rev int64
	err := s.db.QueryRow(`
		UPDATE spaces SET inputs_rev = inputs_rev + 1, updated_at = ?
		WHERE space_id = ?
		RETURNING inputs_rev
	`, now, spaceID).Scan(&rev)
	return rev, err
}

// ChannelCursorStore methods backed by the spaces table.

func (s *Store) GetCursor(channelID int64) ChannelCursor {
	rec, ok, err := s.GetSpaceByChannel(channelID)
	if err != nil || !ok {
		return ChannelCursor{}
	}
	return cloneCursor(ChannelCursor{
		LastSeenID:    rec.LastSeenID,
		LastSeenAt:    rec.LastSeenAt,
		ActiveThreads: rec.ActiveThreads,
	})
}

func (s *Store) NoteThreadActivity(channelID, threadRootID, messageID int64) error {
	if channelID <= 0 || threadRootID <= 0 || messageID <= 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(`
		SELECT space_id, channel_id, channel_name, is_dm, scope, session_id, inputs_rev,
		       last_seen_id, last_seen_at, active_threads_json, last_used_at, created_at, updated_at
		FROM spaces WHERE channel_id = ?
	`, channelID)
	rec, err := scanSpaceRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if messageID <= rec.LastSeenID {
		return nil
	}
	if rec.ActiveThreads == nil {
		rec.ActiveThreads = map[int64]int64{}
	}
	if messageID <= rec.ActiveThreads[threadRootID] {
		return nil
	}
	rec.ActiveThreads[threadRootID] = messageID
	raw, err := json.Marshal(rec.ActiveThreads)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE spaces SET active_threads_json = ?, updated_at = ? WHERE space_id = ?`,
		string(raw), time.Now().Unix(), rec.SpaceID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) MarkSeen(channelID, messageID, createdAt int64) error {
	if channelID <= 0 || messageID <= 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRow(`
		SELECT space_id, channel_id, channel_name, is_dm, scope, session_id, inputs_rev,
		       last_seen_id, last_seen_at, active_threads_json, last_used_at, created_at, updated_at
		FROM spaces WHERE channel_id = ?
	`, channelID)
	rec, err := scanSpaceRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	changed := false
	if messageID > rec.LastSeenID {
		rec.LastSeenID = messageID
		changed = true
	}
	if createdAt > rec.LastSeenAt {
		rec.LastSeenAt = createdAt
		changed = true
	}
	for rootID, latestID := range rec.ActiveThreads {
		if latestID <= rec.LastSeenID {
			delete(rec.ActiveThreads, rootID)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	activeJSON := "{}"
	if len(rec.ActiveThreads) > 0 {
		if raw, err := json.Marshal(rec.ActiveThreads); err == nil {
			activeJSON = string(raw)
		}
	}
	if _, err := tx.Exec(`
		UPDATE spaces SET last_seen_id = ?, last_seen_at = ?, active_threads_json = ?, updated_at = ?
		WHERE space_id = ?
	`, rec.LastSeenID, rec.LastSeenAt, activeJSON, time.Now().Unix(), rec.SpaceID); err != nil {
		return err
	}
	return tx.Commit()
}

// EnqueueIRVCMessage deduplicates by IRVC message_id and appends an irvc_message item
// to the Space's inbox atomically.
func (s *Store) EnqueueIRVCMessage(spaceID string, ev QueueEvent) (inboxID int64, added bool, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRow(`SELECT 1 FROM irvc_seen WHERE message_id = ?`, ev.MessageID).Scan(&exists); err == nil {
		return 0, false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}

	now := time.Now().Unix()
	payload, err := json.Marshal(ev)
	if err != nil {
		return 0, false, err
	}
	res, err := tx.Exec(`
		INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)
	`, string(TargetSpace), spaceID, string(InboxKindIRVCMessage), string(InboxStatusWaiting), string(payload), now)
	if err != nil {
		return 0, false, err
	}
	inboxID, err = res.LastInsertId()
	if err != nil {
		return 0, false, err
	}
	if _, err := tx.Exec(`
		INSERT INTO irvc_seen (message_id, channel_id, space_id, inbox_id, created_at)
		VALUES (?, ?, ?, ?, ?)
	`, ev.MessageID, ev.ChannelID, spaceID, inboxID, now); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return inboxID, true, nil
}

func (s *Store) EnqueueInbox(targetKind InboxTargetKind, targetID string, kind InboxKind, payload any, startsTurn bool) (int64, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	st := 0
	if startsTurn {
		st = 1
	}
	res, err := s.db.Exec(`
		INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, string(targetKind), targetID, string(kind), string(InboxStatusWaiting), string(raw), st, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func scanInboxRows(rows *sql.Rows) ([]InboxItem, error) {
	var out []InboxItem
	for rows.Next() {
		var it InboxItem
		var tk, k, st string
		var starts int
		if err := rows.Scan(&it.ID, &tk, &it.TargetID, &k, &st, &it.PayloadJSON, &starts, &it.CreatedAt); err != nil {
			return nil, err
		}
		it.TargetKind = InboxTargetKind(tk)
		it.Kind = InboxKind(k)
		it.Status = InboxStatus(st)
		it.StartsTurn = starts != 0
		out = append(out, it)
	}
	return out, rows.Err()
}

// ClaimNextTurn runs DecideNextStep atomically inside a transaction, marking delivered
// items as handed and covered duplicates as withdrawn.
func (s *Store) ClaimNextTurn(targetKind InboxTargetKind, targetID string) ([]InboxItem, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.Query(`
		SELECT id, target_kind, target_id, kind, status, payload_json, starts_turn, created_at
		FROM inbox
		WHERE target_kind = ? AND target_id = ? AND status = ?
		ORDER BY id ASC
	`, string(targetKind), targetID, string(InboxStatusWaiting))
	if err != nil {
		return nil, err
	}
	waiting, err := scanInboxRows(rows)
	rows.Close()
	if err != nil {
		return nil, err
	}

	if targetKind == TargetWorker && len(waiting) > 0 {
		w, werr := getWorkerTx(tx, targetID)
		if werr != nil {
			if errors.Is(werr, sql.ErrNoRows) {
				return nil, nil
			}
			return nil, werr
		}
		if w.State == WorkerStateArchived {
			return nil, nil
		}
		if w.State == WorkerStateWaitingAnswer {
			hasAnswer := false
			for _, it := range waiting {
				if it.Kind == InboxKindWorkerAnswer {
					hasAnswer = true
					break
				}
			}
			if !hasAnswer {
				return nil, nil
			}
		}
	}

	dec := DecideNextStep(false, waiting)
	for _, w := range dec.Withdraw {
		if _, err := tx.Exec(`UPDATE inbox SET status = ? WHERE id = ?`, string(InboxStatusWithdrawn), w.ID); err != nil {
			return nil, err
		}
	}
	if dec.Action != StepStartTurn {
		if len(dec.Withdraw) > 0 {
			if err := tx.Commit(); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	for i := range dec.Deliver {
		if _, err := tx.Exec(`UPDATE inbox SET status = ? WHERE id = ?`, string(InboxStatusHanded), dec.Deliver[i].ID); err != nil {
			return nil, err
		}
		dec.Deliver[i].Status = InboxStatusHanded
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return dec.Deliver, nil
}

func (s *Store) MarkInboxHeard(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE inbox SET status = ? WHERE id = ?`, string(InboxStatusHeard), id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) RequeueInbox(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.Exec(`UPDATE inbox SET status = ? WHERE id = ? AND status = ?`,
			string(InboxStatusWaiting), id, string(InboxStatusHanded)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RecoverOnStartup resets handed inbox items back to waiting and returns any spaces/workers
// that have pending work to resume.
func (s *Store) RecoverOnStartup() (spaceIDs []string, workerIDs []string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`UPDATE inbox SET status = ? WHERE status = ?`,
		string(InboxStatusWaiting), string(InboxStatusHanded)); err != nil {
		return nil, nil, err
	}
	// Any worker left in "running" after a crash is no longer running in memory.
	if _, err := tx.Exec(`UPDATE workers SET state = ?, updated_at = ? WHERE state = ?`,
		string(WorkerStateIdle), time.Now().Unix(), string(WorkerStateRunning)); err != nil {
		return nil, nil, err
	}

	sRows, err := tx.Query(`
		SELECT DISTINCT target_id FROM inbox
		WHERE target_kind = ? AND status = ? AND starts_turn = 1
	`, string(TargetSpace), string(InboxStatusWaiting))
	if err != nil {
		return nil, nil, err
	}
	for sRows.Next() {
		var id string
		if err := sRows.Scan(&id); err != nil {
			sRows.Close()
			return nil, nil, err
		}
		spaceIDs = append(spaceIDs, id)
	}
	sRows.Close()

	wRows, err := tx.Query(`
		SELECT DISTINCT target_id FROM inbox
		WHERE target_kind = ? AND status = ? AND starts_turn = 1
	`, string(TargetWorker), string(InboxStatusWaiting))
	if err != nil {
		return nil, nil, err
	}
	for wRows.Next() {
		var id string
		if err := wRows.Scan(&id); err != nil {
			wRows.Close()
			return nil, nil, err
		}
		workerIDs = append(workerIDs, id)
	}
	wRows.Close()

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return spaceIDs, workerIDs, nil
}

// --- Workers & Waits ---

func (s *Store) CountActiveWorkers(spaceID string) (int, error) {
	var n int
	err := s.db.QueryRow(`
		SELECT COUNT(*) FROM workers
		WHERE space_id = ? AND state IN (?, ?)
	`, spaceID, string(WorkerStateRunning), string(WorkerStateWaitingAnswer)).Scan(&n)
	return n, err
}

func (s *Store) CreateWorkerAndEnroll(w WorkerRecord, initialPrompt string, files []string, maxConcurrent int) (WorkerRecord, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	if maxConcurrent > 0 {
		var active int
		if err := tx.QueryRow(`
			SELECT COUNT(*) FROM workers
			WHERE space_id = ? AND state IN (?, ?)
		`, w.SpaceID, string(WorkerStateRunning), string(WorkerStateWaitingAnswer)).Scan(&active); err != nil {
			return WorkerRecord{}, 0, err
		}
		if active >= maxConcurrent {
			return WorkerRecord{}, 0, fmt.Errorf("concurrency cap reached: %d/%d active workers in this Space", active, maxConcurrent)
		}
	}

	now := time.Now().Unix()
	if w.ID == "" {
		w.ID = newRandomID("w")
	}
	if w.State == "" {
		w.State = WorkerStateRunning
	}
	w.CreatedAt = now
	w.UpdatedAt = now
	w.LastUsedAt = now

	_, err = tx.Exec(`
		INSERT INTO workers (
			id, space_id, title, project, worktree_path, branch, state, session_id,
			origin_channel_id, origin_thread_root_id, origin_message_id,
			seq, last_summary, last_error, pending_question_json, last_used_at, created_at, updated_at, archived_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0)
	`, w.ID, w.SpaceID, w.Title, w.Project, w.WorktreePath, w.Branch, string(w.State), w.SessionID,
		w.OriginChannelID, w.OriginThreadRootID, w.OriginMessageID,
		w.Seq, w.LastSummary, w.LastError, "", w.LastUsedAt, w.CreatedAt, w.UpdatedAt)
	if err != nil {
		return WorkerRecord{}, 0, err
	}

	if _, err := tx.Exec(`
		INSERT INTO worker_messages (worker_id, seq, role, sender, body, created_at)
		VALUES (?, ?, 'coordinator', 'coordinator', ?, ?)
	`, w.ID, w.Seq+1, initialPrompt, now); err != nil {
		return WorkerRecord{}, 0, err
	}

	payload, err := json.Marshal(WorkerMessagePayload{
		Message: initialPrompt,
		Files:   files,
		Sender:  "Space coordinator",
	})
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	res, err := tx.Exec(`
		INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)
	`, string(TargetWorker), w.ID, string(InboxKindWorkerMessage), string(InboxStatusWaiting), string(payload), now)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	inboxID, err := res.LastInsertId()
	if err != nil {
		return WorkerRecord{}, 0, err
	}

	waitState, err := loadWaitTx(tx, w.SpaceID)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	waitState = EnrollWorkerInWait(waitState, w.ID, w.Seq)
	if err := saveWaitTx(tx, w.SpaceID, waitState, now); err != nil {
		return WorkerRecord{}, 0, err
	}

	if err := tx.Commit(); err != nil {
		return WorkerRecord{}, 0, err
	}
	return w, inboxID, nil
}

func (s *Store) EnqueueWorkerSendAndEnroll(workerID, message string, files []string, maxConcurrent int) (WorkerRecord, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := getWorkerTx(tx, workerID)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	if w.State == WorkerStateArchived {
		return WorkerRecord{}, 0, fmt.Errorf("worker %s is archived", workerID)
	}
	if w.State == WorkerStateWaitingAnswer {
		qid := ""
		if w.PendingQuestion != nil {
			qid = w.PendingQuestion.ID
		}
		return WorkerRecord{}, 0, fmt.Errorf("worker %s is waiting for an answer to question %q; call worker_answer instead of worker_send", workerID, qid)
	}
	reactivating := w.State == WorkerStateIdle || w.State == WorkerStateStopped || w.State == WorkerStateFailed
	if reactivating && maxConcurrent > 0 {
		var active int
		if err := tx.QueryRow(`
			SELECT COUNT(*) FROM workers
			WHERE space_id = ? AND state IN (?, ?)
		`, w.SpaceID, string(WorkerStateRunning), string(WorkerStateWaitingAnswer)).Scan(&active); err != nil {
			return WorkerRecord{}, 0, err
		}
		if active >= maxConcurrent {
			return WorkerRecord{}, 0, fmt.Errorf("concurrency cap reached: %d/%d active workers in this Space", active, maxConcurrent)
		}
	}
	now := time.Now().Unix()

	if _, err := tx.Exec(`
		INSERT INTO worker_messages (worker_id, seq, role, sender, body, created_at)
		VALUES (?, ?, 'coordinator', 'coordinator', ?, ?)
	`, w.ID, w.Seq+1, message, now); err != nil {
		return WorkerRecord{}, 0, err
	}

	payload, err := json.Marshal(WorkerMessagePayload{
		Message: message,
		Files:   files,
		Sender:  "Space coordinator",
	})
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	res, err := tx.Exec(`
		INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)
	`, string(TargetWorker), w.ID, string(InboxKindWorkerMessage), string(InboxStatusWaiting), string(payload), now)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	inboxID, err := res.LastInsertId()
	if err != nil {
		return WorkerRecord{}, 0, err
	}

	// Mark running/pending and clear any stale error/question if re-prompted.
	if w.State == WorkerStateIdle || w.State == WorkerStateStopped || w.State == WorkerStateFailed {
		if _, err := tx.Exec(`
			UPDATE workers SET state = ?, last_error = '', updated_at = ?
			WHERE id = ?
		`, string(WorkerStateRunning), now, w.ID); err != nil {
			return WorkerRecord{}, 0, err
		}
		w.State = WorkerStateRunning
	}

	waitState, err := loadWaitTx(tx, w.SpaceID)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	waitState = EnrollWorkerInWait(waitState, w.ID, w.Seq)
	if err := saveWaitTx(tx, w.SpaceID, waitState, now); err != nil {
		return WorkerRecord{}, 0, err
	}

	if err := tx.Commit(); err != nil {
		return WorkerRecord{}, 0, err
	}
	return w, inboxID, nil
}

func (s *Store) AnswerWorkerAndEnroll(workerID, questionID, answer string) (WorkerRecord, int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := getWorkerTx(tx, workerID)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	if w.State == WorkerStateArchived {
		return WorkerRecord{}, 0, fmt.Errorf("worker %s is archived", workerID)
	}
	if w.PendingQuestion == nil {
		return WorkerRecord{}, 0, fmt.Errorf("worker %s has no pending question", workerID)
	}
	if questionID != "" && w.PendingQuestion.ID != questionID {
		return WorkerRecord{}, 0, fmt.Errorf("question_id %q does not match pending question %q", questionID, w.PendingQuestion.ID)
	}
	qid := w.PendingQuestion.ID
	now := time.Now().Unix()

	if _, err := tx.Exec(`
		UPDATE workers SET state = ?, pending_question_json = '', updated_at = ?
		WHERE id = ?
	`, string(WorkerStateRunning), now, w.ID); err != nil {
		return WorkerRecord{}, 0, err
	}
	w.State = WorkerStateRunning
	w.PendingQuestion = nil

	if _, err := tx.Exec(`
		INSERT INTO worker_messages (worker_id, seq, role, sender, body, created_at)
		VALUES (?, ?, 'coordinator', 'coordinator', ?, ?)
	`, w.ID, w.Seq+1, fmt.Sprintf("[Answer to %s] %s", qid, answer), now); err != nil {
		return WorkerRecord{}, 0, err
	}

	payload, err := json.Marshal(WorkerAnswerPayload{
		QuestionID: qid,
		Answer:     answer,
		Sender:     "Space coordinator",
	})
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	res, err := tx.Exec(`
		INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
		VALUES (?, ?, ?, ?, ?, 1, ?)
	`, string(TargetWorker), w.ID, string(InboxKindWorkerAnswer), string(InboxStatusWaiting), string(payload), now)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	inboxID, err := res.LastInsertId()
	if err != nil {
		return WorkerRecord{}, 0, err
	}

	waitState, err := loadWaitTx(tx, w.SpaceID)
	if err != nil {
		return WorkerRecord{}, 0, err
	}
	waitState = EnrollWorkerInWait(waitState, w.ID, w.Seq)
	if err := saveWaitTx(tx, w.SpaceID, waitState, now); err != nil {
		return WorkerRecord{}, 0, err
	}

	if err := tx.Commit(); err != nil {
		return WorkerRecord{}, 0, err
	}
	return w, inboxID, nil
}

// CompleteWorkerTurn atomically updates worker state/seq/summary/question, logs the worker's
// response message, marks handed inbox items heard, reconciles the Space's automatic_wait,
// and enqueues wait_over (or quiet worker_done) into the Space's inbox.
func (s *Store) CompleteWorkerTurn(
	workerID string,
	handedInboxIDs []int64,
	nextState WorkerState,
	fullOutput string,
	summary string,
	errMsg string,
	pendingQ *PendingQuestion,
) (wokeSpace bool, spaceID string, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return false, "", err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := getWorkerTx(tx, workerID)
	if err != nil {
		return false, "", err
	}
	now := time.Now().Unix()
	nextSeq := w.Seq + 1
	compactSummary := CompactSummary(summary, 200)
	var pqJSON string
	if pendingQ != nil {
		raw, err := json.Marshal(pendingQ)
		if err != nil {
			return false, "", err
		}
		pqJSON = string(raw)
	}

	for _, id := range handedInboxIDs {
		if _, err := tx.Exec(`UPDATE inbox SET status = ? WHERE id = ?`, string(InboxStatusHeard), id); err != nil {
			return false, "", err
		}
	}

	if nextState == WorkerStateStopped {
		// Withdraw any queued follow-up messages so a stopped worker stays stopped.
		if _, err := tx.Exec(`
			UPDATE inbox SET status = ?
			WHERE target_kind = ? AND target_id = ? AND status = ?
		`, string(InboxStatusWithdrawn), string(TargetWorker), w.ID, string(InboxStatusWaiting)); err != nil {
			return false, "", err
		}
	}

	// If more messages were queued for this worker while this turn ran, keep it running
	// and defer satisfying automatic_wait until the queued turns finish (unless failed/asking/stopped).
	var remainingWaiting int
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM inbox
		WHERE target_kind = ? AND target_id = ? AND status = ? AND starts_turn = 1
	`, string(TargetWorker), w.ID, string(InboxStatusWaiting)).Scan(&remainingWaiting); err != nil {
		return false, "", err
	}
	effectiveState := nextState
	if remainingWaiting > 0 && nextState == WorkerStateIdle {
		effectiveState = WorkerStateRunning
	}

	if _, err := tx.Exec(`
		UPDATE workers
		SET state = ?, seq = ?, last_summary = ?, last_error = ?, pending_question_json = ?,
		    last_used_at = ?, updated_at = ?
		WHERE id = ?
	`, string(effectiveState), nextSeq, compactSummary, errMsg, pqJSON, now, now, w.ID); err != nil {
		return false, "", err
	}

	msgBody := strings.TrimSpace(fullOutput)
	if msgBody == "" && pendingQ != nil {
		msgBody = "Question: " + pendingQ.Question
	}
	if msgBody == "" && errMsg != "" {
		msgBody = "Error: " + errMsg
	}
	if msgBody != "" {
		if _, err := tx.Exec(`
			INSERT INTO worker_messages (worker_id, seq, role, sender, body, created_at)
			VALUES (?, ?, 'worker', ?, ?, ?)
		`, w.ID, nextSeq, w.Title, msgBody, now); err != nil {
			return false, "", err
		}
	}

	// Reconcile the Space's single merged automatic_wait.
	waitState, err := loadWaitTx(tx, w.SpaceID)
	if err != nil {
		return false, "", err
	}
	spaceWorkers, err := listWorkersMapTx(tx, w.SpaceID)
	if err != nil {
		return false, "", err
	}
	rec := ReconcileWait(waitState, spaceWorkers)
	if err := saveWaitTx(tx, w.SpaceID, rec.NextWait, now); err != nil {
		return false, "", err
	}

	if rec.Wake {
		wp := WaitOverPayload{
			Reason:           rec.Reason,
			Completed:        rec.Completed,
			Failed:           rec.Failed,
			Questions:        rec.Questions,
			StillWaiting:     rec.StillWaiting,
			CoveredWorkerSeq: rec.CoveredWorkerSeq,
		}
		raw, err := json.Marshal(wp)
		if err != nil {
			return false, "", err
		}
		if _, err := tx.Exec(`
			INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
			VALUES (?, ?, ?, ?, ?, 1, ?)
		`, string(TargetSpace), w.SpaceID, string(InboxKindWaitOver), string(InboxStatusWaiting), string(raw), now); err != nil {
			return false, "", err
		}
		wokeSpace = true
	} else if effectiveState == WorkerStateFailed || (effectiveState == WorkerStateWaitingAnswer && pendingQ != nil) {
		// Un-enrolled worker failure or question: wake coordinator immediately so it is never silently lost.
		snap := spaceWorkers[w.ID]
		var wp WaitOverPayload
		if effectiveState == WorkerStateWaitingAnswer && pendingQ != nil {
			wp = WaitOverPayload{
				Reason:       WaitWakeWorkerQuestion,
				Questions:    []WorkerSnapshot{snap},
				StillWaiting: rec.NextWait.WaitingWorkers,
			}
		} else {
			wp = WaitOverPayload{
				Reason:           WaitWakeWorkerFailed,
				Failed:           []CompletedWorkerRecord{completedRecordFromSnapshot(snap)},
				StillWaiting:     rec.NextWait.WaitingWorkers,
				CoveredWorkerSeq: map[string]int64{w.ID: nextSeq},
			}
		}
		raw, err := json.Marshal(wp)
		if err != nil {
			return false, "", err
		}
		if _, err := tx.Exec(`
			INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
			VALUES (?, ?, ?, ?, ?, 1, ?)
		`, string(TargetSpace), w.SpaceID, string(InboxKindWaitOver), string(InboxStatusWaiting), string(raw), now); err != nil {
			return false, "", err
		}
		wokeSpace = true
	} else if effectiveState == WorkerStateIdle || effectiveState == WorkerStateStopped {
		// Quiet completion notice (starts_turn=0): folds into next user turn if one arrives
		// before siblings finish, or gets withdrawn by Covers() when wait_over fires.
		dp := WorkerDonePayload{
			WorkerID:           w.ID,
			Title:              w.Title,
			Project:            w.Project,
			Seq:                nextSeq,
			State:              string(effectiveState),
			Summary:            compactSummary,
			OriginChannelID:    w.OriginChannelID,
			OriginThreadRootID: w.OriginThreadRootID,
			OriginMessageID:    w.OriginMessageID,
		}
		raw, err := json.Marshal(dp)
		if err != nil {
			return false, "", err
		}
		if _, err := tx.Exec(`
			INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
			VALUES (?, ?, ?, ?, ?, 0, ?)
		`, string(TargetSpace), w.SpaceID, string(InboxKindWorkerDone), string(InboxStatusWaiting), string(raw), now); err != nil {
			return false, "", err
		}
	}

	if err := tx.Commit(); err != nil {
		return false, "", err
	}
	return wokeSpace, w.SpaceID, nil
}

func (s *Store) SetWorkerSession(workerID, sessionID string, lastUsedAt int64) error {
	now := time.Now().Unix()
	if lastUsedAt == 0 && sessionID != "" {
		lastUsedAt = now
	}
	_, err := s.db.Exec(`
		UPDATE workers SET session_id = ?, last_used_at = ?, updated_at = ?
		WHERE id = ?
	`, sessionID, lastUsedAt, now, workerID)
	return err
}

func (s *Store) ClearWorkerSessionIfMatch(workerID, expectedSessionID string) error {
	if expectedSessionID == "" {
		return nil
	}
	_, err := s.db.Exec(`
		UPDATE workers SET session_id = '', last_used_at = 0, updated_at = ?
		WHERE id = ? AND session_id = ?
	`, time.Now().Unix(), workerID, expectedSessionID)
	return err
}

func (s *Store) SetWorkerState(workerID string, state WorkerState) error {
	_, err := s.db.Exec(`UPDATE workers SET state = ?, updated_at = ? WHERE id = ?`,
		string(state), time.Now().Unix(), workerID)
	return err
}

// StopIdleOrWaitingWorker atomically stops a worker that has no running in-memory turn,
// withdraws waiting inbox items, increments seq, clears pending_question_json, and reconciles
// automatic_wait so enrolled siblings can never wedge.
func (s *Store) StopIdleOrWaitingWorker(workerID string) (WorkerRecord, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return WorkerRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := getWorkerTx(tx, workerID)
	if err != nil {
		return WorkerRecord{}, false, err
	}
	if w.State == WorkerStateArchived {
		return WorkerRecord{}, false, fmt.Errorf("worker %s is archived", workerID)
	}
	now := time.Now().Unix()
	nextSeq := w.Seq + 1
	if _, err := tx.Exec(`
		UPDATE inbox SET status = ?
		WHERE target_kind = ? AND target_id = ? AND status = ?
	`, string(InboxStatusWithdrawn), string(TargetWorker), w.ID, string(InboxStatusWaiting)); err != nil {
		return WorkerRecord{}, false, err
	}
	if _, err := tx.Exec(`
		UPDATE workers
		SET state = ?, seq = ?, pending_question_json = '', last_summary = ?, updated_at = ?
		WHERE id = ?
	`, string(WorkerStateStopped), nextSeq, "Stopped by Space coordinator.", now, w.ID); err != nil {
		return WorkerRecord{}, false, err
	}

	waitState, err := loadWaitTx(tx, w.SpaceID)
	if err != nil {
		return WorkerRecord{}, false, err
	}
	spaceWorkers, err := listWorkersMapTx(tx, w.SpaceID)
	if err != nil {
		return WorkerRecord{}, false, err
	}
	rec := ReconcileWait(waitState, spaceWorkers)
	if err := saveWaitTx(tx, w.SpaceID, rec.NextWait, now); err != nil {
		return WorkerRecord{}, false, err
	}
	wokeSpace := false
	if rec.Wake {
		wp := WaitOverPayload{
			Reason:           rec.Reason,
			Completed:        rec.Completed,
			Failed:           rec.Failed,
			Questions:        rec.Questions,
			StillWaiting:     rec.StillWaiting,
			CoveredWorkerSeq: rec.CoveredWorkerSeq,
		}
		raw, err := json.Marshal(wp)
		if err != nil {
			return WorkerRecord{}, false, err
		}
		if _, err := tx.Exec(`
			INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
			VALUES (?, ?, ?, ?, ?, 1, ?)
		`, string(TargetSpace), w.SpaceID, string(InboxKindWaitOver), string(InboxStatusWaiting), string(raw), now); err != nil {
			return WorkerRecord{}, false, err
		}
		wokeSpace = true
	}

	updated, err := getWorkerTx(tx, workerID)
	if err != nil {
		return WorkerRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return WorkerRecord{}, false, err
	}
	return updated, wokeSpace, nil
}

func (s *Store) ArchiveWorker(workerID string) (WorkerRecord, bool, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return WorkerRecord{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	w, err := getWorkerTx(tx, workerID)
	if err != nil {
		return WorkerRecord{}, false, err
	}
	if w.State.IsActive() {
		return WorkerRecord{}, false, fmt.Errorf("cannot archive worker %s while state is %s; stop or wait for it first", workerID, w.State)
	}
	var pending int
	if err := tx.QueryRow(`
		SELECT COUNT(*) FROM inbox
		WHERE target_kind = ? AND target_id = ? AND status IN (?, ?)
	`, string(TargetWorker), workerID, string(InboxStatusWaiting), string(InboxStatusHanded)).Scan(&pending); err != nil {
		return WorkerRecord{}, false, err
	}
	if pending > 0 {
		return WorkerRecord{}, false, fmt.Errorf("cannot archive worker %s while it has %d pending inbox message(s)", workerID, pending)
	}
	now := time.Now().Unix()
	if _, err := tx.Exec(`
		UPDATE workers SET state = ?, session_id = '', pending_question_json = '', archived_at = ?, updated_at = ?
		WHERE id = ?
	`, string(WorkerStateArchived), now, now, workerID); err != nil {
		return WorkerRecord{}, false, err
	}
	waitState, err := loadWaitTx(tx, w.SpaceID)
	if err != nil {
		return WorkerRecord{}, false, err
	}
	waitState = RemoveWorkerFromWait(waitState, workerID)
	wokeSpace := false
	if len(waitState.WaitingWorkers) == 0 && len(waitState.Completed) > 0 {
		covered := map[string]int64{}
		for _, c := range waitState.Completed {
			covered[c.WorkerID] = c.Seq
		}
		wp := WaitOverPayload{
			Reason:           WaitWakeAllDone,
			Completed:        waitState.Completed,
			CoveredWorkerSeq: covered,
		}
		waitState.Completed = nil
		raw, err := json.Marshal(wp)
		if err != nil {
			return WorkerRecord{}, false, err
		}
		if _, err := tx.Exec(`
			INSERT INTO inbox (target_kind, target_id, kind, status, payload_json, starts_turn, created_at)
			VALUES (?, ?, ?, ?, ?, 1, ?)
		`, string(TargetSpace), w.SpaceID, string(InboxKindWaitOver), string(InboxStatusWaiting), string(raw), now); err != nil {
			return WorkerRecord{}, false, err
		}
		wokeSpace = true
	}
	if err := saveWaitTx(tx, w.SpaceID, waitState, now); err != nil {
		return WorkerRecord{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return WorkerRecord{}, false, err
	}
	w.State = WorkerStateArchived
	w.SessionID = ""
	w.PendingQuestion = nil
	w.ArchivedAt = now
	return w, wokeSpace, nil
}

func (s *Store) GetWorker(workerID string) (WorkerRecord, error) {
	row := s.db.QueryRow(workerSelectSQL+` WHERE id = ?`, workerID)
	return scanWorkerRow(row)
}

func (s *Store) ListWorkers(spaceID string, includeArchived bool) ([]WorkerRecord, error) {
	q := workerSelectSQL + ` WHERE space_id = ?`
	if !includeArchived {
		q += ` AND state != 'archived'`
	}
	q += ` ORDER BY updated_at DESC, id ASC`
	rows, err := s.db.Query(q, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkerRecord
	for rows.Next() {
		w, err := scanWorkerRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ReadWorkerMessages returns messages from a worker's transcript with byte budgeting:
// default 3 latest messages, max 4 KB per message, max 20 KB total.
func (s *Store) ReadWorkerMessages(workerID string, limit, offset int) (msgs []WorkerMessage, total int, truncated bool, err error) {
	const (
		defaultLimit = 3
		maxLimit     = 50
		maxPerMsg    = 4 * 1024
		maxTotal     = 20 * 1024
	)
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	if offset < 0 {
		offset = 0
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, workerID).Scan(&total); err != nil {
		return nil, 0, false, err
	}
	// Read newest-first by offset from the end so default (offset=0, limit=3) returns the latest 3 messages.
	rows, err := s.db.Query(`
		SELECT id, worker_id, seq, role, sender, body, created_at
		FROM worker_messages
		WHERE worker_id = ?
		ORDER BY id DESC
		LIMIT ? OFFSET ?
	`, workerID, limit, offset)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	var rev []WorkerMessage
	for rows.Next() {
		var m WorkerMessage
		if err := rows.Scan(&m.ID, &m.WorkerID, &m.Seq, &m.Role, &m.Sender, &m.Body, &m.CreatedAt); err != nil {
			return nil, 0, false, err
		}
		rev = append(rev, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	if offset+len(rev) < total {
		truncated = true
	}

	// Reverse to chronological order and apply byte budgets.
	usedBytes := 0
	for i := len(rev) - 1; i >= 0; i-- {
		m := rev[i]
		if len(m.Body) > maxPerMsg {
			m.Body = truncateUTF8Bytes(m.Body, maxPerMsg-16) + "\n...[truncated]"
			truncated = true
		}
		if usedBytes+len(m.Body) > maxTotal {
			rem := maxTotal - usedBytes
			if rem > 64 {
				m.Body = truncateUTF8Bytes(m.Body, rem-16) + "\n...[truncated]"
				msgs = append(msgs, m)
			}
			truncated = true
			break
		}
		usedBytes += len(m.Body)
		msgs = append(msgs, m)
	}
	return msgs, total, truncated, nil
}

// SearchWorkers searches open and archived workers in a Space by text query across
// title, project, summary, and message bodies.
func (s *Store) SearchWorkers(spaceID, query string) ([]WorkerRecord, error) {
	q := strings.TrimSpace(query)
	if q == "" {
		return s.ListWorkers(spaceID, true)
	}
	like := "%" + strings.ToLower(q) + "%"
	rows, err := s.db.Query(workerSelectSQL+`
		WHERE space_id = ? AND (
			LOWER(title) LIKE ? OR
			LOWER(project) LIKE ? OR
			LOWER(last_summary) LIKE ? OR
			EXISTS (
				SELECT 1 FROM worker_messages wm
				WHERE wm.worker_id = workers.id AND LOWER(wm.body) LIKE ?
			)
		)
		ORDER BY updated_at DESC, id ASC
		LIMIT 50
	`, spaceID, like, like, like, like)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkerRecord
	for rows.Next() {
		w, err := scanWorkerRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) GetWaitState(spaceID string) (WaitState, error) {
	var waitingJSON, reportedJSON, afterJSON, completedJSON string
	err := s.db.QueryRow(`
		SELECT waiting_workers_json, reported_questions_json, after_seqs_json, completed_workers_json
		FROM waits WHERE space_id = ?
	`, spaceID).Scan(&waitingJSON, &reportedJSON, &afterJSON, &completedJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return WaitState{
			ReportedQuestions: map[string]string{},
			AfterSeqs:         map[string]int64{},
		}, nil
	}
	if err != nil {
		return WaitState{}, err
	}
	return parseWaitState(waitingJSON, reportedJSON, afterJSON, completedJSON), nil
}

func (s *Store) Stats() (StoreStats, error) {
	var st StoreStats
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM spaces`).Scan(&st.Spaces)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM workers WHERE state != 'archived'`).Scan(&st.TotalWorkers)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM workers WHERE state IN (?, ?)`,
		string(WorkerStateRunning), string(WorkerStateWaitingAnswer)).Scan(&st.ActiveWorkers)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM irvc_seen`).Scan(&st.TotalEvents)
	_ = s.db.QueryRow(`
		SELECT COUNT(*) FROM inbox
		WHERE status IN (?, ?) AND starts_turn = 1
	`, string(InboxStatusWaiting), string(InboxStatusHanded)).Scan(&st.PendingInbox)
	var spaceSessions, workerSessions int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM spaces WHERE session_id != ''`).Scan(&spaceSessions)
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM workers WHERE session_id != ''`).Scan(&workerSessions)
	st.Sessions = spaceSessions + workerSessions
	// UnreadEvents reflects all unfinished work (pending/handed inbox turns + active workers)
	// so callers polling until idle wait for delegated workers and coordinator wakeups to settle.
	st.UnreadEvents = st.PendingInbox + st.ActiveWorkers
	return st, nil
}

const workerSelectSQL = `
	SELECT id, space_id, title, project, worktree_path, branch, state, session_id,
	       origin_channel_id, origin_thread_root_id, origin_message_id,
	       seq, last_summary, last_error, pending_question_json, last_used_at,
	       created_at, updated_at, archived_at
	FROM workers
`

func scanWorkerRow(r rowScanner) (WorkerRecord, error) {
	var w WorkerRecord
	var stateStr, pqJSON string
	err := r.Scan(
		&w.ID, &w.SpaceID, &w.Title, &w.Project, &w.WorktreePath, &w.Branch,
		&stateStr, &w.SessionID,
		&w.OriginChannelID, &w.OriginThreadRootID, &w.OriginMessageID,
		&w.Seq, &w.LastSummary, &w.LastError, &pqJSON, &w.LastUsedAt,
		&w.CreatedAt, &w.UpdatedAt, &w.ArchivedAt,
	)
	if err != nil {
		return WorkerRecord{}, err
	}
	w.State = WorkerState(stateStr)
	if pqJSON != "" {
		var pq PendingQuestion
		if json.Unmarshal([]byte(pqJSON), &pq) == nil && pq.ID != "" {
			w.PendingQuestion = &pq
		}
	}
	return w, nil
}

func getWorkerTx(tx *sql.Tx, workerID string) (WorkerRecord, error) {
	row := tx.QueryRow(workerSelectSQL+` WHERE id = ?`, workerID)
	return scanWorkerRow(row)
}

func listWorkersMapTx(tx *sql.Tx, spaceID string) (map[string]WorkerSnapshot, error) {
	rows, err := tx.Query(workerSelectSQL+` WHERE space_id = ?`, spaceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]WorkerSnapshot{}
	for rows.Next() {
		w, err := scanWorkerRow(rows)
		if err != nil {
			return nil, err
		}
		out[w.ID] = w.Snapshot()
	}
	return out, rows.Err()
}

func loadWaitTx(tx *sql.Tx, spaceID string) (WaitState, error) {
	var waitingJSON, reportedJSON, afterJSON, completedJSON string
	err := tx.QueryRow(`
		SELECT waiting_workers_json, reported_questions_json, after_seqs_json, completed_workers_json
		FROM waits WHERE space_id = ?
	`, spaceID).Scan(&waitingJSON, &reportedJSON, &afterJSON, &completedJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return WaitState{
			ReportedQuestions: map[string]string{},
			AfterSeqs:         map[string]int64{},
		}, nil
	}
	if err != nil {
		return WaitState{}, err
	}
	return parseWaitState(waitingJSON, reportedJSON, afterJSON, completedJSON), nil
}

func parseWaitState(waitingJSON, reportedJSON, afterJSON, completedJSON string) WaitState {
	ws := WaitState{
		ReportedQuestions: map[string]string{},
		AfterSeqs:         map[string]int64{},
	}
	_ = json.Unmarshal([]byte(waitingJSON), &ws.WaitingWorkers)
	_ = json.Unmarshal([]byte(reportedJSON), &ws.ReportedQuestions)
	_ = json.Unmarshal([]byte(afterJSON), &ws.AfterSeqs)
	_ = json.Unmarshal([]byte(completedJSON), &ws.Completed)
	if ws.ReportedQuestions == nil {
		ws.ReportedQuestions = map[string]string{}
	}
	if ws.AfterSeqs == nil {
		ws.AfterSeqs = map[string]int64{}
	}
	return ws
}

func saveWaitTx(tx *sql.Tx, spaceID string, ws WaitState, now int64) error {
	waitingJSON, _ := json.Marshal(nonNilSlice(ws.WaitingWorkers))
	reportedJSON, _ := json.Marshal(nonNilStringMap(ws.ReportedQuestions))
	afterJSON, _ := json.Marshal(nonNilInt64Map(ws.AfterSeqs))
	completedJSON, _ := json.Marshal(nonNilCompletedSlice(ws.Completed))
	_, err := tx.Exec(`
		INSERT INTO waits (space_id, waiting_workers_json, reported_questions_json, after_seqs_json, completed_workers_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(space_id) DO UPDATE SET
			waiting_workers_json = excluded.waiting_workers_json,
			reported_questions_json = excluded.reported_questions_json,
			after_seqs_json = excluded.after_seqs_json,
			completed_workers_json = excluded.completed_workers_json,
			updated_at = excluded.updated_at
	`, spaceID, string(waitingJSON), string(reportedJSON), string(afterJSON), string(completedJSON), now)
	return err
}

func nonNilSlice(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nonNilCompletedSlice(s []CompletedWorkerRecord) []CompletedWorkerRecord {
	if s == nil {
		return []CompletedWorkerRecord{}
	}
	return s
}

func nonNilStringMap(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}

func nonNilInt64Map(m map[string]int64) map[string]int64 {
	if m == nil {
		return map[string]int64{}
	}
	return m
}

type GuardrailBlockRecord struct {
	ID           int64  `json:"id"`
	SpaceID      string `json:"spaceId"`
	ThreadRootID int64  `json:"threadRootId,omitempty"`
	Reason       string `json:"reason"`
	CreatedAt    int64  `json:"createdAt"`
}

func (s *Store) DBSizeBytes() int64 {
	if s == nil || s.path == "" {
		return 0
	}
	var total int64
	for _, p := range []string{s.path, s.path + "-wal", s.path + "-shm"} {
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	return total
}

func (s *Store) ListSpaces() ([]SpaceRecord, error) {
	rows, err := s.db.Query(`
		SELECT space_id, channel_id, channel_name, is_dm, scope, session_id, inputs_rev,
		       last_seen_id, last_seen_at, active_threads_json, last_used_at, created_at, updated_at
		FROM spaces
		ORDER BY updated_at DESC, space_id ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SpaceRecord
	for rows.Next() {
		rec, err := scanSpaceRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) ListAllWorkers(includeArchived bool) ([]WorkerRecord, error) {
	q := workerSelectSQL
	if !includeArchived {
		q += ` WHERE state != 'archived'`
	}
	q += ` ORDER BY updated_at DESC, id ASC`
	rows, err := s.db.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkerRecord
	for rows.Next() {
		w, err := scanWorkerRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (s *Store) ListAllWaits() (map[string]WaitState, error) {
	rows, err := s.db.Query(`
		SELECT space_id, waiting_workers_json, reported_questions_json, after_seqs_json, completed_workers_json
		FROM waits
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]WaitState{}
	for rows.Next() {
		var spaceID, waitingJSON, reportedJSON, afterJSON, completedJSON string
		if err := rows.Scan(&spaceID, &waitingJSON, &reportedJSON, &afterJSON, &completedJSON); err != nil {
			return nil, err
		}
		out[spaceID] = parseWaitState(waitingJSON, reportedJSON, afterJSON, completedJSON)
	}
	return out, rows.Err()
}

func (s *Store) ListSpaceInbox(spaceID string, limit int) ([]InboxItem, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT id, target_kind, target_id, kind, status, payload_json, starts_turn, created_at
		FROM inbox
		WHERE target_kind = ? AND target_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, string(TargetSpace), spaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanInboxRows(rows)
}

func (s *Store) RecordGuardrailBlock(spaceID string, threadRootID int64, reason string) error {
	if s == nil || s.db == nil || strings.TrimSpace(spaceID) == "" {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO guardrail_blocks (space_id, thread_root_id, reason, created_at)
		VALUES (?, ?, ?, ?)
	`, spaceID, threadRootID, strings.TrimSpace(reason), time.Now().Unix())
	return err
}

func (s *Store) ListGuardrailBlocks(spaceID string, limit int) ([]GuardrailBlockRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.Query(`
		SELECT id, space_id, thread_root_id, reason, created_at
		FROM guardrail_blocks
		WHERE space_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, spaceID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []GuardrailBlockRecord
	for rows.Next() {
		var r GuardrailBlockRecord
		if err := rows.Scan(&r.ID, &r.SpaceID, &r.ThreadRootID, &r.Reason, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ReadWorkerTranscript returns up to limit recent messages in chronological order for the web UI,
// bounded by maxTotalBytes so very large worker histories remain fast to inspect.
func (s *Store) ReadWorkerTranscript(workerID string, limit int, maxTotalBytes int) (msgs []WorkerMessage, total int, truncated bool, err error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	if maxTotalBytes <= 0 {
		maxTotalBytes = 256 * 1024
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, workerID).Scan(&total); err != nil {
		return nil, 0, false, err
	}
	rows, err := s.db.Query(`
		SELECT id, worker_id, seq, role, sender, body, created_at
		FROM worker_messages
		WHERE worker_id = ?
		ORDER BY id DESC
		LIMIT ?
	`, workerID, limit)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()
	var rev []WorkerMessage
	for rows.Next() {
		var m WorkerMessage
		if err := rows.Scan(&m.ID, &m.WorkerID, &m.Seq, &m.Role, &m.Sender, &m.Body, &m.CreatedAt); err != nil {
			return nil, 0, false, err
		}
		rev = append(rev, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	if len(rev) < total {
		truncated = true
	}
	// Keep the most recent messages within maxTotalBytes, then return chronologically.
	used := 0
	var kept []WorkerMessage
	for _, m := range rev {
		if len(m.Body) > 64*1024 {
			m.Body = truncateUTF8Bytes(m.Body, 64*1024-16) + "\n...[truncated]"
			truncated = true
		}
		if used+len(m.Body) > maxTotalBytes && len(kept) > 0 {
			truncated = true
			break
		}
		used += len(m.Body)
		kept = append(kept, m)
	}
	for i := len(kept) - 1; i >= 0; i-- {
		msgs = append(msgs, kept[i])
	}
	return msgs, total, truncated, nil
}
