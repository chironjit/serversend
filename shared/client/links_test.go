//go:build linux || darwin

package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/source"
)

func TestLinkRefusalAllowsOnlyContainedRelativeTargets(t *testing.T) {
	for _, test := range []struct {
		target string
		depth  int
		ok     bool
	}{
		{"file", 0, true}, {"./file", 0, true}, {"sub/dir/file", 0, true}, {".", 0, true},
		{"../typescript/bin/tsc", 1, true}, {"../../a", 2, true}, {"..", 1, true},
		{"..", 0, false}, {"../x", 0, false}, {"../../x", 1, false},
		{"/etc/passwd", 5, false}, {"//host/share", 5, false},
		{"a/../b", 5, false}, {"a/../../../x", 1, false}, // ".." after a name could climb through another link
		{`C:\Windows`, 5, false}, {`..\..\x`, 5, false}, {`\\host\share`, 5, false}, {"C:", 5, false},
		{"a//b", 5, false}, {"dir/", 5, false}, {"", 5, false}, {"a\x00b", 5, false}, {"a\nb", 5, false},
		{"NUL", 5, false}, {"x/con.txt", 5, false}, {strings.Repeat("a", 300), 5, false},
	} {
		if reason := LinkRefusal(test.target, test.depth); (reason == "") != test.ok {
			t.Errorf("%q at depth %d: refusal %q", test.target, test.depth, reason)
		}
	}
}

func restoreLinkFixture(t *testing.T) (string, *os.Root) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "root", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	root, err := openRestoreRoot(filepath.Join(dir, "root", "sub"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return dir, root
}

func TestRestoreLinkCreatesSafeLinksAndSkipsUnsafeOnes(t *testing.T) {
	dir, root := restoreLinkFixture(t)
	linkRoot, sub := filepath.Join(dir, "root"), filepath.Join(dir, "root", "sub")
	for name, target := range map[string]string{"beside": "file.txt", "up": "../other/file", "dangling": "missing"} {
		if err := restoreLink(root, name, filepath.Join(sub, name), linkRoot, target, "fail"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, err := os.Readlink(filepath.Join(sub, name)); err != nil || got != target {
			t.Fatalf("%s restored as %q, %v", name, got, err)
		}
		// Repeating a finished restore succeeds under every policy.
		if err := restoreLink(root, name, filepath.Join(sub, name), linkRoot, target, "fail"); err != nil {
			t.Fatalf("%s repeated: %v", name, err)
		}
	}
	for name, target := range map[string]string{"absolute": "/etc/passwd", "escaping": "../../outside", "climbing": "x/../../../outside", "foreign": `..\..\outside`} {
		err := restoreLink(root, name, filepath.Join(sub, name), linkRoot, target, "replace")
		if skip, ok := source.Skipped(err); !ok || !strings.HasPrefix(skip.Reason, "Symbolic link not restored") {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(sub, name)); !os.IsNotExist(err) {
			t.Fatalf("%s was created: %v", name, err)
		}
	}
	// The same target is refused when restored on its own, without its folder.
	if err := restoreLink(root, "alone", filepath.Join(sub, "alone"), sub, "../other/file", "replace"); !isSkip(err) {
		t.Fatalf("link outside a single-entry restore: %v", err)
	}
	if err := restoreLink(root, "x", filepath.Join(sub, "x"), filepath.Join(dir, "elsewhere"), "file", "replace"); err == nil || isSkip(err) {
		t.Fatalf("link outside its restore folder: %v", err)
	}
}

func isSkip(err error) bool { _, ok := source.Skipped(err); return ok }

func TestRestoreLinkNeverWritesThroughExistingEntries(t *testing.T) {
	dir, root := restoreLinkFixture(t)
	linkRoot, sub := filepath.Join(dir, "root"), filepath.Join(dir, "root", "sub")
	outside := filepath.Join(dir, "outside")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "outside-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	place := func(name, target string) string {
		t.Helper()
		path := filepath.Join(sub, name)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	untouched := func() {
		t.Helper()
		if data, err := os.ReadFile(outside); err != nil || string(data) != "outside" {
			t.Fatalf("outside file changed: %q %v", data, err)
		}
		if entries, err := os.ReadDir(filepath.Join(dir, "outside-dir")); err != nil || len(entries) != 0 {
			t.Fatalf("outside directory changed: %v %v", entries, err)
		}
	}
	kept := place("kept", outside)
	if err := restoreLink(root, "kept", kept, linkRoot, "file", "skip"); !isSkip(err) {
		t.Fatalf("skip policy: %v", err)
	}
	if err := restoreLink(root, "kept", kept, linkRoot, "file", "fail"); !errors.Is(err, ErrDestinationExists) {
		t.Fatalf("fail policy: %v", err)
	}
	if got, _ := os.Readlink(kept); got != outside {
		t.Fatalf("existing link changed to %q", got)
	}
	// Replace swaps the directory entry; the old link's target is untouched.
	for name, existing := range map[string]string{"to-file": outside, "to-dir": filepath.Join(dir, "outside-dir")} {
		path := place(name, existing)
		if err := restoreLink(root, name, path, linkRoot, "file", "replace"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got, _ := os.Readlink(path); got != "file" {
			t.Fatalf("%s is now %q", name, got)
		}
	}
	untouched()
	if err := os.Mkdir(filepath.Join(sub, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := restoreLink(root, "folder", filepath.Join(sub, "folder"), linkRoot, "file", "replace"); err == nil {
		t.Fatal("link replaced a directory")
	}
	// A restored link is never followed for later entries: neither a folder
	// nor a file is created through it.
	through := place("through", filepath.Join(dir, "outside-dir"))
	if err := EnsureRestoreDirectory(filepath.Join(through, "child")); err == nil {
		t.Fatal("directory created through a link")
	}
	if _, err := openRestoreRoot(through); err == nil {
		t.Fatal("restore root opened through a link")
	}
	untouched()
	entries, err := os.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".serversend-") {
			t.Fatalf("temporary entry left behind: %s", entry.Name())
		}
	}
}

func linkTestClient(transport http.RoundTripper, links bool) *Client {
	return &Client{origin: "https://127.0.0.1:58443", http: &http.Client{Transport: transport}, links: links, session: api.Session{ServerID: "11111111111111111111111111111111", AccountID: "22222222222222222222222222222222", AccessToken: "credential"}, limits: protocol.TransferLimits{MinChunkBytes: 4096, MaxChunkBytes: 4096, MaxRequestBytes: 65536, MaxManifestBytes: 65536, MaxChunks: 100}}
}

// Against a server from before link support, a link stays skipped without
// any request. (Such a server ignores links=1 and lists no link entries.)
func TestLinksFallBackAgainstOlderServer(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink("target", link); err != nil {
		t.Fatal(err)
	}
	older := linkTestClient(sourceRequestGuard{t}, false)
	if older.SupportsLinks(t.Context()) {
		t.Fatal("older server reported link support")
	}
	err = older.UploadLink(t.Context(), link, "", false)
	if skip, ok := source.Skipped(err); !ok || skip.Reason != LinksUnsupportedReason {
		t.Fatalf("link against older server: %v", err)
	}
}

// A current server stores the target text only; the link is never followed.
func TestUploadLinkSendsTargetTextAndNoContents(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret"), []byte("LINKED-CONTENT-CANARY"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "secret"), link); err != nil {
		t.Fatal(err)
	}
	var manifest protocol.Manifest
	reply := func(value any) (*http.Response, error) {
		body, _ := json.Marshal(value)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	}
	c := linkTestClient(sourceTestTransport(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		if bytes.Contains(body, []byte("CANARY")) {
			t.Fatal("link contents were sent")
		}
		switch {
		case r.Method == "GET" && r.URL.Path == api.BasePath+"/catalog/target":
			return reply(struct {
				Entry *api.CatalogEntry `json:"entry"`
			}{})
		case r.Method == "POST" && r.URL.Path == api.BasePath+"/uploads":
			var intent api.CreateUploadRequest
			if err := json.Unmarshal(body, &intent); err != nil || intent.ChunkCount != 0 || intent.TransmittedBytes != 0 {
				t.Fatalf("link intent %+v %v", intent, err)
			}
			return reply(api.Upload{ID: "44444444444444444444444444444444", CreateUploadRequest: intent, State: protocol.UploadOpen})
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/finalize"):
			if err := json.Unmarshal(body, &manifest); err != nil {
				t.Fatal(err)
			}
			return reply(api.FinalizeResult{UploadID: "44444444444444444444444444444444", FileID: manifest.FileID, VersionID: manifest.VersionID, State: protocol.UploadCommitted, HeadRevision: "1", CatalogRevision: "1"})
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL)
		return nil, nil
	}), true)
	if err := c.UploadLink(t.Context(), link, "", false); err != nil {
		t.Fatal(err)
	}
	if manifest.Standard == nil || manifest.Standard.LinkTarget != filepath.Join(root, "secret") || manifest.Standard.Name != "link" || len(manifest.Chunks) != 0 || manifest.TotalBytes != 0 {
		t.Fatalf("link manifest %+v", manifest)
	}
	// A link replaced by a file is not sent as a link.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(link, []byte("LINKED-CONTENT-CANARY"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := linkTestClient(sourceRequestGuard{t}, true).UploadLink(t.Context(), link, "", false); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("replaced link: %v", err)
	}
}
