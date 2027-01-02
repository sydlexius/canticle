package queue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"strings"
	"time"

	"github.com/sydlexius/canticle/internal/backoff"
	"github.com/sydlexius/canticle/internal/db"
	"github.com/sydlexius/canticle/internal/detectorbackfill"
	"github.com/sydlexius/canticle/internal/failsig"
	"github.com/sydlexius/canticle/internal/models"
	"github.com/sydlexius/canticle/internal/normalize"
)

// dequeueMaxAttempts bounds the SQLITE_BUSY retry loop for the worker-loop
// transitions (Dequeue/Complete/Fail). It mirrors scan's upsertMaxAttempts: a
// transient WAL lock clears well within a few geometric-backoff attempts, and a
// genuinely stuck lock still surfaces once exhausted rather than looping forever
// (#625).
const dequeueMaxAttempts = 5

// workQueueColumns is the full work_queue row column list, in the order the row scan
// reads it. Every query that returns a whole WorkItem uses it, so a new column is added once.
const workQueueColumns = `id, artist, title, album, album_artist, outdir, filename, source_path, status, priority, attempts, miss_count, providers_version, detect_instrumental, next_attempt_at, last_error, created_at, updated_at, completed_at, output_paths, scan_result_id, instrumental_result, music_sum, vocal_peak, speech_mean, vocal_class, detector_version, word_timing_state, upgrade_queued, timing_outcome, gate_complete, edition`

const (
	// StatusPending marks queued work ready to be processed.
	StatusPending = "pending"
	// StatusProcessing marks queued work currently being processed.
	StatusProcessing = "processing"
	// StatusDone marks queued work completed successfully.
	StatusDone = "done"
	// StatusFailed marks queued work that failed and may be retried after backoff.
	StatusFailed = "failed"
	// StatusDeferred marks queued work that produced a benign no-result miss and
	// has been rescheduled after a fixed cooldown. Unlike StatusFailed, a deferred
	// row does not count against the geometric retry budget: Defer leaves attempts
	// unchanged so each re-check waits the same fixed window. Deferred rows are
	// eligible for Dequeue once their next_attempt_at has elapsed, and they are
	// preserved by scan-priority Enqueue so bulk library scans cannot un-defer
	// them. A webhook-priority Enqueue resets next_attempt_at to now, providing
	// an intentional force-recheck escape hatch.
	StatusDeferred = "deferred"
	// StatusUnavailable marks a row RetireMiss retired after exhausting its
	// benign-miss budget (#477), so a row that never produced a sidecar is not
	// StatusDone. Terminal but revivable: only RecheckRetired moves it back to
	// StatusDeferred; Enqueue never revives it, at any priority. StatusFailed
	// rows are never routed here.
	StatusUnavailable = "unavailable"
)

const timeFormat = time.RFC3339

// ErrNotRetryable is returned by Retry when the targeted work item is not in
// the failed state and therefore cannot be safely reset (e.g. processing,
// done, or deferred). Deferred rows must use the Enqueue webhook-priority path
// to force an immediate re-check; Retry is intentionally not wired for them.
// This avoids racing the worker on rows it currently owns.
var ErrNotRetryable = errors.New("queue: work item is not in failed status")

// ErrCategoricalNotReopened is returned by Enqueue for an
// Inputs.ReopenCategorical enqueue (#972) whose categorical row could not be
// reopened and would have kept its paths. Nothing was written or linked: the
// caller leaves its scan result pending and offers it again on a later scan.
var ErrCategoricalNotReopened = errors.New("queue: categorical row not reopened for a different recording")

// InputsQueue is a FIFO queue for processing work items.
type InputsQueue struct {
	Queue []models.Inputs
}

// NewInputsQueue creates an empty InputsQueue.
func NewInputsQueue() *InputsQueue {
	return &InputsQueue{}
}

// Next returns the front item without removing it, or an error if the queue is empty.
func (q *InputsQueue) Next() (models.Inputs, error) {
	if q.Empty() {
		return models.Inputs{}, fmt.Errorf("queue is empty")
	}
	return q.Queue[0], nil
}

// Pop removes and returns the front item, or an error if the queue is empty.
func (q *InputsQueue) Pop() (models.Inputs, error) {
	if q.Empty() {
		return models.Inputs{}, fmt.Errorf("queue is empty")
	}
	tmp := q.Queue[0]
	q.Queue[0] = models.Inputs{} // clear reference to avoid memory leak
	q.Queue = q.Queue[1:]
	return tmp, nil
}

// Push adds an item to the back of the queue.
func (q *InputsQueue) Push(i models.Inputs) {
	q.Queue = append(q.Queue, i)
}

// Len returns the number of items in the queue.
func (q *InputsQueue) Len() int {
	return len(q.Queue)
}

// Empty returns true if the queue has no items.
func (q *InputsQueue) Empty() bool {
	return len(q.Queue) == 0
}

// IdentityKeys is the (artist_key, title_key) a work_queue row is stored under
// for track: Enqueue writes exactly these, and a lyric block is keyed by them
// (#1394). Pass the row's own Inputs.Track (the raw track artist, never a
// resolved album artist) to get the row's identity.
func IdentityKeys(track models.Track) (artistKey, titleKey string) {
	return normalize.NormalizeKey(track.ArtistName), normalize.NormalizeKey(track.TrackName)
}

// WorkItem represents a persisted queue row.
type WorkItem struct {
	ID        int64
	Inputs    models.Inputs
	Status    string
	Priority  int
	Attempts  int
	MissCount int
	// ProvidersVersion is the active provider-set generation (providers.Generation)
	// stamped onto the row at enqueue time. It is written only on the initial
	// insert; the ON CONFLICT refresh and the Defer/RecheckDeferred paths leave it
	// unchanged, so a row keeps the generation it was first enqueued under. The
	// worker compares it against the current generation to invalidate cached
	// results when the provider set changes. 0 means "no generation configured".
	ProvidersVersion int
	// DetectInstrumental is the per-item instrumental-detection decision stamped
	// onto the row at enqueue time (resolved CLI > per-library > global). Written
	// only on the initial insert; the ON CONFLICT refresh and Defer/RecheckDeferred
	// paths leave it unchanged. nil (NULL) means "no decision stamped" -> the worker
	// falls back to the global config default, which covers all pre-existing rows.
	DetectInstrumental *bool
	NextAttemptAt      time.Time
	LastError          string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	CompletedAt        *time.Time
	// InstrumentalResult and the five Detector* fields carry the stored audio-
	// detection outcome + telemetry (SetInstrumentalResult / StampUnclassifiedMiss)
	// onto the dequeued item so the worker can re-decide a deferred row from cached
	// scores without re-running YAMNet inference (#582). All are pointers: nil means
	// the column is NULL (detection never ran for this row), distinct from a real
	// 0 result or 0.0 score. detector_version keys cache validity - a stored score
	// is reusable only while it matches the current detector model version.
	InstrumentalResult *int
	DetectorMusicSum   *float64
	DetectorVocalPeak  *float64
	DetectorSpeechMean *float64
	DetectorVocalClass *string
	DetectorVersion    *string
	// DetectorGateComplete is work_queue.gate_complete (#511): true only when the
	// stored scores came from a complete classifier response. nil (NULL) is a row
	// stamped before migration 070; the worker's memo reuses stored scores only
	// when this is true, so NULL and false both force a live detection.
	DetectorGateComplete *bool
	// WordTimingState is the #982 re-examination state (WordTiming*); empty
	// means NULL, never examined. The worker reads it to spot a flipped row.
	WordTimingState string
	// UpgradeQueued: this trip is an upgrade re-fetch of a settled file (#553).
	UpgradeQueued bool
	// TimingOutcome is the row's stored timing verdict (#440); empty means NULL.
	// An upgrade trip over a mis_synced row reads it (#1120).
	TimingOutcome string
	// Edition is part of the row identity (#1525): EditionNone or
	// EditionInstrumental. Set on insert; never updated in place, except by the
	// split of legacy shared rows (titlerepair.Split), which re-keys '' to
	// EditionInstrumental.
	Edition string
}

// DBQueue is a SQLite-backed queue for durable lyrics work.
type DBQueue struct {
	db          *sql.DB
	baseBackoff time.Duration
	maxBackoff  time.Duration
	now         func() time.Time
	// stat is the filesystem seam Enqueue's gone-source check reads (#1262);
	// os.Stat outside tests.
	stat func(string) (fs.FileInfo, error)
	// randomized shuffles the dequeue order within each priority tier to remove
	// the strictly-alphabetical request fingerprint. On by default; flip to false
	// (via SetRandomized) to restore deterministic created_at/id ordering. Also
	// doubles as the test seam for deterministic ordering assertions.
	randomized bool
	// batchSize is the shuffled lookahead buffer size (#571). When randomized and
	// > 0, Dequeue draws this many eligible rows at random once per batch and
	// serves them in a stamped order; <= 0 restores the per-item random path. Set
	// via SetBatchSize from the commands layer after config is loaded.
	batchSize int
	// providersVersion is the current providers generation stamped onto new
	// work_queue rows by Enqueue. 0 means "not configured" and preserves
	// backward compatibility with call sites that do not supply a generation.
	// Set via SetProvidersVersion from the commands layer after config is loaded.
	providersVersion int
	// editionRule computes a new row's edition (SetEditionRule); nil gives
	// every row EditionNone.
	editionRule EditionRule
}

// NewDBQueue returns a durable queue backed by db.
func NewDBQueue(db *sql.DB) *DBQueue {
	return &DBQueue{
		db:          db,
		baseBackoff: backoff.DefaultBase,
		maxBackoff:  backoff.DefaultMax,
		now:         time.Now,
		stat:        os.Stat,
		randomized:  true,
		batchSize:   defaultBatchSize,
	}
}

// defaultBatchSize keeps NewDBQueue self-consistent when a caller never calls
// SetBatchSize. It mirrors config.queueBatchSizeDefault; the commands layer
// wires the configured value over it at startup.
const defaultBatchSize = 10

// SetBatchSize sets the shuffled lookahead buffer size (#571). It lets callers
// apply the configured queue.batch_size / MXLRC_QUEUE_BATCH_SIZE setting without
// changing the NewDBQueue call sites. A value <= 0 disables batching and
// restores the per-item random path.
func (q *DBQueue) SetBatchSize(n int) {
	q.batchSize = n
}

// SetRandomized toggles whether Dequeue shuffles within a priority tier. It lets
// callers apply the configured queue.randomize / MXLRC_QUEUE_RANDOMIZE setting
// without changing the NewDBQueue call sites.
func (q *DBQueue) SetRandomized(b bool) {
	q.randomized = b
}

// SetProvidersVersion configures the providers generation stamped onto new
// work_queue rows by Enqueue. The generation is computed by providers.Generation
// from the current active provider set and changes when providers are added or
// removed. A value of 0 (the default) preserves backward compatibility.
func (q *DBQueue) SetProvidersVersion(v int) {
	q.providersVersion = v
}

// Enqueue atomically inserts a new work item or refreshes an existing retryable
// item with the same normalized artist/title key. When the item carries a
// scan_result_id, the link is also recorded in work_queue_scan_results so a
// later Complete writeback can flip every collapsed scan_results row, not just
// the first one observed. The link is recorded for every caller that carries
// a scan_result_id (an inventory-matched webhook included); only inputs.FromScan
// decides whether a word-recheck row is reopened.
//
// On a collision the row keeps a settled or in-flight row's paths, with one
// exception (#1262): when the row's source file is gone and the incoming path
// is the same-stem file that replaced it (a format swap), the row is moved to
// the incoming path first, telemetry intact. See planGoneSourceMove.
// A scan enqueue with inputs.ReopenCategorical (#972) is the second: it
// reopens a done + categorical row and moves it here, or returns
// ErrCategoricalNotReopened with nothing linked. See reopenCategoricalForScan.
//
// Priority update semantics on conflict:
//   - A webhook-priority (>= PriorityWebhook) enqueue always overrides the
//     stored priority so an explicit webhook can always preempt a deferred miss.
//   - A scan-priority (< PriorityWebhook) enqueue preserves the stored priority
//     when the row is deferred so that PriorityMiss deprioritization survives
//     bulk library scans and the deferred row stays behind fresh work.
//   - A scan-priority enqueue likewise preserves a failed row's retry tier
//     (#1810), so a rescan cannot lift a failing row to scan priority.
//   - For all other states the higher of the two priorities wins.
func (q *DBQueue) Enqueue(ctx context.Context, inputs models.Inputs, priority int) (WorkItem, error) {
	now := formatTime(q.now())
	outputPaths, err := marshalOutputPaths(inputs)
	if err != nil {
		return WorkItem{}, err
	}
	// High-priority (webhook) duplicates of a failed row reset next_attempt_at to
	// now so the work becomes immediately retry-eligible rather than waiting out
	// the previous backoff. Scan-priority duplicates preserve the existing backoff
	// so rate-limit protection stays in effect for bulk scan traffic. The worker's
	// global circuit breaker still guards against actual upstream rate limits.
	refreshFailedBackoff := 0
	if priority >= PriorityWebhook {
		refreshFailedBackoff = 1
	}
	move, err := q.planGoneSourceMove(ctx, inputs)
	if err != nil {
		return WorkItem{}, err
	}
	revivable, undecided, err := q.planRetiredRevival(ctx, inputs)
	if err != nil {
		return WorkItem{}, err
	}
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: begin enqueue tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if move != nil {
		if _, err := moveGoneSourceTx(ctx, tx, move, inputs, now); err != nil {
			return WorkItem{}, err
		}
	}

	// The edition is resolved before anything below reads a row by its keys
	// (#1559): the scan-origin reopens act on this edition's row only, never on
	// the twin that shares the keys.
	artistKey, titleKey := IdentityKeys(inputs.Track)
	edition, err := q.resolveEditionTx(ctx, tx, artistKey, titleKey, inputs.Track, inputs.SourcePath)
	if err != nil {
		return WorkItem{}, err
	}

	// A retired row that never landed a lyric is revived for a file that exists
	// (#1720); otherwise the upsert keeps it 'done' on its dead path.
	if err := reviveRetiredTx(ctx, tx, inputs, edition, revivable, priority, now); err != nil {
		return WorkItem{}, err
	}

	// M2: a scan that found the file at the same path drops the gone mark and
	// the 24 h wait on a failed row (#1720).
	if err := clearMarkedGoneTx(ctx, tx, inputs, edition, now); err != nil {
		return WorkItem{}, err
	}

	// A SCAN collision with a word-recheck row (#982, 'deferred'+'queued')
	// reopens it for an ordinary fetch first (#1039), so the upsert below treats
	// it as the fresh 'pending' row it now is. Origin is the explicit
	// inputs.FromScan, set only by the scan enqueuer for a scan_result it just
	// reserved from 'pending' (sidecar gone, --update, a new copy): the file
	// wants fetching. ScanResultID is NOT an origin signal: an inventory-matched
	// webhook carries one too (scan.ResultInputs). A webhook, or any unmarked
	// caller, says only "this file changed", so it mirrors a 'done' row and keeps
	// recheck mode and its paths, and the settled .lrc stays safe.
	if inputs.FromScan {
		if err := reopenWordRecheckForScan(ctx, tx, inputs, edition, q.now()); err != nil {
			return WorkItem{}, err
		}
		if inputs.ReopenCategorical {
			if err := reopenCategoricalForScan(ctx, tx, inputs, edition, q.now()); err != nil {
				return WorkItem{}, err
			}
		}
		if inputs.ReopenAdopted {
			if err := reopenAdoptedForScan(ctx, tx, inputs, edition, q.now()); err != nil {
				return WorkItem{}, err
			}
		}
	}

	// edition is identity (#1525): the conflict target names it and the update
	// below never writes it.
	row := tx.QueryRowContext(ctx,
		`INSERT INTO work_queue (
             artist, title, album, album_artist, artist_key, title_key, edition, outdir, filename, source_path, output_paths, scan_result_id, status, priority, providers_version, detect_instrumental, next_attempt_at
         )
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
         ON CONFLICT(artist_key, title_key, edition) DO UPDATE SET
             artist = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.artist
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.artist
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.artist
                 ELSE excluded.artist
             END,
             title = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.title
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.title
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.title
                 ELSE excluded.title
             END,
             album = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.album
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.album
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.album
                 ELSE excluded.album
             END,
             album_artist = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.album_artist
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.album_artist
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.album_artist
                 ELSE excluded.album_artist
             END,
             outdir = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.outdir
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.outdir
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.outdir
                 ELSE excluded.outdir
             END,
             filename = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.filename
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.filename
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.filename
                 ELSE excluded.filename
             END,
             source_path = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.source_path
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.source_path
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.source_path
                 ELSE excluded.source_path
             END,
             output_paths = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.output_paths
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.output_paths
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.output_paths
                 ELSE excluded.output_paths
             END,
             scan_result_id = COALESCE(work_queue.scan_result_id, excluded.scan_result_id),
             -- A gone sighting (#1720) speaks for the path it was made at.
             source_gone_at = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.source_gone_at
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.source_gone_at
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.source_gone_at
                 WHEN excluded.source_path <> work_queue.source_path THEN NULL
                 ELSE work_queue.source_gone_at
             END,
             -- providers_version is deliberately absent (#825): on a stored row it
             -- names the generation the row's verdict was reached under, which only
             -- the worker's verdict write knows (TimingRecord.Generation). An
             -- enqueue reaches no verdict, so it never writes one.
             priority = CASE
                 WHEN excluded.priority >= 10 THEN excluded.priority           -- PriorityWebhook always wins
                 WHEN work_queue.status = 'deferred' THEN work_queue.priority  -- preserve miss deprioritization
                 WHEN work_queue.status = 'failed' THEN work_queue.priority    -- preserve the retry tier
                 -- A claimed retry or deferral too: a release puts it back.
                 WHEN work_queue.status = 'processing' AND work_queue.prev_status IN ('failed', 'deferred') THEN work_queue.priority
                 ELSE max(work_queue.priority, excluded.priority)
             END,
             -- The fetch in hand may fail; failTx then keeps this priority (#1810).
             webhook_mid_claim = CASE
                 WHEN work_queue.status = 'processing' AND excluded.priority >= 10 THEN 1
                 ELSE work_queue.webhook_mid_claim
             END,
             status = CASE
                 -- 'unavailable' is terminal like 'done' (#477): a collision must not
                 -- reset it to 'pending'. This CASE keeps it at every priority.
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing', 'failed', 'deferred') THEN work_queue.status
                 ELSE 'pending'
             END,
             next_attempt_at = CASE
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing') THEN work_queue.next_attempt_at
                 WHEN work_queue.status = 'failed' AND ? = 1 THEN excluded.next_attempt_at
                 WHEN work_queue.status = 'failed' THEN work_queue.next_attempt_at
                 WHEN work_queue.status = 'deferred' AND ? = 1 THEN excluded.next_attempt_at
                 WHEN work_queue.status = 'deferred' THEN work_queue.next_attempt_at
                 ELSE excluded.next_attempt_at
             END,
             last_error = CASE
                 -- Load-bearing for 'unavailable': RecheckRetired matches on the
                 -- missLimitReachedError sentinel, so clearing it strands the row.
                 WHEN work_queue.status IN ('done', 'unavailable', 'processing', 'failed', 'deferred') THEN work_queue.last_error
                 ELSE ''
             END,
             completed_at = CASE
                 WHEN work_queue.status IN ('done', 'unavailable') THEN work_queue.completed_at
                 WHEN COALESCE(work_queue.word_timing_state, '') = 'queued' THEN work_queue.completed_at
                 WHEN work_queue.upgrade_queued = 1 THEN work_queue.completed_at -- #553: the file on disk
                 ELSE NULL
             END
         RETURNING `+workQueueColumns,
		inputs.Track.ArtistName,
		inputs.Track.TrackName,
		inputs.Track.AlbumName,
		inputs.Track.AlbumArtist,
		artistKey,
		titleKey,
		edition,
		inputs.Outdir,
		inputs.Filename,
		inputs.SourcePath,
		outputPaths,
		nullableID(inputs.ScanResultID),
		StatusPending,
		priority,
		q.providersVersion,
		nullableBool(inputs.DetectInstrumental),
		now,
		refreshFailedBackoff,
		refreshFailedBackoff,
	)
	item, err := scanWorkItem(row)
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: enqueue: %w", err)
	}
	if inputs.ScanResultID > 0 {
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO work_queue_scan_results (work_queue_id, scan_result_id)
             VALUES (?, ?)`,
			item.ID, inputs.ScanResultID,
		); err != nil {
			return WorkItem{}, fmt.Errorf("queue: link scan_result %d: %w", inputs.ScanResultID, err)
		}
		// A scan enqueue that lands on a terminal row queued nothing, and that
		// row will never write its status back to the scan row the enqueuer
		// just reserved as 'processing' (#1586). Settle it here, as RetireMiss
		// does for 'unavailable' (scan_results has no such state), under the
		// owner guard every done writeback carries.
		if inputs.FromScan && (item.Status == StatusDone || item.Status == StatusUnavailable) {
			// A revival left undecided by a stat error keeps the result
			// pending, so a later scan offers the file again (#1720).
			settled := "done"
			if undecided {
				settled = "pending"
			}
			if _, err := tx.ExecContext(ctx, `UPDATE scan_results SET status = ?1 WHERE id = ?2 AND status != ?1`+scanResultNoLiveSibling,
				settled, inputs.ScanResultID, item.ID); err != nil {
				return WorkItem{}, fmt.Errorf("queue: settle scan_result %d against terminal row %d: %w", inputs.ScanResultID, item.ID, err)
			}
		}
	}
	// Webhook-priority work preempts the shuffled lookahead buffer (#571): clear
	// batch_seq on every buffered row so the next Dequeue redraws a batch that
	// includes this just-enqueued row, which then wins on priority DESC. Reuses
	// the same priority >= PriorityWebhook branch that refreshes failed backoff.
	// Harmless when batching is off (no rows carry batch_seq) and a no-op when the
	// buffer is already empty. Worst-case added latency is a single dequeue.
	if priority >= PriorityWebhook {
		if _, err := tx.ExecContext(ctx, clearBatchBufferSQL); err != nil {
			return WorkItem{}, fmt.Errorf("queue: clear batch buffer on webhook enqueue: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return WorkItem{}, fmt.Errorf("queue: commit enqueue tx: %w", err)
	}
	return item, nil
}

// dequeueRandomizedSQL claims the next ready item, shuffling within a priority
// tier (anti-scraping fingerprint). The ORDER BY lives inside the subquery, so
// each variant is a complete, standalone statement (no concatenation, no
// interpolation -> no gosec concern). Like every claim path it clears batch_seq,
// so a row buffered before batching was switched off cannot carry its stamp into
// processing and later pin a buffer slot it can never be served from (#999).
// Every claim also clears adopted_at (#1586): a row a worker has claimed has
// been fetched for, so it is no longer "adopted and never fetched".
const dequeueRandomizedSQL = `UPDATE work_queue
         SET status = 'processing',
             prev_status = status,
             claimed_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now'),
             adopted_at = NULL,
             webhook_mid_claim = 0,
             batch_seq = NULL
         WHERE id = (
             SELECT id
             FROM work_queue
             WHERE status IN ('pending', 'failed', 'deferred')
               AND next_attempt_at <= ?
             ORDER BY priority DESC, RANDOM()
             LIMIT 1
         )
         RETURNING ` + workQueueColumns

// dequeueDeterministicSQL claims the next ready item in stable FIFO order within
// a priority tier (created_at, then id). The background tiers (negative priority)
// take the row that has been due longest first, so an old row that keeps failing
// goes behind the work already waiting instead of being claimed every time it
// comes due (#1810). Clears batch_seq for the same reason as
// dequeueRandomizedSQL (#999).
const dequeueDeterministicSQL = `UPDATE work_queue
         SET status = 'processing',
             prev_status = status,
             claimed_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now'),
             adopted_at = NULL,
             webhook_mid_claim = 0,
             batch_seq = NULL
         WHERE id = (
             SELECT id
             FROM work_queue
             WHERE status IN ('pending', 'failed', 'deferred')
               AND next_attempt_at <= ?
             ORDER BY priority DESC,
                      CASE WHEN priority < 0 THEN next_attempt_at END ASC,
                      created_at ASC, id ASC
             LIMIT 1
         )
         RETURNING ` + workQueueColumns

// clearBatchBufferSQL empties the lookahead buffer so the next Dequeue redraws
// it in priority order. Served by idx_work_queue_batch_seq.
const clearBatchBufferSQL = `UPDATE work_queue SET batch_seq = NULL WHERE batch_seq IS NOT NULL`

// dequeueBatchedClaimSQL claims the eligible buffered row with the lowest
// batch_seq and clears its batch_seq in the same atomic statement, so a claimed
// row leaves the buffer at claim time. It re-applies the full eligibility
// predicate, so a buffered row that was since completed, pruned, or re-keyed
// simply fails to match and is skipped rather than served (batch_seq is
// advisory). prev_status is stamped exactly as the non-batched claims do,
// preserving the #569 invariant that claiming and prev_status stamping are
// atomic. (RETURNING list duplicated across the claim statements as elsewhere in
// this file; a dedup is a separate refactor.)
const dequeueBatchedClaimSQL = `UPDATE work_queue
         SET status = 'processing',
             prev_status = status,
             claimed_at = strftime('%Y-%m-%dT%H:%M:%SZ', 'now'),
             adopted_at = NULL,
             webhook_mid_claim = 0,
             batch_seq = NULL
         WHERE id = (
             SELECT id
             FROM work_queue
             WHERE status IN ('pending', 'failed', 'deferred')
               AND next_attempt_at <= ?
               AND batch_seq IS NOT NULL
             ORDER BY batch_seq ASC
             LIMIT 1
         )
         RETURNING ` + workQueueColumns

// refillBufferSQL stamps batch_seq = offset + 1 .. offset + N on the next N
// eligible unbuffered rows, randomizing composition and intra-tier order while
// preserving priority tiers (webhook rows draw first). The RANDOM() shuffle is
// the anti-fingerprint mechanism. The leading `?` is a batch_seq offset: refill
// appends drawn rows AFTER the rows already buffered (offset = current max
// batch_seq), so a rolling top-up never collides with, nor reorders, the buffer's
// existing claim order (#587). Offset 0 is the empty-buffer case (stamps 1..N).
// ROW_NUMBER() and UPDATE ... FROM are both supported by modernc.org/sqlite
// (proven in migration 004). batch_seq IS NULL restricts the draw to rows not
// already buffered.
//
// The subquery's `ORDER BY rn` before `LIMIT ?` is load-bearing: the window
// ORDER BY only assigns rn, and SQLite leaves the final row order undefined
// without a top-level ORDER BY, so LIMIT could otherwise keep an arbitrary N
// rows rather than the top-N by priority -- dropping a high-priority (webhook)
// row from the draw. Ordering by rn guarantees LIMIT takes ranks 1..N.
const refillBufferSQL = `UPDATE work_queue
         SET batch_seq = ranked.rn + ?
         FROM (
             SELECT id, ROW_NUMBER() OVER (ORDER BY priority DESC, RANDOM()) AS rn
             FROM work_queue
             WHERE status IN ('pending', 'failed', 'deferred')
               AND next_attempt_at <= ?
               AND batch_seq IS NULL
             ORDER BY rn
             LIMIT ?
         ) AS ranked
         WHERE work_queue.id = ranked.id`

// Dequeue atomically claims the next ready item and marks it processing. Three
// paths, by config: deterministic FIFO (randomize=false), per-item random
// (randomize=true, batch_size<=0), or the shuffled lookahead buffer
// (randomize=true, batch_size>0, the default). See #571.
func (q *DBQueue) Dequeue(ctx context.Context) (WorkItem, error) {
	// Retry the whole claim on SQLITE_BUSY: a concurrent bulk write (a maintenance
	// UPDATE, a reconcile pass) makes a poll fail with a transient lock, and the
	// worker is a single serialized loop so every dropped poll is lost throughput
	// at exactly the moment the DB is busiest. busy_timeout alone does NOT cover
	// this - SQLITE_BUSY_SNAPSHOT (517), a WAL write-write conflict, fails
	// immediately regardless of the timeout. Retrying is safe: each path is atomic
	// (a single claim statement, or dequeueBatched's BeginTx...Commit that rolls
	// back cleanly on failure), so a retry re-runs from a clean slate. sql.ErrNoRows
	// is not a SQLITE_BUSY error, so an empty queue returns on the first attempt.
	// (#625)
	var item WorkItem
	err := db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		var derr error
		item, derr = q.dequeueOnce(ctx)
		return derr
	})
	return item, err
}

// dequeueOnce performs a single claim attempt across the three configured paths.
// Wrapped by Dequeue in db.RetryOnBusy.
func (q *DBQueue) dequeueOnce(ctx context.Context) (WorkItem, error) {
	now := formatTime(q.now())
	if q.randomized && q.batchSize > 0 {
		return q.dequeueBatched(ctx, now)
	}
	query := dequeueDeterministicSQL
	if q.randomized {
		query = dequeueRandomizedSQL
	}
	item, err := scanWorkItem(q.db.QueryRowContext(ctx, query, now))
	if errors.Is(err, sql.ErrNoRows) {
		return WorkItem{}, sql.ErrNoRows
	}
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: dequeue: %w", err)
	}
	return item, nil
}

// clearStaleBatchSeqSQL drops the batch_seq stamp from every buffered row the
// batched claim can no longer serve: its status left the eligible set or its
// next_attempt_at moved past now (#999). The predicate is the exact negation of
// the claim's (dequeueBatchedClaimSQL) and the "Up next" panel's
// (reports.UpNext) eligibility test, so afterwards "stamped" and "servable" are
// the same set. The batch_seq IS NOT NULL term keeps it on the partial index
// idx_work_queue_batch_seq, so its cost is bounded by the buffer, not the table.
// A cleared row is simply unbuffered: once eligible again it is redrawn by a
// later refill like any other row, instead of jumping the buffer on a stale low
// batch_seq.
const clearStaleBatchSeqSQL = `UPDATE work_queue
         SET batch_seq = NULL
         WHERE batch_seq IS NOT NULL
           AND NOT (status IN ('pending', 'failed', 'deferred')
                    AND next_attempt_at <= ?)`

// refillBuffer tops the lookahead buffer up to batchSize by drawing the next
// eligible unbuffered rows and appending them AFTER the current max batch_seq. It
// is what keeps the buffer populated between the worker's claim cycles (#587):
// instead of draining to empty and only redrawing on the next Dequeue, the buffer
// is refilled on every Dequeue, so the #572 panel always shows the next batchSize
// items rather than going blank during the worker's pacer wait. Drawn rows keep
// the RANDOM()-within-priority order (#571 anti-fingerprint) and, via the offset,
// always sort after the rows already buffered -- so the lowest-batch_seq claim
// order is preserved and no existing buffered row is reordered. A no-op once the
// buffer already holds batchSize rows. Runs inside the caller's transaction.
//
// Stale stamps are cleared first (#999). A stamped row that left eligibility
// (deferred into the future, or claimed through a path that did not clear its
// stamp) can never be claimed, and the claim was the only thing that cleared
// batch_seq, so it would be counted as "full" by every census and shrink the
// buffer permanently. Clearing here, inside the refill transaction, rather than
// in a one-shot migration, heals existing databases on the first Dequeue AND any
// stamp that goes stale later, whatever the path. After the clear every stamped
// row is servable, so the census COUNT is the servable count, while
// MAX(batch_seq) is still taken over every remaining stamp, so new stamps append
// after all of them (#587).
func (q *DBQueue) refillBuffer(ctx context.Context, tx *sql.Tx, now string) error {
	if _, err := tx.ExecContext(ctx, clearStaleBatchSeqSQL, now); err != nil {
		return fmt.Errorf("queue: clear stale buffer stamps: %w", err)
	}
	var count, maxSeq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(batch_seq), 0) FROM work_queue WHERE batch_seq IS NOT NULL`,
	).Scan(&count, &maxSeq); err != nil {
		return fmt.Errorf("queue: buffer census: %w", err)
	}
	limit := int64(q.batchSize) - count
	if limit <= 0 {
		return nil // buffer already full
	}
	// maxSeq is read here (not as a SQL subquery inside the UPDATE) to avoid
	// reading batch_seq while the same statement writes it.
	if _, err := tx.ExecContext(ctx, refillBufferSQL, maxSeq, now, limit); err != nil {
		return fmt.Errorf("queue: refill buffer: %w", err)
	}
	return nil
}

// dequeueBatched serves the shuffled lookahead buffer: top the buffer up to
// batchSize, then claim the lowest-batch_seq eligible buffered row. Topping up on
// every Dequeue (rather than only when the buffer drains to empty) keeps the
// buffer populated between claim cycles, so the #572 "Up next" panel shows the
// next batchSize items instead of going blank during the worker's pacer wait
// (#587). The refill and the claim share one transaction -- the DB is
// single-connection, but two bare statements would release it, letting a
// concurrent webhook Enqueue clear batch_seq between them; holding the connection
// across the refill+claim window keeps the operation coherent (the #571 reason).
// The claim itself stays a single atomic UPDATE ... RETURNING.
func (q *DBQueue) dequeueBatched(ctx context.Context, now string) (WorkItem, error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: begin batched dequeue tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := q.refillBuffer(ctx, tx, now); err != nil {
		return WorkItem{}, err
	}
	item, err := scanWorkItem(tx.QueryRowContext(ctx, dequeueBatchedClaimSQL, now))
	if errors.Is(err, sql.ErrNoRows) {
		// Pool genuinely empty (refill drew nothing). Commit anyway: the refill
		// may have cleared stale stamps (#999), and rolling that back would let
		// an idle queue keep a stale row's old batch_seq until it came due and
		// jumped the buffer.
		if cerr := tx.Commit(); cerr != nil {
			return WorkItem{}, fmt.Errorf("queue: commit empty batched dequeue tx: %w", cerr)
		}
		return WorkItem{}, sql.ErrNoRows
	}
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: batched claim: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return WorkItem{}, fmt.Errorf("queue: commit batched dequeue tx: %w", err)
	}
	return item, nil
}

// Complete marks a processing item done. Every scan_results row linked through
// work_queue_scan_results is flipped to 'done' inside the same transaction, so
// a successful Complete guarantees the work_queue row and all originating
// scan_results agree. Crash or partial-write between the updates is impossible:
// SQLite either commits the whole transaction or rolls back.
func (q *DBQueue) Complete(ctx context.Context, id int64) error {
	// Retry on SQLITE_BUSY: a dropped Complete has a larger blast radius than a
	// dropped poll - the finished item stays 'processing' and is re-dequeued and
	// re-processed. The whole transaction rolls back on a BUSY before commit, so a
	// retry re-runs cleanly; requireAffected's "not processing" error is not a
	// SQLITE_BUSY error, so an already-completed row returns immediately. (#625)
	return db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		return q.completeOnce(ctx, id)
	})
}

func (q *DBQueue) completeOnce(ctx context.Context, id int64) error {
	now := formatTime(q.now())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("queue: begin complete tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// refused_waits is zeroed on settle so a row later reopened from done gets a
	// fresh DeferRefused wait budget (#950). An upgrade trip over a mis_synced
	// row that completes still mis_synced (the writer KEPT a better file on
	// every path, #553) was answered by the lanes, so it records its #1120 pass
	// here; a landed trip was already re-stamped at fetch and is unaffected.
	// upgrade_queued is read before the 053 trigger disarms it (AFTER UPDATE).
	// Completing an armed trip (something landed, or a lane answered and the
	// writer kept the file) resets the #1118 hold escalation; a trip that
	// landed nothing settles via SettleUpgradeTrip, which counts the miss.
	res, err := tx.ExecContext(ctx,
		`UPDATE work_queue
         SET status = 'done',
             completed_at = ?,
             last_error = '',
             refused_waits = 0,
             missync_recheck_generation = CASE WHEN upgrade_queued = 1 AND timing_outcome = 'mis_synced'
                 THEN ? ELSE missync_recheck_generation END,
             upgrade_miss_count = CASE WHEN upgrade_queued = 1 THEN 0 ELSE upgrade_miss_count END,
             source_gone_at = NULL
         WHERE id = ?
           AND status = 'processing'`,
		now,
		q.providersVersion,
		id,
	)
	if err != nil {
		return fmt.Errorf("queue: complete: %w", err)
	}
	if err := requireAffected(res, "queue: complete"); err != nil {
		return err
	}

	if err := writeBackScanResultsDone(ctx, tx, id); err != nil {
		return fmt.Errorf("queue: complete scan_results writeback: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("queue: commit complete tx: %w", err)
	}
	return nil
}

// SettleOutcome explains what a guarded settle actually did. It is an enum rather
// than a bool because "the UPDATE matched no rows" is ambiguous, and the ambiguity
// is dangerous: the caller has already written a marker to disk, and whether that
// marker must be removed or preserved depends on WHY the row was not settled.
type SettleOutcome int

const (
	// SettleFailed means the operation errored; the outcome is unknown.
	SettleFailed SettleOutcome = iota
	// Settled means this call wrote the verdict and completed the row.
	Settled
	// SettleClaimed means a serve-mode worker owns the row now (it is no longer
	// deferred and carries no instrumental verdict). Nothing was written, so the
	// caller's marker is orphaned and must be removed.
	SettleClaimed
	// SettleAlreadyInstrumental means a PEER BACKFILL settled the row first with the
	// same verdict. The marker on disk is correct and MUST NOT be removed --
	// deleting it would destroy a valid result the peer just established.
	SettleAlreadyInstrumental
	// SettleRowGone means the row no longer exists (e.g. pruned mid-run). Nothing
	// was written and no marker is warranted.
	SettleRowGone
	// SettleNoBlock means a blocked settle found no block left for the row's
	// identity (an unblock committed first). Nothing was written; the caller
	// still holds the row and should release it to retry the fetch.
	SettleNoBlock
)

// RowOwnership says which status a settle is allowed to act on, and is the ONLY
// thing that differs between the two callers of the settle transaction.
//
// It is a named type rather than a raw status string so a caller cannot pass an
// arbitrary status, and rather than a bool so neither call site reads as an
// unexplained `true`. The zero value is deliberately OwnedByBackfill, the safer
// of the two: it settles only a row nothing else holds, so a caller that forgets
// to set it under-settles (a visible no-op the SettleOutcome reports) instead of
// writing over a row a worker owns.
type RowOwnership int

const (
	// OwnedByBackfill settles a row the caller does NOT own, guarding on
	// 'deferred'. The backfill leaves rows deferred while the (slow) detector
	// runs, and Dequeue selects status IN ('pending','failed','deferred') -- so a
	// serve-mode worker can and will claim one mid-classification, and the guard
	// is what stops this write from landing on a row that is no longer ours.
	OwnedByBackfill RowOwnership = iota
	// OwnedByWorker settles a row the caller already holds in 'processing'.
	// Dequeue moved it out of the racing statuses, so nothing else can claim it;
	// the guard proves the caller still owns it rather than protecting against a
	// peer.
	OwnedByWorker
)

// status returns the work_queue status this ownership is allowed to settle.
func (o RowOwnership) status() string {
	if o == OwnedByWorker {
		return StatusProcessing
	}
	return StatusDeferred
}

// SettleInstrumental records an instrumental verdict and completes the row in ONE
// transaction: telemetry, instrumental_result=1, outcome_type='instrumental',
// provider_lane, status='done', and the scan_results writeback all commit
// together or not at all.
//
// THIS IS THE SINGLE SETTLE PATH for both producers of a detector-sourced
// instrumental -- the serve-mode worker and the offline backfills
// (instrumentalbackfill, instrumentalrecalib). It previously existed twice: the
// worker ran its own stamp-lane / stamp-result / stamp-outcome / Complete
// sequence of four separate non-atomic writes, while the backfills used this
// transaction. The two drifted, and the drift was the bug -- see the lane note
// below. Collapsing them means a detector settle cannot be half-written by
// either producer, and a change to what "settled" means has exactly one place to
// be made.
//
// OWNERSHIP IS THE ONLY REAL DIFFERENCE between the callers, so it is the only
// parameter: the worker holds its row in 'processing' for the whole write, the
// backfill leaves it 'deferred'. Guarding on the wrong one silently matches zero
// rows, which is why it is a typed parameter rather than a status string.
//
// provider_lane IS STAMPED HERE, in the same statement, not by a follow-up call.
// Every row the backfills settled once landed with provider_lane NULL and
// rendered as a blank lane in the reports UI, because this transaction stamped
// the outcome type but no lane and the backfills have no other completion path.
// The worker did stamp a lane, but ADVISORILY -- a failed SetProviderLane logged
// at Warn and let the row complete unattributed anyway, so it could produce the
// same blank cell whenever that write happened to fail. Attribution belongs
// inside the settle rather than beside it: one place, and it either commits with
// the verdict or not at all. Both producers are detector-driven, so the lane is
// not caller-dependent and is not a parameter.
//
// The outcome is stateful, not a bool, because zero affected rows only proves the
// row did not match the expected status -- it does NOT prove a worker claimed it.
// A PEER BACKFILL may have settled it first, and the two demand opposite actions:
// a worker claim means this run's marker is orphaned and must be removed, while a
// peer settle means the marker on disk is CORRECT and deleting it would destroy a
// valid result. So on a no-op the row is re-read inside the same transaction and
// classified.
// It retries on SQLITE_BUSY for the reason Complete does, and this became load-
// bearing when the worker's completion moved into this method: a WAL write-write
// conflict is not covered by busy_timeout, and a dropped completion has a larger
// blast radius than a dropped poll -- the finished item stays 'processing' and is
// re-processed. The whole transaction rolls back before commit, so a retry re-runs
// cleanly, and a guarded no-op returns its SettleOutcome immediately rather than
// retrying (it is not a busy error). Without this the unification would silently
// un-do #625 for every detector settle.
func (q *DBQueue) SettleInstrumental(ctx context.Context, id int64, tel InstrumentalTelemetry, owner RowOwnership) (SettleOutcome, error) {
	var outcome SettleOutcome
	err := db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		var err error
		outcome, err = q.settleInstrumentalOnce(ctx, id, tel, owner)
		return err
	})
	return outcome, err
}

func (q *DBQueue) settleInstrumentalOnce(ctx context.Context, id int64, tel InstrumentalTelemetry, owner RowOwnership) (outcome SettleOutcome, retErr error) {
	now := formatTime(q.now())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return SettleFailed, fmt.Errorf("queue: begin settle instrumental tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE work_queue
         SET instrumental_result = 1,
             music_sum = ?,
             vocal_peak = ?,
             speech_mean = ?,
             vocal_class = ?,
             detector_version = ?,
             gate_complete = ?,
             outcome_type = 'instrumental',
             provider_lane = ?,
             upstream = NULL,
             status = 'done',
             completed_at = ?,
             last_error = '',
             refused_waits = 0
         WHERE id = ?
           AND status = ?
           AND (status = 'processing' OR COALESCE(word_timing_state, '') <> 'queued')`,
		tel.MusicSum, tel.VocalPeak, tel.SpeechMean, tel.VocalClass, tel.DetectorVersion, tel.GateComplete,
		detectorbackfill.LaneName,
		now, id, owner.status(),
	)
	if err != nil {
		return SettleFailed, fmt.Errorf("queue: settle instrumental: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return SettleFailed, fmt.Errorf("queue: settle instrumental rows affected: %w", err)
	}
	if n == 0 {
		return q.classifyNoSettle(ctx, tx, id)
	}

	if err := writeBackScanResultsDone(ctx, tx, id); err != nil {
		return SettleFailed, fmt.Errorf("queue: settle instrumental scan_results writeback: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return SettleFailed, fmt.Errorf("queue: commit settle instrumental tx: %w", err)
	}
	return Settled, nil
}

// SettleGuardRejected records that the language/script guard refused a fetched
// lyric and completes the row in ONE transaction: outcome_type='rejected',
// status='done', and the scan_results writeback all commit together, or none do.
//
// ATOMICITY IS THE POINT, not tidiness (#655). The first cut of this fix stamped
// the outcome with a separate best-effort SetOutcomeType call and completed the
// row regardless of whether that stamp succeeded -- which reproduced the very
// defect being fixed: a failed stamp plus a successful Complete leaves the row
// `done` with a NULL outcome_type, indistinguishable from a legacy row. Both
// reviewers caught it independently on PR #770. A label that can be dropped
// silently is not a fix for a missing label.
//
// It mirrors SettleInstrumental deliberately -- same transaction shape, same
// guarded UPDATE, same SettleOutcome vocabulary -- because "record a terminal
// verdict and complete the row" is one operation with two verdicts, and having
// the two paths diverge is how one of them drifts.
//
// The guard is 'processing': only a worker holding the row reaches a guard
// rejection, so unlike SettleInstrumental there is no backfill caller and no
// RowOwnership parameter to get wrong.
func (q *DBQueue) SettleGuardRejected(ctx context.Context, id int64, reason string) (SettleOutcome, error) {
	var outcome SettleOutcome
	err := db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		var err error
		outcome, err = q.settleGuardRejectedOnce(ctx, id, reason)
		return err
	})
	return outcome, err
}

func (q *DBQueue) settleGuardRejectedOnce(ctx context.Context, id int64, reason string) (outcome SettleOutcome, retErr error) {
	now := formatTime(q.now())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return SettleFailed, fmt.Errorf("queue: begin settle guard-rejected tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// last_error is cleared deliberately: a guard rejection is a POLICY outcome,
	// not an error. Leaving a stale error from an earlier attempt would make the
	// row read as failed in the failure-analysis report.
	//
	// outcome_detail carries the reason IN THE SAME STATEMENT as the label (#773),
	// for the same reason the label rides with the completion: a detail written
	// separately and best-effort could be dropped while the row still settled,
	// which is the #655 defect one level down -- a row that says it was rejected
	// but not why. One UPDATE means the row can never hold one without the other.
	//
	// An empty reason stores NULL rather than '': "no reason recorded" gets ONE
	// representation, so a reader cannot render a blank string as if it were a
	// real verdict. Pre-#773 rows are NULL for the same reason and read the same
	// way.
	var detail any
	if reason != "" {
		detail = reason
	}
	res, err := tx.ExecContext(ctx,
		`UPDATE work_queue
         SET outcome_type = 'rejected',
             outcome_detail = ?,
             status = 'done',
             completed_at = ?,
             last_error = '',
             refused_waits = 0
         WHERE id = ?
           AND status = ?`,
		detail, now, id, StatusProcessing,
	)
	if err != nil {
		return SettleFailed, fmt.Errorf("queue: settle guard-rejected: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return SettleFailed, fmt.Errorf("queue: settle guard-rejected rows affected: %w", err)
	}
	if n == 0 {
		return q.classifyNoSettle(ctx, tx, id)
	}

	if err := writeBackScanResultsDone(ctx, tx, id); err != nil {
		return SettleFailed, fmt.Errorf("queue: settle guard-rejected scan_results writeback: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return SettleFailed, fmt.Errorf("queue: commit settle guard-rejected tx: %w", err)
	}
	return Settled, nil
}

// classifyNoSettle explains why the guarded settle UPDATE matched nothing. It
// reads inside the caller's transaction, so the answer is consistent with the
// UPDATE that just ran rather than a later, separately-racing read.
func (q *DBQueue) classifyNoSettle(ctx context.Context, tx *sql.Tx, id int64) (SettleOutcome, error) {
	var status string
	var result *int
	err := tx.QueryRowContext(ctx,
		`SELECT status, instrumental_result FROM work_queue WHERE id = ?`, id,
	).Scan(&status, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return SettleRowGone, nil
	}
	if err != nil {
		return SettleFailed, fmt.Errorf("queue: classify no-settle for %d: %w", id, err)
	}
	// A peer backfill got there first: the row already carries the same verdict this
	// run was about to write, and the marker on disk is ITS marker and is correct.
	if status == "done" && result != nil && *result == 1 {
		return SettleAlreadyInstrumental, nil
	}
	return SettleClaimed, nil
}

// StampUnclassifiedMiss records a NOT-instrumental verdict on a DEFERRED row,
// leaving it deferred: a provider may still find lyrics for it. Guarded on
// 'deferred' for the same reason as SettleInstrumental -- it must not stamp a row
// a worker has since claimed and is writing its own verdict onto.
//
// Reports stamped=false when the row is no longer deferred.
func (q *DBQueue) StampUnclassifiedMiss(ctx context.Context, id int64, tel InstrumentalTelemetry) (bool, error) {
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET instrumental_result = 0,
             music_sum = ?,
             vocal_peak = ?,
             speech_mean = ?,
             vocal_class = ?,
             detector_version = ?,
             gate_complete = ?
         WHERE id = ?
           AND status = 'deferred'`+notWordRecheckQueued,
		tel.MusicSum, tel.VocalPeak, tel.SpeechMean, tel.VocalClass, tel.DetectorVersion, tel.GateComplete, id,
	)
	if err != nil {
		return false, fmt.Errorf("queue: stamp unclassified miss: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: stamp unclassified miss rows affected: %w", err)
	}
	return n > 0, nil
}

// instrumentalTelemetryGuard is the row predicate shared by
// StampInstrumentalTelemetry and NeedsInstrumentalTelemetry. It is one constant
// rather than two hand-copied strings because the dry-run contract depends on
// the write and its preview selecting the same rows: previewing one set and
// applying another is the failure that contract exists to prevent, and sharing
// the predicate makes that divergence unrepresentable instead of merely tested
// for.
//
// Every term is load-bearing; see StampInstrumentalTelemetry for why.
const instrumentalTelemetryGuard = `instrumental_result = 1 AND status = 'done' AND music_sum IS NULL`

// StampInstrumentalTelemetry records the evidence behind an instrumental verdict
// the row already carries, without changing the verdict itself (#557).
//
// It exists for rows decided before migration 025 added the telemetry columns:
// the verdict was persisted and the scores behind it were not, so every
// re-decision path skips them by construction (all of them are arithmetic over
// stored scores). `scan reconcile` re-runs live detection against exactly these
// rows but its confirm branch only counted them, so a confirmed row kept its
// NULL columns and the blind-spot population never drained. This is the write
// that lets it reach zero.
//
// The guard mirrors ListInstrumental's selector exactly -- `instrumental_result
// = 1 AND status = 'done'` -- and the status term is the load-bearing half. The
// worker stamps instrumental_result = 1 just BEFORE Complete, so a row can carry
// the verdict while still 'processing'. Detection takes seconds to minutes, and
// in that window a worker can re-claim the row and begin writing its own live
// telemetry; a verdict-only guard would match and clobber those fresh scores
// with this run's stale ones. Re-confirming the AUDIO says nothing about who
// owns the ROW, so the verdict alone is not sufficient to write.
//
// `music_sum IS NULL` confines the write to the population this exists for.
// These rows are defined by having no evidence, so a row that already has scores
// is not this issue's business and its telemetry is left alone -- without it, an
// --all run would re-stamp every confirmed row on every pass.
//
// Any of those failing reports stamped=false and writes nothing, which is benign.
//
// NeedsInstrumentalTelemetry is the read-only form of the same predicate, so a
// dry run can preview exactly this write without performing it.
func (q *DBQueue) StampInstrumentalTelemetry(ctx context.Context, id int64, tel InstrumentalTelemetry) (bool, error) {
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET music_sum = ?,
             vocal_peak = ?,
             speech_mean = ?,
             vocal_class = ?,
             detector_version = ?,
             gate_complete = ?
         WHERE id = ? AND `+instrumentalTelemetryGuard,
		tel.MusicSum, tel.VocalPeak, tel.SpeechMean, tel.VocalClass, tel.DetectorVersion, tel.GateComplete, id,
	)
	if err != nil {
		return false, fmt.Errorf("queue: stamp instrumental telemetry: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: stamp instrumental telemetry rows affected: %w", err)
	}
	return n > 0, nil
}

// NeedsInstrumentalTelemetry reports whether a row is one StampInstrumentalTelemetry
// would write to, using the same predicate. It exists so a dry run previews exactly
// the set an apply mutates: reconcile's contract is that --yes changes only whether
// the write happens, never which rows are reported, and a counter that disagreed
// between the two modes would quietly break that.
//
// Read-only. A missing row reports false.
func (q *DBQueue) NeedsInstrumentalTelemetry(ctx context.Context, id int64) (bool, error) {
	var n int
	if err := q.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue WHERE id = ? AND `+instrumentalTelemetryGuard,
		id,
	).Scan(&n); err != nil {
		return false, fmt.Errorf("queue: needs instrumental telemetry for id %d: %w", id, err)
	}
	return n > 0, nil
}

// releaseCauseClearedError is the last_error value Release writes when it
// restores a row to 'pending' and the row was carrying a cause. It exists so
// clearing the cause on that branch (see Release's comment for why the branch
// clears at all) is self-describing instead of destructive: before this
// sentinel, a non-empty last_error was overwritten with ” and nothing marked
// that a reason had ever been recorded, so the row read as "deferred/failed
// for no reason" permanently and the same defect happened once already (#624).
// Reused by migration 047 (the one-time backfill of the historical cohort this
// defect stranded) and by tests, so the three cannot diverge.
const releaseCauseClearedError = "cause cleared by release"

// Release returns a processing item to the pool it was claimed from, without
// recording a failure. Used when the worker dequeued the item but cannot
// process it for a reason that should not count against the row's retry budget
// (e.g. the global rate-limit circuit breaker tripped). Attempts and
// next_attempt_at are left untouched so the row is immediately eligible for the
// next dequeue.
//
// The restored status is prev_status, which Dequeue stamps with the row's
// pre-claim status. A throttle release is therefore a true no-op round-trip: a
// deferred row goes back to 'deferred', a failed row back to 'failed'. Forcing
// every release to 'pending' (the pre-#569 behavior) stranded deferred rows in
// status='pending' with the PriorityMiss deprioritization still applied, where
// they sorted with the deferred backlog instead of as fresh work and were
// invisible to RecheckDeferred and `queue deferred`, both being scoped
// WHERE status = 'deferred'.
//
// last_error is touched only when the row returns to 'pending': a genuinely
// empty cause stays empty, but a row that WAS carrying a cause has it
// overwritten with the releaseCauseClearedError sentinel rather than ”. #624
// found that the plain clear this branch used to do destroyed the only record
// that a deferral cause had ever existed -- there is no live path today that
// reaches this branch with a non-empty last_error (a fresh 'pending' row has
// none to lose), but nothing prevents a future one, and the sentinel makes the
// row self-describing either way rather than relying on that being permanent.
// A row restored to 'failed' or 'deferred' keeps its real reason unchanged: a
// throttle is not the song's fault, but the row stays in the failures view,
// and wiping the reason there would strand it as a no-reason-recorded bucket
// in CountFailuresByReason with its cause destroyed.
//
// Dequeue is the sole writer of status='processing' and always re-stamps
// prev_status as it claims, so a stale prev_status from an earlier claim can
// never be consumed. Any future path that sets 'processing' directly must
// stamp prev_status too.
//
// An empty prev_status (a row claimed before migration 030 added the column)
// falls back to 'pending', preserving the historical behavior.
func (q *DBQueue) Release(ctx context.Context, id int64) error {
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET status = CASE
                 WHEN prev_status = '' THEN 'pending'
                 ELSE prev_status
             END,
             last_error = CASE
                 WHEN prev_status IN ('', 'pending') AND last_error <> '' THEN ?
                 WHEN prev_status IN ('', 'pending') THEN ''
                 ELSE last_error
             END
         WHERE id = ?
           AND status = 'processing'`,
		releaseCauseClearedError,
		id,
	)
	if err != nil {
		return fmt.Errorf("queue: release: %w", err)
	}
	return requireAffected(res, "queue: release")
}

// ReleaseUntil is Release plus a wait: the processing row returns to its prior
// status (an empty prev_status falls back to 'pending'), with next_attempt_at
// set retryAfter from now, so it leaves the ready set until then instead of
// being re-claimed at once. Unlike Release it leaves last_error alone: parking
// clears no cause, the row was never attempted. No attempt, miss or refused-wait is charged and priority is untouched
// (#1430: a row whose library root is unmounted is not the row's failure, and
// no existing parking method is free of a charge). A row not in 'processing'
// is an error, as with Release.
func (q *DBQueue) ReleaseUntil(ctx context.Context, id int64, retryAfter time.Duration) error {
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET status = CASE
                 WHEN prev_status = '' THEN 'pending'
                 ELSE prev_status
             END,
             next_attempt_at = ?
         WHERE id = ?
           AND status = 'processing'`,
		formatTime(q.now().Add(retryAfter)),
		id,
	)
	if err != nil {
		return fmt.Errorf("queue: release until: %w", err)
	}
	return requireAffected(res, "queue: release until")
}

// Cleanup removes retryable queued work for the same normalized artist/title,
// in the edition the incoming track resolves to (#1561), so a delete of one
// copy never removes the queued work of its twin on the other edition.
// Processing and completed rows are preserved to avoid racing active workers or
// losing history for work that has already finished.
func (q *DBQueue) Cleanup(ctx context.Context, inputs models.Inputs) (int64, error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("queue: cleanup begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	artistKey, titleKey := IdentityKeys(inputs.Track)
	edition, err := q.resolveEditionTx(ctx, tx, artistKey, titleKey, inputs.Track, inputs.SourcePath)
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM work_queue
         WHERE artist_key = ?
           AND title_key = ?
           AND edition = ?
           AND status IN ('pending', 'failed', 'deferred')`+notWordRecheckQueued,
		artistKey, titleKey, edition,
	)
	if err != nil {
		return 0, fmt.Errorf("queue: cleanup: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("queue: cleanup scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("queue: cleanup rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("queue: cleanup close: %w", err)
	}

	var n int64
	for _, id := range ids {
		// Reset the results this row alone kept alive before deleting it, or a
		// scan (which offers only pending results) never revisits them (#1038).
		if err := resetScanResultsPending(ctx, tx, id); err != nil {
			return 0, fmt.Errorf("queue: cleanup scan_results reset: %w", err)
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM work_queue
             WHERE id = ?
               AND status IN ('pending', 'failed', 'deferred')`+notWordRecheckQueued, id)
		if err != nil {
			return 0, fmt.Errorf("queue: cleanup: %w", err)
		}
		c, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("queue: cleanup rows affected: %w", err)
		}
		n += c
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("queue: cleanup commit: %w", err)
	}
	return n, nil
}

// Fail records a failed attempt and schedules the item after geometric backoff.
func (q *DBQueue) Fail(ctx context.Context, id int64, cause error) (WorkItem, error) {
	// Retry on SQLITE_BUSY: a dropped Fail leaves the row wedged in 'processing'
	// (and the linked scan_results with it), a larger blast radius than a dropped
	// poll. The transaction rolls back on a BUSY before commit, so a retry re-runs
	// from a clean read of attempts; sql.ErrNoRows (row not 'processing') is not a
	// SQLITE_BUSY error and returns immediately. The next_attempt_at recompute on a
	// retry differs only by the few ms of retry latency, which is immaterial to the
	// backoff schedule. (#625)
	var item WorkItem
	err := db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		var ferr error
		item, ferr = q.failOnce(ctx, id, cause)
		return ferr
	})
	return item, err
}

func (q *DBQueue) failOnce(ctx context.Context, id int64, cause error) (WorkItem, error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: begin fail tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	item, err := q.failTx(ctx, tx, id, cause)
	if err != nil {
		return WorkItem{}, err
	}
	if err := tx.Commit(); err != nil {
		return WorkItem{}, fmt.Errorf("queue: commit fail tx: %w", err)
	}
	return item, nil
}

// failTx is Fail's body inside the caller's transaction.
func (q *DBQueue) failTx(ctx context.Context, tx *sql.Tx, id int64, cause error) (WorkItem, error) {
	var attempts int
	if err := tx.QueryRowContext(ctx,
		`SELECT attempts FROM work_queue WHERE id = ? AND status = 'processing'`,
		id,
	).Scan(&attempts); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return WorkItem{}, sql.ErrNoRows
		}
		return WorkItem{}, fmt.Errorf("queue: load attempts: %w", err)
	}

	nextAttempts := attempts + 1
	nextAttemptAt := formatTime(q.now().Add(backoff.Geometric(nextAttempts, q.baseBackoff, q.maxBackoff)))
	lastError := ""
	if cause != nil {
		lastError = cause.Error()
	}
	// The tier is set in the same statement as the status (#1810). A failed
	// upgrade trip stays with the upgrade trips and a parked word recheck keeps
	// its own priority: both rows already have a lyric. A webhook that arrived
	// while the row was being processed is a request this attempt did not answer,
	// so its priority stays for the next one, and only that one. Migration 076
	// applies the tier rule to the rows that were already failed.
	row := tx.QueryRowContext(ctx,
		`UPDATE work_queue
         SET status = 'failed',
             priority = CASE
                 WHEN COALESCE(word_timing_state, '') = 'queued' THEN priority
                 WHEN webhook_mid_claim = 1 THEN priority
                 WHEN upgrade_queued = 1 THEN ?
                 WHEN ? <= ? THEN ?
                 ELSE ?
             END,
             attempts = ?,
             next_attempt_at = ?,
             failure_class = ?,
             last_error = ?
         WHERE id = ?
           AND status = 'processing'
         RETURNING `+workQueueColumns,
		PriorityUpgrade, nextAttempts, RetryTierLimit, PriorityRetry, PriorityUpgrade,
		nextAttempts,
		nextAttemptAt,
		storedClass(lastError, FailureClassOf(cause)),
		lastError,
		id,
	)
	item, err := scanWorkItem(row)
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: fail: %w", err)
	}

	// Write the failure back to the linked scan_results rows, mirroring Complete's
	// and RetireMiss's writeback, so a failed item does not strand the scan ledger
	// in 'processing' (#454). Scoped to 'processing' so a retryable failure only
	// clears the wedge and never downgrades a row already marked 'done'.
	if _, err := tx.ExecContext(ctx,
		`UPDATE scan_results
         SET status = 'failed'
         WHERE id IN (SELECT scan_result_id FROM work_queue_scan_results WHERE work_queue_id = ?)
           AND status = 'processing'`,
		id,
	); err != nil {
		return WorkItem{}, fmt.Errorf("queue: fail scan_results writeback: %w", err)
	}
	return item, nil
}

// Defer reschedules a processing item after a fixed retryAfter delay without
// counting the attempt against the retry budget. Unlike Fail, attempts is left
// unchanged so the delay does not ramp into geometric backoff: every Defer of
// the same row waits the same fixed window. miss_count is incremented so the
// number of benign misses on a row is observable and available to future
// escalation logic. The row is moved to the distinct 'deferred' state (not
// 'pending' or 'failed'): 'deferred' is its own queryable status, so benign
// misses do not pollute the failures view, and Enqueue preserves next_attempt_at
// for 'deferred' rows just as it does for 'failed' ones, so the cooldown survives
// a later library scan rather than being un-deferred on every scan. The reset is
// asymmetric, matching Enqueue's refreshFailedBackoff logic: a scan-priority
// Enqueue preserves the deferred next_attempt_at (the cooldown survives bulk
// scans), but a webhook-priority Enqueue (priority >= PriorityWebhook) resets
// next_attempt_at to now, so an explicit webhook can force an immediate re-check
// despite the cooldown. Used by the worker for benign misses (no matching track,
// or a match with no usable lyrics).
func (q *DBQueue) Defer(ctx context.Context, id int64, retryAfter time.Duration, cause error) (WorkItem, error) {
	nextAttemptAt := formatTime(q.now().Add(retryAfter))
	lastError := ""
	if cause != nil {
		lastError = cause.Error()
	}
	row := q.db.QueryRowContext(ctx,
		// priority is set to PriorityMiss (-100) so that re-attempts from the
		// escalating miss cadence sink below all fresh work in the dequeue
		// ORDER BY priority DESC sort. The literal -100 is used here rather than
		// a Go constant because the SQL driver does not accept named Go values.
		`UPDATE work_queue
         SET status = 'deferred',
             miss_count = miss_count + 1,
             priority = -100,
             next_attempt_at = ?,
             failure_class = ?,
             last_error = ?
         WHERE id = ?
           AND status = 'processing'
         RETURNING `+workQueueColumns,
		nextAttemptAt,
		storedClass(lastError, FailureClassOf(cause)),
		lastError,
		id,
	)
	item, err := scanWorkItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkItem{}, sql.ErrNoRows
	}
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: defer: %w", err)
	}
	return item, nil
}

// DeferRefused parks a processing row for a bounded wait after its only result
// was refused by the accept-time timing guard while another lane could not yet
// be consulted (#950). It returns deferred=true when the row was parked, and
// deferred=false with a nil error when the row has already used maxWaits waits,
// in which case NOTHING is changed and the caller settles the row as it would
// have without a wait. A row that is not 'processing' (or no longer exists)
// returns sql.ErrNoRows, matching Defer and RetireMiss.
//
// WHY A SEPARATE COUNTER (refused_waits, migration 050). attempts is
// incremented by transport failures and never reset by a benign outcome, and
// miss_count drives miss retirement, so neither can bound this wait without
// spending a budget that means something else. attempts, miss_count and
// priority are therefore left unchanged: a refusal is neither a failure nor a
// miss, and it should not sink the row below fresh work.
//
// The wait is PER ROW: the row moves to 'deferred' with next_attempt_at in the
// future, which removes it from the ready set Dequeue draws from. That is what
// prevents head-of-line starvation -- the worker moves on to other rows while
// this one waits, rather than blocking on a lane that is not ready.
//
// Like Defer, it leaves linked scan_results untouched: a deferred work_queue row
// is non-terminal and remains the active driver for the track (see
// RecheckDeferred), and prev_status is left for Dequeue to re-stamp on the next
// claim. The cap check and the update share one transaction so two racing
// callers cannot both take the last wait.
func (q *DBQueue) DeferRefused(ctx context.Context, id int64, retryAfter time.Duration, maxWaits int, cause string) (bool, error) {
	var deferred bool
	err := db.RetryOnBusy(ctx, dequeueMaxAttempts, func() error {
		var err error
		deferred, err = q.deferRefusedOnce(ctx, id, retryAfter, maxWaits, cause)
		return err
	})
	return deferred, err
}

func (q *DBQueue) deferRefusedOnce(ctx context.Context, id int64, retryAfter time.Duration, maxWaits int, cause string) (bool, error) {
	nextAttemptAt := formatTime(q.now().Add(retryAfter))
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("queue: begin defer refused tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var waits int
	err = tx.QueryRowContext(ctx,
		`SELECT refused_waits FROM work_queue WHERE id = ? AND status = 'processing'`, id,
	).Scan(&waits)
	if errors.Is(err, sql.ErrNoRows) {
		return false, sql.ErrNoRows
	}
	if err != nil {
		return false, fmt.Errorf("queue: defer refused read: %w", err)
	}
	if waits >= maxWaits {
		return false, nil
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE work_queue
         SET status = 'deferred',
             refused_waits = refused_waits + 1,
             next_attempt_at = ?,
             failure_class = ?, -- parked on a lane that did not answer (#1285)
             last_error = ?
         WHERE id = ?
           AND status = 'processing'`,
		nextAttemptAt, storedClass(cause, FailureThrottle), cause, id,
	)
	if err != nil {
		return false, fmt.Errorf("queue: defer refused: %w", err)
	}
	if err := requireAffected(res, "queue: defer refused"); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("queue: commit defer refused tx: %w", err)
	}
	return true, nil
}

// missLimitReachedError is the last_error value RetireMiss writes when a benign
// miss is retired after exhausting max_miss_attempts. Defined once so the SQL
// bind, the tests, and any log/inspection of the sentinel cannot drift.
const missLimitReachedError = "miss limit reached"

// UnresolvableGoneError is the last_error value that marks a row retired to
// 'done' because its source file is gone. Prune writes it for a row that carries
// no ISRC or MBID; a row the worker settles as source-gone (#1597) carries it
// too, whatever identity it has (#1720: failed rows as well as upgrade trips). The text is therefore a MATCH KEY, stored and
// compared by equality in several places, not a description of any one row: do
// not reword it without a data migration. A worker-retired row keeps a non-NULL
// source_gone_at (the first sighting) only if a lyric had landed; a
// prune-retired one, and a worker-retired one that never fetched, have NULL,
// which is how the resurrect statements tell them apart (outcome_type cannot: a reset
// row prune retires may still carry a stale one). Prune's retirement, a reopen
// and a completed fetch all clear the mark, so that holds by construction.
// Owned here (prune aliases it) so queue can recognize a retired row.
const UnresolvableGoneError = "source file is gone and the row carries no ISRC or MBID, so it can never be relinked; retired as unactionable"

// RetireMiss permanently closes a processing row that has exceeded the
// configured miss-attempt cap. It runs a transaction that mirrors Complete's
// scan_results writeback: work_queue is set to status='unavailable' (#477;
// previously 'done') with sentinel last_error "miss limit reached", and every
// linked scan_results row is set to status='done' so the scan layer does not
// strand the track in 'processing' forever -- scan_results carries no
// equivalent 'unavailable' state, since from the scan layer's perspective the
// track has simply been fully examined and needs no further scanning.
//
// Retirement is terminal under current providers but revivable: RecheckRetired
// (below) moves a row back to 'deferred' when the provider set changes (a
// providers_version bump) or on an explicit `queue recheck --retired` request.
//
// The guard AND status = 'processing' ensures only the worker that currently
// holds the row can retire it; sql.ErrNoRows is returned if the row moved on
// (a benign lost race).
func (q *DBQueue) RetireMiss(ctx context.Context, id int64) (WorkItem, error) {
	now := formatTime(q.now())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: begin retire miss tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx,
		`UPDATE work_queue
         SET status = 'unavailable',
             completed_at = ?,
             last_error = ?,
             failure_class = 'miss',
             refused_waits = 0
         WHERE id = ?
           AND status = 'processing'
         RETURNING `+workQueueColumns,
		now,
		missLimitReachedError,
		id,
	)
	item, err := scanWorkItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		return WorkItem{}, sql.ErrNoRows
	}
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: retire miss: %w", err)
	}

	if err := writeBackScanResultsDone(ctx, tx, id); err != nil {
		return WorkItem{}, fmt.Errorf("queue: retire miss scan_results writeback: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return WorkItem{}, fmt.Errorf("queue: commit retire miss tx: %w", err)
	}
	return item, nil
}

// recheckLibraryClause returns the SQL predicate fragment and extra args for
// scoping a recheck operation to a single library. When libraryID is nil the
// clause is empty (all libraries). The subquery joins through
// work_queue_scan_results -> scan_results so a work_queue row is considered
// "in" a library when it has at least one linked scan_result belonging to that
// library.
func recheckLibraryClause(libraryID *int64) (clause string, args []any) {
	if libraryID == nil {
		return "", nil
	}
	return " AND id IN (SELECT wqsr.work_queue_id FROM work_queue_scan_results wqsr" +
		" JOIN scan_results sr ON sr.id = wqsr.scan_result_id WHERE sr.library_id = ?)", []any{*libraryID}
}

// recheckDeferredWhere is the population RecheckDeferred and its count share.
const recheckDeferredWhere = ` WHERE status = 'deferred'` + notWordRecheckQueued

// RecheckDeferred resets next_attempt_at to now for all rows currently in the
// 'deferred' (benign-miss cooldown) state. The worker's deferred sweep will
// pick them up on the next tick. status, priority, miss_count, and
// providers_version are left unchanged.
//
// Unlike RecheckRetired, this deliberately does not touch the linked
// scan_results: a deferred work_queue row is non-terminal and remains the
// active driver for the track, so re-arming next_attempt_at is sufficient for
// the worker to re-process it (which then updates scan_results as usual). Only
// retired rows (status='unavailable') need their scan layer revived.
//
// When libraryID is non-nil only rows linked to that library are revived.
// Returns the number of rows affected.
//
// A word-recheck row (#982, word_timing_state='queued') is excluded, from the
// apply AND its dry-run count, like every other 'deferred' sweep: its
// next_attempt_at is DeferWordRecheck's back-off from a throttled lane, and
// resetting it would re-ask that lane at once. It is a settled synced row, not
// a benign miss, so "recheck deferred" has nothing to revive there.
func (q *DBQueue) RecheckDeferred(ctx context.Context, libraryID *int64) (int64, error) {
	now := formatTime(q.now())
	libClause, libArgs := recheckLibraryClause(libraryID)
	args := append([]any{now}, libArgs...)
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue SET next_attempt_at = ?`+recheckDeferredWhere+libClause, //nolint:gosec // G202: libClause is a hardcoded constant from recheckLibraryClause, never user input
		args...,
	)
	if err != nil {
		return 0, fmt.Errorf("queue: recheck deferred: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("queue: recheck deferred rows affected: %w", err)
	}
	return n, nil
}

// CountRecheckDeferred returns the number of 'deferred' rows that
// RecheckDeferred would actually CHANGE, without writing. Intended for dry-run
// output.
//
// THE PREDICATE MUST MATCH THE APPLY'S EFFECT, not merely its WHERE clause
// (#774). RecheckDeferred writes next_attempt_at and deliberately leaves status
// alone, so counting on status alone described a set that a successful revive
// could not shrink: re-running the dry run reported the identical number, which
// is misleading at exactly the moment an operator re-runs it to confirm the apply
// worked. Measured on a live instance: 18,651 revived, then 18,651 "would
// revive". Adding the next_attempt_at bound makes the count a genuine preview --
// it counts rows still waiting out a retry delay, which is what reviving them
// changes.
//
// Note this deliberately does NOT match RecheckDeferred's own WHERE clause, which
// stays broader: re-stamping an already-eligible row is harmless and idempotent,
// so the apply has no reason to exclude it, while the COUNT must report only rows
// whose state the apply would move. The two agree on the population that matters
// and differ only on rows for which the write is a no-op.
//
// The 'now' here is q.now(), the same clock the apply stamps with, so a frozen
// test clock keeps both sides consistent.
//
// The retired twin needs no equivalent: RecheckRetired's count and apply share
// status='unavailable' AND last_error=<sentinel>, and the apply MOVES status,
// so that count already shrinks on a successful revive.
func (q *DBQueue) CountRecheckDeferred(ctx context.Context, libraryID *int64) (int64, error) {
	libClause, libArgs := recheckLibraryClause(libraryID)
	args := append([]any{formatTime(q.now())}, libArgs...)
	var count int64
	if err := q.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue`+recheckDeferredWhere+` AND next_attempt_at > ?`+libClause, //nolint:gosec // G202: libClause is a hardcoded constant from recheckLibraryClause, never user input
		args...,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("queue: count recheck deferred: %w", err)
	}
	return count, nil
}

// RecheckRetired revives work_queue rows that were permanently retired after
// hitting the miss-attempt cap. A retired row is identified by
// status='unavailable' AND last_error = missLimitReachedError (the sentinel
// written by RetireMiss; #477 renamed the status from 'done' to 'unavailable'
// but the sentinel text and this predicate's SHAPE are unchanged). Revival
// reverses RetireMiss's terminal writeback:
//   - work_queue: status='deferred', priority=-100, next_attempt_at=now,
//     last_error=”, completed_at=NULL, refused_waits=0 (a revived row gets a
//     fresh #950 wait budget). miss_count and providers_version are left
//     unchanged.
//   - scan_results: rows linked via work_queue_scan_results whose status='done'
//     are reset to 'pending' so the scan layer does not strand the track.
//
// When libraryID is non-nil the scan_results writeback is additionally scoped to
// that library. A deduped work_queue row can link to scan_results in several
// libraries (the row is collapsed on artist_key/title_key), so reviving a row
// shared between libraries X and Y under `--library X` must not flip Y's
// scan_results back to 'pending'. Reviving the shared work_queue row itself is
// correct (re-fetching the deduped track once serves every linked library), and
// Y's scan_result stays 'done' until the row reprocesses, at which point the
// completion writeback re-confirms it.
//
// The scan_results guard is WHERE status='done': RetireMiss sets every linked
// scan_result to 'done' (scan_results has no 'unavailable' state).
//
// Both mutations run in one transaction. When libraryID is non-nil only rows
// linked to that library are revived.
//
// Enqueue dedup safety: after revival the work_queue row is status='deferred'.
// A subsequent scan-priority Enqueue for the same artist/title will hit the
// ON CONFLICT(artist_key, title_key, edition) path and preserve the 'deferred' status
// (the upsert keeps work_queue.status for deferred/done/unavailable/processing
// rows), so no duplicate work_queue row is created alongside the revived one.
func (q *DBQueue) RecheckRetired(ctx context.Context, libraryID *int64) (int64, error) {
	return q.recheckRetired(ctx, libraryID, nil)
}

// ErrRecheckRetiredCountChanged is returned by RecheckRetiredExpect when the
// scope's retired population no longer matches the count the caller expected.
// Nothing is revived.
var ErrRecheckRetiredCountChanged = errors.New("queue: retired count changed since it was previewed")

// RecheckRetiredExpect is RecheckRetired bound to a previewed count: it recounts
// the scope with the same predicate inside the write transaction and revives
// nothing, returning ErrRecheckRetiredCountChanged, when the count differs. The
// check and the write therefore see one snapshot, with no window for another
// row to retire in between.
func (q *DBQueue) RecheckRetiredExpect(ctx context.Context, libraryID *int64, expected int64) (int64, error) {
	return q.recheckRetired(ctx, libraryID, &expected)
}

func (q *DBQueue) recheckRetired(ctx context.Context, libraryID *int64, expected *int64) (int64, error) {
	now := formatTime(q.now())
	libClause, libArgs := recheckLibraryClause(libraryID)

	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("queue: begin recheck retired tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if expected != nil {
		var actual int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM work_queue WHERE `+recheckRetiredWhere+libClause, //nolint:gosec // reason: G202: recheckRetiredWhere is a package constant and libClause a hardcoded constant from recheckLibraryClause, never user input
			append([]any{missLimitReachedError}, libArgs...)...,
		).Scan(&actual); err != nil {
			return 0, fmt.Errorf("queue: recheck retired expected count: %w", err)
		}
		if actual != *expected {
			return 0, ErrRecheckRetiredCountChanged
		}
	}

	// Collect the IDs of retired rows we are about to revive so the
	// scan_results writeback can target exactly those rows.
	selectArgs := append([]any{missLimitReachedError}, libArgs...)
	idRows, err := tx.QueryContext(ctx,
		`SELECT id FROM work_queue WHERE `+recheckRetiredWhere+libClause, //nolint:gosec // reason: G202: recheckRetiredWhere is a package constant and libClause a hardcoded constant from recheckLibraryClause, never user input
		selectArgs...,
	)
	if err != nil {
		return 0, fmt.Errorf("queue: recheck retired select ids: %w", err)
	}
	var ids []int64
	for idRows.Next() {
		var id int64
		if err := idRows.Scan(&id); err != nil {
			_ = idRows.Close()
			return 0, fmt.Errorf("queue: recheck retired scan id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := idRows.Err(); err != nil {
		_ = idRows.Close()
		return 0, fmt.Errorf("queue: recheck retired id rows: %w", err)
	}
	_ = idRows.Close()

	if len(ids) == 0 {
		return 0, nil
	}

	// Revive the work_queue rows. The query string is built from hardcoded SQL
	// fragments only; libClause comes from recheckLibraryClause which returns a
	// fixed constant (never user input), so the concatenation is safe.
	const retireUpdateBase = `UPDATE work_queue
         SET status = 'deferred',
             priority = -100,
             next_attempt_at = ?,
             last_error = '',
             completed_at = NULL,
             refused_waits = 0,
             ` + ClearWordRecheckQueued + `
         WHERE ` + recheckRetiredWhere
	updateArgs := append([]any{now, missLimitReachedError}, libArgs...)
	res, err := tx.ExecContext(ctx,
		retireUpdateBase+libClause, //nolint:gosec // reason: G202: libClause is a fixed constant from recheckLibraryClause, not user input
		updateArgs...,
	)
	if err != nil {
		return 0, fmt.Errorf("queue: recheck retired update: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("queue: recheck retired rows affected: %w", err)
	}

	// Reset the linked scan_results rows from 'done' back to 'pending'.
	// Target only the rows linked to the work_queue IDs we just revived, via
	// the work_queue_scan_results junction. This mirrors RetireMiss's writeback.
	// When scoped to a library, restrict the writeback to that library's
	// scan_results so a shared (deduped) row does not strand-revive another
	// library's terminal scan state. The libClause-bound subquery is reused via
	// a fixed AND library_id = ? predicate (never user-built SQL).
	writebackQuery := `UPDATE scan_results
             SET status = 'pending'
             WHERE id IN (SELECT scan_result_id FROM work_queue_scan_results WHERE work_queue_id = ?)
               AND status = 'done'`
	if libraryID != nil {
		writebackQuery += ` AND library_id = ?`
	}
	for _, id := range ids {
		writebackArgs := []any{id}
		if libraryID != nil {
			writebackArgs = append(writebackArgs, *libraryID)
		}
		if _, err := tx.ExecContext(ctx, writebackQuery, writebackArgs...); err != nil {
			return 0, fmt.Errorf("queue: recheck retired scan_results writeback for row %d: %w", id, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("queue: commit recheck retired tx: %w", err)
	}
	return n, nil
}

// CountRecheckRetired returns the number of retired rows that RecheckRetired
// would revive, without writing. Intended for dry-run output.
func (q *DBQueue) CountRecheckRetired(ctx context.Context, libraryID *int64) (int64, error) {
	libClause, libArgs := recheckLibraryClause(libraryID)
	args := append([]any{missLimitReachedError}, libArgs...)
	var count int64
	if err := q.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue WHERE `+recheckRetiredWhere+libClause, //nolint:gosec // reason: G202: recheckRetiredWhere is a package constant and libClause a hardcoded constant from recheckLibraryClause, never user input
		args...,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("queue: count recheck retired: %w", err)
	}
	return count, nil
}

// ListFilter narrows the rows returned by List.
type ListFilter struct {
	// Status optionally restricts results to a single status value (e.g.
	// "pending", "processing", "failed", "done"). Empty means no filter.
	Status string
	// Limit caps the number of rows returned. Zero or negative means no cap.
	Limit int
}

// List returns work items ordered by priority desc, created_at asc, id asc,
// optionally filtered by status and capped by limit.
func (q *DBQueue) List(ctx context.Context, filter ListFilter) (items []WorkItem, retErr error) {
	const baseQuery = `SELECT ` + workQueueColumns + `
                       FROM work_queue`
	const orderClause = ` ORDER BY priority DESC, created_at ASC, id ASC`
	const limitClause = ` LIMIT ?`
	var args []any
	var query string
	switch {
	case filter.Status != "" && filter.Limit > 0:
		query = baseQuery + ` WHERE status = ?` + orderClause + limitClause
		args = append(args, filter.Status, filter.Limit)
	case filter.Status != "":
		query = baseQuery + ` WHERE status = ?` + orderClause
		args = append(args, filter.Status)
	case filter.Limit > 0:
		query = baseQuery + orderClause + limitClause
		args = append(args, filter.Limit)
	default:
		query = baseQuery + orderClause
	}

	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: list: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close list rows: %w", err)
		}
	}()

	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: list scan: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list rows: %w", err)
	}
	return items, nil
}

// Retry resets a failed work item back to pending so the worker picks it up on
// the next dequeue. attempts is reset to zero, last_error is cleared, and
// next_attempt_at is set to now. The row is raised to PriorityScan: an operator
// asked for it, so it does not wait in a background tier (#1810). A row a webhook
// has already raised to PriorityWebhook stays there. The lookahead
// buffer is cleared, as a webhook enqueue clears it, so the next Dequeue redraws
// by priority and the row is drawn with the scan work, behind webhook rows and
// ahead of error retries, upgrade trips and misses. Retry returns
// ErrNotRetryable when the row's current status is not "failed", which avoids
// racing the worker on processing rows or undoing a successful completion.
func (q *DBQueue) Retry(ctx context.Context, id int64) (WorkItem, error) {
	now := formatTime(q.now())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: begin retry tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx,
		`UPDATE work_queue
         SET status = 'pending',
             priority = max(priority, ?),
             attempts = 0,
             next_attempt_at = ?,
             last_error = '',
             source_gone_at = NULL,
             `+ClearWordRecheckQueued+`
         WHERE id = ?
           AND status = 'failed'
         RETURNING `+workQueueColumns,
		PriorityScan,
		now,
		id,
	)
	item, err := scanWorkItem(row)
	if errors.Is(err, sql.ErrNoRows) {
		// Either the row does not exist, or its status is not 'failed'. The
		// caller cannot tell those apart here; existence is checked separately
		// so the user gets a clear error message either way.
		var exists int
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM work_queue WHERE id = ?`, id,
		).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return WorkItem{}, sql.ErrNoRows
			}
			return WorkItem{}, fmt.Errorf("queue: retry existence check: %w", err)
		}
		return WorkItem{}, ErrNotRetryable
	}
	if err != nil {
		return WorkItem{}, fmt.Errorf("queue: retry: %w", err)
	}
	if _, err := tx.ExecContext(ctx, clearBatchBufferSQL); err != nil {
		return WorkItem{}, fmt.Errorf("queue: retry clear batch buffer: %w", err)
	}
	// Reset every linked scan_results row so `scan results` reflects the
	// retried state. Reset both 'processing' rows and the 'failed' rows that
	// Fail now writes back (#454); skip 'pending'/'done' so we never overwrite a
	// terminal outcome (both are non-retryable-here states).
	if _, err := tx.ExecContext(ctx,
		`UPDATE scan_results
         SET status = 'pending'
         WHERE id IN (SELECT scan_result_id FROM work_queue_scan_results WHERE work_queue_id = ?)
           AND status IN ('processing', 'failed')`,
		id,
	); err != nil {
		return WorkItem{}, fmt.Errorf("queue: retry scan_results reset: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return WorkItem{}, fmt.Errorf("queue: commit retry tx: %w", err)
	}
	return item, nil
}

// ClearDone removes every work_queue row whose status is "done" and returns
// the number of rows deleted.
func (q *DBQueue) ClearDone(ctx context.Context) (int64, error) {
	res, err := q.db.ExecContext(ctx,
		`DELETE FROM work_queue WHERE status = 'done' AND manual_instrumental_at IS NULL`,
	)
	if err != nil {
		return 0, fmt.Errorf("queue: clear done: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("queue: clear done rows affected: %w", err)
	}
	return n, nil
}

// CountDone returns the number of work_queue rows whose status is "done".
// It is useful for reporting what ClearDone would delete without actually
// deleting anything.
func (q *DBQueue) CountDone(ctx context.Context) (int64, error) {
	var n int64
	if err := q.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue WHERE status = 'done' AND manual_instrumental_at IS NULL`,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("queue: count done: %w", err)
	}
	return n, nil
}

// NoReasonRecorded is the failure-reason label used wherever an empty
// last_error is displayed as a category: CountFailuresByReason (below) and
// reports.FailureAnalysis, which imports this constant so the two cannot
// drift. It replaces the misleading literal "unknown" (#624): "unknown" reads
// as a diagnosis that was attempted and failed, but an empty last_error means
// no diagnosis was ever recorded -- there is no "unknown" reason in the
// system, only an empty column. A row whose cause was destroyed by a release
// is a DIFFERENT case and carries the releaseCauseClearedError sentinel
// instead, so it is never grouped under this label; the two read as distinct,
// honest buckets.
const NoReasonRecorded = "no reason recorded"

// CountFailuresByReason returns the count of work_queue rows with status
// 'failed' grouped by last_error. Rows whose last_error is empty are grouped
// under NoReasonRecorded. Deferred rows (benign misses) are excluded because
// they are not errors. Used by the GET /metrics endpoint.
func (q *DBQueue) CountFailuresByReason(ctx context.Context) (map[string]int64, error) {
	rows, err := q.db.QueryContext(ctx,
		// Grouped raw in SQL, then re-merged on the NORMALIZED key below. The
		// database collapses the row count to a couple of dozen groups first, so
		// this never pulls every failed row across just to normalize it; SQLite has
		// no regex, so the normalization cannot live in the query (#478). The
		// label is bound as a parameter (not inlined) so NoReasonRecorded stays
		// the single source of truth.
		`SELECT COALESCE(NULLIF(last_error, ''), ?) AS reason, COUNT(*)
         FROM work_queue
         WHERE status = 'failed'
         GROUP BY reason`,
		NoReasonRecorded,
	)
	if err != nil {
		return nil, fmt.Errorf("queue: count failures by reason: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is not actionable
	counts := make(map[string]int64)
	for rows.Next() {
		var reason string
		var n int64
		if err := rows.Scan(&reason, &n); err != nil {
			return nil, fmt.Errorf("queue: scan failure reason count: %w", err)
		}
		// += so several raw reasons that normalize to one key accumulate rather
		// than overwrite. That is the whole point: five write failures differing
		// only by item id and path are ONE failure category, and their counts must
		// add up.
		counts[normalizedReason(reason)] += n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: count failures by reason rows: %w", err)
	}
	return counts, nil
}

// normalizedReason collapses a raw last_error into a stable failure signature
// for the metrics label, preserving the NoReasonRecorded sentinel the SQL
// COALESCE produces for an empty error.
//
// This label is the reason the normalization is not merely cosmetic:
// internal/server/metrics.go emits it VERBATIM as
// mxlrcgo_queue_failures{reason="..."}, which an external Prometheus scrapes and
// retains off-host. A raw signature carries absolute library paths onto that
// surface -- private metadata, and the same exposure class as #431 and #731 by a
// third route. It also earned a distinct time series per failing file, so
// normalizing drops cardinality as well.
func normalizedReason(reason string) string {
	if reason == NoReasonRecorded {
		return reason
	}
	if n := failsig.Normalize(reason); n != "" {
		return n
	}
	// Normalization reduced the value to nothing, which means the raw text was
	// whitespace-only. NULLIF(last_error, '') does not catch that -- it only maps
	// the EMPTY string -- so returning `reason` here would mint a blank group
	// alongside NoReasonRecorded instead of joining it. Both mean "no cause
	// recorded".
	return NoReasonRecorded
}

// CountByTimingOutcome returns the count of work_queue rows grouped by
// timing_outcome, restricted to the closed internal/timing TimingOutcome
// vocabulary the column stores verbatim ('ok', 'mis_synced', 'categorical',
// 'unknown_duration', 'degenerate'). Rows with a NULL timing_outcome (never
// evaluated -- a legacy row, a non-synced settle, or a guard rejection) are
// excluded rather than folded into a bucket: an un-evaluated row is not a
// verdict of any kind, and counting it under any label would corrupt the ratio
// an operator reads off the /metrics gauge. Used by the GET /metrics endpoint
// (#629); mirrors CountFailuresByReason's shape exactly.
func (q *DBQueue) CountByTimingOutcome(ctx context.Context) (map[string]int64, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT timing_outcome, COUNT(*)
         FROM work_queue
         WHERE timing_outcome IS NOT NULL
         GROUP BY timing_outcome`,
	)
	if err != nil {
		return nil, fmt.Errorf("queue: count by timing outcome: %w", err)
	}
	defer rows.Close() //nolint:errcheck // reason: read-only query; close error is not actionable
	counts := make(map[string]int64)
	for rows.Next() {
		var outcome string
		var n int64
		if err := rows.Scan(&outcome, &n); err != nil {
			return nil, fmt.Errorf("queue: scan timing outcome count: %w", err)
		}
		counts[outcome] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: count by timing outcome rows: %w", err)
	}
	return counts, nil
}

// CountByStatus returns the number of work_queue rows grouped by status.
// Statuses with no rows are omitted from the map.
func (q *DBQueue) CountByStatus(ctx context.Context) (map[string]int64, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT status, COUNT(*) FROM work_queue GROUP BY status`,
	)
	if err != nil {
		return nil, fmt.Errorf("queue: count by status: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is not actionable
	counts := make(map[string]int64)
	for rows.Next() {
		var status string
		var n int64
		if err := rows.Scan(&status, &n); err != nil {
			return nil, fmt.Errorf("queue: scan status count: %w", err)
		}
		counts[status] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: count by status rows: %w", err)
	}
	return counts, nil
}

// RecordProviderHit atomically increments the hit counter for the named provider
// lane. If no row exists for lane yet it is created with hits=1, misses=0.
func (q *DBQueue) RecordProviderHit(ctx context.Context, lane string) error {
	if lane == "" {
		return nil
	}
	_, err := q.db.ExecContext(ctx,
		`INSERT INTO provider_outcomes(lane, hits, misses) VALUES(?, 1, 0)
         ON CONFLICT(lane) DO UPDATE SET hits = hits + 1`,
		lane,
	)
	if err != nil {
		return fmt.Errorf("queue: record provider hit for %q: %w", lane, err)
	}
	return nil
}

// RecordProviderMiss atomically increments the miss counter for the named
// provider lane. If no row exists for lane yet it is created with hits=0,
// misses=1.
func (q *DBQueue) RecordProviderMiss(ctx context.Context, lane string) error {
	if lane == "" {
		return nil
	}
	_, err := q.db.ExecContext(ctx,
		`INSERT INTO provider_outcomes(lane, hits, misses) VALUES(?, 0, 1)
         ON CONFLICT(lane) DO UPDATE SET misses = misses + 1`,
		lane,
	)
	if err != nil {
		return fmt.Errorf("queue: record provider miss for %q: %w", lane, err)
	}
	return nil
}

// RecordLaneAttempts persists the per-track, per-lane attempt outcomes for one
// work_queue row into lane_attempts (migration 022) for a true per-track
// hit-rate (issue #282). attempts holds one entry per ATTEMPTED lane: Hit true
// for the lane that served the track, false for every other attempted lane
// (including a lane that lost to a later winner). An empty attempts slice is a
// no-op. The whole batch is written in one transaction so a row's attempts are
// all-or-nothing. UNIQUE(queue_id, lane) makes re-fetches idempotent: an
// --upgrade re-run upserts the latest outcome (and refreshes attempted_at)
// rather than violating the constraint.
func (q *DBQueue) RecordLaneAttempts(ctx context.Context, queueID int64, attempts []models.LaneAttempt) error {
	if len(attempts) == 0 {
		return nil
	}
	at := formatTime(q.now())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("queue: record lane attempts begin for id %d: %w", queueID, err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, a := range attempts {
		if a.Lane == "" {
			continue
		}
		hit := 0
		if a.Hit {
			hit = 1
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO lane_attempts(queue_id, lane, hit, attempted_at) VALUES(?, ?, ?, ?)
             ON CONFLICT(queue_id, lane) DO UPDATE SET hit = excluded.hit, attempted_at = excluded.attempted_at`,
			queueID, a.Lane, hit, at,
		); err != nil {
			return fmt.Errorf("queue: record lane attempt for id %d lane %q: %w", queueID, a.Lane, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("queue: record lane attempts commit for id %d: %w", queueID, err)
	}
	return nil
}

// SetProviderLane stamps the winning provider lane name and its upstream
// licensor onto a work_queue row in ONE statement (#1297), so the two always
// describe the same result: a later lane stamp can never leave an earlier
// attempt's licensor behind. Call at completion time (before Complete) so the
// row permanently records which provider served it. An empty upstream is stored
// as NULL (a lane that is its own upstream, or a result that names none) and
// overwrites one a prior attempt left. A NULL provider_lane means
// not-yet-completed, retired without a match, or a row that predates this
// column. The upstream follows provider_lane, not the sidecar: it is the
// result's licensor wherever a tag block is written and also where none is
// (an unsynced .txt, a demoted .txt, a categorical result with nothing on disk).
func (q *DBQueue) SetProviderLane(ctx context.Context, id int64, lane, upstream string) error {
	if lane == "" {
		return nil
	}
	_, err := q.db.ExecContext(ctx,
		`UPDATE work_queue SET provider_lane = ?, upstream = ? WHERE id = ?`,
		lane, nullIfEmpty(upstream), id,
	)
	if err != nil {
		return fmt.Errorf("queue: set provider lane for id %d: %w", id, err)
	}
	return nil
}

// ClearProviderLane drops a processing row's provider_lane (#1207): a
// completion served from a laneless cache entry must not keep the lane an
// earlier attempt stamped (a verify failure stamps the rejected lane before
// the retry), or the row names a provider its sidecar does not. Guarded on
// 'processing', like the other pre-Complete stamps' callers.
func (q *DBQueue) ClearProviderLane(ctx context.Context, id int64) error {
	if _, err := q.db.ExecContext(ctx,
		`UPDATE work_queue SET provider_lane = NULL, upstream = NULL WHERE id = ? AND status = 'processing'`, id,
	); err != nil {
		return fmt.Errorf("queue: clear provider lane for id %d: %w", id, err)
	}
	return nil
}

// InstrumentalTelemetry carries the five score fields from an audio detection
// run. All fields are set when detection ran; the zero value (empty struct) is
// used on the not-ran path, keeping the five DB columns NULL (pre-telemetry /
// detection-disabled semantics are preserved by the caller passing no telemetry
// struct in that case).
type InstrumentalTelemetry struct {
	// MusicSum is the summed instrumental-class MEAN probability (music gate score).
	MusicSum float64
	// VocalPeak is the peak (max-over-frames) of the winning vocal class (sung-vocal gate score).
	VocalPeak float64
	// SpeechMean is the summed frame-MEAN of speech classes (speech gate score).
	SpeechMean float64
	// VocalClass is the name of the vocal class that produced VocalPeak. Empty
	// when no vocal class scored or when the sidecar returned no max map.
	VocalClass string
	// DetectorVersion identifies the MODEL that produced these scores (the
	// sidecar's loaded SavedModel sha, reported by its GET /health). It keys
	// verdict-cache validity: the worker reuses a stored verdict only while this
	// still matches the model currently loaded.
	//
	// It was the APP version until #684, which meant every canticle release
	// invalidated every stored verdict even though the classifier had not changed,
	// re-running inference across the whole backlog. Empty means UNKNOWN (an old
	// or unreachable sidecar), which every consumer must treat as "do nothing
	// destructive", never as a mismatch.
	DetectorVersion string
	// GateComplete reports whether the detector's vocal gate ran cleanly when
	// these scores were produced (detector.Result.Reusable: max map present AND
	// vocal baseline complete). It is persisted as work_queue.gate_complete, and
	// the vocal-gate reopen requires it, because that path re-decides from the
	// three stored scores alone and cannot reconstruct the completeness guards
	// (#511). Every writer must set it from the detector result; the zero value
	// records "not complete", which excludes the row from the reopen (the safe
	// direction).
	GateComplete bool
}

// SetInstrumentalResult stamps the audio-detection outcome and telemetry onto a
// work_queue row in a single UPDATE. result=1 means the audio detector confirmed
// instrumental; result=0 means the detector ran but the track is not instrumental.
// The five telemetry fields are written atomically with instrumental_result so
// each persisted row records the scores that produced the decision. Call before
// Complete while the row is still in 'processing' status (the UPDATE is a no-op
// on any other status, which is benign).
func (q *DBQueue) SetInstrumentalResult(ctx context.Context, id int64, result int, tel InstrumentalTelemetry) error {
	_, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET instrumental_result = ?,
             music_sum = ?,
             vocal_peak = ?,
             speech_mean = ?,
             vocal_class = ?,
             detector_version = ?,
             gate_complete = ?
         WHERE id = ?`,
		result,
		tel.MusicSum,
		tel.VocalPeak,
		tel.SpeechMean,
		tel.VocalClass,
		tel.DetectorVersion,
		tel.GateComplete,
		id,
	)
	if err != nil {
		return fmt.Errorf("queue: set instrumental result for id %d: %w", id, err)
	}
	return nil
}

// SetOutcomeType records what was actually written for a work_queue row
// ("synced" | "unsynced" | "instrumental") so reports classify by the real
// outcome instead of the enqueue-time output_paths filename, which is always
// the planned .lrc and is never updated at completion (#379). The worker calls
// this before Complete while the row is still in 'processing'; the UPDATE keys
// on id alone (no status guard, matching SetInstrumentalResult), and is a no-op
// for a missing id, which is benign.
func (q *DBQueue) SetOutcomeType(ctx context.Context, id int64, outcomeType string) error {
	_, err := q.db.ExecContext(ctx,
		`UPDATE work_queue SET outcome_type = ? WHERE id = ?`,
		outcomeType, id,
	)
	if err != nil {
		return fmt.Errorf("queue: set outcome type for id %d: %w", id, err)
	}
	return nil
}

// IDsBySourcePaths returns the ids of the rows (every status EXCEPT
// 'processing') whose source_path is any of the given audio files, ascending by
// id, so oldest first, and without duplicates. It is the
// file-to-row seam for a caller that walks the filesystem (the revalidate CLI)
// yet must leave the coupled row describing what is on disk (#1082). The caller
// passes every same-stem audio sibling because work_queue is unique on
// (artist_key, title_key, edition), not on source_path: a directory holding
// Track.flac and Track.mp3 has ONE row that may name either copy. A path with no row
// contributes nothing, which is not an error. 'processing' rows are excluded for
// the same reason ListTimingBacklog excludes them: the worker may be mid-write
// on that very sidecar and will stamp its own verdict. The IN list is bounded by
// the caller's (small, fixed) candidate set and served by idx_work_queue_source_path.
func (q *DBQueue) IDsBySourcePaths(ctx context.Context, sourcePaths []string) (ids []int64, retErr error) {
	if len(sourcePaths) == 0 {
		return nil, nil
	}
	args := make([]any, len(sourcePaths))
	for i, p := range sourcePaths {
		args[i] = p
	}
	query := `SELECT id FROM work_queue WHERE source_path IN (?` + strings.Repeat(",?", len(sourcePaths)-1) + `) AND status <> 'processing' ORDER BY id` //nolint:gosec // reason: G202: the only built fragment is a run of "?" placeholders sized by len(sourcePaths); every path value is a bound parameter
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: ids by source path: %w", err)
	}
	defer func() {
		if cerr := rows.Close(); cerr != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close ids by source path: %w", cerr)
		}
	}()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("queue: scan ids by source path: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: iterate ids by source path: %w", err)
	}
	return ids, nil
}

// TimingRecord carries a row's timing verdict and, when one was actually
// computed, its magnitude (#440).
//
// Measured is what separates "no comparison was made" from a real measurement of
// zero. A lyric ending exactly at the audio end is a legitimate 0.0 overrun, so
// writing 0 for the unknown-duration case would be indistinguishable from that
// and would quietly corrupt any aggregate over the column. When Measured is
// false both magnitude columns are stored NULL regardless of the struct's
// numeric fields.
type TimingRecord struct {
	// Outcome is an internal/timing TimingOutcome value, stored verbatim:
	// "ok", "mis_synced", "categorical", or "unknown_duration".
	Outcome string
	// Magnitude is (corrected max timestamp - duration) in seconds. Negative for
	// the common case of a lyric ending before the audio does; it is a signed
	// offset, not an error size. Ignored unless Measured.
	Magnitude float64
	// Ratio is (corrected max timestamp / duration). Ignored unless Measured.
	Ratio float64
	// Measured reports whether a comparison against a known duration happened.
	// False for the unknown-duration verdict.
	Measured bool
	// EvaluatedAt is when the verdict was reached. Recorded even when the
	// verdict is unmeasured, so the sweep watermark advances either way.
	EvaluatedAt time.Time
	// Source names the stamper (#1120): TimingSourceFetch for the worker's own
	// fetch-time stamp (every lane tried), TimingSourceSweep or
	// TimingSourceRevalidate for a verdict reached AFTER the row settled (never
	// re-asked of the current lanes). Empty stores NULL, which every reader
	// treats as post-settle: a forgotten source fails toward a provider pass,
	// never toward skipping one. Any other value is rejected.
	Source string
	// Generation, when non-nil, writes providers_version in the SAME UPDATE as
	// the verdict (#825, #1386): the provider-set generation the lanes answered
	// under when this verdict was reached. The #679 suppression and the worker's
	// cache bypass both read that column, so it must never name a generation the
	// verdict was not reached under; one statement means the two land or fail
	// together. Only the worker sets it, and only on a pass that asked the lanes
	// (never a cache hit). nil leaves providers_version alone, as every other
	// stamper (the sweep, revalidate) judges a file and asks no provider.
	Generation *int
	// FileState, when non-nil, re-describes the file in the SAME UPDATE as the
	// verdict (#1130), so the two succeed or fail together: a verdict without its
	// file state would retire the row from the timing backlog while
	// outcome_type/sync_tier still describe a sidecar that is gone. The value is
	// the new outcome_type ("" stores NULL, for a removed sidecar) and sync_tier
	// is cleared. A 'processing' row keeps its file state (the worker's to
	// describe) while the verdict is written as before. nil changes neither.
	FileState *string
}

// Timing stamp sources (work_queue.timing_stamp_source, migration 055).
const (
	TimingSourceFetch      = "fetch"
	TimingSourceSweep      = "sweep"
	TimingSourceRevalidate = "revalidate"
)

// stampSource is the value bound for timing_stamp_source: NULL for an empty
// Source (read as post-settle), an error for an unrecognized one.
func (r TimingRecord) stampSource() (any, error) {
	switch r.Source {
	case "":
		return nil, nil
	case TimingSourceFetch, TimingSourceSweep, TimingSourceRevalidate:
		return r.Source, nil
	}
	return nil, fmt.Errorf("queue: unknown timing stamp source %q", r.Source)
}

// timingSourceSet (two args, both the source) records the stamper and drops the
// row's post-settle provider-pass marker on any non-fetch stamp: a new
// post-settle verdict describes the file as it is now, so an earlier pass
// (about an earlier file) must not hide it.
const timingSourceSet = `timing_stamp_source = ?,
             missync_recheck_generation = CASE WHEN COALESCE(?, '') = 'fetch' THEN missync_recheck_generation ELSE NULL END`

// fileStateArgs returns the (apply, outcome_type) bind pair for fileStateSQL:
// apply is 0 when rec.FileState is nil, so the same statement leaves the file
// state alone.
func (r TimingRecord) fileStateArgs() (apply int, outcome any) {
	if r.FileState == nil {
		return 0, nil
	}
	return 1, nullIfEmpty(*r.FileState)
}

// fileStateSQL is the constant tail of the timing UPDATE's SET list (two binds,
// see fileStateArgs): it re-describes the file only when asked and only for a
// row the worker is not processing.
const fileStateSQL = `,
             outcome_type = CASE WHEN ? = 1 AND status <> 'processing' THEN ? ELSE outcome_type END,
             sync_tier = CASE WHEN ? = 1 AND status <> 'processing' THEN NULL ELSE sync_tier END`

// generationArgs returns the (apply, generation) bind pair for generationSQL:
// apply is 0 when rec.Generation is nil, so the statement keeps the stamp.
func (r TimingRecord) generationArgs() (apply, generation int) {
	if r.Generation == nil {
		return 0, 0
	}
	return 1, *r.Generation
}

// generationSQL is the constant tail of the timing UPDATE's SET list (two
// binds, see generationArgs) that writes the verdict's generation (#825).
const generationSQL = `,
             providers_version = CASE WHEN ? = 1 THEN ? ELSE providers_version END`

// SetTimingOutcome records how a row's synced lyric compared against the audio
// duration (#440). The worker calls this before Complete while the row is still
// in 'processing'; the UPDATE keys on id alone (no status guard, matching
// SetOutcomeType/SetInstrumentalResult), and is a no-op for a missing id, which
// is benign.
//
// This RECORDS a verdict, it does not act on one: nothing here changes what is
// written to disk. The guard that rejects or demotes on this verdict is #439.
func (q *DBQueue) SetTimingOutcome(ctx context.Context, id int64, rec TimingRecord) error {
	if rec.Outcome == "" {
		return nil
	}
	src, err := rec.stampSource()
	if err != nil {
		return err
	}
	var magnitude, ratio any
	if rec.Measured {
		magnitude = rec.Magnitude
		ratio = rec.Ratio
	}
	var evaluatedAt any
	if !rec.EvaluatedAt.IsZero() {
		evaluatedAt = formatTime(rec.EvaluatedAt)
	}
	fsApply, fsOutcome := rec.fileStateArgs()
	genApply, gen := rec.generationArgs()
	_, err = q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET timing_outcome = ?,
             overrun_magnitude = ?,
             overrun_ratio = ?,
             evaluated_at = ?,
             `+timingSourceSet+fileStateSQL+generationSQL+`
         WHERE id = ?`,
		rec.Outcome, magnitude, ratio, evaluatedAt, src, src, fsApply, fsOutcome, fsApply, genApply, gen, id,
	)
	if err != nil {
		return fmt.Errorf("queue: set timing outcome for id %d: %w", id, err)
	}
	return nil
}

// SetTimingOutcomeIfIdle is SetTimingOutcome guarded with status <> 'processing'
// and reports whether a row was actually written (#1082). It exists for the
// revalidate CLI, which resolves a file to its row and stamps later: between the
// two the worker may claim the row, and a stale verdict landing on a row the
// worker is rewriting would outlive it (the worker's own stampTimingOutcome
// returns early for non-synced outcomes and word-recheck never stamps
// timing_outcome). false with a nil error means the row is in flight (or gone);
// the worker's own write supersedes the caller's, so this is not a failure. An
// empty rec.Outcome writes nothing and returns false.
func (q *DBQueue) SetTimingOutcomeIfIdle(ctx context.Context, id int64, rec TimingRecord) (bool, error) {
	if rec.Outcome == "" {
		return false, nil
	}
	src, err := rec.stampSource()
	if err != nil {
		return false, err
	}
	var magnitude, ratio any
	if rec.Measured {
		magnitude = rec.Magnitude
		ratio = rec.Ratio
	}
	var evaluatedAt any
	if !rec.EvaluatedAt.IsZero() {
		evaluatedAt = formatTime(rec.EvaluatedAt)
	}
	fsApply, fsOutcome := rec.fileStateArgs()
	genApply, gen := rec.generationArgs()
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET timing_outcome = ?,
             overrun_magnitude = ?,
             overrun_ratio = ?,
             evaluated_at = ?,
             `+timingSourceSet+fileStateSQL+generationSQL+`
         WHERE id = ? AND status <> 'processing'`,
		rec.Outcome, magnitude, ratio, evaluatedAt, src, src, fsApply, fsOutcome, fsApply, genApply, gen, id,
	)
	if err != nil {
		return false, fmt.Errorf("queue: set timing outcome (guarded) for id %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: rows affected for id %d: %w", id, err)
	}
	return n > 0, nil
}

// LookupTiming returns the timing verdict recorded for a track, keyed the same
// way work_queue itself is keyed -- normalized (artist_key, title_key) -- on
// the row with an empty edition only (#1561), which the unique
// (artist_key, title_key, edition) index makes at most one row. A sung copy
// therefore never reads the verdict of its instrumental twin's row; an
// instrumental copy is not served by this lookup at all (the scan door, #1562).
//
// This is the READ side migration 034's columns never had. The worker has
// stamped timing_outcome since #440, but nothing consumed it, so the pipeline
// had no memory of having already rejected a track and a Categorical verdict
// (which writes no sidecar) was re-enqueued and re-fetched on every scan (#679).
//
// found is false when the row exists but has no verdict, exactly as when no row
// exists at all: to a caller both mean "no verdict on record", and collapsing
// them keeps the caller from having to distinguish two states it treats alike.
// providers_version is returned alongside so the caller can decide whether the
// verdict still speaks for the current provider set.
//
// judgedSeconds is the audio duration the verdict was judged against (#972),
// derived rather than stored: a measured stamp records overrun_magnitude =
// maxTS - d and overrun_ratio = maxTS / d, so d = magnitude / (ratio - 1). It is
// 0 (not derivable) when either column is NULL or the ratio is not above 1,
// which a categorical verdict (ratio >= timing.CategoricalRatio) never is. It
// is also 0 for a row that is not categoricalFileless: the reopen would refuse
// it, so the scan is given no duration to compare and never asks.
func (q *DBQueue) LookupTiming(ctx context.Context, artist, title string) (outcome string, providersVersion, judgedSeconds int, found bool, err error) {
	var (
		storedOutcome   sql.NullString
		storedVersion   sql.NullInt64
		storedMagnitude sql.NullFloat64
		storedRatio     sql.NullFloat64
		fileless        bool
	)
	row := q.db.QueryRowContext(ctx,
		`SELECT timing_outcome, providers_version, overrun_magnitude, overrun_ratio, `+categoricalFileless+`
         FROM work_queue
         WHERE artist_key = ? AND title_key = ? AND edition = ?`,
		normalize.NormalizeKey(artist),
		normalize.NormalizeKey(title),
		EditionNone,
	)
	switch err := row.Scan(&storedOutcome, &storedVersion, &storedMagnitude, &storedRatio, &fileless); {
	case errors.Is(err, sql.ErrNoRows):
		return "", 0, 0, false, nil
	case err != nil:
		return "", 0, 0, false, fmt.Errorf("queue: lookup timing verdict: %w", err)
	}
	if !storedOutcome.Valid || storedOutcome.String == "" {
		return "", 0, 0, false, nil
	}
	if fileless && storedMagnitude.Valid && storedRatio.Valid && storedRatio.Float64 > 1 {
		judgedSeconds = max(0, int(math.Round(storedMagnitude.Float64/(storedRatio.Float64-1))))
	}
	return storedOutcome.String, int(storedVersion.Int64), judgedSeconds, true, nil
}

// CompletionProvenance carries the identifiers and writer version a work_queue
// row was settled with (#620). Every field is optional: an empty string or zero
// time leaves the corresponding column NULL, which means "not recorded" and
// never "absent from the provider result". The cache-hit path in particular
// records no FetchedAt, because models.Song carries it as `json:"-"` and a
// decoded cache hit leaves it zero.
type CompletionProvenance struct {
	// ISRC is the recording's ISRC from the resolved provider result.
	ISRC string
	// MBID is the MusicBrainz recording ID from the resolved provider result.
	MBID string
	// FetchedAt is when the provider round-trip completed; on a cache hit, the
	// one that stored the entry (#1207), zero for an entry stored before that.
	FetchedAt time.Time
	// WriterVersion is the app version that produced the output
	// (internal/version.Version), matching the .lrc [ve:] tag.
	WriterVersion string
}

// IsZero reports whether the provenance carries nothing worth writing, letting
// the caller skip the UPDATE entirely rather than stamping four NULLs over four
// NULLs and firing the updated_at trigger for no reason.
func (p CompletionProvenance) IsZero() bool {
	return p.ISRC == "" && p.MBID == "" && p.FetchedAt.IsZero() && p.WriterVersion == ""
}

// SetCompletionProvenance stamps the identifiers and writer version onto a
// work_queue row in a single UPDATE, so an outcome that writes no tag block --
// an unsynced .txt above all, which by maintainer decision stays byte-identical
// plain lyric text -- still records what it was settled with (#620). Together
// with outcome_type (migration 024) this lets the upgrade ladder (#553) judge
// whether re-fetching a settled row would do better, which knowing only that it
// settled unsynced does not support.
//
// Advisory bookkeeping, so it mirrors SetOutcomeType rather than the detector
// stamps: call before Complete while the row is still in 'processing', and treat
// a failure as non-fatal. Nothing in the processing path reads these columns.
// Each empty field is written as NULL ("not recorded"); a wholly empty
// provenance is a no-op.
func (q *DBQueue) SetCompletionProvenance(ctx context.Context, id int64, prov CompletionProvenance) error {
	if prov.IsZero() {
		return nil
	}
	var fetchedAt any
	if !prov.FetchedAt.IsZero() {
		fetchedAt = formatTime(prov.FetchedAt)
	}
	_, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET isrc = ?,
             mbid = ?,
             fetched_at = ?,
             writer_version = ?
         WHERE id = ?`,
		nullIfEmpty(prov.ISRC),
		nullIfEmpty(prov.MBID),
		fetchedAt,
		nullIfEmpty(prov.WriterVersion),
		id,
	)
	if err != nil {
		return fmt.Errorf("queue: set completion provenance for id %d: %w", id, err)
	}
	return nil
}

// nullIfEmpty maps an empty string to a SQL NULL so an unrecorded provenance
// field is distinguishable from one the provider genuinely returned as empty.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ProviderHits returns a map from lane name to cumulative hit count. Lanes that
// have never recorded a hit are omitted.
func (q *DBQueue) ProviderHits(ctx context.Context) (map[string]int64, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT lane, hits FROM provider_outcomes WHERE hits > 0`,
	)
	if err != nil {
		return nil, fmt.Errorf("queue: provider hits: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is not actionable
	counts := make(map[string]int64)
	for rows.Next() {
		var lane string
		var n int64
		if err := rows.Scan(&lane, &n); err != nil {
			return nil, fmt.Errorf("queue: scan provider hits: %w", err)
		}
		counts[lane] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: provider hits rows: %w", err)
	}
	return counts, nil
}

// ProviderMisses returns a map from lane name to cumulative miss count. Lanes
// that have never recorded a miss are omitted.
func (q *DBQueue) ProviderMisses(ctx context.Context) (map[string]int64, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT lane, misses FROM provider_outcomes WHERE misses > 0`,
	)
	if err != nil {
		return nil, fmt.Errorf("queue: provider misses: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only query; close error is not actionable
	counts := make(map[string]int64)
	for rows.Next() {
		var lane string
		var n int64
		if err := rows.Scan(&lane, &n); err != nil {
			return nil, fmt.Errorf("queue: scan provider misses: %w", err)
		}
		counts[lane] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: provider misses rows: %w", err)
	}
	return counts, nil
}

// CountInstrumental returns the number of work_queue rows where the audio
// detector confirmed the track as instrumental (instrumental_result = 1).
func (q *DBQueue) CountInstrumental(ctx context.Context) (int64, error) {
	var n int64
	if err := q.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue WHERE instrumental_result = 1`,
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("queue: count instrumental: %w", err)
	}
	return n, nil
}

// Borderline bands for the reconcile telemetry prefilter. A row whose vocal_peak
// sits just above the default vocal gate (detector defaultVocalMaxConfidence =
// 0.03) or whose speech_mean sits just below the default speech gate
// (defaultSpeechMaxConfidence = 0.20) is "borderline": small score drift could
// flip the verdict, so it is worth re-inferring. Bounds are constants so they can
// be tuned in one place; reconcile always re-infers the narrowed set to confirm a
// disagreement before clearing anything.
const (
	reconcileVocalBorderlineLo  = 0.03
	reconcileVocalBorderlineHi  = 0.05
	reconcileSpeechBorderlineLo = 0.15
	reconcileSpeechBorderlineHi = 0.20
)

// instrumentalNarrowedPredicate builds the telemetry-narrowed candidate filter
// appended after "instrumental_result = 1". A flagged row is a reconcile candidate
// when it is borderline (vocal_peak or speech_mean in band), cross-version
// (detector_version differs from currentVersion), or un-scored (any telemetry
// column NULL, e.g. a pre-#404 marker written before the telemetry columns
// existed). currentVersion is the value stamped into detector_version: the
// SIDECAR MODEL version since #684, not the app version. The returned clause
// uses only literal SQL and placeholders, so it is safe to concatenate.
//
// NOTE the direction of an UNKNOWN ("") currentVersion here: this predicate
// WIDENS on a mismatch, so unknown makes every row a candidate. That costs
// re-inference, never data loss, and the caller is an operator-invoked
// re-inference pass bounded by --limit.
func instrumentalNarrowedPredicate(currentVersion string) (clause string, args []any) {
	clause = ` AND (
            (vocal_peak BETWEEN ? AND ?)
            OR (speech_mean BETWEEN ? AND ?)
            OR detector_version IS NULL OR detector_version <> ?
            OR music_sum IS NULL OR vocal_peak IS NULL OR speech_mean IS NULL OR vocal_class IS NULL
        )`
	args = []any{
		reconcileVocalBorderlineLo, reconcileVocalBorderlineHi,
		reconcileSpeechBorderlineLo, reconcileSpeechBorderlineHi,
		currentVersion,
	}
	return clause, args
}

// ListInstrumentalOptions controls ListInstrumental and CountInstrumentalNarrowed.
type ListInstrumentalOptions struct {
	// LibraryID, when non-nil, scopes results to rows linked to that library via
	// the work_queue_scan_results junction.
	LibraryID *int64
	// Limit caps the number of returned rows when > 0.
	Limit int
	// All returns the entire instrumental_result = 1 population, bypassing the
	// telemetry-narrowed prefilter. CurrentVersion is then irrelevant.
	All bool
	// CurrentVersion is the SIDECAR MODEL version (#684, not the app version) the
	// cross-version prefilter compares stored detector_version against. Required
	// when All is false. Empty (unknown) widens the candidate set rather than
	// narrowing it -- see instrumentalNarrowedPredicate.
	CurrentVersion string
}

// TimingBacklogOptions narrows ListTimingBacklog.
type TimingBacklogOptions struct {
	// Limit caps the number of returned rows when > 0. Applied in SQL, not by
	// the caller: on an unswept library the backlog is the whole synced
	// population, so filtering in Go would read every one of those rows each
	// cycle to then discard all but a batch -- the exact cost the budget exists
	// to bound.
	Limit int
}

// ListTimingBacklog returns completed synced rows that carry no timing verdict
// yet -- the population the serve-mode sweep (#443) drains.
//
// THE WATERMARK IS WHAT MAKES THE SWEEP INCREMENTAL. A row leaves this
// population by being stamped, so "drains the backlog, then idles" is a
// property of this predicate rather than something the loop maintains: once
// every synced row carries a verdict, this returns nothing, forever, and the
// cycle is a no-op. That includes the 'ok' verdict, which is the overwhelming
// majority of a healthy library -- if a compliant file did not retire its row,
// the sweep would re-read nearly every .lrc on disk every cycle, which on a
// spun-down array (#684/#685) is precisely the behavior this design exists to
// avoid.
//
// WHY outcome_type = 'synced' AND NOT NULL. Only a synced lyric has line timing
// to judge. A NULL outcome_type is excluded deliberately even though some of
// those rows did write a .lrc: migration 024 records that a legacy row's true
// outcome is NOT reliably reconstructable from the database (output_paths holds
// the stale enqueue-time .lrc, not what was written), so treating NULL as
// "probably synced" would point an unattended, file-moving sweep at paths that
// may not exist or may not be .lrc at all. Those rows remain reachable by the
// `revalidate` CLI, which walks the filesystem and therefore judges what is
// actually on disk instead of what a NULL column implies.
//
// STATUS: the guard excludes 'processing' rather than requiring 'done', so a
// row parked in 'pending'/'deferred'/'failed' that still carries a stale
// outcome_type is admitted. No live path reaches that state -- every reset
// traced (prune, the queue's own re-enqueue paths) clears outcome_type with the
// verdict, and the two that do not (purgeprovenance, identityrepair) are
// coupled to a sidecar just deleted or a path just corrected, so the sweep
// finds nothing to judge. The looser predicate is deliberate: 'processing' is
// the only status where the WORKER may be mid-write on the same file, which is
// the race worth excluding. Narrowing to status = 'done' would also be correct
// today and is worth revisiting if a future path parks a settled row.
//
// source_path is the AUDIO file, and it is required because the sidecar is
// derived from it. A row without one can never be judged, so admitting it would
// burn a batch slot every cycle forever -- nothing about such a row ever
// changes to retire it. 'processing' rows are excluded: the worker is about to
// stamp its own verdict and may still be writing that very sidecar. Read-only.
func (q *DBQueue) ListTimingBacklog(ctx context.Context, opts TimingBacklogOptions) (items []WorkItem, retErr error) {
	const baseQuery = `SELECT ` + workQueueColumns + `
                       FROM work_queue
                       WHERE timing_outcome IS NULL
                         AND outcome_type = 'synced'
                         AND status <> 'processing'
                         AND TRIM(COALESCE(source_path, '')) <> ''` + notWordRecheckQueued
	// Oldest first, so a large backlog drains in a stable order across cycles
	// and an operator watching the count sees monotonic progress.
	query := baseQuery + ` ORDER BY completed_at ASC, id ASC`
	var args []any
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}

	rows, err := q.db.QueryContext(ctx, query, args...) //nolint:gosec // reason: G202: the only concatenated fragments are package constants and a bound-parameter LIMIT; never user-built SQL
	if err != nil {
		return nil, fmt.Errorf("queue: list timing backlog: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close list timing backlog rows: %w", err)
		}
	}()
	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: list timing backlog scan: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list timing backlog rows: %w", err)
	}
	return items, nil
}

// CountTimingBacklog returns how many rows ListTimingBacklog would consider,
// ignoring Limit, so a cycle can report its progress against the whole backlog.
// It MUST apply the same eligibility as the list: a count over a wider
// population would overstate the remaining work and make the sweep's "N left"
// logging a lie an operator would reasonably act on.
func (q *DBQueue) CountTimingBacklog(ctx context.Context) (int, error) {
	var n int
	err := q.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue
         WHERE timing_outcome IS NULL
           AND outcome_type = 'synced'
           AND status <> 'processing'
           AND TRIM(COALESCE(source_path, '')) <> ''`+notWordRecheckQueued,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("queue: count timing backlog: %w", err)
	}
	return n, nil
}

// ListUnclassifiedOptions narrows ListUnclassified.
type ListUnclassifiedOptions struct {
	// LibraryID, when non-nil, scopes results to rows linked to that library via
	// the work_queue_scan_results junction.
	LibraryID *int64
	// Limit caps the number of returned rows when > 0.
	Limit int
	// Offset skips that many rows of the ordered set; honored only with Limit > 0.
	// The backfill pages past rows it skips in Go (#1149).
	Offset int
	// GlobalDetectDefault resolves rows whose per-item detect_instrumental is NULL,
	// mirroring how the worker resolves it. It MUST be applied here, in SQL, rather
	// than by the caller after the fact: Limit is applied by the database, so an
	// ineligible row filtered in Go has already consumed a slot. Because the
	// ordering is deterministic, the same ineligible rows would fill every capped
	// run and the eligible rows behind them would never be reached -- a permanent
	// starvation rather than a slow drain.
	GlobalDetectDefault bool
}

// detectEligibleClause selects rows whose effective detection decision is ON:
// the per-item stamp when present, else the global default. Mirrors the worker's
// resolution (item.DetectInstrumental ?? global).
func detectEligibleClause(globalDefault bool) (clause string, args []any) {
	// A NULL stamp defers to the global default; when that default is off, no NULL
	// row is eligible at all.
	return " AND (detect_instrumental = 1 OR (detect_instrumental IS NULL AND ?))", []any{globalDefault}
}

// ListUnclassified returns work_queue rows the detector has never scored
// (instrumental_result IS NULL) that are parked on a benign provider miss
// (status = 'deferred') and carry a source path to read.
//
// This is the population ListInstrumental structurally cannot reach: it selects
// instrumental_result = 1 AND status = 'done', so it only re-checks verdicts the
// detector already confirmed, in order to clear false positives. Nothing selects
// the inverse -- rows never classified at all -- which is why a queue drained
// before the detector shipped stays permanently unexamined (#499).
//
// 'deferred' is the operative status: those rows already lost their provider
// round-trip, so classifying them costs no provider request. 'processing' rows are
// excluded (in-flight), as are rows with no source_path (nothing to feed the
// detector). Read-only.
func (q *DBQueue) ListUnclassified(ctx context.Context, opts ListUnclassifiedOptions) (items []WorkItem, retErr error) {
	const baseQuery = `SELECT ` + workQueueColumns + `
                       FROM work_queue
                       WHERE instrumental_result IS NULL
                         AND status = 'deferred'
                         AND TRIM(COALESCE(source_path, '')) <> ''` + notWordRecheckQueued
	// A path the detector already failed to sample (detector_sample_failures,
	// #1149) sorts LAST. Whether it is still skippable depends on the file's
	// current (mtime, size), which only a stat can tell, so the backfill filters
	// those rows in Go after Limit; ordering them behind every other row means a
	// remembered row can never occupy a slot a never-attempted row is waiting for.
	const orderClause = ` ORDER BY source_path IN (SELECT file_path FROM detector_sample_failures) ASC,
                       priority DESC, created_at ASC, id ASC`
	query := baseQuery
	var args []any
	// Eligibility BEFORE the limit: an ineligible row filtered in Go has already
	// consumed a slot, and the deterministic ordering would hand the same
	// ineligible rows to every capped run forever.
	detClause, detArgs := detectEligibleClause(opts.GlobalDetectDefault)
	query += detClause
	args = append(args, detArgs...)
	libClause, libArgs := recheckLibraryClause(opts.LibraryID)
	query += libClause
	args = append(args, libArgs...)
	query += orderClause
	if opts.Limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, opts.Limit, max(opts.Offset, 0))
	}

	rows, err := q.db.QueryContext(ctx, query, args...) //nolint:gosec // G202: all concatenated fragments are package constants / recheckLibraryClause's + detectEligibleClause's fixed clauses; never user-built SQL
	if err != nil {
		return nil, fmt.Errorf("queue: list unclassified: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close list unclassified rows: %w", err)
		}
	}()
	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: list unclassified scan: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list unclassified rows: %w", err)
	}
	return items, nil
}

// CountUnclassified returns the total number of rows ListUnclassified would
// consider, ignoring Limit, so a run can report coverage against the backlog.
// It applies the SAME eligibility rule as ListUnclassified: a total that counted
// rows the run can never classify would overstate the backlog and make a capped
// run's "N left unexamined" a lie.
func (q *DBQueue) CountUnclassified(ctx context.Context, libraryID *int64, globalDetectDefault bool) (int, error) {
	query := `SELECT COUNT(*) FROM work_queue
              WHERE instrumental_result IS NULL
                AND status = 'deferred'
                AND TRIM(COALESCE(source_path, '')) <> ''` + notWordRecheckQueued
	var args []any
	detClause, detArgs := detectEligibleClause(globalDetectDefault)
	query += detClause
	args = append(args, detArgs...)
	libClause, libArgs := recheckLibraryClause(libraryID)
	query += libClause
	args = append(args, libArgs...)
	var n int
	if err := q.db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil { //nolint:gosec // G202: fragments are package constants / recheckLibraryClause's + detectEligibleClause's fixed clauses; never user-built SQL
		return 0, fmt.Errorf("queue: count unclassified: %w", err)
	}
	return n, nil
}

// ListInstrumental returns work_queue rows flagged instrumental
// (instrumental_result = 1), hydrated with full Inputs (SourcePath and
// OutputPaths) so reconcile can locate audio sources and their sidecars. By
// default only the telemetry-narrowed candidate set is returned (borderline /
// cross-version / un-scored rows); set opts.All for the full flagged population.
// Read-only.
func (q *DBQueue) ListInstrumental(ctx context.Context, opts ListInstrumentalOptions) (items []WorkItem, retErr error) {
	// status = 'done' restricts to COMPLETED instrumental rows: the worker stamps
	// instrumental_result = 1 just before Complete, so a still-'processing' row could
	// otherwise be picked up and cleared mid-write.
	const baseQuery = `SELECT ` + workQueueColumns + `
                       FROM work_queue WHERE instrumental_result = 1 AND status = 'done'`
	const orderClause = ` ORDER BY priority DESC, created_at ASC, id ASC`
	query := baseQuery
	var args []any
	if !opts.All {
		clause, predArgs := instrumentalNarrowedPredicate(opts.CurrentVersion)
		query += clause
		args = append(args, predArgs...)
	}
	libClause, libArgs := recheckLibraryClause(opts.LibraryID)
	query += libClause
	args = append(args, libArgs...)
	query += orderClause
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}

	rows, err := q.db.QueryContext(ctx, query, args...) //nolint:gosec // G202: all concatenated fragments are package constants / recheckLibraryClause's fixed clause; never user-built SQL
	if err != nil {
		return nil, fmt.Errorf("queue: list instrumental: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close list instrumental rows: %w", err)
		}
	}()
	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: list instrumental scan: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list instrumental rows: %w", err)
	}
	return items, nil
}

// ListVocalGateRejectionsOptions narrows the stamped-not-instrumental listing.
type ListVocalGateRejectionsOptions struct {
	LibraryID *int64
	Limit     int
	// AfterID is a resume cursor: when > 0, only rows whose work_queue id is
	// strictly greater are returned. Because rows are listed ORDER BY id and a
	// non-passing row is skipped (not mutated), a repeated small --limit run
	// would otherwise re-select the same low-id non-passing rows forever; passing
	// the highest id examined by the prior run advances past them (#516).
	AfterID int64
}

// StampedRejection is one instrumental_result=0 row with its stored telemetry,
// for re-deciding under a recalibrated threshold without re-scanning audio.
type StampedRejection struct {
	ID         int64
	Artist     string
	Title      string
	SourcePath string
	Tel        InstrumentalTelemetry
}

// vocalGateRejectionBase is the reopen selector WITHOUT the gate-complete term, so
// ListVocalGateRejections and CountVocalGateExcluded cannot drift apart.
const vocalGateRejectionBase = `instrumental_result = 0 AND status = 'deferred'
	            AND music_sum IS NOT NULL AND vocal_peak IS NOT NULL AND speech_mean IS NOT NULL
	            AND TRIM(COALESCE(vocal_class,'')) <> ''`

// CountVocalGateExcluded counts the rows ListVocalGateRejections would list but
// for the gate-complete requirement: a NULL bit (stamped before migration 070) or
// a false one (degraded detector response). It exists so an operator whose every
// row is NULL does not read an empty reopen as "nothing to do" (#511). Honors
// LibraryID only; AfterID and Limit do not apply to a population count. Read-only.
func (q *DBQueue) CountVocalGateExcluded(ctx context.Context, libraryID *int64) (int, error) {
	query := `SELECT COUNT(*) FROM work_queue
	          WHERE ` + vocalGateRejectionBase + ` AND (gate_complete IS NULL OR gate_complete <> 1)` + notWordRecheckQueued
	libClause, libArgs := recheckLibraryClause(libraryID)
	query += libClause //nolint:gosec // reason: G202 -- libClause is a package-constant fragment from recheckLibraryClause, never user-built SQL
	var n int
	if err := q.db.QueryRowContext(ctx, query, libArgs...).Scan(&n); err != nil { //nolint:gosec // reason: G202 -- fragments are package constants, never user-built SQL
		return 0, fmt.Errorf("queue: count vocal-gate excluded: %w", err)
	}
	return n, nil
}

// ListVocalGateRejections returns deferred rows the detector previously marked
// not-instrumental (instrumental_result=0) that carry re-decidable stored
// telemetry (music_sum/vocal_peak/speech_mean non-NULL). Legacy rows missing
// those scores are skipped: they cannot be re-decided from stored scores alone.
//
// The re-decision engine calls detector.Instrumental(music, vocalPeak,
// speechMean, ...) using only these three stored scores, which deliberately
// omits the live detector's maxAvailable/baselineComplete sidecar-completeness
// guards (internal/detector/http.go) -- those guards are not reconstructable
// from the three stored scores alone. A row where the vocal gate could not run
// cleanly (a legacy mean-only sidecar, maxAvailable=false) is stamped with
// vocal_peak=0.0 and an empty vocal_class, which can spuriously satisfy
// detector.Instrumental's vocal-gate check and cause the re-decision engine to
// settle it as instrumental -- a false instrumental marker that suppresses
// real lyric fetches. Excluding empty vocal_class rows drops exactly that
// degraded population: a genuine vocal-gate-buried instrumental always has a
// non-empty vocal_class (the faint vocal class that peaked is why it was
// rejected in the first place), and a complete detection with vocal_peak=0.0
// that still resulted in instrumental_result=0 must have failed the
// music/speech gates rather than the vocal gate, so it would be excluded from
// re-decision anyway -- this filter is harmless to legitimate candidates. This
// preserves the "any doubt resolves to not-instrumental" invariant.
//
// The partial-baseline case (baselineComplete=false with a non-empty
// vocal_class) is closed by the persisted gate_complete bit (#511): only a row
// stamped from a complete classifier response (max map present AND baseline
// complete) is listed. A NULL bit (a row stamped before migration 070) is
// excluded, the same direction as every other doubt; the vocal_class guard is
// kept as belt-and-suspenders.
//
// Read-only.
func (q *DBQueue) ListVocalGateRejections(ctx context.Context, opts ListVocalGateRejectionsOptions) (out []StampedRejection, retErr error) {
	query := `SELECT id, COALESCE(artist,''), COALESCE(title,''), COALESCE(source_path,''),
	                 music_sum, vocal_peak, speech_mean, COALESCE(vocal_class,''), COALESCE(detector_version,''), COALESCE(gate_complete,0)
	          FROM work_queue
	          WHERE ` + vocalGateRejectionBase + ` AND gate_complete = 1` + notWordRecheckQueued
	var args []any
	libClause, libArgs := recheckLibraryClause(opts.LibraryID)
	query += libClause //nolint:gosec // G202: libClause is a package-constant fragment from recheckLibraryClause, never user-built SQL
	args = append(args, libArgs...)
	// Resume cursor (#516): exclude rows a prior --limit pass already examined.
	// Bound before the ORDER BY / LIMIT so the cap applies to the remaining rows.
	if opts.AfterID > 0 {
		query += ` AND id > ?`
		args = append(args, opts.AfterID)
	}
	query += ` ORDER BY id`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	rows, err := q.db.QueryContext(ctx, query, args...) //nolint:gosec // G202: fragments are package constants / fixed clauses, never user-built SQL
	if err != nil {
		return nil, fmt.Errorf("queue: list vocal-gate rejections: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close list vocal-gate rejections rows: %w", err)
		}
	}()
	for rows.Next() {
		var r StampedRejection
		if err := rows.Scan(&r.ID, &r.Artist, &r.Title, &r.SourcePath,
			&r.Tel.MusicSum, &r.Tel.VocalPeak, &r.Tel.SpeechMean, &r.Tel.VocalClass, &r.Tel.DetectorVersion, &r.Tel.GateComplete); err != nil {
			return nil, fmt.Errorf("queue: scan vocal-gate rejection: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list vocal-gate rejections rows: %w", err)
	}
	return out, nil
}

// ListVocalGateConfirmationsOptions narrows the stamped-instrumental listing.
type ListVocalGateConfirmationsOptions struct {
	LibraryID *int64
	Limit     int
}

// ListVocalGateConfirmations returns done rows the detector previously settled
// as instrumental (instrumental_result = 1) that carry re-decidable stored
// telemetry. It is the TIGHTENING-direction counterpart to
// ListVocalGateRejections: those rows sit in a gap of their own, because
// nothing revisits a confirmed positive once the thresholds move DOWN.
//
// Unlike the rejection listing, this one does not need the empty-vocal_class
// filter that drops the degraded mean-only-sidecar population. That filter
// exists because a vocal_peak stamped 0.0 by an incomplete sidecar can
// spuriously SATISFY the vocal gate and settle a false instrumental. Here the
// re-decision only ever acts when a row now FAILS the gate, which requires a
// vocal_peak at or above the threshold -- a degraded 0.0 stamp can never
// trigger a reversal. The filter would be inert, so it is omitted rather than
// cargo-culted.
//
// Read-only.
func (q *DBQueue) ListVocalGateConfirmations(ctx context.Context, opts ListVocalGateConfirmationsOptions) (out []StampedRejection, retErr error) {
	query := `SELECT id, COALESCE(artist,''), COALESCE(title,''), COALESCE(source_path,''),
	                 music_sum, vocal_peak, speech_mean, COALESCE(vocal_class,''), COALESCE(detector_version,''), COALESCE(gate_complete,0)
	          FROM work_queue
	          WHERE instrumental_result = 1 AND status = 'done'
	            AND music_sum IS NOT NULL AND vocal_peak IS NOT NULL AND speech_mean IS NOT NULL`
	var args []any
	libClause, libArgs := recheckLibraryClause(opts.LibraryID)
	query += libClause //nolint:gosec // reason: G202 -- libClause is a package-constant fragment from recheckLibraryClause, never user-built SQL
	args = append(args, libArgs...)
	query += ` ORDER BY id`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	rows, err := q.db.QueryContext(ctx, query, args...) //nolint:gosec // reason: G202 -- fragments are package constants / fixed clauses, never user-built SQL
	if err != nil {
		return nil, fmt.Errorf("queue: list vocal-gate confirmations: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close list vocal-gate confirmations rows: %w", err)
		}
	}()
	for rows.Next() {
		var r StampedRejection
		if err := rows.Scan(&r.ID, &r.Artist, &r.Title, &r.SourcePath,
			&r.Tel.MusicSum, &r.Tel.VocalPeak, &r.Tel.SpeechMean, &r.Tel.VocalClass, &r.Tel.DetectorVersion, &r.Tel.GateComplete); err != nil {
			return nil, fmt.Errorf("queue: scan vocal-gate confirmation: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list vocal-gate confirmations rows: %w", err)
	}
	return out, nil
}

// ListInstrumentalMarkersOptions narrows ListDetectorInstrumentalMarkers.
type ListInstrumentalMarkersOptions struct {
	LibraryID *int64
	Limit     int
}

// InstrumentalMarkerRow is one detector-written instrumental row with the fields
// needed to locate its on-disk .txt marker and its stored detector version.
type InstrumentalMarkerRow struct {
	ID              int64
	Inputs          models.Inputs
	DetectorVersion string
}

// ListDetectorInstrumentalMarkers returns the detector-written instrumental rows
// (instrumental_result = 1, status = 'done'), each with its resolved output paths
// and stored detector_version, so the marker-provenance backfill (#502) can stamp
// [source:canticle-detector]/[dv:] onto the ones still lacking a header. Provider-
// written instrumentals (outcome_type='instrumental' with instrumental_result
// NULL) are excluded: a bare provider marker needs no detector attribution and
// the DB does not record which provider wrote it.
//
// Read-only.
func (q *DBQueue) ListDetectorInstrumentalMarkers(ctx context.Context, opts ListInstrumentalMarkersOptions) (out []InstrumentalMarkerRow, retErr error) {
	query := `SELECT id, artist, title, outdir, filename, source_path, output_paths, COALESCE(detector_version,'')
	          FROM work_queue
	          WHERE instrumental_result = 1 AND status = 'done'`
	var args []any
	libClause, libArgs := recheckLibraryClause(opts.LibraryID)
	query += libClause //nolint:gosec // G202: recheckLibraryClause returns a fixed parameterized clause, not user-built SQL
	args = append(args, libArgs...)
	query += ` ORDER BY id`
	if opts.Limit > 0 {
		query += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	rows, err := q.db.QueryContext(ctx, query, args...) //nolint:gosec // G202: fragments are package constants / recheckLibraryClause's fixed clause
	if err != nil {
		return nil, fmt.Errorf("queue: list detector instrumental markers: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil && retErr == nil {
			retErr = fmt.Errorf("queue: close detector instrumental markers rows: %w", err)
		}
	}()
	for rows.Next() {
		var r InstrumentalMarkerRow
		var outputPaths string
		if err := rows.Scan(&r.ID, &r.Inputs.Track.ArtistName, &r.Inputs.Track.TrackName,
			&r.Inputs.Outdir, &r.Inputs.Filename, &r.Inputs.SourcePath, &outputPaths, &r.DetectorVersion); err != nil {
			return nil, fmt.Errorf("queue: scan detector instrumental marker: %w", err)
		}
		r.Inputs.OutputPaths, err = unmarshalOutputPaths(outputPaths, r.Inputs.Outdir, r.Inputs.Filename)
		if err != nil {
			return nil, fmt.Errorf("queue: unmarshal output paths for row %d: %w", r.ID, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list detector instrumental markers rows: %w", err)
	}
	return out, nil
}

// CountInstrumentalNarrowed returns how many instrumental_result = 1 rows the
// telemetry-narrowed prefilter would select (the same predicate ListInstrumental
// applies when opts.All is false), so reconcile can report prefiltered-vs-total
// scope without materializing rows.
func (q *DBQueue) CountInstrumentalNarrowed(ctx context.Context, currentVersion string, libraryID *int64) (int64, error) {
	clause, args := instrumentalNarrowedPredicate(currentVersion)
	libClause, libArgs := recheckLibraryClause(libraryID)
	// status = 'done' matches ListInstrumental: count only completed instrumental rows.
	query := `SELECT COUNT(*) FROM work_queue WHERE instrumental_result = 1 AND status = 'done'` + clause + libClause
	allArgs := append(args, libArgs...)
	var n int64
	if err := q.db.QueryRowContext(ctx, query, allArgs...).Scan(&n); err != nil { //nolint:gosec // G202: fragments are package constants / fixed library clause, not user input
		return 0, fmt.Errorf("queue: count instrumental narrowed: %w", err)
	}
	return n, nil
}

// ResetInstrumental clears an instrumental verdict and its telemetry and re-queues
// the row so the running scheduler re-fetches it behind foreground work. Modeled on
// RecheckRetired: in one transaction the row is set to status='deferred',
// priority=-100 (dequeue-eligible but strictly behind priority>=0 foreground work -
// the queue-level starvation guard), with instrumental_result, outcome_type,
// completed_at and all five telemetry columns cleared to NULL, last_error cleared,
// and next_attempt_at = now. Guarded by instrumental_result = 1 AND status = 'done'
// (a still-'processing' row mid-write is left alone), so it is a no-op on any other
// row. Linked scan_results rows are reset to 'pending'. Returns the
// number of work_queue rows affected (0 or 1).
func (q *DBQueue) ResetInstrumental(ctx context.Context, id int64) (int64, error) {
	now := formatTime(q.now())
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("queue: begin reset instrumental tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE work_queue
         SET status = 'deferred',
             priority = -100,
             instrumental_result = NULL,
             outcome_type = NULL,
             completed_at = NULL,
             music_sum = NULL,
             vocal_peak = NULL,
             speech_mean = NULL,
             vocal_class = NULL,
             detector_version = NULL,
             gate_complete = NULL,
             last_error = '',
             refused_waits = 0,
             next_attempt_at = ?,
             `+ClearWordRecheckQueued+`
         WHERE id = ? AND instrumental_result = 1 AND status = 'done'`,
		now, id,
	)
	if err != nil {
		return 0, fmt.Errorf("queue: reset instrumental update: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("queue: reset instrumental rows affected: %w", err)
	}
	if n == 0 {
		// No-op (row absent or not instrumental): nothing to write back.
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("queue: commit reset instrumental tx: %w", err)
		}
		return 0, nil
	}
	// Reset linked scan_results back to 'pending' so `scan results` reflects the
	// re-queued state, mirroring Retry / RecheckRetired.
	if _, err := tx.ExecContext(ctx,
		`UPDATE scan_results
             SET status = 'pending'
             WHERE id IN (SELECT scan_result_id FROM work_queue_scan_results WHERE work_queue_id = ?)
               AND status = 'done'`,
		id,
	); err != nil {
		return 0, fmt.Errorf("queue: reset instrumental scan_results writeback: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("queue: commit reset instrumental tx: %w", err)
	}
	return n, nil
}

// ResetInstrumentalToUnclassified clears a stamped not-instrumental verdict
// (instrumental_result = 0) back to NULL, without touching status, priority,
// or the stored telemetry columns. Used by instrumentalrecalib when a
// vocal-gate rejection now PASSES the reconfigured thresholds but was scored
// by a detector_version other than the current one: the stale telemetry is
// not trustworthy enough to settle on directly, so the row is dropped back
// to "never classified" and picked up by the next reconcile/backfill pass,
// which re-scans it with the current detector instead.
//
// Guarded on status = 'deferred' AND instrumental_result = 0 -- so a row a
// worker has since claimed, or one concurrently re-stamped to a positive verdict
// or already cleared, is left alone rather than having its verdict clobbered.
// Returns whether the row was reset.
func (q *DBQueue) ResetInstrumentalToUnclassified(ctx context.Context, id int64) (bool, error) {
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET instrumental_result = NULL
         WHERE id = ?
           AND status = 'deferred'
           AND instrumental_result = 0`+notWordRecheckQueued,
		id,
	)
	if err != nil {
		return false, fmt.Errorf("queue: reset instrumental to unclassified: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: reset instrumental to unclassified rows affected: %w", err)
	}
	return n > 0, nil
}

// CancelByLibrary rebuilds or deletes pending/failed/deferred work_queue rows whose
// output_paths derive from libraryID. Each affected row's output_paths JSON is
// filtered to retain only entries that appear in scan_results from libraries
// other than libraryID. Rows whose filtered list is empty are deleted; the
// rest are updated in place. Processing and done rows are left alone so the
// worker is not raced and historical writes are preserved.
//
// Returns the count of rows deleted and rows updated. Caller is expected to
// invoke this before scan.ClearByLibrary so the work_queue_scan_results
// junction is still populated when the operation runs.
func (q *DBQueue) CancelByLibrary(ctx context.Context, libraryID int64) (deleted int64, updated int64, retErr error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("queue: begin cancel-by-library tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	deleted, updated, err = cancelByLibrary(ctx, tx, libraryID, false)
	if err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("queue: commit cancel-by-library tx: %w", err)
	}
	return deleted, updated, nil
}

// CancelByLibraryTx runs the same logic as CancelByLibrary inside a caller-
// supplied transaction so the queue mutation can be committed atomically with
// other writes (e.g. scan_results delete). The caller owns Begin and Commit.
func (q *DBQueue) CancelByLibraryTx(ctx context.Context, tx *sql.Tx, libraryID int64) (deleted int64, updated int64, retErr error) {
	return cancelByLibrary(ctx, tx, libraryID, false)
}

// CountCancelByLibrary returns the (deleted, updated) projection that
// CancelByLibrary would produce, without writing. Intended for dry-run output.
func (q *DBQueue) CountCancelByLibrary(ctx context.Context, libraryID int64) (deleted int64, updated int64, retErr error) {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("queue: begin count-cancel tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	return cancelByLibrary(ctx, tx, libraryID, true)
}

func cancelByLibrary(ctx context.Context, tx *sql.Tx, libraryID int64, dryRun bool) (int64, int64, error) {
	type candidate struct {
		id          int64
		outputPaths string
	}
	candidateRows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT wq.id, wq.output_paths
         FROM work_queue wq
         JOIN work_queue_scan_results j ON j.work_queue_id = wq.id
         JOIN scan_results sr ON sr.id = j.scan_result_id
         WHERE sr.library_id = ?
           AND wq.status IN ('pending', 'failed', 'deferred')
           AND COALESCE(wq.word_timing_state, '') <> 'queued'
           AND wq.upgrade_queued = 0
         ORDER BY wq.id ASC`,
		libraryID,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("queue: cancel-by-library candidates: %w", err)
	}
	var candidates []candidate
	for candidateRows.Next() {
		var c candidate
		if err := candidateRows.Scan(&c.id, &c.outputPaths); err != nil {
			_ = candidateRows.Close()
			return 0, 0, fmt.Errorf("queue: scan cancel candidate: %w", err)
		}
		candidates = append(candidates, c)
	}
	if err := candidateRows.Err(); err != nil {
		_ = candidateRows.Close()
		return 0, 0, fmt.Errorf("queue: cancel candidates rows: %w", err)
	}
	if err := candidateRows.Close(); err != nil {
		return 0, 0, fmt.Errorf("queue: close cancel candidates: %w", err)
	}

	var deleted, updated int64
	for _, c := range candidates {
		keep, err := keepSetForRow(ctx, tx, c.id, libraryID)
		if err != nil {
			return 0, 0, err
		}
		var paths []models.OutputPath
		if c.outputPaths != "" {
			if err := json.Unmarshal([]byte(c.outputPaths), &paths); err != nil {
				return 0, 0, fmt.Errorf("queue: unmarshal output_paths for row %d: %w", c.id, err)
			}
		}
		filtered := paths[:0:0]
		for _, p := range paths {
			if _, ok := keep[outputPathKey(p)]; ok {
				filtered = append(filtered, p)
			}
		}
		if len(filtered) == 0 {
			if dryRun {
				deleted++
				continue
			}
			// The status guard here is belt-and-suspenders: candidates were
			// selected with status IN ('pending', 'failed', 'deferred'), but SQLite WAL
			// admits a small window between candidate selection and this
			// per-row write during which the worker could move the row to
			// 'processing'. A 0 affected-rows result means the row moved on
			// and we skip counting it without raising an error.
			// Reset the results this row alone kept alive first (#1038): the
			// delete cascades the junction away, and a non-pending result is
			// never offered to a scan again.
			if err := resetScanResultsPending(ctx, tx, c.id); err != nil {
				return 0, 0, fmt.Errorf("queue: cancel scan_results reset row %d: %w", c.id, err)
			}
			res, err := tx.ExecContext(ctx,
				`DELETE FROM work_queue
                 WHERE id = ?
                   AND status IN ('pending', 'failed', 'deferred')`,
				c.id,
			)
			if err != nil {
				return 0, 0, fmt.Errorf("queue: cancel delete row %d: %w", c.id, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return 0, 0, fmt.Errorf("queue: cancel delete rows affected %d: %w", c.id, err)
			}
			if n == 1 {
				deleted++
			}
			continue
		}
		if len(filtered) == len(paths) {
			// Defensive: candidate matched but every output_path entry was
			// also present in a non-X scan_result. Nothing to change.
			continue
		}
		if dryRun {
			updated++
			continue
		}
		newJSON, err := json.Marshal(filtered)
		if err != nil {
			return 0, 0, fmt.Errorf("queue: marshal filtered output_paths for row %d: %w", c.id, err)
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE work_queue
             SET output_paths = ?
             WHERE id = ?
               AND status IN ('pending', 'failed', 'deferred')`,
			string(newJSON), c.id,
		)
		if err != nil {
			return 0, 0, fmt.Errorf("queue: cancel update row %d: %w", c.id, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, 0, fmt.Errorf("queue: cancel update rows affected %d: %w", c.id, err)
		}
		if n == 1 {
			updated++
		}
	}
	return deleted, updated, nil
}

func keepSetForRow(ctx context.Context, tx *sql.Tx, workQueueID int64, libraryID int64) (map[string]struct{}, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT sr.outdir, sr.filename
         FROM scan_results sr
         JOIN work_queue_scan_results j ON j.scan_result_id = sr.id
         WHERE j.work_queue_id = ?
           AND sr.library_id != ?`,
		workQueueID, libraryID,
	)
	if err != nil {
		return nil, fmt.Errorf("queue: keep-set query row %d: %w", workQueueID, err)
	}
	defer func() { _ = rows.Close() }()

	keep := make(map[string]struct{})
	for rows.Next() {
		var outdir, filename string
		if err := rows.Scan(&outdir, &filename); err != nil {
			return nil, fmt.Errorf("queue: scan keep-set row %d: %w", workQueueID, err)
		}
		keep[outputPathKey(models.OutputPath{Outdir: outdir, Filename: filename})] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: keep-set rows %d: %w", workQueueID, err)
	}
	return keep, nil
}

func outputPathKey(p models.OutputPath) string {
	return p.Outdir + "\x00" + p.Filename
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanWorkItem(row rowScanner) (WorkItem, error) {
	var item WorkItem
	var nextAttemptAt, createdAt, updatedAt, outputPaths string
	var completedAt sql.NullString
	var scanResultID sql.NullInt64
	var detectInstrumental sql.NullBool
	var (
		instrumentalResult sql.NullInt64
		musicSum           sql.NullFloat64
		vocalPeak          sql.NullFloat64
		speechMean         sql.NullFloat64
		vocalClass         sql.NullString
		detectorVersion    sql.NullString
		wordTimingState    sql.NullString
		timingOutcome      sql.NullString
		gateComplete       sql.NullBool
	)
	err := row.Scan(
		&item.ID,
		&item.Inputs.Track.ArtistName,
		&item.Inputs.Track.TrackName,
		&item.Inputs.Track.AlbumName,
		&item.Inputs.Track.AlbumArtist,
		&item.Inputs.Outdir,
		&item.Inputs.Filename,
		&item.Inputs.SourcePath,
		&item.Status,
		&item.Priority,
		&item.Attempts,
		&item.MissCount,
		&item.ProvidersVersion,
		&detectInstrumental,
		&nextAttemptAt,
		&item.LastError,
		&createdAt,
		&updatedAt,
		&completedAt,
		&outputPaths,
		&scanResultID,
		&instrumentalResult,
		&musicSum,
		&vocalPeak,
		&speechMean,
		&vocalClass,
		&detectorVersion,
		&wordTimingState,
		&item.UpgradeQueued,
		&timingOutcome,
		&gateComplete,
		&item.Edition,
	)
	if err != nil {
		return WorkItem{}, err
	}
	if gateComplete.Valid {
		b := gateComplete.Bool
		item.DetectorGateComplete = &b
	}
	item.WordTimingState = wordTimingState.String
	item.TimingOutcome = timingOutcome.String
	if scanResultID.Valid {
		item.Inputs.ScanResultID = scanResultID.Int64
	}
	if detectInstrumental.Valid {
		b := detectInstrumental.Bool
		item.DetectInstrumental = &b
	}
	// Carry the stored detector telemetry only when present. Each column is
	// independently nullable, but SetInstrumentalResult / StampUnclassifiedMiss
	// always write instrumental_result together with the five score columns, so
	// in practice they are all present or all NULL (#582).
	if instrumentalResult.Valid {
		v := int(instrumentalResult.Int64)
		item.InstrumentalResult = &v
	}
	if musicSum.Valid {
		v := musicSum.Float64
		item.DetectorMusicSum = &v
	}
	if vocalPeak.Valid {
		v := vocalPeak.Float64
		item.DetectorVocalPeak = &v
	}
	if speechMean.Valid {
		v := speechMean.Float64
		item.DetectorSpeechMean = &v
	}
	if vocalClass.Valid {
		v := vocalClass.String
		item.DetectorVocalClass = &v
	}
	if detectorVersion.Valid {
		v := detectorVersion.String
		item.DetectorVersion = &v
	}
	item.NextAttemptAt, err = parseTime(nextAttemptAt)
	if err != nil {
		return WorkItem{}, err
	}
	item.CreatedAt, err = parseTime(createdAt)
	if err != nil {
		return WorkItem{}, err
	}
	item.UpdatedAt, err = parseTime(updatedAt)
	if err != nil {
		return WorkItem{}, err
	}
	if completedAt.Valid {
		t, err := parseTime(completedAt.String)
		if err != nil {
			return WorkItem{}, err
		}
		item.CompletedAt = &t
	}
	item.Inputs.OutputPaths, err = unmarshalOutputPaths(outputPaths, item.Inputs.Outdir, item.Inputs.Filename)
	if err != nil {
		return WorkItem{}, err
	}
	return item, nil
}

func marshalOutputPaths(inputs models.Inputs) (string, error) {
	paths := inputs.OutputPaths
	if len(paths) == 0 {
		paths = []models.OutputPath{{
			Outdir:   inputs.Outdir,
			Filename: inputs.Filename,
		}}
	}
	b, err := json.Marshal(paths)
	if err != nil {
		return "", fmt.Errorf("queue: marshal output paths: %w", err)
	}
	return string(b), nil
}

func unmarshalOutputPaths(s string, outdir string, filename string) ([]models.OutputPath, error) {
	if s == "" {
		return []models.OutputPath{{
			Outdir:   outdir,
			Filename: filename,
		}}, nil
	}
	var paths []models.OutputPath
	if err := json.Unmarshal([]byte(s), &paths); err != nil {
		return nil, fmt.Errorf("queue: unmarshal output paths: %w", err)
	}
	if len(paths) == 0 {
		paths = append(paths, models.OutputPath{Outdir: outdir, Filename: filename})
	}
	return paths, nil
}

func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(timeFormat, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse time %q: %w", s, err)
	}
	return t, nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(timeFormat)
}

func nullableID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

// nullableBool maps a tri-state *bool to a SQL value: nil -> NULL, else the bool.
// Used to stamp the per-item detect_instrumental decision (NULL = no decision).
func nullableBool(b *bool) any {
	if b == nil {
		return nil
	}
	return *b
}

func requireAffected(res sql.Result, op string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s rows affected: %w", op, err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// UnsettleInstrumental reverses SettleInstrumental for a row a TIGHTENED vocal
// gate now rejects: the settled instrumental verdict is stamped back to
// instrumental_result = 0 and the row returns to 'deferred' so the provider
// lanes retry it.
//
// The stored telemetry columns are deliberately PRESERVED. They are the
// evidence the re-decision was made from, and stamping 0 (rather than NULL)
// records the truthful state -- the detector did score this row, and under the
// current thresholds those scores say not-instrumental. NULL would claim the
// row was never classified and would send it back for a needless re-scan.
//
// scan_results is deliberately NOT reverted, which is the asymmetry with
// SettleInstrumental's 'done' writeback. The scan scheduler enqueues from
// scan_results WHERE status = 'pending' (scan.ListPendingByLibrary), so
// flipping it back would race the scheduler into enqueuing a DUPLICATE
// alongside the work_queue row this method just returned to 'deferred'. The
// work_queue row is the live work item; the scan result stays settled.
//
// priority returns to PriorityScan rather than sinking to PriorityMiss. Matching
// Defer looks like the obvious choice and is wrong here: PriorityMiss exists for
// rows that are LIKELY TO MISS AGAIN, and a reversed instrumental is the
// opposite -- a track with real vocals the detector wrongly suppressed, so it is
// unusually likely to resolve on the next attempt.
//
// The cost of getting this wrong is not theoretical. Dequeue randomizes within a
// priority tier, so sinking a bounded correction into a deferred pool an order of
// magnitude larger makes only (reversed / pool) of each draw a corrected row.
// Measured on a production reversal: 880 rows dropped into a 15,634-row pool at
// ~180 rows/hr drew ~10/hr, clearing half in 2.5 days and trailing to roughly
// three weeks, versus about five hours at PriorityScan. These rows do not starve
// fresh work -- they ARE the corrected work, and the set is finite.
//
// Guarded on status = 'done' AND instrumental_result = 1, so a row settled with
// real lyrics, a row a worker has claimed, or one already reversed is left
// alone rather than reopened. Returns whether the row was reverted.
//
// provider_lane IS CLEARED with the verdict. A reversal un-does the detector's
// completion, so leaving the lane behind means a deferred row keeps asserting
// that the detector completed it -- attribution for a completion that no longer
// exists. Measured on a live install as 43 such rows before this line existed.
//
// The lane predicate below is what makes that clear SAFE, and it is deliberately
// structural rather than left to the caller. `status='done' AND
// instrumental_result=1` does NOT establish detector ownership: a PROVIDER-
// completed row carrying instrumental_result=1 satisfies both, and wiping its
// lane would destroy correct history (a musixmatch-completed row later re-deferred
// for an --upgrade must keep its attribution). Today the only caller,
// instrumentalrecalib.Reverse, pre-filters via ListVocalGateConfirmations +
// detectorOwnedMarker -- but that is the CALLER's invariant, and a method that
// clears provenance should not depend on every future caller re-deriving it. The
// lane check enforces it here: a NULL lane is accepted because a detector settle
// predating the attribution fix legitimately has none.
func (q *DBQueue) UnsettleInstrumental(ctx context.Context, id int64) (bool, error) {
	res, err := q.db.ExecContext(ctx,
		`UPDATE work_queue
         SET instrumental_result = 0,
             outcome_type = NULL,
             provider_lane = NULL,
             upstream = NULL,
             status = 'deferred',
             completed_at = NULL,
             priority = ?,
             next_attempt_at = ?,
             refused_waits = 0,
             last_error = 'instrumental verdict reversed by a tightened vocal gate',
             failure_class = 'other',
             `+ClearWordRecheckQueued+`
         WHERE id = ?
           AND status = 'done'
           AND instrumental_result = 1
           AND (provider_lane IS NULL OR provider_lane = ?)`,
		PriorityScan, formatTime(q.now()), id, detectorbackfill.LaneName,
	)
	if err != nil {
		return false, fmt.Errorf("queue: unsettle instrumental: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: unsettle instrumental rows affected: %w", err)
	}
	return n > 0, nil
}

// ClearWordRecheckQueued is the ONE SET-clause fragment every reopen path uses
// to take a row out of word-recheck mode (#1039). A 'queued' row (#982) takes
// the worker's recheck path, which writes only a word-carrying result and
// settles linked scan_results to 'done' either way, so a row reopened for an
// ordinary fetch that kept 'queued' would be settled with nothing fetched.
// Only 'queued' changes: a served/absent verdict does not change which worker
// path runs, and the ordinary completion re-derives or clears it
// (worker.stampWordTiming). Generation and checked_at are left as they are,
// matching DeferWordRecheck's un-flip.
//
// Paths guarded on a status a recheck row never holds (Retry: 'failed';
// RecheckRetired: 'unavailable'; ResetInstrumental/UnsettleInstrumental:
// 'done') carry it too: the recheck path never calls Fail or RetireMiss today,
// but that is a worker-side invariant, and prune's retire deliberately writes
// 'done' over a 'queued' row (so the candidate predicate keeps excluding a gone
// source), so a database holds that shape.
const ClearWordRecheckQueued = `word_timing_state = CASE WHEN word_timing_state = 'queued' THEN NULL ELSE word_timing_state END`

// reopenWordRecheckForScan reopens the word-recheck row a scan-origin enqueue
// (inputs.FromScan, never merely a ScanResultID) collides with through
// ReopenDoneRowTx, so it carries no stale settle columns into the
// fetch (an outcome_type/lane left on a 'deferred' row makes it an
// instrumental-backfill candidate). No colliding recheck row is a no-op.
func reopenWordRecheckForScan(ctx context.Context, tx *sql.Tx, inputs models.Inputs, edition string, now time.Time) error {
	var id int64
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM work_queue WHERE artist_key = ? AND title_key = ? AND edition = ?
           AND status = 'deferred' AND word_timing_state = 'queued'`,
		normalize.NormalizeKey(inputs.Track.ArtistName), normalize.NormalizeKey(inputs.Track.TrackName), edition).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("queue: find word-recheck row for scan enqueue: %w", err)
	}
	if _, err := ReopenDoneRowTx(ctx, tx, id, now); err != nil {
		return err
	}
	return nil
}

// categoricalFileless is the SELECT expression for "this row records no
// sidecar and no hand protection (a hand edit or a manual mark)" (#972). Only
// the worker's fetch-time categorical settle and a quarantine/purge
// remediation leave outcome_type and sync_tier both NULL. A verdict the timing sweep stamps under on_categorical = off, or
// on a hand-edited row (#1226: judged, never remediated), keeps the file and
// its outcome_type; such a row is never reopened for another recording, which
// would strand that file with no row and carry its edit mark and tier along.
// It reads the row's record (outcome_type, sync_tier, the hand-edit stamp),
// not the disk, so a row whose record was cleared while a sidecar remained on
// disk still reads as fileless; tracked in #1366.
// The manual-mark term in notHandProtected is defense in depth: a marked row
// also fails outcome_type IS NULL, and ReopenDoneRowTx has its own guard, so
// no test isolates this arm.
const categoricalFileless = `(outcome_type IS NULL AND sync_tier IS NULL` + notHandProtected + `)`

// reopenCategoricalForScan reopens the 'done' + categorical row a scan-origin
// enqueue collides with when the scan judged the incoming file a different
// recording (#972, inputs.ReopenCategorical). The verdict spoke for the other
// recording only, so the row is reopened through ReopenDoneRowTx (verdict,
// lane and outcome cleared, refused_waits reset) plus timing_stamp_source, and
// the upsert that follows in the same transaction moves its paths to the
// incoming file with no worker claim able to land in between.
//
// The scan decided from a read made outside this transaction, so the row is
// judged again here. No categorical row any more, or one the upsert moves to
// the incoming file by itself (pending, failed or deferred, outside an upgrade
// trip), is an ordinary enqueue. A row that is still categorical but would
// keep its paths returns ErrCategoricalNotReopened instead: one a worker holds
// ('processing', stamped before Complete), a retired one ('unavailable'), one
// in an upgrade trip, a 'done' row prune retired over a queued word recheck (a
// parked recheck, 'deferred' + queued, never gets here: reopenWordRecheckForScan
// reopened it first, so it enqueues as usual), one that records a file or a
// hand edit (categoricalFileless), and one linked to a scan_result for a
// DIFFERENT file that is not done, since this trip's Complete would write that
// file done unfetched (a done link is not rewritten).
//
// KNOWN LIMIT of that last guard (#1366 tracks per-recording verdict state):
// when the other file is the judged recording itself and its scan_result is
// pending or processing and still linked, this recording is refused on every
// scan until that scan_result settles. The state arises after a forced
// --update/--upgrade scan and persists after a later provider-generation
// change. main does not fetch it in that state either.
func reopenCategoricalForScan(ctx context.Context, tx *sql.Tx, inputs models.Inputs, edition string, now time.Time) error {
	var (
		id                   int64
		status               string
		held, live, fileless bool
	)
	err := tx.QueryRowContext(ctx,
		`SELECT id, status,
                upgrade_queued = 1 OR COALESCE(word_timing_state, '') = 'queued',
                EXISTS (SELECT 1 FROM work_queue_scan_results j
                        JOIN scan_results sr ON sr.id = j.scan_result_id
                        WHERE j.work_queue_id = work_queue.id
                          AND sr.file_path <> ? AND sr.status <> 'done'),
                `+categoricalFileless+`
         FROM work_queue
         WHERE artist_key = ? AND title_key = ? AND edition = ? AND timing_outcome = 'categorical'`,
		inputs.SourcePath,
		normalize.NormalizeKey(inputs.Track.ArtistName), normalize.NormalizeKey(inputs.Track.TrackName), edition,
	).Scan(&id, &status, &held, &live, &fileless)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("queue: find categorical row for scan enqueue: %w", err)
	}
	if !held && (status == StatusPending || status == StatusFailed || status == StatusDeferred) {
		return nil
	}
	if held || live || !fileless || status != StatusDone {
		return ErrCategoricalNotReopened
	}
	reopened, err := ReopenDoneRowTx(ctx, tx, id, now)
	if err != nil {
		return err
	}
	if !reopened {
		// Unreachable after the status check above. Kept because ReopenDoneRowTx's
		// own WHERE decides what was written: carrying on after a no-op would link
		// the incoming file to a row that keeps its paths.
		return ErrCategoricalNotReopened
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE work_queue SET timing_stamp_source = NULL WHERE id = ?`, id); err != nil {
		return fmt.Errorf("queue: clear timing source of reopened row %d: %w", id, err)
	}
	return nil
}

// ReopenDoneRowTx reopens a 'done' work_queue row to 'pending' inside a
// caller-supplied transaction, clearing every settle-state column so the
// row carries no stale record of the fetch that will no longer be true once
// it re-runs: attempts, next_attempt_at, last_error, completed_at (the
// original reset shape, present since before this helper existed) PLUS
// provider_lane, upstream, outcome_type, outcome_detail, timing_outcome,
// overrun_magnitude, overrun_ratio and evaluated_at (added for #960).
//
// This is the shared reopen every "settle state must not survive a reopen"
// call site in this package converges on: ResetInstrumental and
// UnsettleInstrumental already clear the instrumental-specific columns
// inline (their own verdict IS the thing being reversed, so they keep that
// logic local), but a caller reopening a row for a reason UNRELATED to the
// detector -- identityrepair's re-key and merge paths are the first such
// callers -- must not leave a done-era outcome_type/timing_outcome/lane
// behind. That is precisely the stale-vs-NULL ambiguity #655 and #773 were
// filed to remove: a NULL outcome_type must mean "not yet evaluated" or "a
// remediation removed the sidecar" (#1130, as the worker's categorical path
// does), never "evaluated once, under a since-corrected identity, and never
// touched again".
//
// Guarded on status = 'done', so calling this on a row in any other status
// is a safe no-op (returns false, nil) rather than fabricating a status --
// mirroring mergeQueueRows' existing invariant that a work_queue row's
// status is never invented, only ever moved along its real lifecycle.
// Deliberately excludes 'unavailable': that status already means "exhausted
// its miss budget, revive only via RecheckRetired" (#477), and reopening it
// here would silently grant it a second attempt outside that designed path.
// A caller that also wants to touch an 'unavailable' row's identity (as
// identityrepair does) updates the identity columns separately and leaves
// this helper's guard alone to keep the row retired.
//
// priority and next_attempt_at are NOT reset to a scan-priority "run me
// now" the way ResetInstrumental's does -- the caller may not want the row
// to jump the queue, and #960's callers do not need it to: the corrected
// identity re-enters ordinary dequeue eligibility, not an urgent recheck.
// next_attempt_at is cleared to the zero-backoff sentinel so no residual
// backoff timer blocks it.
//
// refused_waits (#950) is reset too. Every queue-package settle already zeroes
// it, but prune's retireUnresolvable writes 'done' directly, so a settled row
// can still carry a spent budget. The REOPEN side is therefore what guarantees
// a fresh one, and every reopen path clears it: this helper, RecheckRetired,
// ResetInstrumental and UnsettleInstrumental.
//
// A word-recheck row (#982: 'deferred' with word_timing_state = 'queued') is a
// settled 'done' row parked for the worker, so it is reopened too, and leaves
// recheck mode (ClearWordRecheckQueued, #1039). Kept in recheck mode, a row
// whose identity was just corrected would never be re-fetched under it: a
// recheck that finds no words settles it back to 'done' with the wrong-identity
// .lrc still in place. Its priority goes back to PriorityScan: the flip's
// PriorityMiss marks a parked recheck, not a miss, and would park the refetch
// behind all fresh work. A PriorityRetry or PriorityUpgrade left on a 'done' row
// by failures before it completed, or by a settled upgrade trip, goes back to
// PriorityScan too: a reopen is a corrected refetch, not a retry or a trip
// (#1810).
func ReopenDoneRowTx(ctx context.Context, tx *sql.Tx, id int64, now time.Time) (bool, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE work_queue
         SET status = 'pending',
             priority = CASE WHEN status = 'deferred' OR priority IN (?, ?) THEN ? ELSE priority END,
             attempts = 0,
             next_attempt_at = ?,
             last_error = '',
             completed_at = NULL,
             provider_lane = NULL,
             upstream = NULL,
             outcome_type = NULL,
             outcome_detail = NULL,
             timing_outcome = NULL,
             overrun_magnitude = NULL,
             overrun_ratio = NULL,
             evaluated_at = NULL,
             refused_waits = 0,
             source_gone_at = NULL,
             `+ClearWordRecheckQueued+`
         WHERE id = ? AND (status = 'done' OR (status = 'deferred' AND word_timing_state = 'queued'))
           AND manual_instrumental_at IS NULL`,
		PriorityRetry, PriorityUpgrade, PriorityScan, formatTime(now), id,
	)
	if err != nil {
		return false, fmt.Errorf("queue: reopen done row %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("queue: reopen done row %d rows affected: %w", id, err)
	}
	return n > 0, nil
}
