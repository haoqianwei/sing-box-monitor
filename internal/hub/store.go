package hub

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

//go:embed traffic.sql
var trafficSchema string

var (
	errRejected = errors.New("credential rejected")
	errMissing  = errors.New("node not found")
	errName     = errors.New("node name is already in use")
)

const (
	historyWindow   = 7 * 24 * time.Hour
	ipInfoTTL       = 7 * 24 * time.Hour
	ipInfoRetention = 30 * 24 * time.Hour
)

type store struct {
	db *sql.DB
}

type node struct {
	ID, Name                            string
	Created, Seen, Removal, EnrollUntil sql.NullInt64
	Enrolled, StreamOK, Caddy           bool
	Active                              sql.NullInt64
	Dropped                             int64
}

type filters struct {
	Node, IP, Target string
	Since            int64
	Page             int
}

type ipInfo struct {
	Country   string
	Region    string
	City      string
	ISP       string
	ASN       int
	UpdatedAt int64
}

type rankRow struct {
	Label, Nodes                          string
	First, Last, Count, Sources, Measured int64
	Upload, Download                      int64
	Info                                  ipInfo
	Location, ISP                         string
	Pending                               bool
}

type connectionRow struct {
	Node string
	wire.Connection
}

func openStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	path, err := filepath.Abs(filepath.Join(dir, "monitor.db"))
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: path}
	query := dsn.Query()
	for _, pragma := range []string{"foreign_keys(1)", "busy_timeout(5000)", "secure_delete(1)"} {
		query.Add("_pragma", pragma)
	}
	dsn.RawQuery = query.Encode()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	_ = file.Close()
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec("PRAGMA journal_mode=WAL"); err == nil {
		err = migrate(db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return &store{db}, nil
}

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > 4 {
		return fmt.Errorf("database schema %d is newer than this program", version)
	}
	if version < 2 {
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		if _, err := tx.Exec("PRAGMA user_version=2"); err != nil {
			return err
		}
	}
	if version < 3 {
		if _, err := tx.Exec(trafficSchema); err != nil {
			return err
		}
	}
	if version < 4 {
		if _, err := tx.Exec(`ALTER TABLE nodes ADD COLUMN caddy INTEGER NOT NULL DEFAULT 0;
            PRAGMA user_version=4;`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *store) signingKey() ([]byte, error) {
	if _, err := s.db.Exec("INSERT OR IGNORE INTO settings VALUES ('signing_key', ?)", wire.Token(32)); err != nil {
		return nil, err
	}
	var key []byte
	err := s.db.QueryRow("SELECT value FROM settings WHERE key = 'signing_key'").Scan(&key)
	return key, err
}

func (s *store) addNode(ctx context.Context, name string, caddy bool, now time.Time) (node, string, error) {
	n := node{ID: wire.Token(18), Name: name, Caddy: caddy}
	ticket := wire.Token(32)
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO nodes (id, name, created_at, enroll_hash, enroll_until, caddy)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(name) DO NOTHING`,
		n.ID, n.Name, now.UnixMilli(), wire.Hash(ticket), now.Add(30*time.Minute).UnixMilli(), caddy)
	if err != nil {
		return node{}, "", err
	}
	if count, _ := result.RowsAffected(); count == 0 {
		return node{}, "", errName
	}
	return n, ticket, nil
}

func (s *store) renew(ctx context.Context, id string, now time.Time) (node, string, error) {
	ticket := wire.Token(32)
	n := node{ID: id}
	err := s.db.QueryRowContext(ctx, `
		UPDATE nodes SET enroll_hash = ?, enroll_until = ?
		WHERE id = ? AND last_seen IS NULL AND uninstall_requested IS NULL RETURNING name, caddy`,
		wire.Hash(ticket), now.Add(30*time.Minute).UnixMilli(), id).Scan(&n.Name, &n.Caddy)
	if errors.Is(err, sql.ErrNoRows) {
		return node{}, "", errMissing
	}
	return n, ticket, err
}

func (s *store) enroll(ctx context.Context, request wire.Enrollment, now time.Time) error {
	tokenHash := wire.Hash(request.AgentToken)
	result, err := s.db.ExecContext(ctx, `
		UPDATE nodes SET agent_hash = ?, monitor_from = COALESCE(monitor_from, ?)
		WHERE id = ? AND enroll_hash = ? AND enroll_until >= ?
		AND uninstall_requested IS NULL AND (agent_hash IS NULL OR agent_hash = ?)`,
		tokenHash, request.MonitorFrom, request.NodeID, wire.Hash(request.Ticket), now.UnixMilli(), tokenHash)
	if err != nil {
		return err
	}
	if count, _ := result.RowsAffected(); count != 1 {
		return errRejected
	}
	return nil
}

func (s *store) report(ctx context.Context, token string, report wire.Report, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id string
	var monitorFrom int64
	err = tx.QueryRowContext(ctx, `
		UPDATE nodes SET last_seen = ?, stream_ok = ?, active = ?, dropped = ?
		WHERE agent_hash = ? RETURNING id, monitor_from`,
		now.UnixMilli(), report.StreamOK, report.Active, report.Dropped, wire.Hash(token)).Scan(&id, &monitorFrom)
	if errors.Is(err, sql.ErrNoRows) {
		return errRejected
	}
	if err != nil {
		return err
	}
	for _, c := range report.Connections {
		if c.StartedAt < monitorFrom {
			continue
		}
		if err := saveConnection(ctx, tx, id, c, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *store) requestRemoval(ctx context.Context, id string, now time.Time) (node, error) {
	n := node{ID: id}
	err := s.db.QueryRowContext(ctx, `UPDATE nodes SET uninstall_requested = ?
		WHERE id = ? RETURNING name, caddy`, now.UnixMilli(), id).Scan(&n.Name, &n.Caddy)
	if errors.Is(err, sql.ErrNoRows) {
		return node{}, errMissing
	}
	return n, err
}

func (s *store) remove(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM nodes WHERE id = ?", id)
	return err
}

func (s *store) prune(ctx context.Context, now time.Time) error {
	// Hourly increments expire independently of the cumulative counters.
	cutoff := now.Add(-historyWindow)
	if _, err := s.db.ExecContext(ctx, "DELETE FROM traffic WHERE hour < ?", cutoff.Truncate(time.Hour).UnixMilli()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "DELETE FROM connections WHERE started_at < ? AND observed_at < ?", cutoff.UnixMilli(), cutoff.UnixMilli())
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM admin_sessions WHERE expires_at < ?", now.UnixMilli())
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM ip_info WHERE updated_at < ?", now.Add(-ipInfoRetention).UnixMilli())
	return err
}

func (s *store) saveIPInfo(ctx context.Context, ip string, info ipInfo) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ip_info (ip, country, region, city, isp, asn, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(ip) DO UPDATE SET
			country = excluded.country,
			region = excluded.region,
			city = excluded.city,
			isp = excluded.isp,
			asn = excluded.asn,
			updated_at = excluded.updated_at`,
		ip, info.Country, info.Region, info.City, info.ISP, info.ASN, info.UpdatedAt)
	return err
}

func (s *store) getIPInfos(ctx context.Context, ips []string) (map[string]ipInfo, error) {
	result := make(map[string]ipInfo, len(ips))
	if len(ips) == 0 {
		return result, nil
	}
	placeholders := strings.Repeat("?,", len(ips))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(ips))
	for i, ip := range ips {
		args[i] = ip
	}
	rows, err := s.db.QueryContext(ctx, `SELECT ip, country, region, city, isp, asn, updated_at
		FROM ip_info WHERE ip IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var ip string
		var info ipInfo
		if err := rows.Scan(&ip, &info.Country, &info.Region, &info.City, &info.ISP, &info.ASN, &info.UpdatedAt); err != nil {
			return nil, err
		}
		result[ip] = info
	}
	return result, rows.Err()
}

func (s *store) nodes(ctx context.Context) ([]node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, created_at, last_seen, uninstall_requested, enroll_until,
		agent_hash IS NOT NULL, stream_ok, active, dropped, caddy FROM nodes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []node
	for rows.Next() {
		var n node
		if err := rows.Scan(&n.ID, &n.Name, &n.Created, &n.Seen, &n.Removal, &n.EnrollUntil, &n.Enrolled,
			&n.StreamOK, &n.Active, &n.Dropped, &n.Caddy); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

const pageSize = 50

// Keep the high-water marks and their hourly increments in one transaction.
// Retries, stale snapshots and terminal events can all overlap.
func saveConnection(ctx context.Context, tx *sql.Tx, node string, c wire.Connection, now time.Time) error {
	at := min(now.UnixMilli(), c.ObservedAt)
	if max(c.StartedAt, at) < now.Add(-historyWindow).UnixMilli() {
		return nil
	}
	host := c.Domain
	if host == "" {
		host = c.Destination
	}
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	var up, down int64
	err := tx.QueryRowContext(ctx, `SELECT upload,download FROM connections
 WHERE node_id=? AND connection_id=? AND started_at=?`, node, c.ID, c.StartedAt).Scan(&up, &down)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO connections
 (node_id,connection_id,started_at,source_ip,inbound,destination,domain,username,upload,download,closed_at,observed_at,host)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(node_id,connection_id,started_at) DO UPDATE SET
 upload=max(upload,excluded.upload),download=max(download,excluded.download),
 closed_at=max(closed_at,excluded.closed_at),observed_at=max(observed_at,excluded.observed_at),
 username=coalesce(nullif(excluded.username,''),username),host=excluded.host
 WHERE excluded.upload>upload OR excluded.download>download OR excluded.closed_at>closed_at
 OR (observed_at=0 AND excluded.observed_at>0)`,
		node, c.ID, c.StartedAt, c.SourceIP, c.Inbound, c.Destination, c.Domain, c.User, c.Upload, c.Download, c.ClosedAt, at, host)
	if err != nil || (c.Upload <= up && c.Download <= down) {
		return err
	}
	hour := time.UnixMilli(max(at, c.StartedAt)).Truncate(time.Hour).UnixMilli()
	_, err = tx.ExecContext(ctx, `INSERT INTO traffic VALUES(?,?,?,?,?,?)
 ON CONFLICT(node_id,connection_id,started_at,hour) DO UPDATE SET
 upload=upload+excluded.upload,download=download+excluded.download`,
		node, c.ID, c.StartedAt, hour, max(0, c.Upload-up), max(0, c.Download-down))
	return err
}
