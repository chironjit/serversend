package transfer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chironjit/serversend/shared/protocol"
)

func queueFixture(t *testing.T) (*durableStore, protocol.Scope) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := openDurable(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.close() })
	return store, protocol.Scope{ServerID: "11111111111111111111111111111111", AccountID: "22222222222222222222222222222222"}
}
func TestDurableSchedulerFairnessWaitsAndScope(t *testing.T) {
	s, scope := queueFixture(t)
	tasks := []durableTask{{Kind: "upload", Name: "a", Payload: durablePayload{Path: "a"}}, {Kind: "upload", Name: "b", Payload: durablePayload{Path: "b"}}}
	first, err := s.create(t.Context(), scope, "first", tasks)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.create(t.Context(), scope, "second", tasks)
	if err != nil {
		t.Fatal(err)
	}
	one, err := s.claim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.claim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if one.BatchID != first || two.BatchID != second {
		t.Fatalf("scheduler monopolized one batch: %d %d", one.BatchID, two.BatchID)
	}
	if err := s.finish(t.Context(), one, "waiting_network", "offline", time.Now().Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	other := scope
	other.AccountID = "33333333333333333333333333333333"
	if _, err := s.claim(t.Context(), other); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-account claim: %v", err)
	}
	if err := s.control(t.Context(), other, second, true, "cancel"); err == nil {
		t.Fatal("wrong-account control accepted")
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM transfer_tasks WHERE id=?`, two.ID).Scan(&state); err != nil || state != "active" {
		t.Fatalf("cross-account control changed task: %s %v", state, err)
	}
	// A resumed task that still has an interrupted old worker is excluded until
	// that worker has returned, without holding up another eligible task.
	if err := s.control(t.Context(), scope, two.ID, false, "pause"); err != nil {
		t.Fatal(err)
	}
	if err := s.control(t.Context(), scope, two.ID, false, "resume"); err != nil {
		t.Fatal(err)
	}
	next, err := s.claim(t.Context(), scope, two.ID)
	if err != nil {
		t.Fatal(err)
	}
	if next.ID == two.ID || next.ID == one.ID {
		t.Fatal("claimed interrupted or not-yet-due work")
	}
}
func TestDurableStateDecisionsWinLateAcknowledgements(t *testing.T) {
	for _, action := range []string{"pause", "cancel"} {
		t.Run(action, func(t *testing.T) {
			s, scope := queueFixture(t)
			batch, err := s.create(t.Context(), scope, "selection", []durableTask{{Kind: "upload", Name: "file", Payload: durablePayload{Path: "file"}}})
			if err != nil {
				t.Fatal(err)
			}
			task, err := s.claim(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.control(t.Context(), scope, batch, true, action); err != nil {
				t.Fatal(err)
			}
			task.Done, task.Total = 4096, 8192
			if err := s.save(t.Context(), task); err != nil {
				t.Fatal(err)
			}
			if err := s.finish(t.Context(), task, "done", "", 0); err != nil {
				t.Fatal(err)
			}
			items, err := s.items(t.Context(), scope)
			if err != nil {
				t.Fatal(err)
			}
			want := "paused"
			if action == "cancel" {
				want = "cancel_pending"
			}
			if len(items) != 1 || items[0].State != want || items[0].Done != 4096 {
				t.Fatalf("late ack undid decision: %+v", items)
			}
		})
	}
}
func TestDurableQueueBoundedViewAndIdempotentDiscovery(t *testing.T) {
	s, scope := queueFixture(t)
	batch, err := s.create(t.Context(), scope, "large", []durableTask{{Kind: "scan_upload", Name: "root", Payload: durablePayload{Path: "root"}}})
	if err != nil {
		t.Fatal(err)
	}
	parent, err := s.claim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	children := make([]durableTask, 128)
	for page := 0; page < 10; page++ {
		for i := range children {
			path := fmt.Sprintf("root/%05d", page*128+i)
			children[i] = durableTask{Kind: "upload", Name: filepath.Base(path), Payload: durablePayload{Path: path}}
		}
		if err := s.children(t.Context(), parent, children); err != nil {
			t.Fatal(err)
		}
		if err := s.children(t.Context(), parent, children); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM transfer_tasks WHERE batch_id=?`, batch).Scan(&count); err != nil || count != 1281 {
		t.Fatalf("discovery count=%d err=%v", count, err)
	}
	items, err := s.items(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 200 {
		t.Fatalf("view unbounded: %d", len(items))
	}
	found := false
	for _, item := range items {
		if item.ID == parent.ID {
			found = true
		}
	}
	if !found {
		t.Fatal("active older task hidden behind recent queued work")
	}
	summaries, err := s.batches(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(summaries) != 1 || summaries[0].Files != 1280 {
		t.Fatalf("incomplete total: %+v", summaries)
	}
}
func TestBandwidthChangeUnblocksActiveThrottle(t *testing.T) {
	s, scope := queueFixture(t)
	_ = scope
	q := &durableQueue{store: s, bandwidth: 1, rateChanged: make(chan struct{})}
	m := &Manager{ctx: t.Context(), durable: q}
	q.manager = m
	done := make(chan struct{})
	go func() { q.throttle(t.Context(), 4096); close(done) }()
	time.Sleep(20 * time.Millisecond)
	if err := m.SetBandwidth(0); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("bandwidth control did not release old reservation")
	}
	var got int64
	if err := s.db.QueryRow(`SELECT value FROM transfer_preferences WHERE key='bandwidth'`).Scan(&got); err != nil || got != 0 {
		t.Fatalf("bandwidth not durable: %d %v", got, err)
	}
}

func TestSlowWindowPendingMapIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	received := make(chan int, 2)
	emit := coalesce(ctx, func(items []Item) { <-release; received <- len(items) })
	emit(Item{ID: 1})
	time.Sleep(20 * time.Millisecond)
	for i := 2; i < 10000; i++ {
		emit(Item{ID: i})
	}
	close(release)
	<-received
	if n := <-received; n > 200 {
		t.Fatalf("pending events unbounded: %d", n)
	}
}

func TestProductionSchedulerPauseResumeAndSkippedReservationRelease(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprint(skip), func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(root, "config")
			if err := os.Mkdir(config, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "source")
			if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 8192), 0600); err != nil {
				t.Fatal(err)
			}
			fixture := &durableUploadFixture{puts: map[int64]int{}, blockSecond: true, blocked: make(chan struct{})}
			server := httptest.NewUnstartedServer(http.HandlerFunc(fixture.handler))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			sum := sha256.Sum256(server.Certificate().Raw)
			c := durableFixtureClient(t, server.URL, hex.EncodeToString(sum[:]))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			m := &Manager{ctx: ctx, client: c, emit: func(Item) {}}
			if err := m.enableDurable(config); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); m.durable.wg.Wait(); <-m.durable.closed }()
			if err := m.Upload([]string{path}, ""); err != nil {
				t.Fatal(err)
			}
			select {
			case <-fixture.blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("scheduler did not run upload")
			}
			items := m.Transfers()
			if len(items) != 1 {
				t.Fatal(items)
			}
			id := items[0].ID
			if err := m.QueueAction(id, false, "pause"); err != nil {
				t.Fatal(err)
			}
			items = m.Transfers()
			if items[0].State != "paused" || items[0].Done != 4096 {
				t.Fatalf("pause checkpoint: %+v", items)
			}
			if skip {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("missing", path); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			}
			if err := m.QueueAction(id, false, "resume"); err != nil {
				t.Fatal(err)
			}
			want := "done"
			if skip {
				want = "skipped"
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				items = m.Transfers()
				// A skipped file leaves the file rows for the selection's summary.
				if skip && len(items) == 0 {
					if batches := m.Batches(); len(batches) == 1 && batches[0].Skipped == 1 && len(batches[0].SkippedReasons) == 1 {
						break
					}
				} else if !skip && items[0].State == want {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("resume outcome: %+v queue health=%s", items, m.QueueHealth())
				}
				time.Sleep(10 * time.Millisecond)
			}
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			if fixture.puts[0] != 1 {
				t.Fatalf("repeated acknowledged bytes: %v", fixture.puts)
			}
			if skip && fixture.state != protocol.UploadCancelled {
				t.Fatal("skipped resumed source retained reservation")
			}
		})
	}
}

func TestSecondQueueInitializationCannotRecoverActiveOwner(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := lockQueue(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	store, err := openDurable(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	scope := protocol.Scope{ServerID: "11111111111111111111111111111111", AccountID: "22222222222222222222222222222222"}
	if _, err := store.create(t.Context(), scope, "owned", []durableTask{{Kind: "upload", Name: "file", Payload: durablePayload{Path: "file"}}}); err != nil {
		t.Fatal(err)
	}
	task, err := store.claim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	m := &Manager{ctx: t.Context()}
	if err := m.enableDurable(dir); err == nil {
		t.Fatal("second process entered recovery before single-instance negotiation")
	}
	var state string
	if err := store.db.QueryRow(`SELECT state FROM transfer_tasks WHERE id=?`, task.ID).Scan(&state); err != nil || state != "active" {
		t.Fatalf("second startup reset owner state: %s %v", state, err)
	}
}
func TestDurableBatchDirection(t *testing.T) {
	s, scope := queueFixture(t)
	if _, err := s.create(t.Context(), scope, "up", []durableTask{{Kind: "upload", Name: "a", Payload: durablePayload{Path: "a"}}}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	restore := durableTask{Kind: "scan_restore", Name: "b", Payload: durablePayload{Path: filepath.Join(root, "b"), Root: root, Policy: "fail"}}
	restore.Payload.Entry.ID = "b"
	if _, err := s.create(t.Context(), scope, "down", []durableTask{restore}); err != nil {
		t.Fatal(err)
	}
	batches, err := s.batches(t.Context(), scope)
	if err != nil || len(batches) != 2 || batches[0].Direction != "download" || batches[1].Direction != "upload" {
		t.Fatalf("batches=%+v err=%v", batches, err)
	}
}

// A worker that claims a small upload takes the small uploads queued after it
// in the same job, within the group's file and byte limits, and nothing else.
func TestSmallUploadsAreClaimedTogether(t *testing.T) {
	s, scope := queueFixture(t)
	tasks := []durableTask{
		{Kind: "upload", Name: "lead", Total: 10, Payload: durablePayload{Path: "lead"}},
		{Kind: "upload", Name: "small", Total: 20, Payload: durablePayload{Path: "small"}},
		{Kind: "upload", Name: "large", Total: 2 << 20, Payload: durablePayload{Path: "large"}},
		{Kind: "scan_upload", Name: "folder", Payload: durablePayload{Path: "folder"}},
		{Kind: "upload", Name: "busy", Total: 5, Payload: durablePayload{Path: "busy"}},
		{Kind: "upload", Name: "half", Total: 1 << 20, Payload: durablePayload{Path: "half"}},
	}
	for i := range 8 {
		name := fmt.Sprintf("fill%d", i)
		tasks = append(tasks, durableTask{Kind: "upload", Name: name, Total: 1 << 20, Payload: durablePayload{Path: name}})
	}
	if _, err := s.create(t.Context(), scope, "job", tasks); err != nil {
		t.Fatal(err)
	}
	if _, err := s.create(t.Context(), scope, "other job", []durableTask{{Kind: "upload", Name: "elsewhere", Total: 1, Payload: durablePayload{Path: "elsewhere"}}}); err != nil {
		t.Fatal(err)
	}
	lead, err := s.claim(t.Context(), scope)
	if err != nil || lead.Name != "lead" || !smallUpload(lead) {
		t.Fatalf("lead: %+v %v", lead, err)
	}
	var busy int
	if err = s.db.QueryRow(`SELECT id FROM transfer_tasks WHERE name='busy'`).Scan(&busy); err != nil {
		t.Fatal(err)
	}
	group, err := s.claimSmall(t.Context(), lead, busy)
	if err != nil {
		t.Fatal(err)
	}
	names := ""
	for _, task := range group {
		names += task.Name + " "
	}
	// 30 bytes, then seven whole mebibytes fit under the eight-mebibyte limit.
	if names != "small half fill0 fill1 fill2 fill3 fill4 fill5 " {
		t.Fatalf("group: %s", names)
	}
	var active int
	if err = s.db.QueryRow(`SELECT count(*) FROM transfer_tasks WHERE state='active'`).Scan(&active); err != nil || active != len(group)+1 {
		t.Fatalf("active: %d %v", active, err)
	}
	next, err := s.claim(t.Context(), scope)
	if err != nil || next.Name != "elsewhere" {
		t.Fatalf("job fairness: %+v %v", next, err)
	}
}

// One task whose saved state cannot be read fails alone; the queue moves on.
func TestUnreadableTaskDoesNotBlockTheQueue(t *testing.T) {
	s, scope := queueFixture(t)
	if _, err := s.create(t.Context(), scope, "batch", []durableTask{{Kind: "upload", Name: "a", Payload: durablePayload{Path: "a"}}, {Kind: "upload", Name: "b", Payload: durablePayload{Path: "b"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE transfer_tasks SET payload=CAST('{' AS BLOB) WHERE name='a'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.claim(t.Context(), scope); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unreadable task: %v", err)
	}
	next, err := s.claim(t.Context(), scope)
	if err != nil || next.Name != "b" {
		t.Fatalf("queue stayed blocked: %+v %v", next, err)
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM transfer_tasks WHERE name='a'`).Scan(&state); err != nil || state != "failed" {
		t.Fatalf("unreadable task state %q %v", state, err)
	}
}

func TestFinishedJobViewIsRememberedUntilItChanges(t *testing.T) {
	s, scope := queueFixture(t)
	batch, err := s.create(t.Context(), scope, "job", []durableTask{{Kind: "upload", Name: "a", Payload: durablePayload{Path: "a"}}})
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.claim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	view := func() Batch {
		t.Helper()
		batches, err := s.batches(t.Context(), scope)
		if err != nil || len(batches) != 1 {
			t.Fatalf("batches: %v %+v", err, batches)
		}
		return batches[0]
	}
	if got := view(); got.State != "running" || len(s.settled) != 0 {
		t.Fatalf("running job remembered: %+v", got)
	}
	if err := s.finish(t.Context(), task, "failed", "refused", 0); err != nil {
		t.Fatal(err)
	}
	first := view()
	if first.State != "failed" || first.Failed != 1 || len(s.settled) != 1 {
		t.Fatalf("finished job not remembered: %+v", first)
	}
	// The remembered view is served without counting: a change made behind
	// the store's back is not seen.
	if _, err := s.db.Exec(`UPDATE transfer_tasks SET error='edited'`); err != nil {
		t.Fatal(err)
	}
	if got := view(); got.Error != "refused" || got.FinishedAt != first.FinishedAt {
		t.Fatalf("finished job counted again: %+v", got)
	}
	if err := s.control(t.Context(), scope, batch, true, "retry"); err != nil {
		t.Fatal(err)
	}
	if got := view(); got.State != "running" || got.Failed != 0 {
		t.Fatalf("retried job served from memory: %+v", got)
	}
}
