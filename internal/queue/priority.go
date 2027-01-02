package queue

const (
	// PriorityMiss is the priority applied to deferred benign-miss rows.
	// Negative values sink below all fresh work in the ORDER BY priority DESC
	// sort so re-attempts from an escalating miss cadence are always processed
	// after new or normal-priority items.
	PriorityMiss = -100
	// PriorityUpgrade is the priority of upgrade-sweep trips (#1151). It sits
	// between fresh work and deferred retries: a trip runs behind every new
	// webhook, watcher and scan discovery, but ahead of the deferred-miss
	// backlog instead of being shuffled in with it. A row that keeps failing
	// past RetryTierLimit lands here too.
	PriorityUpgrade = -50
	// PriorityRetry is the priority of a failed row's first RetryTierLimit
	// retries (#1810): behind all fresh work, ahead of upgrade trips and
	// deferred misses, so a transient error is retried soon after its backoff.
	PriorityRetry = -25
	// RetryTierLimit is how many failed attempts keep a row at PriorityRetry.
	// The bound stops chronic failures forming a tier that runs back to back,
	// which would feed the worker's global consecutive-failure backoff and pause
	// fresh work. It is read against attempts, which counts every failure since
	// the row was last reset (a deferral or a completion does not reset it).
	RetryTierLimit = 3
	// PriorityScan is the baseline priority used for library scan-enqueued work.
	PriorityScan = 0
	// PriorityWebhook is used for webhook-enqueued work that should jump ahead of scan backlog.
	PriorityWebhook = 10
)

// ClearFailureTier is the SET-clause fragment for a statement that resurrects a
// retired row as never-fetched work: a retry or upgrade tier left over from its
// failures would park it behind fresh work, so it returns to PriorityScan. A
// deferred miss's PriorityMiss is kept.
const ClearFailureTier = `priority = CASE WHEN priority IN (-25, -50) THEN 0 ELSE priority END`
