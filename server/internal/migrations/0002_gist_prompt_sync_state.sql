CREATE TABLE IF NOT EXISTS gist_prompt_sync_state (
    state_key TEXT PRIMARY KEY,
    input_hash TEXT NOT NULL,
    input_state_json TEXT NOT NULL,
    body_hash TEXT NOT NULL,
    prompt_body TEXT NOT NULL,
    version INTEGER NOT NULL,
    synced_at TEXT NOT NULL,
    updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
