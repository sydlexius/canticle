package queue

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sydlexius/canticle/internal/models"
)

type goneRow struct {
	status, lastErr string
	armed, misses   int
	mark            sql.NullString
	outcome         string
}

func readGone(t *testing.T, dbh *sql.DB, id int64) (r goneRow) {
	t.Helper()
	if err := dbh.QueryRow(`SELECT status, last_error, upgrade_queued, upgrade_miss_count, source_gone_at, COALESCE(outcome_type, '')
        FROM work_queue WHERE id = ?`, id).Scan(&r.status, &r.lastErr, &r.armed, &r.misses, &r.mark, &r.outcome); err != nil {
		t.Fatal(err)
	}
	return r
}

const goneTrip = "status = 'processing', upgrade_queued = 1, attempts = 2"

// #1597: the first gone sighting settles the trip as an ANSWERED miss (the hold
// escalates) and marks the row; it does not retire.
func TestSettleGoneUpgradeTrip_FirstSightingMarksAndEscalates(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	id := seedUpgradeRow(t, dbh, "g", goneTrip)
	out, err := q.SettleGoneUpgradeTrip(ctx, id, 24*time.Hour)
	if err != nil || out != GoneMarked {
		t.Fatalf("SettleGoneUpgradeTrip = %v, %v; want GoneMarked", out, err)
	}
	r := readGone(t, dbh, id)
	if r.status != StatusDone || r.lastErr != "" || r.armed != 0 || r.misses != 1 || r.outcome != "unsynced" ||
		r.mark.String != formatTime(upgradeNow) {
		t.Errorf("row = %+v; want done, last_error empty, disarmed, 1 miss, outcome kept, mark=now", r)
	}
	if got, _ := q.ListUpgradeCandidates(ctx, upgradeNow.Add(365*24*time.Hour), 100); !slices.Contains(got, id) {
		t.Errorf("a marked (not retired) row must stay an upgrade candidate, got %v", got)
	}
}

// A later sighting with the mark at least 24h old retires; a younger mark does
// not, and is not reset.
func TestSettleGoneUpgradeTrip_SecondSighting(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		want GoneOutcome
	}{
		{"mark 25h old retires", 25 * time.Hour, GoneRetired},
		{"mark exactly 24h old retires", 24 * time.Hour, GoneRetired},
		{"mark 23h old does not", 23 * time.Hour, GoneMarked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			q, dbh := upgradeQueue(t)
			id := seedUpgradeRow(t, dbh, "g", goneTrip)
			mark := formatTime(upgradeNow.Add(-tc.age))
			mustExec(t, dbh, `UPDATE work_queue SET source_gone_at = ? WHERE id = ?`, mark, id)
			// A scan_results row linked and 'processing' must be written back done.
			mustExec(t, dbh, `INSERT INTO libraries (id, path, name) VALUES (1, '/m', 'lib')`)
			mustExec(t, dbh, `INSERT INTO scan_results (id, library_id, file_path, status) VALUES (1, 1, '/m/x.flac', 'processing')`)
			mustExec(t, dbh, `INSERT INTO work_queue_scan_results (work_queue_id, scan_result_id) VALUES (?, 1)`, id)
			out, err := q.SettleGoneUpgradeTrip(ctx, id, 24*time.Hour)
			if err != nil || out != tc.want {
				t.Fatalf("SettleGoneUpgradeTrip = %v, %v; want %v", out, err, tc.want)
			}
			r := readGone(t, dbh, id)
			var scanStatus string
			if err := dbh.QueryRow(`SELECT status FROM scan_results WHERE id = 1`).Scan(&scanStatus); err != nil {
				t.Fatal(err)
			}
			if tc.want == GoneRetired {
				if r.status != StatusDone || r.lastErr != UnresolvableGoneError || r.armed != 0 || r.mark.String != mark || scanStatus != "done" {
					t.Errorf("retired row = %+v scan=%s; want done, the sentinel, disarmed, mark kept, scan done", r, scanStatus)
				}
				if got, _ := q.ListUpgradeCandidates(ctx, upgradeNow.Add(365*24*time.Hour), 100); slices.Contains(got, id) {
					t.Error("a retired row must not be an upgrade candidate")
				}
				return
			}
			if r.lastErr != "" || r.mark.String != mark || r.misses != 1 {
				t.Errorf("young-mark row = %+v; want settled unretired, mark unchanged, 1 miss", r)
			}
		})
	}
}

// Rows that are not a processing upgrade trip are untouched (a lost race).
func TestSettleGoneUpgradeTrip_NotATripChangesNothing(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	plain := seedUpgradeRow(t, dbh, "plain", "status = 'processing'")
	queued := seedUpgradeRow(t, dbh, "queued", "status = 'pending', upgrade_queued = 1")
	for _, id := range []int64{plain, queued} {
		mustExec(t, dbh, `UPDATE work_queue SET source_gone_at = ? WHERE id = ?`, formatTime(upgradeNow.Add(-48*time.Hour)), id)
		before := readGone(t, dbh, id)
		out, err := q.SettleGoneUpgradeTrip(ctx, id, 24*time.Hour)
		if err != nil || out != GoneNotTrip {
			t.Fatalf("SettleGoneUpgradeTrip(%d) = %v, %v; want GoneNotTrip", id, out, err)
		}
		if after := readGone(t, dbh, id); after != before {
			t.Errorf("row %d changed: %+v -> %+v", id, before, after)
		}
	}
}

func TestClearSourceGone(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	id := seedUpgradeRow(t, dbh, "c", "source_gone_at = '2026-09-01T00:00:00Z'")
	if err := q.ClearSourceGone(ctx, id); err != nil {
		t.Fatal(err)
	}
	if r := readGone(t, dbh, id); r.mark.Valid {
		t.Errorf("mark = %q; want NULL", r.mark.String)
	}
	if err := q.ClearSourceGone(ctx, id); err != nil {
		t.Errorf("clearing an unmarked row: %v", err)
	}
}

// A mark from an earlier life must not turn a later single sighting into a
// retirement: the reopen and the completed fetch both void it, so the next gone
// sighting is a first one again (the two-sighting rule, #1597).
func TestSettleGoneUpgradeTrip_StaleMarkDoesNotRetireOnOneSighting(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	id := seedUpgradeRow(t, dbh, "s", goneTrip)
	q.now = func() time.Time { return upgradeNow.Add(-60 * 24 * time.Hour) }
	if out, err := q.SettleGoneUpgradeTrip(ctx, id, 24*time.Hour); err != nil || out != GoneMarked {
		t.Fatalf("first = %v %v", out, err)
	}
	q.now = func() time.Time { return upgradeNow }
	tx, err := dbh.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := ReopenDoneRowTx(ctx, tx, id, upgradeNow.Add(-59*24*time.Hour)); err != nil || !ok {
		t.Fatalf("reopen %v %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustExec(t, dbh, `UPDATE work_queue SET status='processing' WHERE id = ?`, id)
	if err := q.Complete(ctx, id); err != nil {
		t.Fatal(err)
	}
	mustExec(t, dbh, `UPDATE work_queue SET outcome_type='unsynced' WHERE id = ?`, id)
	mustExec(t, dbh, `UPDATE work_queue SET `+goneTrip+` WHERE id = ?`, id)
	out, err := q.SettleGoneUpgradeTrip(ctx, id, 24*time.Hour)
	if err != nil || out != GoneMarked {
		t.Fatalf("single post-reopen sighting = %v, %v; want GoneMarked (the old mark must be gone)", out, err)
	}
}

// #1720: a first sighting fails and marks the row and a young mark is kept; an
// old one retires it, unmarked unless landed. Trips and unclaimed rows are left.
func TestFailGoneSource(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, set string
		age       time.Duration // 0 = no mark
		want      GoneOutcome
		status    string
		keepMark  bool
	}{
		{"first sighting", "status = 'processing'", 0, GoneMarked, StatusFailed, true},
		{"young mark", "status = 'processing'", 23 * time.Hour, GoneMarked, StatusFailed, true},
		{"old mark, never landed", "status = 'processing', outcome_type = NULL, sync_tier = NULL", 25 * time.Hour, GoneRetired, StatusDone, false},
		{"old mark, landed", "status = 'processing', outcome_type = 'synced', sync_tier = 'line'", 25 * time.Hour, GoneRetired, StatusDone, true},
		{"upgrade trip", goneTrip, 0, GoneNotTrip, StatusProcessing, false},
		{"not claimed", "status = 'failed'", 0, GoneNotTrip, StatusFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, dbh := upgradeQueue(t)
			id := seedUpgradeRow(t, dbh, "g", tc.set)
			var mark string
			if tc.age > 0 {
				mark = formatTime(upgradeNow.Add(-tc.age))
				if _, err := dbh.Exec(`UPDATE work_queue SET source_gone_at = ? WHERE id = ?`, mark, id); err != nil {
					t.Fatal(err)
				}
			} else if tc.want == GoneMarked {
				mark = formatTime(upgradeNow)
			}
			out, err := q.FailGoneSource(ctx, id, 24*time.Hour)
			if err != nil || out != tc.want {
				t.Fatalf("FailGoneSource = %v, %v; want %v", out, err, tc.want)
			}
			r := readGone(t, dbh, id)
			if r.status != tc.status || r.mark.Valid != tc.keepMark || (tc.keepMark && r.mark.String != mark) {
				t.Errorf("row = %+v; want status %s, mark kept=%v %q", r, tc.status, tc.keepMark, mark)
			}
			if tc.want == GoneRetired && r.lastErr != UnresolvableGoneError {
				t.Errorf("last_error = %q; want the gone sentinel", r.lastErr)
			}
		})
	}
}

// A stat error leaves the scan result pending; the row revives once it clears.
func TestEnqueueUndecidedRevivalKeepsTheScanResultPending(t *testing.T) {
	ctx := context.Background()
	arrived := filepath.Join(t.TempDir(), "new.flac")
	if err := os.WriteFile(arrived, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	recorded := arrived + ".old"
	for name, failing := range map[string]string{"incoming": arrived, "recorded": recorded} {
		t.Run(name, func(t *testing.T) {
			q, dbh := upgradeQueue(t)
			track := models.Track{ArtistName: "A", TrackName: "T"}
			item, err := q.Enqueue(ctx, models.Inputs{Track: track, SourcePath: recorded}, PriorityScan)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := dbh.Exec(`UPDATE work_queue SET status = 'done', last_error = '` + UnresolvableGoneError + `';
                INSERT INTO libraries (id, path, name) VALUES (1, '/m', 'm');
                INSERT INTO scan_results (id, library_id, file_path, artist, title, status, outdir, filename) VALUES (1, 1, 'x', 'A', 'T', 'processing', '', '')`); err != nil {
				t.Fatal(err)
			}
			q.stat = func(p string) (fs.FileInfo, error) {
				if p == failing {
					return nil, fs.ErrPermission
				}
				return os.Stat(p)
			}
			for _, want := range []string{StatusDone, StatusPending} {
				if _, err := q.Enqueue(ctx, models.Inputs{Track: track, SourcePath: arrived, FromScan: true, ScanResultID: 1}, PriorityScan); err != nil {
					t.Fatal(err)
				}
				var sr string // must stay pending both times
				if err := dbh.QueryRow(`SELECT status FROM scan_results`).Scan(&sr); err != nil {
					t.Fatal(err)
				}
				if r := readGone(t, dbh, item.ID); r.status != want || sr != "pending" {
					t.Errorf("row=%s scan_result=%s; want %s, pending", r.status, sr, want)
				}
				q.stat = os.Stat // the error clears
			}
		})
	}
}

// H2 regression (#1720 round 2): the other-path reset must run AFTER
// writeBackScanResultsDone, which targets every linked result regardless of
// path. If the reset ran inside dropGoneScanResultsTx, the writeback would
// overwrite it back to 'done', stranding a still-existing file permanently.
func TestFailGoneSource_OtherPathResetSurvivesWriteback(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	id := seedUpgradeRow(t, dbh, "g", "status = 'processing', outcome_type = NULL, sync_tier = NULL, source_gone_at = '2026-09-28T00:00:00Z'")
	mustExec(t, dbh, `INSERT INTO libraries (id, path, name) VALUES (1, '/m', 'lib')`)
	// Same-path result: should be DELETED.
	mustExec(t, dbh, `INSERT INTO scan_results (id, library_id, file_path, status) VALUES (1, 1, '/m/x.flac', 'failed')`)
	mustExec(t, dbh, `INSERT INTO work_queue_scan_results (work_queue_id, scan_result_id) VALUES (?, 1)`, id)
	// Other-path result: should be reset to 'pending', NOT overwritten to 'done'.
	mustExec(t, dbh, `INSERT INTO scan_results (id, library_id, file_path, status) VALUES (2, 1, '/m/OTHER.flac', 'failed')`)
	mustExec(t, dbh, `INSERT INTO work_queue_scan_results (work_queue_id, scan_result_id) VALUES (?, 2)`, id)

	out, err := q.FailGoneSource(ctx, id, 24*time.Hour)
	if err != nil || out != GoneRetired {
		t.Fatalf("FailGoneSource = %v, %v; want GoneRetired", out, err)
	}

	// Same-path result must be gone.
	var sameCount int
	if err := dbh.QueryRow(`SELECT COUNT(*) FROM scan_results WHERE id = 1`).Scan(&sameCount); err != nil {
		t.Fatal(err)
	}
	if sameCount != 0 {
		t.Errorf("same-path scan_results still exists; want deleted")
	}

	// Other-path result must be 'pending', not 'done'.
	var otherStatus string
	if err := dbh.QueryRow(`SELECT status FROM scan_results WHERE id = 2`).Scan(&otherStatus); err != nil {
		t.Fatal(err)
	}
	if otherStatus != "pending" {
		t.Errorf("other-path scan_results status = %q; want 'pending' (H2: must survive the done writeback)", otherStatus)
	}
}

// M3 (#1720 round 2): a mid-claim webhook must prevent retirement even when
// the mark is old enough. Deleting the `&& midClaim == 0` guard must fail this.
func TestFailGoneSource_MidClaimWebhookPreventsRetire(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	id := seedUpgradeRow(t, dbh, "g", "status = 'processing', outcome_type = NULL, sync_tier = NULL, source_gone_at = '2026-09-28T00:00:00Z', webhook_mid_claim = 1")

	out, err := q.FailGoneSource(ctx, id, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if out == GoneRetired {
		t.Fatal("retired despite webhook_mid_claim=1; M3 guard is load-bearing")
	}
	if out != GoneMarked {
		t.Fatalf("out = %v; want GoneMarked (fail, not retire)", out)
	}
	r := readGone(t, dbh, id)
	if r.status != StatusFailed {
		t.Errorf("status = %s; want failed (not retired)", r.status)
	}
}

// M2 (#1720 round 2): clearMarkedGoneTx must drop the mark and reset
// next_attempt_at when a scan finds the file at the same path. Making it a
// no-op must fail this.
func TestClearMarkedGoneTx_ScanReturnClearsMarkAndBackoff(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	track := models.Track{ArtistName: "A", TrackName: "T"}
	item, err := q.Enqueue(ctx, models.Inputs{Track: track, SourcePath: "/m/x.flac"}, PriorityScan)
	if err != nil {
		t.Fatal(err)
	}
	// Put the row in the marked-failed state with a 24h future backoff.
	futureBackoff := formatTime(upgradeNow.Add(24 * time.Hour))
	mustExec(t, dbh, `UPDATE work_queue SET status = 'failed', source_gone_at = '2026-09-28T00:00:00Z',
		next_attempt_at = ? WHERE id = ?`, futureBackoff, item.ID)

	// A scan-origin enqueue at the same path must clear the mark and backoff.
	arrived := filepath.Join(t.TempDir(), "x.flac")
	if err := os.WriteFile(arrived, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mustExec(t, dbh, `UPDATE work_queue SET source_path = ? WHERE id = ?`, arrived, item.ID)
	_, err = q.Enqueue(ctx, models.Inputs{Track: track, SourcePath: arrived, FromScan: true, ScanResultID: 0}, PriorityScan)
	if err != nil {
		t.Fatal(err)
	}

	var mark sql.NullString
	var next string
	if err := dbh.QueryRow(`SELECT source_gone_at, next_attempt_at FROM work_queue WHERE id = ?`, item.ID).Scan(&mark, &next); err != nil {
		t.Fatal(err)
	}
	if mark.Valid {
		t.Errorf("source_gone_at = %q; want NULL after scan return (M2)", mark.String)
	}
	// next_attempt_at should be reset from the 24h future value to ~now.
	if next == futureBackoff {
		t.Errorf("next_attempt_at still %s (24h future); M2 reset did not fire", next)
	}
}

// H2 (#1720 round 2): the same-path DELETE predicate must only delete
// scan_results whose file_path matches the row's source_path. Removing the
// predicate must fail this.
func TestDropGoneScanResults_OnlySamePathDeleted(t *testing.T) {
	ctx := context.Background()
	q, dbh := upgradeQueue(t)
	id := seedUpgradeRow(t, dbh, "g", "status = 'processing', outcome_type = NULL, sync_tier = NULL, source_gone_at = '2026-09-28T00:00:00Z'")
	mustExec(t, dbh, `INSERT INTO libraries (id, path, name) VALUES (1, '/m', 'lib')`)
	// Two results at DIFFERENT paths, both linked to the row.
	mustExec(t, dbh, `INSERT INTO scan_results (id, library_id, file_path, status) VALUES (1, 1, '/m/x.flac', 'failed')`)
	mustExec(t, dbh, `INSERT INTO scan_results (id, library_id, file_path, status) VALUES (2, 1, '/m/OTHER.flac', 'failed')`)
	mustExec(t, dbh, `INSERT INTO work_queue_scan_results (work_queue_id, scan_result_id) VALUES (?, 1)`, id)
	mustExec(t, dbh, `INSERT INTO work_queue_scan_results (work_queue_id, scan_result_id) VALUES (?, 2)`, id)
	// The row's source_path is /m/x.flac (from seedUpgradeRow).

	out, err := q.FailGoneSource(ctx, id, 24*time.Hour)
	if err != nil || out != GoneRetired {
		t.Fatalf("FailGoneSource = %v, %v; want GoneRetired", out, err)
	}

	// Same-path (id=1, /m/x.flac) must be deleted.
	var cnt1 int
	dbh.QueryRow(`SELECT COUNT(*) FROM scan_results WHERE id = 1`).Scan(&cnt1)
	if cnt1 != 0 {
		t.Errorf("same-path scan_results id=1 still exists; want deleted")
	}
	// Other-path (id=2, /m/OTHER.flac) must survive as 'pending'.
	var st2 string
	dbh.QueryRow(`SELECT status FROM scan_results WHERE id = 2`).Scan(&st2)
	if st2 != "pending" {
		t.Errorf("other-path scan_results id=2 status = %q; want 'pending'", st2)
	}
}
