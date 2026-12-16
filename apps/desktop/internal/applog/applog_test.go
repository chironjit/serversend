package applog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestEntriesCarryTimeLevelAndAttributes(t *testing.T) {
	dir := t.TempDir()
	log := Open(dir)
	defer log.Close()
	log.Log("warn", "transfer waiting for the network", "task", 7, "error", errors.New("dial tcp 192.0.2.1:58443: connection refused\nsecond line"))
	log.Log("unknown-level", "application started")
	lines := strings.Split(strings.TrimSpace(read(t, log.Path())), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "time=") || !strings.Contains(lines[0], `level=WARN msg="transfer waiting for the network" task=7 error="dial tcp 192.0.2.1:58443: connection refused\nsecond line"`) || !strings.Contains(lines[1], "level=INFO") {
		t.Fatalf("unexpected entries: %q", lines)
	}
	if log.Path() != filepath.Join(dir, FileName) {
		t.Fatal(log.Path())
	}
}

func TestNilLogDiscards(t *testing.T) {
	var log *Log
	log.Log("error", "discarded")
	log.Close()
	if log.Path() != "" {
		t.Fatal("nil log has a path")
	}
}

func TestRotationBoundsSize(t *testing.T) {
	dir := t.TempDir()
	const limit = 2048
	log := open(dir, limit)
	defer log.Close()
	for i := range 400 {
		log.Log("info", "entry", "n", i, "padding", strings.Repeat("x", 40))
	}
	log.Log("info", "oversized", "padding", strings.Repeat("y", 2*limit))
	log.Close() // Windows lists an open file with a stale size
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Name() != FileName || entries[1].Name() != FileName+".1" {
		t.Fatalf("unexpected files: %v", entries)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Size() == 0 || info.Size() > limit {
			t.Fatalf("%s is %d bytes; limit %d", entry.Name(), info.Size(), limit)
		}
	}
	current, previous := read(t, log.Path()), read(t, log.Path()+".1")
	if !strings.Contains(current, "n=399") || strings.Contains(current+previous, "n=0 ") || strings.Contains(current+previous, "oversized") {
		t.Fatal("rotation kept the wrong entries")
	}
	// The newest entries are contiguous across the two files.
	first := strings.SplitN(current, "\n", 2)[0]
	var n int
	if _, err := fmt.Sscanf(first[strings.Index(first, " n=")+1:], "n=%d", &n); err != nil || !strings.Contains(previous, fmt.Sprintf("n=%d ", n-1)) {
		t.Fatalf("entries were lost at rotation: first=%q err=%v", first, err)
	}
}

func TestReopenAppendsAndCountsExistingSize(t *testing.T) {
	dir := t.TempDir()
	first := open(dir, 300)
	first.Log("info", "one", "padding", strings.Repeat("x", 100))
	first.Close()
	second := open(dir, 300)
	defer second.Close()
	second.Log("info", "two", "padding", strings.Repeat("x", 100))
	if got := read(t, second.Path()); !strings.Contains(got, "msg=two") || strings.Contains(got, "msg=one") {
		t.Fatalf("existing size was not counted toward the limit: %q", got)
	}
	if !strings.Contains(read(t, second.Path()+".1"), "msg=one") {
		t.Fatal("previous file lost")
	}
}

func TestFilesAreOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := filepath.Join(t.TempDir(), "ServerSend")
	path := filepath.Join(dir, FileName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A looser file left by hand is tightened when opened.
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	log := open(dir, 200)
	defer log.Close()
	for range 10 {
		log.Log("info", "entry", "padding", strings.Repeat("x", 50))
	}
	for _, name := range []string{path, path + ".1"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s has mode %v", name, info.Mode().Perm())
		}
	}
}

func TestSymlinkAtLogPathIsRefused(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, FileName)); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	log := Open(dir)
	defer log.Close()
	log.Log("error", "must not follow the link")
	if got := read(t, target); got != "untouched" {
		t.Fatalf("log followed a symlink: %q", got)
	}
	// Dangling links are refused too, rather than creating their target.
	dangling := filepath.Join(t.TempDir(), "missing")
	other := t.TempDir()
	if err := os.Symlink(dangling, filepath.Join(other, FileName)); err != nil {
		t.Fatal(err)
	}
	second := Open(other)
	defer second.Close()
	second.Log("error", "must not create the link target")
	if _, err := os.Lstat(dangling); !os.IsNotExist(err) {
		t.Fatal("log created a symlink's target")
	}
	// Logging resumes once the link is gone.
	if err := os.Remove(filepath.Join(dir, FileName)); err != nil {
		t.Fatal(err)
	}
	log.Log("info", "recovered")
	if !strings.Contains(read(t, log.Path()), "recovered") {
		t.Fatal("logging did not resume")
	}
}

func TestUnwritableDirectoryNeverFails(t *testing.T) {
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	log := Open(filepath.Join(blocked, "below-a-file"))
	log.Log("error", "dropped")
	log.Close()
}

func TestSecretsAreRedacted(t *testing.T) {
	log := Open(t.TempDir())
	defer log.Close()
	secrets := []string{"ACCESS-TOKEN-VALUE", "REFRESH-VALUE", "hunter2-password", "123456", "RECOVERY-CODE-VALUE", "VAULT-KEY-VALUE", "IDEMPOTENCY-VALUE", "CHALLENGE-VALUE", "secret-name.pdf", "CURSOR-VALUE"}
	log.Log("warn", "request failed with Authorization: Bearer ACCESS-TOKEN-VALUE",
		"access_token", secrets[0], "refresh_credential", secrets[1], "password", secrets[2], "code", secrets[3], "totp", secrets[3],
		"recovery_codes", []string{secrets[4]}, "vault_key", secrets[5], "Idempotency-Key", secrets[6], "challenge", secrets[7],
		"error", fmt.Errorf(`Get "https://files.example:58443/api/v1/catalog/target?parent_id=1&name=secret-name.pdf&cursor=CURSOR-VALUE": Authorization: Bearer ACCESS-TOKEN-VALUE rejected`),
		"origin", "https://files.example:58443")
	got := read(t, log.Path())
	for _, secret := range secrets {
		if strings.Contains(got, secret) {
			t.Fatalf("%q reached the log: %s", secret, got)
		}
	}
	for _, kept := range []string{"origin=https://files.example:58443", "https://files.example:58443/api/v1/catalog/target?[redacted]", "Bearer [redacted]"} {
		if !strings.Contains(got, kept) {
			t.Fatalf("%q missing from %s", kept, got)
		}
	}
}

func TestTypesDescribesTheChainWithoutMessages(t *testing.T) {
	err := fmt.Errorf("reading secret-name.pdf: %w", errors.Join(os.ErrNotExist, &os.PathError{Op: "open", Path: "/home/user/secret-name.pdf", Err: os.ErrPermission}))
	got := Types(err)
	if strings.Contains(got, "secret") || !strings.Contains(got, "*fmt.wrapError > *errors.joinError > *errors.errorString > *fs.PathError") {
		t.Fatal(got)
	}
	if Types(nil) != "" {
		t.Fatal("nil error has types")
	}
}
