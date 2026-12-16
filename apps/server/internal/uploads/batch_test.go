package uploads

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/chironjit/serversend/apps/server/internal/database"
	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
)

func batchFile(t *testing.T, name string, data []byte) api.BatchUploadFile {
	t.Helper()
	m := protocol.Manifest{SchemaVersion: protocol.ManifestVersion1, Scope: protocol.Scope{ServerID: serverID, AccountID: owner}, FileID: newID(), VersionID: newID(),
		Mode: protocol.Standard, Chunks: []protocol.Chunk{}, TotalBytes: int64(len(data)), Standard: &protocol.StandardMetadata{Name: name}}
	if len(data) > 0 {
		m.Chunks = append(m.Chunks, protocol.Chunk{Bytes: int64(len(data)), SHA256: digest(data)})
	}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return api.BatchUploadFile{IdempotencyKey: string(newID()), Manifest: body, CreateUploadRequest: api.CreateUploadRequest{FileID: m.FileID, VersionID: m.VersionID,
		Mode: protocol.Standard, ExpectedHead: "0", ChunkCount: int64(len(m.Chunks)), TransmittedBytes: m.TotalBytes, ManifestBytes: int64(len(body))}}
}

// One corrupted file is refused alone; a replayed batch returns the recorded
// results without storing anything twice.
func TestBatchRefusesPerFileAndReplaysIdempotently(t *testing.T) {
	s, db, data := fixture(t, StoragePolicy{})
	ctx := context.Background()
	a, b := []byte("first"), []byte("second")
	request := api.BatchUploadRequest{Files: []api.BatchUploadFile{batchFile(t, "a", a), batchFile(t, "bad", []byte("expected")), batchFile(t, "empty", nil), batchFile(t, "b", b)}}
	body := func() *bytes.Reader { return bytes.NewReader(bytes.Join([][]byte{a, []byte("tampered"), b}, nil)) }
	first, err := s.UploadBatch(ctx, owner, request, body())
	if err != nil {
		t.Fatal(err)
	}
	if first[1].Error == nil || first[1].Error.Code != api.InvalidRequest {
		t.Fatalf("tampered file: %+v", first[1])
	}
	for _, i := range []int{0, 2, 3} {
		if first[i].Result == nil || first[i].Result.State != protocol.UploadCommitted {
			t.Fatalf("file %d: %+v", i, first[i])
		}
	}
	// A replay's bytes are dropped unread: staging and flushing them again
	// would cost as much as the first attempt.
	again, err := s.UploadBatch(ctx, owner, request, bytes.NewReader(bytes.Repeat([]byte{0}, body().Len())))
	if err != nil {
		t.Fatal(err)
	}
	if again[1].Error == nil || again[1].Error.Code != api.InvalidRequest {
		t.Fatalf("replayed tampered file: %+v", again[1])
	}
	for _, i := range []int{0, 2, 3} {
		if *again[i].Result != *first[i].Result {
			t.Fatalf("replay %d: %+v != %+v", i, again[i].Result, first[i].Result)
		}
	}
	var files, chunks int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM files),(SELECT count(*) FROM chunks)`).Scan(&files, &chunks); err != nil || files != 3 || chunks != 2 {
		t.Fatalf("files=%d chunks=%d %v", files, chunks, err)
	}
	visible := 0
	walkObjects(t, filepath.Join(data, "test"), func() { visible++ })
	if visible != 3 {
		t.Fatalf("%d files browsable; replays and refusals must add none", visible)
	}
	assertNoObjects(t, data)
}

// A replay whose upload was deleted meanwhile has no bytes to publish: the
// batch fails as a whole so that its retry stores them.
func TestBatchReplayWithoutRecordFailsWholeBatch(t *testing.T) {
	s, _, _ := fixture(t, StoragePolicy{})
	file := batchFile(t, "gone", []byte("gone"))
	entry := database.BatchFile{Name: "gone", Manifest: file.Manifest, Replay: true, Transfer: database.Transfer{ID: newID(), FileID: file.FileID, VersionID: file.VersionID, Mode: file.Mode, IdempotencyKey: file.IdempotencyKey, ChunkCount: 1, TransmittedBytes: 4, ManifestBytes: file.ManifestBytes}}
	var typed api.Error
	if _, err := s.repo.CommitBatch(t.Context(), owner, []database.BatchFile{entry}, database.Capacity{Available: 1 << 20}, s.now()); err == nil || errors.As(err, &typed) {
		t.Fatalf("published a file without bytes: %v", err)
	}
	if page, err := s.Catalog(t.Context(), owner, ""); err != nil || len(page.Entries) != 0 {
		t.Fatalf("catalog: %+v %v", page, err)
	}
}

// Chunks may arrive in any order; each lands at its fixed offset and the
// finished file appears at its real path.
func TestChunksArriveInAnyOrderAndAssembleInTree(t *testing.T) {
	s, _, data := fixture(t, StoragePolicy{})
	ctx := context.Background()
	size := int64(1 << 20)
	contents := bytes.Repeat([]byte("abcdefgh"), int(2*size/8))
	contents = append(contents, []byte("tail!")...)
	parts := [][]byte{contents[:size], contents[size : 2*size], contents[2*size:]}
	m := protocol.Manifest{SchemaVersion: protocol.ManifestVersion1, Scope: protocol.Scope{ServerID: serverID, AccountID: owner}, FileID: newID(), VersionID: newID(),
		Mode: protocol.Standard, TotalBytes: int64(len(contents)), Standard: &protocol.StandardMetadata{Name: "large.bin"}}
	for i, part := range parts {
		m.Chunks = append(m.Chunks, protocol.Chunk{Index: int64(i), Bytes: int64(len(part)), SHA256: digest(part)})
	}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	u, _, err := s.Create(ctx, owner, string(newID()), api.CreateUploadRequest{FileID: m.FileID, VersionID: m.VersionID, Mode: protocol.Standard, ExpectedHead: "0",
		ChunkCount: 3, TransmittedBytes: m.TotalBytes, ManifestBytes: int64(len(body))})
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{2, 1, 0} {
		if _, _, err := s.PutChunk(ctx, owner, u.ID, int64(i), int64(len(parts[i])), digest(parts[i]), bytes.NewReader(parts[i])); err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
	}
	if _, err := s.Finalize(ctx, owner, u.ID, body); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(data, "test", "large.bin")); err != nil || !bytes.Equal(got, contents) {
		t.Fatalf("assembled file differs: %v", err)
	}
}

func TestNonFinalChunksMustShareOneSize(t *testing.T) {
	s, _, _ := fixture(t, StoragePolicy{})
	ctx := context.Background()
	size := int64(1 << 20)
	u, _, err := s.Create(ctx, owner, string(newID()), api.CreateUploadRequest{FileID: newID(), VersionID: newID(), Mode: protocol.Standard, ExpectedHead: "0",
		ChunkCount: 3, TransmittedBytes: 3*size + 10, ManifestBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	first := bytes.Repeat([]byte{1}, int(size+5))
	if _, _, err := s.PutChunk(ctx, owner, u.ID, 0, int64(len(first)), digest(first), bytes.NewReader(first)); err != nil {
		t.Fatal(err)
	}
	other := bytes.Repeat([]byte{2}, int(size))
	_, _, err = s.PutChunk(ctx, owner, u.ID, 1, int64(len(other)), digest(other), bytes.NewReader(other))
	code(t, err, api.InvalidRequest)
	last := bytes.Repeat([]byte{3}, 11)
	_, _, err = s.PutChunk(ctx, owner, u.ID, 2, int64(len(last)), digest(last), bytes.NewReader(last))
	code(t, err, api.InvalidRequest)
}

// The final chunk fixes the chunk size it implies before writing, so it can
// never be placed where it overlaps another chunk.
func TestFinalChunkClaimsChunkSize(t *testing.T) {
	s, db, _ := fixture(t, StoragePolicy{})
	ctx := context.Background()
	size := int64(1 << 20)
	u, _, err := s.Create(ctx, owner, string(newID()), api.CreateUploadRequest{FileID: newID(), VersionID: newID(), Mode: protocol.Standard, ExpectedHead: "0",
		ChunkCount: 3, TransmittedBytes: 2*size + 5, ManifestBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	odd := bytes.Repeat([]byte{4}, 6) // implies a non-integer chunk size
	_, _, err = s.PutChunk(ctx, owner, u.ID, 2, int64(len(odd)), digest(odd), bytes.NewReader(odd))
	code(t, err, api.InvalidRequest)
	last := bytes.Repeat([]byte{3}, 5)
	if _, _, err := s.PutChunk(ctx, owner, u.ID, 2, int64(len(last)), digest(last), bytes.NewReader(last)); err != nil {
		t.Fatal(err)
	}
	var claimed int64
	if err := db.QueryRow(`SELECT chunk_bytes FROM uploads WHERE id=?`, u.ID).Scan(&claimed); err != nil || claimed != size {
		t.Fatalf("chunk size %d, %v; want %d", claimed, err, size)
	}
	other := bytes.Repeat([]byte{2}, int(size+2))
	_, _, err = s.PutChunk(ctx, owner, u.ID, 0, int64(len(other)), digest(other), bytes.NewReader(other))
	code(t, err, api.InvalidRequest)
}

// Concurrent requests carrying different bytes for one index acknowledge
// exactly one of them, and the stored bytes are the acknowledged ones.
func TestConcurrentDifferentChunksKeepAcknowledgedBytes(t *testing.T) {
	s, _, data := fixture(t, StoragePolicy{})
	ctx := context.Background()
	size := 1 << 20
	for round := 0; round < 5; round++ {
		u, _, err := s.Create(ctx, owner, string(newID()), api.CreateUploadRequest{FileID: newID(), VersionID: newID(), Mode: protocol.Standard, ExpectedHead: "0",
			ChunkCount: 2, TransmittedBytes: int64(size) + 1, ManifestBytes: 1024})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		acknowledged := []protocol.Digest{}
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				part := bytes.Repeat([]byte{byte(i + 1)}, size)
				ack, created, err := s.PutChunk(ctx, owner, u.ID, 0, int64(size), digest(part), bytes.NewReader(part))
				if err == nil && created {
					mu.Lock()
					acknowledged = append(acknowledged, ack.Chunk.SHA256)
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if len(acknowledged) != 1 {
			t.Fatalf("round %d: %d acknowledgements", round, len(acknowledged))
		}
		stored, err := os.ReadFile(filepath.Join(data, ".serversend", "uploads", string(u.ID)))
		if err != nil || digest(stored[:size]) != acknowledged[0] {
			t.Fatalf("round %d: stored bytes differ from the acknowledged chunk: %v", round, err)
		}
	}
}

// A retry that overtakes its own interrupted request is told to come back,
// not that the upload conflicts.
func TestBusyChunkIsRetryable(t *testing.T) {
	s, _, _ := fixture(t, StoragePolicy{})
	ctx := context.Background()
	chunk := []byte("contents")
	u, _, err := s.Create(ctx, owner, string(newID()), api.CreateUploadRequest{FileID: newID(), VersionID: newID(), Mode: protocol.Standard, ExpectedHead: "0",
		ChunkCount: 1, TransmittedBytes: int64(len(chunk)), ManifestBytes: 1024})
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, _, e := s.PutChunk(ctx, owner, u.ID, 0, int64(len(chunk)), digest(chunk), reader)
		done <- e
	}()
	if _, err := writer.Write(chunk[:1]); err != nil { // the first request now holds the chunk
		t.Fatal(err)
	}
	_, _, err = s.PutChunk(ctx, owner, u.ID, 0, int64(len(chunk)), digest(chunk), bytes.NewReader(chunk))
	var failure api.Error
	if !errors.As(err, &failure) || !failure.Retryable() || failure.RetryAfterSeconds == 0 {
		t.Fatalf("busy chunk: %v", err)
	}
	_, _ = writer.Write(chunk[1:])
	writer.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// A resolved entry creates the file under its proposed ID, or becomes the
// next version of the visible file with that name. A replay returns the
// recorded result, and one request never names the same file twice.
func TestBatchResolvesTarget(t *testing.T) {
	s, db, data := fixture(t, StoragePolicy{})
	ctx := context.Background()
	send := func(contents []byte, files ...api.BatchUploadFile) []api.BatchUploadResult {
		t.Helper()
		for i := range files {
			files[i].ResolveTarget = true
		}
		results, err := s.UploadBatch(ctx, owner, api.BatchUploadRequest{Files: files}, bytes.NewReader(contents))
		if err != nil {
			t.Fatal(err)
		}
		return results
	}
	created := batchFile(t, "a", []byte("one"))
	first := send([]byte("one"), created)[0].Result
	if first == nil || first.State != protocol.UploadCommitted || first.FileID != created.FileID {
		t.Fatalf("created: %+v", first)
	}
	replacement := batchFile(t, "a", []byte("two"))
	second := send([]byte("two"), replacement)[0].Result
	if second == nil || second.State != protocol.UploadCommitted || second.FileID != created.FileID || second.VersionID != replacement.VersionID {
		t.Fatalf("replacement: %+v", second)
	}
	// The response was lost: the same entry, still naming its proposed ID.
	if again := send([]byte("two"), replacement)[0].Result; again == nil || *again != *second {
		t.Fatalf("replay: %+v != %+v", again, second)
	}
	changed := batchFile(t, "a", []byte("two"))
	changed.IdempotencyKey = replacement.IdempotencyKey
	if result := send([]byte("two"), changed)[0]; result.Error == nil || result.Error.Code != api.Conflict {
		t.Fatalf("reused key: %+v", result)
	}
	var files, versions int
	var stored []byte
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM files),(SELECT count(*) FROM versions WHERE file_id=?1),(SELECT manifest FROM versions WHERE file_id=?1 AND id=?2)`, created.FileID, replacement.VersionID).Scan(&files, &versions, &stored); err != nil || files != 1 || versions != 2 {
		t.Fatalf("files=%d versions=%d %v", files, versions, err)
	}
	var manifest protocol.Manifest
	if err := json.Unmarshal(stored, &manifest); err != nil || manifest.FileID != created.FileID || len(stored) != len(replacement.Manifest) {
		t.Fatalf("stored manifest names %s: %v", manifest.FileID, err)
	}
	if got, err := os.ReadFile(filepath.Join(data, "test", "a")); err != nil || string(got) != "two" {
		t.Fatalf("visible file: %q %v", got, err)
	}

	// Two entries for one name: the second is refused, not silently stacked.
	twice := send([]byte("xy"), batchFile(t, "b", []byte("x")), batchFile(t, "b", []byte("y")))
	if twice[0].Result == nil || twice[1].Error == nil || twice[1].Error.Code != api.Conflict {
		t.Fatalf("same name twice: %+v", twice)
	}
	// A manifest whose file ID cannot be renamed unambiguously is refused.
	odd := batchFile(t, "c", nil)
	odd.Manifest = bytes.Replace(odd.Manifest, []byte(`{`), []byte(`{"`+string(odd.FileID)+`":1,`), 1)
	odd.ManifestBytes = int64(len(odd.Manifest))
	if result := send(nil, odd)[0]; result.Error == nil || result.Error.Code != api.InvalidRequest {
		t.Fatalf("ambiguous manifest: %+v", result)
	}
}

// One request carries the advertised number of files.
func TestBatchCarriesAdvertisedFileCount(t *testing.T) {
	s, db, _ := fixture(t, StoragePolicy{})
	request := api.BatchUploadRequest{}
	var body []byte
	for i := range api.MaxBatchFiles {
		file := batchFile(t, "f"+strconv.Itoa(i), []byte{byte(i)})
		file.ResolveTarget = true
		request.Files, body = append(request.Files, file), append(body, byte(i))
	}
	limits := api.BatchLimits{MaxFiles: api.MaxBatchFiles, MaxBytes: api.MaxBatchBytes, MaxHeaderBytes: api.MaxBatchHeaderBytes}
	header, _ := json.Marshal(request)
	if _, err := api.DecodeBatchUpload(bytes.NewReader(header), s.Limits(), limits); err != nil {
		t.Fatalf("%d-byte header for %d files: %v", len(header), len(request.Files), err)
	}
	results, err := s.UploadBatch(context.Background(), owner, request, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i, result := range results {
		if result.Result == nil {
			t.Fatalf("file %d: %+v", i, result.Error)
		}
	}
	response, _ := json.Marshal(api.BatchUploadResponse{Results: results})
	if _, err := api.DecodeBatchUploadResponse(bytes.NewReader(response)); err != nil {
		t.Fatalf("%d-byte response: %v", len(response), err)
	}
	var files int
	if err := db.QueryRow(`SELECT count(*) FROM files`).Scan(&files); err != nil || files != api.MaxBatchFiles {
		t.Fatalf("files=%d %v", files, err)
	}
}
