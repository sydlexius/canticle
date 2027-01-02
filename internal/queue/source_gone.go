package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/sydlexius/canticle/internal/db"
	"github.com/sydlexius/canticle/internal/models"
)

// GoneOutcome is what SettleGoneUpgradeTrip did with a trip whose source file
// the worker found provably gone.
type GoneOutcome int

const (
	// GoneNotTrip means the row is not the processing row the method settles (a
	// lost race); nothing changed.
	GoneNotTrip GoneOutcome = iota
	// GoneMarked means first sighting (or the mark is younger than confirmAfter). The
	// trip settled back to done as an ANSWERED miss, so the escalating hold
	// applies (#1118), and source_gone_at is recorded.
	GoneMarked
	// GoneRetired means a later sighting, with the mark at least confirmAfter old.
	GoneRetired
)

// SettleGoneUpgradeTrip settles a processing upgrade trip whose source file the
// caller proved gone (#1597). Gone is one observation, not a verdict (downtime
// is not absence), so it takes two sightings separated by confirmAfter:
//
//   - the first records source_gone_at and settles the trip as an answered miss
//     (status 'done', last_error ”, attempts 0, upgrade_miss_count + 1), what
//     SettleUpgradeTrip(answered=true) leaves, so the row waits out the
//     escalating hold and the file record (outcome_type, sync_tier, completed_at)
//     is untouched; a younger existing mark is kept, never reset;
//   - a later one, with the mark at least confirmAfter old, retires the row to
//     the state prune's retirement leaves: status 'done', completed_at now,
//     last_error UnresolvableGoneError, the mark KEPT, linked scan_results
//     written back done like RetireMiss. That takes it out of the upgrade sweep
//     (which needs an empty last_error) and the word recheck. The 053 trigger
//     clears upgrade_queued.
//
// The kept source_gone_at is how prune and enqueue_move tell this retirement
// from a never-fetched one: they resurrect only a sentinel row with no mark.
func (q *DBQueue) SettleGoneUpgradeTrip(ctx context.Context, id int64, confirmAfter time.Duration) (GoneOutcome, error) {
	out := GoneNotTrip
	err := db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		out = GoneNotTrip
		tx, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("queue: begin settle gone trip tx: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		now := q.now()
		var confirmed bool
		if err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(source_gone_at <= ?, 0) FROM work_queue
             WHERE id = ? AND status = 'processing' AND upgrade_queued = 1`,
			formatTime(now.Add(-confirmAfter)), id).Scan(&confirmed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("queue: read gone mark id %d: %w", id, err)
		}
		if confirmed {
			if _, err := tx.ExecContext(ctx,
				`UPDATE work_queue SET status = 'done', completed_at = ?, last_error = ?, refused_waits = 0,
                     attempts = 0
                 WHERE id = ?`, formatTime(now), UnresolvableGoneError, id); err != nil {
				return fmt.Errorf("queue: retire gone id %d: %w", id, err)
			}
			if err := writeBackScanResultsDone(ctx, tx, id); err != nil {
				return fmt.Errorf("queue: retire gone scan_results writeback: %w", err)
			}
			out = GoneRetired
		} else {
			if _, err := tx.ExecContext(ctx,
				`UPDATE work_queue SET status = 'done', last_error = '', refused_waits = 0, attempts = 0,
                     upgrade_miss_count = upgrade_miss_count + 1,
                     source_gone_at = COALESCE(source_gone_at, ?)
                 WHERE id = ?`, formatTime(now), id); err != nil {
				return fmt.Errorf("queue: mark gone id %d: %w", id, err)
			}
			out = GoneMarked
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("queue: commit settle gone trip tx: %w", err)
		}
		return nil
	})
	if err != nil {
		return GoneNotTrip, err
	}
	return out, nil
}

// FailGoneSource is SettleGoneUpgradeTrip for an ordinary claim (#1720), with
// the same two sightings: the first (or a young mark) is a Fail that records
// source_gone_at, a later one retires the row. The mark is kept only when a
// lyric had landed; NULL is the shape of prune's retirement, which a relink or a
// return of the file reopens. Both outcome columns are required, since a reopen
// clears one and a sidecar purge the other.
//
// A never-landed row's scan_results are DELETED, not written back done: a 'done'
// one survives the scan upsert, so the same path would never be offered again.
func (q *DBQueue) FailGoneSource(ctx context.Context, id int64, confirmAfter time.Duration) (GoneOutcome, error) {
	out := GoneNotTrip
	err := db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		out = GoneNotTrip
		tx, err := q.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("queue: begin fail gone tx: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		now := q.now()
		var mark sql.NullString
		var midClaim int
		if err := tx.QueryRowContext(ctx,
			`SELECT source_gone_at, COALESCE(webhook_mid_claim, 0) FROM work_queue WHERE id = ? AND status = 'processing' AND upgrade_queued = 0`,
			id).Scan(&mark, &midClaim); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return fmt.Errorf("queue: read gone mark id %d: %w", id, err)
		}
		// M3: a mid-claim webhook (#1812) is a request this attempt did not
		// answer; retiring would drop it. Keep the normal failTx backoff instead.
		if mark.Valid && mark.String <= formatTime(now.Add(-confirmAfter)) && midClaim == 0 {
			if _, err := tx.ExecContext(ctx,
				`UPDATE work_queue SET status = 'done', completed_at = ?, last_error = ?, refused_waits = 0,
                     source_gone_at = CASE WHEN outcome_type IS NOT NULL AND outcome_type NOT IN ('rejected', 'blocked')
                         THEN source_gone_at END
                 WHERE id = ?`, formatTime(now), UnresolvableGoneError, id); err != nil {
				return fmt.Errorf("queue: retire gone failed id %d: %w", id, err)
			}
			if err := dropGoneScanResultsTx(ctx, tx, id); err != nil {
				return err
			}
			// H2 (#1720 round 2): the shared writeBackScanResultsDone targets
			// every linked result regardless of path, which would set other-path
			// results to 'done' and strand a still-existing file permanently.
			// Scope the done writeback to same-path results only, then reset
			// other-path results to 'pending' so the next scan re-offers them.
			if err := writeBackSamePathScanResultsDoneTx(ctx, tx, id); err != nil {
				return fmt.Errorf("queue: retire gone scan_results writeback: %w", err)
			}
			if err := resetOtherPathScanResultsTx(ctx, tx, id); err != nil {
				return err
			}
			out = GoneRetired
		} else {
			since := now
			if mark.Valid {
				if since, err = parseTime(mark.String); err != nil {
					return fmt.Errorf("queue: parse gone mark id %d: %w", id, err)
				}
			}
			if _, err := q.failTx(ctx, tx, id, errors.New(goneSourceCause)); err != nil {
				return err
			}
			// M3: a mid-claim webhook keeps failTx's own backoff, not the 24 h
			// gone wait; the webhook's request must be answered at normal priority.
			if midClaim == 0 {
				if _, err := tx.ExecContext(ctx,
					`UPDATE work_queue SET source_gone_at = ?, next_attempt_at = ? WHERE id = ?`,
					formatTime(since), formatTime(since.Add(confirmAfter)), id); err != nil {
					return fmt.Errorf("queue: mark gone failed id %d: %w", id, err)
				}
			} else {
				if _, err := tx.ExecContext(ctx,
					`UPDATE work_queue SET source_gone_at = ? WHERE id = ?`,
					formatTime(since), id); err != nil {
					return fmt.Errorf("queue: mark gone failed id %d: %w", id, err)
				}
			}
			out = GoneMarked
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("queue: commit fail gone tx: %w", err)
		}
		return nil
	})
	if err != nil {
		return GoneNotTrip, err
	}
	return out, nil
}

// goneSourceCause is last_error on a failed row marked gone but not yet retired.
const goneSourceCause = "source file and output directory are gone; waiting for a second sighting"

// neverLanded is true of a row with no landed lyric: outcome_type is NULL
// (never completed) or records a nothing-written outcome (rejected, blocked).
// Plain ('unsynced') and unjudged synced lyrics have NULL sync_tier but DID
// write a file, so sync_tier is deliberately not part of this test (CodeRabbit
// #1815). The same classification drives the mark-keeping CASE above.
const neverLanded = `(outcome_type IS NULL OR outcome_type IN ('rejected', 'blocked'))`

// dropGoneScanResultsTx removes a never-landed row's same-path scan_results.
// Only scan_results whose file_path equals the row's source_path are deleted;
// linked rows at OTHER paths are handled separately by
// resetOtherPathScanResultsTx, which must run AFTER writeBackScanResultsDone
// (#1720 H2). One another row links goes only if that row is at the same path,
// idle, never landed and not hand-protected. ISRC/MBID are copied to
// work_queue before the delete so the row keeps its identity for a same-library
// relink; the prune layer derives the library scope from source_path when the
// scan_results are gone (#1720 H1).
func dropGoneScanResultsTx(ctx context.Context, tx *sql.Tx, id int64) error {
	const samePath = ` FROM scan_results sr
        WHERE sr.file_path = (SELECT source_path FROM work_queue WHERE id = ?1 AND source_path <> '')
          AND EXISTS (SELECT 1 FROM work_queue WHERE id = ?1 AND ` + neverLanded + `)
          AND NOT EXISTS (SELECT 1 FROM work_queue_scan_results j
                          JOIN work_queue o ON o.id = j.work_queue_id
                          WHERE j.scan_result_id = sr.id AND o.id <> ?1
                            AND (o.source_path <> (SELECT source_path FROM work_queue WHERE id = ?1)
                                 OR o.status = 'processing' OR o.outcome_type IS NOT NULL
                                 OR o.sync_tier IS NOT NULL OR ` + HandProtectedPredicate + `))`
	// Keep the row's identity before the scan_results that carried it go.
	if _, err := tx.ExecContext(ctx,
		`UPDATE work_queue SET
             isrc = COALESCE(NULLIF(isrc, ''), (SELECT MAX(NULLIF(sr.isrc, ''))`+samePath+`)),
             mbid = COALESCE(NULLIF(mbid, ''), (SELECT MAX(NULLIF(sr.recording_mbid, ''))`+samePath+`))
         WHERE id = ?1 OR id IN (SELECT work_queue_id FROM work_queue_scan_results WHERE scan_result_id IN (SELECT sr.id`+samePath+`))`, id); err != nil {
		return fmt.Errorf("queue: keep identity of gone id %d: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM scan_results WHERE id IN (SELECT sr.id`+samePath+`)`, id); err != nil {
		return fmt.Errorf("queue: drop scan_results of gone id %d: %w", id, err)
	}
	return nil
}

// resetOtherPathScanResultsTx sets linked scan_results at paths OTHER than the
// row's source_path back to 'pending' (#1720 H2). Runs after
// writeBackSamePathScanResultsDoneTx in FailGoneSource's retire branch, so the
// done writeback (scoped to same-path results only) cannot overwrite it.
func resetOtherPathScanResultsTx(ctx context.Context, tx *sql.Tx, id int64) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE scan_results SET status = 'pending'
         WHERE id IN (SELECT scan_result_id FROM work_queue_scan_results WHERE work_queue_id = ?1)
           AND file_path <> (SELECT source_path FROM work_queue WHERE id = ?1 AND source_path <> '')
           AND status != 'done' AND status != 'pending'`, id); err != nil {
		return fmt.Errorf("queue: reset other-path scan_results of gone id %d: %w", id, err)
	}
	return nil
}

// writeBackSamePathScanResultsDoneTx is writeBackScanResultsDone scoped to
// scan_results whose file_path equals the row's source_path (#1720 H2 round 2).
// The shared writeback targets every linked result regardless of path; in
// FailGoneSource's retire branch that would set other-path results to 'done',
// stranding a still-existing file permanently instead of re-offering it.
func writeBackSamePathScanResultsDoneTx(ctx context.Context, tx *sql.Tx, id int64) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE scan_results SET status = 'done'
         WHERE id IN (SELECT scan_result_id FROM work_queue_scan_results WHERE work_queue_id = ?1)
           AND file_path = (SELECT source_path FROM work_queue WHERE id = ?1 AND source_path <> '')
           AND status != 'done'`+scanResultNoLiveSibling, id, id)
	return err
}

// revivablePredicate is a retired row that never landed a lyric: the gone
// sentinel with no mark, prune's retirements included. Args: the sentinel.
const revivablePredicate = `status = 'done' AND last_error = ? AND source_gone_at IS NULL
           AND ` + neverLanded + notHandProtected

// planRetiredRevival returns the sources of the retired rows of inputs' identity
// that inputs may revive (#1720): the incoming file exists and the recorded one
// is that file or gone. undecided reports a stat that failed some other way. It
// stats outside any transaction, like planGoneSourceMove.
func (q *DBQueue) planRetiredRevival(ctx context.Context, inputs models.Inputs) (ok []string, undecided bool, _ error) {
	if inputs.SourcePath == "" {
		return nil, false, nil
	}
	artistKey, titleKey := IdentityKeys(inputs.Track)
	recorded, err := q.queryStrings(ctx,
		`SELECT source_path FROM work_queue WHERE artist_key = ? AND title_key = ? AND `+revivablePredicate,
		artistKey, titleKey, UnresolvableGoneError)
	if err != nil || len(recorded) == 0 {
		return nil, false, err
	}
	if _, err := q.stat(inputs.SourcePath); err != nil {
		return nil, !errors.Is(err, fs.ErrNotExist), nil
	}
	for _, path := range recorded {
		if path != inputs.SourcePath {
			if _, err := q.stat(path); !errors.Is(err, fs.ErrNotExist) {
				undecided = undecided || err != nil
				continue
			}
		}
		ok = append(ok, path)
	}
	return ok, undecided, nil
}

func (q *DBQueue) queryStrings(ctx context.Context, query string, args ...any) (out []string, retErr error) {
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: list retired sources: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, rows.Close()) }()
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("queue: scan retired source: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// reviveRetiredTx reopens the planned rows before the upsert, which then treats
// them as pending: incoming paths and scan_result, due now. The predicate and
// the recorded source are checked again here.
func reviveRetiredTx(ctx context.Context, tx *sql.Tx, inputs models.Inputs, edition string, recorded []string, priority int, now string) error {
	artistKey, titleKey := IdentityKeys(inputs.Track)
	for _, path := range recorded {
		if _, err := tx.ExecContext(ctx,
			`UPDATE work_queue SET status = 'pending', priority = ?, attempts = 0, next_attempt_at = ?,
                 last_error = '', completed_at = NULL, scan_result_id = NULL, refused_waits = 0,
                 outcome_type = NULL, outcome_detail = NULL, sync_tier = NULL, timing_outcome = NULL,
                 `+ClearWordRecheckQueued+`
             WHERE artist_key = ? AND title_key = ? AND edition = ? AND source_path = ? AND `+revivablePredicate,
			priority, now, artistKey, titleKey, edition, path, UnresolvableGoneError); err != nil {
			return fmt.Errorf("queue: revive retired row: %w", err)
		}
	}
	return nil
}

// clearMarkedGoneTx drops the gone sighting mark and the 24 h next_attempt_at
// on a failed row whose file a scan just found at the same path (#1720 M2).
// The scan only enqueues a file it saw on disk, so the gone premise is false:
// keeping the mark would park the row for another 24 h for no reason. Only
// scan-origin enqueues trigger this; a webhook at the same path does not prove
// the file is back. The row stays 'failed' — the upsert below re-pends it.
// Matches the same edition as reviveRetiredTx so a scan-return on one edition
// twin cannot clear the other's mark (#1720 round 2 L2).
func clearMarkedGoneTx(ctx context.Context, tx *sql.Tx, inputs models.Inputs, edition string, now string) error {
	if !inputs.FromScan || inputs.SourcePath == "" {
		return nil
	}
	artistKey, titleKey := IdentityKeys(inputs.Track)
	if _, err := tx.ExecContext(ctx,
		`UPDATE work_queue SET source_gone_at = NULL, next_attempt_at = ?
         WHERE artist_key = ? AND title_key = ? AND edition = ? AND source_path = ?
           AND status = 'failed' AND source_gone_at IS NOT NULL`,
		now, artistKey, titleKey, edition, inputs.SourcePath); err != nil {
		return fmt.Errorf("queue: clear marked gone on return: %w", err)
	}
	return nil
}

// ClearSourceGone drops the source-gone sighting mark: the file or its output
// directory is back, so the next gone sighting starts the two-sighting count
// over (#1597). A row with no mark is a no-op.
func (q *DBQueue) ClearSourceGone(ctx context.Context, id int64) error {
	return db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		if _, err := q.db.ExecContext(ctx,
			`UPDATE work_queue SET source_gone_at = NULL WHERE id = ? AND source_gone_at IS NOT NULL`, id); err != nil {
			return fmt.Errorf("queue: clear source gone id %d: %w", id, err)
		}
		return nil
	})
}
