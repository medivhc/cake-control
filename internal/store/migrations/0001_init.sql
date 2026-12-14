-- 0001_init.sql: W-01 设计 §5.2 的初始 schema。
-- 规则：只前向迁移；列名/类型不得删除或改语义，新增列必须走新迁移。
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;

CREATE TABLE IF NOT EXISTS schema_migrations (
    version     INTEGER PRIMARY KEY,
    name        TEXT    NOT NULL,
    checksum    TEXT    NOT NULL,
    applied_at_ms INTEGER NOT NULL
);

CREATE TABLE settings (
    key           TEXT PRIMARY KEY,
    value_json    TEXT NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE policies (
    id              TEXT PRIMARY KEY,
    name            TEXT NOT NULL,
    description     TEXT NOT NULL DEFAULT '',
    priority        INTEGER NOT NULL DEFAULT 0,
    enabled         INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    latest_revision INTEGER NOT NULL DEFAULT 0,
    created_at_ms   INTEGER NOT NULL,
    updated_at_ms   INTEGER NOT NULL,
    deleted_at_ms   INTEGER
);
CREATE UNIQUE INDEX policies_name_uq
    ON policies(name) WHERE deleted_at_ms IS NULL;

CREATE TABLE policy_versions (
    policy_id      TEXT    NOT NULL REFERENCES policies(id) ON DELETE CASCADE,
    revision       INTEGER NOT NULL,
    schema_version INTEGER NOT NULL,
    document_json  TEXT    NOT NULL,
    document_hash  TEXT    NOT NULL,
    created_at_ms  INTEGER NOT NULL,
    created_by     TEXT    NOT NULL DEFAULT '',
    PRIMARY KEY (policy_id, revision)
);

CREATE TABLE rules (
    policy_id   TEXT    NOT NULL,
    revision    INTEGER NOT NULL,
    seq         INTEGER NOT NULL,
    rule_id     TEXT    NOT NULL,
    priority    INTEGER NOT NULL,
    enabled     INTEGER NOT NULL CHECK (enabled IN (0,1)),
    match_kind  TEXT    NOT NULL,
    match_json  TEXT    NOT NULL,
    action_json TEXT    NOT NULL,
    PRIMARY KEY (policy_id, revision, rule_id),
    FOREIGN KEY (policy_id, revision)
        REFERENCES policy_versions(policy_id, revision) ON DELETE CASCADE
);
CREATE INDEX rules_order_idx
    ON rules(policy_id, revision, priority DESC, seq);

CREATE TABLE active_state (
    singleton          INTEGER PRIMARY KEY CHECK (singleton = 1),
    generation         INTEGER NOT NULL,
    policy_id          TEXT    REFERENCES policies(id),
    revision           INTEGER,
    desired_hash       TEXT    NOT NULL,
    applied_hash       TEXT    NOT NULL DEFAULT '',
    applied_generation INTEGER NOT NULL DEFAULT 0,
    status             TEXT    NOT NULL,
    last_error         TEXT    NOT NULL DEFAULT '',
    updated_at_ms      INTEGER NOT NULL
);
INSERT INTO active_state
    (singleton, generation, desired_hash, applied_hash, applied_generation,
     status, updated_at_ms)
VALUES (1, 0, '', '', 0, 'pending', 0);

CREATE TABLE links (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    role          TEXT NOT NULL,
    direction     TEXT NOT NULL,
    platform      TEXT NOT NULL,
    iface         TEXT NOT NULL DEFAULT '',
    mtu           INTEGER NOT NULL DEFAULT 1500,
    overhead      INTEGER NOT NULL DEFAULT 0,
    mpu           INTEGER NOT NULL DEFAULT 0,
    enabled       INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    created_at_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE domain_sets (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE domain_entries (
    set_id        TEXT NOT NULL REFERENCES domain_sets(id) ON DELETE CASCADE,
    pattern       TEXT NOT NULL,
    source        TEXT NOT NULL,
    expires_at_ms INTEGER NOT NULL DEFAULT 0,
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (set_id, pattern)
);
CREATE INDEX domain_entries_expiry_idx
    ON domain_entries(expires_at_ms) WHERE expires_at_ms > 0;

CREATE TABLE ip_entries (
    set_id        TEXT NOT NULL REFERENCES domain_sets(id) ON DELETE CASCADE,
    prefix        TEXT NOT NULL,
    family        INTEGER NOT NULL CHECK (family IN (4,6)),
    source        TEXT NOT NULL,
    expires_at_ms INTEGER NOT NULL DEFAULT 0,
    updated_at_ms INTEGER NOT NULL,
    PRIMARY KEY (set_id, prefix)
);
CREATE INDEX ip_entries_expiry_idx
    ON ip_entries(expires_at_ms) WHERE expires_at_ms > 0;

CREATE TABLE autorate_state (
    link_id       TEXT PRIMARY KEY REFERENCES links(id) ON DELETE CASCADE,
    tin           INTEGER NOT NULL DEFAULT 0,
    mode          TEXT NOT NULL,
    state         TEXT NOT NULL,
    rate_bps      INTEGER NOT NULL,
    min_bps       INTEGER NOT NULL,
    max_bps       INTEGER NOT NULL,
    peak_bps      INTEGER NOT NULL DEFAULT 0,
    base_delay_ns INTEGER NOT NULL DEFAULT 0,
    peak_delay_ns INTEGER NOT NULL DEFAULT 0,
    target_ns     INTEGER NOT NULL DEFAULT 0,
    interval_ns   INTEGER NOT NULL DEFAULT 0,
    last_change_ms INTEGER NOT NULL,
    updated_at_ms INTEGER NOT NULL
);

CREATE TABLE autorate_samples (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    link_id       TEXT NOT NULL,
    ts_ms         INTEGER NOT NULL,
    rate_bps      INTEGER NOT NULL,
    peak_bps      INTEGER NOT NULL,
    base_delay_ns INTEGER NOT NULL,
    peak_delay_ns INTEGER NOT NULL,
    drops         INTEGER NOT NULL,
    ecn_marks     INTEGER NOT NULL,
    backlog_bytes INTEGER NOT NULL,
    state         TEXT NOT NULL
);
CREATE INDEX autorate_samples_link_ts_idx
    ON autorate_samples(link_id, ts_ms);

CREATE TABLE telemetry_rollup (
    bucket_ms     INTEGER NOT NULL,
    link_id       TEXT NOT NULL,
    tin           INTEGER NOT NULL,
    bytes         INTEGER NOT NULL,
    packets       INTEGER NOT NULL,
    drops         INTEGER NOT NULL,
    ecn_marks     INTEGER NOT NULL,
    base_delay_ns INTEGER NOT NULL,
    peak_delay_ns INTEGER NOT NULL,
    rate_bps      INTEGER NOT NULL,
    PRIMARY KEY (bucket_ms, link_id, tin)
);

CREATE TABLE audit_log (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_ms        INTEGER NOT NULL,
    actor        TEXT NOT NULL,
    action       TEXT NOT NULL,
    object_type  TEXT NOT NULL,
    object_id    TEXT NOT NULL,
    revision     INTEGER NOT NULL DEFAULT 0,
    generation   INTEGER NOT NULL DEFAULT 0,
    request_id   TEXT NOT NULL DEFAULT '',
    result       TEXT NOT NULL,
    detail_json  TEXT NOT NULL DEFAULT '{}',
    prev_hash    TEXT NOT NULL DEFAULT '',
    hash         TEXT NOT NULL
);
CREATE INDEX audit_log_ts_idx ON audit_log(ts_ms);

CREATE TABLE events (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    ts_ms       INTEGER NOT NULL,
    severity    TEXT NOT NULL,
    code        TEXT NOT NULL,
    message     TEXT NOT NULL,
    link_id     TEXT,
    detail_json TEXT NOT NULL DEFAULT '{}'
);
CREATE INDEX events_ts_idx ON events(ts_ms);
