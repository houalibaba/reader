CREATE TABLE IF NOT EXISTS story_animation_downloads (
    story_id TEXT PRIMARY KEY REFERENCES stories(id) ON DELETE CASCADE,
    source_url TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('queued', 'running', 'succeeded', 'failed')),
    attempt_count INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_story_animation_downloads_queue
    ON story_animation_downloads(status, next_attempt_at, created_at);
