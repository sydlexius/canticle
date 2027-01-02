package worker

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/sydlexius/canticle/internal/cache"
	"github.com/sydlexius/canticle/internal/lyrics"
	"github.com/sydlexius/canticle/internal/models"
	"github.com/sydlexius/canticle/internal/prune"
	"github.com/sydlexius/canticle/internal/queue"
	"github.com/sydlexius/canticle/internal/scan"
	"github.com/sydlexius/canticle/internal/scanner"
	"github.com/sydlexius/canticle/internal/testutil"
)

// goneEntry is a single output entry whose directory never existed.
func goneEntry(_, root, _ string) []models.OutputPath {
	return []models.OutputPath{{Outdir: filepath.Join(root, "artist", "Gone"), Filename: "01.lrc"}}
}

// settleAsUnsynced puts the rig's row where a long-settled unsynced row sits:
// done, completed long ago, never admitted by the upgrade sweep.
func (r *healRig) settleAsUnsynced(t *testing.T) {
	t.Helper()
	if _, err := r.db.Exec(`UPDATE work_queue SET status = 'done', outcome_type = 'unsynced', last_error = '',
            completed_at = '2026-01-01T00:00:00Z' WHERE id = ?`, r.id); err != nil {
		t.Fatal(err)
	}
}

func (r *healRig) retireCols(t *testing.T) (status, lastErr string, upgradeQueued int) {
	t.Helper()
	if err := r.db.QueryRow(`SELECT status, last_error, upgrade_queued FROM work_queue WHERE id = ?`, r.id).
		Scan(&status, &lastErr, &upgradeQueued); err != nil {
		t.Fatal(err)
	}
	return status, lastErr, upgradeQueued
}

// upgradeListed reports whether the upgrade sweep would admit the row now,
// with the hold cut far in the future so only the predicate decides.
func (r *healRig) upgradeListed(t *testing.T) bool {
	t.Helper()
	ids, err := r.q.ListUpgradeCandidates(context.Background(), time.Now().Add(365*24*time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Contains(ids, r.id)
}

func (r *healRig) goneMark(t *testing.T) (mark sql.NullString, misses int) {
	t.Helper()
	if err := r.db.QueryRow(`SELECT source_gone_at, upgrade_miss_count FROM work_queue WHERE id = ?`, r.id).Scan(&mark, &misses); err != nil {
		t.Fatal(err)
	}
	return mark, misses
}

// trip flips the settled row into an upgrade trip and runs the worker once.
func (r *healRig) trip(t *testing.T) {
	t.Helper()
	if flipped, err := r.q.MarkUpgradeQueued(context.Background(), []int64{r.id}, time.Now().Add(365*24*time.Hour)); err != nil || len(flipped) != 1 {
		t.Fatalf("MarkUpgradeQueued = %v, %v; want the row flipped", flipped, err)
	}
	if err := r.w.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

// goneRig is a settled unsynced row whose whole artist folder is removed, with
// the root kept populated by a sibling folder so it still reads online.
func goneRig(t *testing.T, paths func(srcDir, root, rootB string) []models.OutputPath) *healRig {
	t.Helper()
	rig := newLinkedRig(t, paths)
	mkSource(t, filepath.Join(rig.root, "keep"))
	rig.settleAsUnsynced(t)
	if err := os.RemoveAll(filepath.Join(rig.root, "artist")); err != nil {
		t.Fatal(err)
	}
	return rig
}

func (r *healRig) backdateMark(t *testing.T, age time.Duration) {
	t.Helper()
	if _, err := r.db.Exec(`UPDATE work_queue SET source_gone_at = ? WHERE id = ?`,
		time.Now().Add(-age).UTC().Format(time.RFC3339), r.id); err != nil {
		t.Fatal(err)
	}
}

// #1597: the FIRST upgrade trip that finds the source provably gone does not
// retire. It settles as an answered miss (the hold escalates), records the
// sighting and fetches nothing; the row stays an upgrade candidate.
func TestRunOnce_FirstGoneSightingMarksAndEscalatesButDoesNotRetire(t *testing.T) {
	rig := goneRig(t, goneEntry)
	rig.trip(t)
	status, lastErr, armed := rig.retireCols(t)
	mark, misses := rig.goneMark(t)
	if status != queue.StatusDone || lastErr != "" || armed != 0 || !mark.Valid || misses != 1 || rig.fetcher.calls != 0 {
		t.Errorf("status=%s last_error=%q armed=%d mark=%v misses=%d fetches=%d; want done, empty, 0, marked, 1, no fetch",
			status, lastErr, armed, mark, misses, rig.fetcher.calls)
	}
	if !rig.upgradeListed(t) {
		t.Error("a marked row must stay an upgrade candidate until a second sighting")
	}
}

// A LATER trip that again finds it gone, with the mark at least 24h old,
// retires the row without a fetch, and the sweep never admits it again.
func TestRunOnce_SecondGoneSightingAfter24hRetires(t *testing.T) {
	rig := goneRig(t, goneEntry)
	srID := linkScan(t, rig.db, rig.libA, rig.id, filepath.Join(rig.srcDir, "02.flac"))
	if _, err := rig.db.Exec(`UPDATE scan_results SET status = 'processing' WHERE id = ?`, srID); err != nil {
		t.Fatal(err)
	}
	rig.trip(t)
	rig.backdateMark(t, 25*time.Hour)
	rig.trip(t)
	status, lastErr, armed := rig.retireCols(t)
	if status != queue.StatusDone || lastErr != queue.UnresolvableGoneError || armed != 0 || rig.fetcher.calls != 0 {
		t.Errorf("status=%s last_error=%q armed=%d fetches=%d; want done, the gone sentinel, 0, no fetch", status, lastErr, armed, rig.fetcher.calls)
	}
	if rig.upgradeListed(t) {
		t.Error("the retired row is still an upgrade candidate; the sweep would re-admit it")
	}
	if st := rig.scanStatus(t, srID); st != "done" {
		t.Errorf("scan_results status = %s; want done", st)
	}
}

// A second sighting inside 24h is not a confirmation.
func TestRunOnce_SecondGoneSightingBefore24hDoesNotRetire(t *testing.T) {
	rig := goneRig(t, goneEntry)
	rig.trip(t)
	rig.backdateMark(t, 23*time.Hour)
	rig.trip(t)
	if _, lastErr, _ := rig.retireCols(t); lastErr == queue.UnresolvableGoneError {
		t.Errorf("last_error = the gone sentinel; a 23h-old mark must not confirm")
	}
}

// The file (or its output directory) back on a later trip clears the mark, so
// the next gone sighting starts over instead of retiring.
func TestRunOnce_FileBackClearsTheGoneMark(t *testing.T) {
	twoGone := func(_, root, _ string) []models.OutputPath {
		return []models.OutputPath{
			{Outdir: filepath.Join(root, "artist", "Gone1"), Filename: "a.lrc"},
			{Outdir: filepath.Join(root, "artist", "Gone2"), Filename: "b.lrc"},
		}
	}
	for _, tc := range []struct {
		name  string
		paths func(srcDir, root, rootB string) []models.OutputPath
		back  func(t *testing.T, rig *healRig)
	}{
		// Source present, outputs gone, two entries so no heal: preflight fails and
		// the present source drops the mark.
		{"source-back-outputs-gone", twoGone, func(t *testing.T, rig *healRig) { mkSource(t, rig.srcDir) }},
		// Outputs back: the preflight passes and the trip drops the mark.
		{"output-dir-back", goneEntry, func(t *testing.T, rig *healRig) {
			mkSource(t, rig.srcDir)
			if err := os.MkdirAll(filepath.Join(rig.root, "artist", "Gone"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := goneRig(t, tc.paths)
			rig.trip(t)
			if mark, _ := rig.goneMark(t); !mark.Valid {
				t.Fatal("control: the first sighting did not mark the row")
			}
			tc.back(t, rig)
			rig.trip(t)
			if mark, _ := rig.goneMark(t); mark.Valid {
				t.Errorf("mark = %q after the file came back; want cleared", mark.String)
			}
			if _, lastErr, _ := rig.retireCols(t); lastErr == queue.UnresolvableGoneError {
				t.Error("a row whose file came back was retired")
			}
		})
	}
}

// failedGoneRig is a never-fetched row whose whole artist folder is removed.
func failedGoneRig(t *testing.T) *healRig {
	t.Helper()
	rig := newLinkedRig(t, goneEntry)
	mkSource(t, filepath.Join(rig.root, "keep"))
	if err := os.RemoveAll(filepath.Join(rig.root, "artist")); err != nil {
		t.Fatal(err)
	}
	return rig
}

func (r *healRig) claim(t *testing.T) {
	t.Helper()
	r.makeDue(t)
	if err := r.w.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
}

func (r *healRig) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := r.db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func (r *healRig) read(t *testing.T, id int64, cols string, dest ...any) {
	t.Helper()
	if err := r.db.QueryRow(`SELECT `+cols+` FROM work_queue WHERE id = ?`, id).Scan(dest...); err != nil {
		t.Fatal(err)
	}
}

// flac writes a real FLAC of the rig's track at its original source path.
func (r *healRig) flac(t *testing.T) string {
	t.Helper()
	if err := os.MkdirAll(r.srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteFLACFileWithComments(r.srcDir, "01.flac", 44100, 44100*30,
		map[string]string{"ARTIST": "Synthetic Artist", "TITLE": "Synthetic One"}); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(r.srcDir, "01.flac")
}

func (r *healRig) prune(t *testing.T) {
	t.Helper()
	if _, err := prune.New(r.db).Sweep(context.Background(), prune.SweepOptions{}); err != nil {
		t.Fatal(err)
	}
}

// pruneRelink indexes the track at a new folder under the same ISRC and sweeps.
func (r *healRig) pruneRelink(t *testing.T) string {
	t.Helper()
	moved := mkSource(t, filepath.Join(r.root, "moved", "Album"))
	r.exec(t, `INSERT INTO scan_results (library_id, file_path, artist, title, status, outdir, filename)
        VALUES (?, ?, 'Synthetic Artist', 'Synthetic One', 'pending', ?, '01.flac')`, r.libA, moved, filepath.Dir(moved))
	r.exec(t, `UPDATE work_queue SET isrc = 'X1'`)
	r.exec(t, `UPDATE scan_results SET isrc = 'X1'`)
	r.prune(t)
	return moved
}

// retire drives the row through both sightings.
func (r *healRig) retire(t *testing.T) {
	t.Helper()
	r.claim(t)
	r.backdateMark(t, 25*time.Hour)
	r.claim(t)
	if status, lastErr, _ := r.retireCols(t); status != queue.StatusDone || lastErr != queue.UnresolvableGoneError {
		t.Fatalf("control: status=%s last_error=%q; want retired", status, lastErr)
	}
}

// #1720: an ordinary claim on a gone source is marked and left failed for a day,
// then retired. Neither sighting counts against provider health or fetches.
func TestRunOnce_OrdinaryClaimWithSourceGoneRetiresOnSecondSighting(t *testing.T) {
	rig := failedGoneRig(t)
	rig.claim(t)
	status, lastErr, _ := rig.retireCols(t)
	mark, _ := rig.goneMark(t)
	_, _, _, next := rig.rowOf(t, rig.id)
	due, err := time.Parse(time.RFC3339, next)
	if err != nil {
		t.Fatal(err)
	}
	if wait := time.Until(due); status != queue.StatusFailed || lastErr == "" || !mark.Valid || wait < 23*time.Hour || wait > 25*time.Hour {
		t.Errorf("status=%s last_error=%q mark=%v wait=%v; want failed, marked, due in about 24h", status, lastErr, mark, wait)
	}
	rig.retire(t)
	// Never fetched: no mark, the shape every resurrect statement reopens.
	if mark, _ := rig.goneMark(t); mark.Valid || rig.fetcher.calls != 0 || rig.w.consecutiveFailures != 0 {
		t.Errorf("mark=%v fetches=%d consecutiveFailures=%d; want unmarked, 0, 0", mark, rig.fetcher.calls, rig.w.consecutiveFailures)
	}
}

// webhook enqueues the rig's track for path, as a webhook does.
func (r *healRig) webhook(t *testing.T, path string) {
	t.Helper()
	if _, err := r.q.Enqueue(context.Background(), models.Inputs{
		Track:      models.Track{ArtistName: "Synthetic Artist", TrackName: "Synthetic One"},
		SourcePath: path, Outdir: filepath.Dir(path), Filename: "new.lrc",
	}, queue.PriorityWebhook); err != nil {
		t.Fatal(err)
	}
}

// audio writes a tagged file of the rig's track.
func audio(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteAudioFile(dir, name, "Synthetic Artist", "Synthetic One", "Album", ""); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, name)
}

// scanLibrary runs the real scan, upsert and enqueue for library A.
func (r *healRig) scanLibrary(t *testing.T) {
	t.Helper()
	enq := &scan.Enqueuer{Results: scan.New(r.db), Queue: r.q, Cache: cache.New(r.db)}
	sched := &scan.Scheduler{Results: scan.New(r.db), Scanner: scanner.NewScanner(), Options: scanner.ScanOptions{MaxDepth: 10}, OnScanComplete: enq.OnScanComplete}
	if err := sched.RunOnceForPath(context.Background(), models.Library{ID: r.libA, Path: r.root}, r.root); err != nil {
		t.Fatalf("scan: %v", err)
	}
}

// A retired, never-fetched row is revived when its track returns, wherever it
// returns: by scan, webhook or prune relink, then completes its scan_results.
func TestRetiredNeverFetchedRowIsRevivedWhenTheTrackReturns(t *testing.T) {
	// scanned writes the track at each path under the library root, then scans.
	scanned := func(rel ...string) func(*testing.T, *healRig) []string {
		return func(t *testing.T, rig *healRig) (paths []string) {
			for _, p := range rel {
				paths = append(paths, audio(t, filepath.Join(rig.root, filepath.Dir(p)), filepath.Base(p)))
			}
			rig.scanLibrary(t)
			return paths
		}
	}
	for _, tc := range []struct {
		name     string
		back     func(t *testing.T, rig *healRig) []string // the paths that returned
		priority int
		pruned   bool // retired by a real prune sweep, not by the worker
	}{
		{"same-folder-new-stem", func(t *testing.T, rig *healRig) []string {
			p := audio(t, rig.srcDir, "07 renamed.mp3")
			rig.scanLibrary(t)
			return []string{p}
		}, queue.PriorityScan, false},
		{"two-new-paths", scanned("x/Album/a.mp3", "y/Album/b.mp3"), queue.PriorityScan, false},
		{"webhook-new-path", func(t *testing.T, rig *healRig) []string {
			p := audio(t, filepath.Join(rig.root, "z", "Album"), "c.mp3")
			rig.webhook(t, p)
			return []string{p}
		}, queue.PriorityWebhook, false},
		{"same-path", func(t *testing.T, rig *healRig) []string {
			p := rig.flac(t)
			rig.scanLibrary(t)
			return []string{p}
		}, queue.PriorityScan, false},
		// Revived at the enqueue's priority, not the one prune retired it with.
		{"prune-retired-new-path", scanned("moved/Album/a.mp3"), queue.PriorityScan, true},
		{"same-stem-move", func(t *testing.T, rig *healRig) []string {
			p := audio(t, rig.srcDir, "01.mp3")
			rig.webhook(t, p)
			return []string{p}
		}, queue.PriorityWebhook, false},
		// The relink keeps the row's tier and leaves the index result open.
		{"prune-relink", func(t *testing.T, rig *healRig) []string { return []string{rig.pruneRelink(t)} }, queue.PriorityScan, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := failedGoneRig(t)
			if tc.pruned {
				rig.exec(t, `UPDATE work_queue SET status = 'failed', priority = 10`)
				rig.prune(t)
			} else {
				rig.retire(t)
			}
			// A scan while the file is still gone leaves the row retired.
			rig.scanLibrary(t)
			if status, _, _ := rig.retireCols(t); status != queue.StatusDone {
				t.Fatalf("status = %s before the track returned; want done", status)
			}
			paths := tc.back(t, rig)
			var status, lastErr, source, next string
			var priority, attempts int
			rig.read(t, rig.id, `status, last_error, source_path, next_attempt_at, priority, attempts`, &status, &lastErr, &source, &next, &priority, &attempts)
			if status != queue.StatusPending || lastErr != "" || attempts != 0 || (tc.name != "prune-relink" && priority != tc.priority) ||
				next > time.Now().UTC().Format(time.RFC3339) || !slices.Contains(paths, source) {
				t.Fatalf("status=%s last_error=%q attempts=%d priority=%d next=%s source=%s; want pending, due, priority %d at %v",
					status, lastErr, attempts, priority, next, source, tc.priority, paths)
			}
			rig.exec(t, `UPDATE work_queue SET status = 'processing' WHERE id = ?`, rig.id)
			if err := rig.q.Complete(context.Background(), rig.id); err != nil {
				t.Fatal(err)
			}
			var open int
			rig.read(t, rig.id, `(SELECT COUNT(*) FROM scan_results WHERE status <> 'done')`, &open)
			if open != 0 && !tc.pruned && tc.name != "prune-relink" { // prune leaves a result open
				t.Errorf("%d scan_results left open after Complete", open)
			}
		})
	}
}

// Rows that must stay retired, beside the plain sentinel row that is revived.
func TestEnqueueRevivalGuards(t *testing.T) {
	for _, tc := range []struct {
		name, set  string
		sourceBack bool
		want       string
	}{
		{"prune-retired", "", false, queue.StatusPending},
		{"lyric-landed", "outcome_type = 'synced', sync_tier = 'line'", false, queue.StatusDone},
		{"hand-edited", "lyric_edited_at = '2026-01-01T00:00:00Z'", false, queue.StatusDone},
		{"manual-mark", "manual_instrumental_at = '2026-01-01T00:00:00Z'", false, queue.StatusDone},
		{"recorded-file-still-exists", "", true, queue.StatusDone},
		// An upgrade trip's retirement of an unsynced row: only the mark says
		// its lyric landed.
		{"retired-upgrade-trip", "outcome_type = 'unsynced', source_gone_at = '2026-01-01T00:00:00Z'", false, queue.StatusDone},
		{"incoming-file-missing", "", false, queue.StatusDone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLinkedRig(t, goneEntry)
			src := filepath.Join(rig.srcDir, "01.flac")
			if !tc.sourceBack {
				if err := os.Remove(src); err != nil {
					t.Fatal(err)
				}
			}
			rig.exec(t, `UPDATE work_queue SET status = 'done', last_error = ?`, queue.UnresolvableGoneError)
			if tc.set != "" {
				rig.exec(t, `UPDATE work_queue SET `+tc.set)
			}
			p := audio(t, filepath.Join(rig.root, "z", "Album"), "c.mp3")
			if tc.name == "incoming-file-missing" {
				p += ".absent.mp3"
			}
			rig.webhook(t, p)
			if status, _, _ := rig.retireCols(t); status != tc.want {
				t.Errorf("status = %s; want %s", status, tc.want)
			}
		})
	}
}

// Retiring a never-fetched row drops its scan_results, keeping their identity;
// one another row links only if that row is idle, unlanded, unprotected and on
// the same path. Only a landed lyric (both columns) keeps the mark and stays done.
func TestRetireScanResults(t *testing.T) {
	for _, tc := range []struct {
		name, set      string // set: columns of the retiring row
		other, otherAt string // columns and file of a second row linking the scan result
		want           int
		landed         bool
	}{
		{name: "never-landed"},
		{name: "landed", set: "outcome_type = 'synced', sync_tier = 'line'", want: 2, landed: true},
		{name: "tier-only", set: "sync_tier = 'line'"},
		{name: "outcome-only", set: "outcome_type = 'synced'"},
		{name: "shared-other-path", other: "status = 'done'", otherAt: "02.flac", want: 1},
		{name: "shared-never-landed", other: "status = 'done'", otherAt: "01.flac"},
		{name: "shared-processing", other: "status = 'processing'", otherAt: "01.flac", want: 1},
		{name: "shared-landed", other: "status = 'done', sync_tier = 'line'", otherAt: "01.flac", want: 1},
		{name: "shared-outcome", other: "status = 'done', outcome_type = 'unsynced'", otherAt: "01.flac", want: 1},
		{name: "shared-marked", other: "status = 'done', manual_instrumental_at = '2026-01-01T00:00:00Z'", otherAt: "01.flac", want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := failedGoneRig(t)
			rig.exec(t, `UPDATE scan_results SET isrc = 'X1', recording_mbid = 'M1'`)
			if tc.set != "" {
				rig.exec(t, `UPDATE work_queue SET `+tc.set)
			}
			if tc.other == "" {
				// A second index row of the gone path that no queue row links.
				rig.exec(t, `INSERT INTO scan_results (library_id, file_path, artist, title, status, outdir, filename)
                    SELECT ?, file_path, artist, title, 'pending', outdir, filename FROM scan_results`, rig.libB)
			} else {
				other := rig.enqueue(t, "Two", rig.srcDir, filepath.Join(rig.srcDir, tc.otherAt), nil)
				rig.exec(t, `UPDATE work_queue SET `+tc.other+` WHERE id = ?`, other)
				rig.exec(t, `INSERT INTO work_queue_scan_results (work_queue_id, scan_result_id) SELECT ?, id FROM scan_results`, other)
			}
			rig.retire(t)
			if mark, _ := rig.goneMark(t); mark.Valid != tc.landed {
				t.Errorf("mark kept = %v; want %v", mark.Valid, tc.landed)
			}
			var n int
			var isrc, mbid string
			rig.read(t, rig.id, `(SELECT COUNT(*) FROM scan_results), (SELECT MIN(COALESCE(isrc, '')) FROM work_queue), (SELECT MIN(COALESCE(mbid, '')) FROM work_queue)`, &n, &isrc, &mbid)
			if n != tc.want || (tc.want == 0 && (isrc != "X1" || mbid != "M1")) {
				t.Errorf("%d scan_results, isrc=%q mbid=%q; want %d", n, isrc, mbid, tc.want)
			}
			if tc.landed {
				rig.webhook(t, mkSource(t, rig.srcDir))
				if status, _, _ := rig.retireCols(t); status != queue.StatusDone {
					t.Errorf("status = %s; a row whose lyric landed must stay done", status)
				}
			}
		})
	}
}

// Two never-landed rows on one file both retire; its return revives the tagged one.
func TestTwoRetiredRowsOnOnePathAreRevivedByTheReturn(t *testing.T) {
	rig := failedGoneRig(t)
	other := rig.enqueue(t, "Two", rig.srcDir, filepath.Join(rig.srcDir, "01.flac"), goneEntry("", rig.root, ""))
	rig.exec(t, `INSERT INTO work_queue_scan_results (work_queue_id, scan_result_id) SELECT ?, id FROM scan_results`, other)
	claimBoth := func() {
		rig.exec(t, `UPDATE work_queue SET next_attempt_at = '2000-01-01T00:00:00Z'`)
		for range 2 {
			if err := rig.w.RunOnce(context.Background()); err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
		}
	}
	claimBoth()
	rig.backdateMark(t, 25*time.Hour)
	rig.exec(t, `UPDATE work_queue SET source_gone_at = (SELECT source_gone_at FROM work_queue WHERE id = ?)`, rig.id)
	claimBoth()
	rig.flac(t)
	rig.scanLibrary(t)
	var status, otherStatus string
	rig.read(t, rig.id, `status`, &status)
	rig.read(t, other, `status`, &otherStatus)
	if status != queue.StatusPending || otherStatus != queue.StatusDone {
		t.Errorf("status=%s other=%s; want the returned track's row pending, the other done", status, otherStatus)
	}
}

// A prune relink of a marked failed row drops the mark; a retired landed row
// moved by the same relink keeps its own.
func TestPruneRelinkDropsTheMarkOfAnUnretiredRow(t *testing.T) {
	rig := failedGoneRig(t)
	rig.claim(t)
	other := rig.enqueue(t, "Two", rig.srcDir, filepath.Join(rig.srcDir, "01.flac"), nil)
	rig.exec(t, `UPDATE work_queue SET status = 'done', last_error = ?, source_gone_at = '2026-01-01T00:00:00Z',
        outcome_type = 'synced', sync_tier = 'line' WHERE id = ?`, queue.UnresolvableGoneError, other)
	moved := rig.pruneRelink(t)
	for id, marked := range map[int64]bool{rig.id: false, other: true} {
		var source string
		var mark sql.NullString
		rig.read(t, id, `source_path, source_gone_at`, &source, &mark)
		if source != moved || mark.Valid != marked {
			t.Errorf("row %d: source=%s mark=%v; want %s, marked=%v", id, source, mark, moved, marked)
		}
	}
}

// A move to another path, the folder coming back or a manual retry clears a
// failed row's mark, so the count starts over; the same path keeps it.
func TestRunOnce_MoveReturnOrRetryClearsAFailedRowsMark(t *testing.T) {
	enqueue := func(file string) func(*testing.T, *healRig) {
		return func(t *testing.T, rig *healRig) { rig.webhook(t, audio(t, rig.srcDir, file)) }
	}
	for name, back := range map[string]func(t *testing.T, rig *healRig){
		"upsert":         enqueue("07 renamed.mp3"),
		"same-stem-move": enqueue("01.mp3"),
		"same-path":      enqueue("01.flac"),
		"output-dir-back": func(t *testing.T, rig *healRig) {
			mkSource(t, rig.srcDir)
			if err := os.MkdirAll(filepath.Join(rig.root, "artist", "Gone"), 0o755); err != nil {
				t.Fatal(err)
			}
			// The fetch fails, so no completion clears the mark for us.
			rig.fetcher.err = errors.New("provider down")
			rig.claim(t)
		},
		"manual-retry": func(t *testing.T, rig *healRig) {
			if _, err := rig.q.Retry(context.Background(), rig.id); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := failedGoneRig(t)
			rig.claim(t)
			if mark, _ := rig.goneMark(t); !mark.Valid {
				t.Fatal("control: not marked")
			}
			back(t, rig)
			if mark, _ := rig.goneMark(t); mark.Valid != (name == "same-path") {
				t.Errorf("mark = %v after %s", mark, name)
			}
		})
	}
}

// A settle error on an ordinary claim falls back to the ordinary fail.
func TestRunOnce_FailGoneErrorFallsBackToFail(t *testing.T) {
	rig := failedGoneRig(t)
	rig.w = New(failGoneQueue{rig.q}, cache.New(rig.db), rig.fetcher, lyrics.NewLRCWriter(rig.root, rig.rootB))
	rig.w.SetOutputHealer(rig.healer)
	rig.claim(t)
	status, lastErr, _ := rig.retireCols(t)
	if mark, _ := rig.goneMark(t); status != queue.StatusFailed || mark.Valid || lastErr == "" || rig.w.consecutiveFailures != 1 {
		t.Errorf("status=%s last_error=%q mark=%v failures=%d; want an ordinary fail", status, lastErr, mark, rig.w.consecutiveFailures)
	}
}

// Every doubt keeps today's behavior on an upgrade trip: failed, unmarked.
func TestRunOnce_UnprovenGoneDoesNotMarkOrRetire(t *testing.T) {
	twoGone := func(_, root, _ string) []models.OutputPath {
		return []models.OutputPath{
			{Outdir: filepath.Join(root, "artist", "Gone1"), Filename: "a.lrc"},
			{Outdir: filepath.Join(root, "artist", "Gone2"), Filename: "b.lrc"},
		}
	}
	for _, tc := range []struct {
		name  string
		paths func(srcDir, root, rootB string) []models.OutputPath
		doubt func(t *testing.T, rig *healRig)
	}{
		// The mount drops inside the worker's cached-online window: its cached
		// answer still says online, a fresh probe reads the empty root as offline.
		{"mount-dropped-inside-cached-online-window", goneEntry, func(t *testing.T, rig *healRig) {
			rig.w.rootIsOnline(rig.root) // prime the cache while the root is populated
			if err := os.RemoveAll(rig.root); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(rig.root, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		// The source folder is removed but its parent is left empty, as an
		// unmounted sub-share reads: not a removal.
		{"empty-sub-mountpoint", goneEntry, func(t *testing.T, rig *healRig) {
			if err := os.MkdirAll(filepath.Join(rig.root, "artist"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		// A stat error other than not-exist (EACCES): readable but unsearchable.
		{"stat-error-is-not-gone", twoGone, func(t *testing.T, rig *healRig) {
			mkSource(t, rig.srcDir)
			if err := os.Chmod(rig.srcDir, 0o444); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(rig.srcDir, 0o755) })
			if _, err := os.Lstat(filepath.Join(rig.srcDir, "01.flac")); err == nil {
				t.Skip("directory permissions are not enforced here (running as root?)")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newLinkedRig(t, tc.paths)
			mkSource(t, filepath.Join(rig.root, "keep"))
			rig.settleAsUnsynced(t)
			if tc.name != "stat-error-is-not-gone" {
				if err := os.RemoveAll(filepath.Join(rig.root, "artist")); err != nil {
					t.Fatal(err)
				}
			}
			tc.doubt(t, rig)
			rig.trip(t)
			mark, _ := rig.goneMark(t)
			status, lastErr, _ := rig.retireCols(t)
			if mark.Valid || lastErr == queue.UnresolvableGoneError || status != "failed" || rig.fetcher.calls != 0 {
				t.Errorf("status=%s last_error=%q mark=%v fetches=%d; want failed, not retired, unmarked, no fetch", status, lastErr, mark, rig.fetcher.calls)
			}
		})
	}
}

// failGoneQueue fails SettleGoneUpgradeTrip, as a locked database would.
type failGoneQueue struct{ *queue.DBQueue }

func (failGoneQueue) SettleGoneUpgradeTrip(context.Context, int64, time.Duration) (queue.GoneOutcome, error) {
	return queue.GoneNotTrip, errors.New("database is locked")
}

func (failGoneQueue) FailGoneSource(context.Context, int64, time.Duration) (queue.GoneOutcome, error) {
	return queue.GoneNotTrip, errors.New("database is locked")
}

// A settle error falls back to the ordinary fail, never silently swallowing the row.
func TestRunOnce_GoneSettleErrorFallsBackToFail(t *testing.T) {
	rig := goneRig(t, goneEntry)
	rig.w = New(failGoneQueue{rig.q}, cache.New(rig.db), rig.fetcher, lyrics.NewLRCWriter(rig.root, rig.rootB))
	rig.w.SetMetadataReader((&fakeMetadataReader{meta: scanner.AudioMetadata{TrackLength: fallthroughFileSeconds}}).read)
	rig.w.SetOutputHealer(rig.healer)
	rig.trip(t)
	status, lastErr, _ := rig.retireCols(t)
	if mark, _ := rig.goneMark(t); status != "failed" || mark.Valid || lastErr == "" || lastErr == queue.UnresolvableGoneError {
		t.Errorf("status=%s last_error=%q mark=%v; want failed with the settle error recorded", status, lastErr, mark)
	}
}

// #1597 boundary: with the source present and only the output directory gone,
// an upgrade trip keeps today's behavior: it fails (two entries, so no heal is
// attempted) and is not retired.
func TestRunOnce_UpgradeTripWithSourcePresentIsNotRetired(t *testing.T) {
	rig := newLinkedRig(t, func(_, root, _ string) []models.OutputPath {
		return []models.OutputPath{
			{Outdir: filepath.Join(root, "artist", "Gone1"), Filename: "a.lrc"},
			{Outdir: filepath.Join(root, "artist", "Gone2"), Filename: "b.lrc"},
		}
	})
	rig.settleAsUnsynced(t)
	if flipped, err := rig.q.MarkUpgradeQueued(context.Background(), []int64{rig.id}, time.Now().Add(365*24*time.Hour)); err != nil || len(flipped) != 1 {
		t.Fatalf("MarkUpgradeQueued = %v, %v; want the row flipped", flipped, err)
	}
	if err := rig.w.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	status, lastErr, armed := rig.retireCols(t)
	if status != "failed" || lastErr == queue.UnresolvableGoneError || armed != 1 || rig.fetcher.calls != 0 {
		t.Errorf("status=%s last_error=%q upgrade_queued=%d fetches=%d; want failed, not the gone sentinel, still armed, no fetch",
			status, lastErr, armed, rig.fetcher.calls)
	}
}
