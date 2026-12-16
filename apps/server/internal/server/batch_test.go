package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/source"
)

func TestBatchUploadEndToEnd(t *testing.T) {
	config := fixture(t)
	s, err := New(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, listener) }()
	t.Cleanup(func() { cancel(); <-done })
	origin, pin := "https://"+listener.Addr().String(), ""
	probe, err := client.Probe(t.Context(), origin)
	if err != nil {
		t.Fatal(err)
	}
	pin = probe.Fingerprint
	issued, err := s.Accounts().BootstrapAdmin(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := onboardedClient(t, origin, pin, "admin", issued.TemporaryPassword)
	user, err := admin.CreateUser(t.Context(), "batcher")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := onboardedClient(t, origin, pin, "batcher", user.TemporaryPassword)
	if !c.SupportsBatch(t.Context()) {
		t.Fatal("server does not advertise batch uploads")
	}
	folder, err := c.CreateDirectory(t.Context(), "", "Small files")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	fixtures := map[string][]byte{}
	files := []client.BatchFile{}
	for name, size := range map[string]int{"empty": 0, "one": 1, "note.txt": 1234, "limit.bin": client.MaxBatchFileBytes} {
		path, data := writeFixture(t, dir, name, size)
		fixtures[name] = data
		files = append(files, client.BatchFile{Path: path, Parent: folder.ID})
	}
	large, _ := writeFixture(t, dir, "large.bin", client.MaxBatchFileBytes+1)
	link := filepath.Join(filepath.Dir(large), "link")
	if err := os.Symlink(large, link); err != nil {
		t.Fatal(err)
	}
	files = append(files, client.BatchFile{Path: large, Parent: folder.ID}, client.BatchFile{Path: link, Parent: folder.ID},
		client.BatchFile{Path: filepath.Join(dir, "missing"), Parent: folder.ID})

	outcomes, err := c.UploadBatch(t.Context(), files)
	if err != nil || len(outcomes) != len(files) {
		t.Fatalf("batch: %d outcomes, %v", len(outcomes), err)
	}
	for i, outcome := range outcomes[:4] {
		if outcome.Err != nil || outcome.Result.State != protocol.UploadCommitted {
			t.Fatalf("file %d: %+v", i, outcome)
		}
	}
	if _, skipped := source.Skipped(outcomes[5].Err); outcomes[4].Err == nil || !skipped || outcomes[6].Err == nil {
		t.Fatalf("refusals: %v / %v / %v", outcomes[4].Err, outcomes[5].Err, outcomes[6].Err)
	}

	page, err := c.CatalogFolder(t.Context(), folder.ID)
	if err != nil || len(page.Entries) != len(fixtures) {
		t.Fatalf("catalog: %+v %v", page, err)
	}
	restored := t.TempDir()
	for _, entry := range page.Entries {
		destination := filepath.Join(restored, entry.Standard.Name)
		if err := c.Download(t.Context(), entry, destination, nil); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(destination); err != nil || !bytes.Equal(data, fixtures[entry.Standard.Name]) {
			t.Fatalf("restored %s differs: %v", entry.Standard.Name, err)
		}
	}

	// Recover a crash after batch publication but before its result was saved.
	var group sync.WaitGroup
	for i := range 8 {
		path, _ := writeFixture(t, dir, fmt.Sprintf("durable-%d", i), 1024)
		group.Go(func() {
			var cp client.UploadCheckpoint
			var saved []byte
			lost := errors.New("simulated exit before result checkpoint")
			_, err := c.UploadResumable(t.Context(), path, folder.ID, &cp, func(cp *client.UploadCheckpoint) error {
				if cp.Result != nil {
					return lost
				}
				saved, _ = json.Marshal(cp)
				return nil
			}, nil)
			if !errors.Is(err, lost) {
				t.Errorf("publication: %v", err)
				return
			}
			result := *cp.Result
			cp = client.UploadCheckpoint{}
			if err := json.Unmarshal(saved, &cp); err != nil {
				t.Error(err)
				return
			}
			recovered, err := c.UploadResumable(t.Context(), path, folder.ID, &cp, func(*client.UploadCheckpoint) error { return nil }, nil)
			if err != nil || recovered != result {
				t.Errorf("recovery changed result: %+v / %+v, %v", result, recovered, err)
				return
			}
			history, err := c.History(t.Context(), result.FileID, "")
			if err != nil || len(history.Versions) != 1 {
				t.Errorf("recovery duplicated version: %+v, %v", history, err)
			}
		})
	}
	group.Wait()

	// A taken name becomes that file's next version: the server resolves the
	// target, and the stored manifest names the file it chose.
	var note api.CatalogEntry
	for _, entry := range page.Entries {
		if entry.Standard.Name == "note.txt" {
			note = entry
		}
	}
	path, data := writeFixture(t, t.TempDir(), "note.txt", 2000)
	var cp client.UploadCheckpoint
	replaced, err := c.UploadResumable(t.Context(), path, folder.ID, &cp, func(*client.UploadCheckpoint) error { return nil }, nil)
	if err != nil || replaced.FileID != note.ID || cp.Manifest.FileID != note.ID || !cp.ResolveTarget {
		t.Fatalf("replacement: %+v, %v", replaced, err)
	}
	if history, err := c.History(t.Context(), note.ID, ""); err != nil || len(history.Versions) != 2 {
		t.Fatalf("replacement history: %+v, %v", history, err)
	}
	note.HeadVersionID, note.HeadRevision = replaced.VersionID, replaced.HeadRevision
	destination := filepath.Join(restored, "replaced")
	if err := c.Download(t.Context(), note, destination, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(destination); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("replaced file differs: %v", err)
	}

	// Many small files share requests far beyond the legacy 256 per batch.
	many := t.TempDir()
	var failed atomic.Int64
	for i := range 1500 {
		path, _ := writeFixture(t, many, fmt.Sprintf("many-%d", i), 16)
		group.Go(func() {
			var cp client.UploadCheckpoint
			if _, err := c.UploadResumable(t.Context(), path, folder.ID, &cp, func(*client.UploadCheckpoint) error { return nil }, nil); err != nil {
				failed.Add(1)
			}
		})
	}
	group.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d of 1500 small uploads failed", failed.Load())
	}

	// Deleting the folder removes every batched object.
	if err := c.DeleteEntry(t.Context(), folder.ID); err != nil {
		t.Fatal(err)
	}
	_ = filepath.WalkDir(filepath.Join(config.DataDir, "objects"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			t.Errorf("object left after deletion: %s", path)
		}
		return nil
	})
	outcomes, err = c.UploadBatch(t.Context(), files[:1])
	var refused api.Error
	if err != nil || !errors.As(outcomes[0].Err, &refused) || refused.Code != api.Conflict {
		t.Fatalf("upload into deleted folder: %v %v", outcomes, err)
	}
}
