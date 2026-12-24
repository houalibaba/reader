CREATE TABLE IF NOT EXISTS reading_session_reading_confirmations (
    session_id TEXT PRIMARY KEY REFERENCES reading_sessions(id) ON DELETE CASCADE,
    is_actual_reading INTEGER NOT NULL CHECK (is_actual_reading IN (0, 1)),
    confirmed_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS sentence_view_image_times (
    sentence_view_id TEXT PRIMARY KEY REFERENCES sentence_views(id) ON DELETE CASCADE,
    image_fullscreen_ms INTEGER NOT NULL DEFAULT 0 CHECK (image_fullscreen_ms >= 0)
);
