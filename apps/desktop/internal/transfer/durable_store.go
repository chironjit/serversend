package transfer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/chironjit/serversend/shared/vault"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chironjit/serversend/apps/desktop/internal/database"
	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/sqlite"
)

type durablePayload struct {
	Private     bool
	Sealed      []byte
	SealedScope protocol.Scope
	Path        string
	Parent      protocol.ID
	Entry       api.CatalogEntry
	Cursor      string
	Policy      string
	Upload      *client.UploadCheckpoint
	// Root is the selected, canonical local destination, retained for every child.
	Root              string
	DownloadReady     bool
	CancelDisposition string
	CancelReason      string
	// Pruned marks a done task reduced to the fields still read (maintenance.go).
	Pruned bool `json:",omitempty"`
}
type durableTask struct {
	secret                   vault.Key
	Scope                    protocol.Scope
	ID, BatchID              int
	Kind, Name, State, Error string
	Payload                  durablePayload
	Done, Total, RetryAt     int64
	Attempts                 int
}
type durableStore struct {
	dir string
	db  *sql.DB
	// read serves the views, so a refresh neither waits for nor delays the
	// workers on db's single connection.
	read *sql.DB
	key  func(protocol.Scope) (vault.Key, error)

	settledMu  sync.Mutex
	settled    map[int]settledBatch
	settledGen int // bumped by every change that can reach a finished job
}

// settledBatch is the computed view of a job whose tasks have all ended.
// Counting a large finished job again on every refresh is the dominant cost
// of the transfers view.
type settledBatch struct {
	state    string // as stored, to notice a job that was resumed or retried
	finished int64
	view     Batch
}

// forget drops every remembered job view. Each write that can change an
// ended task calls it: user actions, pruning and expiry.
func (s *durableStore) forget() {
	s.settledMu.Lock()
	s.settled = nil
	s.settledGen++
	s.settledMu.Unlock()
}

func (s *durableStore) close() error { return errors.Join(s.read.Close(), s.db.Close()) }

func openDurable(ctx context.Context, dir string) (*durableStore, error) {
	db, err := database.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	// A process exit leaves only active work ambiguous; paused/cancelled jobs
	// and completed tasks retain their exact decisions.
	if _, err = db.ExecContext(ctx, `UPDATE transfer_tasks SET state=CASE WHEN state='cancelling' THEN 'cancel_pending' ELSE 'queued' END WHERE state IN ('active','cancelling')`); err != nil {
		db.Close()
		return nil, err
	}
	read, err := sqlite.OpenReader(ctx, filepath.Join(dir, database.Filename))
	if err != nil {
		db.Close()
		return nil, err
	}
	return &durableStore{db: db, read: read, dir: dir}, nil
}
func (s *durableStore) create(ctx context.Context, scope protocol.Scope, name string, tasks []durableTask) (int, error) {
	if err := scope.Validate(); err != nil {
		return 0, err
	}
	for _, t := range tasks {
		if t.Payload.Private {
			name = "Private batch"
			break
		}
	}
	var id int64
	err := sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO transfer_batches(server_id,account_id,name,created_at) VALUES(?,?,?,?)`, scope.ServerID, scope.AccountID, name, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		id, err = result.LastInsertId()
		if err != nil {
			return err
		}
		for _, task := range tasks {
			task.BatchID = int(id)
			task.Scope = scope
			if err := s.insertTask(ctx, tx, task); err != nil {
				return err
			}
		}
		return nil
	})
	return int(id), err
}
func (s *durableStore) insertTask(ctx context.Context, tx *sql.Tx, t durableTask) error {
	payload, err := s.encode(t.Payload)
	if err != nil {
		return err
	}
	key := t.Payload.Path
	if t.Payload.Private {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(key)))
		t.Name = "Private item"
	}
	var target any
	if t.Kind == "download" || t.Kind == "scan_restore" {
		key = string(t.Payload.Entry.ID)
		var prior []byte
		e := tx.QueryRowContext(ctx, `SELECT payload FROM transfer_tasks WHERE batch_id=? AND source_key=?`, t.BatchID, key).Scan(&prior)
		if e == nil {
			var previous durablePayload
			if err := s.decode(prior, &previous); err != nil {
				return err
			}
			if previous.Path != t.Payload.Path || previous.Entry.Kind != t.Payload.Entry.Kind || previous.Entry.HeadVersionID != t.Payload.Entry.HeadVersionID {
				return errors.New("catalog changed during restore discovery; completed files were retained, start a fresh restore selection")
			}
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		canonical, err := CanonicalRestorePath(t.Payload.Path)
		if err != nil {
			return err
		}
		target = canonical
		if t.Payload.Private {
			target = fmt.Sprintf("%x", sha256.Sum256([]byte(canonical)))
		}
		var existing string
		err = tx.QueryRowContext(ctx, `SELECT source_key FROM transfer_tasks WHERE batch_id=? AND target_key=?`, t.BatchID, target).Scan(&existing)
		if err == nil && existing != key {
			return errors.New("restore paths collide after Unicode/case normalization")
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	state := t.State
	if state == "" {
		state = "queued"
	}
	if t.Payload.Private && t.Error != "" {
		t.Error = "Private source could not be read"
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO transfer_tasks(batch_id,source_key,target_key,kind,name,state,payload,total,error) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(batch_id,source_key) DO NOTHING`, t.BatchID, key, target, t.Kind, t.Name, state, payload, t.Total, t.Error)
	return err
}

const taskColumns = `t.id,t.batch_id,t.kind,t.name,t.state,t.payload,t.done,t.total,t.error,t.retry_at,t.attempts`

func (s *durableStore) readTask(row interface{ Scan(...any) error }) (durableTask, error) {
	var t durableTask
	var payload []byte
	err := row.Scan(&t.ID, &t.BatchID, &t.Kind, &t.Name, &t.State, &payload, &t.Done, &t.Total, &t.Error, &t.RetryAt, &t.Attempts)
	if err == nil {
		err = s.decode(payload, &t.Payload, &t.secret)
		if errors.Is(err, vault.ErrLocked) {
			t.Payload = durablePayload{Private: true}
			err = nil
		}
	}
	return t, err
}
func (s *durableStore) claim(ctx context.Context, scope protocol.Scope, exclude ...int) (durableTask, error) {
	return s.claimWithPrivate(ctx, scope, true, false, exclude...)
}

// claimWithPrivate takes the next ready task. With cancelOnly it takes only
// cancellations, which finish even while every transfer is paused.
func (s *durableStore) claimWithPrivate(ctx context.Context, scope protocol.Scope, allowPrivate, cancelOnly bool, exclude ...int) (durableTask, error) {
	var task durableTask
	err := sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
		var err error
		filter := ""
		if !allowPrivate {
			filter = " AND coalesce(json_extract(t.payload,'$.Private'),0)=0"
		}
		if s.key != nil {
			if _, e := s.key(scope); e != nil {
				filter = " AND coalesce(json_extract(t.payload,'$.Private'),0)=0"
			}
		}
		now := time.Now().UnixMilli()
		var args []any
		if len(exclude) > 0 {
			filter += " AND t.id NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(exclude)), ",") + ")"
			for _, id := range exclude {
				args = append(args, id)
			}
		}
		// Batches in service order, then the first ready task of each state by
		// index, so a claim costs the same however long the queue is.
		type batch struct {
			id    int
			state string
		}
		var batches []batch
		rows, err := tx.QueryContext(ctx, `SELECT id,state FROM transfer_batches WHERE server_id=? AND account_id=? ORDER BY served_at,id`, scope.ServerID, scope.AccountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var b batch
			if err = rows.Scan(&b.id, &b.state); err != nil {
				rows.Close()
				return err
			}
			batches = append(batches, b)
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		chosen := 0
		for _, b := range batches {
			states := []string{"cancel_pending"}
			if !cancelOnly && b.state != "paused" && b.state != "cancelled" {
				states = append(states, "queued", "waiting_network", "waiting_capacity", "waiting_authentication", "retry_scheduled", "waiting_vault")
			}
			for _, state := range states {
				var id int
				err = tx.QueryRowContext(ctx, `SELECT t.id FROM transfer_tasks t INDEXED BY transfer_tasks_batch WHERE t.batch_id=? AND t.state=? AND t.retry_at<=?`+filter+` ORDER BY t.id LIMIT 1`, append([]any{b.id, state, now}, args...)...).Scan(&id)
				if err == nil && (chosen == 0 || id < chosen) {
					chosen = id
				} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if chosen != 0 {
				break
			}
		}
		if chosen == 0 {
			return sql.ErrNoRows
		}
		// A task that cannot be read or opened must not be chosen again by
		// every claim, holding up all the work behind it.
		task, err = s.readTask(tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM transfer_tasks t WHERE t.id=?`, chosen))
		if err != nil {
			task = durableTask{}
			_, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='failed',error=? WHERE id=?`, unreadableTask, chosen)
			return err
		}
		if task.Payload.Private && task.Payload.Path == "" {
			task = durableTask{}
			_, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET retry_at=? WHERE id=?`, now+5000, chosen)
			return err
		}
		// Keep cancellation intent distinct while its server reservation is released.
		if task.State != "cancel_pending" {
			_, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='active' WHERE id=?`, task.ID)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='cancelling' WHERE id=?`, task.ID)
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE transfer_batches SET served_at=? WHERE id=?`, time.Now().UnixNano(), task.BatchID)
		return err
	})
	if err == nil && task.ID == 0 {
		err = sql.ErrNoRows // set aside above; the next claim moves on
	}
	task.Scope = scope
	return task, err
}

const unreadableTask = "This transfer's saved state could not be read; start it again"

// Small uploads are claimed together so their requests coalesce into batches.
const (
	smallGroupFiles = 256
	smallGroupBytes = 8 << 20
)

func smallUpload(t durableTask) bool {
	return t.Kind == "upload" && t.State == "queued" && !t.Payload.Private && t.Total <= client.MaxBatchFileBytes && (t.Payload.Upload == nil || t.Payload.Upload.UploadID == "")
}

// claimSmall claims further queued small uploads that follow lead in its
// job. The byte limit bounds the memory a group holds while sending.
func (s *durableStore) claimSmall(ctx context.Context, lead durableTask, exclude ...int) ([]durableTask, error) {
	var tasks []durableTask
	err := sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
		tasks = nil
		skip := map[int]bool{}
		for _, id := range exclude {
			skip[id] = true
		}
		rows, err := tx.QueryContext(ctx, `SELECT `+taskColumns+` FROM transfer_tasks t INDEXED BY transfer_tasks_batch WHERE t.batch_id=? AND t.state='queued' AND t.id>? AND t.retry_at<=? AND t.kind='upload' AND t.total<=? AND coalesce(json_extract(t.payload,'$.Private'),0)=0 AND (SELECT state FROM transfer_batches WHERE id=t.batch_id) NOT IN ('paused','cancelled') ORDER BY t.id LIMIT ?`, lead.BatchID, lead.ID, time.Now().UnixMilli(), client.MaxBatchFileBytes, smallGroupFiles-1+len(exclude))
		if err != nil {
			return err
		}
		size := lead.Total
		for rows.Next() && len(tasks) < smallGroupFiles-1 {
			t, e := s.readTask(rows)
			if e != nil {
				rows.Close()
				return e
			}
			if skip[t.ID] || !smallUpload(t) {
				continue
			}
			if size += t.Total; size > smallGroupBytes {
				break
			}
			t.Scope = lead.Scope
			tasks = append(tasks, t)
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, t := range tasks {
			if _, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='active' WHERE id=?`, t.ID); err != nil {
				return err
			}
		}
		return nil
	})
	return tasks, err
}
func (s *durableStore) save(ctx context.Context, t durableTask) error {
	payload, err := s.seal(t.Payload, t.secret)
	if err != nil {
		return err
	}
	// Checkpoints are saved even after pause/cancel; outcomes only replace an
	// active state, so a late response cannot undo a persisted user decision.
	_, err = s.db.ExecContext(ctx, `UPDATE transfer_tasks SET payload=?,done=?,total=? WHERE id=?`, payload, t.Done, t.Total, t.ID)
	return err
}

// seal encodes a payload, using the key a private task was opened with so
// that its checkpoints survive the vault locking meanwhile.
func (s *durableStore) seal(p durablePayload, secret vault.Key) ([]byte, error) {
	if !p.Private || secret == (vault.Key{}) {
		return s.encode(p)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return json.Marshal(durablePayload{Private: true, SealedScope: p.SealedScope, Pruned: p.Pruned, Sealed: vault.Seal(secret, raw, []byte("serversend-private-queue-v1"))})
}

const privateAttention = "Private transfer needs attention; unlock and retry"

// privateSafe reports whether a private task may keep its message: skip
// reasons and the staging capacity messages are fixed text without paths.
func privateSafe(state, msg string) bool {
	return msg == "" || state == "skipped" || msg == privateBudgetFull || msg == privateDiskFull
}

func (s *durableStore) finish(ctx context.Context, t durableTask, state, msg string, retry int64) error {
	if t.Payload.Private && !privateSafe(state, msg) {
		msg = privateAttention
	}
	// A done task never runs again, so its checkpoint is dropped with the outcome.
	if state == "done" {
		if payload, err := s.pruned(t); err == nil {
			return sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
				result, err := tx.ExecContext(ctx, `UPDATE transfer_tasks SET state=?,error=?,retry_at=?,attempts=attempts+1,done=?,total=? WHERE id=? AND state='active'`, state, msg, retry, t.Done, t.Total, t.ID)
				if err != nil {
					return err
				}
				if n, _ := result.RowsAffected(); n == 0 {
					return nil
				}
				return replacePayload(ctx, tx, t.ID, payload)
			})
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE transfer_tasks SET state=?,error=?,retry_at=?,attempts=attempts+1,done=?,total=? WHERE id=? AND state='active'`, state, msg, retry, t.Done, t.Total, t.ID)
	return err
}

// unencrypted requeues skipped private files that exceed the private size
// limit as standard uploads to the same folder. The user chose this; their
// names and contents are then stored unencrypted on the server.
func (s *durableStore) unencrypted(ctx context.Context, tx *sql.Tx, filter string, args []any) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,payload FROM transfer_tasks WHERE `+filter+` AND state='skipped' AND error=?`, append(args, client.PrivateTooLargeReason)...)
	if err != nil {
		return err
	}
	type task struct {
		id  int
		raw []byte
	}
	var tasks []task
	for rows.Next() {
		var t task
		if err := rows.Scan(&t.id, &t.raw); err != nil {
			rows.Close()
			return err
		}
		tasks = append(tasks, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(tasks) == 0 {
		return errors.New("no skipped private files over the size limit to upload unencrypted")
	}
	for _, t := range tasks {
		var p durablePayload
		if err := s.decode(t.raw, &p); err != nil {
			return err
		}
		p = durablePayload{Path: p.Path, Parent: p.Parent, Root: p.Root}
		payload, err := s.encode(p)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET payload=?,name=?,state='queued',error='',retry_at=0,done=0,total=0 WHERE id=?`, payload, taskName(p.Path), t.id); err != nil {
			return err
		}
	}
	return nil
}
func (s *durableStore) children(ctx context.Context, parent durableTask, children []durableTask) error {
	return sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM transfer_tasks WHERE id=?`, parent.ID).Scan(&state); err != nil {
			return err
		}
		if state != "active" {
			return context.Canceled
		}
		for _, t := range children {
			t.BatchID = parent.BatchID
			if err := s.insertTask(ctx, tx, t); err != nil {
				return err
			}
		}
		payload, err := s.encode(parent.Payload)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET payload=? WHERE id=?`, payload, parent.ID)
		return err
	})
}

// items lists recent tasks. Skipped tasks are left out: each selection
// reports them as a count with reasons instead (see skipReasons).
func (s *durableStore) items(ctx context.Context, scope protocol.Scope) ([]Item, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT `+taskColumns+` FROM transfer_tasks t JOIN transfer_batches b ON b.id=t.batch_id WHERE b.server_id=? AND b.account_id=? AND t.state<>'skipped' ORDER BY (t.state IN ('active','cancelling')) DESC,t.id DESC LIMIT 200`, scope.ServerID, scope.AccountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Item{}
	for rows.Next() {
		t, err := s.readTask(rows)
		if err != nil {
			return nil, err
		}
		t.Scope = scope
		items = append(items, t.item())
		clear(t.secret[:])
	}
	return items, rows.Err()
}
func (t durableTask) item() Item {
	direction := "upload"
	if t.Kind == "download" || t.Kind == "scan_restore" {
		direction = "download"
	}
	return Item{Scope: string(t.Scope.ServerID) + "/" + string(t.Scope.AccountID), ID: t.ID, BatchID: t.BatchID, Name: t.Name, Direction: direction, State: t.State, Done: t.Done, Total: t.Total, Error: t.Error}
}
func (s *durableStore) control(ctx context.Context, scope protocol.Scope, id int, batch bool, action string) error {
	defer s.forget()
	return sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
		filter := `id=? AND batch_id IN (SELECT id FROM transfer_batches WHERE server_id=? AND account_id=?)`
		if batch {
			filter = `batch_id=? AND batch_id IN (SELECT id FROM transfer_batches WHERE server_id=? AND account_id=?)`
		}
		args := []any{id, scope.ServerID, scope.AccountID}
		var matches int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM transfer_tasks WHERE `+filter, args...).Scan(&matches); err != nil {
			return err
		}
		if matches == 0 {
			return errors.New("transfer not found for the signed-in account")
		}
		switch action {
		case "pause":
			_, err := tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='paused' WHERE `+filter+` AND state NOT IN ('done','skipped','cancelled','failed','cancel_pending','cancelling')`, args...)
			if err != nil {
				return err
			}
		case "resume":
			_, err := tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='queued',error='',retry_at=0 WHERE `+filter+` AND state IN ('paused','waiting_network','waiting_authentication','waiting_capacity','retry_scheduled','waiting_vault')`, args...)
			if err != nil {
				return err
			}
		case "retry":
			_, err := tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='queued',error='',retry_at=0 WHERE `+filter+` AND state IN ('failed','cancelled')`, args...)
			if err != nil {
				return err
			}
		case "cancel":
			// An upload or scan that holds no server upload has nothing to
			// release, so it is cancelled here rather than one at a time by a
			// worker. A running task is stopped by its worker first.
			_, err := tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='cancelled',retry_at=0,error='' WHERE `+filter+` AND state NOT IN ('done','skipped','cancelled','cancelling','active')
				AND kind IN ('upload','scan_upload','scan_restore') AND coalesce(json_extract(payload,'$.Private'),0)=0 AND json_extract(payload,'$.Upload') IS NULL`, args...)
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE transfer_tasks SET state='cancel_pending',retry_at=0 WHERE `+filter+` AND state NOT IN ('done','skipped','cancelled','cancelling')`, args...)
			if err != nil {
				return err
			}
		case "unencrypted":
			if err := s.unencrypted(ctx, tx, filter, args); err != nil {
				return err
			}
		case "keep_skipped":
			result, err := tx.ExecContext(ctx, `UPDATE transfer_tasks SET error=? WHERE `+filter+` AND state='skipped' AND error=?`, append([]any{client.PrivateTooLargeKeptReason}, append(args, client.PrivateTooLargeReason)...)...)
			if err != nil {
				return err
			}
			if n, _ := result.RowsAffected(); n == 0 {
				return errors.New("no skipped private files over the size limit to keep skipped")
			}
		default:
			return errors.New("unknown queue action")
		}
		if !batch && (action == "unencrypted" || action == "retry") {
			if _, err := tx.ExecContext(ctx, `UPDATE transfer_batches SET finished_at=0 WHERE id=(SELECT batch_id FROM transfer_tasks WHERE id=?)`, id); err != nil {
				return err
			}
		}
		if !batch && action == "resume" {
			if _, err := tx.ExecContext(ctx, `UPDATE transfer_batches SET state='queued',finished_at=0 WHERE id=(SELECT batch_id FROM transfer_tasks WHERE id=?) AND server_id=? AND account_id=? AND state='paused'`, id, scope.ServerID, scope.AccountID); err != nil {
				return err
			}
		}
		if batch && action != "keep_skipped" {
			state := "queued"
			if action == "pause" {
				state = "paused"
			}
			if action == "cancel" {
				state = "cancelled"
			}
			_, err := tx.ExecContext(ctx, `UPDATE transfer_batches SET state=?,finished_at=0 WHERE id=? AND server_id=? AND account_id=?`, state, id, scope.ServerID, scope.AccountID)
			return err
		}
		return nil
	})
}
func (s *durableStore) batches(ctx context.Context, scope protocol.Scope) ([]Batch, error) {
	rows, err := s.read.QueryContext(ctx, `SELECT id,name,state,created_at,finished_at FROM transfer_batches WHERE server_id=? AND account_id=? ORDER BY id DESC LIMIT 100`, scope.ServerID, scope.AccountID)
	if err != nil {
		return nil, err
	}
	batches := []Batch{}
	for rows.Next() {
		var b Batch
		if err := rows.Scan(&b.ID, &b.Name, &b.State, &b.StartedAt, &b.FinishedAt); err != nil {
			rows.Close()
			return nil, err
		}
		b.SkippedItems = []SkippedItem{}
		b.Direction = "upload"
		batches = append(batches, b)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	s.settledMu.Lock()
	gen := s.settledGen
	s.settledMu.Unlock()
	for i := range batches {
		b := &batches[i]
		stored := b.State
		s.settledMu.Lock()
		known, ok := s.settled[b.ID]
		s.settledMu.Unlock()
		if ok && known.state == stored && known.finished == b.FinishedAt {
			*b = known.view
			b.SkippedItems = slices.Clone(known.view.SkippedItems)
			continue
		}
		private := false // a private item's path shows only while unlocked
		rs, err := s.read.QueryContext(ctx, `SELECT kind,state,count(*),coalesce(sum(total),0),max(error) FROM transfer_tasks WHERE batch_id=? GROUP BY kind,state`, b.ID)
		if err != nil {
			return nil, err
		}
		pending := 0
		scanning := false
		runnable := false
		waiting := "paused"
		for rs.Next() {
			var kind, state, msg string
			var n int
			var bytes int64
			if err := rs.Scan(&kind, &state, &n, &bytes, &msg); err != nil {
				rs.Close()
				return nil, err
			}
			isScan := kind == "scan_upload" || kind == "scan_restore"
			if kind == "download" || kind == "scan_restore" {
				b.Direction = "download"
			}
			if !isScan {
				b.Files += n
			}
			switch state {
			case "done":
				if isScan {
					b.Directories += n
				} else {
					b.Completed += n
					b.Bytes += bytes
					if msg != "" && b.Error == "" {
						b.Error = msg // completed with a warning; failures take precedence
					}
				}
			case "skipped":
				b.Skipped += n
			case "failed":
				b.Failed += n
				b.Error = msg
			case "cancelled":
				b.Cancelled += n
			default:
				pending += n
				if state == "queued" || state == "active" {
					runnable = true
				} else if state != "paused" {
					waiting = state
				}
				if isScan {
					scanning = true
				}
			}
		}
		err = rs.Err()
		rs.Close()
		if err != nil {
			return nil, err
		}
		if pending == 0 && b.FinishedAt == 0 {
			b.FinishedAt = time.Now().UnixMilli()
			_, err = s.db.ExecContext(ctx, `UPDATE transfer_batches SET finished_at=? WHERE id=?`, b.FinishedAt, b.ID)
			if err != nil {
				return nil, err
			}
		}
		if b.State == "cancelled" && pending > 0 {
			b.State = "cancel_pending"
		}
		if b.State != "paused" && b.State != "cancelled" && b.State != "cancel_pending" {
			b.State = "running"
			if scanning {
				b.State = "scanning"
			}
			if pending > 0 && !runnable {
				b.State = waiting
			}
			if pending == 0 {
				b.State = "done"
				if b.Failed > 0 {
					b.State = "failed"
					if b.Completed > 0 || b.Directories > 0 {
						b.State = "partial"
					}
				}
				if b.Skipped > 0 && b.Failed == 0 {
					b.State = "done_with_skips"
				}
				if b.Completed == 0 && b.Directories == 0 && b.Skipped > 0 && b.Failed == 0 {
					b.State = "all_skipped"
				}
			}
		}
		if b.Skipped > 0 {
			err = s.read.QueryRowContext(ctx, `SELECT count(*) FROM transfer_tasks WHERE batch_id=? AND state='skipped' AND error=?`, b.ID, client.PrivateTooLargeReason).Scan(&b.Oversized)
			if err != nil {
				return nil, err
			}
		}
		details, err := s.read.QueryContext(ctx, `SELECT id,payload,error FROM transfer_tasks WHERE batch_id=? AND state='skipped' ORDER BY id LIMIT 100`, b.ID)
		if err != nil {
			return nil, err
		}
		for details.Next() {
			var id int
			var raw []byte
			var reason string
			if err := details.Scan(&id, &raw, &reason); err != nil {
				details.Close()
				return nil, err
			}
			var p durablePayload
			if err := s.decode(raw, &p); errors.Is(err, vault.ErrLocked) {
				p.Path = "Private item"
			} else if err != nil {
				details.Close()
				return nil, err
			}
			private = private || p.Private
			b.SkippedItems = append(b.SkippedItems, SkippedItem{Path: p.Path, Reason: reason, ID: id, Unencrypted: reason == client.PrivateTooLargeReason})
		}
		err = details.Err()
		details.Close()
		if err != nil {
			return nil, err
		}
		if pending == 0 && !private {
			s.settledMu.Lock()
			if s.settledGen == gen {
				if s.settled == nil {
					s.settled = map[int]settledBatch{}
				}
				view := *b
				view.SkippedItems = slices.Clone(b.SkippedItems)
				s.settled[b.ID] = settledBatch{state: stored, finished: b.FinishedAt, view: view}
			}
			s.settledMu.Unlock()
		}
	}
	return batches, nil
}
func taskName(path string) string { return filepath.Base(path) }

func (s *durableStore) encode(p durablePayload) ([]byte, error) {
	if !p.Private {
		return json.Marshal(p)
	}
	if s.key == nil {
		return nil, vault.ErrLocked
	}
	k, err := s.key(p.SealedScope)
	if err != nil {
		return nil, err
	}
	defer clear(k[:])
	p.Sealed = nil
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	return json.Marshal(durablePayload{Private: true, SealedScope: p.SealedScope, Pruned: p.Pruned, Sealed: vault.Seal(k, raw, []byte("serversend-private-queue-v1"))})
}
func (s *durableStore) decode(raw []byte, p *durablePayload, keys ...*vault.Key) error {
	if err := json.Unmarshal(raw, p); err != nil {
		return err
	}
	if !p.Private {
		return nil
	}
	if s.key == nil {
		return vault.ErrLocked
	}
	k, err := s.key(p.SealedScope)
	if err != nil {
		return err
	}
	defer clear(k[:])
	plain, err := vault.Open(k, p.Sealed, []byte("serversend-private-queue-v1"))
	if err != nil {
		return err
	}
	defer clear(plain)
	err = json.Unmarshal(plain, p)
	if err == nil && len(keys) > 0 {
		*keys[0] = k
	}
	return err
}
