package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
)

type resumeFixture struct {
	t                  *testing.T
	intent             api.CreateUploadRequest
	uploadID           protocol.ID
	state              protocol.UploadState
	chunks             map[int64]bool
	puts               map[int64]int
	admissions         int
	cancelCount        int
	interruptChunk     int64
	interruptFinalize  bool
	interruptAdmission bool
	missingRangeLimit  int
	interrupted        bool
	saved              []byte
	mu                 sync.Mutex        // chunks of one file arrive concurrently
	onChunk            func(index int64) // runs unlocked while a chunk is in flight
}

func (f *resumeFixture) save(checkpoint *UploadCheckpoint) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	var err error
	f.saved, err = json.Marshal(checkpoint)
	return err
}
func (f *resumeFixture) restored() UploadCheckpoint {
	f.mu.Lock()
	defer f.mu.Unlock()
	var checkpoint UploadCheckpoint
	if err := json.Unmarshal(f.saved, &checkpoint); err != nil {
		f.t.Fatal(err)
	}
	return checkpoint
}
func (f *resumeFixture) client() *Client { return recoveryClient(sourceTestTransport(f.request)) }
func (f *resumeFixture) request(r *http.Request) (*http.Response, error) {
	f.t.Helper()
	route := strings.TrimPrefix(r.URL.Path, api.BasePath)
	if f.onChunk != nil && strings.Contains(route, "/chunks/") {
		index, _ := strconv.ParseInt(route[strings.LastIndex(route, "/")+1:], 10, 64)
		f.onChunk(index)
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if route == "/catalog/target" {
		return recoveryResponse(struct {
			Entry *api.CatalogEntry `json:"entry"`
		}{nil}), nil
	}
	if route == "/uploads" && r.Method == "POST" {
		if len(f.saved) == 0 {
			f.t.Fatal("admission before persistence")
		}
		var cp UploadCheckpoint
		if err := json.Unmarshal(f.saved, &cp); err != nil {
			f.t.Fatal(err)
		}
		if cp.Manifest.FileID == "" || cp.IdempotencyKey != r.Header.Get(api.IdempotencyKeyHeader) {
			f.t.Fatal("admission identity not checkpointed")
		}
		var requested api.CreateUploadRequest
		if err := json.NewDecoder(r.Body).Decode(&requested); err != nil {
			f.t.Fatal(err)
		}
		if requested.FileID != f.intent.FileID {
			f.intent = requested
			f.admissions++
			f.uploadID = protocol.ID(fmt.Sprintf("%032x", f.admissions+10))
			f.state = protocol.UploadOpen
			f.chunks = map[int64]bool{}
		}
		if !f.interrupted && f.interruptAdmission {
			f.interrupted = true
			return nil, context.Canceled
		}
		return recoveryResponse(api.Upload{ID: f.uploadID, CreateUploadRequest: f.intent, State: f.state}), nil
	}
	if r.Method == "DELETE" {
		if f.state == protocol.UploadCommitted {
			response := recoveryResponse(api.ErrorResponse{Error: api.Error{Code: api.Conflict, Message: "Already finalized"}})
			response.StatusCode = http.StatusConflict
			return response, nil
		}
		f.cancelCount++
		f.state = protocol.UploadCancelled
		return recoveryResponse(nil), nil
	}
	if strings.HasSuffix(route, "/missing") {
		missing := api.MissingChunks{Page: api.Page{Snapshot: "55555555555555555555555555555555"}, UploadID: f.uploadID, ChunkCount: f.intent.ChunkCount, Missing: []api.ChunkRange{}}
		for i := int64(0); i < f.intent.ChunkCount; i++ {
			if !f.chunks[i] {
				if len(missing.Missing) > 0 && missing.Missing[len(missing.Missing)-1].End == i {
					missing.Missing[len(missing.Missing)-1].End++
				} else {
					missing.Missing = append(missing.Missing, api.ChunkRange{Start: i, End: i + 1})
				}
			}
		}
		if f.missingRangeLimit > 0 && len(missing.Missing) > f.missingRangeLimit {
			missing.Missing = missing.Missing[:f.missingRangeLimit]
		}
		return recoveryResponse(missing), nil
	}
	if strings.Contains(route, "/chunks/") {
		index, _ := strconv.ParseInt(route[strings.LastIndex(route, "/")+1:], 10, 64)
		f.puts[index]++
		f.chunks[index] = true
		_, _ = io.Copy(io.Discard, r.Body)
		if !f.interrupted && f.interruptChunk == index {
			f.interrupted = true
			return nil, context.Canceled
		}
		return recoveryResponse(nil), nil
	}
	if strings.HasSuffix(route, "/finalize") {
		f.state = protocol.UploadCommitted
		if !f.interrupted && f.interruptFinalize {
			f.interrupted = true
			return nil, context.Canceled
		}
		return recoveryResponse(api.FinalizeResult{UploadID: f.uploadID, FileID: f.intent.FileID, VersionID: f.intent.VersionID, State: f.state, CatalogRevision: "1", HeadRevision: "1"}), nil
	}
	if r.Method == "GET" {
		return recoveryResponse(api.Upload{ID: f.uploadID, CreateUploadRequest: f.intent, State: f.state}), nil
	}
	f.t.Fatalf("unexpected request %s %s", r.Method, route)
	return nil, nil
}

func newResumeFixture(t *testing.T) (*resumeFixture, string) {
	t.Helper()
	path := recoverySourcePath(t, "source")
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 3*4096), 0600); err != nil {
		t.Fatal(err)
	}
	return &resumeFixture{t: t, puts: map[int64]int{}, interruptChunk: 1}, path
}

func TestUploadResumesMissingOnlyAfterLostAcknowledgement(t *testing.T) {
	f, path := newResumeFixture(t)
	var checkpoint UploadCheckpoint
	if _, err := f.client().UploadResumable(t.Context(), path, "", &checkpoint, f.save, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("interruption: %v", err)
	}
	if f.cancelCount != 0 || checkpoint.UploadID == "" {
		t.Fatal("pause retired its upload")
	}
	persisted := f.restored()
	// Chunk 2 travels beside the interrupted chunk 1 and may be acknowledged.
	if persisted.AcknowledgedBytes != 4096 && persisted.AcknowledgedBytes != 8192 {
		t.Fatalf("persisted bytes=%d", persisted.AcknowledgedBytes)
	}
	result, err := f.client().UploadResumable(t.Context(), path, "", &persisted, f.save, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.UploadID != checkpoint.UploadID || f.admissions != 1 {
		t.Fatal("resume changed admission")
	}
	for i := int64(0); i < 3; i++ {
		if f.puts[i] != 1 {
			t.Fatalf("chunk %d transmitted %d times", i, f.puts[i])
		}
	}
}

func TestUploadReconcilesCommittedResultWithoutSource(t *testing.T) {
	f, path := newResumeFixture(t)
	f.interruptChunk = -1
	f.interruptFinalize = true
	var checkpoint UploadCheckpoint
	if _, err := f.client().UploadResumable(t.Context(), path, "", &checkpoint, f.save, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("interruption: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	persisted := f.restored()
	result, err := f.client().UploadResumable(t.Context(), path, "", &persisted, f.save, nil)
	if err != nil || result.State != protocol.UploadCommitted || f.admissions != 1 {
		t.Fatalf("committed reconciliation: %+v %v", result, err)
	}
}

func TestUploadChangedSourceStartsFreshGeneration(t *testing.T) {
	f, path := newResumeFixture(t)
	var checkpoint UploadCheckpoint
	if _, err := f.client().UploadResumable(t.Context(), path, "", &checkpoint, f.save, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	oldFile := checkpoint.Manifest.FileID
	if err := os.WriteFile(path, bytes.Repeat([]byte("b"), 2*4096), 0600); err != nil {
		t.Fatal(err)
	}
	persisted := f.restored()
	if _, err := f.client().UploadResumable(t.Context(), path, "", &persisted, f.save, nil); err != nil {
		t.Fatal(err)
	}
	if f.cancelCount != 1 || f.admissions != 2 || persisted.Manifest.FileID == oldFile {
		t.Fatalf("generation not retired: cancel=%d admits=%d", f.cancelCount, f.admissions)
	}
}

func TestUploadCheckpointFailureBlocksNetwork(t *testing.T) {
	_, path := newResumeFixture(t)
	sentinel := errors.New("database full")
	var checkpoint UploadCheckpoint
	c := recoveryClient(sourceTestTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatal("network after failed checkpoint")
		return nil, nil
	}))
	if _, err := c.UploadResumable(t.Context(), path, "", &checkpoint, func(*UploadCheckpoint) error { return sentinel }, nil); !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
}

func TestCancelUploadResolvesLostAdmissionAndCommitRace(t *testing.T) {
	for _, committed := range []bool{false, true} {
		t.Run(fmt.Sprint(committed), func(t *testing.T) {
			f, path := newResumeFixture(t)
			f.interruptAdmission = !committed
			f.interruptFinalize = committed
			f.interruptChunk = -1
			var cp UploadCheckpoint
			if _, err := f.client().UploadResumable(t.Context(), path, "", &cp, f.save, nil); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			restored := f.restored()
			if err := f.client().CancelUploadCheckpoint(t.Context(), &restored, f.save); err != nil {
				t.Fatal(err)
			}
			if f.admissions != 1 {
				t.Fatal("cancellation created another admission")
			}
			if committed && restored.Result == nil {
				t.Fatal("committed outcome not reconciled")
			}
			if !committed && f.cancelCount != 1 {
				t.Fatal("lost admission reservation not released")
			}
		})
	}
}

func TestUploadRequeriesTruncatedMissingRanges(t *testing.T) {
	f, path := newResumeFixture(t)
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 7*4096), 0600); err != nil {
		t.Fatal(err)
	}
	var cp UploadCheckpoint
	if _, err := f.client().UploadResumable(t.Context(), path, "", &cp, f.save, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	f.chunks, f.puts = map[int64]bool{0: true, 1: true, 2: true, 4: true, 6: true}, map[int64]int{}
	f.missingRangeLimit = 1
	restored := f.restored()
	if _, err := f.client().UploadResumable(t.Context(), path, "", &restored, f.save, nil); err != nil {
		t.Fatal(err)
	}
	if f.puts[3] != 1 || f.puts[5] != 1 || f.puts[2] != 0 || f.puts[4] != 0 || f.puts[6] != 0 {
		t.Fatalf("missing range reconciliation: %v", f.puts)
	}
}

func windowFixture(t *testing.T, chunks int) (*resumeFixture, string) {
	f, path := newResumeFixture(t)
	f.interruptChunk = -1
	if err := os.WriteFile(path, bytes.Repeat([]byte("a"), chunks*4096-100), 0600); err != nil {
		t.Fatal(err)
	}
	return f, path
}

func (f *resumeFixture) complete(t *testing.T, checkpoint UploadCheckpoint, chunks int64) {
	t.Helper()
	if checkpoint.Result == nil || len(checkpoint.Acknowledged) != 1 || checkpoint.Acknowledged[0] != (api.ChunkRange{Start: 0, End: chunks}) || checkpoint.AcknowledgedBytes != chunks*4096-100 {
		t.Fatalf("incomplete checkpoint: %+v bytes=%d", checkpoint.Acknowledged, checkpoint.AcknowledgedBytes)
	}
	for i := int64(0); i < chunks; i++ {
		if f.puts[i] != 1 {
			t.Fatalf("chunk %d transmitted %d times", i, f.puts[i])
		}
	}
}

func TestUploadSendsBoundedWindowOfChunks(t *testing.T) {
	f, path := windowFixture(t, 12)
	var mu sync.Mutex
	inFlight, most := 0, 0
	f.onChunk = func(int64) {
		mu.Lock()
		inFlight++
		most = max(most, inFlight)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
	}
	limits := recoveryClient(nil).limits
	var last int64
	var checkpoint UploadCheckpoint
	save := func(cp *UploadCheckpoint) error {
		// Every saved state must itself be a resumable checkpoint.
		if cp.Manifest.FileID != "" {
			if err := cp.validate(limits); err != nil {
				t.Errorf("saved checkpoint: %v", err)
			}
		}
		return f.save(cp)
	}
	_, err := f.client().UploadResumable(t.Context(), path, "", &checkpoint, save, func(done, total int64) {
		if done < last || done > total {
			t.Errorf("progress went from %d to %d of %d", last, done, total)
		}
		last = done
	})
	if err != nil {
		t.Fatal(err)
	}
	if most != uploadWindow {
		t.Fatalf("most chunks in flight: %d", most)
	}
	if last != checkpoint.Manifest.TotalBytes {
		t.Fatalf("final progress %d", last)
	}
	f.complete(t, f.restored(), 12)
}

func TestUploadWindowStopsCleanlyAndResumes(t *testing.T) {
	for _, name := range []string{"failure", "cancellation"} {
		t.Run(name, func(t *testing.T) {
			f, path := windowFixture(t, 12)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var inFlight sync.WaitGroup
			f.onChunk = func(index int64) {
				inFlight.Add(1)
				defer inFlight.Done()
				if name == "cancellation" && index == 6 {
					cancel()
				}
				time.Sleep(5 * time.Millisecond)
			}
			if name == "failure" {
				f.interruptChunk = 6
			}
			var checkpoint UploadCheckpoint
			if _, err := f.client().UploadResumable(ctx, path, "", &checkpoint, f.save, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("interruption: %v", err)
			}
			inFlight.Wait() // returning must not leave requests behind
			f.onChunk = nil
			persisted := f.restored()
			if err := persisted.validate(recoveryClient(nil).limits); err != nil || persisted.Result != nil || persisted.AcknowledgedBytes < 4096 || persisted.AcknowledgedBytes >= persisted.Manifest.TotalBytes {
				t.Fatalf("interrupted checkpoint: %v bytes=%d", err, persisted.AcknowledgedBytes)
			}
			// Chunks whose acknowledgement the client never recorded are lost here,
			// as after a crash; the server's missing ranges alone drive the resume.
			for index := range f.chunks {
				acknowledged := false
				for _, r := range persisted.Acknowledged {
					acknowledged = acknowledged || index >= r.Start && index < r.End
				}
				if !acknowledged {
					delete(f.chunks, index)
					delete(f.puts, index)
				}
			}
			if _, err := f.client().UploadResumable(t.Context(), path, "", &persisted, f.save, nil); err != nil {
				t.Fatal(err)
			}
			if f.admissions != 1 {
				t.Fatal("resume changed admission")
			}
			f.complete(t, f.restored(), 12)
		})
	}
}

func TestUploadCheckpointFailureStopsChunkWindow(t *testing.T) {
	f, path := windowFixture(t, 12)
	sentinel := errors.New("database full")
	var checkpoint UploadCheckpoint
	_, err := f.client().UploadResumable(t.Context(), path, "", &checkpoint, func(cp *UploadCheckpoint) error {
		if cp.AcknowledgedBytes > 0 {
			return sentinel
		}
		return f.save(cp)
	}, nil)
	if !errors.Is(err, sentinel) {
		t.Fatal(err)
	}
	if len(f.puts) != 1 {
		t.Fatalf("chunks sent after a failed checkpoint: %v", f.puts)
	}
}
