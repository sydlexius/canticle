-- +goose Up
-- +goose StatementBegin
-- Error-retry priority tier (#1810). Fail now places a failed row in a tier of
-- its own; this moves the rows that were already failed to where that rule puts
-- them. Keep the CASE in step with queue.failOnce: -25 is PriorityRetry, -50 is
-- PriorityUpgrade, 3 is RetryTierLimit. Rows at 10 (PriorityWebhook) or above are
-- left alone: a webhook may have asked for the row again since it failed, and its
-- next failure puts it in the retry tier.
UPDATE work_queue
SET priority = CASE
        WHEN COALESCE(word_timing_state, '') = 'queued' THEN priority
        WHEN upgrade_queued = 1 THEN -50
        WHEN attempts <= 3 THEN -25
        ELSE -50
    END
WHERE status = 'failed' AND priority < 10;
-- +goose StatementEnd
-- +goose StatementBegin
-- Set when a webhook asks for a row that is being processed, cleared by the next
-- claim: if the fetch in hand fails, the webhook's priority outlives it.
ALTER TABLE work_queue ADD COLUMN webhook_mid_claim INTEGER NOT NULL DEFAULT 0;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- The previous priorities are not recorded, and an older build orders these
-- values like any other priority, so only the column goes.
ALTER TABLE work_queue DROP COLUMN webhook_mid_claim;
-- +goose StatementEnd
