package transfer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/sqlite"
)

// Queue maintenance keeps desktop.sqlite from growing without bound. Every
// step is one short transaction, so transfers are never held up for long.
const (
	// retention is how long a job is kept after its last task ended.
	retention           = 30 * 24 * time.Hour
	maintenanceDelay    = 30 * time.Second // after launch
	maintenanceInterval = 6 * time.Hour
	pruneWindow         = 2000    // task IDs examined by a step
	pruneRows           = 64      // payloads rewritten by a step
	pruneBytes          = 4 << 20 // payload bytes read by a step
	expireRows          = 500     // tasks deleted by a step
	reclaimPages        = 1024    // free pages returned by a step, and left unreclaimed
)

// A task in one of these states is not claimed until the user retries it.
const terminalStates = `('done','skipped','failed','cancelled')`

const prunedUpload = `{"Pruned":true}`

// pruned returns the payload a done task still needs. Nothing reads a done
// upload or folder scan again. A repeated restore discovery compares a done
// download's path, kind and version (insertTask); private ones stay sealed.
func (s *durableStore) pruned(t durableTask) ([]byte, error) {
	if t.Kind != "download" && t.Kind != "scan_restore" {
		return []byte(prunedUpload), nil
	}
	p := t.Payload
	return s.seal(durablePayload{Pruned: true, Private: p.Private, SealedScope: p.SealedScope, Path: p.Path, Entry: api.CatalogEntry{Kind: p.Entry.Kind, HeadVersionID: p.Entry.HeadVersionID}}, t.secret)
}

// replacePayload stores a task's smaller payload by deleting and reinserting
// its row. SQLite merges and frees table pages only on delete, so an update
// in place would leave the pages the old payload filled mostly empty for good.
func replacePayload(ctx context.Context, tx *sql.Tx, id int, payload []byte) error {
	const columns = `id,batch_id,source_key,target_key,kind,name,state,done,total,error,retry_at,attempts`
	var batch, done, total, retry, attempts int64
	var source, kind, name, state, msg string
	var target sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT `+columns+` FROM transfer_tasks WHERE id=?`, id).Scan(&id, &batch, &source, &target, &kind, &name, &state, &done, &total, &msg, &retry, &attempts); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM transfer_tasks WHERE id=?`, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO transfer_tasks(`+columns+`,payload) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, batch, source, target, kind, name, state, done, total, msg, retry, attempts, payload)
	return err
}

// pruneStep shrinks done tasks with IDs after the given one that still hold
// their full payload, such as those finished by an earlier version. It returns
// where the next step starts and whether any tasks remain.
func (s *durableStore) pruneStep(ctx context.Context, after int) (int, bool, error) {
	defer s.forget()
	next, last := after, 0
	err := sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(id),0) FROM transfer_tasks`).Scan(&last); err != nil {
			return err
		}
		next = min(after+pruneWindow, last)
		rows, err := tx.QueryContext(ctx, `SELECT id,length(payload) FROM transfer_tasks WHERE id>? AND id<=? AND state='done' AND coalesce(json_extract(payload,'$.Pruned'),0)=0 ORDER BY id LIMIT ?`, after, next, pruneRows+1)
		if err != nil {
			return err
		}
		var ids []int
		var bytes int64
		for rows.Next() {
			var id int
			var size int64
			if err := rows.Scan(&id, &size); err != nil {
				rows.Close()
				return err
			}
			if bytes += size; len(ids) == pruneRows || (len(ids) > 0 && bytes > pruneBytes) {
				next = ids[len(ids)-1] // the rest of the window waits for the next step
				break
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, id := range ids {
			var t durableTask
			var raw []byte
			if err := tx.QueryRowContext(ctx, `SELECT kind,payload FROM transfer_tasks WHERE id=?`, id).Scan(&t.Kind, &raw); err != nil {
				return err
			}
			if t.Kind == "download" || t.Kind == "scan_restore" {
				// A locked or unreadable private payload is left for a later pass.
				if s.decode(raw, &t.Payload, &t.secret) != nil {
					continue
				}
			}
			payload, err := s.pruned(t)
			clear(t.secret[:])
			if err != nil {
				continue
			}
			if err := replacePayload(ctx, tx, id, payload); err != nil {
				return err
			}
		}
		return nil
	})
	return next, next < last, err
}

// stampFinished starts the retention period of jobs whose tasks have all
// ended. Listing a job does the same, but only reaches the latest hundred.
func (s *durableStore) stampFinished(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE transfer_batches SET finished_at=? WHERE finished_at=0 AND NOT EXISTS(SELECT 1 FROM transfer_tasks WHERE batch_id=transfer_batches.id AND state NOT IN `+terminalStates+`)`, now.UnixMilli())
	return err
}

// expireStep deletes up to expireRows tasks of one job that finished more than
// the retention period ago, then the job itself, and reports whether it found
// such a job. Jobs with any unfinished task are kept whatever their age.
func (s *durableStore) expireStep(ctx context.Context, now time.Time) (bool, error) {
	defer s.forget()
	var staged []int
	found := false
	err := sqlite.Write(ctx, s.db, func(tx *sql.Tx) error {
		var batch int
		err := tx.QueryRowContext(ctx, `SELECT id FROM transfer_batches WHERE finished_at>0 AND finished_at<? AND NOT EXISTS(SELECT 1 FROM transfer_tasks WHERE batch_id=transfer_batches.id AND state NOT IN `+terminalStates+`) ORDER BY id LIMIT 1`, now.Add(-retention).UnixMilli()).Scan(&batch)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		found = true
		rows, err := tx.QueryContext(ctx, `SELECT id,state FROM transfer_tasks WHERE batch_id=? LIMIT ?`, batch, expireRows)
		if err != nil {
			return err
		}
		var ids []int
		for rows.Next() {
			var id int
			var state string
			if err := rows.Scan(&id, &state); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
			if state != "done" {
				staged = append(staged, id)
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM transfer_tasks WHERE id=?`, id); err != nil {
				return err
			}
		}
		if len(ids) < expireRows {
			_, err = tx.ExecContext(ctx, `DELETE FROM transfer_batches WHERE id=?`, batch)
		}
		return err
	})
	if err != nil {
		return false, err
	}
	// A failed or cancelled private upload may have left its staged ciphertext.
	for _, id := range staged {
		_ = os.Remove(filepath.Join(s.dir, "private-staging", strconv.Itoa(id)))
	}
	return found, nil
}

// reclaimStep returns free pages to the filesystem and reports whether more
// remain. A database created before incremental auto-vacuum is converted by one
// VACUUM, which blocks the queue while it copies the live rows; it waits until
// at least a quarter of the file is free and the disk has room for the copy.
func (s *durableStore) reclaimStep(ctx context.Context) (bool, error) {
	var mode, free, pages, size int64
	for pragma, value := range map[string]*int64{"auto_vacuum": &mode, "freelist_count": &free, "page_count": &pages, "page_size": &size} {
		if err := s.db.QueryRowContext(ctx, `PRAGMA `+pragma).Scan(value); err != nil {
			return false, err
		}
	}
	if free < reclaimPages {
		return false, nil
	}
	if mode == 2 {
		// The statement frees one page for each row it returns.
		rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, reclaimPages))
		if err != nil {
			return false, err
		}
		for rows.Next() {
		}
		return true, errors.Join(rows.Err(), rows.Close())
	}
	live := (pages - free) * size
	if available, known := freeDiskBytes(s.dir); free*4 < pages || (known && available < 2*live+64<<20) {
		return false, nil
	}
	conn, err := s.db.Conn(ctx) // the mode applies to the connection that vacuums
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); err == nil {
		_, err = conn.ExecContext(ctx, `VACUUM`)
	}
	return false, err
}

// maintain runs one full pass, pausing after each step for as long as it took
// so queue work is interleaved. An interrupted pass starts again next time.
func (s *durableStore) maintain(ctx context.Context) error {
	pace := func(step func() (bool, error)) error {
		for {
			start := time.Now()
			more, err := step()
			if err != nil || !more {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(max(time.Since(start), 5*time.Millisecond)):
			}
		}
	}
	after := 0
	err := pace(func() (more bool, err error) {
		after, more, err = s.pruneStep(ctx, after)
		return
	})
	now := time.Now()
	err = errors.Join(err, s.stampFinished(ctx, now),
		pace(func() (bool, error) { return s.expireStep(ctx, now) }),
		pace(func() (bool, error) { return s.reclaimStep(ctx) }))
	// Truncating the log also truncates the database file after a vacuum.
	return errors.Join(err, s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(new(int), new(int), new(int)))
}

// maintain runs shortly after launch, once startup work has settled, and then
// periodically. A failed pass is retried by the next one.
func (q *durableQueue) maintain() {
	defer q.wg.Done()
	ctx := q.manager.base()
	wait := maintenanceDelay
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		_ = q.store.maintain(ctx)
		wait = maintenanceInterval
	}
}
