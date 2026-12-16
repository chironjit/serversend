package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
)

func TestSmallUploadsCoalescePersistAndReplay(t *testing.T) {
	const count = 8
	var mu sync.Mutex
	saved := map[protocol.ID]bool{}
	requests := [][]byte{}
	c := recoveryClient(sourceTestTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/catalog/target") {
			return recoveryResponse(struct {
				Entry *api.CatalogEntry `json:"entry"`
			}{nil}), nil
		}
		if r.URL.Path != api.BasePath+api.BatchUploadPath {
			t.Errorf("unexpected request: %s", r.URL.Path)
			return nil, errors.New("unexpected request")
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) > 8192 {
			t.Errorf("batch exceeded advertised request limit: %d", len(body))
		}
		n, _ := strconv.Atoi(r.Header.Get(api.BatchHeaderBytesHeader))
		var request api.BatchUploadRequest
		if err := json.Unmarshal(body[:n], &request); err != nil {
			return nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		for _, f := range request.Files {
			if !saved[f.FileID] {
				t.Error("sent before checkpoint persistence")
			}
		}
		requests = append(requests, body)
		if len(requests) == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		response := api.BatchUploadResponse{}
		for _, f := range request.Files {
			response.Results = append(response.Results, api.BatchUploadResult{Result: &api.FinalizeResult{UploadID: randomID(), FileID: f.FileID, VersionID: f.VersionID, State: protocol.UploadCommitted, CatalogRevision: "1", HeadRevision: "1"}})
		}
		return recoveryResponse(response), nil
	}))
	c.batchUploads = true
	c.limits.MaxRequestBytes = 8192
	c.limits.MaxManifestBytes = 8192
	ready := make(chan struct{}, count)
	release := make(chan struct{})
	var group sync.WaitGroup
	for i := range count {
		path := recoverySourcePath(t, strconv.Itoa(i))
		if err := os.WriteFile(path, bytes.Repeat([]byte("a"), 2048), 0600); err != nil {
			t.Fatal(err)
		}
		group.Go(func() {
			var cp UploadCheckpoint
			_, err := c.UploadResumable(t.Context(), path, "", &cp, func(cp *UploadCheckpoint) error {
				if cp.Manifest.FileID != "" && cp.Result == nil {
					mu.Lock()
					saved[cp.Manifest.FileID] = true
					mu.Unlock()
					ready <- struct{}{}
					<-release
				}
				return nil
			}, nil)
			if err != nil || cp.Result == nil || cp.AcknowledgedBytes != 2048 {
				t.Errorf("checkpoint: %+v, %v", cp, err)
			}
		})
	}
	for range count {
		<-ready
	}
	close(release)
	group.Wait()
	mu.Lock()
	defer mu.Unlock()
	// The failed first request is replayed with identical identities and bytes.
	repeats := false
	for _, body := range requests[1:] {
		if bytes.Equal(body, requests[0]) {
			repeats = true
		}
	}
	if !repeats {
		t.Fatal("lost response was not replayed unchanged")
	}
	if len(requests) >= count+1 {
		t.Fatalf("uploads did not coalesce: %d requests", len(requests))
	}
}

func TestSmallUploadPersistenceFailurePreventsMutation(t *testing.T) {
	c := recoveryClient(sourceTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" {
			t.Error("mutation after failed checkpoint")
		}
		return recoveryResponse(struct {
			Entry *api.CatalogEntry `json:"entry"`
		}{nil}), nil
	}))
	c.batchUploads = true
	path := recoverySourcePath(t, "small")
	if err := os.WriteFile(path, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("disk full")
	var cp UploadCheckpoint
	_, err := c.UploadResumable(t.Context(), path, "", &cp, func(cp *UploadCheckpoint) error {
		if cp.Manifest.FileID != "" {
			return failed
		}
		return nil
	}, nil)
	if !errors.Is(err, failed) {
		t.Fatal(err)
	}
}

func TestSmallUploadCancellationDoesNotCancelNeighbours(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := recoveryClient(sourceTestTransport(func(r *http.Request) (*http.Response, error) {
		cancel() // cancellation after sending must still record the response
		if r.Context().Err() != nil {
			t.Error("shared request inherited individual cancellation")
		}
		var request api.BatchUploadRequest
		n, _ := strconv.Atoi(r.Header.Get(api.BatchHeaderBytesHeader))
		if err := json.NewDecoder(io.LimitReader(r.Body, int64(n))).Decode(&request); err != nil {
			return nil, err
		}
		response := api.BatchUploadResponse{}
		for _, f := range request.Files {
			response.Results = append(response.Results, api.BatchUploadResult{Result: &api.FinalizeResult{UploadID: randomID(), FileID: f.FileID, VersionID: f.VersionID, State: protocol.UploadCommitted, CatalogRevision: "1", HeadRevision: "1"}})
		}
		return recoveryResponse(response), nil
	}))
	cancelled, cancelBefore := context.WithCancel(t.Context())
	cancelBefore()
	makeItem := func(ctx context.Context) *smallUpload {
		return &smallUpload{ctx: ctx, entry: api.BatchUploadFile{CreateUploadRequest: api.CreateUploadRequest{FileID: randomID(), VersionID: randomID()}}, done: make(chan smallUploadResult, 1)}
	}
	a, b, d := makeItem(cancelled), makeItem(ctx), makeItem(t.Context())
	c.sendSmallUploads([]*smallUpload{a, b, d})
	if !errors.Is((<-a.done).err, context.Canceled) {
		t.Error("cancelled file was sent")
	}
	for _, item := range []*smallUpload{b, d} {
		if outcome := <-item.done; outcome.err != nil || outcome.result.UploadID == "" {
			t.Errorf("lost outcome: %+v", outcome)
		}
	}
}

// smallUploadServer answers target lookups with "no such file" and batches
// with choose's file ID for each entry, recording what it was asked.
type smallUploadServer struct {
	mu       sync.Mutex
	lookups  int
	other    []string
	requests []api.BatchUploadRequest
	choose   func(api.BatchUploadFile) protocol.ID
}

func (s *smallUploadServer) client() *Client {
	c := recoveryClient(sourceTestTransport(func(r *http.Request) (*http.Response, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/catalog/target") {
			s.lookups++
			return recoveryResponse(struct {
				Entry *api.CatalogEntry `json:"entry"`
			}{nil}), nil
		}
		if r.URL.Path != api.BasePath+api.BatchUploadPath {
			s.other = append(s.other, r.URL.Path)
			return nil, errors.New("unexpected request")
		}
		n, _ := strconv.Atoi(r.Header.Get(api.BatchHeaderBytesHeader))
		var request api.BatchUploadRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, int64(n))).Decode(&request); err != nil {
			return nil, err
		}
		s.requests = append(s.requests, request)
		response := api.BatchUploadResponse{}
		for _, f := range request.Files {
			id := f.FileID
			if s.choose != nil {
				id = s.choose(f)
			}
			response.Results = append(response.Results, api.BatchUploadResult{Result: &api.FinalizeResult{UploadID: randomID(), FileID: id, VersionID: f.VersionID, State: protocol.UploadCommitted, CatalogRevision: "1", HeadRevision: "1"}})
		}
		return recoveryResponse(response), nil
	}))
	c.batchUploads = true
	c.limits.MaxRequestBytes = 8 << 20
	return c
}

// A server that advertises batch limits and target resolution gets large
// requests and no lookups; an older one gets a lookup per file and at most
// 256 files per request.
func TestSmallUploadsUseAdvertisedLimitsAndTargets(t *testing.T) {
	const count = 600
	for _, current := range []bool{true, false} {
		existing := randomID()
		server := &smallUploadServer{}
		c := server.client()
		if current {
			c.batchTargets, c.batch = true, api.BatchLimits{MaxFiles: api.MaxBatchFiles, MaxBytes: api.MaxBatchBytes, MaxHeaderBytes: api.MaxBatchHeaderBytes}
			server.choose = func(api.BatchUploadFile) protocol.ID { return existing }
		}
		ready := make(chan struct{}, count)
		release := make(chan struct{})
		var group sync.WaitGroup
		for i := range count {
			path := recoverySourcePath(t, strconv.Itoa(i))
			if err := os.WriteFile(path, []byte("small"), 0600); err != nil {
				t.Fatal(err)
			}
			group.Go(func() {
				var cp UploadCheckpoint
				result, err := c.UploadResumable(t.Context(), path, "", &cp, func(cp *UploadCheckpoint) error {
					if cp.Manifest.FileID != "" && cp.Result == nil {
						ready <- struct{}{}
						<-release
					}
					return nil
				}, nil)
				if err != nil || result.FileID != cp.Manifest.FileID || cp.Intent.FileID != result.FileID || (current && result.FileID != existing) || cp.validate(c.limits) != nil {
					t.Errorf("checkpoint: %+v, %v", cp, err)
				}
			})
		}
		for range count {
			<-ready
		}
		close(release)
		group.Wait()
		largest, files := 0, 0
		for _, request := range server.requests {
			largest, files = max(largest, len(request.Files)), files+len(request.Files)
			for _, f := range request.Files {
				if f.ResolveTarget != current {
					t.Fatalf("current=%v: resolve_target=%v", current, f.ResolveTarget)
				}
			}
		}
		if files != count || len(server.other) != 0 {
			t.Fatalf("current=%v: %d files sent, unexpected %v", current, files, server.other)
		}
		if current && (server.lookups != 0 || largest <= 256) {
			t.Fatalf("advertised limits unused: %d lookups, largest request %d files", server.lookups, largest)
		}
		if !current && (server.lookups != count || largest > 256) {
			t.Fatalf("legacy limits exceeded: %d lookups, largest request %d files", server.lookups, largest)
		}
	}
}

// After a crash that lost the response, a server-resolved upload is replayed
// as the same batch entry and takes the server's file ID. Against a server
// that no longer resolves targets it starts again with a lookup.
func TestSmallUploadReplaysServerResolvedTarget(t *testing.T) {
	existing := randomID()
	server := &smallUploadServer{choose: func(api.BatchUploadFile) protocol.ID { return existing }}
	c := server.client()
	c.batchTargets = true
	path := recoverySourcePath(t, "small")
	if err := os.WriteFile(path, []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	var cp UploadCheckpoint
	var saved []byte
	lost := errors.New("exit before the result was saved")
	save := func(cp *UploadCheckpoint) error {
		if cp.Result != nil {
			return lost
		}
		saved, _ = json.Marshal(cp)
		return nil
	}
	if _, err := c.UploadResumable(t.Context(), path, "", &cp, save, nil); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	restore := func() UploadCheckpoint {
		var cp UploadCheckpoint
		if err := json.Unmarshal(saved, &cp); err != nil || !cp.ResolveTarget || cp.Result != nil {
			t.Fatalf("saved checkpoint: %+v, %v", cp, err)
		}
		return cp
	}
	cp = restore()
	result, err := c.UploadResumable(t.Context(), path, "", &cp, func(*UploadCheckpoint) error { return nil }, nil)
	if err != nil || result.FileID != existing || cp.Manifest.FileID != existing {
		t.Fatalf("replay: %+v, %v", result, err)
	}
	first, _ := json.Marshal(server.requests[0])
	second, _ := json.Marshal(server.requests[1])
	if len(server.requests) != 2 || !bytes.Equal(first, second) || server.lookups != 0 || len(server.other) != 0 {
		t.Fatalf("replay changed the entry: %d requests, %d lookups, %v", len(server.requests), server.lookups, server.other)
	}
	// Cancelling an unresolved entry has nothing to release on the server.
	cp = restore()
	if err := c.CancelUploadCheckpoint(t.Context(), &cp, func(*UploadCheckpoint) error { return nil }); err != nil || len(server.other) != 0 {
		t.Fatalf("cancel: %v %v", err, server.other)
	}

	cp = restore()
	c.batchTargets, server.choose = false, nil
	result, err = c.UploadResumable(t.Context(), path, "", &cp, func(*UploadCheckpoint) error { return nil }, nil)
	fallback := server.requests[len(server.requests)-1].Files[0]
	if err != nil || cp.ResolveTarget || server.lookups != 1 || fallback.ResolveTarget || fallback.FileID != result.FileID || len(server.other) != 0 {
		t.Fatalf("fallback: %+v, %v, %d lookups, %v", result, err, server.lookups, server.other)
	}
}
