package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/sydlexius/canticle/internal/dbtest"
	"github.com/sydlexius/canticle/internal/models"
)

func tierQueue(t *testing.T) (*DBQueue, *sql.DB) {
	t.Helper()
	dbh := dbtest.Open(t)
	return NewDBQueue(dbh), dbh
}

func tierInputs(name string) models.Inputs {
	return models.Inputs{Track: models.Track{ArtistName: "Artist", TrackName: name}, Outdir: "/out", Filename: name + ".lrc"}
}

// tierRow enqueues one row and then forces the columns in set.
func tierRow(t *testing.T, q *DBQueue, dbh *sql.DB, name, set string) int64 {
	t.Helper()
	item, err := q.Enqueue(context.Background(), tierInputs(name), PriorityScan)
	if err != nil {
		t.Fatal(err)
	}
	if set != "" {
		if _, err := dbh.Exec(`UPDATE work_queue SET `+set+` WHERE id = ?`, item.ID); err != nil {
			t.Fatal(err)
		}
	}
	return item.ID
}

func priorityOf(t *testing.T, dbh *sql.DB, id int64) (p int) {
	t.Helper()
	if err := dbh.QueryRow(`SELECT priority FROM work_queue WHERE id = ?`, id).Scan(&p); err != nil {
		t.Fatal(err)
	}
	return p
}

// failRow claims id by hand and fails it.
func failRow(t *testing.T, q *DBQueue, dbh *sql.DB, id int64) WorkItem {
	t.Helper()
	if _, err := dbh.Exec(`UPDATE work_queue SET status = 'processing' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	item, err := q.Fail(context.Background(), id, errors.New("boom"))
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// One due row per tier is drawn webhook, scan, error retry, upgrade, miss, on
// each claim path (#1810). The rows are inserted in the reverse order.
func TestDequeueRetryTierOrder(t *testing.T) {
	for _, tc := range []struct {
		name   string
		random bool
		batch  int
	}{{"deterministic", false, 0}, {"randomized", true, 0}, {"batched", true, 5}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			q, dbh := tierQueue(t)
			q.SetRandomized(tc.random)
			q.SetBatchSize(tc.batch)
			miss := tierRow(t, q, dbh, "miss", "status = 'deferred', priority = -100")
			upgrade := tierRow(t, q, dbh, "upgrade", "priority = -50, upgrade_queued = 1")
			retry := tierRow(t, q, dbh, "retry", "")
			failRow(t, q, dbh, retry)
			if _, err := dbh.Exec(`UPDATE work_queue SET next_attempt_at = '2000-01-01T00:00:00Z' WHERE id = ?`, retry); err != nil {
				t.Fatal(err)
			}
			scan := tierRow(t, q, dbh, "scan", "")
			webhook := tierRow(t, q, dbh, "webhook", "priority = 10")
			var got []int64
			for range 5 {
				item, err := q.Dequeue(ctx)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, item.ID)
			}
			if want := []int64{webhook, scan, retry, upgrade, miss}; !slices.Equal(got, want) {
				t.Errorf("claim order = %v; want %v", got, want)
			}
		})
	}
}

// A failing row, whatever tier it came from, takes RetryTierLimit retries at
// PriorityRetry and then shares the upgrade tier, where it is still claimed
// ahead of trips queued after it.
func TestFailRetryTierLimit(t *testing.T) {
	for _, from := range []int{PriorityScan, PriorityWebhook, PriorityMiss} {
		t.Run(fmt.Sprint(from), func(t *testing.T) {
			q, dbh := tierQueue(t)
			q.SetRandomized(false) // the trip shares the tier; oldest first here
			id := tierRow(t, q, dbh, "r", fmt.Sprintf("priority = %d", from))
			var got []int
			for range 5 {
				got = append(got, failRow(t, q, dbh, id).Priority)
			}
			want := []int{PriorityRetry, PriorityRetry, PriorityRetry, PriorityUpgrade, PriorityUpgrade}
			if !slices.Equal(got, want) {
				t.Errorf("priorities after each failure = %v; want %v", got, want)
			}
			tierRow(t, q, dbh, "trip", "priority = -50, upgrade_queued = 1")
			if _, err := dbh.Exec(`UPDATE work_queue SET next_attempt_at = '2000-01-01T00:00:00Z' WHERE id = ?`, id); err != nil {
				t.Fatal(err)
			}
			item, err := q.Dequeue(context.Background())
			if err != nil || item.ID != id {
				t.Errorf("Dequeue = %d, %v; want the chronic row %d", item.ID, err, id)
			}
		})
	}
}

// A failed upgrade trip stays with the trips, a parked word recheck keeps its
// priority, and a failed row later deferred returns to the miss tier.
func TestFailKeepsBackgroundRowsInTheirTier(t *testing.T) {
	q, dbh := tierQueue(t)
	trip := tierRow(t, q, dbh, "trip", "priority = -50, upgrade_queued = 1")
	if got := failRow(t, q, dbh, trip).Priority; got != PriorityUpgrade {
		t.Errorf("failed upgrade trip priority = %d; want %d", got, PriorityUpgrade)
	}
	recheck := tierRow(t, q, dbh, "recheck", "priority = -100, word_timing_state = 'queued'")
	if got := failRow(t, q, dbh, recheck).Priority; got != PriorityMiss {
		t.Errorf("failed word recheck priority = %d; want %d", got, PriorityMiss)
	}
	id := tierRow(t, q, dbh, "later-miss", "")
	failRow(t, q, dbh, id)
	if _, err := dbh.Exec(`UPDATE work_queue SET status = 'processing' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	item, err := q.Defer(context.Background(), id, time.Hour, errors.New("miss"))
	if err != nil || item.Priority != PriorityMiss {
		t.Errorf("deferred after failing: priority = %d, %v; want %d", item.Priority, err, PriorityMiss)
	}
}

// A refused-result wait is a deferral: a row carrying a failure tier leaves it,
// and one without keeps its priority.
func TestDeferRefusedDropsFailureTier(t *testing.T) {
	q, dbh := tierQueue(t)
	for from, want := range map[int]int{
		PriorityRetry: PriorityMiss, PriorityUpgrade: PriorityMiss, PriorityScan: PriorityScan, PriorityWebhook: PriorityWebhook,
	} {
		id := tierRow(t, q, dbh, fmt.Sprint(from), fmt.Sprintf("status = 'processing', priority = %d", from))
		if ok, err := q.DeferRefused(context.Background(), id, time.Hour, 3, "refused"); err != nil || !ok {
			t.Fatalf("DeferRefused = %v, %v", ok, err)
		}
		if got := priorityOf(t, dbh, id); got != want {
			t.Errorf("deferred from %d: priority = %d; want %d", from, got, want)
		}
	}
}

// A scan re-enqueue leaves a failed row's tier; a webhook raises it.
func TestEnqueueFailedRowPriority(t *testing.T) {
	q, dbh := tierQueue(t)
	id := tierRow(t, q, dbh, "r", "")
	failRow(t, q, dbh, id)
	for _, tc := range []struct{ enqueue, want int }{{PriorityScan, PriorityRetry}, {PriorityWebhook, PriorityWebhook}} {
		if _, err := q.Enqueue(context.Background(), tierInputs("r"), tc.enqueue); err != nil {
			t.Fatal(err)
		}
		if got := priorityOf(t, dbh, id); got != tc.want {
			t.Errorf("after enqueue at %d: priority = %d; want %d", tc.enqueue, got, tc.want)
		}
	}
}

// A scan enqueue landing while a retry is claimed must not lift it: a release
// returns it to 'failed' with that priority.
func TestEnqueueClaimedRetryKeepsTier(t *testing.T) {
	ctx := context.Background()
	q, dbh := tierQueue(t)
	id := tierRow(t, q, dbh, "r", "")
	failRow(t, q, dbh, id)
	if _, err := dbh.Exec(`UPDATE work_queue SET next_attempt_at = '2000-01-01T00:00:00Z' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Dequeue(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Enqueue(ctx, tierInputs("r"), PriorityScan); err != nil {
		t.Fatal(err)
	}
	if err := q.Release(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := priorityOf(t, dbh, id); got != PriorityRetry {
		t.Errorf("priority = %d; want %d", got, PriorityRetry)
	}
}

// A manual retry runs as requested work, ahead of error retries and trips.
func TestRetryRunsAtScanPriority(t *testing.T) {
	ctx := context.Background()
	q, dbh := tierQueue(t)
	q.SetRandomized(false)
	other := tierRow(t, q, dbh, "other", "")
	failRow(t, q, dbh, other)
	if _, err := dbh.Exec(`UPDATE work_queue SET next_attempt_at = '2000-01-01T00:00:00Z' WHERE id = ?`, other); err != nil {
		t.Fatal(err)
	}
	tierRow(t, q, dbh, "trip", "priority = -50, upgrade_queued = 1")
	id := tierRow(t, q, dbh, "r", "")
	failRow(t, q, dbh, id)
	item, err := q.Retry(ctx, id)
	if err != nil || item.Priority != PriorityScan {
		t.Fatalf("Retry priority = %d, %v; want %d", item.Priority, err, PriorityScan)
	}
	if claimed, err := q.Dequeue(ctx); err != nil || claimed.ID != id {
		t.Errorf("Dequeue = %d, %v; want the retried row %d", claimed.ID, err, id)
	}
}

// With the lookahead buffer full, manual retries are all claimed next, latest
// first, ahead of the buffered rows; a due webhook row still goes first. The
// "cli" case retries through a queue with default settings, as `queue retry` does.
func TestRetryJumpsTheLookaheadBuffer(t *testing.T) {
	for _, tc := range []struct {
		name         string
		webhook, cli bool
	}{{name: "serve"}, {name: "cli", cli: true}, {name: "webhook-due", webhook: true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			q, dbh := tierQueue(t)
			q.SetRandomized(true)
			q.SetBatchSize(5)
			for i := range 20 {
				tierRow(t, q, dbh, fmt.Sprintf("fresh%d", i), "")
			}
			var ids []int64
			for i := range 3 {
				ids = append(ids, tierRow(t, q, dbh, fmt.Sprint("r", i), "priority = -25, status = 'failed', next_attempt_at = '2999-01-01T00:00:00Z'"))
			}
			if _, err := q.Dequeue(ctx); err != nil { // stamps the buffer
				t.Fatal(err)
			}
			want := []int64{ids[2], ids[1], ids[0]}
			if tc.webhook {
				want = append([]int64{tierRow(t, q, dbh, "hook", "priority = 10")}, want...)
			}
			retrier := q
			if tc.cli {
				retrier = NewDBQueue(dbh)
			}
			for _, id := range ids {
				if _, err := retrier.Retry(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			var got []int64
			for range want {
				item, err := q.Dequeue(ctx)
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, item.ID)
			}
			if !slices.Equal(got, want) {
				t.Errorf("claim order = %v; want %v", got, want)
			}
		})
	}
}

// Reopening a done row drops a retry tier left from before it completed.
func TestReopenDoneRowDropsRetryTier(t *testing.T) {
	q, dbh := tierQueue(t)
	id := tierRow(t, q, dbh, "r", "status = 'done', priority = -25")
	tx, err := dbh.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := ReopenDoneRowTx(context.Background(), tx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := priorityOf(t, dbh, id); got != PriorityScan {
		t.Errorf("priority = %d; want %d", got, PriorityScan)
	}
}

// A retired row resurrected at a sibling path is new work, not a retry; a
// deferred miss keeps its priority.
func TestEnqueueMoveResurrectClearsFailureTier(t *testing.T) {
	for from, want := range map[int]int{PriorityRetry: PriorityScan, PriorityUpgrade: PriorityScan, PriorityMiss: PriorityMiss} {
		q, dbh := tierQueue(t)
		id := tierRow(t, q, dbh, "r", fmt.Sprintf("status = 'done', priority = %d, source_path = '/gone/r.flac'", from))
		if _, err := dbh.Exec(`UPDATE work_queue SET last_error = ? WHERE id = ?`, UnresolvableGoneError, id); err != nil {
			t.Fatal(err)
		}
		if _, err := dbh.Exec(moveResurrectSQL, "/gone/r.mp3", nil, "2000-01-01T00:00:00Z", id, "/gone/r.flac", UnresolvableGoneError); err != nil {
			t.Fatal(err)
		}
		if got := priorityOf(t, dbh, id); got != want {
			t.Errorf("resurrected from %d: priority = %d; want %d", from, got, want)
		}
	}
}
