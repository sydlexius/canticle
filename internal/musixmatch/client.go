package musixmatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sydlexius/canticle/internal/lrcnormalize"
	"github.com/sydlexius/canticle/internal/models"
	"github.com/sydlexius/canticle/internal/normalize"
	"github.com/valyala/fastjson"
)

const (
	// adaptiveMaxLevel caps the adaptive ratcheting level. The effective request
	// interval is minInterval << adaptiveLevel, so a max level of 3 yields a
	// maximum multiplier of 1 << 3 = 8x the configured cooldown floor.
	adaptiveMaxLevel = 3
	// adaptiveSuccessThreshold is the number of consecutive successful fetches
	// required before the adaptive level steps down by one. Requiring a sustained
	// clean streak prevents premature recovery that would restart the sawtooth.
	adaptiveSuccessThreshold = 5
	// adaptiveDecayInterval is how long the pacer must go without a fresh
	// OnThrottle before it eases the adaptive level down by one step, evaluated
	// lazily on each pace() call (see decayLocked) rather than by a background
	// goroutine/ticker. It exists because adaptiveSuccessThreshold alone can
	// starve: measured production traffic settled 52 items in the window after
	// the last ratchet with only 2 reaching OnSuccess (most were benign misses,
	// which never reach the pacer), so the consecutive-streak path is
	// effectively unreachable and the level would otherwise be permanent until
	// restart (#492). 20 minutes is a deliberate middle ground: a full unwind
	// from adaptiveMaxLevel takes 3 * this (60 minutes), which is long enough
	// that a short lull between genuine 401s does not immediately erase the
	// ratchet and re-provoke the provider, but short enough to recover within a
	// single day of serve-mode operation even when catalog-hit luck is poor.
	adaptiveDecayInterval = 20 * time.Minute
)

// Sentinel errors returned by the Musixmatch client. Callers should use
// errors.Is to test for these classes rather than string-matching the message.
var (
	// ErrUnauthorized indicates a 401 from the Musixmatch API (HTTP, envelope
	// or matcher). The token may be invalid, expired, or (per observed
	// behavior) the egress IP may be throttled. Treat as a circuit-breaker signal.
	ErrUnauthorized = errors.New("musixmatch: unauthorized")
	// ErrRateLimited indicates an HTTP or envelope 429 from the Musixmatch API.
	// Treat as a circuit-breaker signal.
	ErrRateLimited = errors.New("musixmatch: rate limited")
	// ErrForbidden indicates an HTTP or envelope 403 on a lookup: the provider
	// (or its edge) refused the request outright, usually because the egress address is
	// blocked (#1372). It is kept apart from ErrRateLimited and
	// ErrUnauthorized: it is not handled as throttling or as a token rejection.
	ErrForbidden = errors.New("musixmatch: forbidden")
	// ErrNotFound indicates HTTP 404 or an inner status_code 404 from the
	// Musixmatch API meaning no matching track or lyrics were found.
	ErrNotFound = errors.New("musixmatch: no results found")
	// ErrNoLyrics indicates the track was matched but no usable lyrics could be
	// obtained: the catalog has no synced or plain lyrics, the lyrics are
	// restricted, or the response omitted the lyrics payload. Like ErrNotFound,
	// this is a benign miss (see IsBenignMiss): there are no fetchable lyrics
	// now and the upstream result is stable (it will not change on a near-term
	// retry), so callers must not count it as a fetch failure for backoff.
	//
	// Restricted tracks (licensing) are also classified here. Such restrictions
	// can be permanent, so a track wrapped as ErrNoLyrics may be re-checked on
	// the fixed benign-miss cooldown indefinitely; Defer never increments the
	// attempt count, so there is no natural ceiling. This is intentional:
	// catalogs and licensing change over time, and the days-scale cadence keeps
	// the cost negligible.
	ErrNoLyrics = errors.New("musixmatch: no lyrics available")
	// ErrTruncatedResponse indicates a structurally valid response (HTTP 200,
	// track present) whose inner data is missing -- e.g. has_subtitles=1 but the
	// subtitle_body is empty. This was originally observed during egress-IP
	// throttling, but detection here only proves the body was hollow for THIS
	// request; the callers (orchestrator, worker) classify it as a benign miss
	// rather than a throttle signal, since an empty body is deterministic per
	// request and not evidence of a transient rate limit (#496).
	ErrTruncatedResponse = errors.New("musixmatch: truncated or empty response body")
	// ErrUnparsableSubtitleBody indicates a non-empty subtitle_body that is
	// neither LRC text nor a JSON cue array -- i.e. the provider changed its
	// encoding again. It exists so a format change is a NAMED, greppable
	// condition rather than a bare parse error: an unwrapped error carries no
	// sentinel, so orchestrator.ClassifyOutcome falls through to
	// OutcomeTransport, which outranks OutcomeBenignMiss in precedence(), and
	// every attempt then takes attempts++ plus geometric backoff toward
	// retirement (the #748 mechanism). That is exactly how the 2026-09-04
	// LRC-format change silently burned retry budget across the deferred
	// backlog while presenting as "invalid character '0' after array element".
	//
	// It IS a benign miss for RETRY purposes (see IsBenignMiss) and that is not a
	// contradiction of the paragraph above -- the two concerns are separate:
	//
	//   - RETRY/BACKOFF: bounded-retry path. Retrying cannot fix an encoding
	//     change, so a geometric backoff toward the 1h cap buys nothing.
	//   - VISIBILITY: this DISTINCT sentinel. It is greppable, separately
	//     countable, and never conflated with "no such track", which is what
	//     keeps the next format change from hiding.
	//
	// An earlier revision of this comment said "deliberately NOT a benign miss",
	// which described the visibility concern but read as a claim about the retry
	// classification, and contradicted IsBenignMiss below.
	ErrUnparsableSubtitleBody = errors.New("musixmatch: unrecognized subtitle_body encoding")
	// ErrMatchMismatch indicates the matcher returned a track that does not
	// correspond to the request at all -- neither the artist nor the title
	// resembles what was asked for.
	//
	// Measured live 2026-09-04 (#838): the endpoint returned ONE fixed track for
	// every query, including a deliberately nonsensical artist/title. Writing
	// such a response would stamp one unrelated song's lyrics across the whole
	// library, so this check is what makes the LRC parse fix safe to ship: the
	// parse failure had been failing CLOSED and incidentally protecting the
	// library, and fixing it alone would convert a visible outage into silent
	// corruption.
	//
	// Distinct from ErrNotFound: "the answer is wrong" is not "there is no
	// answer". Both take the bounded-retry path, but only one of them means the
	// provider is misbehaving.
	ErrMatchMismatch = errors.New("musixmatch: response does not match the requested track")
	// ErrUnmatchable indicates the track carries none of the fields the matcher
	// could use to find it: no title text, and neither alternate identifier
	// (ISRC, Spotify id) that could resolve a match without one (#479). It is
	// checked BEFORE any request is built or paced: there is no point spending
	// an outbound call, a reserved pacer slot, or provider budget on a query
	// this client can already tell has no possible answer -- the request would
	// be identical, and identically unanswerable, on every retry.
	//
	// That determinism is exactly the property IsBenignMiss tests for, so this
	// is a benign miss like the other deterministic-response sentinels above,
	// not a genuine upstream failure: the queue row is not retired, and
	// re-tagging the file with a title (or an ISRC) later lets it be
	// reconsidered on the ordinary benign-miss cooldown. A distinct,
	// permanently-terminal state for a population that stays unmatchable
	// forever is a separate concern (#477), not built here.
	//
	// Deliberately does NOT require ArtistName: checkMatchCorresponds already
	// treats a blank artist as legitimately incomparable rather than a
	// mismatch (some callers -- probes, certain scan paths -- leave it blank by
	// design), and #479's own prod diagnostic found the failing population had
	// a PRESENT artist; title is the field actually missing.
	ErrUnmatchable = errors.New("musixmatch: track has no title or alternate identifier to match against")
	// ErrMatcherClientError indicates the matcher's inner status_code fell in
	// the 4xx client-error range for a code this client does not otherwise
	// give its own name (401 and 404 are handled explicitly above; 429 is
	// deliberately EXCLUDED -- see the switch in findLyricsOnce, and never
	// route a rate limit here). A 4xx is, by construction, a verdict the
	// server reached about THIS REQUEST: it recurs identically on a near-term
	// retry, exactly like the already-handled 404, so it belongs on the same
	// bounded benign-miss path rather than the genuine/transient default
	// (#479). This is belt-and-braces alongside ErrUnmatchable above: the
	// titleless case that motivated #479 is meant to be intercepted by that
	// guard before any request is sent, but this protects against every OTHER
	// cause of a stable 4xx the client has not yet named.
	ErrMatcherClientError = errors.New("musixmatch: matcher rejected the request (client error)")
)

// transportError converts a request-build or transport failure into a clean,
// groupable error that carries neither the request URL nor the usertoken. Go
// wraps http.Client.Do and http.NewRequestWithContext failures in a *url.Error
// whose message embeds the full request URL -- which contains the usertoken and
// the per-track query params (q_artist/q_track/q_album). Storing that raw
// fragments the failure-analysis grouping (every URL is unique, so each failure
// becomes its own single-count reason) and writes secrets plus library metadata
// into work_queue.last_error. Unwrapping to the underlying cause yields a stable
// "musixmatch: transport error: <cause>" (e.g. connection refused, timeout) that
// aggregates across tracks, while %w preserves errors.Is/As so the worker still
// classifies context cancellation and the like. Dropping the URL entirely also
// removes any need to scrub the token from the message.
func transportError(err error) error {
	cause := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cause = urlErr.Err
	}
	return fmt.Errorf("musixmatch: transport error: %w", cause)
}

// tokenRenewalError marks the upstream "renew" hint: the usertoken must be
// regenerated. It satisfies errors.Is for BOTH itself and ErrUnauthorized, so
// the circuit breaker (which keys off ErrUnauthorized) still trips while callers
// that care can distinguish a definite renewal from an ambiguous bare 401.
type tokenRenewalError struct{}

func (tokenRenewalError) Error() string { return "musixmatch: token renewal required" }

func (tokenRenewalError) Is(target error) bool {
	return target == ErrUnauthorized || target == ErrTokenRenewalRequired
}

// ErrTokenRenewalRequired indicates the upstream explicitly signaled the token
// must be renewed (in-body status_code 401 with hint=renew). This is the one
// genuine "renew your token" case, distinct from a bare 401 (which is, per
// observed behavior, usually an egress-IP throttle). errors.Is reports true for
// both ErrTokenRenewalRequired and ErrUnauthorized, so the circuit still trips.
var ErrTokenRenewalRequired error = tokenRenewalError{}

// IsBenignMiss reports whether err represents a benign miss: the track has no
// fetchable lyrics now (either no match at all, or a match with no usable
// lyrics). These outcomes are not failures of the API or the network, and the
// upstream result is stable -- it will not change on a near-term retry. Callers
// (worker, app) use this to skip the geometric backoff and the immediate retry
// that genuine, transient failures warrant. (This concerns only the upstream
// result; the queue row is not retired -- the worker re-checks it later on a
// generous cooldown as the catalog grows.)
// The deterministic-response sentinels below are included because they share
// the property this function tests for -- the upstream result is stable and a
// near-term retry cannot change it -- even though the track may well HAVE
// lyrics. A truncated body, an unrecognized subtitle_body encoding, a response
// for the wrong track, an unmatchable query (#479), and a matcher 4xx client
// error (#479) are all facts about THIS request or response, not evidence of a
// transient fault, so backing off geometrically buys nothing.
//
// This matters because internal/app (the `canticle fetch` CLI) calls this
// function DIRECTLY and never reaches orchestrator.ClassifyOutcome. Classifying
// them only in the orchestrator fixed serve mode and left the CLI backing off
// 1s, 2s, 4s ... toward the 1h cap on conditions no wait resolves. Serve mode is
// unaffected by their presence here: worker.go gates on ClassifyOutcome
// deliberately, so the two paths agree rather than diverge.
func IsBenignMiss(err error) bool {
	return errors.Is(err, ErrNotFound) ||
		errors.Is(err, ErrNoLyrics) ||
		errors.Is(err, ErrTruncatedResponse) ||
		errors.Is(err, ErrUnparsableSubtitleBody) ||
		errors.Is(err, ErrMatchMismatch) ||
		errors.Is(err, ErrUnmatchable) ||
		errors.Is(err, ErrMatcherClientError)
}

// IsNoMatch reports a genuine no-match, the only miss that answers the word
// question (#982); other benign misses say nothing about word data. Only
// ErrNotFound qualifies: ErrUnmatchable fires before any request, and
// ErrMatchMismatch means the provider returned a DIFFERENT track, so neither
// says whether the requested track has word timings. A matcher 4xx other than
// 404 refuses THIS request's shape, which a client fix changes.
func IsNoMatch(err error) bool {
	return errors.Is(err, ErrNotFound)
}

// TokenRenewer supplies a replacement token when the API explicitly signals that
// the current one is finished. It is deliberately narrow: the ONLY trigger is the
// body-level hint=renew signal (see ErrTokenRenewalRequired), never a bare HTTP
// 401, which observed behavior says is usually an egress/token throttle rather
// than a dead credential (#554).
type TokenRenewer interface {
	Renew(ctx context.Context) (string, error)
}

// Client communicates with the Musixmatch desktop API.
type Client struct {
	// Token is the initial token. Read it through currentToken(), which also sees
	// a token installed later by a renewal.
	Token      string
	httpClient *http.Client

	// tokenMu guards the renewed token. It is separate from mu (the pacer lock) so
	// a token read can never nest inside the pacing critical section.
	tokenMu sync.RWMutex
	// renewedToken, when non-empty, supersedes Token after a successful renewal.
	renewedToken string
	// renewMu single-flights the renewal path so concurrent hint=renew signals
	// produce ONE mint rather than one per goroutine. It is held across the mint
	// call, so it is deliberately NOT tokenMu (which must stay uncontended for
	// per-request token reads).
	renewMu sync.Mutex
	// renewer, when non-nil, mints a replacement token on the hint=renew signal.
	// Nil disables renewal entirely, which is the behavior for every caller that
	// supplies its own operator token.
	renewer TokenRenewer

	// pacer fields -- zero value means no pacing (minInterval == 0).
	mu          sync.Mutex
	minInterval time.Duration
	lastRequest time.Time
	now         func() time.Time
	sleep       func(ctx context.Context, d time.Duration) bool

	// Adaptive pacing state, guarded by mu. adaptiveLevel ratchets the effective
	// request interval: effectiveMultiplier = 1 << adaptiveLevel (so level 0 ==
	// 1x, the configured floor). It rises on throttle notifications and only
	// falls after a sustained success streak, so it persists across circuit
	// recovery cycles (the breaker's trip count is deliberately NOT used).
	adaptiveLevel        int
	consecutiveSuccesses int
	// lastLevelChange is the time adaptiveLevel last changed (up via OnThrottle,
	// or down via either the success streak or time decay). The zero value means
	// "never changed" -- decayLocked will not fire until a throttle has actually
	// occurred, since there is nothing to decay from and no meaningful elapsed
	// window to measure.
	lastLevelChange time.Time
	// lastThrottle is the time of the most recent OnThrottle call, guarded by
	// mu. Unlike lastLevelChange it is NOT touched by step-downs, so it answers
	// "when was this provider last throttled". The zero value means never.
	lastThrottle time.Time
}

// PacerStats is a point-in-time snapshot of the adaptive pacer's state.
type PacerStats struct {
	// Level is the adaptive ratcheting level the next request would use
	// (0..adaptiveMaxLevel), i.e. after any time decay already due.
	Level int
	// EffectiveInterval is the configured floor scaled by the level
	// (minInterval << Level). Zero when pacing is disabled.
	EffectiveInterval time.Duration
	// LastThrottle is the time of the most recent throttle notification, or the
	// zero time if the pacer has never been throttled.
	LastThrottle time.Time
}

// PacerStats returns a snapshot of the adaptive pacer taken under the pacer
// lock; the lock is released before returning and nothing is called out while
// it is held. Read-only: the lazy time decay is evaluated on copies (via
// decayedLevel) and never written back, so an idle pacer, an open breaker or an
// inactive provider still reports the level a request made now would use, and
// the snapshot mutates nothing (including consecutiveSuccesses).
//
// No caller exists yet; the live settings pacing block wires it later (#559).
func (c *Client) PacerStats() PacerStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	level, _ := decayedLevel(c.adaptiveLevel, c.lastLevelChange, c.now())
	s := PacerStats{Level: level, LastThrottle: c.lastThrottle}
	if c.minInterval > 0 {
		s.EffectiveInterval = effectiveInterval(c.minInterval, level)
	}
	return s
}

// effectiveInterval scales the configured floor by the adaptive level
// (min << level), saturating at math.MaxInt64 instead of overflowing. The
// config clamp can hand the pacer the largest representable Duration; a plain
// shift or multiply would wrap negative, which pace() reads as "no pacing", so
// an enormous cooldown would silently become an unpaced lane at level >= 1.
// pace and PacerStats both use this so they cannot drift.
func effectiveInterval(minInterval time.Duration, level int) time.Duration {
	if minInterval <= 0 || level <= 0 {
		return minInterval
	}
	if minInterval > time.Duration(math.MaxInt64)>>uint(level) {
		return time.Duration(math.MaxInt64)
	}
	return minInterval << uint(level)
}

// SetTokenRenewer installs the renewer consulted when the API signals
// hint=renew. A nil renewer leaves renewal disabled.
func (c *Client) SetTokenRenewer(r TokenRenewer) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	c.renewer = r
}

// currentToken returns the token to send: the renewed one when a renewal has
// succeeded, otherwise the token supplied at construction.
func (c *Client) currentToken() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	if c.renewedToken != "" {
		return c.renewedToken
	}
	return c.Token
}

// installRenewedToken records a freshly minted token for subsequent requests.
func (c *Client) installRenewedToken(tok string) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	c.renewedToken = tok
}

// tokenRenewer returns the configured renewer, or nil.
func (c *Client) tokenRenewer() TokenRenewer {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.renewer
}

// NewClient creates a new Musixmatch API client.
func NewClient(token string) *Client {
	return NewClientWithHTTP(token, &http.Client{Timeout: 30 * time.Second})
}

// NewClientWithHTTP is NewClient over the caller's HTTP client, so a test in
// another package can route the client without touching http.DefaultTransport.
func NewClientWithHTTP(token string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		Token:      token,
		httpClient: httpClient,
		now:        time.Now,
		sleep:      ctxSleep,
	}
}

// ctxSleep sleeps for d, returning true when the sleep completes and false when
// ctx is canceled before d elapses.
func ctxSleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// WithMinInterval sets the minimum duration between outbound API requests.
// It returns c so callers can chain it on construction:
//
//	client := musixmatch.NewClient(token).WithMinInterval(15 * time.Second)
//
// A zero or negative value disables pacing (the default). The write is
// guarded by the same mutex pace() reads minInterval under (#494), so calling
// this concurrently with in-flight FindLyrics calls is race-free -- but it is
// still not a supported runtime reconfiguration knob: a concurrent caller may
// observe either the old or the new interval for any given pace() call, with
// no ordering guarantee beyond "no data race." Prefer setting it once before
// sharing the client across goroutines.
func (c *Client) WithMinInterval(d time.Duration) *Client {
	c.mu.Lock()
	c.minInterval = d
	c.mu.Unlock()
	return c
}

// MinInterval returns the configured minimum request interval. A zero value
// means pacing is disabled. Guarded by the same mutex WithMinInterval writes
// under (#494).
func (c *Client) MinInterval() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.minInterval
}

// pace enforces the minimum request interval. It must be called at the top of
// FindLyrics before the HTTP request is built. When minInterval is zero or
// negative it returns immediately. Otherwise, under the lock, it computes the
// next free slot from lastRequest and the adaptive interval, advances
// lastRequest to that slot (reserving it before releasing the lock), then
// sleeps outside the lock for whatever wait remains. Reserving the slot under
// the lock is what prevents convoying: N concurrent callers each claim a
// distinct, sequential slot rather than all reading the same lastRequest,
// computing the same wait, and bursting together when their sleeps elapse.
//
// The wait is ctx-cancellable; if the context is canceled during the wait
// pace returns ctx.Err() wrapped with context. A canceled caller releases its
// reserved slot best-effort (see the rollback below) so it does not push every
// later caller back one interval.
func (c *Client) pace(ctx context.Context) error {
	c.mu.Lock()
	// minInterval is read under the lock (#494): it is written by
	// WithMinInterval, which also takes c.mu, so reading it before Lock (as this
	// used to) was a bare data race against any concurrent setter, independent
	// of the adaptive-state fields below.
	if c.minInterval <= 0 {
		c.mu.Unlock()
		return nil
	}
	now := c.now()
	// Lazily evaluate time-based ratchet-down before reading the level: this is
	// the sole checkpoint (no goroutine/ticker), so it must run on every pace()
	// call, under the same lock that guards adaptiveLevel.
	c.decayLocked(now)
	// Adaptive interval: minInterval scaled by the current ratcheting level.
	// minInterval is the floor (level 0 == 1x), keeping api.cooldown as the
	// explicit override the operator configured.
	adaptiveLevel := c.adaptiveLevel
	effectiveMultiplier := 1 << adaptiveLevel
	baseInterval := c.minInterval
	interval := effectiveInterval(baseInterval, adaptiveLevel)
	// Reserve this caller's slot under the lock. The earliest the next request
	// may proceed is one effective interval after the previously reserved slot;
	// if that is already in the past, the slot is now. Advancing lastRequest to
	// the reserved slot means the next caller computes its own later slot, so
	// concurrent callers serialize instead of all sleeping the same wait.
	prev := c.lastRequest
	next := prev.Add(interval)
	if next.Before(now) {
		next = now
	}
	c.lastRequest = next
	wait := next.Sub(now)
	c.mu.Unlock()

	if adaptiveLevel > 0 {
		slog.Debug("musixmatch pacer: adaptive interval in effect",
			"level", adaptiveLevel, "multiplier", effectiveMultiplier,
			"effective_interval", interval, "base_interval", baseInterval)
	}

	if wait > 0 {
		slog.Debug("musixmatch pacer: waiting before next request", "wait", wait)
		if !c.sleep(ctx, wait) {
			// The wait was canceled before this caller ever used its slot.
			// Release the reservation best-effort: only if lastRequest is still
			// exactly the slot we reserved (no later caller has reserved past
			// us) do we roll it back to the value we reserved from. If a later
			// caller already advanced lastRequest, leave it alone rather than
			// stomp a newer reservation. Use Equal for the time comparison.
			c.mu.Lock()
			if c.lastRequest.Equal(next) {
				c.lastRequest = prev
			}
			c.mu.Unlock()
			return fmt.Errorf("musixmatch: pace: %w", ctx.Err())
		}
	}
	return nil
}

// OnThrottle implements the providers.AdaptivePacer interface. It raises the
// adaptive ratcheting level by one (capped at adaptiveMaxLevel), increasing the
// effective request interval, and resets the consecutive-success counter. It
// takes no parameter: the level is maintained independently of the circuit
// breaker's trip count so it persists across circuit recovery cycles (using the
// breaker's trips would snap the multiplier back to 1x on every recovery, the
// exact sawtooth this fixes). It always resets the decay clock to now, so a
// fresh throttle re-ratchets immediately and time decay cannot fire again until
// a full adaptiveDecayInterval of throttle-free time has passed since THIS
// event -- the provider gets the full benefit of the doubt period after every
// genuine throttle signal.
func (c *Client) OnThrottle() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.adaptiveLevel < adaptiveMaxLevel {
		c.adaptiveLevel++
	}
	c.consecutiveSuccesses = 0
	c.lastLevelChange = c.now()
	c.lastThrottle = c.lastLevelChange
}

// OnSuccess implements the providers.AdaptivePacer interface. It records a
// successful fetch; once consecutiveSuccesses reaches adaptiveSuccessThreshold
// it steps the adaptive level down by one (floored at 0) and resets the
// counter, gradually easing the effective interval back toward the floor. This
// streak-based path and decayLocked's time-based path are independent triggers
// for the same step-down action; either one firing resets the decay clock so
// the two do not double-count the same window.
func (c *Client) OnSuccess() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.consecutiveSuccesses++
	if c.consecutiveSuccesses >= adaptiveSuccessThreshold {
		if c.adaptiveLevel > 0 {
			c.adaptiveLevel--
			c.lastLevelChange = c.now()
		}
		c.consecutiveSuccesses = 0
	}
}

// decayLocked steps the adaptive level down by one for each full
// adaptiveDecayInterval that has elapsed, throttle-free, since lastLevelChange.
// Called under c.mu from pace() -- the natural per-request checkpoint -- so no
// goroutine or lifecycle is needed to drive it. Looping (rather than a single
// step) bounds the catch-up to however much wall-clock time has genuinely
// elapsed, e.g. after an idle period with no requests at all, while never
// stepping down faster than one level per adaptiveDecayInterval. It does not
// consult minInterval: the floor guarantee comes from level 0 already being the
// operator's configured minInterval (1x multiplier) -- adaptiveLevel cannot go
// negative, so decay can never make the effective interval faster than that
// floor. OnThrottle must still win a race with decay: it is the only path that
// raises the level, and it always runs to completion under the same lock decay
// runs under, so worst case is one extra request slips through at the eased
// interval before the next throttle re-ratchets (an intentional, bounded cost
// per the design constraints, not a bug).
func (c *Client) decayLocked(now time.Time) {
	level, last := decayedLevel(c.adaptiveLevel, c.lastLevelChange, now)
	if level != c.adaptiveLevel {
		c.consecutiveSuccesses = 0
	}
	c.adaptiveLevel, c.lastLevelChange = level, last
}

// decayedLevel is the pure time-decay arithmetic shared by decayLocked (which
// applies it) and PacerStats (which only reports it): one level per full
// adaptiveDecayInterval elapsed since last, never below 0, and never when last
// is the zero time. It returns the decayed level and the advanced decay clock.
func decayedLevel(level int, last, now time.Time) (int, time.Time) {
	for level > 0 && !last.IsZero() && now.Sub(last) >= adaptiveDecayInterval {
		level--
		last = last.Add(adaptiveDecayInterval)
	}
	return level, last
}

// Name returns the provider name.
func (c *Client) Name() string {
	return "musixmatch"
}

// FindLyrics looks up lyrics for the given track from the Musixmatch API.
//
// When the API answers with the explicit hint=renew signal and a renewer is
// installed, it mints a replacement token, installs it, and retries the request
// EXACTLY ONCE (#554). The retry is deliberately bounded: a renewal that fails,
// is refused, or is followed by a second renewal signal returns the error rather
// than looping, because the mint endpoint is itself rate-limited and a retry loop
// would lock the deployment out of it entirely.
//
// A bare HTTP 401 never triggers renewal. errors.Is(err, ErrTokenRenewalRequired)
// matches only the body-level hint=renew case; the bare 401 path returns
// ErrUnauthorized, which observed behavior attributes to throttling rather than a
// dead credential.
//
// PRE-FLIGHT UNMATCHABLE GUARD (#479): a track with no title and no alternate
// identifier cannot match anything, on this or any other provider, so this
// checks BEFORE pacing or building a request at all -- unlike every other
// error path in this file, which is only reachable after the round trip. The
// alternative (letting the request go out and classifying its resulting
// matcher status_code) would still spend a paced request slot and provider
// budget on a query that is unanswerable by construction; the query text
// itself already proves that, with no need to ask upstream.
func (c *Client) FindLyrics(ctx context.Context, track models.Track) (models.Song, error) {
	// Trim BEFORE the guard, and forward the trimmed track, so one set of values
	// governs all three consumers: the guard's emptiness decision, the request
	// params findLyricsOnce builds, and checkMatchCorresponds' comparison
	// (fieldCorresponds already trims independently). Without this the guard
	// could admit a track on a valid alternate identifier and still send a
	// whitespace-only q_track upstream -- a query the guard's own semantics call
	// empty, inviting exactly the avoidable 4xx this change exists to prevent.
	// The reassignment covers the token-renewal retry paths below, which call
	// findLyricsOnce again with this same value.
	track.TrackName = strings.TrimSpace(track.TrackName)
	track.ISRC = strings.TrimSpace(track.ISRC)
	track.SpotifyID = strings.TrimSpace(track.SpotifyID)
	if !hasMatchableIdentity(track) {
		return models.Song{}, ErrUnmatchable
	}
	song, err := c.findLyricsOnce(ctx, track)
	if err == nil || !errors.Is(err, ErrTokenRenewalRequired) {
		return song, err
	}
	renewer := c.tokenRenewer()
	if renewer == nil {
		return song, err
	}

	// Single-flight the renewal. FindLyrics may be called concurrently, and the
	// mint endpoint is rate limited (three rapid mints from one egress were
	// measured to all return 401), so N goroutines seeing hint=renew together must
	// produce ONE mint, not N. Without this the feature triggers the exact lockout
	// it exists to avoid.
	staleToken := c.currentToken()
	c.renewMu.Lock()
	if c.currentToken() != staleToken {
		// Another goroutine renewed while this one waited. Use its token rather
		// than minting a second time.
		c.renewMu.Unlock()
		slog.Debug("musixmatch token was renewed concurrently; retrying with the existing replacement")
		return c.findLyricsOnce(ctx, track)
	}
	tok, rerr := renewer.Renew(ctx)
	if rerr != nil {
		c.renewMu.Unlock()
		slog.Warn("musixmatch signaled token renewal but minting a replacement failed",
			"error", rerr)
		return song, err
	}
	c.installRenewedToken(tok)
	c.renewMu.Unlock()
	slog.Info("musixmatch signaled token renewal; installed a freshly minted token and retrying once")
	return c.findLyricsOnce(ctx, track)
}

// forbiddenError is ErrForbidden carrying its own text: the generic non-200
// shape for an HTTP 403, so the stored reason keeps grouping as before, and a
// body-free one for an envelope 403.
type forbiddenError struct{ msg string }

func (e forbiddenError) Error() string { return e.msg }

func (forbiddenError) Is(target error) bool { return target == ErrForbidden }

// errorBodyPrefix reads a short, bounded, single-line prefix of a non-200
// response body for an error message. The text is logged and stored in
// work_queue.last_error, and an edge refusal answers with a whole HTML page.
func errorBodyPrefix(body io.Reader) string {
	const maxPrefix = 120
	b, _ := io.ReadAll(io.LimitReader(body, maxPrefix))
	// The byte limit can split a multi-byte rune, and a body may carry invalid
	// bytes; drop both so the stored text is valid UTF-8.
	return strings.Join(strings.Fields(strings.ToValidUTF8(string(b), "")), " ")
}

var (
	errStatusMissing = errors.New("missing")
	errStatusInvalid = errors.New("invalid")
)

// knownSubCalls are the only macro_calls keys an error may name, in the order
// it names them. Any other key is upstream-controlled text.
var knownSubCalls = [...]string{
	"matcher.track.get", "track.lyrics.get", "track.snippet.get",
	"track.subtitles.get", "track.richsync.get", "userblob.get",
}

// statusCode reads a status_code node as an integer. Unlike fastjson's GetInt
// it never turns an absent or non-integer value into 0.
func statusCode(v *fastjson.Value) (int, error) {
	if v == nil {
		return 0, errStatusMissing
	}
	n, err := v.Int()
	if err != nil {
		// The parse error quotes the raw value, so it is not wrapped.
		return 0, errStatusInvalid
	}
	return n, nil
}

// knownHint returns the envelope's hint when it is one of the two documented
// values, and "" otherwise: any other hint is upstream-controlled text.
func knownHint(v *fastjson.Value) string {
	switch h := string(v.GetStringBytes("message", "header", "hint")); h {
	case "renew", "captcha":
		return h
	default:
		return ""
	}
}

// envelopeError maps a non-200 outer envelope status the way the same HTTP
// status is mapped, with one exception: 404 does not establish that the matcher
// ran, so it is not a benign miss. hint comes from knownHint.
func envelopeError(code int, hint string) error {
	status := fmt.Sprintf("envelope status_code %d", code)
	if hint != "" {
		status += " (hint=" + hint + ")"
	}
	switch {
	case code == http.StatusUnauthorized && hint == "renew":
		return fmt.Errorf("%w: token renewal required", ErrTokenRenewalRequired)
	case code == http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, status)
	case code == http.StatusTooManyRequests:
		return fmt.Errorf("%w: %s", ErrRateLimited, status)
	case code == http.StatusForbidden:
		return forbiddenError{msg: "musixmatch API error: " + status}
	default:
		return fmt.Errorf("musixmatch: %s", status)
	}
}

// matcherStatusError describes a response with no usable matcher status. It is
// built only from fixed words: no response value, unknown key or unknown hint, so it is
// safe to store and groups across tracks.
func matcherStatusError(v *fastjson.Value, outerErr, matcherErr error) error {
	envelope := "200"
	if outerErr != nil {
		envelope = outerErr.Error()
	}
	if hint := knownHint(v); hint != "" {
		envelope += ", hint=" + hint
	}
	shape, calls := "missing", []string(nil)
	if mc := v.Get("message", "body", "macro_calls"); mc != nil {
		shape = "non-object"
		if obj, err := mc.Object(); err == nil {
			shape = "object"
			unknown := false
			obj.Visit(func(key []byte, _ *fastjson.Value) {
				unknown = unknown || !slices.Contains(knownSubCalls[:], string(key))
			})
			for _, name := range knownSubCalls {
				if obj.Get(name) != nil {
					calls = append(calls, name)
				}
			}
			if unknown {
				calls = append(calls, "unknown")
			}
		}
	}
	if len(calls) == 0 {
		calls = []string{"none"}
	}
	return fmt.Errorf("musixmatch: matcher status %s (envelope=%s, macro_calls=%s, calls=%s)",
		matcherErr, envelope, shape, strings.Join(calls, ","))
}

// findLyricsOnce performs a single lookup with the currently installed token.
func (c *Client) findLyricsOnce(ctx context.Context, track models.Track) (models.Song, error) {
	if err := c.pace(ctx); err != nil {
		return models.Song{}, err
	}
	song := models.Song{}
	baseURL, err := url.Parse(currentClientIdentity.apiURL())
	if err != nil {
		return song, fmt.Errorf("failed to parse API URL: %w", err)
	}
	params := url.Values{
		"format": {"json"},
		// This namespace alone does NOT make macro.subtitles.get return
		// word-level (richsync) timing. Probed live 2026-07-22 over 12
		// mainstream tracks: every response carried exactly five macro calls --
		// matcher.track.get, track.lyrics.get, track.snippet.get,
		// track.subtitles.get, userblob.get -- and never a richsync one.
		//
		// That probe was right that richsync does not arrive UNASKED, and wrong
		// in the conclusion drawn from it, that reaching it needed a separate
		// two-step track.richsync.get call keyed by commontrack_id. Re-probed
		// live 2026-09-17 on the CURRENT identity, ON ONE TRACK: the standalone
		// endpoint returned inner status 404, while the two parameters BELOW
		// made this same request return a SIXTH macro call, track.richsync.get,
		// inner status 200, body at message.body.richsync.richsync_body (50
		// entries / 626 chunks, keys {l,te,ts,x} and {c,o}; units read as
		// SECONDS from max ts 203.510 against a 228s catalog track_length).
		//
		// N=1 ON EVERY FIGURE ABOVE, and stated that way on purpose. One track
		// establishes that this shape CAN be served; it does not establish that
		// the standalone endpoint is dead in general, nor the unit as a property
		// of the endpoint rather than of that response. The parser applies its
		// own tripwire to the unit rather than trusting this reading.
		//
		// Why the first probe misled is worth keeping: a single-request probe
		// that does not ASK for the optional sub-call cannot distinguish "this
		// endpoint cannot serve richsync" from "this endpoint was not asked",
		// and the two look identical in the response.
		//
		// Asked UNCONDITIONALLY: the sub-call rides the request canticle
		// already makes, so it costs no extra paced request and there is no
		// user-facing decision to gate it on.
		//
		// NOT a no-op for a deployment that leaves output.word_sync off, and it
		// would be wrong to say otherwise: that key gates only what the WRITER
		// emits (lyrics/writer.go). Ranking is ungated -- suitability.go
		// promotes a result carrying word timings to QualityWordSynced -- so
		// merely populating them changes which lane can win a race, for every
		// deployment, the moment this ships.
		"namespace":             {"lyrics_richsynched"},
		"optional_calls":        {"track.richsync"},
		"richsync_compact_type": {"words"},
		// subtitle_format=mxm requests the JSON cue-array encoding. During the
		// 2026-09 desktop-identity retirement (#914, #934) the fixed decoy body
		// the retired identity returned did not parse as an "mxm" cue array, so
		// nothing was written from it. That protection was INCIDENTAL to this
		// choice, not designed: a sibling client (beetdrop) requesting
		// subtitle_format=lrc received a decoy that DID parse as LRC text.
		// Switching this to "lrc" would remove that parse-failure barrier; if it
		// is ever changed, checkMatchCorresponds below must be re-verified as a
		// safeguard in its own right rather than assumed redundant with a parse
		// failure that would no longer occur.
		"subtitle_format":   {"mxm"},
		"app_id":            {currentClientIdentity.appID},
		"usertoken":         {c.currentToken()},
		"q_album":           {track.AlbumName},
		"q_artist":          {track.ArtistName},
		"q_artists":         {track.ArtistName},
		"q_track":           {track.TrackName},
		"track_spotify_id":  {track.SpotifyID},
		"q_duration":        {""},
		"f_subtitle_length": {""},
	}
	// Recording-level disambiguators, sent only when present so the normal scan
	// path (which leaves these empty) keeps its existing request shape. q_duration
	// and track_spotify_id reuse their existing slots; track_isrc is added only
	// when supplied since it is not otherwise part of the request.
	if track.TrackLength > 0 {
		params.Set("q_duration", strconv.Itoa(track.TrackLength))
	}
	if track.ISRC != "" {
		params.Set("track_isrc", track.ISRC)
	}
	baseURL.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, "GET", baseURL.String(), nil)
	if err != nil {
		return song, transportError(err)
	}

	req.Header = http.Header{
		"authority": {currentClientIdentity.host},
		// x-mxm-token-guid= is kept as an empty cookie value rather than
		// removed: it matches the shape reference clients (e.g.
		// better-lyrics) send, and #934 found no evidence tying it to the
		// desktop identity specifically -- changing it was outside what was
		// measured live, so it is left as-is pending contrary evidence.
		"cookie": {"x-mxm-token-guid="},
	}

	res, err := c.httpClient.Do(req)
	if err != nil {
		// A transport failure surfaces as a *url.Error whose message embeds the
		// full request URL -- the usertoken and the per-track query params.
		// transportError strips the URL down to the underlying cause so the
		// stored reason is clean, groupable, and free of secrets/metadata.
		return song, transportError(err)
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		switch res.StatusCode {
		case http.StatusUnauthorized:
			return song, fmt.Errorf("%w: HTTP 401 (token rejected or, per observed behavior, egress IP throttled)", ErrUnauthorized)
		case http.StatusTooManyRequests:
			return song, fmt.Errorf("%w: increase the cooldown time and try again in a few minutes", ErrRateLimited)
		case http.StatusNotFound:
			return song, ErrNotFound
		case http.StatusForbidden:
			return song, forbiddenError{msg: fmt.Sprintf("musixmatch API error: status 403, body: %s", errorBodyPrefix(res.Body))}
		default:
			return song, fmt.Errorf("musixmatch API error: status %d, body: %s", res.StatusCode, errorBodyPrefix(res.Body))
		}
	}

	// 8 MiB, raised from 2 MiB when the richsync sub-call was bundled into this
	// request. The cap is a guard against a runaway response, not a budget, and
	// it is checked BEFORE anything is parsed -- so at 2 MiB an oversized body
	// would fail the WHOLE lookup, losing a perfectly good line-synced result to
	// an OPTIONAL upgrade. That inverts this slice's own rule that no richsync
	// condition may cost the caller its lyrics.
	//
	// Sized from the measured shape rather than picked: the probe's 50-entry /
	// 626-chunk body was ~16 KiB, so 2 MiB already held roughly 100x it and 8 MiB
	// holds ~400x. Raising it does not weaken the guard meaningfully -- a
	// response anywhere near either bound is pathological -- while removing the
	// realistic path to a lost result.
	const maxResponseSize = 8 << 20 // 8 MiB
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponseSize+1))
	if err != nil {
		return song, err
	}
	if len(body) > maxResponseSize {
		return song, fmt.Errorf("musixmatch API response too large (%d bytes)", len(body))
	}

	var p fastjson.Parser
	v, err := p.Parse(string(body))
	if err != nil {
		// The parse error quotes the response body, so it is not wrapped.
		return song, errors.New("musixmatch: response is not valid JSON")
	}

	// The outer envelope status is decided before any sub-call is read: a
	// failed envelope says nothing trustworthy about macro_calls (#1811). A
	// missing or non-integer one is left to the matcher below.
	outer, outerErr := statusCode(v.Get("message", "header", "status_code"))
	if outerErr == nil && outer != http.StatusOK {
		return song, envelopeError(outer, knownHint(v))
	}

	mtg := v.Get("message", "body", "macro_calls", "matcher.track.get", "message")
	tlg := v.Get("message", "body", "macro_calls", "track.lyrics.get", "message")
	tsg := v.Get("message", "body", "macro_calls", "track.subtitles.get", "message")
	// The OPTIONAL sixth sub-call.
	//
	// A nil here is NOT the ordinary no-word-data case, which is what makes it
	// worth reporting. Measured 2026-09-17 across three tracks on the current
	// identity: the sub-call is PRESENT in macro_calls whether or not the track
	// has word timings -- inner 200 when has_richsync=1, inner 404 when
	// has_richsync=0. The upstream answers the question either way.
	//
	// So an ABSENT key means the question was never asked as intended: a
	// misspelled optional_calls / richsync_compact_type parameter, or a response
	// shape that stopped carrying the sub-call. Those are otherwise INVISIBLE --
	// every lookup keeps succeeding, word timings silently never appear, and the
	// synthetic fixtures pass because they encode the same spelling the code
	// does. richSyncAbsent reports it (below, once the matcher is known to have
	// succeeded, so a miss is not mistaken for a spelling fault).
	//
	// Deliberately NOT a consecutive-count threshold: the 404-vs-absent
	// distinction is exact, so the FIRST absence is diagnostic. A count would
	// reproduce the false-positive shape petitlyrics measured in #767, where
	// genuine sparse coverage reads as a credential fault.
	trg := v.Get("message", "body", "macro_calls", "track.richsync.get", "message")

	code, codeErr := statusCode(mtg.Get("header", "status_code"))
	if codeErr != nil {
		return song, matcherStatusError(v, outerErr, codeErr)
	}
	switch code {
	case 200:
		trackNode := mtg.Get("body", "track")
		if trackNode == nil {
			// status_code 200 with no track body is an unexpected upstream shape,
			// not a benign miss -- intentionally returned as a genuine/transient
			// error (IsBenignMiss is false) so it retries rather than deferring.
			return song, errors.New("musixmatch: matcher status_code 200 but response missing track data")
		}
		if err := json.Unmarshal(trackNode.MarshalTo(nil), &song.Track); err != nil {
			return song, err
		}
		if err := checkMatchCorresponds(track, song.Track); err != nil {
			return song, err
		}
	case 401:
		return song, fmt.Errorf("%w: HTTP 401 (token rejected or, per observed behavior, egress IP throttled)", ErrUnauthorized)
	case 404:
		return song, ErrNotFound
	default:
		// A matcher inner status_code in the 4xx client-error range is stable:
		// it recurs identically on a near-term retry, exactly like the
		// already-handled 404 above, so route it through the same
		// benign-miss/bounded-retry path instead of the genuine/transient
		// default below (#479). EXCEPT 429: a rate limit is precisely the
		// transient condition geometric backoff exists for, and folding it in
		// here would make the client hammer a throttling provider instead of
		// backing off from it, so it is explicitly carved out and falls
		// through to the transient default.
		if code >= 400 && code < 500 && code != http.StatusTooManyRequests {
			return song, fmt.Errorf("%w: inner status_code %d", ErrMatcherClientError, code)
		}
		// An unexpected matcher status_code outside the stable 4xx range (5xx
		// server errors, or anything else) is a genuine/transient upstream
		// condition, not a benign miss -- intentionally returned non-sentinel
		// (IsBenignMiss is false) so it is retried, and it carries the observed
		// code for diagnosis.
		return song, fmt.Errorf("musixmatch: unexpected matcher status_code %d", code)
	}

	if song.Track.HasSubtitles == 1 {
		subBody := tsg.GetStringBytes("body", "subtitle_list", "0", "subtitle", "subtitle_body")
		if len(subBody) == 0 {
			return song, fmt.Errorf("%w: subtitle_body empty despite HasSubtitles=1", ErrTruncatedResponse)
		}
		lines, err := parseSubtitleBody(subBody)
		if err != nil {
			return song, err
		}
		song.Subtitles.Lines = lines
		// Word timings are strictly an UPGRADE on top of the line-synced result
		// that is already in hand, so every richsync failure mode degrades to
		// "no word timings" and none of them may fail this lookup. Placed here,
		// inside the HasSubtitles branch and after the cues are populated,
		// because the parser correlates entries to cues BY TIMESTAMP: the cues
		// must exist first, and the structural nesting gives the line-sync gate
		// for free rather than as a separate condition that can drift.
		//
		// The absence check sits HERE, not at the read, for a reason: only a
		// line-synced result establishes that the request was answered normally,
		// so an absent sub-call at this point cannot be confused with a miss, a
		// restriction, or an instrumental.
		if trg == nil {
			slog.Warn("musixmatch: the response carried no track.richsync.get sub-call on a line-synced track; " +
				"the richsync request parameters or the response shape may have changed")
		}
		song.WordTimings, song.WordAnswer = richSyncTimings(trg, lines)
	} else {
		slog.Debug("no synced lyrics found")
		// No cues to bind timings to, but an inner 404 is still the provider's
		// "no word data" answer (#982); anything else stays unknown.
		if richSyncNotFound(trg) {
			song.WordAnswer = models.WordAnswerAbsent
		}
		if song.Track.HasLyrics == 1 {
			if tlg.GetInt("body", "lyrics", "restricted") == 1 {
				return song, fmt.Errorf("%w: restricted", ErrNoLyrics)
			}
			lyricsNode := tlg.Get("body", "lyrics")
			if lyricsNode == nil {
				return song, fmt.Errorf("%w: response missing lyrics data", ErrNoLyrics)
			}
			if err := json.Unmarshal(lyricsNode.MarshalTo(nil), &song.Lyrics); err != nil {
				return song, err
			}
		} else if song.Track.Instrumental == 1 {
			slog.Debug("song is instrumental")
		} else {
			return song, fmt.Errorf("%w: no synced or unsynced lyrics", ErrNoLyrics)
		}
	}
	return song, nil
}

// richSyncTimings extracts the optional track.richsync.get sub-call's word
// timings, or nil when there are none to be had.
//
// It CANNOT fail. Every negative outcome -- the sub-call absent, a non-200
// inner status, an absent or empty richsync_body, or a parse rejection
// (including ErrUnparsableRichSyncBody) -- returns nil, because the caller
// already holds a good line-synced song and losing that to an optional upgrade
// would be a strictly worse result than shipping it without word markers. The
// sentinel deliberately does not escape: internal/orchestrator's sentinel
// enumeration carries an exemption asserting it never reaches a lane, and that
// exemption is only true because of this function.
//
// A parse failure is the one case worth SEEING -- it means the payload shape
// changed under us -- so it logs at Warn. Byte count only: a richsync body IS
// the lyric, so no text, title or artist may appear in a log line.
//
// The second result is the lane's WORD ANSWER (#982). Only an inner 404 is
// WordAnswerAbsent: measured, it is the provider saying has_richsync=0. An
// absent sub-call, a 401, any other status, an empty or unparsable body, or a
// body whose words bind to no cue is WordAnswerUnknown -- none of those is the
// provider saying "no words", and a false absent is a terminal verdict.
func richSyncTimings(trg *fastjson.Value, cues []models.Lines) ([]models.WordTiming, models.WordAnswer) {
	if richSyncNotFound(trg) {
		return nil, models.WordAnswerAbsent
	}
	timings := richSyncWordTimings(trg, cues)
	if len(timings) > 0 {
		return timings, models.WordAnswerServed
	}
	return nil, models.WordAnswerUnknown
}

// richSyncNotFound reports the sub-call's inner 404: has_richsync=0.
func richSyncNotFound(trg *fastjson.Value) bool {
	return trg != nil && trg.GetInt("header", "status_code") == 404
}

// richSyncWordTimings is richSyncTimings' extraction: the word timings, or nil.
func richSyncWordTimings(trg *fastjson.Value, cues []models.Lines) []models.WordTiming {
	// Every non-200 is swallowed, INCLUDING a 401, and that is deliberate rather
	// than an oversight about throttle signaling. A 401 on the SUB-CALL carries
	// nothing the caller does not already have: the outer response's own status
	// is checked before this runs, so a genuine throttle has already been seen
	// there. The pacer ratchets from a RETURNED ERROR, and the orchestrator gates
	// a 401 on the lane having succeeded before -- but this very lookup IS a
	// success, so surfacing it would record a success and a throttle from one
	// response. Nothing is discarded by ignoring it here.
	if trg == nil || trg.GetInt("header", "status_code") != 200 {
		return nil
	}
	// The PARENT is checked first, and for the same reason the body's type is
	// checked below: `Get` walks a key path and returns nil the moment a level is
	// not an object, so a `richsync` that arrived as an array, string, number or
	// bool makes the child lookup nil and reads as ordinary absence. Verified
	// against fastjson v1.6.10 -- all four parent shapes return a nil child.
	// Checking only the leaf fixes the alarm one level too shallow.
	//
	// Missing and explicitly-null parents stay QUIET: both are the provider
	// saying there is no richsync for this track, which is the common case.
	parent := trg.Get("body", "richsync")
	if parent != nil && parent.Type() != fastjson.TypeNull && parent.Type() != fastjson.TypeObject {
		slog.Warn("musixmatch: the richsync container is not an object; the response shape changed",
			"type", parent.Type().String())
		return nil
	}
	bodyNode := trg.Get("body", "richsync", "richsync_body")
	// This arm keeps an ORDINARY empty body out of the Warn below, which is
	// reserved for a shape that actually changed; without it every empty body
	// reads as an incident.
	//
	// It must test the node's TYPE, not just the length of a string read. A
	// fastjson string accessor returns nil for any NON-STRING node, so a length
	// check alone treats a number, object, array or null at this key exactly like
	// an absent body -- silent, unlogged, forever. That is the single most
	// plausible way this field evolves (dropping the double encoding and serving
	// a plain array), i.e. precisely the change the Warn exists to name, so a
	// type-blind guard would make the alarm deaf to its own alarm condition.
	//
	// Three things all mean ABSENCE and must stay quiet: the key missing, an
	// explicit JSON null, and an empty string. A null is the provider saying
	// "no value here", which is the same statement as omitting the key -- only a
	// DIFFERENT TYPE is a shape change.
	if bodyNode == nil || bodyNode.Type() == fastjson.TypeNull {
		return nil
	}
	if bodyNode.Type() == fastjson.TypeString && len(bodyNode.GetStringBytes()) == 0 {
		return nil
	}
	// MarshalTo, not GetStringBytes: the field is a JSON-ENCODED STRING whose
	// contents are themselves JSON, and parseRichSyncBody owns both decode
	// steps. Handing it the already-unquoted contents would break its contract.
	raw := bodyNode.MarshalTo(nil)
	timings, err := parseRichSyncBody(raw, cues)
	if err != nil {
		slog.Warn("musixmatch: could not decode the optional richsync body; keeping the line-synced result without word timings",
			"bytes", len(raw))
		return nil
	}
	return timings
}

// parseSubtitleBody decodes a non-empty subtitle_body into cues, accepting BOTH
// encodings the provider has served.
//
// Musixmatch changed this field from a JSON cue array to LRC text on
// 2026-09-04 (#838) without changing anything else: HTTP 200, inner
// status_codes 200, a complete body. The subtitle_format request parameter no
// longer selects the encoding -- mxm, lrc, json and a deliberately nonsensical
// value all returned byte-identical responses -- so there is no way to ask for
// one, and the client must recognize what it is given.
//
// JSON is attempted first so the previous encoding keeps its exact behavior if
// they revert. The two shapes cannot be confused: a JSON cue array opens "[{",
// while an LRC line opens with a "[mm:ss.xx]" timestamp or a "[key:value]" tag,
// neither of which is valid JSON. That near-collision is precisely why the
// outage was hard to read -- both open with "[", so encoding/json consumed
// three bytes of a timestamp before failing with "invalid character '0' after
// array element", which reads like corruption rather than a format change.
func parseSubtitleBody(subBody []byte) ([]models.Lines, error) {
	var lines []models.Lines
	// len(lines) > 0, not just err == nil: json.Unmarshal ACCEPTS the literal
	// "null" without error and leaves the slice nil, so the JSON branch returned
	// (nil, nil) and the caller saw a SUCCESSFUL fetch carrying HasSubtitles=1
	// and zero cues -- a silent settle rather than a retryable failure.
	//
	// The check is len() rather than the nil test the finding proposed, because
	// "[]" has the same consequence by a different route: it unmarshals to an
	// EMPTY NON-NIL slice, which a nil test admits. Both are bodies with no
	// usable content, so both belong on the error path.
	//
	// The contract this establishes: a nil error from this function means cues
	// are present. Nothing downstream should have to re-check.
	if err := json.Unmarshal(subBody, &lines); err == nil && len(lines) > 0 {
		return lines, nil
	}

	if doc := lrcnormalize.ParseBody(string(subBody)); len(doc.Cues) > 0 {
		return doc.Cues, nil
	}

	// Neither encoding matched. Return the named sentinel rather than a bare
	// parse error: an unwrapped error carries no sentinel, so ClassifyOutcome
	// defaults it to OutcomeTransport and every attempt burns retry budget.
	// The body is NEVER included -- it is the lyric content itself.
	return nil, fmt.Errorf("%w (%d bytes)", ErrUnparsableSubtitleBody, len(subBody))
}

// matchMinConfidence is the Jaro-Winkler floor below which a returned field is
// considered unrelated to the requested one. Calibrated against measured scores
// rather than chosen by feel (all via normalize.MatchConfidence):
//
//	Beatles            -> The Beatles                       0.7597  legitimate
//	Artist One         -> Artist One feat. Artist Two        0.8741  legitimate
//	Bohemian Rhapsody  -> Bohemian Rhapsody - 2011 Remaster  0.9030  legitimate
//	Some Song          -> Some Song (Live)                   0.9125  legitimate
//	(unrelated artist pair)                                  0.6338  mismatch
//	(unrelated title pair)                                   0.5349  mismatch
//
// The narrowest gap between a legitimate score and a mismatch score is only
// ~0.13, which is why NO single-field threshold is safe on its own -- see
// checkMatchCorresponds for the rule that actually separates them.
const matchMinConfidence = 0.75

// checkMatchCorresponds rejects a matcher response that corresponds to neither
// the requested artist nor the requested title.
//
// It exists because on 2026-09-04 the endpoint returned ONE fixed track for
// every query, including a deliberately nonsensical artist/title (#838).
// Parsing that response correctly and handing it to the writer would stamp a
// single unrelated song's lyrics across the entire library, so this guard is
// what makes the LRC parse fix safe to ship at all: the parse failure had been
// failing CLOSED and incidentally protecting the library.
//
// EVERY COMPARABLE FIELD MUST CORRESPOND. The two failure directions are not
// symmetric in KIND, and the asymmetry runs the opposite way to intuition:
//
//   - A false REJECT costs a miss. Nothing is written, the row stays deferred
//     and retries later. Recoverable.
//   - A false ACCEPT writes the wrong lyrics to disk, and per the writer's
//     format-transition rule a later re-fetch can DELETE a better sidecar than
//     it replaces. Not recoverable.
//
// An earlier version of this guard rejected only when BOTH fields fell below the
// floor, on the theory that legitimate variance "always keeps one field close".
// Measured against normalize.MatchConfidence, that theory is FALSE in the
// direction that matters, and the both-fields rule let two realistic wrong-track
// classes straight through:
//
//   - a COVER keeps the title at 1.0 and drops the artist to ~0.50
//   - a WRONGLY-SERVED track on a compilation keeps the artist at 1.0 and
//     drops the title to ~0.61
//
// Both are another song's words. What legitimate variance actually does is keep
// BOTH fields high -- the weakest measured legitimate field is 0.8051 (a leading
// article), against 0.6095 for the closest genuine mismatch. So requiring every
// comparable field to clear the floor separates the two classes with a WIDER
// margin than the permissive rule ever had, and costs nothing in false rejects.
//
// Fails OPEN only when a field is not comparable: the probe path and some
// callers leave artist or title blank, and a blank field is not evidence of a
// mismatch. A blank field is skipped, never treated as a pass -- so when only
// one field is comparable, that field alone still has to clear the floor.
func checkMatchCorresponds(requested, got models.Track) error {
	artistOK, artistComparable := fieldCorresponds(requested.ArtistName, got.ArtistName)
	titleOK, titleComparable := fieldCorresponds(requested.TrackName, got.TrackName)

	if !artistComparable && !titleComparable {
		return nil
	}
	if (!artistComparable || artistOK) && (!titleComparable || titleOK) {
		return nil
	}
	// The error carries NO field values. It reaches logs and the
	// failure-analysis report, and the library's track metadata is private.
	return fmt.Errorf("%w", ErrMatchMismatch)
}

// fieldCorresponds reports whether a returned field resembles the requested one,
// and whether the pair was comparable at all (both non-empty).
func fieldCorresponds(requested, got string) (ok, comparable bool) {
	if strings.TrimSpace(requested) == "" || strings.TrimSpace(got) == "" {
		return false, false
	}
	return normalize.MatchConfidence(requested, got) >= matchMinConfidence, true
}

// hasMatchableIdentity reports whether track carries at least one field the
// matcher could resolve a match from without a title (#479): the title text
// itself, or an alternate recording-level identifier (ISRC, Spotify id) the
// request already sends when present (see findLyricsOnce's params). A track
// with none of these can never match, on this request or a retry -- the query
// text does not change on a retry, and neither does the answer.
//
// ArtistName is deliberately NOT checked here. checkMatchCorresponds already
// treats a blank artist as legitimately incomparable rather than disqualifying
// (some callers -- probes, certain scan paths -- leave it blank by design), and
// the #479 prod diagnostic that motivated this guard found a PRESENT artist
// paired with an empty title; title (or an alternate id) is the field that is
// actually load-bearing for a match.
//
// TrimSpace, not a bare "" comparison: a real tagger can write a title field
// containing only whitespace (a stray space, a placeholder from a ripping
// tool), and that is exactly as unmatchable as a truly empty string -- the
// matcher would search on nothing either way.
func hasMatchableIdentity(track models.Track) bool {
	return strings.TrimSpace(track.TrackName) != "" ||
		strings.TrimSpace(track.ISRC) != "" ||
		strings.TrimSpace(track.SpotifyID) != ""
}
