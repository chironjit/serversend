//go:build linux || darwin

package source

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

func TestSpecialFilesArePolicySkipsWithoutBlocking(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "fifo")
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := Open(path)
	if f != nil {
		f.Close()
		t.Fatal("opened fifo")
	}
	if skip, ok := Skipped(err); !ok || skip.Reason == LinkReason {
		t.Fatalf("special file classification: %v", err)
	}
}

func TestReplacementBetweenDiscoveryAndOpenCannotReadLinkTarget(t *testing.T) {
	for _, ancestor := range []bool{false, true} {
		t.Run(map[bool]string{false: "file", true: "ancestor"}[ancestor], func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			outside := filepath.Join(root, "outside")
			if err := os.Mkdir(outside, 0700); err != nil {
				t.Fatal(err)
			}
			writeSource(t, filepath.Join(outside, "data"), "must never read")
			source := filepath.Join(root, "source")
			if err := os.Mkdir(source, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(source, "data")
			writeSource(t, path, "eligible original")
			name, target, replace := "data", filepath.Join(outside, "data"), path
			if ancestor {
				name, target, replace = "source", outside, source
			}
			f, err := openWithHook(path, func(component string) {
				if component != name {
					return
				}
				if err := os.Rename(replace, replace+"-old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, replace); err != nil {
					t.Fatal(err)
				}
			})
			if f != nil {
				f.Close()
				t.Fatal("opened replacement link")
			}
			if _, ok := Skipped(err); !ok {
				t.Fatalf("replacement was not a link skip: %v", err)
			}
		})
	}
}

func TestHeldHandleReadsOriginalAfterPathReplacement(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "file")
	writeSource(t, path, "original")
	target := filepath.Join(root, "target")
	writeSource(t, target, "outside contents")
	f, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := os.Rename(path, path+"-old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(f)
	if err != nil || string(data) != "original" {
		t.Fatalf("%q %v", data, err)
	}
}

func TestPermissionFailureIsNotASkip(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses source permissions; unprivileged native gate remains")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "unreadable")
	writeSource(t, path, "secret")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0600) })
	f, err := Open(path)
	if f != nil {
		f.Close()
		t.Fatal("opened unreadable fixture")
	}
	if err == nil {
		t.Fatal("permission failure succeeded")
	}
	if _, ok := Skipped(err); ok {
		t.Fatal("permission error hidden as policy skip")
	}
}

func TestReadLinkReturnsTargetTextWithoutFollowing(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeSource(t, filepath.Join(root, "file"), "contents must never be read")
	if err := os.Mkdir(filepath.Join(root, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"to-file": "file", "to-dir": "dir", "dangling": "../missing/x", "absolute": "/etc/passwd", "odd": "./a//b/"} {
		path := filepath.Join(root, name)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		if f, err := Open(path); f != nil || err == nil {
			t.Fatalf("%s: link was opened", name)
		} else if skip, ok := Skipped(err); !ok || skip.Reason != LinkReason {
			t.Fatalf("%s: %v", name, err)
		}
		got, err := ReadLink(path)
		if err != nil || got != target {
			t.Fatalf("%s: target %q, %v; want %q", name, got, err, target)
		}
	}
	// A link in an ancestor is refused, not traversed.
	if _, err := ReadLink(filepath.Join(root, "to-dir", "anything")); err == nil {
		t.Fatal("read a link through a linked ancestor")
	} else if skip, ok := Skipped(err); !ok || skip.Reason != LinkReason {
		t.Fatalf("linked ancestor: %v", err)
	}
	if _, err := ReadLink(filepath.Join(root, "file")); !errors.Is(err, ErrNotLink) {
		t.Fatalf("regular file: %v", err)
	}
}

func TestReadLinkAfterLinkIsReplacedByFile(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "entry")
	if err := os.Symlink("target", path); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("link was opened")
	}
	// Discovery saw a link; a regular file now has its name.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeSource(t, path, "private contents")
	if target, err := ReadLink(path); !errors.Is(err, ErrNotLink) {
		t.Fatalf("replaced link read as %q, %v", target, err)
	}
}
