package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sydlexius/canticle/internal/backoff"
	"github.com/sydlexius/canticle/internal/circuit"
	"github.com/sydlexius/canticle/internal/detector"
	"github.com/sydlexius/canticle/internal/lyrics"
	"github.com/sydlexius/canticle/internal/models"
	"github.com/sydlexius/canticle/internal/musixmatch"
	"github.com/sydlexius/canticle/internal/normalize"
	"github.com/sydlexius/canticle/internal/orchestrator"
	"github.com/sydlexius/canticle/internal/pathutil"
	"github.com/sydlexius/canticle/internal/providers"
	"github.com/sydlexius/canticle/internal/prune"
	"github.com/sydlexius/canticle/internal/queue"
	"github.com/sydlexius/canticle/internal/respdrift"
	"github.com/sydlexius/canticle/internal/scanner"
	"github.com/sydlexius/canticle/internal/timing"
	"github.com/sydlexius/canticle/internal/verification"
	"github.com/sydlexius/canticle/internal/version"
)

// Queue provides durable worker queue operations.
type Queue interface {
	Dequeue(ctx context.Context) (queue.WorkItem, error)
	Complete(ctx context.Context, id int64) error
	Fail(ctx context.Context, id int64, cause error) (queue.WorkItem, error)
	Defer(ctx context.Context, id int64, retryAfter time.Duration, cause error) (queue.WorkItem, error)
	Release(ctx context.Context, id int64) error
	// ReleaseUntil is Release with a wait: the row returns to its prior status
	// but is not ready until retryAfter has passed. No attempt is charged.
	ReleaseUntil(ctx context.Context, id int64, retryAfter time.Duration) error
	// DeferRefused parks a processing row whose only result was timing-refused
	// while a lane did not answer (#950), bounded by maxWaits on the row's own
	// refused_waits counter. deferred=false with a nil error means the budget is
	// spent and NOTHING changed: the caller settles the row as it otherwise would.
	DeferRefused(ctx context.Context, id int64, retryAfter time.Duration, maxWaits int, cause string) (deferred bool, err error)
	// RetireMiss permanently closes a processing row that has exceeded the
	// max-miss-attempts cap. It sets work_queue.status='unavailable' (#477) with
	// last_error='miss limit reached', and every linked scan_results row to
	// 'done', marking the track as terminal. The scan layer will show the track
	// as done (not pending) so it is not mistaken for an in-flight item.
	RetireMiss(ctx context.Context, id int64) (queue.WorkItem, error)
	// SettleGoneUpgradeTrip settles an upgrade trip whose source file is proven
	// gone: the first sighting marks it and settles the trip as an answered miss,
	// a later one (mark older than confirmAfter) retires the row (#1597).
	SettleGoneUpgradeTrip(ctx context.Context, id int64, confirmAfter time.Duration) (queue.GoneOutcome, error)
	// FailGoneSource is the same for an ordinary claim: the first sighting fails
	// the row and marks it, a later one retires it (#1720).
	FailGoneSource(ctx context.Context, id int64, confirmAfter time.Duration) (queue.GoneOutcome, error)
	// ClearSourceGone drops a pending source-gone sighting (the file is back).
	ClearSourceGone(ctx context.Context, id int64) error
	// SetInstrumentalResult stamps the audio-detection outcome and telemetry onto
	// a work_queue row. result=1 means instrumental confirmed; result=0 means not
	// instrumental. tel carries the five score fields written atomically with
	// instrumental_result. Call before Complete while the row is still in
	// processing status.
	SetInstrumentalResult(ctx context.Context, id int64, result int, tel queue.InstrumentalTelemetry) error
	// SetOutcomeType records what was actually written for a completed row
	// ("synced" | "unsynced" | "instrumental"), so reports classify by the real
	// outcome instead of the enqueue-time output_paths filename, which is always
	// the planned .lrc and never updated at completion (#379). Call before
	// Complete while the row is still in processing status; an empty type is a
	// no-op (the row keeps NULL outcome_type, classified as "unknown").
	SetOutcomeType(ctx context.Context, id int64, outcomeType string) error
	// SetProviderLane stamps the winning provider lane name and its upstream
	// licensor (lyrics.RecordedUpstream of the same result) onto a work_queue row
	// in one statement, for per-track provenance. Call at completion time before
	// Complete so the row permanently records which provider served it. An empty
	// lane is a no-op; an empty upstream clears one that a prior attempt left.
	//
	// NOT used for a detector-sourced instrumental settle: that goes through
	// SettleInstrumental, which stamps the lane inside the settle transaction. This
	// remains the path for a PROVIDER hit, where the lane is one of several and the
	// completion is the ordinary multi-step one.
	SetProviderLane(ctx context.Context, id int64, lane, upstream string) error
	// ClearProviderLane drops a processing row's lane, for a completion served
	// from a laneless cache entry (#1207).
	ClearProviderLane(ctx context.Context, id int64) error
	// SettleInstrumental records a detector-sourced instrumental verdict and
	// completes the row in ONE transaction (telemetry, instrumental_result=1,
	// outcome_type, provider_lane, status, scan_results writeback). It is shared
	// with the offline backfills so a detector settle has exactly one definition;
	// OwnedByWorker guards on 'processing', the status Dequeue left the row in.
	SettleInstrumental(ctx context.Context, id int64, tel queue.InstrumentalTelemetry, owner queue.RowOwnership) (queue.SettleOutcome, error)
	// SettleGuardRejected records that the language/script guard refused the
	// fetched lyric and completes the row in ONE transaction (outcome_type,
	// status, scan_results writeback), guarding on 'processing' (#655).
	//
	// Atomic rather than a stamp-then-Complete pair: a dropped stamp followed by a
	// successful Complete would leave the row `done` with a NULL outcome_type,
	// which IS the defect #655 exists to fix. A settle that can lose its own label
	// is not a fix.
	// reason carries the guard's own verdict string, stored so the row records WHY
	// it settled with nothing written (#773) rather than only that it was
	// rejected. Empty means "no reason recorded" and stores NULL.
	SettleGuardRejected(ctx context.Context, id int64, reason string) (queue.SettleOutcome, error)
	// SettleBlocked completes a row whose only results were blocked by the
	// operator, in ONE statement (outcome_type='blocked'; no counter moves, #1395).
	SettleBlocked(ctx context.Context, id int64) (queue.SettleOutcome, error)
	// SetCompletionProvenance stamps the identifiers and writer version the row was
	// settled with, so an outcome that writes no tag block -- an unsynced .txt above
	// all -- still records what produced it (#620). Call before Complete while the
	// row is still in processing status; a wholly empty provenance is a no-op.
	SetCompletionProvenance(ctx context.Context, id int64, prov queue.CompletionProvenance) error
	// SetTimingOutcome records how the row's synced lyric compared against the
	// audio duration (#440), for observability and as the sweep watermark. Call
	// before Complete while the row is still in processing status; an empty
	// outcome is a no-op. It records a verdict only -- it never changes what was
	// written (that guard is #439).
	SetTimingOutcome(ctx context.Context, id int64, rec queue.TimingRecord) error
	// SettleWordRecheck settles a processing word-recheck row (#982) done with
	// its verdict and generation in one statement; sql.ErrNoRows means the row
	// is no longer a processing recheck row.
	SettleWordRecheck(ctx context.Context, id int64, state string, generation int64) error
	// DeferWordRecheck re-parks an unanswered word-recheck row after retryAfter,
	// still 'queued', touching no miss or failure counter; past maxWaits it
	// un-flips the row to done with no verdict and reports released.
	DeferWordRecheck(ctx context.Context, id int64, retryAfter time.Duration, maxWaits int, cause string, class queue.FailureClass) (bool, error)
	// RetryWordRecheckWrite re-parks a recheck row after a post-write
	// bookkeeping failure (#1086), without spending DeferWordRecheck's
	// refused_waits budget: status='deferred' + word_timing_state='queued' only.
	RetryWordRecheckWrite(ctx context.Context, id int64, retryAfter time.Duration, cause string) error
	// SetWordTimingState stamps an ordinary completion's word verdict (served or
	// absent) and generation (#982 slice 4); zero checkedAt means now.
	SetWordTimingState(ctx context.Context, id int64, state string, generation int64, checkedAt time.Time) error
	// ClearWordTimingState drops a prior served/absent verdict; 'queued' is kept.
	ClearWordTimingState(ctx context.Context, id int64) error
	// SetSyncTier records a completion's on-disk sync tier (#1075): 'word',
	// 'line', 'unsynced', or "" to clear it.
	SetSyncTier(ctx context.Context, id int64, tier string) error
	// SettleUpgradeTrip settles a processing upgrade re-fetch (#553) that
	// landed nothing back to done, file record untouched; false means the row
	// is not an upgrade trip. answered: the lanes answered, so a mis_synced
	// row's one provider pass is recorded (#1120).
	SettleUpgradeTrip(ctx context.Context, id int64, answered bool) (bool, error)
	// SettleStuckUpgradeTrip settles a trip whose Complete failed to the attempt
	// cap (#1119): records the lane answer and, when landed, a fresh completed_at.
	SettleStuckUpgradeTrip(ctx context.Context, id int64, landed bool) (bool, error)
}

// ProviderRecorder records per-lane provider outcome counters. A nil
// ProviderRecorder is valid and treated as a no-op; recording failures are
// logged at Warn and do not affect the processing outcome.
type ProviderRecorder interface {
	RecordProviderHit(ctx context.Context, lane string) error
	RecordProviderMiss(ctx context.Context, lane string) error
	// RecordLaneAttempts persists the per-track, per-lane hit/miss attribution for
	// one work_queue row so a TRUE per-track hit-rate can be derived (issue #282),
	// distinct from the attempt-weighted RecordProviderHit/Miss aggregate. An empty
	// slice is a no-op.
	RecordLaneAttempts(ctx context.Context, queueID int64, attempts []models.LaneAttempt) error
}

// SourceEventRecorder receives the per-day, per-lane counters (#1301): hit/miss
// beside provider_outcomes and the delivered type where a result lands. The
// timestamp comes from the worker's clock. Nil is a no-op; failures are logged
// and never fatal.
type SourceEventRecorder interface {
	RecordSourceEvent(ctx context.Context, at time.Time, lane, event string) error
}

// ScriptGuard rejects lyric results whose body is dominated by scripts outside
// a configured allowlist. A nil guard, or one whose Enabled reports false,
// imposes no filtering. See internal/langguard for the concrete implementation.
type ScriptGuard interface {
	Accept(models.Song) (bool, string)
	Enabled() bool
}

// Cache provides lyrics cache operations.
type Cache interface {
	// Lookup returns cached lyrics for (artist, title, durationBucket).
	// Use durationBucket=0 when the recording duration is unknown.
	Lookup(ctx context.Context, artist, title string, durationBucket int) (string, error)
	// LookupAccepted behaves like Lookup, but a found row is only served when
	// accept(lyrics) reports true; otherwise it reads as sql.ErrNoRows and is
	// not counted as a served hit (#952). See cache.CacheRepo.LookupAccepted.
	LookupAccepted(ctx context.Context, artist, title string, durationBucket int, accept func(lyrics string) bool) (string, error)
	Store(ctx context.Context, artist, title string, durationBucket int, lyrics string) error
}

// defaultCircuitOpenDuration is the fallback window applied when no value
// is configured via SetCircuitOpenDuration. Mirrors the config default so
// non-server callers (tests, ad-hoc CLI runs) get sensible behavior.
const defaultCircuitOpenDuration = 30 * time.Minute

// defaultCircuitBackoffBase is the trip-1 circuit window when no value is
// configured via SetCircuitBackoff. The window ramps geometrically from this
// base up to circuitOpenDuration (the cap) across consecutive throttle trips.
const defaultCircuitBackoffBase = 60 * time.Second

// escalationThreshold is the number of consecutive circuit trips (with zero
// intervening provider successes, after at least one earlier success) after
// which the throttle log escalates from Info back to a Warn that the token,
// valid earlier this session, may now have expired.
const escalationThreshold = 5

// MetadataReader re-reads the recording disambiguators (duration, ISRC, album)
// from an audio file at fetch time. It defaults to scanner.ReadAudioMetadata and
// is injectable so worker tests exercise the refresh without binary audio
// fixtures, following the seam precedent of realign's readProv and
// identityrepair's IdentityReader.
type MetadataReader func(path string) (scanner.AudioMetadata, error)

// MetadataCache serves the fetch-time recording disambiguators from
// audio_metadata instead of re-opening the audio file (#712). A nil cache
// disables the feature and every item reads from disk, the pre-#712 behavior.
//
// WHY THIS IS WORTH A SEAM. The fetch-time read exists to avoid pasting lyrics
// onto the wrong track, so it cannot simply be removed -- but it re-derives tags
// the metadata index already holds. Measured on the reference library, 20,303 of
// 20,964 deferred queue rows (96.8%) already have a current row here, so nearly
// every item in a queue drain was opening a file to learn what SQLite could have
// answered. That is one array read per queued row, indefinitely, on disks the
// rest of the system works to keep spun down.
//
// Facts takes the CURRENT (mtimeNano, size) and returns found=false unless the
// row still matches them, which is what preserves the identity guarantee: a
// re-encoded or retagged file misses and the caller reads from disk.
//
// Record stores the full tag read of a file the cache missed on, so the next
// attempt on the same row is a hit instead of another open (#1576). It replaces
// every column of the row, so it is only ever handed a complete
// scanner.ReadAudioFacts result, stamped with the (mtime, size) of the handle
// that was read.
type MetadataCache interface {
	Facts(ctx context.Context, path string, mtimeNano, size int64) (scanner.AudioFacts, bool, error)
	Record(ctx context.Context, path string, facts scanner.AudioFacts) error
}

// factsReader reads every tag fact of an audio file from one open handle. It is
// scanner.ReadAudioFacts in production and a field so tests can count opens.
type factsReader func(path string) (scanner.AudioFacts, error)

// DurationStore banks the exact audio duration the fetch path already re-read
// from disk, so the revalidation path (#441) does not have to open the file
// again. A nil store disables the feature.
//
// Declared here rather than reused from internal/scanner's identical interface
// because the worker is the consumer: it declares the narrow interface it
// needs rather than depending on a producer package's type for a shape this
// small. Both are satisfied by *audiodur.Store.
type DurationStore interface {
	// Record caches seconds as the duration of path at the given mtime and size.
	// mtimeNano is ModTime().UnixNano().
	Record(ctx context.Context, path string, mtimeNano, size int64, seconds int) error
}

// Worker consumes queued lyrics work one item at a time. The scan_results
// writeback for successful completions is handled atomically inside
// queue.DBQueue.Complete, so the worker has no separate ledger dependency.
//
// Worker is intentionally single-goroutine: per-provider concurrency is the
// architectural model (see docs/ARCHITECTURE.md). RunOnce must not be invoked
// concurrently against the same Worker. The circuit-breaker state lives in the
// concurrency-safe internal/circuit.Breaker, so it is already safe for the
// per-provider concurrency that motivated the extraction.
type Worker struct {
	queue Queue
	cache Cache
	// readMetadata re-reads recording disambiguators from the item's source file
	// at fetch time. work_queue persists neither duration nor ISRC (#584), so
	// without this the provider query degrades to artist plus title and Musixmatch
	// answers with its default recording, which writes a live or remastered cut's
	// lyrics onto a studio track. Defaults to scanner.ReadAudioMetadata.
	readMetadata MetadataReader
	// readFacts is the full tag read behind a metadata-cache miss, kept so the
	// miss can bank the whole row (#1576). Nil when SetMetadataReader replaced
	// the reader: a caller-supplied reader returns three of the cached columns,
	// and a row recorded from those would blank the rest, so nothing is banked.
	readFacts factsReader
	// metaCache, when set, answers the fetch-time metadata read from
	// audio_metadata so the item's audio file is never opened (#712). A miss or
	// any error falls through to readMetadata. Nil disables it.
	metaCache MetadataCache
	// statFile resolves a path's current (mtimeNano, size) so a cached row can be
	// validated against the file on disk. Injectable purely so tests can drive the
	// cache path without real files; production uses os.Stat.
	statFile func(path string) (mtimeNano, size int64, err error)
	// durations, when set, banks the duration refreshRecordingIdentity re-read
	// from disk, so the revalidation path (#441) does not re-open the file. Nil
	// disables it.
	durations DurationStore
	// enrichRecordingDefault mirrors config.Enrichment.Enabled. When false the
	// operator has opted out of reading ISRC and duration, and a scan leaves them
	// empty, so the fetch-time refresh is skipped too and serve mode sends exactly
	// what the CLI would. Global default only: the worker holds no library context,
	// so per-library enrichment overrides are not resolved here. Set via
	// SetRecordingEnrichmentDefault.
	enrichRecordingDefault bool
	// orch dispatches the lyrics lookup across one or more provider lanes. With a
	// single Musixmatch lane (the only deployment today) it is a behavior-
	// preserving pass-through of the prior single-fetch path. The lane owns the
	// circuit interaction (open gate, half-open probe, trip, success/benign-miss
	// reset, throttle classification and logging); the worker maps the
	// orchestrator's outcome onto its queue side-effects.
	//
	// orchMu guards the orch pointer: rebuildOrchestrator swaps it while the
	// /metrics scrape goroutine reads it through LaneHealth. Every read goes
	// through currentOrch; never capture the pointer.
	orch   *orchestrator.Orchestrator
	orchMu sync.RWMutex
	// lane is the primary (Musixmatch) lane held by orch. The worker keeps a
	// direct reference so the throttle queue side-effects (release, stale-failure
	// reset) can read the primary lane's breaker outcome; it shares w.circuit.
	lane *orchestrator.Lane
	// lanes holds every lane the orchestrator dispatches over, primary first, each
	// with its own independent circuit.Breaker (never a shared pool). The circuit
	// config setters and the RunOnce idle gate fan out across all of them, and a
	// fallback lane is appended by SetFallbackProviders.
	lanes  []*orchestrator.Lane
	writer lyrics.Writer
	// healer answers the library-root and missing-output-directory checks
	// (#1430). Nil disables both.
	healer                OutputHealer
	rootCache             map[string]rootAnswer
	rootList              []string // cached library roots; nil until loaded
	rootListAt            time.Time
	rootAlias             map[string]string // configured root -> last successfully resolved spelling
	rootSpellings         []string          // configured roots plus their aliases, for matching
	spellingOwner         map[string]string // alias -> the configured root it stands for
	offlineNotes          map[string]*offlineNote
	verifier              verification.Verifier
	verifyBelowConfidence float64
	// audioDetector, when non-nil, is invoked on provider misses to detect
	// instrumental tracks via an external AudioSet classifier sidecar. It is built
	// whenever a classifier URL is configured (decoupled from the global enable
	// flag) so per-library detection works even with the global default off. Errors
	// from it are non-fatal (the miss path continues normally). Set via
	// EnableAudioDetector.
	audioDetector detector.Detector
	// detectorMemo is the typed handle on the memoizing wrapper installed around
	// audioDetector by EnableAudioDetector (audioDetector points at the same
	// object). It is how RunOnce primes each item's stored scores before dispatch
	// and reads back whether the last detection ran live inference. nil when no
	// detector is configured. Single-goroutine worker contract makes the memo's
	// per-item prime/last state safe (one item processed at a time). (#582)
	detectorMemo *memoDetector
	// detectInstrumentalDefault is the global config default for instrumental
	// detection, used to resolve work items whose per-item decision is nil (NULL in
	// the DB, e.g. pre-existing rows). Set via SetInstrumentalDetectionDefault.
	detectInstrumentalDefault bool
	// scriptGuard, when non-nil and Enabled, rejects fetched lyrics whose script
	// mix falls outside the configured allowlist. Named scriptGuard (not guard)
	// to avoid colliding with the guardReject helper. Default nil (no guard).
	scriptGuard ScriptGuard
	// blocks, when non-nil, is the lyric-block check (#1394) fed to every
	// orchestrator this worker builds and to the cache accept predicate. Nil
	// (the default) means no blocking.
	blocks lyrics.BlockChecker
	// providerRecorder, when non-nil, receives per-lane hit and miss events so the
	// /metrics endpoint can report mxlrcgo_provider_hits_total{lane} and
	// mxlrcgo_provider_misses_total{lane}. Errors from it are non-fatal (logged at
	// Warn). Nil means no recording (safe no-op). Set via SetProviderRecorder.
	providerRecorder    ProviderRecorder
	sourceEvents        SourceEventRecorder
	consecutiveFailures int
	// lastItemContactedProvider reports whether the most recently processed item
	// issued an outbound provider request. The run loop reads it to decide
	// whether to spend the provider-request pacing budget on that item (#534).
	//
	// It is a field rather than a RunOnce return value because RunOnce has many
	// exit paths and the pause is applied by run(); threading a second value
	// through every path would be noisier than resetting one flag per iteration.
	// It is reset at the top of RunOnce so a prior item's attribution can never
	// leak into the next one's pacing decision.
	lastItemContactedProvider bool
	// last* record the most recent hard failure so the backoff WARN can name the
	// track it is throttling on (the failure cause is logged separately, but the
	// periodic backoff line otherwise carried no identity).
	lastFailID     int64
	lastFailArtist string
	lastFailTrack  string
	baseBackoff    time.Duration
	maxBackoff     time.Duration
	sleep          func(context.Context, time.Duration)
	now            func() time.Time
	// circuit is the concurrency-safe breaker that owns the throttle/half-open
	// state and the geometric backoff ramp. It is driven through Allow / Trip /
	// TripRenewal / RecordSuccess / RecordBenignMiss / EverSucceeded so the
	// worker carries no breaker state of its own. See internal/circuit.
	circuit *circuit.Breaker
	// circuitBackoffBase and circuitOpenDuration mirror the breaker window
	// parameters last set via SetCircuitBackoff / SetCircuitOpenDuration so a
	// fallback lane added later (SetFallbackProviders) gets a breaker configured
	// to match the primary, regardless of setter ordering.
	circuitBackoffBase  time.Duration
	circuitOpenDuration time.Duration
	missBackoffBase     time.Duration
	missBackoffCap      time.Duration
	maxMissAttempts     int
	// providersVersion is the current providers generation (providers.Generation
	// over the active set). When non-zero and a dequeued item's stored
	// ProvidersVersion differs, the cache is bypassed so the result is revalidated
	// against the current provider set. 0 means "not configured" (cache always
	// honored), preserving single-provider behavior. It is also written with each
	// verdict a pass that asked the lanes records (verdictGeneration, #825).
	providersVersion int
	// mode is the orchestrator dispatch strategy (orchestrator.ModeOrdered or
	// ModeParallel). raceWait is the parallel-mode synced-upgrade window. Both are
	// applied to the orchestrator on every (re)build so setter ordering does not
	// matter. Defaults: ordered, orchestrator.DefaultRaceWait.
	mode     string
	raceWait time.Duration
	// detectorOrdering selects whether the detector lane (when audioDetector is
	// non-nil) is inserted first ("front") or last (any other value, e.g. the
	// default "demoted") among the dispatch lanes. Set via SetDetectorOrdering;
	// applied on every rebuildOrchestrator call. A nil audioDetector means no
	// detector lane is inserted regardless of this value - the detector stays
	// opt-in.
	detectorOrdering string
	// titleRule is the instrumental title rule's switch (SetTitleRule, #1468).
	titleRule bool
	// titleRuleWeak adds the Weak tier (SetTitleRuleWeak, #1471).
	titleRuleWeak bool
	// detectorLane is the detector lane actually installed by the most recent
	// rebuildOrchestrator, or nil when none was (no audioDetector). It is
	// kept here ONLY so the pre-dequeue availability gate can
	// consult the same live breaker the orchestrator uses; it is deliberately
	// NOT part of w.lanes, which tracks provider lanes exclusively and which the
	// circuit-config setters fan out across.
	detectorLane *orchestrator.Lane
	// detectorBreaker is the detector lane's circuit breaker, held on the worker
	// so it OUTLIVES any single rebuildOrchestrator call (#531). The lane itself
	// is rebuilt freely; its breaker must not be, or a tripped detector would be
	// silently reopened. It is deliberately separate from w.lanes, which the
	// circuit-config setters fan out across -- the detector's breaker is
	// independent, so tripping it never pauses a provider lane and vice versa.
	detectorBreaker *circuit.Breaker
}

// errIdle marks a RunOnce outcome that unwinds the run loop without recording a
// failure. Every idle sentinel below wraps it, so the loop can decide "stop and
// idle" with a single errors.Is while still reporting *why* it idled: the causes
// are not interchangeable. An empty queue means there is no work; the others mean
// there is work we cannot currently do, which is close to the opposite.
var errIdle = errors.New("worker idle")

// errQueueEmpty means the queue holds no item ready to dequeue.
var errQueueEmpty = fmt.Errorf("%w: queue empty", errIdle)

// errLanesUnavailable means every available lane's breaker is open, so no lane
// was consulted. Ready work may be waiting; we simply cannot ask anyone about it.
var errLanesUnavailable = fmt.Errorf("%w: all lanes unavailable", errIdle)

// errThrottled means a lane reported a throttle / auth / renewal signal and the
// item was released back to the queue untouched.
var errThrottled = fmt.Errorf("%w: provider throttled", errIdle)

// logIdle reports why the run loop is unwinding. The blocked causes stay at DEBUG
// deliberately: the loop polls every few seconds, so a per-tick WARN would flood a
// log for hours, and the transition into the blocked state is already reported at
// WARN by the lane ("lane circuit opened" / "provider throttling"). What was
// missing was not severity but honesty -- a blocked queue previously reported
// itself as an empty one, which is what makes a livelocked worker read as idle.
func logIdle(err error) {
	switch {
	case errors.Is(err, errLanesUnavailable):
		slog.Debug("worker poll: all lanes unavailable; work may be ready but no lane can be consulted")
	case errors.Is(err, errThrottled):
		slog.Debug("worker poll: provider throttled; item released back to the queue")
	case errors.Is(err, errQueueEmpty):
		slog.Debug("worker poll: queue empty")
	default:
		// A future idle sentinel with no case above. Report it verbatim rather than
		// falling through to "queue empty": defaulting an unknown cause to the
		// empty-queue message is precisely the lie this function exists to remove,
		// and it would reintroduce it silently. Unhelpful beats false.
		slog.Debug("worker poll: idle", "reason", err)
	}
}

// laneName reports the lane name to stamp for the worker's primary fetcher.
//
// A fetcher that carries its own provider identity (every serve-mode fetcher,
// since commands.selectedProvider resolves a providers.LyricsProvider from
// providers.primary) names its own lane. A bare musixmatch.Fetcher has no
// identity to ask, so it keeps the historical Musixmatch name: that is fetch
// mode and the worker tests, both of which inject a raw Musixmatch client.
//
// An identity-carrying fetcher whose name is empty also falls back rather than
// stamping "". A blank lane name is not a harmless default: RecordLaneAttempts
// and SetProviderLane both SKIP an empty lane, so the row would silently lose
// its attribution entirely instead of being merely wrong. Preferring a
// possibly-wrong name over no name at all keeps the row auditable, and no
// in-tree provider constructs itself with an empty name.
func laneName(fetcher musixmatch.Fetcher) string {
	named, ok := fetcher.(providers.LyricsProvider)
	if !ok {
		return providers.Musixmatch
	}
	if n := providers.NormalizeName(named.Name()); n != "" {
		return n
	}
	return providers.Musixmatch
}

// driftThreshold is how many CONSECUTIVE DISTINCT queries must return the same
// track identity before the lane reports a non-discriminating provider (#839).
//
// Five is a coincidence margin, and it is NOT what makes the detector safe. An
// earlier version of this comment argued that a healthy catalog answering five
// different questions with one answer "is not something that happens"; a
// pre-push review reproduced exactly that, at run 5, with no fault present --
// five edition variants of one recording (remaster, live, punctuation) that the
// provider correctly canonicalized to a single credited track (#839).
//
// What actually prevents that false positive is the RELATEDNESS gate in
// respdrift: a canonicalized variant stays close to what was asked, while a
// canned unrelated track does not, and only unrelated answers count toward the
// run. The threshold is the margin on top of that test, not a substitute for
// it. Raising this number alone would not make the detector safer; it would
// only make a real fault (musixmatch serving ONE fixed track for every query on
// 2026-09-04, #838) take longer to surface.
//
// It is NOT the petitlyrics ZeroResultThreshold of 20, and the difference is
// the point: that one counts responses carrying NOTHING, where an obscure
// catalog genuinely can produce a long miss run (#767 measured exactly that
// false positive). This counts responses carrying the same UNRELATED thing.
const driftThreshold = 5

// withDriftDetection opts a provider lane into response-drift detection.
// Shared by both lane-construction sites so a new lane cannot be added with the
// detection silently missing -- the defect this whole feature exists to catch is
// a fault nobody notices, and unwired detection is that same defect one level up.
func withDriftDetection(lane *orchestrator.Lane) *orchestrator.Lane {
	return lane.WithResponseDrift(respdrift.New(driftThreshold), func(name, run string) {
		// WARN, not a breaker trip: the provider IS answering, just not
		// discriminating, and #838 deliberately classifies the resulting
		// mismatch as a benign miss so it cannot ratchet the pacer or retire
		// rows. Escalation needs evidence this detector has not yet produced.
		//
		// The report carries the lane and the run length only. The identity that
		// repeated is a track title from the user's library and must never reach
		// a log line.
		slog.Warn("provider returned the same track for consecutive distinct queries; "+
			"it may have stopped discriminating between requests",
			"lane", name, "consecutive_distinct_queries", run)
	})
}

// New creates a queue consumer worker.
func New(q Queue, c Cache, fetcher musixmatch.Fetcher, writer lyrics.Writer) *Worker {
	now := time.Now
	cb := circuit.New(defaultCircuitBackoffBase, defaultCircuitOpenDuration)
	cb.SetClock(now)
	// Wrap the injected fetcher as the primary lane sharing this breaker, and
	// build an ordered orchestrator over it. With one lane this is a
	// pass-through; the lane owns the circuit interaction the worker previously
	// drove inline. orchestrator.New only errors on an unknown mode, and
	// ModeOrdered is a constant, so the error is impossible here.
	//
	// The lane takes the fetcher's OWN identity when it carries one, and only
	// falls back to Musixmatch for a bare musixmatch.Fetcher (fetch mode, and
	// tests, which inject a client with no provider identity). Hardcoding the
	// name here was a misattribution bug: serve mode passes a
	// providers.LyricsProvider resolved from providers.primary, so a
	// PetitLyrics-primary deployment had every result stamped
	// provider_lane='musixmatch' -- in work_queue, in lane_attempts, and in the
	// UI credit that #600 gates on. The name is not cosmetic: it is the
	// attribution shown to users and the key every per-lane metric groups by.
	//
	// This is the same defect class already fixed for the UI credit in
	// musixmatchIsServing (internal/commands), at the second site that fix did
	// not reach. SetFallbackProviders already names its lanes from the
	// provider's own identity, so this makes the primary lane consistent with
	// the fallbacks rather than inventing a new convention.
	lane := withDriftDetection(orchestrator.NewProviderLane(providers.New(laneName(fetcher), fetcher), cb))
	orch, _ := orchestrator.New(orchestrator.ModeOrdered, lane)
	return &Worker{
		queue:                 q,
		cache:                 c,
		orch:                  orch,
		lane:                  lane,
		lanes:                 []*orchestrator.Lane{lane},
		writer:                writer,
		verifyBelowConfidence: 0.85,
		// Default to the scanner reader with enrichment on, matching
		// config.Enrichment.Enabled's own default, so a caller that never calls the
		// setters still gets fetch-mode parity rather than a silently disabled fix.
		readMetadata:           scanner.ReadAudioMetadata,
		readFacts:              scanner.ReadAudioFacts,
		statFile:               statFileIdentity,
		enrichRecordingDefault: true,
		baseBackoff:            backoff.DefaultBase,
		maxBackoff:             backoff.DefaultMax,
		sleep:                  sleepCtx,
		now:                    now,
		circuit:                cb,
		circuitBackoffBase:     defaultCircuitBackoffBase,
		circuitOpenDuration:    defaultCircuitOpenDuration,
		missBackoffBase:        backoff.DefaultMissBase,
		missBackoffCap:         backoff.DefaultMissCap,
		// maxMissAttempts defaults to 0 (no cap). Non-serve callers (tests, ad-hoc
		// CLI runs) get indefinite deferral; the config layer sets the cap via
		// SetMaxMissAttempts using [api].max_miss_attempts (default 15).
		maxMissAttempts: 0,
		mode:            orchestrator.ModeOrdered,
		raceWait:        orchestrator.DefaultRaceWait,
	}
}

// rebuildOrchestrator reconstructs the orchestrator over the current lanes using
// the worker's configured mode and race-wait window, and re-applies the guard
// wiring rule. Every setter that changes the lanes, mode, race wait, or guard
// calls this so their effect is order-independent. On the impossible New error
// (the primary lane is always present and the mode is config-validated) the prior
// orchestrator is kept.
func (w *Worker) rebuildOrchestrator() error {
	// The detector lane is inserted into a local copy of w.lanes, never into
	// w.lanes itself: w.lanes tracks only the provider lanes (primary +
	// fallbacks), which SetFallbackProviders and the circuit-config setters fan
	// out across, so the detector (with its own independent breaker) stays out
	// of that bookkeeping. A nil audioDetector inserts no detector lane at all,
	// regardless of detectorOrdering - the detector stays strictly opt-in.
	lanes := append([]*orchestrator.Lane(nil), w.lanes...)
	if w.audioDetector != nil {
		// Installed in BOTH dispatch modes. Parallel mode never races it (#528):
		// the orchestrator stages an instrumental-only lane, ahead of the provider
		// fan-out when it is first ("front"), otherwise after every provider lane
		// has reported with nothing to commit. Racing it would let a fast
		// gate-positive verdict beat a slower provider's lyric.
		//
		// REUSE the existing detector breaker across rebuilds (#531).
		// Constructing a fresh one here discarded the accumulated trip count
		// and open-until deadline, so a rebuild silently un-tripped a
		// detector that had just been shut off for being unreachable -- the
		// sidecar would be hammered again immediately instead of staying
		// open for its backoff window. Reconfiguring in place mirrors how
		// the circuit setters fan out across the provider lanes rather than
		// replacing their breakers.
		//
		// This was latent while every rebuild-triggering setter ran only at
		// startup (where there is no state worth keeping); it becomes live
		// the moment anything rebuilds at runtime, e.g. a settings save that
		// re-wires the worker.
		cb := w.detectorBreaker
		if cb == nil {
			cb = circuit.New(w.circuitBackoffBase, w.circuitOpenDuration)
			cb.SetClock(w.now)
			w.detectorBreaker = cb
		}
		// No reconfiguration here: SetCircuitBackoff, SetCircuitOpenDuration
		// and setClock now fan out to w.detectorBreaker directly, so a
		// surviving breaker is already current. Re-applying config on every
		// rebuild would be a second, order-dependent path to the same state.
		// Share the primary provider lane's pacer so a detector settle credits
		// the same ratchet-down counter the musixmatch client's OnThrottle
		// ratchets up (#550) -- this is a decay CREDIT only; the detector lane
		// stays local:true and never pays the provider-request pacing pause.
		detLane := orchestrator.NewDetectorLane(w.audioDetector, cb, w.lane.Pacer())
		if w.detectorOrdering == "front" {
			lanes = append([]*orchestrator.Lane{detLane}, lanes...)
		} else {
			lanes = append(lanes, detLane)
		}
		w.detectorLane = detLane
	} else {
		w.detectorLane = nil
	}
	orch, err := orchestrator.New(w.mode, lanes...)
	if err != nil {
		slog.Error("worker: rebuild orchestrator", "error", err, "mode", w.mode)
		return err
	}
	orch.SetRaceWait(w.raceWait)
	orch.SetBlockChecker(w.blocks)
	// With more than one lane the guard governs fall-through, so wire it into
	// suitability. With a single lane it stays unset (the worker's guardReject is
	// the sole screen), preserving exactly-one Accept call per result. This must
	// test the EFFECTIVE lane list (including any detector lane appended above),
	// not w.lanes: w.lanes tracks only the provider lanes, so a one-provider
	// configuration with a detector lane would otherwise never install the guard,
	// and a guard-rejected provider result could not fall through to the detector.
	if len(lanes) > 1 && w.scriptGuard != nil {
		orch.SetGuard(w.scriptGuard)
	}
	w.orchMu.Lock()
	w.orch = orch
	w.orchMu.Unlock()
	return nil
}

// currentOrch returns the live orchestrator under the read lock. Callers must
// not cache the result across a rebuild.
func (w *Worker) currentOrch() *orchestrator.Orchestrator {
	w.orchMu.RLock()
	defer w.orchMu.RUnlock()
	return w.orch
}

// LaneHealth reports every lane's circuit state from the CURRENT orchestrator.
// It is the seam /metrics reads through (#488): it re-reads the pointer on every
// call, so a rebuild (provider set, mode, detector) is reflected on the next
// scrape and a stale orchestrator is never observed.
func (w *Worker) LaneHealth() []orchestrator.LaneState {
	return w.currentOrch().LaneHealth()
}

// SetProvidersMode selects the orchestrator dispatch strategy and rebuilds the
// orchestrator. An empty value restores ordered. Validation lives in the config
// layer; as defense in depth, an unknown mode that fails the rebuild is rolled
// back so w.mode never diverges from the live orchestrator (which would make every
// later SetFallbackProviders / EnableGuard / SetRaceWait rebuild fail too).
func (w *Worker) SetProvidersMode(mode string) {
	if mode == "" {
		mode = orchestrator.ModeOrdered
	}
	prev := w.mode
	w.mode = mode
	if err := w.rebuildOrchestrator(); err != nil {
		w.mode = prev
	}
}

// SetRaceWait overrides the parallel-mode synced-upgrade window. Non-positive
// values are ignored so the default window is preserved. Only consulted in
// parallel mode.
func (w *Worker) SetRaceWait(d time.Duration) {
	if d <= 0 {
		return
	}
	w.raceWait = d
	// The mode is unchanged (and already valid) and the primary lane is always
	// present, so the rebuild cannot fail here; only SetProvidersMode acts on it.
	_ = w.rebuildOrchestrator()
}

// SetCircuitOpenDuration overrides the window the worker stays quiet after
// observing a rate-limit or unauthorized signal from the fetcher. Values
// less than or equal to zero are ignored; clamping against any minimum
// is the responsibility of the caller (typically the config layer).
func (w *Worker) SetCircuitOpenDuration(d time.Duration) {
	if d <= 0 {
		return // ignored per contract; do not fan a non-positive value to breakers
	}
	w.circuitOpenDuration = d
	for _, l := range w.lanes {
		l.Breaker().SetOpenDuration(d)
	}
	// The detector breaker is not in w.lanes (it is independent by design), but
	// it now OUTLIVES rebuilds (#531), so it must be reconfigured here too. Before
	// the breaker persisted, a rebuild recreated it with current config and hid
	// this gap; a long-lived breaker would otherwise keep a stale window forever.
	if w.detectorBreaker != nil {
		w.detectorBreaker.SetOpenDuration(d)
	}
}

// SetFallbackProviders registers ordered fallback lanes consulted after the
// primary Musixmatch lane. Each provider becomes a lane with its OWN independent
// circuit.Breaker (never a shared pool), configured to match the primary's
// current window parameters and clock, so tripping one lane never pauses a
// sibling. The orchestrator is rebuilt over [primary, ...fallbacks] and, once
// more than one lane exists, the script guard is wired into suitability so a
// guard-failing primary result falls through to the next provider. Calling it
// again replaces the previously-registered fallbacks.
func (w *Worker) SetFallbackProviders(provs ...providers.LyricsProvider) {
	lanes := []*orchestrator.Lane{w.lane}
	for _, p := range provs {
		if p == nil {
			continue
		}
		cb := circuit.New(w.circuitBackoffBase, w.circuitOpenDuration)
		cb.SetClock(w.now)
		lanes = append(lanes, withDriftDetection(orchestrator.NewProviderLane(p, cb)))
	}
	w.lanes = lanes
	// Rebuild over the new lane set, re-applying the configured mode, race wait, and
	// the guard-fall-through wiring (all order-independent across the setters). The
	// mode is unchanged (and already valid) and the primary lane is always present,
	// so the rebuild cannot fail here.
	_ = w.rebuildOrchestrator()
}

// SetProvidersVersion sets the current providers generation used to invalidate
// stale cached results. When non-zero, a dequeued item whose stored
// ProvidersVersion differs bypasses the cache and is re-fetched against the
// current provider set. A value of 0 (the default) honors the cache always.
func (w *Worker) SetProvidersVersion(v int) {
	w.providersVersion = v
}

// SetMissBackoff overrides the geometric miss-cadence parameters. base sets the
// initial re-check delay for the first miss; cap sets the ceiling (successive
// misses double from base up to cap). Zero or negative values are ignored so a
// misconfigured call cannot disable the cadence; clamping against any minimum is
// the responsibility of the caller (typically the config layer).
func (w *Worker) SetMissBackoff(base, cap time.Duration) {
	if base > 0 {
		w.missBackoffBase = base
	}
	if cap > 0 {
		w.missBackoffCap = cap
	}
}

// SetCircuitBackoff overrides the geometric circuit-breaker window parameters.
// base is the trip-1 delay applied to the first throttle trip; cap is the
// ceiling (successive trips double from base up to cap). cap is the same value
// as SetCircuitOpenDuration's window, so callers pass circuit_open_duration as
// the cap to preserve its meaning. Zero or negative values are ignored so a
// misconfigured call cannot disable the window; clamping against any minimum is
// the responsibility of the caller (typically the config layer).
//
// Each value is ignored when non-positive (matching the breaker's own setters),
// and the breakers are driven with the EFFECTIVE stored values rather than the
// raw arguments, so a partial call (for example base only) cannot push a zero
// ceiling into a breaker and leave its runtime config inconsistent with the
// worker's stored config. The two stored fields are also what a later
// SetFallbackProviders uses to build a matching breaker.
func (w *Worker) SetCircuitBackoff(base, cap time.Duration) {
	if base <= 0 && cap <= 0 {
		return
	}
	if base > 0 {
		w.circuitBackoffBase = base
	}
	if cap > 0 {
		w.circuitOpenDuration = cap
	}
	for _, l := range w.lanes {
		l.Breaker().SetBackoff(w.circuitBackoffBase, w.circuitOpenDuration)
	}
	if w.detectorBreaker != nil { // see SetCircuitOpenDuration (#531)
		w.detectorBreaker.SetBackoff(w.circuitBackoffBase, w.circuitOpenDuration)
	}
}

// SetMaxMissAttempts overrides the miss-attempt cap. When miss_count exceeds
// this value the queue row is retired rather than re-deferred. A value of 0
// means no cap (retry indefinitely). Negative values are clamped to 0.
func (w *Worker) SetMaxMissAttempts(n int) {
	if n < 0 {
		n = 0
	}
	w.maxMissAttempts = n
}

// setClock injects the time source into both the worker and its breaker so the
// two never drift. Used by tests to freeze the clock; production uses time.Now
// from New.
func (w *Worker) setClock(now func() time.Time) {
	w.now = now
	for _, l := range w.lanes {
		l.Breaker().SetClock(now)
	}
	if w.detectorBreaker != nil { // see SetCircuitOpenDuration (#531)
		w.detectorBreaker.SetClock(now)
	}
}

// allLanesUnavailable reports whether every lane's breaker is open, so the
// worker should idle rather than dequeue. A lane whose window has elapsed
// transitions to half-open (not open) here, so it is treated as available for a
// probe. With a single lane this is identical to the prior primary-only gate.
//
// This must test the EFFECTIVE lane set, which is the provider lanes PLUS any
// installed detector lane - not w.lanes alone. w.lanes deliberately tracks only
// the provider lanes, so consulting it exclusively would idle the worker
// whenever every provider breaker is open, even with a perfectly healthy
// detector lane that could still settle items. That is worst under
// ordering=front, whose entire purpose is settling a high-confidence
// instrumental with zero provider requests: the detector would be unusable in
// exactly the situation it is most valuable. Parallel mode counts the lane only
// when it is ahead of the providers (front): a demoted one is not asked until a
// provider has been (#528). The one exception is a Weak-titled row's early ask
// (#1508), which runs before dispatch in either position whenever the worker
// is not idle. It is not counted here, so it does not wake a worker whose
// providers are all unavailable. Ordered mode counts the lane in either
// position (#1502).
func (w *Worker) allLanesUnavailable() bool {
	staged := w.mode == orchestrator.ModeParallel && w.detectorOrdering != "front"
	if w.detectorLane != nil && !staged && w.detectorLane.Breaker().Allow() != circuit.StateOpen {
		return false
	}
	for _, l := range w.lanes {
		if l.Breaker().Allow() != circuit.StateOpen {
			return false
		}
	}
	return true
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// EnableVerification configures optional STT verification for low-confidence matches.
func (w *Worker) EnableVerification(verifier verification.Verifier, belowConfidence float64) {
	w.verifier = verifier
	if belowConfidence > 0 && belowConfidence <= 1 {
		w.verifyBelowConfidence = belowConfidence
	}
}

// EnableAudioDetector configures the optional audio-based instrumental detector.
// When enabled, the detector is invoked on provider misses (no lyrics found) to
// determine whether the track is instrumental. A nil detector disables the feature.
// The confidence threshold is owned by the detector itself (see NewHTTPDetector),
// so the worker keeps no copy of it.
func (w *Worker) EnableAudioDetector(d detector.Detector) {
	if d == nil {
		w.audioDetector = nil
		w.detectorMemo = nil
		_ = w.rebuildOrchestrator()
		return
	}
	// Wrap in the memoizing decorator so the detector lane reuses stored scores
	// instead of re-running YAMNet on every deferred pass (#582). audioDetector
	// and detectorMemo point at the SAME object: the lane sees it through the
	// detector.Detector interface, RunOnce drives it through the typed handle.
	w.detectorMemo = newMemoDetector(d)
	w.audioDetector = w.detectorMemo
	// Rebuild so a detector configured after New (the common case: the config
	// layer wires it in after construction) inserts the detector lane. The mode
	// is unchanged (and already valid) and the primary lane is always present,
	// so the rebuild cannot fail here.
	_ = w.rebuildOrchestrator()
}

// SetInstrumentalDetectionDefault sets the global default used to resolve work
// items whose per-item detect decision is nil (NULL). It mirrors
// config.InstrumentalDetector.Enabled.
func (w *Worker) SetInstrumentalDetectionDefault(enabled bool) {
	w.detectInstrumentalDefault = enabled
}

// SetRecordingEnrichmentDefault sets whether the fetch-time recording-identity
// refresh runs. It mirrors config.Enrichment.Enabled. Per-library overrides are
// not resolved here; see the enrichRecordingDefault field comment.
func (w *Worker) SetRecordingEnrichmentDefault(enabled bool) {
	w.enrichRecordingDefault = enabled
}

// SetMetadataReader overrides the fetch-time metadata reader. Production uses the
// scanner.ReadAudioMetadata default set in New; tests inject a fake. A nil reader
// is ignored so the default can never be cleared into a no-op refresh.
//
// A replaced reader also turns off the metadata-cache write: see readFacts.
func (w *Worker) SetMetadataReader(r MetadataReader) {
	if r == nil {
		return
	}
	w.readMetadata = r
	w.readFacts = nil
}

// SetMetadataCache wires the metadata index so the fetch-time read is answered
// from SQLite rather than by opening the item's audio file (#712). Nil disables
// it, restoring the read-every-file behavior.
func (w *Worker) SetMetadataCache(c MetadataCache) {
	w.metaCache = c
}

// statFileIdentity returns the file's (ModTime().UnixNano(), Size()) -- the
// identity audio_metadata rows are keyed on.
//
// Nanosecond precision matters for the same reason it does in the table itself:
// a same-second rewrite to the same byte size must still read as changed, or a
// retagged file serves its pre-retag identity.
func statFileIdentity(path string) (mtimeNano, size int64, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, 0, fmt.Errorf("worker: stat %q: %w", path, err)
	}
	return info.ModTime().UnixNano(), info.Size(), nil
}

// SetDurationStore wires a store so the duration re-read at fetch time is banked
// for the revalidation path (#441) instead of discarded. Nil disables it.
func (w *Worker) SetDurationStore(s DurationStore) {
	w.durations = s
}

// SetDetectorOrdering selects whether the detector lane goes first ("front") or
// last (any other value, e.g. "demoted") among the dispatch lanes, then
// rebuilds the orchestrator. A nil audioDetector makes this a no-op at build
// time (rebuildOrchestrator inserts no detector lane regardless).
func (w *Worker) SetDetectorOrdering(ordering string) {
	w.detectorOrdering = ordering
	// The mode is unchanged (and already valid) and the primary lane is always
	// present, so the rebuild cannot fail here.
	_ = w.rebuildOrchestrator()
}

// SetBlockChecker installs the lyric-block check (#1394) used by the dispatch,
// the cache accept predicate and (through the shared writer) the write
// backstop. Serve mode only; nil disables it. Rebuilds the orchestrator so
// the check is wired in whatever order the setters run.
func (w *Worker) SetBlockChecker(c lyrics.BlockChecker) {
	w.blocks = c
	_ = w.rebuildOrchestrator()
}

// EnableGuard configures the language/script guard used to reject lyric
// results whose script mix falls outside the configured allowlist.
func (w *Worker) EnableGuard(g ScriptGuard) {
	w.scriptGuard = g
	// Rebuild so the guard-fall-through wiring rule is applied: with more than one
	// lane the guard governs fall-through (a guard-failing but quality-OK primary
	// result must be unsuitable so the orchestrator advances to the next provider),
	// so it is wired into suitability. With a single lane it stays unset (setting it
	// would screen every result twice, once in suitability and once in the worker's
	// terminal guardReject below), preserving exactly-one Accept call per result.
	// All setters route through rebuildOrchestrator, so their order does not matter.
	// The mode is unchanged (and already valid) and the primary lane is always
	// present, so the rebuild cannot fail here.
	_ = w.rebuildOrchestrator()
}

// SetProviderRecorder installs a recorder that receives per-lane hit and miss
// events. A nil recorder disables recording (the default, preserving backward
// compatibility with callers that do not configure metrics).
func (w *Worker) SetProviderRecorder(r ProviderRecorder) {
	w.providerRecorder = r
}

// SetSourceEventRecorder installs the per-day source event recorder (#1301).
// Nil disables it.
func (w *Worker) SetSourceEventRecorder(r SourceEventRecorder) {
	w.sourceEvents = r
}

// recordSourceEvent bumps today's (lane, event) counter, non-fatally.
func (w *Worker) recordSourceEvent(ctx context.Context, lane, event string) {
	if lane == "" || event == "" || w.sourceEvents == nil {
		return
	}
	if err := w.sourceEvents.RecordSourceEvent(ctx, w.now(), lane, event); err != nil {
		slog.Warn("worker: record source event failed", "lane", lane, "event", event, "error", err)
	}
}

// deliveredEvent maps a landed result's outcome type and sync tier to its
// source event; "" counts nothing (a categorical result, an unknown tier).
func deliveredEvent(outcome, tier string) string {
	switch outcome {
	case outcomeTypeInstrumental:
		return queue.SourceEventInstrumental
	case outcomeTypeUnsynced:
		return queue.SourceEventUnsynced
	case outcomeTypeSynced:
		return tier // word or line; "" when unjudged
	default:
		return ""
	}
}

// recordHit increments the provider outcome hit counter for the winning lane and
// stamps the lane name onto the work_queue row for per-track provenance. Both
// operations are non-fatal: errors are logged at Warn and do not affect the
// processing outcome.
//
// The detector path calls recordHitCounter instead: its lane is stamped inside
// the settle transaction, so stamping it here too would write the same value
// twice, once transactionally and once advisorily.
func (w *Worker) recordHit(ctx context.Context, id int64, lane string) {
	if lane == "" {
		return
	}
	w.recordHitCounter(ctx, lane)
	// No result in hand: recordHit names no licensor, so the row's licensor is cleared.
	w.stampLane(ctx, id, models.Song{WinningLane: lane})
}

// stampLane is recordHit's per-track half: it stamps song's lane and its
// RecordedUpstream onto the row in one write, non-fatally. A rejected result
// (verify or guard exit) records its own licensor with its lane, so the pair
// always describes one result. RunOnce calls it only once the lane's result
// has a standing to be named on the row -- after a write landed, or on a
// verify/guard exit that records which lane was rejected -- and never for a
// result the writer refused as a downgrade (#553):
// purgeprovenance.provenanceAgrees compares a sidecar's [source:] against this
// column, so naming the refused lane on a row whose kept file came from
// another lane would misattribute that file.
func (w *Worker) stampLane(ctx context.Context, id int64, song models.Song) {
	lane := song.WinningLane
	if lane == "" {
		return
	}
	if err := w.queue.SetProviderLane(ctx, id, lane, lyrics.RecordedUpstream(song)); err != nil {
		slog.Warn("worker: stamp provider lane failed", "id", id, "lane", lane, "error", err)
	}
}

// recordHitCounter increments the provider-outcome hit counter WITHOUT stamping
// the lane onto the row. It is the detector path's half of recordHit: that path
// still owes the counter (a detector settle is a real dispatch that consulted
// every lane, and omitting it would undercount provider_outcomes by exactly the
// tracks the detector resolves, #282) but its per-track attribution is written
// transactionally by SettleInstrumental.
func (w *Worker) recordHitCounter(ctx context.Context, lane string) {
	if lane == "" {
		return
	}
	// Beside provider_outcomes.hits at this one site, so the two agree (#1301).
	w.recordSourceEvent(ctx, lane, queue.SourceEventHit)
	if w.providerRecorder == nil {
		return
	}
	if err := w.providerRecorder.RecordProviderHit(ctx, lane); err != nil {
		slog.Warn("worker: record provider hit failed", "lane", lane, "error", err)
	}
}

// recordMisses increments the provider outcome miss counter for every lane the
// dispatch actually ran (attempts, the orchestrator's attribution). Called on
// the benign-miss path. A lane skipped on an open breaker was never contacted,
// so it is charged nothing (#1502). Errors are logged at Warn and do not affect
// the processing outcome.
func (w *Worker) recordMisses(ctx context.Context, attempts []models.LaneAttempt) {
	for _, a := range attempts {
		if a.Hit {
			continue
		}
		w.recordSourceEvent(ctx, a.Lane, queue.SourceEventMiss)
		if w.providerRecorder == nil {
			continue
		}
		if err := w.providerRecorder.RecordProviderMiss(ctx, a.Lane); err != nil {
			slog.Warn("worker: record provider miss failed", "lane", a.Lane, "error", err)
		}
	}
}

// recordLaneAttempts persists the per-track, per-lane hit/miss attribution carried
// out of the orchestrator on song.LaneAttempts, for a true per-track hit-rate
// (issue #282), alongside the attempt-weighted provider_outcomes counters. An
// empty attempts slice (cache hit, or no lane consulted) is a no-op. Errors are
// logged at Warn and do not affect the processing outcome.
func (w *Worker) recordLaneAttempts(ctx context.Context, id int64, attempts []models.LaneAttempt) {
	if w.providerRecorder == nil || len(attempts) == 0 {
		return
	}
	if err := w.providerRecorder.RecordLaneAttempts(ctx, id, attempts); err != nil {
		slog.Warn("worker: record lane attempts failed", "id", id, "error", err)
	}
}

// guardReject reports whether the script guard rejects this song. It returns
// (false, "") when no guard is configured or the guard is disabled, so the
// caller can treat a nil/disabled guard as a no-op.
func (w *Worker) guardReject(_ queue.WorkItem, song models.Song) (bool, string) {
	if w.scriptGuard == nil || !w.scriptGuard.Enabled() {
		return false, ""
	}
	ok, reason := w.scriptGuard.Accept(song)
	return !ok, reason
}

// work_queue.outcome_type values, as written by THIS package.
//
// SCOPE, stated precisely because it is easy to overclaim: these name the values
// the worker's Go code stamps. They do NOT cover every producer of the column --
// internal/queue's detector settle writes 'instrumental' as a SQL literal
// (queue.go), and internal/reports classifies with literals inside its raw query
// (reports.go). Both live inside SQL strings, where a Go constant cannot be
// substituted without building the statement by concatenation, which is a worse
// trade than the duplication.
//
// So this is the documented set, not a single point of definition. Adding a
// value means touching all three sites; the ResultClass block in internal/reports
// is the other end and cross-references this one.
//
// The column is deliberately NOT constrained by a CHECK: a new value must be
// writable by a build that ships before the migration adding it, and a rejected
// UPDATE would cost the row its label rather than degrade to "unclassified".
const (
	// outcomeTypeSynced -- a .lrc synced-lyrics file was written.
	outcomeTypeSynced = "synced"
	// outcomeTypeUnsynced -- a .txt plain-lyrics file was written.
	outcomeTypeUnsynced = "unsynced"
	// outcomeTypeInstrumental -- a .txt instrumental marker was written.
	outcomeTypeInstrumental = "instrumental"
	// outcomeTypeRejected -- the language/script guard refused the fetched lyric,
	// so the row settled terminally with NOTHING on disk (#655).
	//
	// This is the value that did not exist, and its absence is the whole defect:
	// the guard path completed the row leaving outcome_type NULL, which reports
	// render as "unknown" -- the same rendering as a legacy row predating the
	// column. One NULL meant two unrelated things, so an operator could not tell
	// a policy rejection from missing history, and 3,182 prod rows sat that way.
	//
	// It is NOT an artifact class. A report counting it as coverage would be
	// wrong: nothing was written, and nothing will be, because the rejection is
	// deliberately terminal (re-fetching yields the same wrong-script lyric).
	outcomeTypeRejected = "rejected"
)

// outcomeTypeFromSong derives the completion outcome ("synced" | "unsynced" |
// "instrumental") from what WriteLRC will actually write for this song. The
// ordering mirrors WriteLRC exactly and is load-bearing: the instrumental flag
// is authoritative and must be checked first, because Musixmatch delivers a
// synced subtitle line alongside the instrumental flag, so a subtitles-first
// check would mislabel a provider-flagged instrumental as synced. An empty
// string means nothing writable (the caller leaves outcome_type NULL).
func outcomeTypeFromSong(song models.Song) string {
	// The accept-time timing guard (#439) can override the content-type gate's
	// choice: a MisSynced candidate is written as .txt and a categorical one is
	// not written at all. Consult the SAME decision the writer made, so
	// outcome_type records what actually landed on disk rather than what was
	// planned -- the exact class of drift outcomeTypeFromSong exists to prevent
	// (#379).
	switch decision, _, _ := lyrics.DecidePromotion(song); decision {
	case lyrics.Quarantine:
		// Nothing was written. Leaving this NULL would be indistinguishable from
		// a row that was never settled, so the row's timing_outcome column is the
		// record of WHY; outcome_type stays empty because there is no output to
		// classify.
		return ""
	case lyrics.DemoteToUnsynced:
		return outcomeTypeUnsynced
	case lyrics.PromoteAsIs:
	}
	switch {
	case song.Track.Instrumental == 1:
		return outcomeTypeInstrumental
	case len(song.Subtitles.Lines) > 0:
		return outcomeTypeSynced
	case song.Lyrics.LyricsBody != "":
		return outcomeTypeUnsynced
	default:
		return ""
	}
}

// timingRecordFromSong derives the row's timing verdict by DELEGATING to
// internal/timing -- it deliberately owns no comparison logic of its own (#440).
//
// This is the whole point of #438 landing first. The naive derivation (take the
// last cue's timestamp and compare it to the duration) falsely flags ~31% of the
// overrunning tail: those are perfectly-synced lyrics whose only past-duration
// timestamp is a decorative marker. timing.Evaluate applies the corrected max,
// and the calibrated thresholds are valid ONLY against that. A second
// implementation here would drift from the one the guard (#439) and the sweep
// (#443) consume, which is exactly the divergence the shared package exists to
// prevent.
//
// Only a synced result carries line timing, so every other outcome returns a
// zero record and leaves the columns NULL: there is no verdict to record, which
// is distinct from a verdict of "fine".
//
// durationSeconds must be the AUDIO-FILE duration, not song.Track.TrackLength.
// On the fetch path song.Track is overwritten wholesale from the provider
// payload, so its length is the provider's own catalog value -- the same length
// the lyric was timed against, which makes the comparison near-circular and
// biases every verdict toward ok. The worker holds the file's duration on the
// resolvedTrack that refreshRecordingIdentity re-read from the tags; that is the
// ground truth timing.Evaluate documents it needs.
func timingRecordFromSong(song models.Song, durationSeconds int, now time.Time) queue.TimingRecord {
	if len(song.Subtitles.Lines) == 0 {
		return queue.TimingRecord{}
	}
	outcome, mag := timing.Evaluate(song, durationSeconds)
	return queue.TimingRecord{
		Outcome:   string(outcome),
		Magnitude: mag.OverrunSeconds,
		Ratio:     mag.Ratio,
		// mag.Measured, not "outcome != UnknownDuration": Evaluate has TWO
		// no-comparison cases -- unknown duration AND an all-decorative lyric
		// that returns Ok with a zero magnitude. Both must persist as NULL, or a
		// fake measured 0 corrupts any aggregate over the column.
		Measured:    mag.Measured,
		EvaluatedAt: now,
		Source:      queue.TimingSourceFetch, // every lane already answered (#1120)
	}
}

// provenanceFromSong reads the completion provenance off the same Song the
// writer consumes, so the row records exactly what the synced .lrc tag block
// would have emitted -- no parallel derivation (#620). The values are read, not
// recomputed: ISRC/MBID come from the resolved provider result, FetchedAt is the
// single fetch timestamp the worker stamps for all output paths, and the writer
// version is the same version.Version the [ve:] tag carries.
//
// A cache hit carries the FetchedAt of the fetch that stored the entry
// (#1207), the time those lyrics were actually fetched. An entry stored before
// #1207 carries none, which leaves the column NULL, meaning "not recorded".
func provenanceFromSong(song models.Song) queue.CompletionProvenance {
	return queue.CompletionProvenance{
		ISRC:          song.Track.ISRC,
		MBID:          song.Track.RecordingMBID,
		FetchedAt:     song.FetchedAt,
		WriterVersion: version.Version,
	}
}

// stampCompletionProvenance records the completion provenance best-effort. It is
// advisory bookkeeping that nothing in the processing path reads, so a failure
// is logged and the settle proceeds -- deliberately unlike the detector stamps,
// where a stamp failure defers the row. Losing a provenance write must never
// cost an otherwise-good result.
func (w *Worker) stampCompletionProvenance(ctxNoCancel context.Context, id int64, song models.Song) {
	if err := w.queue.SetCompletionProvenance(ctxNoCancel, id, provenanceFromSong(song)); err != nil {
		slog.Warn("worker: stamp completion provenance failed; continuing", "id", id, "error", err)
	}
}

// stampTimingOutcome records the row's timing verdict and, for a non-compliant
// one, emits the structured event (#440). Rejections and demotions move or
// discard user files, so the reason must be visible rather than silent; this is
// that surface until the metrics counters land.
//
// SINCE #439 THIS IS THE RECORD OF AN ENFORCED DECISION, not an observation of
// one that was ignored. It still runs after the write, and deliberately so: the
// stamp is what makes a demotion or a quarantine explicable afterwards, and the
// verdict it stores is reached by the same timing.Evaluate call the writer's
// guard made on the same song and the same duration, so the two cannot disagree.
// Re-deriving rather than threading the writer's verdict back keeps the Writer
// interface (three callers plus mocks) unchanged for a value that is a pure
// function of inputs both sides already hold.
//
// Non-fatal like the sibling stamps: a bookkeeping write must never fail an item
// whose fate is already decided.
//
// generation, when non-nil, is written with the verdict in the same UPDATE as
// the row's providers_version (#825, #1386); see verdictGeneration for who may
// pass one. nil keeps the row's stamp.
func (w *Worker) stampTimingOutcome(ctxNoCancel context.Context, item queue.WorkItem, song models.Song, durationSeconds int, generation *int) {
	rec := timingRecordFromSong(song, durationSeconds, w.now())
	if rec.Outcome == "" {
		// Not a synced result: no line timing exists to judge.
		return
	}
	rec.Generation = generation
	if err := w.queue.SetTimingOutcome(ctxNoCancel, item.ID, rec); err != nil {
		// The generation rode in the same failed UPDATE, so the row keeps its
		// previous verdict AND the stamp that verdict was reached under.
		slog.Warn("worker: stamp timing outcome failed; continuing", "id", item.ID, "error", err)
	}
	if rec.Outcome == string(timing.Ok) || rec.Outcome == string(timing.UnknownDuration) {
		// Compliant, or not judgeable. Neither is an event worth a Warn: the
		// unknown-duration case is a routine fail-open, not an anomaly.
		return
	}
	// The message must match the defect. A degenerate lyric does NOT overrun --
	// every cue shares one timestamp, so overrun_seconds and ratio are both 0 --
	// and the overrun wording beside those zeros would send an operator after
	// the wrong cause (#673).
	msg := "worker: synced lyric timing overruns the audio"
	if rec.Outcome == string(timing.Degenerate) {
		msg = "worker: lyric is not really synced; every cue shares one timestamp"
	}
	// Artist and track name identify the row for an operator reading their own
	// logs, matching every sibling warn here. They stay in the log line only and
	// are never routed to a metric label or any shared surface.
	slog.Warn(msg,
		"id", item.ID,
		"outcome", rec.Outcome,
		"overrun_seconds", rec.Magnitude,
		"ratio", rec.Ratio,
		"lane", song.WinningLane,
		"duration_seconds", durationSeconds,
		"artist", item.Inputs.Track.ArtistName,
		"track", item.Inputs.Track.TrackName,
	)
}

// verdictGeneration is the provider generation an ordinary completion's verdict
// was reached under, for stampTimingOutcome (#825, #1386). A pass that asked
// the lanes (a cache miss, a bypassed cache, an upgrade trip, a #950 refused
// settle) answered under w.providersVersion, so its verdict carries it; 0
// records "unknown", which never suppresses. A cache hit returns nil: it judged
// a stored lyric whose fetch generation was never recorded (entries carry
// none), so the row keeps its stamp. That costs nothing, since a hit happens
// only when the stamp already equals a configured generation. Paths that record
// no verdict (a kept write, a detector or guard-rejected settle) never stamp,
// so the generation follows the verdict and nothing else.
func (w *Worker) verdictGeneration(cacheHit bool) *int {
	if cacheHit {
		return nil
	}
	gen := w.providersVersion
	return &gen
}

// Run processes ready work items until the queue is empty or the context ends.
func (w *Worker) Run(ctx context.Context) error {
	return w.run(ctx, nil)
}

// RunPaced processes ready work items, waiting interval after each processed item.
func (w *Worker) RunPaced(ctx context.Context, interval time.Duration) error {
	return w.run(ctx, func(ctx context.Context) error {
		if interval <= 0 {
			return nil
		}
		timer := time.NewTimer(interval)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	})
}

func (w *Worker) run(ctx context.Context, pause func(context.Context) error) error {
	for {
		if w.consecutiveFailures > 0 {
			delay := backoff.Geometric(w.consecutiveFailures, w.baseBackoff, w.maxBackoff)
			slog.Warn("worker backing off after consecutive failures",
				"attempts", w.consecutiveFailures, "delay", delay,
				"last_fail_id", w.lastFailID, "last_fail_artist", w.lastFailArtist, "last_fail_track", w.lastFailTrack)
			w.sleep(ctx, delay)
			if ctx.Err() != nil {
				return nil
			}
		}
		if err := w.RunOnce(ctx); err != nil {
			if errors.Is(err, errIdle) {
				logIdle(err)
				return nil
			}
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return nil
			}
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		if w.consecutiveFailures > 0 {
			continue
		}
		// Only spend the pacing budget on an item that actually used it. An item
		// settled entirely by local lanes issued no provider request, so pausing
		// after it throttles work the provider never saw (#534).
		if pause != nil && w.lastItemContactedProvider {
			if err := pause(ctx); err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil
				}
				return err
			}
		}
	}
}

// contactedProvider reports whether resolving this song issued an outbound
// provider request, which is what the run loop's pacing budget exists to
// protect.
//
// A cache hit contacts nothing. Otherwise the answer comes from the ATTEMPTED
// lane set, never from the winning lane: a local lane can win a dispatch that
// still issued provider requests (a demoted detector settling after the
// providers missed), and keying off the winner would drop their throttle.
//
// An empty attempt set means "unknown", not "provider-free" -- a fetcher that
// reports no lane attribution (any non-orchestrator caller) keeps the existing
// pacing rather than silently losing the throttle.
//
// A cache hit is deliberately NOT treated as provider-free here, even though it
// contacts nothing. It produces no lane attribution, so it falls into the
// "unknown" case above and keeps its current pacing. Changing that is a
// defensible separate decision (see #534) but it is a behavior change beyond
// this fix, and TestRunResetsBackoffAfterSuccess pins the existing conduct.
func contactedProvider(song models.Song) bool {
	if len(song.LaneAttempts) == 0 {
		return true
	}
	for _, a := range song.LaneAttempts {
		if !a.Local {
			return true
		}
	}
	return false
}

// RunOnce claims and processes one ready queue item.
func (w *Worker) RunOnce(ctx context.Context) error {
	// Fail safe: assume a provider was contacted until an item proves otherwise.
	// Every early return below then keeps the existing pacing behavior, and only
	// a resolved song with all-local lane attribution clears it.
	w.lastItemContactedProvider = true
	if err := ctx.Err(); err != nil {
		return err
	}
	// Circuit breaker gate: while open, do not dequeue and do not mark any
	// rows failed. Returning errQueueEmpty unwinds the run loop cleanly so
	// the outer ticker idles for the configured window. Allow performs the
	// window-elapsed transition to half-open as a side effect; the probe log is
	// emitted at the actual provider call (see song) so an empty-queue ticker
	// tick does not log a phantom probe. Recovery is only confirmed once a
	// round-trip succeeds.
	if w.allLanesUnavailable() {
		return errLanesUnavailable
	}
	item, err := w.queue.Dequeue(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return errQueueEmpty
		}
		return fmt.Errorf("worker: dequeue: %w", err)
	}
	// An absent library root is a mount outage, not this row's failure: set the
	// row aside before any fetch, no attempt charged, and carry on with the next
	// row (#1430). It is parked into the future, so it is not re-dequeued at once.
	if off, relErr := w.parkIfLibraryOffline(ctx, item); relErr != nil {
		return relErr
	} else if off {
		w.lastItemContactedProvider = false // no provider request: no pacing wait
		return nil
	}

	// Resolve the matching artist once (album-artist preferred over a possibly
	// multi-valued track artist) and use the SAME resolved track for the cache
	// lookup, the provider query, and the cache store, so the read and write
	// cache keys always agree. Confidence still scores against the original tag.
	// A lyric block is keyed by the ROW's identity (queue.IdentityKeys of the
	// row's own track, exactly its artist_key/title_key), not by the resolved
	// track below, whose artist may be the album artist (#1394). Carried on ctx so
	// the dispatch, the cache accept predicate and the word recheck all use it.
	blockArtistKey, blockTitleKey := queue.IdentityKeys(item.Inputs.Track)
	ctx = lyrics.WithBlockIdentity(ctx, blockArtistKey, blockTitleKey)
	resolvedTrack := item.Inputs.Track
	resolvedTrack.ArtistName = normalize.ResolveArtist(item.Inputs.Track.AlbumArtist, item.Inputs.Track.ArtistName)
	// Restore the recording identity work_queue does not persist (duration, ISRC)
	// before anything reads resolvedTrack, so the cache lookup, the provider query,
	// and the cache store all see the same values. Any later position would break
	// the read/write key agreement the comment above promises.
	resolvedTrack = w.refreshRecordingIdentity(ctx, item, resolvedTrack)
	// The title rule (#1468) answers first, so ordinary rows, recheck rows and
	// upgrade trips with a Strong instrumental title all skip the lanes.
	if handled, gateErr := w.titleRuleGate(ctx, item, resolvedTrack); handled {
		return gateErr
	}
	if item.WordTimingState == queue.WordTimingQueued {
		// A settled .lrc flipped back for word timings (#982) never takes the
		// ordinary path below: its unsynced or instrumental result would
		// replace the .lrc, and a miss would spend the row's miss budget.
		return w.runWordRecheck(ctx, item, resolvedTrack)
	}
	// Decide the missing-directory outcome BEFORE paying for a fetch (#1430): with
	// no output directory left and no provable single-entry heal, fail the row
	// into the ordinary backoff, a cheap hourly check rather than an hourly fetch.
	var preOK bool
	if item, preOK = w.preflightOutputs(ctx, item); !preOK {
		// A row whose source is also provably gone is not failed into the
		// hourly retry loop: it is marked, and a later sighting retires it
		// (#1597 upgrade trips, #1720 ordinary claims).
		if w.healer != nil {
			if handled, err := w.settleGone(ctx, item); handled {
				return err
			}
		}
		err := fmt.Errorf("worker: item %d output: %w", item.ID, lyrics.ErrOutputDirMissing)
		slog.Warn("worker: no output directory exists; failing without a fetch", "id", item.ID, "entries", len(outputPaths(item.Inputs)))
		return w.fail(ctx, item, err)
	}
	if w.healer != nil {
		// The output directory is back, so the source is not gone: drop any
		// pending sighting so the two-sighting count starts over (#1597).
		w.clearGoneMark(ctx, item)
	}

	// A configured providers generation that no longer matches the stamp the item
	// was enqueued under means a cached result (if any) predates the current
	// provider set: bypass the cache so the orchestrator revalidates the track
	// against today's lanes (Gap 1 of docs/multi-provider-orchestration.md).
	// An upgrade trip (#553) always asks a provider: the key's cache entry is
	// what wrote the file being upgraded. An instrumental-edition row never
	// reads the cache (usesCache): the entry under its keys is the sung twin's.
	bypassCache := item.UpgradeQueued || !usesCache(item) || (w.providersVersion != 0 && item.ProvidersVersion != w.providersVersion)
	// detectorPath is the audio path handed to every lane via FindLyrics. It is
	// deliberately empty when instrumental detection is disabled for this item
	// (see detectorPathFor): the detector lane treats an empty path as a benign
	// miss, so a disabled item cleanly skips the detector. Provider lanes never
	// consult sourcePath, so this substitution has no effect on them.
	detectorPath := w.detectorPathFor(item)
	if w.skipDetectorFirst(resolvedTrack) {
		detectorPath = "" // a karaoke title goes to the providers (#1468)
	}
	// Prime the memoizing detector with this row's stored scores so the detector
	// lane can re-decide from them instead of re-running YAMNet, when the stored
	// detector_version still matches the current model version. Cleared (nil) for
	// a row with no prior detection so it runs live inference. (#582)
	w.primeDetectorMemo(item)
	// A Weak instrumental title asks the detector before the cache and the
	// providers (#1471). Agreement takes the detector settle below, exactly as a
	// front-ordered positive does. An answer empties the path, which is how the
	// dispatch is kept from dialing the detector a second time for this row.
	song, agreed, answered, carried := w.weakTitleDetectorFirst(ctx, item, resolvedTrack, detectorPath)
	if answered {
		detectorPath = ""
	}
	cacheHit := false
	if !agreed {
		song, cacheHit, err = w.song(ctx, resolvedTrack, detectorPath, bypassCache)
		// No provider had a lyric, so the early ask's not-ready or outage stands
		// in for the one the dispatch's own detector lane would have reported.
		if carried != nil && orchestrator.ClassifyOutcome(err) == orchestrator.OutcomeBenignMiss {
			err = carried
		}
	}
	if orchestrator.ClassifyOutcome(err) == orchestrator.OutcomeRefusedUntried {
		// Stamp the detector's not-instrumental telemetry BEFORE parking, as the
		// benign-miss branch does, so the re-dispatch after the wait re-decides from
		// stored scores instead of re-running YAMNet (#582, #950 review M3).
		w.stampDetectorMissTelemetry(context.WithoutCancel(ctx), item.ID)
		deferred, derr := w.deferRefusedUntried(ctx, item, err)
		if deferred || derr != nil {
			return derr
		}
		// Wait budget spent: settle the carried refused song below exactly as when
		// every lane answered (done + timing_outcome=categorical, nothing written,
		// never cached). A blocked answer carries no song to settle: it takes the
		// all-blocked settle instead (settleBlocked, #1395).
		var ru *orchestrator.RefusedUntriedError
		if errors.As(err, &ru) && ru.Blocked {
			err = orchestrator.ErrAllResultsBlocked
		} else {
			err = nil
		}
	}
	if err == nil {
		w.lastItemContactedProvider = contactedProvider(song)
		// The writer's block backstop keys on the row identity (#1394).
		song.IdentityArtistKey, song.IdentityTitleKey = blockArtistKey, blockTitleKey
	}
	if errors.Is(err, orchestrator.ErrAllResultsBlocked) {
		return w.settleBlocked(ctx, item) // #1395: its own outcome, not a miss
	}
	if err != nil {
		switch orchestrator.ClassifyOutcome(err) {
		case orchestrator.OutcomeUnavailable:
			// No provider was asked: every provider lane's breaker was open. The
			// catalog answer is unknown, so the row takes no failure increment.
			//
			// The detector may still have answered "not instrumental" (#1502). That
			// is no miss either, but a live verdict is stamped as the benign-miss
			// branch stamps it, so the next pass re-decides from the stored scores.
			// The stamp is a no-op when the detector gave no verdict for this row.
			w.stampDetectorMissTelemetry(context.WithoutCancel(ctx), item.ID)
			// The detector lane ran (ErrNoProviderAsked) and did not fail: it said
			// "not instrumental", or the row is one it is not asked about (detection
			// off, no source path, a karaoke title). The lane is healthy and may
			// settle a row behind this one, so this row is set aside and the pass
			// goes on. A detector that errored on this row (outage, not ready), and
			// a dispatch in which no lane ran at all, fall through: the row is
			// released with no wait and the pass idles, like the open-gate path.
			if errors.Is(err, orchestrator.ErrNoProviderAsked) && w.detectorMemo != nil && !w.detectorMemo.detectErrored() {
				return w.parkUnaskedRow(ctx, item)
			}
			if releaseErr := w.queue.Release(context.WithoutCancel(ctx), item.ID); releaseErr != nil {
				return fmt.Errorf("worker: release item %d after lanes unavailable: %w", item.ID, releaseErr)
			}
			return errLanesUnavailable
		case orchestrator.OutcomeLaneNotReady:
			// The detector sidecar is still booting (dial-refused, never reached
			// this process). Release the item back to pending with no miss
			// increment and no cooldown so the next work cycle re-attempts it once
			// the sidecar is up. Deferring here would charge the track a miss
			// (toward retirement) plus a multi-day cooldown for a pure boot race,
			// and misreport an infrastructural race as a lyric outage (#567).
			//
			// Unlike OutcomeUnavailable (no PROVIDER was asked: every provider
			// breaker was open, and at most the detector lane ran), the providers
			// WERE consulted here and returned a clean answer; only the detector
			// could not run. So return nil to keep draining the queue rather than
			// errLanesUnavailable, which wraps errIdle and would halt the pass on a
			// single booting-detector item.
			if releaseErr := w.queue.Release(context.WithoutCancel(ctx), item.ID); releaseErr != nil {
				return fmt.Errorf("worker: release item %d after detector not ready: %w", item.ID, releaseErr)
			}
			// The providers gave a clean round-trip (a benign miss under the
			// not-ready detector), so we are not in a failure backoff.
			w.consecutiveFailures = 0
			return nil
		case orchestrator.OutcomeAuthRateLimit:
			// A throttle / auth / renewal signal. The lane already tripped its
			// breaker and emitted the honest classification log; the worker only
			// performs the queue side-effects: clear stale failure state (a
			// throttle is not the song's fault) and release the item to pending.
			if releaseErr := w.releaseAfterThrottle(ctx, item); releaseErr != nil {
				return releaseErr
			}
			return errThrottled
		case orchestrator.OutcomeSuccess, orchestrator.OutcomeBenignMiss, orchestrator.OutcomeLaneOutage, orchestrator.OutcomeTransport,
			orchestrator.OutcomeRefusedUntried: // handled (err cleared) before this switch
			// Fall through to the miss / failure handling below.
		}
		// A no-result (no matching track, or a match with no usable lyrics) is
		// not our failure and does NOT retire the queue row: the catalog grows
		// and more sources may be added, so requeue it after a generous fixed
		// cooldown. A benign miss also means the provider round-trip SUCCEEDED,
		// so reset the consecutive-failure counter: an earlier transient failure
		// must not pin the worker in a permanent geometric backoff while it is
		// otherwise healthily reaching the provider and getting clean misses.
		//
		// Gated on orchestrator.ClassifyOutcome rather than musixmatch.IsBenignMiss
		// directly so this stays in lockstep with the outer switch above: a
		// truncated/empty-body response now classifies as OutcomeBenignMiss (#496)
		// and must take this same bounded-retry path, not the no-cost throttle
		// release the outer switch reserves for genuine auth/rate-limit signals.
		//
		// Also takes this path on OutcomeLaneOutage (the detector lane's
		// sidecar-unreachable signal), which would otherwise escalate past the
		// provider lanes' own clean OutcomeBenignMiss verdict into a hard w.fail.
		// A detector outage says nothing about whether the track has lyrics - the
		// providers already answered that definitively - so it must not turn an
		// ordinary miss into a queue failure/backoff event.
		//
		// Testing the CLASS here, rather than errors.Is(err, ErrLaneOutage) on the
		// returned error, is what keeps this carve-out honest. The orchestrator
		// surfaces exactly ONE error (the highest-precedence one, dispatchResult
		// .resolve), and OutcomeLaneOutage now ranks BELOW OutcomeTransport, so it
		// can only ever be the surfaced class when every other lane came back a
		// success or a clean benign miss. If any provider ALSO failed for its own
		// reasons, that provider error outranks the outage and is what arrives
		// here - so it correctly falls through to w.fail and keeps its backoff.
		// The old errors.Is form could not distinguish those cases: an outage that
		// merely tied a provider transport error (both were OutcomeTransport, and
		// rankErr keeps whichever reported first) still matched, silently
		// downgrading a real provider failure to a benign miss.
		if orchestrator.ClassifyOutcome(err) == orchestrator.OutcomeBenignMiss ||
			orchestrator.ClassifyOutcome(err) == orchestrator.OutcomeLaneOutage {
			slog.Debug("worker no lyrics match; requeuing deferred", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "reason", err)
			// No lane that was tried returned lyrics: record a miss for each one
			// tried. Errors are non-fatal; recording happens before the Defer/Complete
			// so the queue state is clean regardless of the recording outcome.
			w.recordMisses(context.WithoutCancel(ctx), song.LaneAttempts)
			// Also persist the per-track attribution (all attempted lanes missed this
			// track) for the true per-track hit-rate (#282). The orchestrator carries
			// the attempts on the returned song even on the benign-miss error path.
			//
			// Optional audio-based instrumental detection already ran (if
			// configured) as part of the FindLyrics dispatch above: a gate-positive
			// detector verdict is terminal-suitable and returns via the success
			// (err == nil) path below, never here. Reaching this branch means every
			// lane - including the detector lane, if present - missed, so there is
			// nothing further to detect; this branch owns only the miss-counter and
			// defer/requeue duties.
			w.recordLaneAttempts(context.WithoutCancel(ctx), item.ID, song.LaneAttempts)
			// Persist the not-instrumental detector telemetry on the FIRST live
			// detection so later deferred passes can re-decide from the stored scores
			// instead of re-running YAMNet (#582). Only when the detector actually ran
			// inference this pass (a reuse pass already has the scores stored) and
			// returned a not-instrumental verdict carrying a model version. Stamped
			// while the row is still 'processing' (SetInstrumentalResult is not status-
			// guarded), mirroring the positive path's stamp-before-complete. Non-fatal:
			// a failed stamp only costs a re-inference next pass, never correctness.
			w.stampDetectorMissTelemetry(context.WithoutCancel(ctx), item.ID)
			if derr := w.requeueDeferred(ctx, item, err); derr != nil {
				return derr
			}
			// Reset only after the deferral is durably recorded: if requeueDeferred
			// failed above we keep the failure state so backoff still applies next run.
			// The lane already reset the circuit ramp for this benign miss (a clean
			// round-trip proves we are not throttled); the worker only owns the
			// consecutive-failure counter here.
			w.consecutiveFailures = 0
			return nil
		}
		slog.Warn("worker song resolution failed", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "error", err)
		failErr := w.fail(ctx, item, err)
		var partial *orchestrator.PartialFailureError
		if failErr == nil && errors.As(err, &partial) {
			// One lane failed and is now open, and another answered (#1372): the
			// row keeps its own retry (queue.Fail, no miss charged), while the
			// worker-global backoff is not fed; later rows skip the open lane.
			// Rows the answering lanes miss meanwhile are charged a miss (#1374).
			w.consecutiveFailures = 0
		}
		return failErr
	}
	// A gate-positive detector verdict (whether terminal-suitable with telemetry,
	// or merely best-available when every other lane also missed) flows back
	// here on the success (err == nil) path rather than through the benign-miss
	// branch above - checked before cacheHit's fetch-only bookkeeping runs.
	// song.WinningLane is the discriminator: it identifies a song sourced fresh
	// from the detector lane THIS dispatch (set only by findOrdered/resolve on a
	// live lane result). A cache hit restores the storing fetch's lane (#1207),
	// so the !cacheHit guard is what keeps a hit off this path; behind it,
	// detector verdicts are never cached and lyrics.DecodeCachedSong drops any
	// stored lane that is not a built-in provider, the detector included.
	if !cacheHit && song.WinningLane == detectorLaneName {
		// Record the same fetch bookkeeping the ordinary !cacheHit path below
		// records, BEFORE handing off to the detector completion. A detector
		// settle is a real dispatch that consulted every lane, so omitting these
		// would undercount provider_outcomes and leave lane_attempts with no row
		// for this track at all - skewing both the attempt-weighted counter and
		// the per-track hit-rate reports (#282) by exactly the tracks the
		// detector resolves.
		//
		// recordHitCounter, not recordHit: the per-track lane attribution is
		// stamped inside the settle transaction, so the counter is all that is
		// owed here.
		w.recordHitCounter(context.WithoutCancel(ctx), song.WinningLane)
		w.recordLaneAttempts(context.WithoutCancel(ctx), item.ID, song.LaneAttempts)
		return w.completeDetectorInstrumental(ctx, item, song)
	}
	confidence := Confidence(item.Inputs.Track, song.Track)
	slog.Debug("worker lyrics match", "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "confidence", confidence, "cache_hit", cacheHit)
	if !cacheHit {
		// Stamp the fetch time once, shared across all output paths.
		song.FetchedAt = w.now()
		// A non-cache provider fetch succeeded: record the hit before any
		// downstream step so the counter is always written when the provider
		// round-trip succeeds. The per-track lane is NOT stamped here (#553): a
		// write the no-downgrade guard refuses must leave the row naming the lane
		// that wrote the kept file, so the lane is stamped at each exit that has
		// standing to name it (verify/guard below, and after a write landed).
		w.recordHitCounter(context.WithoutCancel(ctx), song.WinningLane)
		// Persist the per-track attribution (winning lane hit, every other attempted
		// lane a miss) for the true per-track hit-rate (#282), alongside the
		// attempt-weighted provider_outcomes counter recorded above.
		w.recordLaneAttempts(context.WithoutCancel(ctx), item.ID, song.LaneAttempts)
		// The lane already recorded the circuit success and recovered its breaker
		// inside FindLyrics, so a later bare 401 is correctly read as throttling
		// rather than a dead token.
		if err := w.verify(ctx, item, song, confidence); err != nil {
			slog.Warn("worker verification failed", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "confidence", confidence, "error", err)
			if !item.UpgradeQueued {
				w.stampLane(context.WithoutCancel(ctx), item.ID, song)
			}
			return w.fail(ctx, item, err)
		}
		// Language/script guard runs only on the non-cache-hit path: cache hits are
		// our own previously-vetted data, so re-screening them is wasteful. A guard
		// rejection is terminal POLICY, not a retriable failure: re-fetching the
		// same track yields the same wrong-language lyrics, so we Complete the item
		// (so it is neither cached nor written, never retried, and does not trip the
		// circuit) rather than calling w.fail (retriable) or deferring it.
		if reject, reason := w.guardReject(item, song); reject {
			// The provider round-trip already recorded circuit success above (the
			// fetch worked; only the script policy rejected the result). Here we
			// just finalize the policy rejection: neither cached nor written, and
			// not retried.
			slog.Warn("worker guard rejected lyrics", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "reason", reason)
			if item.UpgradeQueued {
				// Nothing lands, so the row keeps describing the file (#553).
				return w.settleUpgradeTrip(ctx, item)
			}
			ctxNoCancel := context.WithoutCancel(ctx)
			w.stampLane(ctxNoCancel, item.ID, song)
			// Record WHY this row settled with nothing on disk, before Complete
			// while the row is still 'processing' (#655).
			//
			// Without this the row lands `done` with a NULL outcome_type, which
			// reports render as "unknown" -- indistinguishable from a legacy row
			// predating the column. That ambiguity is what #655 was filed about:
			// 3,182 rows carried it on prod, the UI could say nothing about them,
			// and NULL had quietly come to mean two different things.
			//
			// Recorded as its own value rather than reusing "unsynced": nothing was
			// written here, so classifying it as an artifact would be a lie that
			// reports would then count as coverage.
			//
			// ATOMIC, not a stamp-then-Complete pair. An earlier revision stamped
			// the outcome best-effort and completed regardless, which reproduced
			// the defect: a dropped stamp plus a successful Complete leaves the row
			// `done` with a NULL outcome_type. On failure the row is NOT completed
			// -- it fails and retries, and the guard will reject it again
			// deterministically, so a retry costs one provider round-trip and
			// cannot loop forever on a row that would otherwise settle unlabeled.
			w.clearWordTiming(ctxNoCancel, item)
			w.clearSyncTier(ctxNoCancel, item)
			outcome, settleErr := w.queue.SettleGuardRejected(ctxNoCancel, item.ID, reason)
			if settleErr != nil {
				return w.fail(ctx, item, fmt.Errorf("worker: settle guard-rejected item %d: %w", item.ID, settleErr))
			}
			if outcome != queue.Settled {
				// The worker holds this row in 'processing' and nothing else can
				// move it, so a non-Settled outcome means an invariant broke (a
				// concurrent writer, or the row pruned mid-flight). Release rather
				// than fail: failing would re-queue a row that may no longer exist.
				slog.Warn("worker guard rejection did not settle; releasing", "id", item.ID, "outcome", outcome)
				if relErr := w.queue.Release(ctxNoCancel, item.ID); relErr != nil {
					return fmt.Errorf("worker: release unsettled guard-rejected item %d: %w", item.ID, relErr)
				}
				w.consecutiveFailures = 0
				return nil
			}
			// Reset the failure backoff only after the terminal Complete durably
			// succeeds (mirroring the benign-miss and normal-success paths): a
			// prior transient w.fail must not keep later guard-rejected items in
			// backoff once the provider is demonstrably healthy.
			w.consecutiveFailures = 0
			return nil
		}
	}

	// Hand the writer the AUDIO FILE's duration so the accept-time timing guard
	// (#439) judges against ground truth. song.Track.TrackLength is the
	// PROVIDER's catalog length here -- the fetch overwrote Track wholesale --
	// which is the same length the lyric was timed against, so comparing to it
	// is near-circular and biases every verdict toward ok. resolvedTrack carries
	// what refreshRecordingIdentity re-read from the file's own tags.
	song.AudioDurationSeconds = resolvedTrack.TrackLength
	// The audio file, for the opt-in mtime bump after an in-place correction (#505).
	song.AudioPath = item.Inputs.SourcePath
	if item.UpgradeQueued {
		// The writer returns nil without writing on a quarantine, and on a
		// demotion whenever a sidecar is settled, which an upgrade trip's always
		// is (#553). Settle before stamping that verdict onto the kept file's row.
		//
		// A MISSING sidecar also reads as unsettled to the writer, so there a
		// mis-synced/degenerate candidate would have written the demoted .txt;
		// settling instead is safe (the row's file record is untouched) and
		// forgoes only that small gain.
		decision, verdict, _ := lyrics.DecidePromotion(song)
		if decision != lyrics.PromoteAsIs {
			return w.settleUpgradeTrip(ctx, item)
		}
		// A mis_synced row's file was judged against the audio's exact duration
		// (#1120). Only a synced result measured against the FILE's own duration
		// and found exactly ok may undo that: a catalog-length or unknown-duration
		// verdict fails open, and the row it stamps is never re-judged.
		if item.TimingOutcome == string(timing.MisSynced) && (resolvedTrack.TrackLength <= 0 || verdict != timing.Ok) {
			slog.Info("worker: mis_synced re-fetch not judged ok against the audio file; keeping the file", "id", item.ID, "audio_seconds", resolvedTrack.TrackLength, "verdict", verdict)
			return w.settleUpgradeTrip(ctx, item)
		}
	}
	paths := outputPaths(item.Inputs)
	var kept []*lyrics.KeptError
	write := w.writeFor(item)
	// landed records whether any output was written this pass: after one is,
	// a failure must never settle an upgrade trip back onto the OLD file
	// record (R2-M1), so it takes the ordinary fail/retry instead.
	landed := false
	var skipped []models.OutputPath // entries whose output directory is missing (#1430)
	var missingErr error
	for i, p := range paths {
		err := write(song, p.Filename, p.Outdir)
		if errors.Is(err, lyrics.ErrBlocked) && !landed && len(kept) == 0 && !heldByLaterPath(song, paths[i+1:]) {
			// The backstop caught a block marked mid-pass: settle as for an
			// all-blocked dispatch (an upgrade trip keeps its file record; #1395).
			// Only while NO output path holds a file from this pass, landed or
			// kept: a blocked row has no file, so with one it takes the ordinary
			// failure path below instead. The writer refuses on the block BEFORE
			// its no-downgrade guard, so a later path's file is never reported as
			// kept here; heldByLaterPath reads the disk for it.
			return w.settleBlocked(ctx, item)
		}
		if errors.Is(err, lyrics.ErrKeptBetter) {
			kept = append(kept, keptErrorOf(err))
			continue
		}
		if errors.Is(err, lyrics.ErrOutputDirMissing) {
			// Write the rest (#1430): one missing directory must not stop a valid
			// entry. The entry stays in the row, untouched; whether the row may
			// settle without it is decided after the loop.
			skipped = append(skipped, p)
			if missingErr == nil {
				missingErr = err
			}
			continue
		}
		if err != nil {
			err = fmt.Errorf("worker: write item %d output: %w", item.ID, scrubWritePaths(err))
			slog.Warn("worker write failed", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "outdir", p.Outdir, "filename", p.Filename, "error", err)
			return w.failPass(ctx, item, err, landed)
		}
		landed = true
	}
	if len(skipped) > 0 {
		// Settle past a missing directory ONLY when every skipped entry is
		// provably stale; a possible real second copy fails the row so it retries
		// and writes that copy when its directory returns (#1430).
		if (!landed && len(kept) == 0) || !w.skippedAllStale(ctx, item, skipped) {
			err := fmt.Errorf("worker: write item %d output: %w", item.ID, scrubWritePaths(missingErr))
			slog.Warn("worker write failed", "id", item.ID, "skipped_entries", len(skipped), "error", err)
			return w.failPass(ctx, item, err, landed)
		}
		slog.Info("worker: settling with provably stale output directories missing; entries left in the row", "id", item.ID, "skipped_entries", len(skipped))
	}
	if len(kept) == len(paths)-len(skipped) {
		// Every output already holds a better lyric (#553): nothing landed, so
		// the content stamps below would describe a file that is not there, the
		// lane is left naming whatever wrote the kept file, and the result is not
		// cached (see the store below).
		return w.completeKept(ctx, item, kept)
	}
	// PARTIAL KEEP (some output paths kept, at least one written) is stamped
	// from the WRITTEN result below: the row has one outcome_type/sync_tier/
	// provider_lane, and it describes the paths this completion changed. A kept
	// path may hold a better sidecar than the row then says. Known limitation;
	// multi-path rows are the minority and the kept file itself is intact.

	ctxNoCancel := context.WithoutCancel(ctx)
	// A cache hit stamps the lane of the fetch that stored the entry (#1207),
	// restored by lyrics.DecodeCachedSong. A laneless hit (a legacy entry, the
	// bucket-0 fallback, a dropped lane) CLEARS the row's lane instead: a retry
	// can carry the lane an earlier attempt stamped (a verify failure stamps the
	// rejected lane), and the sidecar just written has no [source:]. Non-fatal.
	if cacheHit && song.WinningLane == "" {
		if err := w.queue.ClearProviderLane(ctxNoCancel, item.ID); err != nil {
			slog.Warn("worker: clear provider lane failed", "id", item.ID, "error", err)
		}
	} else {
		w.stampLane(ctxNoCancel, item.ID, song)
	}
	if !cacheHit {
		// Cached only AFTER a write landed (#553). cache consumers are the
		// worker's own lookup (a hit re-runs the writer and settles with the
		// stored lane) and scan.Enqueuer.EnqueuePending (a hit marks the scan row done
		// with no enqueue at all). A result the no-downgrade guard refused
		// everywhere never reaches here (completeKept above returns first), so
		// it can never be served later as though it were what is on disk; the
		// entry that wrote the kept file, if any, stays the key's cache entry.
		//
		// A result the timing guard refuses writes nothing (#950), so it must not
		// be cached either: a cached copy would satisfy the next lookup for this
		// key as though it were a good hit. One arrives here only when no lane
		// produced anything better: after every lane answered, or after the
		// bounded wait on a lane that did not (deferRefusedUntried). The row then
		// settles terminal done below with timing_outcome=categorical, NOT
		// miss-backoff.
		//
		// A store failure fails the row AFTER the write: the retry re-fetches and
		// rewrites the same sidecar, which is idempotent.
		//
		// An instrumental-edition row stores nothing (usesCache): its entry
		// would be served to the sung twin under the same key.
		if usesCache(item) && !lyrics.RefusedByTimingGuard(song, resolvedTrack.TrackLength) {
			if err := w.store(ctx, resolvedTrack, song); err != nil {
				// The id and a class only: the artist, the title and the
				// error's text (which may carry them) are library metadata.
				slog.Warn("worker cache store failed", "id", item.ID, "error_class", cacheWriteErrClass(err))
				return w.failPass(ctx, item, err, landed)
			}
		}
	}
	// Record what was actually written (synced/unsynced/instrumental) before
	// Complete so reports classify by the real outcome instead of the
	// enqueue-time .lrc plan (#379). outcomeTypeFromSong mirrors WriteLRC's
	// branching; an empty result (nothing writable -- shouldn't reach here on
	// the success path) leaves outcome_type NULL. Non-fatal, like the other
	// pre-Complete stamps.
	if outcome := outcomeTypeFromSong(song); outcome != "" {
		if stampErr := w.queue.SetOutcomeType(ctxNoCancel, item.ID, outcome); stampErr != nil {
			slog.Warn("worker: stamp outcome type failed; continuing", "id", item.ID, "error", stampErr)
		}
	}
	// Record what the row was settled WITH, alongside outcome_type's what was
	// settled TO (#620). This is the only home for it on an unsynced settle: the
	// .txt is plain lyric text and carries no tag block, so without this the row
	// is indistinguishable from one written by the 2022 code.
	w.stampCompletionProvenance(ctxNoCancel, item.ID, song)
	// Record how the synced timing compared against the audio duration (#440).
	// The guard inside WriteLRC has ALREADY acted on this verdict (#439) -- a
	// MisSynced result landed as .txt and a categorical one was not written --
	// so this is the durable record of a decision, not an ignored observation.
	w.stampTimingOutcome(ctxNoCancel, item, song, lyrics.GuardDurationSeconds(song), w.verdictGeneration(cacheHit))
	// Judged over the entries that were not skipped as missing (#1430).
	written := withoutPaths(paths, skipped)
	w.stampWordTiming(ctxNoCancel, item, written, song)
	// A sync-tier stamp+clear double failure (CodeRabbit thread 4098910896,
	// #1085) must not reach Complete: the row would settle describing a file
	// this same completion may have just changed. Fail it via the same path
	// a failed Complete already takes, below.
	tier := w.ordinarySyncTier(written, song)
	if err := w.stampOrClearSyncTier(ctxNoCancel, item.ID, tier); err != nil {
		return w.failStuckItem(ctxNoCancel, item, capNever, err)
	}
	if err := w.queue.Complete(ctxNoCancel, item.ID); err != nil {
		return w.failStuckItem(ctxNoCancel, item, capLanded, fmt.Errorf("worker: complete item %d: %w", item.ID, err))
	}
	// Known drift (#1301): tier is counted even if its stamp failed and was cleared to NULL.
	// Delivered type (#1301): a fresh fetch that landed (upgrade trips too); not a cache hit or kept write.
	if !cacheHit {
		w.recordSourceEvent(ctxNoCancel, song.WinningLane, deliveredEvent(outcomeTypeFromSong(song), tier))
	}
	w.consecutiveFailures = 0
	return nil
}

// keptErrorOf returns the *lyrics.KeptError inside err, or an unjudged one for
// a bare ErrKeptBetter (a test double's): the rung is then unknown, and
// keptStamps stamps nothing it cannot read.
func keptErrorOf(err error) *lyrics.KeptError {
	var ke *lyrics.KeptError
	if errors.As(err, &ke) {
		return ke
	}
	return &lyrics.KeptError{}
}

// keptStamps maps the kept sidecar (the lowest rung among the kept paths, so
// an upgrade reader never sees a row claiming more than its weakest file) to
// the outcome_type and sync_tier that describe it. An unreadable .lrc stamps
// outcome synced with an unknown tier, matching scan reconcile-sync-tier's
// "leave unreadable NULL rather than guess".
func keptStamps(kept []*lyrics.KeptError) (outcome, tier string) {
	low := kept[0]
	for _, k := range kept[1:] {
		if k.OnDisk < low.OnDisk {
			low = k
		}
	}
	switch {
	case low.OnDisk == lyrics.RungNone:
		return "", ""
	case low.Synced && !low.Judged:
		return outcomeTypeSynced, ""
	case low.Synced && low.OnDisk == lyrics.RungWord:
		return outcomeTypeSynced, queue.SyncTierWord
	case low.Synced && low.OnDisk == lyrics.RungLine:
		return outcomeTypeSynced, queue.SyncTierLine
	case low.Synced:
		// A .lrc with no timestamps: the file is a .lrc, tiered unsynced (#1075).
		return outcomeTypeSynced, queue.SyncTierUnsynced
	case low.OnDisk == lyrics.RungInstrumental:
		return outcomeTypeInstrumental, ""
	default:
		return outcomeTypeUnsynced, ""
	}
}

// completeKept settles a row whose candidate the writer refused as a downgrade
// (lyrics.ErrKeptBetter, #553). Nothing was written, so every stamp comes from
// the kept FILE, never the refused result: outcome_type and sync_tier are
// re-derived from what the guard read on disk, because a reopen
// (queue.ReopenDoneRowTx: identity repair, the word-recheck scan reopen) has
// already cleared them and settling without them is the #655 NULL-outcome
// state. provider_lane is not touched: it still names the lane that wrote the
// kept file, or is NULL after a reopen (an unknown lane, which
// provenanceAgrees reads as no disagreement). timing_outcome is not touched
// either: no verdict was reached here, so it is NULL after a reopen (and a
// synced row then re-enters ListTimingBacklog, whose sweep judges exactly the
// kept file) or the verdict stamped when that same file was written.
func (w *Worker) completeKept(ctx context.Context, item queue.WorkItem, kept []*lyrics.KeptError) error {
	// One Info record, id only: library metadata stays off Info on this
	// unattended path. The artist/title/path for the same event is already the
	// writer's own Debug record ("keeping better lyrics already on disk"), the
	// only producer of a KeptError, so repeating it here would log it twice.
	slog.Info("worker kept better lyrics already on disk", "id", item.ID)
	ctxNoCancel := context.WithoutCancel(ctx)
	outcome, tier := keptStamps(kept)
	if outcome != "" {
		if err := w.queue.SetOutcomeType(ctxNoCancel, item.ID, outcome); err != nil {
			slog.Warn("worker: stamp kept outcome type failed; continuing", "id", item.ID, "error", err)
		}
	}
	if err := w.stampOrClearSyncTier(ctxNoCancel, item.ID, tier); err != nil {
		return w.failStuckItem(ctxNoCancel, item, capNever, err)
	}
	if err := w.queue.Complete(ctxNoCancel, item.ID); err != nil {
		return w.failStuckItem(ctxNoCancel, item, capKept, fmt.Errorf("worker: complete kept item %d: %w", item.ID, err))
	}
	w.consecutiveFailures = 0
	return nil
}

// capSettle says how failStuckItem may settle an upgrade trip at the cap.
type capSettle int

const (
	// capNever: the file-record columns may be stale, so the trip stays retryable.
	capNever capSettle = iota
	// capKept: the writer kept the better file; completed_at stays.
	capKept
	// capLanded: the writer replaced the file; completed_at is re-stamped.
	capLanded
)

// failStuckItem marks item failed and returns the resulting error, for a
// terminal pre-Complete step (Complete itself, or a stamp whose own failure
// path refused to settle the row) that cannot be retried in place. Shared so
// every call site above stay in lockstep.
//
// An upgrade trip applies the same attempt cap failPass does (#1119): the
// failure that reaches upgradeMaxAttempts settles the trip through
// SettleStuckUpgradeTrip instead of failing it, so a persistent Complete
// failure is bounded. capLanded/capKept are used only when the completion
// metadata is known consistent (a failed Complete, after every stamp landed):
// capLanded re-stamps completed_at for the file this pass wrote, capKept leaves
// it for the better file the writer kept. Both record the lanes' answer, as
// Complete does (a lane answered, or no file would exist). A failed
// stamp-and-clear of the sync tier passes capNever, because a settle leaves the
// file-record columns alone and would keep the PREVIOUS tier for a file this
// pass already rewrote, so that case stays retryable. A successful cap settle
// returns nil and leaves consecutiveFailures alone, like failPass's cap settle:
// the cause is logged and the drain continues. A settle error falls through to
// Fail, so the row never wedges.
func (w *Worker) failStuckItem(ctxNoCancel context.Context, item queue.WorkItem, how capSettle, cause error) error {
	if how != capNever && item.UpgradeQueued && item.Attempts+1 >= upgradeMaxAttempts {
		slog.Info("worker: upgrade trip could not complete; settling at the attempt cap", "id", item.ID, "attempts", item.Attempts+1, "error", cause)
		if settled, err := w.queue.SettleStuckUpgradeTrip(ctxNoCancel, item.ID, how == capLanded); err == nil && settled {
			return nil
		}
	}
	w.consecutiveFailures++
	if _, err := w.queue.Fail(ctxNoCancel, item.ID, classed(cause)); err != nil {
		return fmt.Errorf("worker: item %d and mark failed: %w", item.ID, errors.Join(cause, err))
	}
	return fmt.Errorf("worker: item %d (marked failed): %w", item.ID, cause)
}

// errVerificationRejected marks a verifier's rejection (a verdict), as opposed
// to a verifier error; word recheck settles the former absent (#982).
var errVerificationRejected = errors.New("worker: verification rejected lyrics")

func (w *Worker) verify(ctx context.Context, item queue.WorkItem, song models.Song, confidence float64) error {
	if w.verifier == nil || item.Inputs.SourcePath == "" || confidence >= w.verifyBelowConfidence {
		return nil
	}
	res, err := w.verifier.Verify(ctx, item.Inputs.SourcePath, song)
	if err != nil {
		return fmt.Errorf("worker: verify lyrics: %w", err)
	}
	slog.Debug("worker verification result", "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "similarity", res.Similarity, "accepted", res.Accepted)
	if !res.Accepted {
		return fmt.Errorf("%w: similarity %.3f", errVerificationRejected, res.Similarity)
	}
	return nil
}

// detectorLaneName mirrors orchestrator.NewDetectorLane's lane name. It is
// duplicated here (rather than exported from orchestrator) because the worker
// only needs it as an equality check on models.Song.WinningLane to recognize a
// song sourced fresh from the detector lane; see the RunOnce success-path
// routing above completeDetectorInstrumental.
const detectorLaneName = "detector"

// detectionEnabledFor resolves whether instrumental detection is enabled for
// item: the per-item stamp (item.DetectInstrumental) when set, falling back to
// the global default (detectInstrumentalDefault) when nil (NULL rows, e.g.
// pre-existing rows enqueued before the per-item column existed).
func (w *Worker) detectionEnabledFor(item queue.WorkItem) bool {
	detect := w.detectInstrumentalDefault
	if item.DetectInstrumental != nil {
		detect = *item.DetectInstrumental
	}
	return detect
}

// detectorPathFor resolves the audio path handed to the orchestrator's
// detector lane for item. It is deliberately empty when detection is disabled
// for this item, or when no source path is available, because NewDetectorLane's
// resolve func treats an empty path as a benign miss - this keeps the per-item
// DetectInstrumental override in the worker (which holds the item) without
// widening the lane dispatch signature to carry it. When detection is enabled
// but no classifier is configured, this logs an ERROR (loud-skip, never a
// silent no-op) and returns empty, mirroring the pre-lane detectInstrumental
// behavior this replaces.
func (w *Worker) detectorPathFor(item queue.WorkItem) string {
	if !w.detectionEnabledFor(item) {
		return ""
	}
	if w.audioDetector == nil {
		slog.Error("instrumental detection requested for item but no classifier is configured; skipping detection",
			"id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName)
		return ""
	}
	if strings.TrimSpace(item.Inputs.SourcePath) == "" {
		return ""
	}
	return item.Inputs.SourcePath
}

// refreshRecordingIdentity returns track with its recording disambiguators
// re-read from the item's source file. work_queue stores neither duration nor
// ISRC, so a queue-path track always arrives with TrackLength 0 and ISRC "";
// re-reading restores fetch-mode parity (#584) with no schema change, and stays
// correct if the file was retagged after enqueue.
//
// Fresh-when-present: a field is replaced only when the read produced a value, so
// a file whose album tag is absent cannot clear the album that migration 032
// backfilled onto the row (q_album is sent unconditionally). SpotifyID is never
// tag-derived and is left alone.
//
// Every non-success path returns track unchanged and is non-fatal: a metadata
// read must never fail or defer an item, because a vanished file is prune's
// business, not the fetch path's. A read error logs at Warn (loud-skip, mirroring
// detectorPathFor); a disabled enrichment switch and an absent source path are
// expected states and log nothing.
//
// ctx is threaded through to the best-effort duration-cache write (#441), which
// piggybacks on this read rather than reopening the file later. This is the
// caller's ordinary cancelable context, not the non-cancelable one that
// stampTimingOutcome/stampCompletionProvenance take: those run after the item's
// output is already on disk, where losing a bookkeeping write to cancellation
// would be a real loss. Here the cache write is a pure optimization: if it is
// skipped, the next pass simply re-reads the header, so there is nothing to
// protect from cancellation.
func (w *Worker) refreshRecordingIdentity(ctx context.Context, item queue.WorkItem, track models.Track) models.Track {
	if !w.enrichRecordingDefault || w.readMetadata == nil {
		return track
	}
	if strings.TrimSpace(item.Inputs.SourcePath) == "" {
		return track
	}
	meta, err := w.resolveMetadata(ctx, item.Inputs.SourcePath)
	if err != nil {
		// The read error can carry the source path, so only the row id is logged.
		slog.Warn("fetch-time metadata refresh failed; querying with enqueue-time identity",
			"id", item.ID)
		return track
	}
	if meta.TrackLength > 0 {
		track.TrackLength = meta.TrackLength
		// Bank the duration this read already paid for (#441). Best-effort: a
		// cache write must never fail or defer an item.
		w.recordDuration(ctx, item.Inputs.SourcePath, meta, meta.TrackLength)
	}
	if meta.ISRC != "" {
		track.ISRC = meta.ISRC
	}
	if meta.AlbumName != "" {
		track.AlbumName = meta.AlbumName
	}
	return track
}

// resolveMetadata returns the fetch-time recording disambiguators for path,
// preferring the metadata index over opening the audio file (#712).
//
// EVERY FAILURE FALLS THROUGH TO THE FILE READER, never to an error and never to
// empty facts. The cache is an optimization over a read that must still happen
// correctly: a miss, a stat failure, a stale row, or a database error all mean
// the same thing here -- this file needs reading -- so the only outcome that
// skips the open is a row that provably describes the file on disk now.
//
// THE STAT IS THE PRICE OF THE GUARANTEE. Validating a cached row requires the
// file's current (mtime, size), and work_queue stores neither, so a cache hit
// costs one os.Stat. That is deliberate rather than incidental: the fetch-time
// read exists to stop lyrics being pasted onto the wrong track, and serving it
// from a row that might describe a since-replaced file would trade the bug this
// path prevents for the I/O it costs. A stat is one syscall against an open plus
// a tag parse -- and, for a VBR file with no Xing header, a full-file read -- so
// the trade is heavily favorable while keeping the identity check exact.
func (w *Worker) resolveMetadata(ctx context.Context, path string) (scanner.AudioMetadata, error) {
	if w.metaCache == nil || w.statFile == nil {
		return w.readMetadata(path)
	}

	mtimeNano, size, serr := w.statFile(path)
	if serr != nil {
		// The file may still be readable through the normal path (a stat can fail
		// for reasons an open does not), and if it is not, readMetadata reports the
		// real error. Either way this is not the place to decide the item's fate.
		slog.Debug("metadata cache: stat failed, reading the file", "path", path, "error", serr)
		return w.readMetadata(path)
	}

	// THE CACHE KEY MUST BE CANONICAL, exactly as recordDuration's must (#643).
	// audio_metadata rows are written under
	// pathutil.RebaseUnderCanonicalRoot (index_metadata.go), i.e. absolute and
	// symlink-resolved, while item.Inputs.SourcePath arrives in two spellings: a
	// scan-enqueued item carries the CONFIGURED root's spelling, unresolved, and a
	// webhook item carries an already-resolved one. Querying the raw path
	// therefore MISSES EVERY ROW on a symlinked library root -- the shape #643 was
	// filed against (/music -> /mnt/array/music) -- which would make this cache a
	// silent no-op that still costs a stat and a query per item. It is a miss and
	// never a wrong hit (divergent keys cannot collide), so this is a performance
	// defect rather than a correctness one, but it would have removed the entire
	// benefit on the deployment that motivated the work.
	//
	// For a file reached through a symlink INSIDE the library this canonical key
	// differs from the walk-path key `scan index-metadata` writes, so the worker
	// may bank a second row for the same file (#1576); readers validate a row by
	// the caller's current mtime and size, so neither row can serve a stale hit.
	key := pathutil.CanonicalPath(path)

	facts, found, cerr := w.metaCache.Facts(ctx, key, mtimeNano, size)
	if cerr != nil {
		slog.Warn("metadata cache lookup failed; reading the file", "path", path, "error", cerr)
		return w.readMetadata(path)
	}
	if !found {
		return w.readAndBankMetadata(ctx, path, key, mtimeNano, size)
	}

	// A hit still yields the identity stamp, because recordDuration banks the
	// duration against it. Those are the stat values the row was matched on, so
	// the banked row describes the same file version the cache validated.
	return scanner.AudioMetadata{
		TrackLength: facts.TrackLength,
		ISRC:        facts.ISRC,
		AlbumName:   facts.Album,
		MTimeNano:   mtimeNano,
		SizeBytes:   size,
	}, nil
}

// readAndBankMetadata is the cache-miss read: it reads the file's tags and
// stores the result under key, so a later attempt on the same row is answered
// from audio_metadata instead of opening the file again (#1576). Without the
// write a file added since the last `scan index-metadata` is opened by every
// attempt.
//
// THE WHOLE READ IS BANKED, NEVER THE THREE FIELDS THE FETCH NEEDS. Record
// replaces every column and stamps the row as written by the current tag
// reader, so a partial row would blank composer, genre, year, track and disc
// while claiming to be current. That is why this goes through readFacts and
// why nothing is banked when only a caller-supplied MetadataReader is present.
//
// THE STAMP IS THE READ HANDLE'S OWN. facts.MTimeNano/SizeBytes are an fstat of
// the handle the tags came from, which is what `scan index-metadata` records
// too; a path stat taken here would describe whatever the path names now. The
// row is also written only when that stamp equals the stat the lookup just
// missed on. A difference means the file changed between the stat and the end
// of the read, so the bytes read may be a mix of two versions; the attempt
// keeps the values it read and the next one reads again. A zero stamp (the
// handle could not be statted) is never stored, as in recordDuration.
//
// A READ WHOSE DURATION PARSE FAILED IS NOT BANKED. scanner.ReadAudioFacts
// returns a nil error with TrackLength 0 and DurationErr set when the duration
// parser ran and failed, and that failure can be transient (an I/O error on a
// slow disk). This path runs unattended, so a row stamped current from it would
// pin duration 0 until the file itself changed. The cost is that a file whose
// duration is permanently unparsable is read again on every attempt, which is
// what happened before this write existed. A read with MultiValueErr set is
// not banked either: the row would pin the single-value fallback artist.
//
// A failed write is logged and nothing else: the attempt already has what it
// needs. The store's error text quotes the path, so only its class is logged.
// A write cut short by a canceled context is shutdown, not a fault, and logs
// at Debug; every other class logs at Warn. The write is synchronous and can
// wait up to the SQLite busy timeout before the fetch proceeds.
func (w *Worker) readAndBankMetadata(ctx context.Context, path, key string, mtimeNano, size int64) (scanner.AudioMetadata, error) {
	if w.readFacts == nil {
		return w.readMetadata(path)
	}
	facts, err := w.readFacts(path)
	if err != nil {
		return scanner.AudioMetadata{}, err
	}
	stamped := facts.MTimeNano != 0 || facts.SizeBytes != 0
	if stamped && facts.DurationErr == nil && facts.MultiValueErr == nil && facts.MTimeNano == mtimeNano && facts.SizeBytes == size {
		if rerr := w.metaCache.Record(ctx, key, facts); rerr != nil {
			class := cacheWriteErrClass(rerr)
			level := slog.LevelWarn
			if class == cacheWriteCanceled {
				level = slog.LevelDebug
			}
			slog.Log(ctx, level, "metadata cache write failed; the attempt continues", "error_class", class)
		}
	}
	return scanner.AudioMetadata{
		TrackLength: facts.TrackLength,
		ISRC:        facts.ISRC,
		AlbumName:   facts.Album,
		MTimeNano:   facts.MTimeNano,
		SizeBytes:   facts.SizeBytes,
	}, nil
}

// cacheWriteCanceled is the class of a write the context canceled.
const cacheWriteCanceled = "canceled"

// cacheWriteErrClass names the kind of a metadata-cache write error without
// printing it: the store wraps the file path into its message.
func cacheWriteErrClass(err error) string {
	switch {
	case errors.Is(err, context.Canceled):
		return cacheWriteCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	default:
		return "store"
	}
}

// recordDuration banks a fetch-time duration for the revalidation path (#441).
//
// The mtime/size stamp comes from meta (the scanner.AudioMetadata the fetch-time
// read already returned), not from a fresh os.Stat(path). By the time this runs,
// w.readMetadata has already opened, read, and closed the file (see
// scanner.ReadAudioMetadata), so a path-based stat here would re-resolve the
// path rather than describe the file the duration was actually read from -- the
// same write-tmp-then-rename hazard scanner.recordDuration guards against
// (internal/scanner/scanner.go). meta.MTimeNano/SizeBytes are stat'd from the
// still-open handle before it closes, so they always describe the read's own
// inode. A zero identity (stat on the handle failed) is skipped, matching how a
// zero duration is skipped: absence is how the table represents "unknown", and
// storing a guessed identity would let a wrong row validate as fresh forever.
//
// The cache KEY, unlike the stamp, is re-derived here via
// pathutil.CanonicalPath(path) (absolute, symlink-resolved), so a webhook item
// whose SourcePath was already EvalSymlinks-resolved by
// pathutil.ResolveWithinRoot (internal/server) and a scan-enqueued item whose
// SourcePath is the scanner's rebased-onto-canonical-root key (#643) land on
// the identical row for the same inode. One EvalSymlinks per fetched item is
// acceptable here (unlike the scanner's per-scan amortization): the file was
// just opened for the metadata read this call piggybacks on, so the extra
// resolve is not the cost this cache exists to avoid.
//
// Non-fatal at every step, matching the sibling stamp convention here: a
// bookkeeping write must never fail an item whose real work has succeeded.
func (w *Worker) recordDuration(ctx context.Context, path string, meta scanner.AudioMetadata, seconds int) {
	if w.durations == nil || seconds <= 0 || strings.TrimSpace(path) == "" {
		return
	}
	if meta.MTimeNano == 0 && meta.SizeBytes == 0 {
		slog.Debug("no file identity from fetch-time read; skipping duration cache", "path", path)
		return
	}
	key := pathutil.CanonicalPath(path)
	if err := w.durations.Record(ctx, key, meta.MTimeNano, meta.SizeBytes, seconds); err != nil {
		slog.Debug("duration cache write failed; continuing", "path", key, "error", err)
	}
}

// primeDetectorMemo hands the memoizing detector this row's stored scores so the
// detector lane can re-decide from them without re-running inference, when the
// stored detector_version still matches the current model version. A row missing
// either instrumental_result or detector_version has no reusable prior detection,
// so the memo is primed nil and runs live inference. No-op when no detector is
// configured. (#582)
func (w *Worker) primeDetectorMemo(item queue.WorkItem) {
	if w.detectorMemo == nil {
		return
	}
	if item.InstrumentalResult == nil || item.DetectorVersion == nil {
		w.detectorMemo.prime(nil)
		return
	}
	tel := &storedTelemetry{Version: *item.DetectorVersion}
	if item.DetectorGateComplete != nil {
		tel.GateComplete = *item.DetectorGateComplete
	}
	if item.DetectorMusicSum != nil {
		tel.MusicSum = *item.DetectorMusicSum
	}
	if item.DetectorVocalPeak != nil {
		tel.VocalPeak = *item.DetectorVocalPeak
	}
	if item.DetectorSpeechMean != nil {
		tel.SpeechMean = *item.DetectorSpeechMean
	}
	if item.DetectorVocalClass != nil {
		tel.VocalClass = *item.DetectorVocalClass
	}
	w.detectorMemo.prime(tel)
}

// stampDetectorMissTelemetry persists a not-instrumental detector verdict on the
// current row so later deferred passes re-decide from the stored scores instead
// of re-running YAMNet (#582). It writes only when the detector ran LIVE inference
// this pass (a reuse pass already has the telemetry stored) and returned a not-
// instrumental result carrying a model version. Non-fatal: a failed stamp only
// costs a re-inference next pass. No-op when no detector is configured.
func (w *Worker) stampDetectorMissTelemetry(ctxNoCancel context.Context, id int64) {
	if w.detectorMemo == nil {
		return
	}
	res, ran := w.detectorMemo.lastInference()
	// Skip a stamp unless the detector ran live inference this pass, returned a
	// not-instrumental verdict carrying a model version, AND the response was a
	// full one (Reusable): a degraded response's scores would wrongly re-decide
	// instrumental on a later reuse pass, so they must not be stored as reusable
	// telemetry (#582).
	if !ran || res.Instrumental || res.Version == "" || !res.Reusable {
		return
	}
	tel := queue.InstrumentalTelemetry{
		MusicSum:        res.Confidence,
		VocalPeak:       res.VocalConfidence,
		SpeechMean:      res.SpeechConfidence,
		VocalClass:      res.WinningVocalClass,
		DetectorVersion: res.Version,
		// Always true here: the Reusable guard above skips every degraded response.
		GateComplete: res.Reusable,
	}
	if err := w.queue.SetInstrumentalResult(ctxNoCancel, id, 0, tel); err != nil {
		slog.Warn("worker: stamp not-instrumental telemetry failed; will re-infer next pass", "id", id, "error", err)
	}
}

// settleDetectorInstrumental records a detector-sourced instrumental settle from
// the orchestrator result and completes the row, through the SAME transaction the
// offline backfills use. ctxNoCancel mirrors the prior stamp code so a canceled
// work context cannot drop the write.
//
// This was four separate non-atomic writes (SetProviderLane via recordHit, then
// SetInstrumentalResult, SetOutcomeType, and Complete), duplicating what
// queue.SettleInstrumental already did in one transaction for the backfills. The
// duplication had drifted: the lane stamp here was advisory, so a failed
// SetProviderLane logged a warning and let the row complete unattributed, which
// is one of the two ways a settled row ended up rendering with a blank lane in
// the reports UI. Sharing the transaction removes both the drift and every
// partially-written intermediate state.
//
// OwnedByWorker because Dequeue left this row in 'processing' and the worker
// holds it for the whole write; the backfills pass OwnedByBackfill for a row they
// do not own. That guard is the ONLY behavioral difference between the two.
func (w *Worker) settleDetectorInstrumental(ctxNoCancel context.Context, item queue.WorkItem, song models.Song) (queue.SettleOutcome, error) {
	tel := queue.InstrumentalTelemetry{
		MusicSum:        song.DetectorMusicSum,
		VocalPeak:       song.DetectorVocalPeak,
		SpeechMean:      song.DetectorSpeechMean,
		VocalClass:      song.DetectorVocalClass,
		DetectorVersion: song.DetectorVersion,
		GateComplete:    song.DetectorGateComplete,
	}
	outcome, err := w.queue.SettleInstrumental(ctxNoCancel, item.ID, tel, queue.OwnedByWorker)
	if err != nil {
		return outcome, fmt.Errorf("settle instrumental: %w", err)
	}
	return outcome, nil
}

// completeDetectorInstrumental finalizes a fresh detector-lane instrumental
// settle: cache-store the encoded song, write the instrumental marker to every
// output path, stamp the instrumental result/telemetry/outcome type, and
// complete the queue row. It mirrors the write/complete sequence the old inline
// detector branch used, now sourced from the orchestrator's song rather than a
// hand-built literal.
func (w *Worker) completeDetectorInstrumental(ctx context.Context, item queue.WorkItem, song models.Song) error {
	slog.Info("worker audio detector: instrumental track confirmed; writing marker", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "kind", "instrumental")
	paths := outputPaths(item.Inputs)
	var kept []*lyrics.KeptError
	write := w.writeFor(item)
	var skipped []models.OutputPath // entries whose output directory is missing (#1430)
	var missingErr error
	wrote := false
	// failWrite keeps the old behavior: a write failure is treated as a miss.
	failWrite := func(writeErr error) error {
		writeErr = fmt.Errorf("worker: write instrumental item %d output: %w", item.ID, scrubWritePaths(writeErr))
		slog.Warn("worker instrumental detection: write failed; treating as miss", "id", item.ID, "error", writeErr)
		if derr := w.requeueDeferred(ctx, item, writeErr); derr != nil {
			return derr
		}
		w.consecutiveFailures = 0
		return nil
	}
	for _, p := range paths {
		writeErr := write(song, p.Filename, p.Outdir)
		switch {
		case errors.Is(writeErr, lyrics.ErrKeptBetter):
			kept = append(kept, keptErrorOf(writeErr))
		case errors.Is(writeErr, lyrics.ErrOutputDirMissing):
			skipped = append(skipped, p)
			if missingErr == nil {
				missingErr = writeErr
			}
		case writeErr != nil:
			return failWrite(writeErr)
		default:
			wrote = true
		}
	}
	if len(skipped) > 0 {
		if (!wrote && len(kept) == 0) || !w.skippedAllStale(ctx, item, skipped) {
			return failWrite(missingErr)
		}
		slog.Info("worker instrumental detection: settling with provably stale output directories missing; entries left in the row", "id", item.ID, "skipped_entries", len(skipped))
	}
	if len(kept) == len(paths)-len(skipped) {
		// Real lyrics are already on disk everywhere (#553): no marker landed,
		// so recording an instrumental verdict would contradict the files.
		return w.completeKept(ctx, item, kept)
	}
	ctxNoCancel := context.WithoutCancel(ctx)
	// A detector-sourced instrumental is deliberately NOT cache-stored. The
	// Detector* telemetry block that makes this verdict replayable carries
	// `json:"-"` on models.Song, and lyrics.DecodeCachedSong drops a stored
	// "detector" lane (#1207), so a stored entry would decode as a bare
	// Instrumental=1 song. A later cache HIT on it would miss the detector
	// routing at the call site and complete the item having written the marker
	// but stamped no instrumental_result and no provenance - permanently, for
	// every future track sharing this artist/track/duration key.
	//
	// The alternative (serialize the block and restore it on the hit path) was
	// weighed and declined: it would let a cache hit resurrect a stale detector
	// positive, and would need a cache-generation bump to retire existing rows.
	// Re-running the detector on a later track is far cheaper than a
	// permanently unreplayable cache row.
	//
	// Provenance is stamped BEFORE the settle, not after. It is advisory (a failed
	// provenance write must not defer a settle whose marker is already on disk),
	// but the settle now COMPLETES the row in the same transaction, so anything
	// that must land on a row still in 'processing' has to be written first. The
	// old ordering stamped it between the required stamps and Complete; that gap
	// no longer exists.
	//
	// This path records the WRITER VERSION plus whatever ISRC/MBID the incoming
	// track already held (the detector lane carries them, #530). A detector
	// settle resolves no identifiers of its own (there is no provider result),
	// and it never carries a fetch time: song.FetchedAt is assigned inside the
	// !cacheHit block further down runOne, which this branch has already
	// returned before reaching. So fetched_at stays NULL here, and a detector row
	// is indistinguishable from a legacy (pre-#1207) cache hit on that column
	// alone -- use provider_lane / instrumental_result to tell them apart. The
	// detector's own timing lives in completed_at and the detector telemetry, so
	// nothing is lost by not inventing one here.
	w.stampCompletionProvenance(ctxNoCancel, item.ID, song)
	w.clearWordTiming(ctxNoCancel, item)
	w.clearSyncTier(ctxNoCancel, item)
	// Settle only AFTER the marker write succeeded (a failed WriteLRC above
	// requeues and returns before here), so a transient write error never leaves a
	// row tagged instrumental with stale telemetry.
	//
	// The settle is REQUIRED, not best-effort: completing the row without it would
	// retire the work item while leaving no record that the detector was what
	// settled it, so the verdict would be neither auditable nor reproducible and
	// no later pass would revisit it. On failure, defer and retry -- the marker
	// file is already written and WriteLRC is idempotent, so the retry re-runs the
	// write harmlessly and gets another chance.
	outcome, settleErr := w.settleDetectorInstrumental(ctxNoCancel, item, song)
	if settleErr != nil {
		slog.Warn("worker instrumental detection: settle failed; deferring for retry", "id", item.ID, "error", settleErr)
		if derr := w.requeueDeferred(ctx, item, settleErr); derr != nil {
			return derr
		}
		w.consecutiveFailures = 0
		return nil
	}
	// A worker-owned settle should always match: Dequeue put this row in
	// 'processing' and nothing else can move it while the worker holds it. Anything
	// else means an invariant broke (a concurrent writer, or a row pruned
	// mid-flight).
	//
	// RELEASING IS REQUIRED, NOT COSMETIC. Logging alone would STRAND the row: the
	// settle folded Complete into itself, so a non-Settled outcome leaves the row
	// in 'processing', and nothing ever reclaims that status -- Dequeue selects
	// only ('pending','failed','deferred') and ListUnclassified requires
	// 'deferred'. The row would be invisible to BOTH the worker and the backfill
	// forever, with its marker on disk and no verdict recorded. The pre-unification
	// code could not produce this: Complete errored on a non-'processing' row and
	// the caller then failed it, which moved it somewhere re-dequeueable. Release
	// restores prev_status so the row is retryable, keeping that property.
	//
	// The marker stays on disk either way: the detector's verdict was real, and a
	// later pass rewrites it idempotently.
	switch outcome {
	case queue.Settled:
		// A detector settle is a delivered instrumental for the detector lane (#1301).
		w.recordSourceEvent(ctxNoCancel, song.WinningLane, queue.SourceEventInstrumental)
	case queue.SettleAlreadyInstrumental, queue.SettleRowGone:
		// The row is NOT in 'processing' any more -- a peer settled it, or it was
		// pruned -- so there is nothing to strand and nothing to release. Releasing
		// anyway would be guaranteed to fail (Release is itself guarded on
		// 'processing' and reports ErrNoRows when it matches nothing) and would emit
		// a "may be stuck" error for a row that demonstrably is not stuck. Both are
		// benign races, so they are recorded at Info.
		slog.Info("worker instrumental detection: settle did not apply; the row is no longer ours",
			"id", item.ID, "outcome", outcome)
	default:
		slog.Warn("worker instrumental detection: settle did not apply; releasing the row so it is not stranded in processing",
			"id", item.ID, "outcome", outcome)
		if relErr := w.queue.Release(ctxNoCancel, item.ID); relErr != nil {
			// Here the row was expected to still be ours, so a failed release IS the
			// stranding case: it means the row moved under us or the DB is unhealthy,
			// and neither is recoverable from this call site.
			slog.Error("worker instrumental detection: could not release an unsettled row; it may be stuck in processing",
				"id", item.ID, "error", relErr)
		}
	}
	w.consecutiveFailures = 0
	return nil
}

// song looks up or fetches lyrics for track. The caller is responsible for
// resolving the matching artist (see RunOnce); song uses track verbatim for both
// the cache lookup and the provider query so the cache read/write keys agree.
func (w *Worker) song(ctx context.Context, track models.Track, sourcePath string, bypassCache bool) (models.Song, bool, error) {
	if !bypassCache {
		// LookupAccepted (#952), not Lookup: a build before #950 cached a lyric
		// ahead of the timing guard, so the row itself can be one the guard would
		// refuse. Deciding that INSIDE the lookup, via the same
		// lyrics.RefusedByTimingGuard predicate the scan-side enqueuer uses, means
		// a refused row reads as sql.ErrNoRows here too and is never counted as a
		// served /metrics hit -- serving it would settle the row with nothing
		// written and never consult a lane.
		//
		// accept decodes the row it is judging and stashes the result in
		// decoded, so the caller can return it directly on a successful lookup
		// rather than decoding the same JSON a second time. accept may now run
		// up to twice (an exact-bucket row can be refused and fall through to
		// the bucket-0 fallback, #952 finding 2), so decoded is overwritten on
		// every invocation and the accepted call is always the last one to run
		// before LookupAccepted returns success -- there is no invocation after
		// it whose (refused) decode could clobber it.
		var decoded models.Song
		_, err := w.cache.LookupAccepted(ctx, track.ArtistName, track.TrackName, normalize.DurationBucket(track.TrackLength),
			func(raw string) bool {
				decoded = lyrics.DecodeCachedSong(raw, track)
				// A blocked entry reads as a miss, like a timing-refused one (#1394).
				// The row identity on ctx keys the block (DecodeCachedSong restores
				// the stored provider track, which may be spelled differently).
				decoded = lyrics.StampBlockIdentity(ctx, decoded)
				if w.blocks != nil && w.blocks.SongBlocked(ctx, decoded) {
					return false
				}
				return !lyrics.RefusedByTimingGuard(decoded, track.TrackLength)
			})
		if err == nil {
			return decoded, true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return models.Song{}, false, fmt.Errorf("worker: lookup cache: %w", err)
		}
		slog.Debug("worker: cache miss (or timing-refused entry); dispatching instead",
			"artist", track.ArtistName, "track", track.TrackName)
	}

	// Dispatch through the orchestrator. The lane owns the circuit interaction:
	// it short-circuits an open breaker (returning orchestrator.ErrLaneUnavailable
	// without calling the provider), emits the half-open probe note, trips on a
	// throttle, resets the ramp on a benign miss, and records success. The worker
	// only maps the returned outcome onto its queue side-effects (see RunOnce).
	// The orchestrator returns the best-available result (possibly instrumental)
	// when no lane is suitable, so the worker still writes the instrumental marker
	// fallback exactly as before.
	song, err := w.currentOrch().FindLyrics(ctx, track, sourcePath)
	if err != nil {
		// Propagate the orchestrator's song even on error: on the benign-miss path
		// it carries song.LaneAttempts (every attempted lane missed this track),
		// which the worker persists for the true per-track hit-rate (#282). The
		// caller only reads LaneAttempts on the benign-miss branch; other error
		// branches ignore the song, so carrying it here is harmless.
		return song, false, err
	}
	return song, false, nil
}

// maxRefusedWaits bounds how many times a row whose only result is
// timing-refused is parked while a lane did not answer (#950). It counts the
// row's own refused_waits column (queue.DeferRefused), never attempts or
// miss_count, so a transport history cannot shorten the wait and the wait cannot
// spend the miss-retirement budget. Each wait is the breaker's cap
// (circuitOpenDuration). The guarantee is a BOUNDED wait, not a guaranteed
// probe: the breaker has passed its half-open window by the next claim only if
// no other row re-tripped it meanwhile, and under a sustained outage another
// row will, so every wait can be spent without the lane ever being asked. The
// row then settles done + categorical as before #950, logged at Warn with the
// untried lane (deferRefusedUntried). Retrying such a row later (miss-backoff or
// a findable marker) is the #950 follow-up. A lane that never recovers settles
// the row in hours rather than cycling it forever.
const maxRefusedWaits = 3

// providerReopenWait is how long until the first provider lane's breaker may be
// probed again, read from the breakers themselves. With no provider breaker
// reporting a reopen still ahead (the window lapsed since the dispatch), it is
// the breaker's shortest window, so a parked row is never ready at once (a
// zero wait would hand the pass the same row again without a pause).
func (w *Worker) providerReopenWait() time.Duration {
	now := w.now()
	var wait time.Duration
	for _, l := range w.lanes {
		if d := l.Breaker().OpenUntil().Sub(now); d > 0 && (wait == 0 || d < wait) {
			wait = d
		}
	}
	if wait > 0 {
		return wait
	}
	if w.circuitBackoffBase > 0 {
		return w.circuitBackoffBase
	}
	return defaultCircuitBackoffBase
}

// parkUnaskedRow sets aside a row no provider was asked about, every provider
// lane having been skipped on an open breaker, when the detector lane is
// healthy: it called the row not instrumental, or was not asked about it
// (#1502). No miss and no attempt is charged, and the row leaves the ready set
// until a provider may be probed again (providerReopenWait). It returns nil so
// the drain pass goes on to the next row: releasing the row with no wait would
// hand the same row back on every poll, and the detector would never reach an
// instrumental queued behind it.
//
// Cost: every row parked in one outage becomes ready at the same instant, the
// breaker's reopen, and is parked again if the probe fails. Each re-ask of a
// row the detector judges is decided from the stored scores, with no audio
// read, only where memoDetector.canReuse holds (a gate-complete stamp from the
// current model version). Any other such row (a degraded response, which is
// never stamped, or a model version change) re-runs live inference, an audio
// read, once per breaker window for as long as the outage lasts.
func (w *Worker) parkUnaskedRow(ctx context.Context, item queue.WorkItem) error {
	wait := w.providerReopenWait()
	if err := w.queue.ReleaseUntil(context.WithoutCancel(ctx), item.ID, wait); err != nil {
		return fmt.Errorf("worker: park item %d with no provider available: %w", item.ID, err)
	}
	w.lastItemContactedProvider = false // no provider request: no pacing wait
	slog.Debug("worker: no provider is available and the detector cannot settle the row; row set aside", "id", item.ID, "wait", wait)
	return nil
}

// deferRefusedUntried handles orchestrator.ErrTimingRefusedUntried. Below the
// budget it parks ONLY this row (queue.DeferRefused moves it out of the ready
// set) and reports handled=true with a nil error, so the drain pass continues
// with the next row -- unlike errLanesUnavailable / errThrottled, which idle
// the whole pass. consecutiveFailures is reset, not bumped: a lane answered, so
// the worker is not in a failure backoff. With the budget spent it reports
// (false, nil) and the caller settles the carried song. A row no longer in
// 'processing' is left alone; any other queue error takes the ordinary fail path.
// handled=true means RunOnce is finished with the row and returns err.
func (w *Worker) deferRefusedUntried(ctx context.Context, item queue.WorkItem, cause error) (handled bool, err error) {
	deferred, qerr := w.queue.DeferRefused(context.WithoutCancel(ctx), item.ID, w.circuitOpenDuration, maxRefusedWaits, cause.Error())
	switch {
	case errors.Is(qerr, sql.ErrNoRows):
		slog.Warn("worker: timing-refused row no longer processing; leaving it", "id", item.ID)
		return true, nil
	case qerr != nil:
		return true, w.fail(ctx, item, fmt.Errorf("worker: defer timing-refused item %d: %w", item.ID, qerr))
	case deferred:
		w.consecutiveFailures = 0
		slog.Debug("worker: timing-refused result parked for a lane that did not answer",
			"id", item.ID, "wait", w.circuitOpenDuration, "cause", cause)
		return true, nil
	}
	// The budget is spent with a lane still untried: the row settles terminal
	// done without that lane ever being asked (see maxRefusedWaits). Warn with
	// the lane and row id so an operator can find and re-queue these rows.
	var ru *orchestrator.RefusedUntriedError
	lane := ""
	if errors.As(cause, &ru) {
		lane = ru.Lane
	}
	slog.Warn("worker: settling timing-refused result with a lane still untried; wait budget spent",
		"id", item.ID, "untried_lane", lane, "cause", cause)
	return false, nil
}

func (w *Worker) store(ctx context.Context, track models.Track, song models.Song) error {
	encoded, err := encodeSong(song)
	if err != nil {
		return err
	}
	if err := w.cache.Store(ctx, track.ArtistName, track.TrackName, normalize.DurationBucket(track.TrackLength), encoded); err != nil {
		return fmt.Errorf("worker: store cache: %w", err)
	}
	return nil
}

// releaseAfterThrottle performs the queue side-effects for a throttle / auth /
// renewal outcome whose breaker the lane has ALREADY tripped and logged: it
// clears the stale consecutive-failure state (a throttle is not the song's
// fault, and the circuit's geometric ramp is the backoff mechanism) and
// releases the dequeued item back to the pending pool. A non-nil return means
// Release failed and the item is orphaned in 'processing', so RunOnce must
// surface the failure to the outer loop rather than swallow it as errQueueEmpty.
//
// The breaker classification, ramp, and operator-facing logs now live in the
// lane (internal/orchestrator.Lane); this method owns only the queue effects.
func (w *Worker) releaseAfterThrottle(ctx context.Context, item queue.WorkItem) error {
	w.consecutiveFailures = 0
	w.lastFailID = 0
	w.lastFailArtist = ""
	w.lastFailTrack = ""
	if releaseErr := w.queue.Release(context.WithoutCancel(ctx), item.ID); releaseErr != nil {
		return fmt.Errorf("worker: release item %d after circuit open: %w", item.ID, releaseErr)
	}
	return nil
}

// fail records a work item's hard failure -- EXCEPT when the "failure" is this
// process shutting down, in which case the item is released back to the queue
// instead (#733).
//
// A shutdown cancellation is not the item's verdict. Worker.run already treats
// it correctly at the loop level, but the item in flight when the signal arrived
// was still driven through this path, stamping 'context canceled' onto the row
// and parking it in the failed bucket -- indistinguishable on the Failure
// Analysis report from a genuine hard error, and accruing one such row per
// unlucky restart. Releasing restores the row's prior status and clears the
// error, so the next run picks it up with no residue and no attempt consumed.
//
// THE DISCRIMINATOR IS BOTH HALVES, AND THAT IS THE WHOLE CARE HERE. The parent
// context must be canceled AND the cause must be that cancellation:
//
//   - ctx.Err() alone is not enough: an item that genuinely failed microseconds
//     before the signal arrived would have its real error discarded and be
//     silently released, losing a defect the operator needed to see.
//   - The error value alone is not enough either: a per-request
//     context.DeadlineExceeded is a REAL provider failure and must keep counting
//     as one. Keying on the error alone would swallow every provider timeout --
//     a far worse bug than the cosmetic one this fixes.
func (w *Worker) fail(ctx context.Context, item queue.WorkItem, cause error) error {
	return w.failPass(ctx, item, cause, false)
}

// failPass is fail with the pass's write state: landed means an output was
// already written this pass, so an upgrade trip must not be settled back onto
// the old file record (#553 R2-M1) and takes the ordinary fail/retry.
func (w *Worker) failPass(ctx context.Context, item queue.WorkItem, cause error, landed bool) error {
	// errors.Is(ctx.Err(), context.Canceled), NOT ctx.Err() != nil. The looser
	// form admits a parent that expired by DEADLINE, which is a timeout rather
	// than a shutdown: a caller that ever wraps the worker context in a
	// WithTimeout would see its timed-out items released instead of failed, and
	// the timeout would go unrecorded. Verified against a real expired
	// WithTimeout parent -- the loose form takes this branch, the strict one does
	// not.
	if errors.Is(ctx.Err(), context.Canceled) && errors.Is(cause, context.Canceled) {
		// Not a failure: do not touch consecutiveFailures or the last-failure fields,
		// or a few restarts would put the next run into a backoff it never earned.
		// WithoutCancel because the release must land despite the canceled parent --
		// the same reason every other queue effect on this path uses it.
		if err := w.queue.Release(context.WithoutCancel(ctx), item.ID); err != nil {
			return fmt.Errorf("worker: release item %d after shutdown: %w", item.ID, err)
		}
		slog.Info("worker: released in-flight item on shutdown", "id", item.ID)
		return nil
	}
	if item.UpgradeQueued && !landed && (errors.Is(cause, errVerificationRejected) || item.Attempts+1 >= upgradeMaxAttempts) {
		// A verifier verdict will not change on retry, and a settled file does
		// not need an hourly retry forever: settle the trip, file untouched (#553).
		// A settle error falls through to Fail, so the row never wedges.
		slog.Info("worker: upgrade re-fetch failed; keeping the file on disk", "id", item.ID, "attempts", item.Attempts+1, "error", cause)
		// Only a verifier verdict is an answer; the cap is transport failures.
		answered := errors.Is(cause, errVerificationRejected)
		if settled, err := w.queue.SettleUpgradeTrip(context.WithoutCancel(ctx), item.ID, answered); err == nil && settled {
			return nil
		}
	}
	w.consecutiveFailures++
	w.lastFailID = item.ID
	w.lastFailArtist = item.Inputs.Track.ArtistName
	w.lastFailTrack = item.Inputs.Track.TrackName
	if _, err := w.queue.Fail(context.WithoutCancel(ctx), item.ID, classed(cause)); err != nil {
		return fmt.Errorf("worker: fail item %d after %v: %w", item.ID, cause, err)
	}
	return nil
}

// OutputHealer is the worker's seam to the library-root and stale-output_paths
// checks (#1430), implemented by prune.Pruner. A nil healer disables the mount
// guard, the missing-directory preflight, and settling past a missing entry.
type OutputHealer interface {
	// HealOutputPaths rewrites a SINGLE-entry output_paths whose directory is
	// gone to the row's own path when that is provable. It never removes an
	// entry: healed=false leaves the row as it was.
	HealOutputPaths(ctx context.Context, id int64, sourcePath, outdir, filename string, paths []models.OutputPath) (_ []models.OutputPath, healed bool, _ error)
	// LibraryRoots lists the configured library roots. It reads the database
	// only; the worker caches the answer.
	LibraryRoots(ctx context.Context) ([]string, error)
	// RootOnline reports whether that one root is present and populated.
	RootOnline(root string) bool
	// EntryProvablyStale reports whether a missing-directory entry is provably a
	// stale path rather than a real second copy; rootOnline answers per root.
	EntryProvablyStale(ctx context.Context, id int64, sourcePath string, e models.OutputPath, rootOnline func(root string) bool) (bool, error)
	// SourceStateOf says whether a source file is present, provably gone (fresh
	// root probe, resolved root, intact subtree), or unproven (#1597).
	SourceStateOf(ctx context.Context, sourcePath string) (prune.SourceState, error)
}

// SetOutputHealer installs the healer; nil disables the offline-library guard,
// the missing-directory preflight and heal, and settling past a stale entry.
func (w *Worker) SetOutputHealer(h OutputHealer) { w.healer = h }

const (
	// rootOnlineTTL bounds how long one root's online answer, and the cached
	// library-root list, are reused. A pass drains many rows, so this is what
	// stops a spun-down array being probed (and the libraries table re-read)
	// once per row; it is a TTL, not a per-pass reset, so a long-running pass
	// still notices a remount.
	rootOnlineTTL = time.Minute
	// libraryOfflineWait is how long a row whose root is offline is set aside.
	libraryOfflineWait = 5 * time.Minute
)

type rootAnswer struct {
	online bool
	at     time.Time
}

// offlineNote tracks the per-root offline log line: when it last fired and how
// many rows were set aside since.
type offlineNote struct {
	at     time.Time
	parked int
}

// libraryRoots returns the configured roots, cached for rootOnlineTTL.
func (w *Worker) libraryRoots(ctx context.Context) ([]string, error) {
	now := w.now()
	if w.rootList != nil && now.Sub(w.rootListAt) < rootOnlineTTL {
		return w.rootList, nil
	}
	roots, err := w.healer.LibraryRoots(ctx)
	if err != nil {
		return nil, err
	}
	if roots == nil {
		roots = []string{} // cache an empty list too: non-nil marks it loaded
	}
	w.rootList, w.rootListAt = roots, now
	w.refreshRootAliases(roots)
	return roots, nil
}

// refreshRootAliases remembers, per configured root, the symlink-resolved
// spelling from the last time it resolved. Webhook rows carry the resolved path
// (pathutil.ResolveWithinRoot via server.confinedPayloadPath) while the roots
// are the configured spelling, so a row must match under either. A resolve that
// fails keeps the previous alias, since the target is missing exactly when the
// mount is offline. A root that has never resolved has no alias, so a row with
// the resolved spelling goes unguarded until one resolve succeeds (the symlink
// is local, so that happens whenever the mountpoint directory exists). Only the
// root's own symlink is followed: no walk, no log line.
func (w *Worker) refreshRootAliases(roots []string) {
	if w.rootAlias == nil {
		w.rootAlias = map[string]string{}
	}
	spellings := make([]string, 0, 2*len(roots))
	owner := map[string]string{}
	for _, r := range roots {
		spellings = append(spellings, r)
		if resolved, err := filepath.EvalSymlinks(filepath.Clean(r)); err == nil {
			w.rootAlias[r] = resolved
		}
		if alias := w.rootAlias[r]; alias != "" && alias != filepath.Clean(r) {
			spellings = append(spellings, alias)
			owner[alias] = r
		}
	}
	w.rootSpellings, w.spellingOwner = spellings, owner
}

// rootIsOnline answers for ONE library root, caching the answer for rootOnlineTTL.
func (w *Worker) rootIsOnline(root string) bool {
	now := w.now()
	if a, ok := w.rootCache[root]; ok && now.Sub(a.at) < rootOnlineTTL {
		return a.online
	}
	if w.rootCache == nil {
		w.rootCache = map[string]rootAnswer{}
	}
	online := w.healer.RootOnline(root)
	w.rootCache[root] = rootAnswer{online: online, at: now}
	return online
}

// noteOffline records one row set aside for root and logs at most once per root
// per TTL, with the count since the last line, so an offline library of N rows
// does not write N lines every wait. The line carries no path.
func (w *Worker) noteOffline(root string) {
	now := w.now()
	if w.offlineNotes == nil {
		w.offlineNotes = map[string]*offlineNote{}
	}
	n := w.offlineNotes[root]
	if n == nil {
		n = &offlineNote{}
		w.offlineNotes[root] = n
	}
	n.parked++
	if !n.at.IsZero() && now.Sub(n.at) < rootOnlineTTL {
		return
	}
	slog.Warn("worker: library root offline; rows set aside without a fetch or an attempt", "rows", n.parked, "wait", libraryOfflineWait)
	n.at, n.parked = now, 0
}

// parkIfLibraryOffline sets item aside and reports true when the library root
// holding its source is absent: an unmounted share is not the row's failure, so
// no fetch, no attempt, and the pass goes on to the next row (#1430). Only the
// row's own root is checked. A lookup error falls through so a database hiccup
// never stalls the queue. Logs carry no path.
func (w *Worker) parkIfLibraryOffline(ctx context.Context, item queue.WorkItem) (bool, error) {
	if w.healer == nil || item.Inputs.SourcePath == "" {
		return false, nil
	}
	if _, err := w.libraryRoots(ctx); err != nil {
		slog.Warn("worker: library root lookup failed; proceeding", "id", item.ID, "error", err)
		return false, nil
	}
	root, ok := pathutil.ContainingRoot(w.rootSpellings, item.Inputs.SourcePath)
	if !ok {
		return false, nil
	}
	if configured, isAlias := w.spellingOwner[root]; isAlias {
		root = configured // the probe, its cache and the log note use the configured root
	}
	if w.rootIsOnline(root) {
		delete(w.offlineNotes, root) // back online: the next outage logs at once
		return false, nil
	}
	if relErr := w.queue.ReleaseUntil(context.WithoutCancel(ctx), item.ID, libraryOfflineWait); relErr != nil {
		return true, fmt.Errorf("worker: park item %d with library root offline: %w", item.ID, relErr)
	}
	w.noteOffline(root)
	return true, nil
}

// skippedAllStale reports whether every missing-directory entry skipped this
// pass is provably stale (prune.EntryProvablyStale). Without a healer, or on any
// error, it is false: the caller then fails the row as main always did (#1430).
func (w *Worker) skippedAllStale(ctx context.Context, item queue.WorkItem, skipped []models.OutputPath) bool {
	if w.healer == nil {
		return false
	}
	for _, e := range skipped {
		stale, err := w.healer.EntryProvablyStale(context.WithoutCancel(ctx), item.ID, item.Inputs.SourcePath, e, w.rootIsOnline)
		if err != nil {
			slog.Warn("worker: stale-entry check failed; failing the row", "id", item.ID, "error", err)
			return false
		}
		if !stale {
			return false
		}
	}
	return true
}

// preflightOutputs decides the missing-directory outcome BEFORE the fetch. If
// no output directory exists it first tries the single-entry heal (#921 shape);
// when that does not apply, ok=false and the caller fails the row without a
// provider request. It returns item with a healed output_paths. It never removes
// an entry. Without a healer it is a no-op.
func (w *Worker) preflightOutputs(ctx context.Context, item queue.WorkItem) (_ queue.WorkItem, ok bool) {
	if w.healer == nil {
		return item, true
	}
	paths := outputPaths(item.Inputs)
	for _, p := range paths {
		if _, err := os.Stat(p.Outdir); !errors.Is(err, fs.ErrNotExist) {
			return item, true // present, or unreadable: let the write decide
		}
	}
	healed, did, err := w.healer.HealOutputPaths(context.WithoutCancel(ctx), item.ID, item.Inputs.SourcePath, item.Inputs.Outdir, item.Inputs.Filename, paths)
	if err != nil {
		slog.Warn("worker: heal output_paths failed", "id", item.ID, "error", err)
		return item, false
	}
	if !did {
		return item, false
	}
	slog.Info("worker: output_paths healed", "id", item.ID, "entries", len(healed))
	item.Inputs.OutputPaths = healed
	return item, true
}

// goneConfirmAfter is how old a row's source-gone mark must be before a later
// claim that finds the source gone again retires the row (#1597, #1720). A
// failed row is rescheduled by exactly this; upgrade trips are at least a week
// apart under the sweep hold.
const goneConfirmAfter = 24 * time.Hour

// settleGone handles a row whose output directories are all missing. It asks prune's authority (OutputHealer.SourceStateOf: a fresh root
// probe, resolved symlink roots, an intact subtree) whether the source is gone.
// handled=false means the caller fails the row as before; a source found
// present also drops any pending mark. Gone goes to SettleGoneUpgradeTrip or
// FailGoneSource: the first sighting marks the row, a later one retires it.
// Neither touches consecutiveFailures: a missing file says nothing about a
// provider, and that backoff pauses the whole queue.
func (w *Worker) settleGone(ctx context.Context, item queue.WorkItem) (handled bool, _ error) {
	state, err := w.healer.SourceStateOf(context.WithoutCancel(ctx), item.Inputs.SourcePath)
	if err != nil {
		slog.Warn("worker: could not check whether the source file is gone", "id", item.ID, "error", err)
		return false, nil
	}
	switch state {
	case prune.SourcePresent:
		w.clearGoneMark(ctx, item)
		return false, nil
	case prune.SourceGone:
	default:
		return false, nil
	}
	settle := w.queue.FailGoneSource
	if item.UpgradeQueued {
		settle = w.queue.SettleGoneUpgradeTrip
	}
	out, err := settle(context.WithoutCancel(ctx), item.ID, goneConfirmAfter)
	if err != nil {
		return true, w.fail(ctx, item, fmt.Errorf("worker: settle item %d with source gone: %w", item.ID, err))
	}
	switch out {
	case queue.GoneRetired:
		slog.Warn("worker: source file stayed gone across two sightings; retired the row without a fetch", "id", item.ID)
	case queue.GoneMarked:
		slog.Warn("worker: source file and output directory are gone; marked the row for a second sighting", "id", item.ID)
	case queue.GoneNotTrip:
		slog.Debug("worker: row moved on before its gone source was settled; nothing changed", "id", item.ID)
	}
	w.lastItemContactedProvider = false // no provider request: no pacing wait
	return true, nil
}

// clearGoneMark drops a pending source-gone sighting. A failure only delays a
// retire-on-recovery decision, so it is logged, never fatal.
func (w *Worker) clearGoneMark(ctx context.Context, item queue.WorkItem) {
	if err := w.queue.ClearSourceGone(context.WithoutCancel(ctx), item.ID); err != nil {
		slog.Warn("worker: could not clear the source-gone mark", "id", item.ID, "error", err)
	}
}

// upgradeMaxAttempts caps an upgrade trip's failed attempts (#553): the third
// failure settles it back to done instead of retrying.
const upgradeMaxAttempts = 3

// writeFor returns the write an item's completion uses: never forced on an
// upgrade trip (#553), so serve --update cannot let one replace a better file.
func (w *Worker) writeFor(item queue.WorkItem) func(models.Song, string, string) error {
	if guarded, ok := w.writer.(interface {
		WriteLRCNoDowngrade(models.Song, string, string) error
	}); ok && item.UpgradeQueued {
		return guarded.WriteLRCNoDowngrade
	}
	if item.UpgradeQueued {
		// Loud, never silent: a forced writer (serve --update) could then let
		// this trip replace a better file.
		slog.Error("worker: writer lacks WriteLRCNoDowngrade; upgrade trip falls back to WriteLRC", "id", item.ID)
	}
	return w.writer.WriteLRC
}

// settleUpgradeTrip settles an upgrade trip that landed nothing back to done
// with the row still describing the file on disk (queue.SettleUpgradeTrip).
// Every caller settles on an answer (a miss, a refused result, a guard verdict).
func (w *Worker) settleUpgradeTrip(ctx context.Context, item queue.WorkItem) error {
	return w.settleUpgradeTripAnswered(ctx, item, true)
}

// settleUpgradeTripAnswered is settleUpgradeTrip with an explicit answered flag
// (false: no lane gave a verdict, so the #1120 pass marker stays unrecorded).
func (w *Worker) settleUpgradeTripAnswered(ctx context.Context, item queue.WorkItem, answered bool) error {
	if _, err := w.queue.SettleUpgradeTrip(context.WithoutCancel(ctx), item.ID, answered); err != nil {
		return w.fail(ctx, item, fmt.Errorf("worker: settle upgrade trip %d: %w", item.ID, err))
	}
	w.consecutiveFailures = 0
	return nil
}

// requeueDeferred reschedules a no-result item using the escalating miss
// cadence (geometric doubling from missBackoffBase up to missBackoffCap) WITHOUT
// tripping the consecutive-failure counter. The next miss_count (item.MissCount+1)
// drives the delay so the first re-check is base, the second is 2*base, etc.
//
// When maxMissAttempts > 0 and the next miss_count meets or exceeds the cap the
// row is retired via RetireMiss (status='unavailable' on work_queue, 'done' on
// linked scan_results, last_error='miss limit reached') rather than
// re-deferred. With max_miss_attempts=N exactly N upstream fetches occur
// before retirement.
//
// A sql.ErrNoRows from Defer or RetireMiss is benign: the row is no longer
// 'processing' because it was canceled or re-dequeued out from under us (a lost
// race). Log at debug and return nil so the run loop stays quiet.
func (w *Worker) requeueDeferred(ctx context.Context, item queue.WorkItem, cause error) error {
	if item.UpgradeQueued {
		// No miss_count for a track that already has lyrics on disk (#553).
		// A hollow subtitle body (ErrTruncatedResponse, #1131) is not an answer:
		// the provider has the lyric but returned none for this request, so the
		// post-settle mis_synced pass must not be recorded as spent.
		if errors.Is(cause, musixmatch.ErrTruncatedResponse) {
			return w.settleUpgradeTripAnswered(ctx, item, false)
		}
		return w.settleUpgradeTrip(ctx, item)
	}
	nextMissCount := item.MissCount + 1
	noCancel := context.WithoutCancel(ctx)

	if w.maxMissAttempts > 0 && nextMissCount >= w.maxMissAttempts {
		retired, err := w.queue.RetireMiss(noCancel, item.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				slog.Debug("benign miss retire skipped; item moved on", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "cause", cause)
				return nil
			}
			return fmt.Errorf("worker: retire miss item %d after %v: %w", item.ID, cause, err)
		}
		slog.Warn("benign miss retired; track abandoned after max miss attempts",
			"id", retired.ID,
			"artist", item.Inputs.Track.ArtistName,
			"track", item.Inputs.Track.TrackName,
			"miss_count", retired.MissCount,
			"max_miss_attempts", w.maxMissAttempts,
		)
		return nil
	}

	cooldown := backoff.MissCooldown(nextMissCount, w.missBackoffBase, w.missBackoffCap)
	deferred, err := w.queue.Defer(noCancel, item.ID, cooldown, classed(cause))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			slog.Debug("benign miss defer skipped; item moved on", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "cause", cause)
			return nil
		}
		return fmt.Errorf("worker: requeue item %d after %v: %w", item.ID, cause, err)
	}
	slog.Debug("benign miss deferred", "id", item.ID, "artist", item.Inputs.Track.ArtistName, "track", item.Inputs.Track.TrackName, "miss_count", deferred.MissCount, "retry_after", cooldown, "next_attempt_at", deferred.NextAttemptAt)
	return nil
}

func outputPaths(inputs models.Inputs) []models.OutputPath {
	if len(inputs.OutputPaths) > 0 {
		return inputs.OutputPaths
	}
	return []models.OutputPath{{
		Outdir:   inputs.Outdir,
		Filename: inputs.Filename,
	}}
}

func encodeSong(song models.Song) (string, error) {
	encoded, err := lyrics.EncodeCachedSong(song)
	if err != nil {
		return "", fmt.Errorf("worker: encode song cache: %w", err)
	}
	return encoded, nil
}

// decodeSong is a package-local alias for lyrics.DecodeCachedSong (#952): the
// decode logic itself now lives in internal/lyrics, shared with the scan-side
// enqueuer, so this stays only as the unqualified name the worker's own tests
// already call.
func decodeSong(s string, fallback models.Track) models.Song {
	return lyrics.DecodeCachedSong(s, fallback)
}

// Confidence returns a simple normalized metadata match score in the range 0..1.
func Confidence(want models.Track, got models.Track) float64 {
	artistScore := normalize.MatchConfidence(want.ArtistName, got.ArtistName)
	titleScore := normalize.MatchConfidence(want.TrackName, got.TrackName)
	return (artistScore + titleScore) / 2
}
