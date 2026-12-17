ALTER TABLE connections ADD COLUMN username TEXT NOT NULL DEFAULT '';
ALTER TABLE connections ADD COLUMN upload INTEGER NOT NULL DEFAULT 0;
ALTER TABLE connections ADD COLUMN download INTEGER NOT NULL DEFAULT 0;
ALTER TABLE connections ADD COLUMN closed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE connections ADD COLUMN observed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE connections ADD COLUMN host TEXT NOT NULL DEFAULT '';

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
PRAGMA user_version=3;
