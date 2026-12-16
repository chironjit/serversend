package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestReaderDoesNotWaitForWriterAndCannotWrite(t *testing.T) {
	name := filepath.Join(t.TempDir(), "reader.sqlite")
	db, err := Open(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE notes(body TEXT); INSERT INTO notes VALUES('committed')`); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReader(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	tx, err := db.Begin() // holds the write lock, as a long transfer write would
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO notes VALUES('pending')`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var count int
	if err := reader.QueryRowContext(ctx, `SELECT count(*) FROM notes`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("read beside an open write: count=%d err=%v", count, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := reader.QueryRow(`SELECT count(*) FROM notes`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("read after commit: count=%d err=%v", count, err)
	}
	if _, err := reader.Exec(`INSERT INTO notes VALUES('refused')`); err == nil {
		t.Fatal("reader accepted a write")
	}
}
