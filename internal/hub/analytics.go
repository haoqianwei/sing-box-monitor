package hub

import (
	"context"
	"fmt"
	"time"
)

const hourMS = int64(time.Hour / time.Millisecond)

var zone = time.FixedZone("UTC+8", 8*3600)

type bucket struct {
	Label, Tick      string
	Upload, Download int64
}

type overview struct {
	Rows                              int
	Upload, Download, Today, Peak     int64
	Sources, Measured, Online, Active int
	Trend                             []bucket
}

func bytesText(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	for _, unit := range []string{"KB", "MB", "GB", "TB", "PB", "EB"} {
		v /= 1024
		if v < 1024 {
			return fmt.Sprintf("%.1f %s", v, unit)
		}
	}
	return "—"
}

func (r connectionRow) Duration() string {
	if r.ClosedAt < r.StartedAt {
		return "—"
	}
	return (time.Duration(r.ClosedAt-r.StartedAt) * time.Millisecond).Round(time.Second).String()
}

func (r rankRow) Share(total int64) string {
	if total == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(r.Upload+r.Download)/float64(total))
}

func (o overview) Total() int64 { return o.Upload + o.Download }

const rankSize = 10
const hostSQL = "coalesce(nullif(c.host,''),nullif(c.domain,''),c.destination)"

const matchSQL = ` FROM connections c JOIN nodes n ON n.id=c.node_id
 WHERE (c.started_at>=?1 OR c.observed_at>=?1)
 AND (?2='' OR c.node_id=?2) AND (?3='' OR c.source_ip=?3)
 AND CASE WHEN ?4='' THEN 1
          WHEN substr(?4,1,1)='=' THEN ` + hostSQL + `=substr(?4,2) COLLATE NOCASE
          ELSE instr(lower(c.destination),lower(?4))>0 OR instr(lower(c.domain),lower(?4))>0 END `

func (f filters) args() []any          { return []any{f.Since, f.Node, f.IP, f.Target} }
func (f filters) paged(size int) []any { return append(f.args(), size, (f.Page-1)*size) }

var rankGroup = map[string]string{
	"sources": "c.source_ip", "nodes": "n.name", "users": "c.username", "targets": hostSQL,
}

func (s *store) overview(ctx context.Context, f filters, now time.Time, span, view string) (overview, error) {
	var o overview
	// Count the same groups the selected table displays, before LIMIT/OFFSET.
	count := "count(*)"
	if group, ok := rankGroup[view]; ok {
		count = "count(distinct " + group + ")"
	}
	err := s.db.QueryRowContext(ctx, `SELECT count(distinct c.source_ip),count(nullif(c.observed_at,0)),`+count+matchSQL, f.args()...).Scan(&o.Sources, &o.Measured, &o.Rows)
	if err != nil {
		return o, err
	}
	step := hourMS
	if span == "7d" {
		step *= 24
	}
	for at := f.Since; at <= now.UnixMilli(); at += step {
		t := time.UnixMilli(at).In(zone)
		b := bucket{Label: t.Format("01/02 15:04")}
		if step > hourMS {
			b.Label = t.Format("01/02")
			b.Tick = b.Label
		} else if len(o.Trend)%4 == 0 {
			b.Tick = t.Format("15:04")
		}
		o.Trend = append(o.Trend, b)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT t.hour,sum(t.upload),sum(t.download)
 FROM traffic t JOIN (SELECT c.node_id,c.connection_id,c.started_at `+matchSQL+`) m
 USING(node_id,connection_id,started_at) WHERE t.hour>=?1 GROUP BY t.hour`, f.args()...)
	if err != nil {
		return o, err
	}
	defer rows.Close()
	today := midnight(now)
	for rows.Next() {
		var at, up, down int64
		if err := rows.Scan(&at, &up, &down); err != nil {
			return o, err
		}
		i := (at - f.Since) / step
		if i >= int64(len(o.Trend)) {
			continue
		}
		b := &o.Trend[i]
		b.Upload += up
		b.Download += down
		o.Upload += up
		o.Download += down
		o.Peak = max(o.Peak, b.Upload+b.Download)
		if at >= today {
			o.Today += up + down
		}
	}
	return o, rows.Err()
}

func midnight(now time.Time) int64 {
	y, m, d := now.In(zone).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, zone).UnixMilli()
}

// Group each connection once, including connections that span several hours.
func (s *store) ranking(ctx context.Context, f filters, view string) ([]rankRow, error) {
	group := rankGroup[view]
	rows, err := s.db.QueryContext(ctx, `WITH matched AS (
   SELECT `+group+` AS label,n.name,c.source_ip,c.node_id,c.connection_id,c.started_at,c.observed_at`+matchSQL+`
 ), usage AS (
   SELECT m.*,sum(t.upload) AS up,sum(t.download) AS down
   FROM matched m LEFT JOIN traffic t ON t.node_id=m.node_id AND t.connection_id=m.connection_id
    AND t.started_at=m.started_at AND t.hour>=?1
   GROUP BY m.node_id,m.connection_id,m.started_at
 )
 SELECT label,group_concat(distinct name),min(started_at),max(max(started_at,observed_at)) AS last_at,
   count(*),count(distinct source_ip),count(nullif(observed_at,0)),coalesce(sum(up),0),coalesce(sum(down),0)
 FROM usage GROUP BY label ORDER BY total(up)+total(down) DESC,last_at DESC,label LIMIT ? OFFSET ?`, f.paged(rankSize)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []rankRow
	var ips []string
	for rows.Next() {
		var r rankRow
		if err := rows.Scan(&r.Label, &r.Nodes, &r.First, &r.Last, &r.Count, &r.Sources, &r.Measured, &r.Upload, &r.Download); err != nil {
			return nil, err
		}
		result = append(result, r)
		ips = append(ips, r.Label)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if view == "sources" && len(ips) > 0 {
		info, err := s.getIPInfos(ctx, ips)
		if err != nil {
			return nil, err
		}
		for i := range result {
			result[i].Info = info[result[i].Label]
		}
	}
	return result, nil
}

func (s *store) connections(ctx context.Context, f filters) ([]connectionRow, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT n.name,c.started_at,c.source_ip,c.inbound,c.destination,c.domain,
 c.username,c.upload,c.download,c.closed_at,c.observed_at`+matchSQL+
		`ORDER BY c.started_at DESC,c.node_id,c.connection_id LIMIT ? OFFSET ?`, f.paged(pageSize)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []connectionRow
	for rows.Next() {
		var r connectionRow
		if err := rows.Scan(&r.Node, &r.StartedAt, &r.SourceIP, &r.Inbound, &r.Destination, &r.Domain, &r.User, &r.Upload, &r.Download, &r.ClosedAt, &r.ObservedAt); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
