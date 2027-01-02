// Package reports provides read-only, run-on-demand reports over the existing
// SQLite data (work_queue, scan_results, provider_outcomes). Every method is
// strictly read-only: there are no write paths and no schema migrations -- all
// five reports are answerable over columns the DB already holds.
//
// The repository wraps *sql.DB and follows the same pattern as internal/cache.
package reports

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sydlexius/canticle/internal/failsig"
	"github.com/sydlexius/canticle/internal/queue"
	"github.com/sydlexius/canticle/internal/tablesort"
)

// timeFormat matches the layout work_queue.completed_at is stored in
// (see internal/queue: time.RFC3339).
const timeFormat = time.RFC3339

// Repo provides read-only report queries over the application database.
type Repo struct {
	db  *sql.DB
	top TopRung
}

// TopRung is the highest sync rung the configuration can produce, which decides
// what Finished means (#1275). The zero value is TopRungWord.
type TopRung uint8

const (
	// TopRungWord means word sync is on, so only the word tier is finished (#553).
	TopRungWord TopRung = iota
	// TopRungLine means no row can reach the word tier (output.word_sync_mode is off
	// or no word-capable lane is enabled, #1350) and a settled line-synced row is finished too.
	TopRungLine
)

// Option configures a Repo at construction.
type Option func(*Repo)

// WithLineTopRung selects TopRungLine when on (serve wires it from
// output.word_sync_mode = off or no enabled word-capable lane, #1350). The rung is decided in every query, never
// stored on a row, so a restart under a new mode re-buckets with no backfill.
func WithLineTopRung(on bool) Option {
	return func(r *Repo) {
		if on {
			r.top = TopRungLine
		}
	}
}

// New returns a Repo backed by db.
func New(db *sql.DB, opts ...Option) *Repo {
	r := &Repo{db: db}
	for _, o := range opts {
		o(r)
	}
	return r
}

// TopRung reports the rung this Repo counts as Finished, so the UI describes
// the buckets and offers chips by the same rule the queries apply.
func (r *Repo) TopRung() TopRung { return r.top }

// QueueSummary is a count of work_queue rows per status. Every status field is
// populated (zero when no rows have that status) so callers can render a
// complete table without special-casing absent statuses.
type QueueSummary struct {
	Pending    int64
	Processing int64
	Done       int64
	Failed     int64
	Deferred   int64
	// Unavailable counts rows RetireMiss retired after exhausting
	// max_miss_attempts (#477) -- a distinct terminal state from Done, since an
	// unavailable row never wrote a lyrics sidecar.
	Unavailable int64
	Total       int64

	// Finished and SettledUpgradable split Done (#553, maintainer decision
	// 2026-09-24): once word-synced output is the only terminal state, most
	// 'done' rows are a snapshot of the current best rung, not an endpoint.
	// Finished counts the 'done' rows at the top rung (finishedPredicate) plus
	// hand-marked instrumentals (#1405);
	// SettledUpgradable is every other 'done' row -- line-synced, tier
	// unknown, unsynced, instrumental (provider- and detector-written alike),
	// rejected, legacy. The pair ALWAYS sums to Done, because
	// SettledUpgradable is derived as Done - Finished from the same scan, so a
	// dashboard built from them can neither double-count nor drop a row.
	//
	// A row with no recorded sync_tier (NULL, before `scan reconcile-sync-tier`
	// runs) counts as SettledUpgradable: nothing proves it terminal, and the
	// counter must never overstate what is finished.
	//
	// Under TopRungLine (no reachable word tier, #1275/#1350) Finished also counts settled
	// line-synced rows (lineFinishedPredicate), since no row can reach the word
	// tier there; the pair still sums to Done by the same derivation.
	Finished          int64
	SettledUpgradable int64
	// TopRung is the rung Finished was counted under.
	TopRung TopRung
}

// retiredPredicate matches a row prune retired as unresolvable (status='done',
// last_error = queue.UnresolvableGoneError, outcome/tier left as they were).
// The sentinel is inlined as a literal so the fragment joins at compile time;
// TestRetiredPredicateLiteral pins that it contains no quote.
const retiredPredicate = `COALESCE(last_error, '') = '` + queue.UnresolvableGoneError + `'`

// wordTierPredicate is the ONE definition of "this synced row is at the
// word-synced (terminal) rung" (#553), shared by QueueSummary.Finished and
// ResultsBreakdown.WordSynced so the two dashboard rows cannot disagree. It is
// decided from sync_tier -- what the FILE on disk is (#1075, stamped from
// lyrics.WordsLanded or backfilled by lyrics.ClassifyLRCFile) -- never from a
// provenance header. A remediation now clears sync_tier (#1130), but
// a row stamped before that still holds a stale tier, and a row mid
// word-recheck is re-litigating its tier, so both read as not terminal. No leading AND/WHERE.
//
// A prune-retired row (retiredPredicate) is excluded: it keeps the stale
// tier it had, but its source is gone and it is not a finished result.
const wordTierPredicate = wordTierFilePredicate + `
                      AND ` + timingVerdictExclusion

// tierRecordedPredicate is the part of "this row's recorded tier still
// describes its file" that both tier predicates and previewableFilePredicate
// share: not prune-retired, not mid word-recheck. Defined once so the copies
// cannot drift. No leading AND/WHERE.
const tierRecordedPredicate = `NOT ` + retiredPredicate + `
                      AND COALESCE(word_timing_state, '') <> 'queued'`

// timingVerdictExclusion is the timing-verdict half of the tier predicates: a
// row the timing guard flagged is not at its recorded tier. The review queue
// lists exactly such rows, so previewableFilePredicate omits it.
const timingVerdictExclusion = `COALESCE(timing_outcome, '') NOT IN ('categorical', 'mis_synced', 'degenerate')`

// wordTierFilePredicate and lineTierFilePredicate are the tier predicates
// minus the verdict exclusion; each tier predicate is its base AND the verdict
// exclusion, and previewableFilePredicate is the OR of the two bases.
const wordTierFilePredicate = `sync_tier = 'word'
                      AND ` + tierRecordedPredicate

const lineTierFilePredicate = `sync_tier = 'line'
                      AND ` + tierRecordedPredicate

// TierUnknownPredicate is the ONE definition of the dashboard's "Synced (tier
// unknown)" rows (#1143): the tier-unknown arm of ResultsBreakdown, exported so the
// `scan reconcile-remediated` backfill selects exactly what the tile counts.
// No leading AND/WHERE.
const TierUnknownPredicate = `(sync_tier IS NULL
                      OR sync_tier NOT IN ('word', 'line')
                      OR COALESCE(timing_outcome, '') IN ('categorical', 'mis_synced', 'degenerate')
                      OR word_timing_state = 'queued')`

// manualMarkPredicate matches a hand-marked instrumental (#1218). No sweep will
// ever upgrade it, so it is Finished under every rung (#1405), not
// SettledUpgradable.
const manualMarkPredicate = `manual_instrumental_at IS NOT NULL`

// finishedPredicate is wordTierPredicate restricted to settled synced rows,
// plus manual marks: the rows QueueSummary counts as Finished under TopRungWord.
const finishedPredicate = `status = 'done' AND (` + manualMarkPredicate + ` OR (outcome_type = 'synced' AND ` + wordTierPredicate + `))`

// lineFinishedPredicate is Finished under TopRungLine (#1275): a settled synced
// row at the word OR line tier. A word row written before word sync was turned
// off stays finished. Built from the same tier predicates, so the Settled
// complement, the Line-synced chip and ResultsBreakdown cannot drift from it.
const lineFinishedPredicate = `status = 'done' AND (` + manualMarkPredicate + ` OR (outcome_type = 'synced' AND ((` +
	wordTierPredicate + `) OR (` + lineTierPredicate + `))))`

// finishedPredicates maps each rung to its Finished fragment: the ONE place a
// rung becomes SQL. QueueSummary and the Finished/Settled buckets read it.
var finishedPredicates = map[TopRung]string{
	TopRungWord: finishedPredicate,
	TopRungLine: lineFinishedPredicate,
}

// QueueSummary returns the count of work_queue rows grouped by status.
//
// Source: work_queue.status (CHECK-constrained to pending/processing/done/
// failed/deferred/unavailable by migrations 001, 012, 049). Zero-count
// statuses are reported as 0 rather than omitted. Finished is counted in the
// same scan (finishedPredicates[r.top]), so it can never describe a different
// population than Done.
func (r *Repo) QueueSummary(ctx context.Context) (QueueSummary, error) {
	s := QueueSummary{TopRung: r.top}
	rows, err := r.db.QueryContext(ctx,
		`SELECT status, COUNT(*), SUM(CASE WHEN `+finishedPredicates[r.top]+` THEN 1 ELSE 0 END)
         FROM work_queue GROUP BY status`)
	if err != nil {
		return QueueSummary{}, fmt.Errorf("reports: queue summary: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var status string
		var count, finished int64
		if err := rows.Scan(&status, &count, &finished); err != nil {
			return QueueSummary{}, fmt.Errorf("reports: scan queue summary: %w", err)
		}
		switch status {
		case queue.StatusPending:
			s.Pending = count
		case queue.StatusProcessing:
			s.Processing = count
		case queue.StatusDone:
			s.Done = count
			s.Finished = finished
			s.SettledUpgradable = count - finished
		case queue.StatusFailed:
			s.Failed = count
		case queue.StatusDeferred:
			s.Deferred = count
		case queue.StatusUnavailable:
			s.Unavailable = count
		}
		s.Total += count
	}
	if err := rows.Err(); err != nil {
		return QueueSummary{}, fmt.Errorf("reports: queue summary rows: %w", err)
	}
	return s, nil
}

// ResultClass is the derived classification of a completed work_queue row.
type ResultClass string

const (
	// ResultWordSynced means a synced .lrc was written AND work_queue.sync_tier
	// is 'word' (#1075): the on-disk file itself carries A2 inline word markers,
	// or an owned .elrc companion sits beside it. The #553 terminal rung.
	//
	// SOURCE CHANGED UNDER #1075 from word_timing_state='served' (a
	// PROVIDER-ANSWERED signal) to sync_tier (what the FILE actually is), so a
	// line-synced file written under word_sync_mode=off, by a non-word-capable
	// lane, or served from cache now tiers correctly even though
	// word_timing_state stays NULL for all three. word_timing_state itself is
	// unchanged; nothing here writes it.
	ResultWordSynced ResultClass = "word_synced"
	// ResultLineSynced means a synced .lrc was written AND sync_tier is 'line':
	// line-level cues only, no word markers or companion. The #553
	// upgrade-eligible rung.
	//
	// EXCLUDES a row the timing guard later remediated (timing_outcome
	// 'categorical'/'mis_synced'/'degenerate', #442/#443/#1082): neither remediation path clears
	// sync_tier, so such a row reads ResultSynced instead of asserting a stale
	// tier (see ResultsBreakdown).
	ResultLineSynced ResultClass = "line_synced"
	// ResultSynced means a synced .lrc was written but its tier is NOT
	// RECORDED: sync_tier is NULL (unclassified, or the backfill scan could
	// not read the sidecar) or 'unsynced' (a corrupted/hand-placed .lrc with
	// no timestamps), OR the row was tiered but later remediated (see
	// ResultLineSynced). Shown honestly rather than guessed.
	//
	// SOURCE OF TRUTH (#1075, superseding #627's word_timing_state source):
	// the recorded sync_tier column, backfilled by `scan reconcile-sync-tier`
	// (internal/lyrics.ClassifyLRCFile, reusing lrcnormalize.ParseBody -- no
	// new parser) or stamped at completion (internal/worker.stampSyncTier),
	// never re-read from disk on every render. See migration 052 for the
	// schema rationale.
	//
	// LABEL DECISION (#1075 finding 4, "keep and document"): NULL and
	// 'unsynced' deliberately share "tier unknown" though 'unsynced' WAS read
	// -- both need investigation, and the population is nearly empty by
	// construction (a live write can never produce it, see SyncTierUnsynced).
	ResultSynced ResultClass = "synced"
	// ResultUnsynced means an unsynced .txt lyrics file was written
	// (outcome_type='unsynced').
	ResultUnsynced ResultClass = "unsynced"
	// ResultInstrumental means an instrumental .txt marker was written
	// (outcome_type='instrumental'), from any source -- audio-detected or
	// provider-flagged.
	ResultInstrumental ResultClass = "instrumental"
	// ResultMiss means the item exhausted its miss budget with no lyrics found
	// (status='unavailable' since #477, last_error='miss limit reached', no
	// output written).
	ResultMiss ResultClass = "miss"
	// ResultRejected means the language/script guard refused the fetched lyric,
	// so the row settled terminally with NOTHING written (outcome_type='rejected',
	// #655).
	//
	// It is a settled state, NOT an artifact: no file exists and none will, since
	// re-fetching yields the same wrong-script result. Counting it as coverage
	// would overstate what the library actually has.
	ResultRejected ResultClass = "rejected"
	// ResultBlocked means every result for the track was one an operator marked
	// wrong, so it settled with nothing on disk (outcome_type='blocked', #1395).
	// Not a miss: the lookup found lyrics, they were refused.
	ResultBlocked ResultClass = "blocked"
	// ResultUnknown means the row could not be classified: an outcome_type this
	// classifier has no arm for (a NULL one that is not a miss). That is a legacy row that predates the column, or a row
	// the timing guard quarantined or remediation retired (Detail carries
	// "timing refused: ..."). A row prune retired as unresolvable never reaches
	// this classifier: Recent outcomes, its only caller, does not list it (#740).
	//
	// NARROWER THAN IT USED TO BE, and the change is the point of #655. Guard
	// rejections also left outcome_type NULL, so this class silently covered two
	// unrelated things -- missing history and a deliberate policy decision -- and
	// an operator had no way to tell them apart. Rows settled by a build carrying
	// ResultRejected now say so; rows predating it stay here and remain genuinely
	// unclassifiable, since nothing on disk or in the row records why they
	// settled.
	ResultUnknown ResultClass = "unknown"
)

// RecentOutcome is one recently-completed track with its derived result class.
type RecentOutcome struct {
	// ID is the work_queue row id (#1433): the handle the mark actions address.
	// Every Recent row is a work_queue row, so it is always set.
	ID     int64
	Artist string
	Title  string
	Album  string
	// CompletedAt is the completion timestamp; zero value when completed_at is
	// NULL (such rows sort last).
	CompletedAt time.Time
	// ProviderLane is the winning provider lane recorded at completion; empty
	// when NULL (not recorded, or a miss with no winning provider) and empty for
	// a ResultUnknown row with no recorded timing verdict, whose stored lane is
	// not trusted (#654). A timing-refused row keeps its lane: the worker stamps
	// the actual winning lane (categorical) or the lane that wrote the removed
	// file (remediated mis_synced).
	ProviderLane string
	// Result is the classification derived from last_error / outcome_type.
	// NOT output_paths: that column holds the enqueue-time .lrc plan and is never
	// updated at completion, which is what made every completed row read as
	// synced before #379.
	Result ResultClass
	// ManualInstrumental is true for a row an operator marked instrumental by
	// hand (manual_instrumental_at, #1218); ProviderLane is then "manual".
	ManualInstrumental bool
	// Blocked is true when the track has at least one row in lyric_blocks for
	// its identity (#1396), whatever its Result: a blocked track settles as
	// ResultBlocked, but a track that was re-fetched after a block shows the
	// block here too. It drives the flag's "on" state (#1249).
	Blocked bool
	// HasLyric is true when the row's own record says a .lrc/.txt lyric was
	// written (hasLyricSQL, shared with the bucket listing, #1433); it gates
	// "Lyrics are wrong". A re-fetched blocked track has one; a blocked track
	// that settled with nothing on disk does not.
	HasLyric bool
	// Detail is the recorded reason WITHIN the Result class (work_queue
	// outcome_detail, #773) -- today the script guard's own verdict on a
	// 'rejected' row, e.g. "foreign-script share 1.00 exceeds 0.05".
	//
	// It ALSO explains a NULL-outcome_type row the timing guard QUARANTINED
	// ('categorical'), which renders as Result='unknown'. That reason
	// is READ FROM timing_outcome rather than copied into outcome_detail: the
	// column already records it, and writing it twice would create two sources of
	// truth that can disagree. So Detail is a DISPLAY-LEVEL coalesce -- the stored
	// detail when there is one, else the timing verdict -- not a second store.
	//
	// This matters because 'unknown' has always been documented as "a legacy row
	// predating outcome_type", and that is now only half true: a timing-quarantined
	// row settles as unknown TODAY, with the reason sitting one column over,
	// unread. Those rows are the reason this coalesce exists.
	//
	// For ResultUnknown the coalesce continues past the timing verdict to the
	// row's failsig-normalized last_error, then to LegacyNoOutcomeDetail, so an
	// unknown row is never blank (#654 AC4: where last_error explains a row's
	// state, it is reachable from the UI). On a settled row last_error is the
	// CURRENT reason, never a leftover: every path that settles a row to done
	// clears it or writes the reason it settled for. (Prune's retirement sentinel,
	// queue.UnresolvableGoneError, never appears here: that row is not listed.) Rows
	// still in flight (failed, deferred) are NeedsAttention's, with the same
	// normalization. Empty therefore remains only for outcomes that need no
	// detail beyond their class (a plain synced write) and rejections settled
	// before #773, whose reason went to a log line and is unrecoverable. None is
	// rendered as a verdict.
	//
	// Carries no lyric text: a ratio, a fixed phrase, or a failsig-normalized
	// error. failsig strips paths and endpoints but is NOT redaction, so a
	// last_error-derived Detail is for the session-gated UI, which already shows
	// the row's artist and title, never an off-host surface such as a metric.
	Detail string
}

// RecentOutcomes returns the most recently settled tracks (status 'done', or
// 'unavailable' for an exhausted miss), newest first by completed_at (NULLs
// sorted last), capped at limit.
//
// A row prune retired as unresolvable is excluded BEFORE the limit (#740; see
// recentWhere), so a sweep retiring a batch of rows cannot push genuine fetch
// outcomes out of the window.
//
// Failed and deferred rows are excluded ON PURPOSE (#654 AC1: this list holds
// lyric classifications only); NeedsAttention lists them. completed_at, not
// updated_at, orders the list: the updated_at trigger restamps on every write,
// so a retried row would otherwise pose as the newest outcome.
//
// Source: work_queue rows where status='done' OR status='unavailable' (#477).
// 'unavailable' is included so an exhausted-miss row (RetireMiss's terminal
// state) still shows up here as a 'miss' result -- exactly as it did before
// #477, when the same row settled as status='done' with the same
// last_error='miss limit reached' sentinel. Without this, exhausted-miss rows
// would simply vanish from the only place they were ever surfaced, the moment
// #477 shipped, which is the opposite of "queryable and shown distinctly"
// (issue #477 AC4).
//
// The result classification is computed in SQL from the recorded outcome_type
// (stamped at completion, #379), NOT the output_paths filename:
// last_error='miss limit reached' -> miss; otherwise outcome_type 'synced'
// SPLITS further on the recorded sync_tier (#1075, see ResultWordSynced/
// ResultLineSynced/ResultSynced's doc comments for the three-way split and its
// source-of-truth rationale) -- EXCLUDING a row the timing guard later
// remediated (timing_outcome 'categorical'/'mis_synced'/'degenerate'), which reads
// ResultSynced regardless of its stale sync_tier, per ResultLineSynced's
// doc comment; 'unsynced'/'instrumental'/'rejected'/'blocked' map to the matching
// ResultClass unchanged; any other outcome_type (a NULL one) -> unknown. An 'unavailable' row
// always has a NULL outcome_type (RetireMiss never stamps one) and the miss
// sentinel, so it always classifies as 'miss', never 'unknown'. output_paths is
// no longer consulted -- it holds the stale enqueue-time .lrc plan, which is
// what made every completed row read as synced before this fix.
//
// A row mid word-sync recheck (word_timing_state='queued') practically never
// appears here at all: the flip (queue.MarkWordRecheckQueued) moves the row to
// status='deferred', and this query's WHERE admits only 'done'/'unavailable',
// so it is invisible to Recent Outcomes for the whole time it is queued --
// unlike the retired sync-tier tiles, which included it deliberately (see
// the #1200 removal of SyncTierCounts). The one done+queued shape that reached
// this classifier was prune.retireUnresolvable's retired row (#1039), which
// carries whatever sync_tier it had BEFORE the recheck that was still in flight
// when it retired. recentWhere now excludes that row (#740), so the
// word_timing_state <> 'queued' guard on the word_synced/line_synced arms below
// (#1085 review) is defensive: it keeps any future done+queued writer resolving
// to ResultSynced rather than asserting a stale tier.
//
// #1075 changed the tier source from word_timing_state to sync_tier (see
// ResultWordSynced/ResultLineSynced); word_timing_state itself still drives
// only the recheck sweep and is otherwise untouched here.
//
// This comment previously said a NULL outcome_type meant "a legacy row predating
// the column". That was FALSE, and its being false is #655: the guard-rejection
// path also produced NULLs, continuously, so the class silently covered a
// deliberate policy decision as well as missing history. Rows settled by a build
// carrying 'rejected' now say so; NULL is once again only what the word implies.
func (r *Repo) RecentOutcomes(ctx context.Context, limit int) ([]RecentOutcome, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx,
		recentSelect+`
         FROM work_queue
         WHERE `+recentWhere+`
         ORDER BY `+RecentOutcomesSpec.OrderBy(RecentOutcomesSpec.Default)+`
         LIMIT ?`,
		limit,
	)
	return scanRecentOutcomes(rows, err)
}

// RecentOutcomesSorted is RecentOutcomes with the rows re-ordered by o (#1260).
// WHICH rows are listed never changes: the inner query picks the newest limit
// rows in the default order, and only the outer ORDER BY (a fixed expression
// from RecentOutcomesSpec, never request text) arranges them. The default Order
// yields the same rows in the same order as RecentOutcomes.
func (r *Repo) RecentOutcomesSorted(ctx context.Context, limit int, o tablesort.Order) ([]RecentOutcome, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := r.db.QueryContext(ctx,
		recentSelect+`
         FROM work_queue
         WHERE id IN (SELECT id FROM work_queue WHERE `+recentWhere+`
                      ORDER BY `+RecentOutcomesSpec.OrderBy(RecentOutcomesSpec.Default)+` LIMIT ?)
         ORDER BY `+RecentOutcomesSpec.OrderBy(o),
		limit,
	)
	return scanRecentOutcomes(rows, err)
}

// recentWhere is the Recent outcomes membership: every settled row except one
// prune retired (#740). That panel describes what a FETCH did; a retirement is
// filesystem bookkeeping, so a startup sweep retiring a batch of rows would
// otherwise surface as a burst of results no fetch produced, crowding real ones
// out of the limit. Retired rows are still counted, in the Results "Other"
// bucket (resultBucketCaseSQL's retiredPredicate arm).
const recentWhere = `status IN ('done', 'unavailable') AND NOT (` + retiredPredicate + `)`

// recentSelect is the column list scanRecentOutcomes reads.
const recentSelect = `SELECT id, artist, title, album, completed_at, provider_lane, COALESCE(last_error, ''),
            COALESCE(
                NULLIF(outcome_detail, ''),
                -- outcome_type IS NULL explains the rows that render 'unknown': a
                -- categorical row is quarantined (nothing written), and a
                -- quarantined or purged mis_synced/degenerate row is NULLed by
                -- the remediation restamp (#1130). A demoted one is 'unsynced'.
                CASE WHEN outcome_type IS NULL
                          AND timing_outcome IN ('categorical', 'mis_synced', 'degenerate')
                     THEN 'timing refused: ' || timing_outcome
                END
            ) AS detail,
            ` + recentTimingVerdictExpr + ` AS timing_verdict,
            ` + recentResultExpr + ` AS result,
            manual_instrumental_at IS NOT NULL,
            ` + blockedExistsSQL + `,
            ` + hasLyricSQL

// recentTimingVerdictExpr is true for a row with a recorded timing verdict;
// scanRecentOutcomes keeps such a row's lane, and the Source sort mirrors that.
const recentTimingVerdictExpr = `COALESCE(timing_outcome, '') IN ('categorical', 'mis_synced', 'degenerate')`

// recentLaneExpr is the Source cell's value: NULL exactly when
// scanRecentOutcomes blanks the lane (an unknown result with no timing
// verdict), so the Source sort orders what the cell shows.
//
// Non-NULL values are the lane's display label (sourceLabelExpr), compared
// NOCASE like the Album text sort.
var recentLaneExpr = `CASE WHEN (` + recentResultExpr + `) = 'unknown' AND NOT (` + recentTimingVerdictExpr + `)
                THEN NULL ELSE (` + sourceLabelExpr + `) END COLLATE NOCASE`

// recentResultExpr classifies a row into its ResultClass key; RecentOutcomes
// selects it and the Result header of the Reports table sorts on it.
const recentResultExpr = `CASE
                WHEN last_error = 'miss limit reached' THEN 'miss'
                WHEN outcome_type = 'synced' AND sync_tier = 'word'
                     AND COALESCE(timing_outcome, '') NOT IN ('categorical', 'mis_synced', 'degenerate')
                     AND COALESCE(word_timing_state, '') <> 'queued' THEN 'word_synced'
                WHEN outcome_type = 'synced' AND sync_tier = 'line'
                     AND COALESCE(timing_outcome, '') NOT IN ('categorical', 'mis_synced', 'degenerate')
                     AND COALESCE(word_timing_state, '') <> 'queued' THEN 'line_synced'
                WHEN outcome_type = 'synced' THEN 'synced'
                WHEN outcome_type = 'unsynced' THEN 'unsynced'
                WHEN outcome_type = 'instrumental' THEN 'instrumental'
                WHEN outcome_type = 'rejected' THEN 'rejected'
                WHEN outcome_type = 'blocked' THEN 'blocked'
                ELSE 'unknown'
            END`

// RecentOutcomesSpec is the Reports Recent outcomes sort (#1260): the default is
// the order RecentOutcomes has always used (newest completion first, NULLs
// last, id breaking ties). Detail is not sortable.
var RecentOutcomesSpec = tablesort.Spec{
	Columns: map[string]tablesort.Column{
		tablesort.KeyArtist: {Expr: "artist_key"},
		tablesort.KeyAlbum:  {Expr: "album COLLATE NOCASE"},
		tablesort.KeyTitle:  {Expr: "title_key"},
		// Result sorts on the class key, not the label the cell shows (the
		// "-" of an unknown row lands between "rejected" and "unsynced"); accepted.
		tablesort.KeyResult:    {Expr: recentResultExpr},
		tablesort.KeySource:    {Expr: recentLaneExpr},
		tablesort.KeyCompleted: {Expr: "completed_at", DescFirst: true},
	},
	ID:      "id",
	Default: tablesort.Order{Key: tablesort.KeyCompleted, Desc: true},
}

// scanRecentOutcomes drains a recent-outcomes query into rows, wrapping a query error with the report name.
func scanRecentOutcomes(rows *sql.Rows, err error) ([]RecentOutcome, error) {
	if err != nil {
		return nil, fmt.Errorf("reports: recent outcomes: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []RecentOutcome
	for rows.Next() {
		var (
			o             RecentOutcome
			completedAt   sql.NullString
			providerLane  sql.NullString
			detail        sql.NullString
			lastError     string
			timingVerdict bool
			result        string
			manual        bool
		)
		if err := rows.Scan(&o.ID, &o.Artist, &o.Title, &o.Album, &completedAt, &providerLane, &lastError, &detail, &timingVerdict, &result, &manual, &o.Blocked, &o.HasLyric); err != nil {
			return nil, fmt.Errorf("reports: scan recent outcome: %w", err)
		}
		if completedAt.Valid && completedAt.String != "" {
			t, err := time.Parse(timeFormat, completedAt.String)
			if err != nil {
				return nil, fmt.Errorf("reports: parse completed_at %q: %w", completedAt.String, err)
			}
			o.CompletedAt = t
		}
		o.ProviderLane = providerLane.String
		o.Detail = detail.String
		o.Result = ResultClass(result)
		o.ManualInstrumental = manual
		if o.Result == ResultUnknown {
			// An unrecorded outcome has no trustworthy winning lane: a legacy
			// row's lane column may be stale, and pairing it with a blank
			// outcome reads as a result nobody recorded (#654). Blanking here,
			// not per surface, makes the dashboard and Reports inherit it. A row
			// with a recorded timing verdict keeps its lane: that is real
			// attribution, not stale data.
			if !timingVerdict {
				o.ProviderLane = ""
			}
			// failsig runs in Go (SQLite has no regex), after the SQL coalesce
			// above, so a stored detail or timing verdict still wins. A blank or
			// whitespace-only last_error explains nothing and falls through.
			if o.Detail == "" && strings.TrimSpace(lastError) != "" {
				o.Detail = normalizedReason(lastError)
			}
			if o.Detail == "" {
				o.Detail = LegacyNoOutcomeDetail
			}
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reports: recent outcomes rows: %w", err)
	}
	return out, nil
}

// LegacyNoOutcomeDetail is the Detail shown for an unrecorded-outcome row that
// carries no other recoverable reason.
const LegacyNoOutcomeDetail = "legacy row: no outcome recorded"

// ProviderEffectiveness is the hit/miss tally and derived hit-rate for one
// provider lane.
type ProviderEffectiveness struct {
	Lane   string
	Hits   int64
	Misses int64
	// HitRate is Hits / (Hits + Misses), in [0,1]; 0 when the lane has no
	// recorded attempts. This is a TRUE per-track hit-rate (issue #282): Hits and
	// Misses are per-track attempt outcomes from lane_attempts, so a lane that was
	// tried but lost to a later winning lane is correctly counted as a miss.
	HitRate float64
}

// ProviderEffectiveness returns per-lane hit/miss counts and a TRUE per-track
// hit-rate (issue #282).
//
// Source-of-truth decision: the lane_attempts table (migration 022), NOT the
// attempt-weighted provider_outcomes aggregate (migration 018). lane_attempts
// records one row per (track, lane) for every ATTEMPTED lane: hit=1 for the lane
// that served the track and hit=0 for every other attempted lane, INCLUDING a
// lane that lost to a later winning lane. That is the exact case provider_outcomes
// cannot express (it records a miss only on the all-lanes-benign-miss path), so a
// hit-rate derived from it over-states tried-but-not-winning lanes. provider_outcomes
// is intentionally kept in parallel (still maintained by the worker and read by
// /metrics); this report no longer reads it.
//
// NO BACKFILL: lane_attempts is empty for all traffic that predates migration 022
// (the per-lane history did not exist before, so it cannot be reconstructed). Until
// new attempts accrue, this query returns no rows and Report 3 shows its empty
// state. The hit-rate is computed in Go to keep integer-vs-float division explicit
// and avoid SQL NULL-on-zero-divisor edge cases.
func (r *Repo) ProviderEffectiveness(ctx context.Context) ([]ProviderEffectiveness, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT lane,
		        SUM(CASE WHEN hit = 1 THEN 1 ELSE 0 END) AS hits,
		        SUM(CASE WHEN hit = 0 THEN 1 ELSE 0 END) AS misses
		   FROM lane_attempts
		  GROUP BY lane
		  ORDER BY lane`)
	if err != nil {
		return nil, fmt.Errorf("reports: provider effectiveness: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ProviderEffectiveness
	for rows.Next() {
		var p ProviderEffectiveness
		if err := rows.Scan(&p.Lane, &p.Hits, &p.Misses); err != nil {
			return nil, fmt.Errorf("reports: scan provider effectiveness: %w", err)
		}
		if total := p.Hits + p.Misses; total > 0 {
			p.HitRate = float64(p.Hits) / float64(total)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reports: provider effectiveness rows: %w", err)
	}
	return out, nil
}

// InstrumentalTrack is one audio-detected instrumental work_queue row, joined to
// its source file(s).
type InstrumentalTrack struct {
	WorkQueueID int64
	Artist      string
	// Album is the library file's own album (scan_results.album). The queue
	// row's album stands in only when the row links at most one file, since on
	// a multi-file row it is merely one file's album; empty when not recorded.
	Album string
	Title string
	// FilePath is the source audio path from scan_results; empty when the row
	// has no linked scan_results (e.g. CLI-enqueued items). A work_queue row
	// that collapsed multiple files yields one InstrumentalTrack per file.
	FilePath string
	// DetectRequested is the per-item detect_instrumental request flag stamped
	// at enqueue (migration 016): NULL (not Valid) = no decision stamped, the
	// worker used the global config default; 0 = detection off; 1 = detection
	// on. This is the REQUEST source, distinct from the detection RESULT
	// (instrumental_result), which equals 1 for every row returned here.
	DetectRequested sql.NullInt64
}

// InstrumentalInventory returns work_queue rows the audio detector confirmed as
// instrumental (instrumental_result = 1), joined to scan_results for file
// identity, and surfaces the detect_instrumental request flag so callers can
// distinguish detection-requested from detected-instrumental.
//
// Source: work_queue.instrumental_result (migration 018; NULL=not run, 0=ran
// not instrumental, 1=detected instrumental) filtered to =1, left-joined via
// work_queue_scan_results (migration 010) to scan_results for file_path, with
// work_queue.detect_instrumental (migration 016) carried as the request flag.
// The LEFT JOIN keeps CLI-enqueued rows that have no scan_results link.
//
// The order is the zero Order (wq.id, sr.id) unless the caller sorts (#1260,
// InstrumentalSpec); sr.id always breaks the last tie, so a track with several
// files lists them in a stable order. The row set never depends on the order.
func (r *Repo) InstrumentalInventory(ctx context.Context) ([]InstrumentalTrack, error) {
	return r.InstrumentalInventorySorted(ctx, tablesort.Order{})
}

// instrumentalAlbumExpr is the Album cell's value, also its sort expression.
const instrumentalAlbumExpr = `COALESCE(NULLIF(sr.album, ''),
                CASE WHEN (SELECT COUNT(*) FROM work_queue_scan_results c WHERE c.work_queue_id = wq.id) <= 1
                     THEN wq.album ELSE '' END)`

// InstrumentalSpec is the Reports Instrumentals sort (#1260). ID and File are
// not sortable. The default is the zero Order: wq.id ascending.
var InstrumentalSpec = tablesort.Spec{
	Columns: map[string]tablesort.Column{
		tablesort.KeyArtist: {Expr: "wq.artist_key"},
		tablesort.KeyAlbum:  {Expr: instrumentalAlbumExpr + " COLLATE NOCASE"},
		tablesort.KeyTitle:  {Expr: "wq.title_key"},
		tablesort.KeyDetect: {Expr: "wq.detect_instrumental", Integer: true},
	},
	ID: "wq.id",
}

// InstrumentalInventorySorted is InstrumentalInventory ordered by o.
func (r *Repo) InstrumentalInventorySorted(ctx context.Context, o tablesort.Order) ([]InstrumentalTrack, error) {
	// The ORDER BY is a fixed expression from InstrumentalSpec, never request text.
	//nolint:gosec // reason: G202: the ORDER BY is a fixed InstrumentalSpec expression, never request text
	query := `SELECT wq.id, wq.artist, ` + instrumentalAlbumExpr + `, wq.title, wq.detect_instrumental, COALESCE(sr.file_path, '')
         FROM work_queue wq
         LEFT JOIN work_queue_scan_results wqsr ON wqsr.work_queue_id = wq.id
         LEFT JOIN scan_results sr ON sr.id = wqsr.scan_result_id
         WHERE wq.instrumental_result = 1
         ORDER BY ` + InstrumentalSpec.OrderBy(o) + `, sr.id`
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("reports: instrumental inventory: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []InstrumentalTrack
	for rows.Next() {
		var t InstrumentalTrack
		if err := rows.Scan(&t.WorkQueueID, &t.Artist, &t.Album, &t.Title, &t.DetectRequested, &t.FilePath); err != nil {
			return nil, fmt.Errorf("reports: scan instrumental track: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reports: instrumental inventory rows: %w", err)
	}
	return out, nil
}

// CountInstrumental returns the number of completed work_queue rows whose
// recorded outcome is instrumental (outcome_type = 'instrumental'), counting
// every source -- audio-detected and provider-flagged -- not only rows the
// audio detector set instrumental_result=1 on (#379). InstrumentalInventory
// still isolates the audio-detected subset for the inventory view.
func (r *Repo) CountInstrumental(ctx context.Context) (int64, error) {
	var n int64
	if err := r.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM work_queue WHERE outcome_type = 'instrumental'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("reports: count instrumental: %w", err)
	}
	return n, nil
}

// FailureGroup is a count of failed/deferred work_queue rows sharing one status
// and reason.
type FailureGroup struct {
	// Status is 'failed' or 'deferred'. Grouping keeps the two distinct because
	// they mean different things: 'deferred' rows are benign misses awaiting a
	// later retry, while 'failed' rows hit a hard error.
	Status string
	// Reason is the normalized work_queue.last_error text (queue.NoReasonRecorded
	// when no error was recorded), matching the empty-string normalization used
	// by internal/queue.CountFailuresByReason.
	Reason string
	Count  int64
}

// FailureAnalysis returns FAILED work_queue rows grouped by reason (last_error),
// with a count per group, ordered most-frequent first. It covers status='failed'
// only, so it lists the rows behind the dashboard "failed" counter (#638), except
// legacy non-fetch rows (empty reason, zero attempts) excluded per #789, so the
// totals can differ by those rows; deferred misses are a separate report, DeferredMisses, sharing the same grouping.
//
// Source: work_queue rows where status = 'failed', grouped by normalized
// last_error (see groupedReasons). An empty last_error normalizes to queue.NoReasonRecorded
// (via COALESCE over NULLIF), matching internal/queue.CountFailuresByReason. A
// row whose cause was destroyed by a release carries the distinct
// "cause cleared by release" sentinel instead (queue.go's
// releaseCauseClearedError, unexported since only Release writes it), so the
// two read as separate, honest buckets here rather than being merged.
//
// That normalization still matches, but the ROW SCOPE deliberately no longer
// does: CountFailuresByReason (queue.go:1643, feeding GET /metrics) carries no
// equivalent of the #789 guard below, so for as long as a legacy row of the
// guarded shape survives, the two disagree about it -- this report hides it and
// /metrics still counts it. Not worth widening the guard for: those rows drain
// to 'done' and leave the set on their own, and /metrics is an externally
// scraped counter where a retroactive change to history is worse than a
// transient overcount.
//
// THE #789 GUARD. This report answers "what did the FETCHER do". Before this
// fix, prune's relink resurrect settled a row directly into status='failed'
// with attempts left at 0 and an empty last_error -- a fetch-outcome status the
// fetcher had never actually produced. The guard excludes exactly that shape:
// 'failed' with attempts=0, or 'deferred' with miss_count=0, each also
// requiring an empty last_error (an EMPTY last_error is a legitimate outcome of
// a genuine Fail/Defer call whose cause carries no message, and the
// pre-existing EmptyReasonNormalized/WhitespaceOnlyJoinsUnknown tests
// intentionally exercise that case, so the guard only fires when BOTH the
// counter and the error text are absent) --
//   - queue.Fail ALWAYS increments attempts to >=1 before writing 'failed'
//     (failOnce: nextAttempts := attempts + 1). A 'failed' row with attempts=0
//     was never failed by a real fetch attempt -- migration 012 already treated
//     this exact shape as a reclassification signal for the same reason.
//   - queue.Defer ALWAYS increments miss_count to >=1 before writing 'deferred'.
//     A 'deferred' row with miss_count=0 was never deferred by a real miss.
//
// prune's own fix (above, in internal/prune/prune.go) now lands the resurrected
// row on 'pending' rather than 'failed', so it no longer needs this guard at
// all -- the guard exists for the NEXT writer that reproduces the old shape,
// not for prune's current behavior.
//
// NOT COVERED, and not claimed to be: this guard is keyed on attempts/miss_count
// being exactly 0, which only prune's old defect guaranteed by construction (a
// freshly-resurrected row had never been attempted). It is not a durable
// backstop for every writer that settles 'failed'/'deferred' outside a fetch --
// three existing ones leave the relevant counter untouched rather than at 0, so
// their rows are excluded only when that counter happens to already be 0, not by
// design:
//   - queue.RecheckRetired (internal/queue/queue.go:1424) revives rows retired
//     via the missLimitReachedError sentinel. Its revived rows are USUALLY
//     visible here (miss_count >= 1), but not always: queue.RetireMiss
//     (queue.go:1229) writes only status/completed_at/last_error and never
//     touches miss_count, and the worker retires when MissCount+1 >=
//     maxMissAttempts (worker.go:2078), so a deployment with
//     max_miss_attempts=1 (legal -- config.go:1694 clamps only from below)
//     retires on the FIRST miss without ever calling Defer, leaving
//     miss_count=0. Such a revived row DOES match the deferred clause and is
//     excluded. That exclusion is defensible on its own terms -- a revived row
//     has no fetch failure left to report -- but it is a consequence of the
//     miss cap, not something this guard was designed around.
//   - queue.ResetInstrumental (internal/queue/queue.go:2618) writes 'deferred'
//     with an empty last_error but never touches miss_count.
//   - purgeprovenance.resetRows (internal/purgeprovenance/purgeprovenance.go:369)
//     writes 'deferred' with an empty last_error and resets attempts, not miss_count.
//
// This mirrors #655's principle for RecentOutcomes: exclude the non-fetch case
// rather than mint the catch-all a prettier label, but only for the shape this
// guard actually recognizes.
func (r *Repo) FailureAnalysis(ctx context.Context) ([]FailureGroup, error) {
	return r.groupedReasons(ctx, "failed")
}

// DeferredMisses returns DEFERRED work_queue rows grouped by reason, most
// frequent first: benign misses waiting on their retry schedule (#638). Same
// grouping, normalization and #789 guard as FailureAnalysis, scoped to
// status='deferred'.
func (r *Repo) DeferredMisses(ctx context.Context) ([]FailureGroup, error) {
	return r.groupedReasons(ctx, "deferred")
}

// failureRowFilters is the ONE definition of which work_queue rows the Failure
// Analysis and Deferred misses reports count for a status ('failed' or
// 'deferred'): a map from status to a constant WHERE fragment (no leading
// WHERE) binding exactly one argument, the status. A map, not a function, so the
// callers' query strings stay compile-time-constant pieces for gosec (as with
// bucketPredicates). FailureGroupItems reads it so a group's expanded rows
// can never disagree with its count.
// Why 'deferred' carries extra clauses:
// 'deferred' is shared with non-miss writers, so the deferred report keeps
// only genuine provider misses (queue.Defer). Excluded, each parked for the
// worker rather than waiting on a catalog miss:
//   - word recheck (word_timing_state='queued', #982) and upgrade trips
//     (upgrade_queued=1, #553): via queue.NotParkedRecheckSQL, the same
//     predicate every miss sweep uses;
//   - refused waits (queue.DeferRefused, #950): a lane did not answer, so no
//     miss happened; marked by refused_waits > 0 (DeferRefused is its only
//     incrementer, and every settle zeroes it). A row refused and later a
//     real miss keeps refused_waits until it settles and is hidden too.
//
// 'failed' is a hard error from queue.Fail, never a parked non-miss, so it
// is left unfiltered.
var failureRowFilters = map[string]string{
	"failed":   failureBaseFilter,
	"deferred": failureDeferredFilter,
}

const failureDeferredFilter = failureBaseFilter + queue.NotParkedRecheckSQL + ` AND refused_waits = 0`

// groupedReasonsSQL is the grouping query per status, concatenated from the
// constant filters at compile time.
var groupedReasonsSQL = map[string]string{
	"failed":   groupedReasonsSelect + failureBaseFilter + groupedReasonsTail,
	"deferred": groupedReasonsSelect + failureDeferredFilter + groupedReasonsTail,
}

const groupedReasonsSelect = `SELECT status, COALESCE(NULLIF(last_error, ''), ?) AS reason, COUNT(*) AS n
         FROM work_queue
         WHERE `

const groupedReasonsTail = `
         GROUP BY status, reason
         ORDER BY n DESC, status, reason`

const failureBaseFilter = `status = ?
           AND NOT (last_error = ''
                    AND CASE status WHEN 'failed' THEN attempts ELSE miss_count END = 0)`

// groupedReasons groups the work_queue rows of ONE status ('failed' or
// 'deferred') by normalized last_error. The #789 guard is keyed per status: a
// failed row is a non-fetch write at attempts=0, a deferred one at miss_count=0,
// each only when last_error is also empty.
func (r *Repo) groupedReasons(ctx context.Context, status string) ([]FailureGroup, error) {
	query, ok := groupedReasonsSQL[status]
	if !ok {
		return nil, fmt.Errorf("reports: grouped reasons: unsupported status %q", status)
	}
	rows, err := r.db.QueryContext(ctx, query,
		queue.NoReasonRecorded, status)
	if err != nil {
		return nil, fmt.Errorf("reports: grouped reasons (%s): %w", status, err)
	}
	defer func() { _ = rows.Close() }()

	// Merge in Go on the NORMALIZED key, keeping the SQL GROUP BY on the raw one.
	//
	// The database has already collapsed tens of thousands of rows into a couple
	// of dozen raw groups, so this loop re-merges those few rather than pulling
	// every failed row across the wire to normalize it here (#478). SQLite has no
	// regex, so the normalization itself cannot move into the query.
	merged := map[FailureGroup]int64{}
	var order []FailureGroup
	for rows.Next() {
		var g FailureGroup
		if err := rows.Scan(&g.Status, &g.Reason, &g.Count); err != nil {
			return nil, fmt.Errorf("reports: scan failure group: %w", err)
		}
		count := g.Count
		g.Count = 0 // the key is (status, normalized reason); the count is the value
		g.Reason = normalizedReason(g.Reason)
		if _, seen := merged[g]; !seen {
			order = append(order, g)
		}
		merged[g] += count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reports: failure analysis rows: %w", err)
	}

	out := make([]FailureGroup, 0, len(order))
	for _, k := range order {
		k.Count = merged[k]
		out = append(out, k)
	}
	// Re-sort: merging changes the counts the SQL ordered by, so a group that
	// absorbed several others can outrank one the database listed above it.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Status != out[j].Status {
			return out[i].Status < out[j].Status
		}
		return out[i].Reason < out[j].Reason
	})
	return out, nil
}

// ReviewQueueItem is one work_queue row whose synced-lyric timing verdict needs
// operator attention: a demotion (mis_synced) or a quarantine (categorical).
type ReviewQueueItem struct {
	// ID is the work_queue row id, the key of the /preview/{id} player.
	ID     int64
	Artist string
	Title  string
	Album  string
	// Outcome is the persisted internal/timing TimingOutcome string verbatim
	// -- "mis_synced" or "categorical" only, since that is the WHERE clause.
	Outcome string
	// OverrunSeconds is (corrected max lyric timestamp - duration), matching
	// work_queue.overrun_magnitude; negative would not appear here since both
	// review outcomes require an overrun past internal/timing.Tolerance.
	OverrunSeconds float64
	// Ratio is (corrected max timestamp / duration), matching
	// work_queue.overrun_ratio.
	Ratio float64
	// EvaluatedAt is when the timing verdict was reached (work_queue.evaluated_at).
	EvaluatedAt time.Time
	// Previewable reports a row whose recorded tier is a settled word/line one
	// (previewableFilePredicate); the file may still be gone. Decided in
	// SQL from the row, never by touching the disk (the #684 rule).
	Previewable bool
}

// previewableFilePredicate is "the row's recorded state is a settled synced
// word/line tier": the word/line tier predicates MINUS their timing-verdict
// exclusion, built from the same bases. The review queue lists only rows whose
// timing_outcome is mis_synced or categorical, which the tier predicates
// always exclude, so reusing them verbatim would never offer the player here.
// It reflects the RECORDED tier only: a row remediated before a remediation
// cleared sync_tier (#1130) and not yet backfilled by `scan reconcile-remediated`
// can keep a stale tier with its .lrc gone, and the player then 404s. No
// per-row stat decides it (the #684 rule). No leading AND/WHERE.
const previewableFilePredicate = `status = 'done' AND outcome_type = 'synced'
                      AND ((` + wordTierFilePredicate + `) OR (` + lineTierFilePredicate + `))`

// ReviewQueue returns the work_queue rows the timing guard flagged for
// operator review: 'mis_synced' (demoted to .txt, words kept) and
// 'categorical' (quarantined, words dropped) -- the two verdicts #440 defined
// as needing a human look, per the migration 034 comment this report answers.
//
// 'degenerate' is DELIBERATELY excluded even though it also demotes: the
// accept-time guard (#439) already resolved it the same way mis_synced is
// resolved (words kept as .txt), so by the time a row is queryable here the
// action is already taken, not pending. Narrowing to exactly the two verdicts
// the issue names keeps this report answering "what needs a look", not "every
// row that was ever non-Ok".
//
// Source: work_queue.timing_outcome IN ('mis_synced','categorical'), joined
// with the sibling overrun_magnitude/overrun_ratio/evaluated_at columns
// migration 034 added alongside it. Ordered newest-evaluated first, matching
// RecentOutcomes' newest-first convention.
//
// PER-ROW ARTIST/TITLE/ALBUM IS DELIBERATE HERE, unlike GET /metrics: this is
// the authenticated, locally-run Reports surface (internal/web, session-gated),
// not an externally scraped endpoint, and the operator's whole reason to run it
// is to find the specific tracks that need a look -- an aggregate count alone
// would not let them find the sidecar to demote or restore. This mirrors the
// package's existing RecentOutcomes and InstrumentalInventory reports, which
// already carry artist/title/path for the same reason.
func (r *Repo) ReviewQueue(ctx context.Context) ([]ReviewQueueItem, error) {
	return r.ReviewQueueSorted(ctx, ReviewQueueSpec.Default)
}

// ReviewQueueSpec is the Reports Review queue sort (#1260). The default is the
// order ReviewQueue has always used: newest verdict first, id breaking ties.
// Lyrics is not sortable.
var ReviewQueueSpec = tablesort.Spec{
	Columns: map[string]tablesort.Column{
		tablesort.KeyArtist:    {Expr: "artist_key"},
		tablesort.KeyAlbum:     {Expr: "album COLLATE NOCASE"},
		tablesort.KeyTitle:     {Expr: "title_key"},
		tablesort.KeyOutcome:   {Expr: "timing_outcome"},
		tablesort.KeyOverrun:   {Expr: "COALESCE(overrun_magnitude, 0)", DescFirst: true},
		tablesort.KeyRatio:     {Expr: "COALESCE(overrun_ratio, 0)", DescFirst: true},
		tablesort.KeyEvaluated: {Expr: "evaluated_at", DescFirst: true},
	},
	ID:      "id",
	Default: tablesort.Order{Key: tablesort.KeyEvaluated, Desc: true},
}

// ReviewQueueSorted is ReviewQueue ordered by o. The table is unbounded, so the
// row set is the same under every order.
func (r *Repo) ReviewQueueSorted(ctx context.Context, o tablesort.Order) ([]ReviewQueueItem, error) {
	// The ORDER BY is a fixed expression from ReviewQueueSpec, never request text.
	//nolint:gosec // reason: G202: the ORDER BY is a fixed ReviewQueueSpec expression, never request text
	query := `SELECT id, artist, title, album, timing_outcome, overrun_magnitude, overrun_ratio, evaluated_at,
                COALESCE(` + previewableFilePredicate + `, 0)
         FROM work_queue
         WHERE timing_outcome IN ('mis_synced', 'categorical')
         ORDER BY ` + ReviewQueueSpec.OrderBy(o)
	rows, err := r.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("reports: review queue: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []ReviewQueueItem
	for rows.Next() {
		var (
			it             ReviewQueueItem
			overrunSeconds sql.NullFloat64
			ratio          sql.NullFloat64
			evaluatedAt    sql.NullString
		)
		if err := rows.Scan(&it.ID, &it.Artist, &it.Title, &it.Album, &it.Outcome, &overrunSeconds, &ratio, &evaluatedAt, &it.Previewable); err != nil {
			return nil, fmt.Errorf("reports: scan review queue item: %w", err)
		}
		// The 0.0-on-NULL fallback is UNREACHABLE for this report's filter, and
		// is kept as a guard rather than as live behavior. Both outcomes the
		// WHERE admits (mis_synced, categorical) are reached in timing.Evaluate
		// only on a MEASURED comparison, so queue.SetTimingOutcome always writes
		// both magnitude columns non-NULL for such a row.
		//
		// It matters if that filter ever widens: unknown_duration carries
		// Measured=false and therefore NULL magnitudes, and a 0.0 rendered there
		// would read as "no overrun" -- the opposite of "not measured". A caller
		// adding an outcome to the IN list must decide how absence renders
		// rather than inheriting this zero.
		it.OverrunSeconds = overrunSeconds.Float64
		it.Ratio = ratio.Float64
		if evaluatedAt.Valid && evaluatedAt.String != "" {
			t, perr := time.Parse(timeFormat, evaluatedAt.String)
			if perr != nil {
				return nil, fmt.Errorf("reports: parse evaluated_at %q: %w", evaluatedAt.String, perr)
			}
			it.EvaluatedAt = t
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reports: review queue rows: %w", err)
	}
	return out, nil
}

// normalizedReason applies the shared signature normalization while preserving
// the queue.NoReasonRecorded sentinel the SQL COALESCE produces for an empty
// last_error. Normalize maps empty to empty, so routing the sentinel through it
// unchanged keeps one bucket rather than splitting into NoReasonRecorded and an
// empty string.
func normalizedReason(reason string) string {
	if reason == queue.NoReasonRecorded {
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
	return queue.NoReasonRecorded
}

// UpNextItem is one buffered work_queue row the worker will claim next, in the
// order it will be claimed. Priority is the raw tier value; the caller maps it
// to a display label ("miss"/"fresh"). CreatedAt drives the "waited" column.
type UpNextItem struct {
	// ID is the work_queue row id (#1434): the handle the mark action addresses.
	ID     int64
	Artist string
	Title  string
	// Album is the row's album, empty when not recorded.
	Album    string
	Priority int
	// ManualInstrumental is true for a row an operator marked instrumental by
	// hand (manual_instrumental_at, #1218). A mark settles the row, so a listed
	// row is normally unmarked; the flag is read so the icon shows the recorded
	// state rather than assuming it.
	ManualInstrumental bool
	// ErrorRetry is true for a failed row that is not an upgrade trip, so the
	// panel can tell a chronic retry at the upgrade priority from a trip (#1810).
	ErrorRetry bool
	// CreatedAt is when the row entered the queue (work_queue.created_at). Zero
	// only if the stored value is unparsable, which the schema default prevents.
	CreatedAt time.Time
}

// UpNext returns the shuffled lookahead buffer (#571) in claim order: the rows
// the worker will process next, ordered by batch_seq ascending, capped at limit.
//
// Source: work_queue rows with a non-null batch_seq. A NULL batch_seq means
// "unbuffered" -- either the buffer was never drawn (batching disabled via
// queue.batch_size = 0, or an idle queue) or the row was already claimed
// (Dequeue clears batch_seq atomically at claim). The predicate mirrors the
// batched-claim SQL exactly (status IN ('pending','failed','deferred') AND
// next_attempt_at <= now), so this lists only rows the worker would actually
// serve; a buffered row that has since become ineligible is skipped here just as
// the claim would skip it. An empty result is the panel's empty-state signal.
//
// now is compared as an RFC3339 UTC string, matching internal/queue.formatTime;
// the stored timestamps are lexically ordered, so a string comparison is a
// correct time comparison (do not substitute SQLite datetime('now'), which
// mismatches the stored 'T...Z' layout).
func (r *Repo) UpNext(ctx context.Context, limit int) ([]UpNextItem, error) {
	if limit <= 0 {
		return nil, nil
	}
	now := time.Now().UTC().Format(timeFormat)
	rows, err := r.db.QueryContext(ctx,
		`SELECT id, artist, title, album, priority, created_at, manual_instrumental_at IS NOT NULL,
                status = 'failed' AND upgrade_queued = 0
         FROM work_queue
         WHERE batch_seq IS NOT NULL
           AND status IN ('pending', 'failed', 'deferred')
           AND next_attempt_at <= ?
         ORDER BY batch_seq ASC
         LIMIT ?`,
		now, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("reports: up next: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []UpNextItem
	for rows.Next() {
		var (
			it        UpNextItem
			createdAt sql.NullString
		)
		if err := rows.Scan(&it.ID, &it.Artist, &it.Title, &it.Album, &it.Priority, &createdAt, &it.ManualInstrumental, &it.ErrorRetry); err != nil {
			return nil, fmt.Errorf("reports: scan up next: %w", err)
		}
		if createdAt.Valid && createdAt.String != "" {
			t, err := time.Parse(timeFormat, createdAt.String)
			if err != nil {
				return nil, fmt.Errorf("reports: parse created_at %q: %w", createdAt.String, err)
			}
			it.CreatedAt = t
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reports: up next rows: %w", err)
	}
	return out, nil
}

// MaintenanceMarkerLRCNormalize names the maintenance_markers (migration 027)
// row that records the most recent applied `scan reconcile-lrc --yes` pass
// (#929). internal/commands.markLRCNormalizeApply is the sole writer;
// LastLRCNormalization below is the sole reader. Defined here, not in
// internal/commands, so both sides of the read/write seam name the same
// constant rather than two packages independently agreeing on a string.
const MaintenanceMarkerLRCNormalize = "lrc_normalize_last_apply"

// LRCNormalizationSummary reports the most recent applied .lrc stacked-line
// normalization pass (#929): how many sidecars were rewritten, and when.
type LRCNormalizationSummary struct {
	// Ever reports whether any apply pass has ever run against this database.
	// False on a fresh install (or one that has only ever run reconcile-lrc in
	// dry-run mode, which never applies and so never stamps this marker) --
	// the pre-pass state the caller must render sensibly rather than as a
	// bare zero.
	Ever bool
	// Normalized is the count of .lrc sidecars the most recent apply pass
	// rewrote (maintenance_markers.detail_count). Meaningful only when Ever
	// is true; zero on a pass that ran and found nothing to rewrite is a
	// legitimate "already clean" result. The caller (internal/web's
	// formatLRCNormalizeSummary) renders that zero-and-Ever state as its own
	// distinct sentence, separate from both the never-run (Ever false) state
	// and the nonzero-count sentence -- so despite sharing the value 0 with
	// Ever's own zero value, Normalized==0 with Ever==true is a DIFFERENT,
	// distinguishable state once rendered, not a collapsed one.
	Normalized int64
	// CompletedAt is when the most recent apply pass finished
	// (maintenance_markers.completed_at). Zero value when Ever is false.
	CompletedAt time.Time
}

// LastLRCNormalization returns the most recent applied `scan reconcile-lrc
// --yes` pass, sourced from the maintenance_markers row
// internal/commands.markLRCNormalizeApply upserts on every apply (#929).
//
// SCOPE, matching the design decision recorded on #929: this reports only
// APPLIED rewrites. The unattended, marker-gated serve-startup discovery
// pass (internal/commands.runLRCStackedCheck) is deliberately dry-run only
// -- it never calls lrcbackfill with Apply=true and so never writes this
// marker -- so a deployment that has only ever booted (never run the CLI
// with --yes) correctly reads as Ever=false here, even if the startup check
// already logged a nonzero stacked count. The two surfaces answer different
// questions: the startup log tells an operator a problem exists, and this
// tells them what the fix (the CLI) has actually done about it.
//
// A row absent (sql.ErrNoRows) is not an error -- it is the honest "never
// run" state -- and renders as LRCNormalizationSummary{}, Ever=false.
func (r *Repo) LastLRCNormalization(ctx context.Context) (LRCNormalizationSummary, error) {
	var (
		completedAt string
		count       sql.NullInt64
	)
	err := r.db.QueryRowContext(ctx,
		`SELECT completed_at, detail_count FROM maintenance_markers WHERE name = ?`,
		MaintenanceMarkerLRCNormalize,
	).Scan(&completedAt, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return LRCNormalizationSummary{}, nil
	}
	if err != nil {
		return LRCNormalizationSummary{}, fmt.Errorf("reports: last lrc normalization: %w", err)
	}
	t, perr := time.Parse(timeFormat, completedAt)
	if perr != nil {
		// completed_at's schema default (migration 027) and this row's sole
		// writer both use the same strftime layout, so a parse failure here
		// means a hand-edited or corrupted row rather than a normal state --
		// surfaced as an error rather than silently rendering a zero time
		// that would read as "just now" or "never" to a caller that does not
		// separately check for it.
		return LRCNormalizationSummary{}, fmt.Errorf("reports: parse lrc normalization completed_at %q: %w", completedAt, perr)
	}
	return LRCNormalizationSummary{Ever: true, Normalized: count.Int64, CompletedAt: t}, nil
}

// QueueEligibility partitions the not-yet-done backlog by readiness: Eligible
// rows are claimable now, RetryBackoff rows are waiting out a retry delay, and
// Buffered is the eligible subset already stamped into the lookahead buffer.
type QueueEligibility struct {
	// Eligible counts rows the worker can claim now (status pending/failed/
	// deferred, next_attempt_at <= now). This is the "of M eligible" header total.
	Eligible int64
	// RetryBackoff counts rows in the same statuses whose next_attempt_at is still
	// in the future -- rows not yet actionable because a retry delay has not
	// elapsed. The empty state uses it to distinguish "nothing queued" from
	// "everything waiting out a retry delay".
	//
	// NAMED FOR THE MECHANISM, NOT THE OLD LABEL. This count is governed by
	// api.miss_backoff_base_hours, and is unrelated to every config key spelled
	// "cooldown" (api.cooldown, providers.petitlyrics_cooldown_seconds,
	// instrumental_detector.cooldown_seconds, and its backfill twin) -- all four
	// of those are REQUEST PACING, the gap between outbound calls. Calling this
	// "cooldown" sent an operator hunting for a pacing knob to shorten a retry
	// delay, which no pacing key can do; the lever is `queue recheck --deferred`.
	RetryBackoff int64
	// Buffered counts the eligible rows currently stamped into the lookahead
	// buffer (batch_seq IS NOT NULL) -- the TRUE size of the buffer, independent
	// of any display cap on UpNext. The header uses this so a capped UpNext page
	// never misreports the buffered count (#572 CR).
	Buffered int64
}

// QueueEligibility returns the eligible, retry-backoff, and buffered counts for the
// Up-next panel header and empty state, in one query so all three share a single
// now and cannot skew against each other.
//
// Source: work_queue rows with status IN ('pending','failed','deferred'), split
// on next_attempt_at <= now (see UpNext on the string-comparison contract); the
// buffered tally additionally requires batch_seq IS NOT NULL, matching UpNext's
// predicate exactly. A SUM over zero matching rows is NULL in SQLite, so each
// total is scanned through sql.NullInt64 and defaults to 0.
func (r *Repo) QueueEligibility(ctx context.Context) (QueueEligibility, error) {
	now := time.Now().UTC().Format(timeFormat)
	var eligible, retryBackoff, buffered sql.NullInt64
	if err := r.db.QueryRowContext(ctx,
		`SELECT
             SUM(CASE WHEN next_attempt_at <= ? THEN 1 ELSE 0 END),
             SUM(CASE WHEN next_attempt_at >  ? THEN 1 ELSE 0 END),
             SUM(CASE WHEN batch_seq IS NOT NULL AND next_attempt_at <= ? THEN 1 ELSE 0 END)
         FROM work_queue
         WHERE status IN ('pending', 'failed', 'deferred')`,
		now, now, now,
	).Scan(&eligible, &retryBackoff, &buffered); err != nil {
		return QueueEligibility{}, fmt.Errorf("reports: queue eligibility: %w", err)
	}
	return QueueEligibility{
		Eligible:     eligible.Int64,
		RetryBackoff: retryBackoff.Int64,
		Buffered:     buffered.Int64,
	}, nil
}
