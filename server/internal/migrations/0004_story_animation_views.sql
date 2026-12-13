CREATE TABLE IF NOT EXISTS story_animation_views (
    id TEXT PRIMARY KEY,
    child_id TEXT NOT NULL REFERENCES children(id) ON DELETE CASCADE,
    story_id TEXT NOT NULL REFERENCES stories(id) ON DELETE CASCADE,
    media_type TEXT NOT NULL CHECK (media_type IN ('video', 'youtube', 'image')),
    started_at TEXT NOT NULL,
    ended_at TEXT NOT NULL,
    watched_seconds INTEGER NOT NULL DEFAULT 0 CHECK (watched_seconds >= 0),
    completed INTEGER NOT NULL DEFAULT 0 CHECK (completed IN (0, 1))
);

CREATE INDEX IF NOT EXISTS idx_story_animation_views_child_started
    ON story_animation_views(child_id, started_at DESC);
