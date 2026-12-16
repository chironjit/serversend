//go:build linux || darwin

package transfer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/source"
)

// A folder's links are queued and stored as links on a server that supports
// them; what is still skipped is summarised per selection, not listed as rows.
func TestDurableFolderUploadStoresLinksAndSummarisesSkips(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(root, "tree")
	if err = os.Mkdir(tree, 0700); err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{"relative": "../lib/tool", "absolute": "/usr/bin/env", "dangling": "nowhere"}
	for name, target := range targets {
		if err = os.Symlink(target, filepath.Join(tree, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"pipe-a", "pipe-b"} {
		if err = syscall.Mkfifo(filepath.Join(tree, name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	stored := map[string]string{}
	intents := map[string]api.CreateUploadRequest{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reply := func(value any) { _ = json.NewEncoder(w).Encode(value) }
		switch path := strings.TrimPrefix(r.URL.Path, api.BasePath); {
		case path == "/sessions":
			reply(api.Session{ServerID: "11111111111111111111111111111111", AccountID: "22222222222222222222222222222222", AccessToken: "memory-session"})
		case path == "/capabilities":
			reply(api.Capabilities{ProtocolVersions: []protocol.Version{protocol.Version1}, Transports: []api.Transport{api.HTTP2}, Features: []string{api.FeatureLinks}, Limits: protocol.TransferLimits{MinChunkBytes: 4096, MaxChunkBytes: 4096, MaxRequestBytes: 65536, MaxManifestBytes: 65536, MaxChunks: 100}})
		case path == "/directories":
			reply(api.CatalogEntry{ID: "66666666666666666666666666666666", Kind: api.Directory, Mode: protocol.Standard, HeadRevision: "1", Standard: &protocol.StandardMetadata{Name: "tree"}})
		case path == "/catalog/target":
			reply(struct {
				Entry *api.CatalogEntry `json:"entry"`
			}{nil})
		case path == "/uploads":
			var intent api.CreateUploadRequest
			if json.NewDecoder(r.Body).Decode(&intent) != nil || intent.ChunkCount != 0 || intent.TransmittedBytes != 0 {
				t.Errorf("link admitted with contents: %+v", intent)
			}
			intents[string(intent.VersionID)] = intent
			reply(api.Upload{ID: intent.VersionID, CreateUploadRequest: intent, State: protocol.UploadOpen})
		case strings.HasSuffix(path, "/finalize"):
			var manifest protocol.Manifest
			if json.NewDecoder(r.Body).Decode(&manifest) != nil || manifest.Standard == nil {
				t.Error("unreadable link manifest")
				return
			}
			stored[manifest.Standard.Name] = manifest.Standard.LinkTarget
			reply(api.FinalizeResult{UploadID: manifest.VersionID, FileID: manifest.FileID, VersionID: manifest.VersionID, State: protocol.UploadCommitted, CatalogRevision: "1", HeadRevision: "1"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(404)
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	sum := sha256.Sum256(server.Certificate().Raw)
	c := durableFixtureClient(t, server.URL, hex.EncodeToString(sum[:]))
	scope := protocol.Scope{ServerID: "11111111111111111111111111111111", AccountID: "22222222222222222222222222222222"}
	store, err := openDurable(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.db.Close()
	batch, err := store.create(t.Context(), scope, "tree", []durableTask{{Kind: "scan_upload", Name: "tree", Payload: durablePayload{Path: tree}}})
	if err != nil {
		t.Fatal(err)
	}
	q := durableFixtureQueue(t, store, c)
	for {
		task, err := store.claim(t.Context(), scope)
		if err != nil {
			break // nothing left to run
		}
		q.run(t.Context(), c, task)
	}
	mu.Lock()
	for name, target := range targets {
		if stored[name] != target {
			t.Errorf("link %s stored as %q, want %q", name, stored[name], target)
		}
	}
	if len(stored) != len(targets) {
		t.Errorf("stored %v", stored)
	}
	mu.Unlock()

	items, err := store.items(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.State == "skipped" || strings.HasPrefix(item.Name, "pipe") {
			t.Errorf("skipped item listed as a row: %+v", item)
		}
	}
	if len(items) != 4 { // the folder and its three links
		t.Errorf("listed %d rows", len(items))
	}
	batches, err := store.batches(t.Context(), scope)
	if err != nil || len(batches) != 1 || batches[0].ID != batch {
		t.Fatalf("%+v %v", batches, err)
	}
	if b := batches[0]; b.Skipped != 2 || b.Completed != 3 || b.State != "done_with_skips" || len(b.SkippedItems) != 2 || !strings.HasPrefix(b.SkippedItems[0].Path, tree) {
		t.Fatalf("summary %+v", b)
	}
	reasons, err := store.skipReasons(t.Context(), batch)
	if err != nil || len(reasons) != 1 || reasons[0].Count != 2 || !strings.HasPrefix(reasons[0].Reason, "Unsupported special file") || strings.Contains(reasons[0].Reason, root) {
		t.Fatalf("reasons %+v %v", reasons, err)
	}
}

func TestInMemorySkipsAreCountedByReason(t *testing.T) {
	b := &Batch{}
	for i := 0; i < 250; i++ {
		b.addSkip(&source.SkipError{Path: "/tree/link", Reason: source.LinkReason})
	}
	b.addSkip(&source.SkipError{Path: "/tree/pipe", Reason: "Unsupported special file skipped"})
	if b.Skipped != 251 || len(b.SkippedItems) != maxSkippedItems || len(b.SkippedReasons) != 2 || b.SkippedReasons[0].Count != 250 || b.SkippedReasons[1].Count != 1 {
		t.Fatalf("%d skipped, %d listed, reasons %+v", b.Skipped, len(b.SkippedItems), b.SkippedReasons)
	}
}

func TestLinkRootIsTheSelectedTopLevelFolder(t *testing.T) {
	for _, test := range []struct{ root, path, want string }{
		{"/dest", "/dest/project/node_modules/.bin/tsc", "/dest/project"},
		{"/dest", "/dest/project/link", "/dest/project"},
		{"/dest", "/dest/link", "/dest"},
		{"", "/dest/a/link", "/dest/a"},
		{"/other", "/dest/a/link", "/dest/a"},
	} {
		if got := linkRoot(durablePayload{Root: test.root, Path: test.path}); got != test.want {
			t.Errorf("root %q path %q: %q, want %q", test.root, test.path, got, test.want)
		}
	}
}

func TestRestorePlannerQueuesLinkEntries(t *testing.T) {
	folder := restoreDirectoryEntry("11111111111111111111111111111111", "", "folder")
	link := api.CatalogEntry{ID: "33333333333333333333333333333333", ParentID: folder.ID, Kind: api.Link, Mode: protocol.Standard, HeadRevision: "1", HeadVersionID: "44444444444444444444444444444444", Standard: &protocol.StandardMetadata{Name: "link", LinkTarget: "../x"}}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("links") != "1" {
			t.Errorf("listing did not ask for link entries: %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(api.CatalogPage{Page: api.Page{Snapshot: "55555555555555555555555555555555"}, CatalogRevision: "7", Entries: []api.CatalogEntry{link}})
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	digest := sha256.Sum256(server.Certificate().Raw)
	c, err := client.New(server.URL, hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	page, err := PlanRestoreDirectory(t.Context(), c, folder, filepath.Join(root, "folder"), "", "fail")
	if err != nil || len(page.Tasks) != 1 || page.Tasks[0].Kind != "download" || page.Tasks[0].Entry.Kind != api.Link || page.Tasks[0].Path != filepath.Join(root, "folder", "link") {
		t.Fatalf("%+v %v", page, err)
	}
}
