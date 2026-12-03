package hub

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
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
	Enrolled, StreamOK                  bool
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

type sourceRow struct {
	NodeID, Node, IP string
	Last, Count      int64
	Info             ipInfo
	Location, ISP    string
	Pending          bool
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
	if version > 2 {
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

func (s *store) addNode(ctx context.Context, name string, now time.Time) (node, string, error) {
	n := node{ID: wire.Token(18), Name: name}
	ticket := wire.Token(32)
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO nodes (id, name, created_at, enroll_hash, enroll_until)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT(name) DO NOTHING`,
		n.ID, n.Name, now.UnixMilli(), wire.Hash(ticket), now.Add(30*time.Minute).UnixMilli())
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
		WHERE id = ? AND last_seen IS NULL AND uninstall_requested IS NULL RETURNING name`,
		wire.Hash(ticket), now.Add(30*time.Minute).UnixMilli(), id).Scan(&n.Name)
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
	if len(report.Connections) > 0 {
		put, err := tx.PrepareContext(ctx, `
			INSERT INTO connections (node_id, connection_id, started_at, source_ip, inbound, destination, domain)
			VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT(node_id, connection_id, started_at) DO NOTHING`)
		if err != nil {
			return err
		}
		defer put.Close()
		oldest := max(monitorFrom, now.Add(-historyWindow).UnixMilli())
		for _, c := range report.Connections {
			if c.StartedAt >= oldest {
				if _, err := put.ExecContext(ctx, id, c.ID, c.StartedAt, c.SourceIP, c.Inbound, c.Destination, c.Domain); err != nil {
					return err
				}
			}
		}
	}
	return tx.Commit()
}

func (s *store) requestRemoval(ctx context.Context, id string, now time.Time) (node, error) {
	n := node{ID: id}
	err := s.db.QueryRowContext(ctx, `UPDATE nodes SET uninstall_requested = ?
		WHERE id = ? RETURNING name`, now.UnixMilli(), id).Scan(&n.Name)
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
	_, err := s.db.ExecContext(ctx, "DELETE FROM connections WHERE started_at < ?", now.Add(-historyWindow).UnixMilli())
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
		agent_hash IS NOT NULL, stream_ok, active, dropped FROM nodes ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []node
	for rows.Next() {
		var n node
		if err := rows.Scan(&n.ID, &n.Name, &n.Created, &n.Seen, &n.Removal, &n.EnrollUntil, &n.Enrolled,
			&n.StreamOK, &n.Active, &n.Dropped); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

const pageSize = 50
const filterSQL = ` FROM connections c JOIN nodes n ON n.id = c.node_id
	WHERE c.started_at >= ? AND (? = '' OR c.node_id = ?)
	AND (? = '' OR c.source_ip = ?)
	AND (? = '' OR instr(lower(c.destination), lower(?)) > 0 OR instr(lower(c.domain), lower(?)) > 0) `

func (f filters) args() []any {
	return []any{f.Since, f.Node, f.Node, f.IP, f.IP, f.Target, f.Target, f.Target, pageSize + 1, (f.Page - 1) * pageSize}
}

func (s *store) sources(ctx context.Context, f filters) ([]sourceRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT s.node_id, s.name, s.source_ip, s.last_at, s.cnt,
		COALESCE(i.country, ''), COALESCE(i.region, ''), COALESCE(i.city, ''),
		COALESCE(i.isp, ''), COALESCE(i.asn, 0), COALESCE(i.updated_at, 0)
		FROM (SELECT c.node_id, n.name, c.source_ip, max(c.started_at) AS last_at, count(*) AS cnt`+filterSQL+
		`GROUP BY c.node_id, c.source_ip ORDER BY max(c.started_at) DESC, c.node_id, c.source_ip LIMIT ? OFFSET ?) s
		LEFT JOIN ip_info i ON i.ip = s.source_ip
		ORDER BY s.last_at DESC, s.node_id, s.source_ip`, f.args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []sourceRow
	for rows.Next() {
		var r sourceRow
		if err := rows.Scan(&r.NodeID, &r.Node, &r.IP, &r.Last, &r.Count,
			&r.Info.Country, &r.Info.Region, &r.Info.City, &r.Info.ISP, &r.Info.ASN, &r.Info.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}

func (s *store) connections(ctx context.Context, f filters) ([]connectionRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT n.name, c.started_at, c.source_ip, c.inbound, c.destination, c.domain`+filterSQL+
		`ORDER BY c.started_at DESC, c.node_id, c.connection_id LIMIT ? OFFSET ?`, f.args()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []connectionRow
	for rows.Next() {
		var r connectionRow
		if err := rows.Scan(&r.Node, &r.StartedAt, &r.SourceIP, &r.Inbound, &r.Destination, &r.Domain); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
