package transfer

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/vault"
)

// legacyDone marks tasks done with the full payload an earlier version kept.
func legacyDone(t *testing.T, s *durableStore, filter string, p durablePayload) {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE transfer_tasks SET state='done',done=total,payload=? WHERE `+filter, raw); err != nil {
		t.Fatal(err)
	}
}

func pruneAll(t *testing.T, s *durableStore) (steps int) {
	t.Helper()
	for after, more := 0, true; more; steps++ {
		var err error
		if after, more, err = s.pruneStep(t.Context(), after); err != nil {
			t.Fatal(err)
		}
	}
	return steps
}

func payloadBytes(t *testing.T, s *durableStore, filter string) (n int64) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT coalesce(max(length(payload)),0) FROM transfer_tasks WHERE ` + filter).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func databaseBytes(t *testing.T, s *durableStore) int64 {
	t.Helper()
	if err := s.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(new(int), new(int), new(int)); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(s.dir, "desktop.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func TestDonePayloadShrinksKeepingRescansAndSummaries(t *testing.T) {
	s, scope := queueFixture(t)
	big := &client.UploadCheckpoint{UploadID: protocol.ID(strings.Repeat("a", 32))}
	entry := api.CatalogEntry{ID: protocol.ID(strings.Repeat("b", 32)), Kind: api.File, HeadVersionID: protocol.ID(strings.Repeat("c", 32))}
	restore := filepath.Join(t.TempDir(), "restored")
	file := func(name string) durableTask {
		return durableTask{Kind: "upload", Name: name, Total: 5, Payload: durablePayload{Path: "/tree/" + name, Upload: big, Root: strings.Repeat("r", 4000)}}
	}
	batch, err := s.create(t.Context(), scope, "tree", []durableTask{
		{Kind: "scan_upload", Name: "tree", Payload: durablePayload{Path: "/tree"}},
		file("old"), file("new"), file("failed"), file("waiting"),
		{Kind: "scan_restore", Name: "folder", Payload: durablePayload{Path: restore + "-folder", Entry: api.CatalogEntry{ID: protocol.ID(strings.Repeat("d", 32)), Kind: api.Directory}}},
		{Kind: "download", Name: "restored", Payload: durablePayload{Path: restore, Root: strings.Repeat("r", 4000), Entry: entry}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan, err := s.claim(t.Context(), scope)
	if err != nil || scan.Kind != "scan_upload" {
		t.Fatal(scan.Kind, err)
	}
	// One file finishes now; the others were left by an earlier version.
	fresh, err := s.claim(t.Context(), scope, scan.ID)
	if err != nil || fresh.Name != "old" {
		t.Fatal(fresh.Name, err)
	}
	if err = s.finish(t.Context(), fresh, "done", "", 0); err != nil {
		t.Fatal(err)
	}
	if n := payloadBytes(t, s, `name='old'`); n != int64(len(prunedUpload)) {
		t.Fatalf("finished payload kept %d bytes", n)
	}
	legacyDone(t, s, `name='new'`, file("new").Payload)
	legacyDone(t, s, `name='restored'`, durablePayload{Path: restore, Root: strings.Repeat("r", 4000), Entry: entry, DownloadReady: true})
	for name, state := range map[string]string{"failed": "failed", "waiting": "retry_scheduled"} {
		if _, err = s.db.Exec(`UPDATE transfer_tasks SET state=? WHERE name=?`, state, name); err != nil {
			t.Fatal(err)
		}
	}
	batches, err := s.batches(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	items, err := s.items(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	retryable := payloadBytes(t, s, `state IN ('failed','retry_scheduled')`)
	pruneAll(t, s)
	if n := payloadBytes(t, s, `state='done' AND kind='upload'`); n != int64(len(prunedUpload)) {
		t.Fatalf("done upload kept %d bytes", n)
	}
	if n := payloadBytes(t, s, `state='done'`); n > 1024 {
		t.Fatalf("done download kept %d bytes", n)
	}
	if payloadBytes(t, s, `state IN ('failed','retry_scheduled')`) != retryable {
		t.Fatal("retryable payload changed")
	}
	if after, e := s.batches(t.Context(), scope); e != nil || !reflect.DeepEqual(after, batches) {
		t.Fatalf("job summary changed: %v\n%+v\n%+v", e, batches, after)
	}
	if after, e := s.items(t.Context(), scope); e != nil || !reflect.DeepEqual(after, items) {
		t.Fatalf("items changed: %v", e)
	}
	// Rediscovery must neither duplicate nor requeue the finished files.
	if err = s.children(t.Context(), scan, []durableTask{file("old"), file("new"), file("added")}); err != nil {
		t.Fatal(err)
	}
	var total, queued int
	if err = s.db.QueryRow(`SELECT count(*),count(*) FILTER (WHERE state='queued' AND kind='upload') FROM transfer_tasks WHERE batch_id=?`, batch).Scan(&total, &queued); err != nil || total != 8 || queued != 1 {
		t.Fatalf("rescan total=%d queued=%d %v", total, queued, err)
	}
	var folder durableTask
	for folder.Kind != "scan_restore" {
		if folder, err = s.claim(t.Context(), scope, scan.ID); err != nil {
			t.Fatal(err)
		}
	}
	again := durableTask{Kind: "download", Name: "restored", Payload: durablePayload{Path: restore, Entry: entry}}
	if err = s.children(t.Context(), folder, []durableTask{again}); err != nil {
		t.Fatal("unchanged restore rediscovery", err)
	}
	again.Payload.Entry.HeadVersionID = protocol.ID(strings.Repeat("e", 32))
	if err = s.children(t.Context(), folder, []durableTask{again}); err == nil {
		t.Fatal("changed version was not noticed after pruning")
	}
}

func TestPruneStepIsBoundedAndResumes(t *testing.T) {
	s, scope := queueFixture(t)
	tasks := make([]durableTask, 3*pruneRows)
	for i := range tasks {
		tasks[i] = durableTask{Kind: "upload", Name: strconv.Itoa(i), Payload: durablePayload{Path: strconv.Itoa(i)}}
	}
	if _, err := s.create(t.Context(), scope, "many", tasks); err != nil {
		t.Fatal(err)
	}
	legacyDone(t, s, `id>1`, durablePayload{Path: strings.Repeat("p", 2000)})
	remaining := func() (n int) {
		if err := s.db.QueryRow(`SELECT count(*) FROM transfer_tasks WHERE state='done' AND length(payload)>100`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	next, more, err := s.pruneStep(t.Context(), 0)
	if err != nil || !more || next != pruneRows+1 || remaining() != 2*pruneRows-1 {
		t.Fatalf("first step next=%d more=%v left=%d %v", next, more, remaining(), err)
	}
	// One oversized payload is still handled, alone.
	legacyDone(t, s, `id=`+strconv.Itoa(next+1), durablePayload{Path: strings.Repeat("p", pruneBytes)})
	if after, _, err := s.pruneStep(t.Context(), next); err != nil || after != next+1 {
		t.Fatalf("byte budget ignored: %d %v", after, err)
	}
	// A new pass, as after a restart, skips what is already pruned.
	if steps := pruneAll(t, s); steps < 2 || remaining() != 0 {
		t.Fatalf("steps=%d left=%d", steps, remaining())
	}
	if n := payloadBytes(t, s, `id=1`); n < 20 {
		t.Fatal("queued payload pruned")
	}
}

func TestRetentionDeletesOnlyFinishedOldJobs(t *testing.T) {
	s, scope := queueFixture(t)
	old := time.Now().Add(-retention - time.Hour).UnixMilli()
	job := func(name string, finished int64, states ...string) int {
		t.Helper()
		tasks := make([]durableTask, len(states))
		for i := range tasks {
			tasks[i] = durableTask{Kind: "upload", Name: name, Total: 3, Payload: durablePayload{Path: strconv.Itoa(i)}}
		}
		id, err := s.create(t.Context(), scope, name, tasks)
		if err != nil {
			t.Fatal(err)
		}
		for i, state := range states {
			if _, err = s.db.Exec(`UPDATE transfer_tasks SET state=? WHERE batch_id=? AND source_key=?`, state, id, strconv.Itoa(i)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = s.db.Exec(`UPDATE transfer_batches SET finished_at=? WHERE id=?`, finished, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	large := make([]string, expireRows+10)
	for i := range large {
		large[i] = "done"
	}
	expired := []int{job("large", old, large...), job("ended", old, "done", "skipped", "failed", "cancelled")}
	kept := []int{
		job("recent", time.Now().Add(-time.Hour).UnixMilli(), "done"),
		job("unstamped", 0, "done", "failed"),
		job("running", 0, "done", "queued"),
	}
	// An old stamp does not make unfinished work eligible.
	for _, state := range []string{"queued", "active", "paused", "retry_scheduled", "waiting_network", "waiting_authentication", "waiting_capacity", "cancel_pending", "cancelling"} {
		kept = append(kept, job(state, old, "done", "failed", state))
	}
	var failed int
	if err := s.db.QueryRow(`SELECT id FROM transfer_tasks WHERE batch_id=? AND state='failed'`, expired[1]).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(s.dir, "private-staging", strconv.Itoa(failed))
	if err := errors.Join(os.MkdirAll(filepath.Dir(stage), 0700), os.WriteFile(stage, []byte("ciphertext"), 0600)); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.stampFinished(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	before, err := s.batches(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if found, err := s.expireStep(t.Context(), now); err != nil || !found || count(`SELECT count(*) FROM transfer_tasks WHERE batch_id=?`, expired[0]) != 10 {
		t.Fatalf("first step is not bounded: %v %v", found, err)
	}
	steps := 1
	for found := true; found; steps++ {
		if found, err = s.expireStep(t.Context(), now); err != nil {
			t.Fatal(err)
		}
	}
	if steps != 4 { // two for the large job, one for the other, one finding nothing
		t.Fatalf("steps=%d", steps)
	}
	for _, id := range expired {
		if count(`SELECT (SELECT count(*) FROM transfer_batches WHERE id=?)+(SELECT count(*) FROM transfer_tasks WHERE batch_id=?)`, id, id) != 0 {
			t.Fatal("expired job retained", id)
		}
	}
	if _, err = os.Stat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("staged ciphertext of a deleted task retained", err)
	}
	after, err := s.batches(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	summaries := map[int]Batch{}
	for _, b := range before {
		summaries[b.ID] = b
	}
	if len(after) != len(kept) {
		t.Fatalf("retained %d jobs, want %d", len(after), len(kept))
	}
	for _, b := range after {
		if want := summaries[b.ID]; !reflect.DeepEqual(b, want) {
			t.Fatalf("retained summary changed:\n%+v\n%+v", want, b)
		}
	}
	if stamped := count(`SELECT finished_at FROM transfer_batches WHERE id=?`, kept[1]); int64(stamped) != now.UnixMilli() {
		t.Fatal("finished job was not stamped")
	}
	if count(`SELECT finished_at FROM transfer_batches WHERE id=?`, kept[2]) != 0 {
		t.Fatal("running job stamped as finished")
	}
	// Retrying one item of a finished job restarts its retention period.
	retry := job("retry", old, "failed")
	if err = s.control(t.Context(), scope, count(`SELECT id FROM transfer_tasks WHERE batch_id=?`, retry), false, "retry"); err != nil {
		t.Fatal(err)
	}
	task, err := s.claim(t.Context(), scope)
	for err == nil && task.BatchID != retry {
		task, err = s.claim(t.Context(), scope)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err = errors.Join(s.finish(t.Context(), task, "done", "", 0), s.stampFinished(t.Context(), now)); err != nil {
		t.Fatal(err)
	}
	if found, err := s.expireStep(t.Context(), now); err != nil || found {
		t.Fatal("retried job expired at once", found, err)
	}
	// New IDs never reuse a deleted job's or task's.
	if id := job("later", 0, "queued"); id <= retry {
		t.Fatal("job ID reused", id)
	}
}

func TestPrivateDonePayloadsStaySealedOrEmpty(t *testing.T) {
	s, scope := queueFixture(t)
	k := vault.RandomKey()
	locked := false
	s.key = func(want protocol.Scope) (vault.Key, error) {
		if locked || want != scope {
			return vault.Key{}, vault.ErrLocked
		}
		return k, nil
	}
	entry := func(id string) api.CatalogEntry {
		return api.CatalogEntry{ID: protocol.ID(strings.Repeat(id, 32)), Kind: api.File, Mode: protocol.Private, HeadVersionID: protocol.ID(strings.Repeat("c", 32))}
	}
	root := t.TempDir()
	private := func(kind, name string, e api.CatalogEntry) durableTask {
		return durableTask{Kind: kind, Payload: durablePayload{Private: true, SealedScope: scope, Path: filepath.Join(root, "secret-path-canary-"+name), Root: strings.Repeat("r", 3000), Entry: e}}
	}
	_, err := s.create(t.Context(), scope, "private", []durableTask{
		private("upload", "up", api.CatalogEntry{}), private("download", "now", entry("a")), private("download", "legacy", entry("b")),
		private("scan_restore", "folder", api.CatalogEntry{ID: protocol.ID(strings.Repeat("d", 32)), Kind: api.Directory, Mode: protocol.Private}),
	})
	if err != nil {
		t.Fatal(err)
	}
	var legacy []byte
	if err = s.db.QueryRow(`SELECT payload FROM transfer_tasks WHERE id=3`).Scan(&legacy); err != nil {
		t.Fatal(err)
	}
	// The vault may lock between a task's claim and its outcome.
	var tasks []durableTask
	for range 3 {
		task, err := s.claim(t.Context(), scope, 3)
		if err != nil {
			t.Fatal(err)
		}
		tasks = append(tasks, task)
	}
	locked = true
	for _, task := range tasks[:2] {
		if err = s.finish(t.Context(), task, "done", "", 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.db.Exec(`UPDATE transfer_tasks SET state='done',payload=? WHERE id=3`, legacy); err != nil {
		t.Fatal(err)
	}
	if n := payloadBytes(t, s, `id=1`); n != int64(len(prunedUpload)) {
		t.Fatalf("private upload kept %d bytes", n)
	}
	if now, old := payloadBytes(t, s, `id=2`), int64(len(legacy)); now >= old/2 {
		t.Fatalf("private download kept %d of %d bytes", now, old)
	}
	pruneAll(t, s)
	if payloadBytes(t, s, `id=3`) != int64(len(legacy)) {
		t.Fatal("locked private payload was rewritten")
	}
	if items, err := s.items(t.Context(), scope); err != nil || len(items) != 4 {
		t.Fatal("locked listing", err)
	}
	locked = false
	pruneAll(t, s)
	if now, old := payloadBytes(t, s, `id=3`), int64(len(legacy)); now >= old/2 {
		t.Fatalf("unlocked private payload kept %d of %d bytes", now, old)
	}
	for id, name := range map[int]string{2: "now", 3: "legacy"} {
		var raw []byte
		if err = s.db.QueryRow(`SELECT payload FROM transfer_tasks WHERE id=?`, id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var p durablePayload
		if bytes.Contains(raw, []byte("canary")) {
			t.Fatal("pruned private payload is plaintext")
		}
		if err = s.decode(raw, &p); err != nil || !p.Private || !p.Pruned || p.Path != filepath.Join(root, "secret-path-canary-"+name) || p.Root != "" {
			t.Fatalf("pruned private payload: %+v %v", p, err)
		}
	}
	if items, err := s.items(t.Context(), scope); err != nil || len(items) != 4 {
		t.Fatal("unlocked listing", err)
	}
	// Restore rediscovery still recognises the finished private download.
	again := private("download", "now", entry("a"))
	if err = s.children(t.Context(), tasks[2], []durableTask{again}); err != nil {
		t.Fatal(err)
	}
	again.Payload.Entry.HeadVersionID = protocol.ID(strings.Repeat("e", 32))
	if err = s.children(t.Context(), tasks[2], []durableTask{again}); err == nil {
		t.Fatal("changed private version was not noticed after pruning")
	}
	var n int
	if err = s.db.QueryRow(`SELECT count(*) FROM transfer_tasks`).Scan(&n); err != nil || n != 4 {
		t.Fatal("private rediscovery duplicated work", n, err)
	}
}

func TestMaintenanceShrinksDatabaseFile(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		s, scope := queueFixture(t)
		if legacy { // created before incremental auto-vacuum
			if _, err := s.db.Exec(`PRAGMA auto_vacuum=NONE; VACUUM`); err != nil {
				t.Fatal(err)
			}
		}
		var mode int
		if err := s.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil || (mode == 2) == legacy {
			t.Fatalf("legacy=%v auto_vacuum=%d %v", legacy, mode, err)
		}
		tasks := make([]durableTask, 400)
		for i := range tasks {
			tasks[i] = durableTask{Kind: "upload", Name: strconv.Itoa(i), Total: 1, Payload: durablePayload{Path: strconv.Itoa(i)}}
		}
		expired, err := s.create(t.Context(), scope, "expired", tasks)
		if err != nil {
			t.Fatal(err)
		}
		retained, err := s.create(t.Context(), scope, "retained", tasks)
		if err != nil {
			t.Fatal(err)
		}
		legacyDone(t, s, `id>0`, durablePayload{Path: strings.Repeat("p", 20000)})
		if _, err = s.db.Exec(`UPDATE transfer_batches SET finished_at=? WHERE id=?`, time.Now().Add(-retention-time.Hour).UnixMilli(), expired); err != nil {
			t.Fatal(err)
		}
		before := databaseBytes(t, s)
		summaries, err := s.batches(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.maintain(t.Context()); err != nil {
			t.Fatal(err)
		}
		after := databaseBytes(t, s)
		// Under reclaimPages of free space may stay in the file.
		if before < 12<<20 || after > before/3 {
			t.Fatalf("legacy=%v database %d -> %d bytes", legacy, before, after)
		}
		if err = s.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode != 2 {
			t.Fatalf("legacy=%v auto_vacuum=%d %v", legacy, mode, err)
		}
		var check string
		if err = s.db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
			t.Fatal(check, err)
		}
		left, err := s.batches(t.Context(), scope)
		if err != nil || len(left) != 1 || left[0].ID != retained || !reflect.DeepEqual(left[0], summaries[0]) {
			t.Fatalf("legacy=%v retained summary: %v %+v", legacy, err, left)
		}
		if _, err = s.claim(t.Context(), scope); !errors.Is(err, sql.ErrNoRows) {
			t.Fatal("finished work became claimable", err)
		}
	}
}
