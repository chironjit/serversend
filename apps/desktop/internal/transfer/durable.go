package transfer

import (
	"context"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"github.com/chironjit/serversend/shared/vault"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/source"
)

type activeDurable struct {
	scope      protocol.Scope
	private    bool
	batch      int
	cancel     context.CancelFunc
	grouped    bool // claimed alongside another small upload by the same worker
	cancelling bool // finishing a cancellation, which a pause does not hold
}
type durableQueue struct {
	cursor       int
	privateGate  sync.Mutex
	closed       chan struct{}
	storageError string
	paused       bool // every scope; guarded by mu
	manager      *Manager
	store        *durableStore
	mu           sync.Mutex
	active       map[int]activeDurable
	wake         chan struct{}
	wg           sync.WaitGroup
	bandwidth    int64
	rateMu       sync.Mutex
	nextByte     time.Time
	rateChanged  chan struct{}
	logMu        sync.Mutex
	vaultWaits   map[int]bool                  // tasks whose vault wait is already logged
	holds        map[*client.Client]serverHold // unreachable servers; guarded by mu
}

// serverHold keeps workers from claiming a server's tasks while it cannot be
// reached, so an outage costs one probing task per wait instead of an attempt
// from every queued task.
type serverHold struct {
	until   time.Time
	wait    time.Duration
	probing bool // one task is testing the server
}

const (
	holdStart = 5 * time.Second
	holdLimit = 30 * time.Second
)

// unreachable starts a hold, or lengthens it when the probe failed. Failures
// of tasks that were already running when the hold began do not lengthen it.
func (q *durableQueue) unreachable(c *client.Client) {
	q.mu.Lock()
	defer q.mu.Unlock()
	h, held := q.holds[c]
	now := time.Now()
	switch {
	case !held:
		h.wait = holdStart
	case h.probing:
		h.wait = min(2*h.wait, holdLimit)
	case now.Before(h.until):
		return
	}
	if q.holds == nil {
		q.holds = map[*client.Client]serverHold{}
	}
	q.holds[c] = serverHold{until: now.Add(h.wait), wait: h.wait}
	if !held {
		q.manager.record("warn", "server unreachable; holding its transfers until one gets through", "origin", c.Origin())
	}
}

// reachable ends a hold: the server answered.
func (q *durableQueue) reachable(c *client.Client) {
	q.mu.Lock()
	_, held := q.holds[c]
	delete(q.holds, c)
	q.mu.Unlock()
	if held {
		q.manager.record("info", "server reachable again; resuming its transfers", "origin", c.Origin())
		q.notify()
	}
}

// inconclusive ends a probe that never learned whether the server answers,
// so the next claim probes again.
func (q *durableQueue) inconclusive(c *client.Client) {
	q.mu.Lock()
	if h, held := q.holds[c]; held && h.probing {
		h.probing = false
		q.holds[c] = h
	}
	q.mu.Unlock()
}

func (m *Manager) enableDurable(dir string) error {
	if dir == "" {
		var err error
		if dir, err = DataDir(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock, err := lockQueue(dir)
	if err != nil {
		return err
	}
	store, err := openDurable(m.base(), dir)
	if err != nil {
		lock.Close()
		return err
	}
	q := &durableQueue{closed: make(chan struct{}), manager: m, store: store, active: map[int]activeDurable{}, wake: make(chan struct{}, workers), rateChanged: make(chan struct{})}
	var bandwidth int64
	err = store.db.QueryRowContext(m.base(), `SELECT value FROM transfer_preferences WHERE key='bandwidth'`).Scan(&bandwidth)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		store.close()
		lock.Close()
		return err
	}
	q.bandwidth = bandwidth
	var paused bool
	err = store.db.QueryRowContext(m.base(), `SELECT value FROM transfer_preferences WHERE key='paused'`).Scan(&paused)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		store.close()
		lock.Close()
		return err
	}
	q.paused = paused
	m.durable = q
	store.key = m.privateKey
	for range workers {
		q.wg.Add(1)
		go q.work()
	}
	q.wg.Add(1)
	go q.maintain()
	go func() {
		<-m.base().Done()
		q.wg.Wait()
		m.mu.Lock()
		m.retainClientLocked()
		for _, c := range m.clients {
			c.Close()
		}
		m.mu.Unlock()
		store.close()
		lock.Close()
		close(q.closed)
	}()
	return nil
}
func (q *durableQueue) notify() {
	for range workers {
		select {
		case q.wake <- struct{}{}:
		default:
			return
		}
	}
}
func (m *Manager) durableScope() (protocol.Scope, *client.Client, error) {
	c, err := m.current()
	if err != nil {
		return protocol.Scope{}, nil, err
	}
	account, ok := c.Account()
	if !ok {
		return protocol.Scope{}, nil, errors.New("sign in before managing transfers")
	}
	return protocol.Scope{ServerID: account.ServerID, AccountID: account.AccountID}, c, nil
}
func (q *durableQueue) work() {
	defer q.wg.Done()
	for {
		if q.manager.base().Err() != nil {
			return
		}
		q.mu.Lock()
		clients := q.manager.connectedClients()
		var task durableTask
		var chosen *client.Client
		for offset := range clients {
			i := (q.cursor + offset) % len(clients)
			c := clients[i]
			q.manager.mu.Lock()
			blocked := q.manager.blocked[c]
			q.manager.mu.Unlock()
			if blocked {
				continue
			}
			hold, held := q.holds[c]
			if held && (hold.probing || time.Now().Before(hold.until)) {
				continue
			}
			a, ok := c.Account()
			if !ok {
				continue
			}
			scope := protocol.Scope{ServerID: a.ServerID, AccountID: a.AccountID}
			count := 0
			allowPrivate := true
			exclude := make([]int, 0, len(q.active))
			for id, active := range q.active {
				exclude = append(exclude, id)
				if active.scope == scope && !active.grouped {
					count++
				}
				if active.private {
					allowPrivate = false
				}
			}
			if len(clients) > 1 && count >= workers/2 {
				continue
			}
			t, err := q.store.claimWithPrivate(q.manager.base(), scope, allowPrivate, q.paused, exclude...)
			if err == nil {
				task, chosen = t, c
				q.cursor = (i + 1) % len(clients)
				if held {
					hold.probing = true
					q.holds[c] = hold
				}
				break
			}
			if !errors.Is(err, sql.ErrNoRows) {
				q.logStorage(q.storageError, err)
				q.storageError = err.Error()
			}
		}
		if chosen != nil {
			tasks := []durableTask{task}
			if smallUpload(task) {
				exclude := make([]int, 0, len(q.active))
				for id := range q.active {
					exclude = append(exclude, id)
				}
				// Failing to extend the group only costs batching.
				more, _ := q.store.claimSmall(q.manager.base(), task, exclude...)
				tasks = append(tasks, more...)
			}
			ctx, cancel := context.WithCancel(q.manager.base())
			var group sync.WaitGroup
			for i, t := range tasks {
				taskCtx, cancelTask := context.WithCancel(ctx)
				q.active[t.ID] = activeDurable{scope: t.Scope, private: t.Payload.Private, batch: t.BatchID, cancel: cancelTask, grouped: i > 0, cancelling: t.State == "cancel_pending"}
				group.Go(func() { q.run(taskCtx, chosen, t) })
			}
			q.mu.Unlock()
			group.Wait()
			cancel()
			q.mu.Lock()
			for _, t := range tasks {
				delete(q.active, t.ID)
			}
			q.mu.Unlock()
			continue
		}
		q.mu.Unlock()
		select {
		case <-q.manager.base().Done():
			return
		case <-q.wake:
		case <-time.After(500 * time.Millisecond):
		}
	}
}
func (q *durableQueue) run(ctx context.Context, c *client.Client, t durableTask) {
	defer clear(t.secret[:])
	ctx = q.taskLog(ctx, t)
	if t.State == "cancel_pending" {
		var err error
		if t.Payload.Upload != nil {
			err = c.CancelUploadCheckpoint(ctx, t.Payload.Upload, func(cp *client.UploadCheckpoint) error {
				t.Payload.Upload = cp
				return q.store.save(q.manager.base(), t)
			})
		}
		state := "cancelled"
		if t.Payload.CancelDisposition != "" {
			state = t.Payload.CancelDisposition
		}
		if err == nil && t.Kind == "download" && t.Payload.DownloadReady {
			var matched bool
			matched, err = c.DownloadMatches(ctx, t.Payload.Entry, t.Payload.Path)
			var missing api.Error
			if errors.As(err, &missing) && (missing.Code == api.NotFound || missing.Code == api.UploadGone) {
				err = nil
			}
			if matched {
				state = "done"
				t.Done = t.Total
			}
		}
		if err == nil && t.Kind == "download" && state != "done" {
			err = c.CancelDownload(ctx, t.Payload.Entry, t.Payload.Path)
		}
		if err == nil && t.Payload.Private {
			_ = os.Remove(q.stagePath(t.ID))
		}
		if err == nil && t.Payload.Upload != nil && t.Payload.Upload.Result != nil {
			state = "done"
			t.Done = t.Total
			if t.Payload.Upload.Result.State == protocol.UploadConflicted {
				state = "failed"
			}
		}
		retry := int64(0)
		msg := ""
		if state == "skipped" {
			msg = t.Payload.CancelReason
		}
		if state == "failed" {
			msg = "The upload was retained as a conflicting server version"
		}
		if err != nil {
			state = "cancel_pending"
			retry = time.Now().Add(30 * time.Second).UnixMilli()
			msg = message(err).Error()
		}
		q.answered(c, err)
		if t.Payload.Private && !privateSafe(state, msg) {
			msg = privateAttention
		}
		q.logOutcome(t, state, msg, err, retry)
		q.persist(func() error {
			if e := q.store.save(q.manager.base(), t); e != nil {
				return e
			}
			_, e := q.store.db.ExecContext(q.manager.base(), `UPDATE transfer_tasks SET state=?,retry_at=?,error=?,done=?,total=? WHERE id=? AND state='cancelling'`, state, retry, msg, t.Done, t.Total, t.ID)
			return e
		})
		t.State, t.Error = state, msg
		q.manager.emit(t.item())
		return
	}
	t.State = "active"
	q.manager.emit(t.item())
	requestCtx, stopRequest := context.WithCancel(ctx)
	defer stopRequest()
	var progressErr error
	last := time.Now()
	lastDone := t.Done
	rateDone := t.Done
	proved := false
	progress := func(done, total int64) {
		delta := max(int64(0), done-rateDone)
		rateDone = done
		if delta > 0 && !proved {
			proved = true
			q.reachable(c) // a long transfer need not finish to end a hold
		}
		q.throttle(ctx, delta)
		t.Done, t.Total = done, total
		if t.Kind == "download" {
			if done == total {
				t.Payload.DownloadReady = true
			}
			if e := q.store.save(q.manager.base(), t); e != nil {
				progressErr = e
				stopRequest()
			}
		}
		if time.Since(last) >= 200*time.Millisecond || done == total {
			snapshot := t.item()
			snapshot.Speed = float64(max(int64(0), done-lastDone)) / max(time.Since(last).Seconds(), 0.001)
			q.manager.emit(snapshot)
			last = time.Now()
			lastDone = done
		}
	}
	var err error
	warning := "" // a completed task's note, such as a server copy mismatch
	switch t.Kind {
	case "upload":
		if t.Payload.Upload == nil {
			t.Payload.Upload = &client.UploadCheckpoint{}
		}
		upload := c.UploadResumable
		if t.Payload.Private {
			upload = func(ctx context.Context, path string, parent protocol.ID, cp *client.UploadCheckpoint, save func(*client.UploadCheckpoint) error, p client.Progress) (api.FinalizeResult, error) {
				q.privateGate.Lock()
				defer q.privateGate.Unlock()
				stage := q.stagePath(t.ID)
				if cp.Manifest.FileID == "" {
					if err := q.privateStageRoom(path, stage); err != nil {
						return api.FinalizeResult{}, err
					}
				}
				if err := os.MkdirAll(filepath.Dir(stage), 0700); err != nil {
					return api.FinalizeResult{}, err
				}
				return c.UploadPrivateResumable(ctx, path, stage, parent, cp, save, p)
			}
		}
		_, err = upload(requestCtx, t.Payload.Path, t.Payload.Parent, t.Payload.Upload, func(cp *client.UploadCheckpoint) error {
			t.Payload.Upload = cp
			t.Done, t.Total = cp.AcknowledgedBytes, cp.Manifest.TotalBytes
			// Writes are bounded by a chunk acknowledgement or admission, not every
			// progress callback; paused work still records a received acknowledgement.
			return q.store.save(q.manager.base(), t)
		}, progress)
		// A symbolic link is stored as a link where the server and this
		// device support that; otherwise it stays skipped.
		if skip, ok := source.Skipped(err); ok && skip.Reason == source.LinkReason && t.Payload.Upload.Manifest.FileID == "" && c.SupportsLinks(requestCtx) {
			err = c.UploadLink(requestCtx, t.Payload.Path, t.Payload.Parent, t.Payload.Private)
		}
	case "scan_upload":
		err = q.scanUpload(requestCtx, c, &t)
	case "download":
		matched := false
		if t.Payload.DownloadReady {
			matched, err = c.DownloadMatches(requestCtx, t.Payload.Entry, t.Payload.Path)
		}
		if err != nil {
			break
		}
		if matched {
			t.Done = t.Total
			break
		}
		err = c.DownloadWithin(requestCtx, t.Payload.Entry, t.Payload.Path, linkRoot(t.Payload), t.Payload.Policy, progress)
		if errors.Is(err, client.ErrContentMismatch) {
			warning, err = err.Error(), nil
		}
	case "scan_restore":
		err = q.scanRestore(requestCtx, c, &t)
	default:
		err = errors.New("unknown persisted transfer kind")
	}
	if progressErr != nil {
		err = progressErr
	}
	if e := q.store.save(q.manager.base(), t); e != nil && err == nil {
		err = e
	}
	state, msg, retry := "done", warning, int64(0)
	if err != nil {
		msg = message(err).Error()
		var typed api.Error
		var network net.Error
		var transport *url.Error
		var unknown x509.UnknownAuthorityError
		var invalid x509.CertificateInvalidError
		var hostname x509.HostnameError
		var local *fs.PathError
		switch {
		case errors.Is(err, errContinue):
			state = "queued"
			msg = ""
		case ctx.Err() != nil:
			msg = ""
			state = "queued" // persisted pause/cancel wins the CAS below
		case errors.Is(err, client.ErrIdentityChanged) || errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &hostname):
			state = "failed"
		case errors.Is(err, syscall.ENOSPC):
			state = "waiting_capacity"
			retry = time.Now().Add(30 * time.Second).UnixMilli()
		case errors.Is(err, client.ErrSourceChanged):
			msg = "The source changed; a fresh attempt will start automatically"
			state = "retry_scheduled"
			retry = time.Now().Add(time.Duration(min(60, 5<<min(t.Attempts, 4))) * time.Second).UnixMilli()
		case isSkipped(err):
			state = "skipped"
			skip, _ := source.Skipped(err)
			msg = skip.Reason // the path is listed beside it, and stays hidden for private items
			if t.Kind == "upload" && t.Payload.Upload != nil && t.Payload.Upload.Manifest.FileID != "" {
				t.Payload.CancelDisposition = "skipped"
				t.Payload.CancelReason = msg
				state = "cancel_pending"
			}
		case errors.Is(err, vault.ErrLocked):
			state = "waiting_vault"
			retry = time.Now().Add(time.Second).UnixMilli()
		case errors.Is(err, client.ErrTOTPRequired):
			state = "waiting_authentication"
			retry = time.Now().Add(30 * time.Second).UnixMilli()
		case errors.As(err, &typed):
			switch typed.Code {
			case api.AuthenticationRequired:
				state = "waiting_authentication"
			case api.CapacityExhausted:
				state = "waiting_capacity"
			case api.Overloaded, api.Unavailable, api.InternalError:
				state = "retry_scheduled" // servers before 0.5.1 report a busy database or disk as internal
			case api.UploadGone:
				if t.Kind == "upload" {
					state = "retry_scheduled"
				} else {
					state = "failed"
				}
			case api.SnapshotExpired:
				t.Payload.Cursor = ""
				_ = q.store.save(q.manager.base(), t)
				state = "queued"
			default:
				state = "failed"
			}
			if state != "failed" && state != "queued" {
				retry = time.Now().Add(time.Duration(max(int64(30), min(typed.RetryAfterSeconds, int64(3600)))) * time.Second).UnixMilli()
			}
		case errors.As(err, &local):
			state = "failed" // a missing or unreadable local file is not a network wait
		case errors.As(err, &transport) || errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
			// Attempts counts every run of a task, not consecutive failures, so
			// the wait stays short: a reachable server is found again quickly.
			state = "waiting_network"
			retry = time.Now().Add(time.Duration(min(30, 5<<min(t.Attempts, 3))) * time.Second).UnixMilli()
		case t.Attempts < unknownErrorRetries:
			// An unrecognised error is more often a passing fault (the queue
			// database, the credential store) than a verdict on the file.
			state = "retry_scheduled"
			retry = time.Now().Add(30 * time.Second).UnixMilli()
		default:
			state = "failed"
		}
	}
	if err == nil {
		if t.Payload.Private {
			_ = os.Remove(q.stagePath(t.ID))
		}
		t.Done = t.Total
	}
	if t.Payload.Private && !privateSafe(state, msg) {
		msg = privateAttention // as stored, so live and reloaded views agree
	}
	q.logOutcome(t, state, msg, err, retry)
	q.answered(c, err)
	if !q.persist(func() error {
		if e := q.store.save(q.manager.base(), t); e != nil {
			return e
		}
		return q.store.finish(q.manager.base(), t, state, msg, retry)
	}) {
		return
	}
	t.State, t.Error = state, msg
	q.manager.emit(t.item())
	q.notify()
}

// answered records what a finished task learned about its server.
func (q *durableQueue) answered(c *client.Client, err error) {
	switch {
	case errors.Is(err, context.Canceled) || errors.Is(err, errContinue) || errors.Is(err, vault.ErrLocked):
		q.inconclusive(c) // stopped, yielded or locked before learning anything
	case networkFailure(err):
		q.unreachable(c)
	default:
		// Success or a refusal both mean an answer. A purely local failure
		// lands here too; a wrongly ended hold is restarted by the next task.
		q.reachable(c)
	}
}

// unknownErrorRetries bounds automatic retries of an unrecognised error.
const unknownErrorRetries = 5

// Private staging may hold paused attempts; the budget bounds their total.
const privateStageBudget = 2 * client.MaxPrivateStage

// privateDiskReserve is left free on the staging volume for the rest of the
// device.
const privateDiskReserve = 1 << 30

const (
	privateBudgetFull = "Private staging budget is full; resume or cancel paused private uploads"
	privateDiskFull   = "Not enough free disk space on this device to prepare a private upload; it retries automatically"
)

// privateStageRoom skips files above the private limit and checks the staging
// budget and free disk space before a fresh private file is encrypted.
func (q *durableQueue) privateStageRoom(path, stage string) error {
	src, err := source.Open(path)
	if err != nil {
		return err
	}
	info, err := src.Stat()
	src.Close()
	if err != nil {
		return err
	}
	if err = privateStageFits(path, info.Size(), 0, 0, false); err != nil {
		return err // skip oversized files before touching staging
	}
	dir := filepath.Dir(stage)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	_ = os.Remove(stage)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var used int64
	for _, entry := range entries {
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // a finished task removed its stage meanwhile
		}
		if err != nil {
			return err
		}
		used += info.Size()
	}
	free, known := freeDiskBytes(dir)
	return privateStageFits(path, info.Size(), used, free, known)
}

// privateStageFits applies the private size limit, staging budget (used is
// bytes already staged) and, when known, free disk space to a file of size.
func privateStageFits(path string, size, used, free int64, freeKnown bool) error {
	if size > client.MaxPrivateFileBytes {
		return &source.SkipError{Path: path, Reason: client.PrivateTooLargeReason}
	}
	need := size + (size/(1<<20)+1)*28 + 65536
	if used+need > privateStageBudget {
		return api.Error{Code: api.CapacityExhausted, Message: privateBudgetFull}
	}
	if freeKnown && need+privateDiskReserve > free {
		return api.Error{Code: api.CapacityExhausted, Message: privateDiskFull}
	}
	return nil
}

func isSkipped(err error) bool { _, ok := source.Skipped(err); return ok }
func (q *durableQueue) throttle(ctx context.Context, bytes int64) {
	q.rateMu.Lock()
	limit := q.bandwidth
	if limit <= 0 || bytes <= 0 {
		q.rateMu.Unlock()
		return
	}
	now := time.Now()
	start := maxTime(now, q.nextByte)
	duration := time.Duration(float64(bytes) / float64(limit) * float64(time.Second))
	q.nextByte = start.Add(duration)
	changed := q.rateChanged
	wait := time.Until(q.nextByte)
	q.rateMu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		q.rateMu.Lock()
		q.nextByte = time.Now()
		if q.rateChanged != nil {
			close(q.rateChanged)
		}
		q.rateChanged = make(chan struct{})
		q.rateMu.Unlock()
	case <-changed:
	case <-timer.C:
	}
}
func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
func (q *durableQueue) scanUpload(ctx context.Context, c *client.Client, t *durableTask) error {
	f, err := source.Open(t.Payload.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("selected upload directory changed or disappeared")
	}
	create := c.CreateDirectory
	if t.Payload.Private {
		create = c.CreatePrivateDirectory
	}
	folder, err := create(ctx, t.Payload.Parent, info.Name())
	if err != nil {
		return err
	}
	links := c.SupportsLinks(ctx)
	for {
		entries, readErr := f.ReadDir(128)
		children := make([]durableTask, 0, len(entries))
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			path := filepath.Join(t.Payload.Path, entry.Name())
			child := durableTask{Name: entry.Name(), Kind: "upload", Payload: durablePayload{Private: t.Payload.Private, SealedScope: t.Payload.SealedScope, Path: path, Parent: folder.ID}}
			opened, err := source.Open(path)
			if err != nil {
				if skip, ok := source.Skipped(err); ok {
					// A link stays queued where it can be stored as a link.
					if skip.Reason != source.LinkReason || !links {
						child.State = "skipped"
						child.Error = skip.Reason // its path is kept in the payload
					}
				} else {
					child.State = "failed"
					child.Error = err.Error()
				}
			} else {
				stat, e := opened.Stat()
				opened.Close()
				if e != nil {
					child.State = "failed"
					child.Error = e.Error()
				} else if stat.IsDir() {
					child.Kind = "scan_upload"
				} else {
					child.Total = stat.Size()
				}
			}
			children = append(children, child)
		}
		q.logScanned(*t, children)
		if err := q.store.children(ctx, *t, children); err != nil {
			return err
		}
		q.notify()
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}

// linkRoot is the folder a restored link's target must stay inside: the
// selected top-level folder the task belongs to, or for an entry selected on
// its own, the directory it is restored into.
func linkRoot(p durablePayload) string {
	relative, err := filepath.Rel(p.Root, p.Path)
	parts := strings.Split(relative, string(filepath.Separator))
	if p.Root == "" || err != nil || len(parts) < 2 || parts[0] == ".." {
		return filepath.Dir(p.Path)
	}
	return filepath.Join(p.Root, parts[0])
}
func (q *durableQueue) scanRestore(ctx context.Context, c *client.Client, t *durableTask) error {
	page, err := PlanRestoreDirectory(ctx, c, t.Payload.Entry, t.Payload.Path, t.Payload.Cursor, t.Payload.Policy)
	if err != nil {
		return err
	}
	children := make([]durableTask, 0, len(page.Tasks))
	for _, child := range page.Tasks {
		children = append(children, durableTask{Kind: child.Kind, Name: filepath.Base(child.Path), Payload: durablePayload{Private: t.Payload.Private || child.Entry.Mode == protocol.Private, SealedScope: t.Scope, Path: child.Path, Root: t.Payload.Root, Entry: child.Entry, Policy: t.Payload.Policy}})
	}
	t.Payload.Cursor = page.NextCursor
	if err := q.store.children(ctx, *t, children); err != nil {
		return err
	}
	if page.NextCursor != "" {
		return errContinue
	}
	return nil
}
func (m *Manager) queueUploads(paths []string, parent string, folder bool) error {
	m.connectionMu.Lock()
	defer m.connectionMu.Unlock()
	if m.durableErr != nil {
		return m.durableErr
	}
	scope, c, err := m.durableScope()
	if err != nil {
		return err
	}
	if parent != "" && protocol.ID(parent).Validate() != nil {
		return errors.New("invalid destination folder")
	}
	m.mu.Lock()
	private := m.privateMode
	m.mu.Unlock()
	if private {
		if _, err := c.VaultKey(); err != nil {
			return err
		}
	}
	tasks := make([]durableTask, 0, len(paths))
	for _, path := range paths {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		kind := "upload"
		if folder {
			kind = "scan_upload"
		}
		tasks = append(tasks, durableTask{Kind: kind, Name: taskName(path), Payload: durablePayload{Private: private, SealedScope: scope, Path: absolute, Parent: protocol.ID(parent)}})
	}
	name := "Selected files"
	if len(paths) == 1 {
		name = taskName(paths[0])
	}
	if private {
		name = "Private batch"
	}
	_, err = m.durable.store.create(m.base(), scope, name, tasks)
	m.durable.notify()
	return err
}
func (m *Manager) queueDownload(entry api.CatalogEntry, path, policy string) error {
	if m.durableErr != nil {
		return m.durableErr
	}
	scope, c, err := m.durableScope()
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return err
	}
	path = filepath.Join(root, filepath.Base(path))
	kind := "download"
	if entry.Kind == api.Directory {
		kind = "scan_restore"
	}
	name := "Private item"
	if entry.Mode == protocol.Private {
		if _, err := c.VaultKey(); err != nil {
			return err
		}
	} else {
		name = entry.Standard.Name
	}
	task := durableTask{Kind: kind, Name: name, Payload: durablePayload{Private: entry.Mode == protocol.Private, SealedScope: scope, Path: path, Root: root, Entry: entry, Policy: policy}}
	_, err = m.durable.store.create(m.base(), scope, name, []durableTask{task})
	m.durable.notify()
	return err
}
func (m *Manager) QueueAction(id int, batch bool, action string) error {
	m.connectionMu.Lock()
	defer m.connectionMu.Unlock()
	if m.durable == nil {
		return errors.New("persistent queue is unavailable")
	}
	scope, _, err := m.durableScope()
	if err != nil {
		return err
	}
	return m.queueAction(scope, id, batch, action)
}
func (m *Manager) queueAction(scope protocol.Scope, id int, batch bool, action string) error {
	q := m.durable
	q.mu.Lock()
	if err := q.store.control(m.base(), scope, id, batch, action); err != nil {
		q.mu.Unlock()
		return err
	}
	m.record("info", "queue action", "action", action, "id", id, "selection", batch)
	stopping := action == "pause" || action == "cancel"
	if stopping {
		for taskID, active := range q.active {
			if (batch && active.batch == id) || (!batch && taskID == id) {
				active.cancel()
			}
		}
	}
	q.mu.Unlock()
	q.notify()
	if stopping {
		deadline := time.Now().Add(15 * time.Second)
		for {
			q.mu.Lock()
			pending := false
			for taskID, active := range q.active {
				if (batch && active.batch == id) || (!batch && taskID == id) {
					pending = true
				}
			}
			q.mu.Unlock()
			if !pending {
				return nil
			}
			if time.Now().After(deadline) {
				return errors.New("transfer decision was saved; active requests are still stopping")
			}
			select {
			case <-m.base().Done():
				return m.base().Err()
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	return nil
}
func (m *Manager) SetBandwidth(bytesPerSecond int64) error {
	if bytesPerSecond < 0 || bytesPerSecond > 1<<40 {
		return errors.New("bandwidth must be between zero and 1 TiB/s")
	}
	if m.durable == nil {
		return errors.New("persistent queue is unavailable")
	}
	q := m.durable
	if _, err := q.store.db.ExecContext(m.base(), `INSERT INTO transfer_preferences(key,value) VALUES('bandwidth',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, bytesPerSecond); err != nil {
		return err
	}
	q.rateMu.Lock()
	q.bandwidth = bytesPerSecond
	if q.rateChanged != nil {
		close(q.rateChanged)
	}
	q.rateChanged = make(chan struct{})
	q.nextByte = time.Time{}
	q.rateMu.Unlock()
	return nil
}
func (q *durableQueue) suspend() error { return q.suspendScope(protocol.Scope{}, false) }

// hold stops transfers for a pause; cancellations in progress carry on.
func (q *durableQueue) hold() error { return q.suspendScope(protocol.Scope{}, true) }
func (q *durableQueue) suspendCurrent() error {
	scope, _, err := q.manager.durableScope()
	if err != nil {
		return nil
	}
	return q.suspendScope(scope, false)
}
func (q *durableQueue) suspendScope(scope protocol.Scope, keepCancelling bool) error {
	stops := func(a activeDurable) bool {
		return (scope.ServerID == "" || a.scope == scope) && !(keepCancelling && a.cancelling)
	}
	q.mu.Lock()
	for _, active := range q.active {
		if stops(active) {
			active.cancel()
		}
	}
	q.mu.Unlock()
	deadline := time.Now().Add(15 * time.Second)
	for {
		q.mu.Lock()
		n := 0
		for _, a := range q.active {
			if stops(a) {
				n++
			}
		}
		q.mu.Unlock()
		if n == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("transfers are still stopping; try again")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Restore queues selected files/directories under an existing user-chosen root.
// Source entries come from the current bounded catalog page only.
func (m *Manager) Restore(ids []string, destination, policy string) error {
	m.connectionMu.Lock()
	defer m.connectionMu.Unlock()
	if policy != "replace" && policy != "skip" && policy != "fail" {
		return errors.New("choose replace, skip or fail for existing files")
	}
	scope, _, err := m.durableScope()
	if err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(destination)
	if err != nil {
		return err
	}
	if err := ValidateRestorePath(root); err != nil {
		return err
	}
	tasks := make([]durableTask, 0, len(ids))
	m.mu.Lock()
	for _, id := range ids {
		entry, ok := m.catalog[id]
		if !ok {
			m.mu.Unlock()
			return errors.New("refresh the file list and select the entries again")
		}
		if err := client.ValidateRestoreName(entry.Standard.Name); err != nil {
			m.mu.Unlock()
			return err
		}
		kind := "download"
		if entry.Kind == api.Directory {
			kind = "scan_restore"
		}
		tasks = append(tasks, durableTask{Kind: kind, Name: entry.Standard.Name, Payload: durablePayload{Private: entry.Mode == protocol.Private, SealedScope: scope, Path: filepath.Join(root, entry.Standard.Name), Root: root, Entry: entry, Policy: policy}})
	}
	m.mu.Unlock()
	if m.durable == nil {
		return errors.New("persistent queue is unavailable")
	}
	_, err = m.durable.store.create(m.base(), scope, "Restore selection", tasks)
	m.durable.notify()
	return err
}

var errContinue = errors.New("continue directory discovery")

func (m *Manager) Bandwidth() int64 {
	if m.durable == nil {
		return 0
	}
	q := m.durable
	q.rateMu.Lock()
	defer q.rateMu.Unlock()
	return q.bandwidth
}

// A failed local checkpoint keeps its worker and identity until the database
// can record the outcome. It must never silently strand an active task.
func (q *durableQueue) persist(write func() error) bool {
	for {
		err := write()
		q.mu.Lock()
		if err == nil {
			q.storageError = ""
		} else {
			q.logStorage(q.storageError, err)
			q.storageError = err.Error()
		}
		q.mu.Unlock()
		if err == nil {
			return true
		}
		select {
		case <-q.manager.base().Done():
			return false
		case <-time.After(time.Second):
		}
	}
}
func (m *Manager) QueueHealth() string {
	if m.durableErr != nil {
		return m.durableErr.Error()
	}
	if m.durable == nil {
		return ""
	}
	q := m.durable
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.storageError
}

func (m *Manager) wakeAuthenticated(c *client.Client) {
	m.mu.Lock()
	delete(m.blocked, c)
	m.mu.Unlock()
	if m.durable == nil {
		return
	}
	account, ok := c.Account()
	if !ok {
		return
	}
	q := m.durable
	_, err := q.store.db.ExecContext(m.base(), `UPDATE transfer_tasks SET retry_at=0 WHERE state='waiting_authentication' AND batch_id IN (SELECT id FROM transfer_batches WHERE server_id=? AND account_id=?)`, account.ServerID, account.AccountID)
	if err != nil {
		q.mu.Lock()
		q.logStorage(q.storageError, err)
		q.storageError = err.Error()
		q.mu.Unlock()
	}
	q.notify()
}

func (q *durableQueue) stagePath(id int) string {
	return filepath.Join(q.store.dir, "private-staging", fmt.Sprintf("%d", id))
}
