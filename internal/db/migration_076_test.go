package db

import (
	"context"
	"testing"
)

// Migration 076 (#1810) moves failed rows to the tier Fail would give them, and
// leaves every other row, and a failed row at webhook priority, alone.
func TestMigration076MovesFailedRows(t *testing.T) {
	ctx := context.Background()
	dbh, provider := openAtVersionAppPragmas(t, 75)
	rows := []struct {
		id                 int
		status, wordState  string
		priority, attempts int
		upgrade, want      int
	}{
		{1, "failed", "", -100, 1, 0, -25},
		{2, "failed", "", 0, 3, 0, -25},
		{3, "failed", "", -100, 4, 0, -50},
		{4, "failed", "", -50, 1, 1, -50},
		{5, "failed", "queued", -100, 1, 0, -100},
		{6, "deferred", "", -100, 1, 0, -100},
		{7, "pending", "", 0, 0, 0, 0},
		{8, "done", "", -100, 2, 0, -100},
		{9, "failed", "", 10, 1, 0, 10},
		{10, "failed", "", 10, 4, 1, 10},
	}
	for _, r := range rows {
		if _, err := dbh.ExecContext(ctx, `INSERT INTO work_queue (id, artist, title, artist_key, title_key, status, priority, attempts, upgrade_queued, word_timing_state)
		      VALUES (?, 'A', 'T', 'a', ?, ?, ?, ?, ?, NULLIF(?, ''))`, r.id, r.id, r.status, r.priority, r.attempts, r.upgrade, r.wordState); err != nil {
			t.Fatal(err)
		}
	}
	check := func() {
		t.Helper()
		for _, r := range rows {
			var got int
			if err := dbh.QueryRowContext(ctx, `SELECT priority FROM work_queue WHERE id = ?`, r.id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != r.want {
				t.Errorf("row %d priority = %d; want %d", r.id, got, r.want)
			}
		}
	}
	if _, err := provider.UpTo(ctx, 76); err != nil {
		t.Fatal(err)
	}
	check()
	if _, err := provider.DownTo(ctx, 75); err != nil {
		t.Fatal(err)
	}
	check()
}
