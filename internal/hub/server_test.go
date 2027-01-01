package hub

import (
	"context"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

func TestDashboardRange(t *testing.T) {
	h, err := newServer(Config{DataDir: t.TempDir(), PublicURL: "http://localhost:8080", Password: "test-admin-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.store.db.Close()
	for path, label := range map[string]string{"/": "今天", "/?range=24h": "近 24 小时"} {
		w := httptest.NewRecorder()
		h.dashboard(w, httptest.NewRequest("GET", path, nil), "")
		if !strings.Contains(w.Body.String(), `aria-current="page">`+label+`</a>`) {
			t.Errorf("%s should select %s", path, label)
		}
	}
}

func TestHubLifecycleAndTargetDetails(t *testing.T) {
	const adminPassword = "test-admin-password"
	h, err := newServer(Config{DataDir: t.TempDir(), PublicURL: "http://127.0.0.1:8080", Password: adminPassword})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.store.db.Close() })
	ts := httptest.NewServer(h.routes())
	t.Cleanup(ts.Close)
	h.publicURL = ts.URL
	browser := ts.Client()
	browser.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := browser.PostForm(ts.URL+"/login", url.Values{"password": {adminPassword}})
	responseBody(t, res, err, http.StatusSeeOther)
	res, err = browser.Get(ts.URL + "/admin")
	panel := responseBody(t, res, err, http.StatusOK)
	csrf := regexp.MustCompile(`name="csrf" value="([a-f0-9]{64})"`).FindStringSubmatch(panel)
	if len(csrf) != 2 {
		t.Fatal("could not find CSRF token in the admin form")
	}
	res, err = browser.PostForm(ts.URL+"/admin/nodes", url.Values{"name": {"test-node"}, "csrf": {csrf[1]}})
	panel = html.UnescapeString(responseBody(t, res, err, http.StatusOK))
	installCommand := regexp.MustCompile(regexp.QuoteMeta("curl -fsSL "+ts.URL+"/install.sh | sh -s -- --server "+ts.URL+" --token ") + `([A-Za-z0-9_-]{24})\.([A-Za-z0-9_-]{43})`)
	install := installCommand.FindStringSubmatch(panel)
	if len(install) != 3 {
		t.Fatal("could not find the generated install command")
	}
	nodeID, ticket := install[1], install[2]
	command := exec.Command("sh", "-n")
	command.Stdin = strings.NewReader(install[0])
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("generated install command has invalid shell syntax: %v (%s)", err, out)
	}

	res, err = browser.PostForm(ts.URL+"/admin/nodes/"+nodeID+"/renew", url.Values{"csrf": {csrf[1]}})
	renewed := installCommand.FindStringSubmatch(html.UnescapeString(responseBody(t, res, err, http.StatusOK)))
	if len(renewed) != 3 || renewed[1] != nodeID || renewed[2] == ticket {
		t.Fatal("expected a fresh install token for the same node")
	}
	ticket = renewed[2]

	now := time.Now()
	enrollment := wire.Enrollment{NodeID: nodeID, Ticket: ticket, AgentToken: wire.Token(32), MonitorFrom: now.Add(-time.Minute).UnixMilli()}
	post := func(path, token string, body any, want int) {
		t.Helper()
		code, err := wire.PostJSON(t.Context(), ts.Client(), ts.URL+path, token, body)
		if code != want || (want == http.StatusNoContent && err != nil) {
			t.Fatalf("POST %s: got %d (%v), want %d", path, code, err, want)
		}
	}
	post("/api/v1/enroll", "", enrollment, http.StatusNoContent)
	post("/api/v1/enroll", "", enrollment, http.StatusNoContent)
	intruder := enrollment
	intruder.AgentToken = wire.Token(32)
	post("/api/v1/enroll", "", intruder, http.StatusUnauthorized)
	active := 2
	report := wire.Report{StreamOK: true, Active: &active, Connections: []wire.Connection{
		{ID: "test-connection", SourceIP: "[2001:db8::1]:30600", StartedAt: now.UnixMilli(),
			Inbound: "vless", Destination: "203.0.113.42:443", Domain: "target.example",
			User: "alice", ObservedAt: now.UnixMilli(), Download: 2048, Upload: 1024},
		{ID: "previous-enrollment", SourceIP: "198.51.100.20", StartedAt: now.Add(-2 * time.Minute).UnixMilli(), ObservedAt: now.UnixMilli()},
	}}
	invalid := report.Connections[0]
	invalid.ObservedAt = 0
	post("/api/v1/report", enrollment.AgentToken, wire.Report{Connections: []wire.Connection{invalid}}, http.StatusBadRequest)
	invalid = report.Connections[0]
	invalid.User = strings.Repeat("x", 513)
	post("/api/v1/report", enrollment.AgentToken, wire.Report{Connections: []wire.Connection{invalid}}, http.StatusBadRequest)
	res, err = browser.Get(ts.URL + "/?range=24h")
	if body := responseBody(t, res, err, http.StatusOK); !strings.Contains(body, "当前范围内暂无连接") || !strings.Contains(body, "<dd>—</dd>") {
		t.Fatal("empty dashboard should not report measured traffic")
	}
	zero := report.Connections[0]
	zero.Upload, zero.Download = 0, 0
	post("/api/v1/report", enrollment.AgentToken, wire.Report{Connections: []wire.Connection{zero}}, http.StatusNoContent)
	res, err = browser.Get(ts.URL + "/?range=24h")
	if body := responseBody(t, res, err, http.StatusOK); !strings.Contains(body, "这段时间内没有流量") || !strings.Contains(body, "<dd>0 B</dd>") || !strings.Contains(body, "<td><strong>0 B</strong></td>") {
		t.Fatal("zero-byte connection should show zero traffic in the summary and ranking")
	}
	for range 2 {
		post("/api/v1/report", enrollment.AgentToken, report, http.StatusNoContent)
	}
	res, err = browser.Get(ts.URL + "/?target=Target.Example")
	details := responseBody(t, res, err, http.StatusOK)
	for _, term := range []string{"203.0.113.42:443", "target.example", "2001:db8::1", "test-node"} {
		if !strings.Contains(details, term) {
			t.Errorf("details do not contain %q", term)
		}
	}
	res, err = browser.Get(ts.URL + "/")
	summary := responseBody(t, res, err, http.StatusOK)
	if strings.Contains(summary, "198.51.100.20") || !strings.Contains(summary, "2001:db8::1") {
		t.Fatal("summary does not respect the enrollment boundary")
	}
	for view, term := range map[string]string{"sources": "2001:db8::1", "targets": "target=%3Dtarget.example", "users": "alice", "nodes": "test-node", "connections": "203.0.113.42:443"} {
		res, err = browser.Get(ts.URL + "/?ip=2001:db8::1&view=" + view)
		body := responseBody(t, res, err, http.StatusOK)
		if !strings.Contains(body, term) || !strings.Contains(body, "3.0 KB") {
			t.Errorf("incomplete %s dashboard or duplicate traffic", view)
		}
	}
	var distinctConnections int
	if err := h.store.db.QueryRow("SELECT count(*) FROM connections").Scan(&distinctConnections); err != nil || distinctConnections != 1 {
		t.Fatalf("expected one unique connection, got %d (%v)", distinctConnections, err)
	}

	res, err = browser.PostForm(ts.URL+"/admin/nodes/"+nodeID+"/uninstall", url.Values{"csrf": {csrf[1]}})
	panel = html.UnescapeString(responseBody(t, res, err, http.StatusOK))
	removal := regexp.MustCompile(` --uninstall --server ` + regexp.QuoteMeta(ts.URL) + ` --token ([A-Za-z0-9_.-]+)`).FindStringSubmatch(panel)
	if len(removal) != 2 {
		t.Fatal("could not find the generated uninstall command")
	}
	request := wire.Uninstall{NodeID: nodeID, Ticket: removal[1]}
	checkRemoval := request
	checkRemoval.VerifyOnly = true
	post("/api/v1/uninstall", "", checkRemoval, http.StatusConflict)
	post("/api/v1/uninstall", "", request, http.StatusNoContent)
	post("/api/v1/uninstall", "", request, http.StatusNoContent)
	post("/api/v1/uninstall", "", checkRemoval, http.StatusNoContent)
	post("/api/v1/report", enrollment.AgentToken, report, http.StatusUnauthorized)

	res, err = browser.Get(ts.URL + "/?target=target.example")
	details = responseBody(t, res, err, http.StatusOK)
	if strings.Contains(details, "203.0.113.42:443") || strings.Contains(details, "test-node") {
		t.Fatal("removed node or target remains visible")
	}
	res, err = browser.PostForm(ts.URL+"/admin/nodes", url.Values{"name": {"test-node"}, "csrf": {csrf[1]}})
	panel = html.UnescapeString(responseBody(t, res, err, http.StatusOK))
	reinstalled := installCommand.FindStringSubmatch(panel)
	if len(reinstalled) != 3 || reinstalled[1] == nodeID {
		t.Fatal("recreated node should have a separate identity")
	}
	post("/api/v1/uninstall", "", request, http.StatusNoContent)
	nodes, err := h.store.nodes(context.Background())
	if err != nil || len(nodes) != 1 || nodes[0].ID != reinstalled[1] {
		t.Fatalf("old removal ticket affected the new node: %+v (%v)", nodes, err)
	}
}

func TestReportsCannotRecreateRemovedNode(t *testing.T) {
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	ctx := t.Context()
	now := time.Now()
	n, ticket, err := s.addNode(ctx, "race-test", now)
	if err != nil {
		t.Fatal(err)
	}
	token := wire.Token(32)
	if err := s.enroll(ctx, wire.Enrollment{NodeID: n.ID, Ticket: ticket, AgentToken: token, MonitorFrom: now.UnixMilli()}, now); err != nil {
		t.Fatal(err)
	}

	var work sync.WaitGroup
	for i := range 12 {
		work.Go(func() {
			report := wire.Report{Connections: []wire.Connection{{ID: strconv.Itoa(i), StartedAt: now.UnixMilli(), ObservedAt: now.UnixMilli(), SourceIP: "192.0.2.101"}}}
			if err := s.report(ctx, token, report, now); err != nil && !errors.Is(err, errRejected) {
				t.Error(err)
			}
		})
	}
	work.Go(func() {
		if err := s.remove(ctx, n.ID); err != nil {
			t.Error(err)
		}
	})
	work.Wait()
	for _, table := range []string{"nodes", "connections"} {
		var count int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s has %d rows after removal (%v)", table, count, err)
		}
	}
}

func responseBody(t *testing.T, response *http.Response, err error, want int) string {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	b, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != want {
		t.Fatalf("HTTP %d, expected %d: %s", response.StatusCode, want, b)
	}
	return string(b)
}

func TestDashboardPagination(t *testing.T) {
	h, err := newServer(Config{DataDir: t.TempDir(), PublicURL: "http://localhost:8080", Password: "test-admin-password"})
	if err != nil {
		t.Fatal(err)
	}
	defer h.store.db.Close()
	ctx := t.Context()
	now := time.Now()
	for _, name := range []string{"akko", "hhost", "lax4"} {
		n, ticket, err := h.store.addNode(ctx, name, now)
		if err != nil {
			t.Fatal(err)
		}
		if err = h.store.enroll(ctx, wire.Enrollment{NodeID: n.ID, Ticket: ticket, AgentToken: name, MonitorFrom: 1}, now); err != nil {
			t.Fatal(err)
		}
		active := 12
		report := wire.Report{StreamOK: true, Active: &active}
		for i := 0; i < 34; i++ {
			target := "example.org"
			if i == 33 {
				target = "other.test"
			}
			at := now.Add(-time.Duration(i%20) * time.Hour).UnixMilli()
			report.Connections = append(report.Connections, wire.Connection{ID: strconv.Itoa(i), SourceIP: "192.168.1." + strconv.Itoa(i%21+1), Domain: target, StartedAt: at, ObservedAt: at, Download: int64(i+1) * 45000000, Upload: int64(i+1) * 5000000})
		}
		if err = h.store.report(ctx, name, report, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		view, page, count string
		rows              int
	}{
		{"sources", "2", "共 21 条 · 第 2 / 3 页", 10},
		{"sources", "999", "共 21 条 · 第 3 / 3 页", 1},
		{"connections", "2", "共 99 条 · 第 2 / 2 页", 49},
		{"nodes", "0", "共 3 条 · 第 1 / 1 页", 3},
		{"users", "1", "共 1 条 · 第 1 / 1 页", 1},
		{"targets", "1", "共 1 条 · 第 1 / 1 页", 1},
	} {
		w := httptest.NewRecorder()
		h.dashboard(w, httptest.NewRequest("GET", "/?range=24h&target=example.org&view="+tt.view+"&page="+tt.page, nil), "")
		body := w.Body.String()
		if !strings.Contains(body, tt.count) || strings.Count(body, "<tr>") != tt.rows+1 {
			t.Fatalf("unexpected pagination for %s page %s, want %s and %d rows", tt.view, tt.page, tt.count, tt.rows)
		}
		if tt.view == "sources" && tt.page == "2" {
			next := pageURL("sources", "24h", "", "", "example.org", 3)
			if !strings.Contains(html.UnescapeString(body), next) {
				t.Error("next page lost the target filter")
			}
		}
	}
}

func TestReopenStore(t *testing.T) {
	dir := t.TempDir()
	s, err := openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	n, _, err := s.addNode(t.Context(), "edge", time.Now())
	if err := errors.Join(err, s.db.Close()); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	nodes, err := s.nodes(t.Context())
	if err != nil || len(nodes) != 1 || nodes[0].ID != n.ID {
		t.Fatalf("unexpected nodes after reopen: %v (%v)", nodes, err)
	}
}
