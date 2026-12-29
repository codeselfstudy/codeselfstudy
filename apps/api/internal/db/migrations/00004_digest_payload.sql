-- +goose Up
-- The exact Slack message a digest sent, kept so its wording can be reviewed.
-- NULL for digests posted before this column existed, and for cycles that
-- consumed their deals without sending anything.
ALTER TABLE digests ADD COLUMN payload TEXT;

-- +goose Down
ALTER TABLE digests DROP COLUMN payload;
