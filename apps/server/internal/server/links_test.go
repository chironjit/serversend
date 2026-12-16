//go:build linux || darwin

package server

import (
	"bytes"
	"context"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chironjit/serversend/shared/api"
	"github.com/chironjit/serversend/shared/client"
	"github.com/chironjit/serversend/shared/protocol"
	"github.com/chironjit/serversend/shared/source"
	"github.com/chironjit/serversend/shared/vault"
)

// Symbolic links are stored as text: listed, versioned, trashed, purged and
// kept across a restart like files, and never created on the data volume.
func TestSymbolicLinksAreStoredAsTextEndToEnd(t *testing.T) {
	config := fixture(t)
	s, err := New(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, listener) }()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			cancel()
			<-done
			_ = s.Close()
		}
	}
	t.Cleanup(stop)
	origin := "https://" + listener.Addr().String()
	probe, err := client.Probe(t.Context(), origin)
	if err != nil {
		t.Fatal(err)
	}
	issued, err := s.Accounts().BootstrapAdmin(t.Context(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	admin, _ := onboardedClient(t, origin, probe.Fingerprint, "admin", issued.TemporaryPassword)
	user, err := admin.CreateUser(t.Context(), "linker")
	if err != nil {
		t.Fatal(err)
	}
	c, _ := onboardedClient(t, origin, probe.Fingerprint, "linker", user.TemporaryPassword)
	account, _ := c.Account()

	local, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(local, "outside-secret")
	if err := os.WriteFile(outside, []byte("never uploaded"), 0o600); err != nil {
		t.Fatal(err)
	}
	tree := filepath.Join(local, "tree")
	if err := os.Mkdir(tree, 0o700); err != nil {
		t.Fatal(err)
	}
	targets := map[string]string{"relative": "real.txt", "dangling": "missing/thing", "absolute": outside, "escaping": "../outside-secret", "directory": "."}
	folder, err := c.CreateDirectory(t.Context(), "", "tree")
	if err != nil {
		t.Fatal(err)
	}
	for name, target := range targets {
		if err := os.Symlink(target, filepath.Join(tree, name)); err != nil {
			t.Fatal(err)
		}
		if err := c.UploadLink(t.Context(), filepath.Join(tree, name), folder.ID, false); err != nil {
			t.Fatalf("upload link %s: %v", name, err)
		}
	}
	list := func() map[string]api.CatalogEntry {
		t.Helper()
		page, err := c.CatalogFolderPage(t.Context(), folder.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		entries := map[string]api.CatalogEntry{}
		for _, entry := range page.Entries {
			entries[entry.Standard.Name] = entry
		}
		return entries
	}
	entries := list()
	if len(entries) != len(targets) {
		t.Fatalf("listed %d entries", len(entries))
	}
	for name, target := range targets {
		if entry := entries[name]; entry.Kind != api.Link || entry.Standard.LinkTarget != target {
			t.Fatalf("%s listed as %+v %+v", name, entry, entry.Standard)
		}
	}

	// An unchanged link is not stored again; a changed target is a new version.
	relative := filepath.Join(tree, "relative")
	if err := c.UploadLink(t.Context(), relative, folder.ID, false); err != nil {
		t.Fatal(err)
	}
	versions := func() []api.VersionInfo {
		t.Helper()
		page, err := c.History(t.Context(), entries["relative"].ID, "")
		if err != nil {
			t.Fatal(err)
		}
		return page.Versions
	}
	if got := versions(); len(got) != 1 {
		t.Fatalf("unchanged link has %d versions", len(got))
	}
	if err := os.Remove(relative); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other.txt", relative); err != nil {
		t.Fatal(err)
	}
	if err := c.UploadLink(t.Context(), relative, folder.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := versions(); len(got) != 2 {
		t.Fatalf("changed link has %d versions", len(got))
	}
	changed := list()["relative"]
	if changed.ID != entries["relative"].ID || changed.Standard.LinkTarget != "other.txt" {
		t.Fatalf("changed link listed as %+v", changed.Standard)
	}
	if err := c.SelectVersion(t.Context(), changed.ID, entries["relative"].HeadVersionID, changed.HeadRevision); err != nil {
		t.Fatal(err)
	}
	if selected := list()["relative"]; selected.Kind != api.Link || selected.Standard.LinkTarget != "real.txt" {
		t.Fatalf("selected version listed as %+v", selected.Standard)
	}

	// A regular file uploaded over a link becomes the current version, and
	// an earlier link version restores as a link.
	if err := os.Remove(filepath.Join(tree, "directory")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "directory"), []byte("now a file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UploadTo(t.Context(), filepath.Join(tree, "directory"), folder.ID, nil); err != nil {
		t.Fatal(err)
	}
	if replaced := list()["directory"]; replaced.Kind != api.File || replaced.ID != entries["directory"].ID {
		t.Fatalf("file over link listed as %+v", replaced)
	}

	// Trash, trash restore and purge treat a link like a file.
	if err := c.DeleteEntry(t.Context(), entries["absolute"].ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteEntry(t.Context(), entries["dangling"].ID); err != nil {
		t.Fatal(err)
	}
	trash, err := c.TrashPage(t.Context(), "")
	if err != nil || len(trash.Entries) != 2 {
		t.Fatalf("trash: %+v %v", trash, err)
	}
	for _, entry := range trash.Entries {
		if entry.Kind != api.Link || entry.Standard.LinkTarget != targets[entry.Standard.Name] {
			t.Fatalf("trashed link listed as %+v", entry)
		}
	}
	if err := c.RestoreTrash(t.Context(), entries["absolute"].ID); err != nil {
		t.Fatal(err)
	}
	if err := c.PurgeTrash(t.Context(), entries["dangling"].ID); err != nil {
		t.Fatal(err)
	}
	after := list()
	if _, purged := after["dangling"]; purged || after["absolute"].Kind != api.Link {
		t.Fatalf("after trash: %+v", after)
	}

	// Restore recreates only the contained relative link.
	restored, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Download(t.Context(), after["relative"], filepath.Join(restored, "relative"), nil); err != nil {
		t.Fatal(err)
	}
	if target, err := os.Readlink(filepath.Join(restored, "relative")); err != nil || target != "real.txt" {
		t.Fatalf("restored link %q %v", target, err)
	}
	for _, name := range []string{"absolute", "escaping"} {
		err := c.Download(t.Context(), after[name], filepath.Join(restored, name), nil)
		if _, skipped := source.Skipped(err); !skipped {
			t.Fatalf("%s link restore: %v", name, err)
		}
		if _, err := os.Lstat(filepath.Join(restored, name)); !os.IsNotExist(err) {
			t.Fatalf("%s link was created: %v", name, err)
		}
	}

	// A private link keeps its name and target inside the encrypted metadata.
	scope := protocol.Scope{ServerID: account.ServerID, AccountID: account.AccountID}
	envelope, _, key, err := vault.Create(scope, "vault passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if err = c.PutVault(t.Context(), envelope); err != nil {
		t.Fatal(err)
	}
	if err = c.SetVaultKey(key, time.Hour); err != nil {
		t.Fatal(err)
	}
	privateFolder, err := c.CreatePrivateDirectory(t.Context(), "", "private-folder")
	if err != nil {
		t.Fatal(err)
	}
	privateLink := filepath.Join(local, "private-link-name-canary")
	if err := os.Symlink("private-link-target-canary", privateLink); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second upload finds the stored link unchanged
		if err := c.UploadLink(t.Context(), privateLink, privateFolder.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	privatePage, err := c.CatalogFolderPage(t.Context(), privateFolder.ID, "")
	if err != nil || len(privatePage.Entries) != 1 || privatePage.Entries[0].Mode != protocol.Private || privatePage.Entries[0].Kind != api.File {
		t.Fatalf("private listing: %+v %v", privatePage, err)
	}
	if history, err := c.History(t.Context(), privatePage.Entries[0].ID, ""); err != nil || len(history.Versions) != 1 {
		t.Fatalf("private link versions: %+v %v", history, err)
	}
	name, target, err := c.PrivateNameAndLink(t.Context(), privatePage.Entries[0])
	if err != nil || name != "private-link-name-canary" || target != "private-link-target-canary" {
		t.Fatalf("private link %q -> %q: %v", name, target, err)
	}
	if err := c.Download(t.Context(), privatePage.Entries[0], filepath.Join(restored, "private"), nil); err != nil {
		t.Fatal(err)
	}
	if got, err := os.Readlink(filepath.Join(restored, "private")); err != nil || got != target {
		t.Fatalf("restored private link %q %v", got, err)
	}

	// The data volume holds an empty regular file per link and no real link,
	// before and after a restart with startup reconciliation.
	noLinks := func() {
		t.Helper()
		found := 0
		err := filepath.WalkDir(config.DataDir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				t.Errorf("real link on the data volume: %s", path)
			}
			if strings.Contains(path, "canary") {
				t.Errorf("private link name on the data volume: %s", path)
			}
			if strings.HasPrefix(path, filepath.Join(config.DataDir, "linker", "tree")+string(filepath.Separator)) {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if name := entry.Name(); name != "directory" && (!info.Mode().IsRegular() || info.Size() != 0) {
					t.Errorf("link %s is stored as %v with %d bytes", name, info.Mode(), info.Size())
				}
				found++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if found != 4 {
			t.Fatalf("%d entries in the stored folder", found)
		}
	}
	noLinks()
	stop()
	for _, dir := range []string{config.ConfigDir, config.DataDir} {
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			raw, err := os.ReadFile(path)
			if bytes.Contains(raw, []byte("private-link-")) {
				t.Errorf("private link name or target readable in %s", path)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	restarted, err := New(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	page, err := restarted.transfers.CatalogPage(t.Context(), account.AccountID, folder.ID, api.PageRequest{Limit: api.DefaultPageSize})
	if err != nil || len(page.Entries) != 4 {
		t.Fatalf("after restart: %+v %v", page, err)
	}
	for _, entry := range page.Entries {
		want := map[string]string{"relative": "real.txt", "absolute": outside, "escaping": "../outside-secret"}[entry.Standard.Name]
		if (entry.Kind == api.Link) != (want != "") || entry.Standard.LinkTarget != want || entry.Mode != protocol.Standard {
			t.Fatalf("after restart %s listed as %+v", entry.Standard.Name, entry)
		}
	}
	noLinks()
}
