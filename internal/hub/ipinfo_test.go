package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"html"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

func TestSpecialIPLocation(t *testing.T) {
	cases := []struct {
		ip      string
		wantLoc string
		special bool
	}{
		{"127.0.0.1", "本机回环", true},
		{"::1", "本机回环", true},
		{"10.0.0.5", "内网地址", true},
		{"192.168.1.10", "内网地址", true},
		{"fc00::1", "内网地址", true},
		{"100.64.1.2", "共享地址 (CGNAT)", true},
		{"169.254.1.2", "链路本地", true},
		{"fe80::1", "链路本地", true},
		{"192.0.2.10", "保留地址", true},
		{"2001:db8::1", "保留地址", true},
		{"8.8.8.8", "", false},
		{"2606:4700:4700::1111", "", false},
	}
	for _, tc := range cases {
		loc, special := specialIPLocation(tc.ip)
		if loc != tc.wantLoc || special != tc.special {
			t.Errorf("specialIPLocation(%q) = (%q, %v), want (%q, %v)", tc.ip, loc, special, tc.wantLoc, tc.special)
		}
	}
}

func TestFormatIPInfo(t *testing.T) {
	cases := []struct {
		name    string
		info    ipInfo
		wantLoc string
		wantISP string
	}{
		{
			name:    "chinese municipality dedup and telecom normalization",
			info:    ipInfo{Country: "中国", Region: "北京市", City: "北京", ISP: "China Telecom", ASN: 4134},
			wantLoc: "中国 北京市",
			wantISP: "中国电信 · AS4134",
		},
		{
			name:    "cached beijing telecom CNIX normalized at render time",
			info:    ipInfo{Country: "中国", Region: "北京市", City: "北京", ISP: "China Networks Inter-Exchange", ASN: 4847},
			wantLoc: "中国 北京市",
			wantISP: "中国电信 · AS4847",
		},
		{
			name:    "chinese province and city kept distinct",
			info:    ipInfo{Country: "中国", Region: "吉林省", City: "吉林市", ISP: "China Unicom", ASN: 4837},
			wantLoc: "中国 吉林省 吉林市",
			wantISP: "中国联通 · AS4837",
		},
		{
			name:    "china mobile normalization",
			info:    ipInfo{Country: "中国", Region: "北京市", City: "北京", ISP: "China Mobile Communications Corporation", ASN: 56048},
			wantLoc: "中国 北京市",
			wantISP: "中国移动 · AS56048",
		},
		{
			name:    "city state dedup",
			info:    ipInfo{Country: "新加坡", Region: "新加坡", City: "新加坡", ISP: "Cloudflare", ASN: 13335},
			wantLoc: "新加坡",
			wantISP: "Cloudflare · AS13335",
		},
		{
			name:    "isp already includes asn",
			info:    ipInfo{Country: "美国", Region: "加利福尼亚州", City: "山景城", ISP: "AS15169 Google LLC", ASN: 15169},
			wantLoc: "美国 加利福尼亚州 山景城",
			wantISP: "AS15169 Google LLC",
		},
		{
			name:    "asn only",
			info:    ipInfo{ASN: 13335},
			wantLoc: "",
			wantISP: "AS13335",
		},
	}
	for _, tc := range cases {
		loc, isp := formatIPInfo(tc.info)
		if loc != tc.wantLoc || isp != tc.wantISP {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.name, loc, isp, tc.wantLoc, tc.wantISP)
		}
	}
}

func TestIPResolverFallbackAndCache(t *testing.T) {
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })

	var primaryHits, fallbackHits, cnHits atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		switch r.URL.Path {
		case "/8.8.8.8":
			_, _ = w.Write([]byte(`{"success":true,"country":"美国","region":"加利福尼亚州","city":"山景城","connection":{"asn":15169,"isp":"Google LLC"}}`))
		case "/219.142.152.223":
			_, _ = w.Write([]byte(`{"success":true,"country":"中国","region":"北京市","city":"北京","connection":{"asn":4847,"org":"BeiJing Telecom Broad Band Consumer","isp":"China Networks Inter-Exchange","domain":"bjtelecom.net"}}`))
		case "/183.131.7.1":
			_, _ = w.Write([]byte(`{"success":true,"country":"中国","region":"浙江省","city":"杭州","connection":{"asn":58461,"org":"CHINANET-ZJ Zhongxin node network","isp":"No.288,Fu-chun Road","domain":"hz.zj.cn"}}`))
		case "/114.240.0.1":
			_, _ = w.Write([]byte(`{"success":true,"country":"中国","region":"北京市","city":"北京","connection":{"asn":64512,"org":"Local Regional ISP","isp":"Local Regional ISP"}}`))
		case "/1.1.1.1":
			_, _ = w.Write([]byte(`{"success":false}`))
		default:
			http.Error(w, "unexpected ip", http.StatusBadRequest)
		}
	}))
	t.Cleanup(primary.Close)

	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		if r.URL.Path == "/1.1.1.1" {
			_, _ = w.Write([]byte(`{"country":"Australia","region":"Queensland","city":"Brisbane","isp":"Cloudflare","asn":"AS13335"}`))
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(fallback.Close)

	cnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cnHits.Add(1)
		if r.URL.Query().Get("ip") == "114.240.0.1" {
			_, _ = w.Write([]byte(`{"ret":200,"data":{"country":"中国","prov":"北京","city":"北京","isp":"方正宽带"}}`))
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(cnServer.Close)

	resolver := newIPResolver(s)
	resolver.minInterval = 0
	resolver.providers = []ipProvider{ipWhoisProvider(primary.URL), ipSBProvider(fallback.URL), ip9Provider(cnServer.URL)}
	resolver.cnISP = ip9Provider(cnServer.URL)

	ctx, cancel := context.WithCancel(t.Context())
	done := resolver.start(ctx)
	t.Cleanup(func() {
		cancel()
		<-done
	})

	resolver.enqueue("8.8.8.8", "1.1.1.1", "219.142.152.223", "183.131.7.1", "114.240.0.1", "127.0.0.1", "2001:db8::1")

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cached, err := s.getIPInfos(t.Context(), []string{"8.8.8.8", "1.1.1.1", "219.142.152.223", "183.131.7.1", "114.240.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		if len(cached) == 5 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	views, err := resolver.views(t.Context(), []string{"8.8.8.8", "1.1.1.1", "219.142.152.223", "183.131.7.1", "114.240.0.1", "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if views["8.8.8.8"] != (ipInfoView{Location: "美国 加利福尼亚州 山景城", ISP: "Google LLC · AS15169"}) {
		t.Fatalf("unexpected 8.8.8.8 view: %+v", views["8.8.8.8"])
	}
	if views["1.1.1.1"] != (ipInfoView{Location: "Australia Queensland Brisbane", ISP: "Cloudflare · AS13335"}) {
		t.Fatalf("unexpected 1.1.1.1 view: %+v", views["1.1.1.1"])
	}
	if views["219.142.152.223"] != (ipInfoView{Location: "中国 北京市", ISP: "中国电信 · AS4847"}) {
		t.Fatalf("unexpected 219.142.152.223 view: %+v", views["219.142.152.223"])
	}
	if views["183.131.7.1"] != (ipInfoView{Location: "中国 浙江省 杭州", ISP: "中国电信 · AS58461"}) {
		t.Fatalf("unexpected 183.131.7.1 view: %+v", views["183.131.7.1"])
	}
	if views["114.240.0.1"] != (ipInfoView{Location: "中国 北京市", ISP: "方正宽带 · AS64512"}) {
		t.Fatalf("unexpected 114.240.0.1 view: %+v", views["114.240.0.1"])
	}
	if views["127.0.0.1"] != (ipInfoView{Location: "本机回环"}) {
		t.Fatalf("unexpected 127.0.0.1 view: %+v", views["127.0.0.1"])
	}
	if cnHits.Load() != 1 {
		t.Fatalf("expected cnISP enrichment only for unmatched CN IP, got %d hits", cnHits.Load())
	}

	hitsBefore := primaryHits.Load() + fallbackHits.Load() + cnHits.Load()
	resolver.enqueue("8.8.8.8", "1.1.1.1", "219.142.152.223")
	time.Sleep(50 * time.Millisecond)
	if primaryHits.Load()+fallbackHits.Load()+cnHits.Load() != hitsBefore {
		t.Fatalf("cached IPs should not trigger new upstream lookups")
	}
}

func TestDashboardAndIPInfoEndpoint(t *testing.T) {
	const adminPassword = "test-admin-password"
	h, err := newServer(Config{DataDir: t.TempDir(), PublicURL: "http://127.0.0.1:8080", Password: adminPassword})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.store.db.Close() })

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/8.8.8.8" {
			_, _ = w.Write([]byte(`{"success":true,"country":"美国","region":"加利福尼亚州","city":"山景城","connection":{"asn":15169,"isp":"Google LLC"}}`))
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(provider.Close)

	h.ipLookup.minInterval = 0
	h.ipLookup.providers = []ipProvider{ipWhoisProvider(provider.URL)}
	h.ipLookup.cnISP = nil
	ctx, cancel := context.WithCancel(t.Context())
	done := h.ipLookup.start(ctx)
	t.Cleanup(func() {
		cancel()
		<-done
	})

	ts := httptest.NewServer(h.routes())
	t.Cleanup(ts.Close)
	h.publicURL = ts.URL

	unauth := ts.Client()
	unauth.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := unauth.Get(ts.URL + "/admin/ip-info?ip=8.8.8.8")
	responseBody(t, res, err, http.StatusSeeOther)

	browser := ts.Client()
	browser.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err = browser.PostForm(ts.URL+"/login", url.Values{"password": {adminPassword}})
	responseBody(t, res, err, http.StatusSeeOther)

	res, err = browser.Get(ts.URL + "/admin")
	panel := responseBody(t, res, err, http.StatusOK)
	csrf := regexp.MustCompile(`name="csrf" value="([a-f0-9]{64})"`).FindStringSubmatch(panel)
	if len(csrf) != 2 {
		t.Fatal("missing csrf token")
	}
	res, err = browser.PostForm(ts.URL+"/admin/nodes", url.Values{"name": {"edge-01"}, "csrf": {csrf[1]}})
	panel = html.UnescapeString(responseBody(t, res, err, http.StatusOK))
	install := regexp.MustCompile(` install '[^']+' '([A-Za-z0-9_-]{24})' '([A-Za-z0-9_-]{43})'`).FindStringSubmatch(panel)
	if len(install) != 3 {
		t.Fatal("missing install command")
	}

	now := time.Now()
	enroll := wire.Enrollment{NodeID: install[1], Ticket: install[2], AgentToken: wire.Token(32), MonitorFrom: now.Add(-time.Minute).UnixMilli()}
	if code, err := wire.PostJSON(t.Context(), ts.Client(), ts.URL+"/api/v1/enroll", "", enroll); code != http.StatusNoContent || err != nil {
		t.Fatalf("enroll failed: %d %v", code, err)
	}
	active := 2
	report := wire.Report{StreamOK: true, Active: &active, Connections: []wire.Connection{
		{ID: "c1", SourceIP: "8.8.8.8", StartedAt: now.UnixMilli(), Inbound: "vless", Destination: "1.1.1.1:443"},
		{ID: "c2", SourceIP: "127.0.0.1", StartedAt: now.UnixMilli(), Inbound: "socks", Destination: "1.1.1.1:443"},
	}}
	if code, err := wire.PostJSON(t.Context(), ts.Client(), ts.URL+"/api/v1/report", enroll.AgentToken, report); code != http.StatusNoContent || err != nil {
		t.Fatalf("report failed: %d %v", code, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var apiResp map[string]ipInfoView
	for time.Now().Before(deadline) {
		res, err = browser.Get(ts.URL + "/admin/ip-info?ip=8.8.8.8&ip=127.0.0.1")
		body := responseBody(t, res, err, http.StatusOK)
		if err := json.Unmarshal([]byte(body), &apiResp); err != nil {
			t.Fatal(err)
		}
		if apiResp["8.8.8.8"].Location != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if apiResp["8.8.8.8"].Location != "美国 加利福尼亚州 山景城" || apiResp["8.8.8.8"].ISP != "Google LLC · AS15169" {
		t.Fatalf("unexpected /admin/ip-info response: %+v", apiResp)
	}
	if apiResp["127.0.0.1"].Location != "本机回环" {
		t.Fatalf("unexpected loopback /admin/ip-info response: %+v", apiResp["127.0.0.1"])
	}

	res, err = browser.Get(ts.URL + "/")
	summary := responseBody(t, res, err, http.StatusOK)
	for _, want := range []string{"IP 信息", "美国 加利福尼亚州 山景城", "Google LLC · AS15169", "本机回环"} {
		if !strings.Contains(summary, want) {
			t.Errorf("dashboard sources view missing %q", want)
		}
	}
}

func TestMigrateV1ToV2(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "monitor.db")
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	v1Schema := `
		CREATE TABLE nodes (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE, created_at INTEGER NOT NULL, enroll_hash TEXT, enroll_until INTEGER, agent_hash TEXT UNIQUE, monitor_from INTEGER, last_seen INTEGER, stream_ok INTEGER NOT NULL DEFAULT 0, active INTEGER, dropped INTEGER NOT NULL DEFAULT 0, uninstall_requested INTEGER);
		CREATE TABLE connections (node_id TEXT NOT NULL REFERENCES nodes(id) ON DELETE CASCADE, connection_id TEXT NOT NULL, started_at INTEGER NOT NULL, source_ip TEXT NOT NULL, inbound TEXT NOT NULL, destination TEXT NOT NULL, domain TEXT NOT NULL, PRIMARY KEY (node_id, connection_id, started_at)) WITHOUT ROWID;
		CREATE TABLE admin_sessions (hash TEXT PRIMARY KEY, expires_at INTEGER NOT NULL);
		CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
		PRAGMA user_version=1;
	`
	if _, err := rawDB.Exec(v1Schema); err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	rawDB.Close()

	s, err := openStore(dir)
	if err != nil {
		t.Fatalf("openStore failed to migrate v1 database: %v", err)
	}
	t.Cleanup(func() { s.db.Close() })

	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 2 {
		t.Fatalf("expected user_version 2, got %d (%v)", version, err)
	}
	now := time.Now().UnixMilli()
	if err := s.saveIPInfo(t.Context(), "8.8.8.8", ipInfo{Country: "美国", ISP: "Google LLC", ASN: 15169, UpdatedAt: now}); err != nil {
		t.Fatalf("saveIPInfo after migration failed: %v", err)
	}
	infos, err := s.getIPInfos(t.Context(), []string{"8.8.8.8"})
	if err != nil || infos["8.8.8.8"].ASN != 15169 {
		t.Fatalf("getIPInfos after migration returned %+v (%v)", infos, err)
	}
}
