package database

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
)

// BatchFile is one single-chunk (or empty) file whose bytes are already
// durable at Source in the temporary area.
type BatchFile struct {
	Transfer
	Name     string
	Manifest []byte
	Chunk    *StoredChunk
	Source   string
	// ResolveTarget publishes the file as the next version of the visible
	// file called Name in its parent, when there is one. The caller has
	// checked that RetargetManifest renames exactly the manifest's file ID.
	ResolveTarget bool
	// Replay marks a file whose idempotency key was already recorded when
	// the caller looked, so it staged no bytes and Source is empty.
	Replay bool
}

// RetargetManifest returns manifest naming file ID to instead of from. Only
// the ID changes, so the length and every other byte are the client's.
func RetargetManifest(manifest []byte, from, to protocol.ID) []byte {
	return bytes.Replace(manifest, []byte(`"`+from+`"`), []byte(`"`+to+`"`), 1)
}

// BatchOutcome reports one file. Inserted is false when its staged bytes
// were not published (a replay or a refused file), so the caller removes them.
type BatchOutcome struct {
	Result   Transfer
	Err      error
	Inserted bool
}

// CommitBatch publishes files in one transaction, each as a committed upload
// with its version and catalog entry, exactly as Create, RecordChunk and
// CommitUpload would in sequence. A replayed key returns its recorded result.
// Refusals are per file; any other error rolls back the whole batch.
func (r *Repository) CommitBatch(ctx context.Context, account protocol.ID, files []BatchFile, capacity Capacity, now time.Time) ([]BatchOutcome, error) {
	var outcomes []BatchOutcome
	err := r.write(ctx, func(tx *sql.Tx) error {
		outcomes = make([]BatchOutcome, len(files))
		used := make(map[protocol.ID]bool, len(files))
		var total int64
		for _, file := range files {
			total += file.TransmittedBytes
		}
		if err := checkCapacity(ctx, tx, Transfer{AccountID: account, TransmittedBytes: total}, capacity); err != nil {
			return err
		}
		for i, file := range files {
			if _, err := tx.ExecContext(ctx, `SAVEPOINT batch_file`); err != nil {
				return err
			}
			result, inserted, err := commitBatchFile(ctx, tx, account, file, used, now)
			var refused api.Error
			if err != nil && !errors.As(err, &refused) {
				return err
			}
			if err != nil {
				if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO batch_file`); rollbackErr != nil {
					return rollbackErr
				}
			}
			if _, releaseErr := tx.ExecContext(ctx, `RELEASE batch_file`); releaseErr != nil {
				return releaseErr
			}
			outcomes[i] = BatchOutcome{Result: result, Err: err, Inserted: inserted}
		}
		return nil
	})
	return outcomes, err
}

// used holds the file IDs this request has published or replayed: results in
// one request name distinct files, also when the server chose the target.
func commitBatchFile(ctx context.Context, tx *sql.Tx, account protocol.ID, file BatchFile, used map[protocol.ID]bool, now time.Time) (Transfer, bool, error) {
	existing, err := scanTransfer(tx.QueryRowContext(ctx, `SELECT `+transferColumns+` FROM uploads WHERE account_id=? AND idempotency_key=? AND file_id IS NOT NULL`, account, file.IdempotencyKey))
	if err == nil {
		var recorded []byte
		if existing.State == protocol.UploadCommitted || existing.State == protocol.UploadConflicted {
			err = tx.QueryRowContext(ctx, `SELECT manifest FROM versions WHERE account_id=? AND file_id=? AND id=?`, account, existing.FileID, existing.VersionID).Scan(&recorded)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return Transfer{}, false, err
			}
		}
		// A replayed entry still carries its proposed file ID; the recorded
		// upload has the target that was resolved when it was published.
		sent := file.Manifest
		if file.ResolveTarget {
			sent, file.FileID = RetargetManifest(sent, file.FileID, existing.FileID), existing.FileID
		}
		if string(recorded) != string(sent) || existing.FileID != file.FileID || existing.VersionID != file.VersionID {
			return Transfer{}, false, api.Error{Code: api.Conflict, Message: "This idempotency key was already used for a different upload"}
		}
		used[existing.FileID] = true
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Transfer{}, false, err
	}
	if file.Replay {
		// Its upload was deleted since the caller looked: fail the batch, so
		// the retry stores the bytes this attempt dropped.
		return Transfer{}, false, errors.New("a replayed batch file is no longer recorded")
	}
	var found int
	if file.ParentID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM directories WHERE account_id=? AND id=?`, account, file.ParentID).Scan(&found); err != nil {
			return Transfer{}, false, err
		}
		if found != 1 {
			return Transfer{}, false, api.Error{Code: api.NotFound, Message: "Destination folder no longer exists"}
		}
	}
	if file.ResolveTarget {
		// Resolved and published in one transaction, so the head cannot change
		// in between: the file is replaced exactly as found.
		var target protocol.ID
		var head uint64
		err := tx.QueryRowContext(ctx, `SELECT id,head_revision FROM files WHERE account_id=? AND parent_id=? AND name=? AND hidden=0`, account, file.ParentID, file.Name).Scan(&target, &head)
		if err == nil {
			file.Manifest, file.FileID, file.ExpectedHead = RetargetManifest(file.Manifest, file.FileID, target), target, head
		} else if !errors.Is(err, sql.ErrNoRows) {
			return Transfer{}, false, err
		}
	}
	if used[file.FileID] {
		return Transfer{}, false, api.Error{Code: api.Conflict, Message: "Another file in this batch has the same destination"}
	}
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM directories WHERE account_id=?1 AND id=?2)+(SELECT count(*) FROM versions WHERE account_id=?1 AND file_id=?2 AND id=?3)`, account, file.FileID, file.VersionID).Scan(&found); err != nil {
		return Transfer{}, false, err
	}
	if found != 0 {
		return Transfer{}, false, api.Error{Code: api.Conflict, Message: "This file or version ID is already in use"}
	}
	t := file.Transfer
	t.AccountID, t.CreatedAt, t.ExpiresAt = account, now, now
	if err := publish(ctx, tx, &t, file.Name, file.Source, now); err != nil {
		return Transfer{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO uploads(account_id,id,state,mode,idempotency_key,expected_bytes,created_at,file_id,version_id,chunk_count,manifest_bytes,expected_head,expires_at,parent_id,result_catalog_revision,result_head_revision) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		account, t.ID, t.State, t.Mode, t.IdempotencyKey, t.TransmittedBytes, now.UnixMilli(), t.FileID, t.VersionID, t.ChunkCount, t.ManifestBytes, int64(t.ExpectedHead), now.UnixMilli(), t.ParentID, int64(t.CatalogRevision), int64(t.HeadRevision)); err != nil {
		return Transfer{}, false, err
	}
	if file.Chunk != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chunks(account_id,upload_id,chunk_index,byte_count,digest,byte_offset) VALUES(?,?,0,?,?,0)`, account, t.ID, file.Chunk.Bytes, file.Chunk.Digest); err != nil {
			return Transfer{}, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO versions(account_id,file_id,id,upload_id,manifest,total_bytes,created_at) VALUES(?,?,?,?,?,?,?)`, account, t.FileID, t.VersionID, t.ID, file.Manifest, t.TransmittedBytes, now.UnixMilli()); err != nil {
		return Transfer{}, false, err
	}
	used[t.FileID] = true
	return t, true, nil
}

// RecordedKeys reports which of an account's idempotency keys already name
// an upload.
func (r *Repository) RecordedKeys(ctx context.Context, account protocol.ID, keys []string) (map[string]bool, error) {
	query, err := r.read.PrepareContext(ctx, `SELECT count(*) FROM uploads WHERE account_id=? AND idempotency_key=? AND file_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	defer query.Close()
	recorded := map[string]bool{}
	for _, key := range keys {
		var found int
		if err := query.QueryRowContext(ctx, account, key).Scan(&found); err != nil {
			return nil, err
		}
		if found != 0 {
			recorded[key] = true
		}
	}
	return recorded, nil
}
