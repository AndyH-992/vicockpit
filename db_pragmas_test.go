package main

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

// Every connection of the pool waits for a lock: busy_timeout and WAL come with the DSN, not from one
// Exec, which reached a single connection and left the others failing at once with SQLITE_BUSY
func TestEventDBPragmasOnEveryConnection(t *testing.T) {
	withTestEventDB(t)
	ctx := context.Background()
	var conns []*sql.Conn
	for i := 0; i < 3; i++ {
		c, err := eventDB.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	for i, c := range conns {
		var timeout int
		var mode string
		if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
			t.Fatal(err)
		}
		if err := c.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if timeout != 5000 || mode != "wal" {
			t.Errorf("connection %d: busy_timeout %d, journal_mode %s", i, timeout, mode)
		}
	}
}

// A second writer waits for the first instead of failing
func TestEventDBWriterWaitsForLock(t *testing.T) {
	withTestEventDB(t)
	if _, err := eventDB.Exec(`CREATE TABLE lock_test (x INTEGER)`); err != nil {
		t.Fatal(err)
	}
	tx, err := eventDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO lock_test VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := eventDB.Exec(`INSERT INTO lock_test VALUES (2)`)
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Errorf("second writer: %v", err)
	}
	var n int
	eventDB.QueryRow(`SELECT COUNT(*) FROM lock_test`).Scan(&n)
	if n != 2 {
		t.Errorf("rows = %d, want 2", n)
	}
}
