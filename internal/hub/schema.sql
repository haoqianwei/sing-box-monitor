CREATE TABLE nodes (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL UNIQUE COLLATE NOCASE,
    created_at INTEGER NOT NULL,
    enroll_hash TEXT,
    enroll_until INTEGER,
    agent_hash TEXT UNIQUE,
    monitor_from INTEGER,
    last_seen INTEGER,
    stream_ok INTEGER NOT NULL DEFAULT 0,
    active INTEGER,
    dropped INTEGER NOT NULL DEFAULT 0,
    uninstall_requested INTEGER
);

CREATE TABLE connections (
    node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE,
    connection_id TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    source_ip TEXT NOT NULL,
    inbound TEXT NOT NULL,
    destination TEXT NOT NULL,
    domain TEXT NOT NULL,
    username TEXT NOT NULL DEFAULT '',
    upload INTEGER NOT NULL DEFAULT 0,
    download INTEGER NOT NULL DEFAULT 0,
    closed_at INTEGER NOT NULL DEFAULT 0,
    observed_at INTEGER NOT NULL,
    host TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (node_id, connection_id, started_at)
) WITHOUT ROWID;

CREATE INDEX connections_time ON connections(started_at);
CREATE INDEX connections_source ON connections(source_ip, started_at);

CREATE TABLE admin_sessions (
    hash TEXT PRIMARY KEY,
    expires_at INTEGER NOT NULL
);

CREATE TABLE settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE ip_info (
    ip TEXT PRIMARY KEY,
    country TEXT NOT NULL DEFAULT '',
    region TEXT NOT NULL DEFAULT '',
    city TEXT NOT NULL DEFAULT '',
    isp TEXT NOT NULL DEFAULT '',
    asn INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL
);

CREATE INDEX ip_info_updated ON ip_info(updated_at);

CREATE TABLE traffic (
    node_id TEXT NOT NULL,
    connection_id TEXT NOT NULL,
    started_at INTEGER NOT NULL,
    hour INTEGER NOT NULL,
    upload INTEGER NOT NULL,
    download INTEGER NOT NULL,
    PRIMARY KEY (node_id, connection_id, started_at, hour),
    FOREIGN KEY (node_id, connection_id, started_at)
        REFERENCES connections(node_id, connection_id, started_at) ON DELETE CASCADE
) WITHOUT ROWID;
CREATE INDEX traffic_hour ON traffic(hour);
