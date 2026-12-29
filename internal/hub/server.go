package hub

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
	"golang.org/x/crypto/argon2"
)

//go:embed ui/* bootstrap.sh
var web embed.FS

const adminCookie = "sbm_admin"
const sessionDuration = 12 * time.Hour

type Config struct {
	Listen, PublicURL, DataDir, AssetDir, Password string
}

type server struct {
	store                          *store
	ipLookup                       *ipResolver
	publicURL, assetDir            string
	secure                         bool
	signingKey, salt, passwordHash []byte
	tmpl                           *template.Template

	loginMu       sync.Mutex
	loginWindow   time.Time
	loginAttempts int
}

type page struct {
	Title, CSRF, Message               string
	Nodes                              []nodeView
	Overview                           overview
	Ranking                            []rankRow
	Connections                        []connectionRow
	Filter                             filters
	Range, View, Updated, SelectedNode string
	Pages                              int
	First, Previous, Next, Last        string
	Command, Notice                    string
}

type nodeView struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	State    string `json:"state"`
	Tone     string `json:"tone"`
	Active   string `json:"active"`
	Seen     string `json:"seen"`
	Dropped  int64  `json:"dropped"`
	Caddy    bool   `json:"-"`
	CanRenew bool   `json:"-"`
	Enrolled bool   `json:"-"`
}

func Run(ctx context.Context, cfg Config) error {
	h, err := newServer(cfg)
	if err != nil {
		return err
	}
	defer h.store.db.Close()
	if err := h.store.prune(ctx, time.Now()); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	httpServer := &http.Server{
		Handler: h.routes(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 15 * time.Second, WriteTimeout: 2 * time.Minute, IdleTimeout: time.Minute,
		MaxHeaderBytes: 32 << 10,
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ipDone := h.ipLookup.start(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		stop, done := context.WithTimeout(context.Background(), 8*time.Second)
		defer done()
		if err := httpServer.Shutdown(stop); err != nil {
			_ = httpServer.Close()
		}
	}()
	pruned := make(chan struct{})
	go func() {
		defer close(pruned)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				if err := h.store.prune(ctx, now); err != nil && ctx.Err() == nil {
					slog.Error("prune data", "error", err)
				}
			}
		}
	}()
	slog.Info("Hub listening", "address", listener.Addr())
	err = httpServer.Serve(listener)
	cancel()
	<-stopped
	<-pruned
	<-ipDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func newServer(cfg Config) (*server, error) {
	base, err := wire.HubURL(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	if len(cfg.Password) < 12 || len(cfg.Password) > 1024 {
		return nil, errors.New("MONITOR_ADMIN_PASSWORD must contain 12 to 1024 bytes")
	}
	db, err := openStore(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	key, err := db.signingKey()
	if err != nil {
		db.db.Close()
		return nil, err
	}
	h := &server{store: db, ipLookup: newIPResolver(db), publicURL: base, assetDir: cfg.AssetDir, secure: strings.HasPrefix(base, "https:"),
		signingKey: key, salt: []byte(wire.Token(16))}
	h.passwordHash = h.hashPassword(cfg.Password)
	h.tmpl, err = template.New("pages").Funcs(template.FuncMap{
		"date":       isoDate,
		"bytes":      bytesText,
		"link":       pageURL,
		"targetName": func(target string) string { return strings.TrimPrefix(target, "=") },
		"half":       func(n int64) int64 { return n / 2 },
		"sum":        func(a, b int64) int64 { return a + b },
		"height":     func(n, peak int64) float64 { return 100 * float64(n) / float64(max(1, peak)) },
		"details": func(n, ip, span, target string) string {
			return pageURL("connections", span, n, ip, "="+target, 1)
		},
	}).ParseFS(web, "ui/*.html")
	if err != nil {
		db.db.Close()
		return nil, err
	}
	return h, nil
}

func (h *server) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /{$}", h.admin(h.dashboard))
	m.HandleFunc("GET /login", h.loginPage)
	m.HandleFunc("POST /login", h.login)
	m.HandleFunc("POST /logout", h.admin(h.logout))
	m.HandleFunc("GET /admin", h.admin(h.manage))
	m.HandleFunc("GET /admin/status", h.admin(h.status))
	m.HandleFunc("GET /admin/ip-info", h.admin(h.ipInfo))
	m.HandleFunc("POST /admin/nodes", h.admin(h.add))
	m.HandleFunc("POST /admin/nodes/{id}/renew", h.admin(h.renew))
	m.HandleFunc("POST /admin/nodes/{id}/uninstall", h.admin(h.uninstall))
	m.HandleFunc("POST /admin/nodes/{id}/delete", h.admin(h.remove))
	m.HandleFunc("POST /api/v1/enroll", h.enroll)
	m.HandleFunc("POST /api/v1/report", h.report)
	m.HandleFunc("POST /api/v1/uninstall", h.uninstallDone)
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := h.store.db.PingContext(r.Context()); err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	m.HandleFunc("GET /install.sh", func(w http.ResponseWriter, _ *http.Request) {
		b, _ := web.ReadFile("bootstrap.sh")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(b)
	})
	m.HandleFunc("GET /download/{arch}/{file}", h.download)
	m.HandleFunc("GET /assets/{file}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("file") {
		case "app.css", "app.js", "favicon.svg":
			http.ServeFileFS(w, r, web, "ui/"+r.PathValue("file"))
		default:
			http.NotFound(w, r)
		}
	})
	protected := http.NewCrossOriginProtection().Handler(m)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")
		protected.ServeHTTP(w, r)
	})
}

func (h *server) download(w http.ResponseWriter, r *http.Request) {
	arch, file := r.PathValue("arch"), r.PathValue("file")
	if (arch != "amd64" && arch != "arm64") || (file != "sing-box-monitor" && file != "sing-box-monitor.sha256") {
		http.NotFound(w, r)
		return
	}
	path := filepath.Join(h.assetDir, arch, file)
	if _, err := os.Stat(path); err != nil {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, path)
}

func (h *server) hashPassword(password string) []byte {
	return argon2.IDKey([]byte(password), h.salt, 2, 32*1024, 2, 32)
}

func (h *server) loginPage(w http.ResponseWriter, _ *http.Request) {
	h.render(w, "login", page{Title: "登录"})
}

func (h *server) allowLogin(now time.Time) bool {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()
	if now.Sub(h.loginWindow) >= time.Minute {
		h.loginWindow, h.loginAttempts = now, 0
	}
	if h.loginAttempts >= 10 {
		return false
	}
	h.loginAttempts++
	return true
}

func (h *server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	now := time.Now()
	if !h.allowLogin(now) {
		http.Error(w, "请稍后再试", http.StatusTooManyRequests)
		return
	}
	password := r.FormValue("password")
	if len(password) > 1024 || subtle.ConstantTimeCompare(h.hashPassword(password), h.passwordHash) != 1 {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		h.render(w, "login", page{Title: "登录", Message: "密码不正确"})
		return
	}
	token := wire.Token(32)
	_, err := h.store.db.ExecContext(r.Context(), "INSERT INTO admin_sessions VALUES (?, ?)",
		wire.Hash(token), now.Add(sessionDuration).UnixMilli())
	if err != nil {
		internalError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: adminCookie, Value: token, Path: "/", HttpOnly: true,
		Secure: h.secure, SameSite: http.SameSiteLaxMode, MaxAge: int(sessionDuration.Seconds())})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (h *server) session(r *http.Request) string {
	cookie, err := r.Cookie(adminCookie)
	if err != nil || len(cookie.Value) != 43 {
		return ""
	}
	var valid int
	err = h.store.db.QueryRowContext(r.Context(), "SELECT 1 FROM admin_sessions WHERE hash = ? AND expires_at > ?",
		wire.Hash(cookie.Value), time.Now().UnixMilli()).Scan(&valid)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.Error("read administrator session", "error", err)
		}
		return ""
	}
	return cookie.Value
}

func (h *server) admin(f func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := h.session(r)
		if token == "" {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		csrf := wire.Hash("form:" + token)
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 4096)
			if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(csrf), []byte(r.PostForm.Get("csrf"))) != 1 {
				http.Error(w, "表单验证失败", http.StatusForbidden)
				return
			}
		}
		f(w, r, csrf)
	}
}

func (h *server) logout(w http.ResponseWriter, r *http.Request, _ string) {
	cookie, _ := r.Cookie(adminCookie)
	if _, err := h.store.db.ExecContext(r.Context(), "DELETE FROM admin_sessions WHERE hash = ?", wire.Hash(cookie.Value)); err != nil {
		internalError(w, err)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: adminCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: h.secure})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func isoDate(millis int64) string {
	return time.UnixMilli(millis).UTC().Format(time.RFC3339)
}

func (h *server) nodeViews(ctx context.Context) ([]nodeView, error) {
	rows, err := h.store.nodes(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]nodeView, 0, len(rows))
	now := time.Now()
	for _, n := range rows {
		v := nodeView{Caddy: n.Caddy, ID: n.ID, Name: n.Name, CanRenew: !n.Seen.Valid && !n.Removal.Valid, Enrolled: n.Enrolled,
			State: "待安装", Tone: "neutral", Active: "—", Seen: "—", Dropped: n.Dropped}
		if n.Enrolled {
			v.State = "待连接"
		}
		if n.Seen.Valid {
			v.Seen = isoDate(n.Seen.Int64)
			switch {
			case now.Sub(time.UnixMilli(n.Seen.Int64)) > time.Minute:
				v.State, v.Tone = "离线", "bad"
			case !n.StreamOK:
				v.State, v.Tone = "采集异常", "warn"
			default:
				v.State, v.Tone = "在线", "good"
			}
			if n.Active.Valid && now.Sub(time.UnixMilli(n.Seen.Int64)) <= time.Minute {
				v.Active = strconv.FormatInt(n.Active.Int64, 10)
			}
		}
		if n.Removal.Valid {
			v.State, v.Tone = "待卸载", "warn"
		}
		result = append(result, v)
	}
	return result, nil
}

func (h *server) render(w http.ResponseWriter, name string, p page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := h.tmpl.ExecuteTemplate(w, name, p); err != nil {
		slog.Error("render page", "error", err)
	}
}

func pageURL(view, span, nodeID, ip, target string, number int) string {
	q := url.Values{"view": {view}, "range": {span}}
	for key, value := range map[string]string{"node": nodeID, "ip": ip, "target": target} {
		if value != "" {
			q.Set(key, value)
		}
	}
	if number > 1 {
		q.Set("page", strconv.Itoa(number))
	}
	return "/?" + q.Encode()
}

func (h *server) dashboard(w http.ResponseWriter, r *http.Request, csrf string) {
	nodes, err := h.nodeViews(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	q := r.URL.Query()
	now := time.Now()
	span, since := "today", midnight(now)
	switch q.Get("range") {
	case "7d":
		span, since = "7d", midnight(now)-6*24*hourMS
	case "24h":
		span, since = "24h", now.Truncate(time.Hour).Add(-23*time.Hour).UnixMilli()
	}
	number, _ := strconv.Atoi(q.Get("page"))
	ip := strings.TrimSpace(q.Get("ip"))
	if normalized := wire.NormalizeIP(ip); normalized != "" {
		ip = normalized
	}
	f := filters{Node: strings.TrimSpace(q.Get("node")), IP: ip, Target: strings.TrimSpace(q.Get("target")),
		Since: since, Page: max(number, 1)}
	p := page{Title: "连接监控", Updated: now.In(zone).Format("15:04:05"), CSRF: csrf, Nodes: nodes, Filter: f, Range: span, View: "sources"}
	switch v := q.Get("view"); v {
	case "sources", "targets", "nodes", "users", "connections":
		p.View = v
	default:
		if ip != "" || f.Target != "" {
			p.View = "connections"
		}
	}
	p.Overview, err = h.store.overview(r.Context(), f, now, span, p.View)
	if err != nil {
		internalError(w, err)
		return
	}
	for _, n := range nodes {
		if n.ID == f.Node {
			p.SelectedNode = n.Name
		}
		if n.Tone == "good" {
			p.Overview.Online++
		}
		a, _ := strconv.Atoi(n.Active)
		p.Overview.Active += a
	}
	size := rankSize
	if p.View == "connections" {
		size = pageSize
	}
	p.Pages = (p.Overview.Rows + size - 1) / size
	f.Page = min(f.Page, max(1, p.Pages))
	p.Filter = f
	if p.View == "connections" {
		p.Connections, err = h.store.connections(r.Context(), f)
	} else {
		p.Ranking, err = h.store.ranking(r.Context(), f, p.View)
		if err == nil && p.View == "sources" {
			h.ipLookup.applySources(p.Ranking)
		}
	}
	if err != nil {
		internalError(w, err)
		return
	}
	link := func(n int) string { return pageURL(p.View, span, f.Node, f.IP, f.Target, n) + "#records" }
	if f.Page > 1 {
		p.First, p.Previous = link(1), link(f.Page-1)
	}
	if f.Page < p.Pages {
		p.Next, p.Last = link(f.Page+1), link(p.Pages)
	}
	h.render(w, "dashboard", p)
}

func (h *server) manage(w http.ResponseWriter, r *http.Request, csrf string) {
	h.managementPage(w, r, csrf, "", "", "")
}

func (h *server) managementPage(w http.ResponseWriter, r *http.Request, csrf, command, notice, message string) {
	nodes, err := h.nodeViews(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	h.render(w, "manage", page{Title: "Agent 管理", CSRF: csrf, Nodes: nodes, Command: command, Notice: notice, Message: message})
}

func (h *server) status(w http.ResponseWriter, r *http.Request, _ string) {
	nodes, err := h.nodeViews(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(nodes)
}

func (h *server) ipInfo(w http.ResponseWriter, r *http.Request, _ string) {
	ips := r.URL.Query()["ip"]
	if len(ips) > pageSize {
		ips = ips[:pageSize]
	}
	views, err := h.ipLookup.views(r.Context(), ips)
	if err != nil {
		internalError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(views)
}

func shellArgument(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (h *server) command(action, id, ticket string) string {
	return fmt.Sprintf(`(f=$(mktemp) && trap 'rm -f "$f"' EXIT && curl -fsS %s -o "$f" && { if [ "$(id -u)" -eq 0 ]; then set -- sh; else set -- sudo sh; fi; "$@" "$f" %s %s %s %s; })`,
		shellArgument(h.publicURL+"/install.sh"), action, shellArgument(h.publicURL), shellArgument(id), shellArgument(ticket))
}

func (h *server) add(w http.ResponseWriter, r *http.Request, csrf string) {
	name := strings.TrimSpace(r.PostForm.Get("name"))
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsAny(name, "\r\n\x00") {
		h.managementPage(w, r, csrf, "", "", "节点名称需要在 1 到 64 个字符之间")
		return
	}
	n, ticket, err := h.store.addNode(r.Context(), name, r.PostForm.Get("source") == "caddy", time.Now())
	if errors.Is(err, errName) {
		h.managementPage(w, r, csrf, "", "", "已有同名节点")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	h.showInstall(w, r, csrf, n, ticket)
}

func (h *server) renew(w http.ResponseWriter, r *http.Request, csrf string) {
	n, ticket, err := h.store.renew(r.Context(), r.PathValue("id"), time.Now())
	if errors.Is(err, errMissing) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	h.showInstall(w, r, csrf, n, ticket)
}

func (h *server) showInstall(w http.ResponseWriter, r *http.Request, csrf string, n node, ticket string) {
	action, notice := "install", "首次启用 API 会重启 sing-box。"
	if n.Caddy {
		action, notice = "install-caddy", "请先按 README 配置 naive-log 组和 /var/log/caddy-naive/access.json。隧道关闭后统计流量。"
	}
	h.managementPage(w, r, csrf, h.command(action, n.ID, ticket), "在 "+n.Name+" 上执行。令牌 30 分钟内有效。"+notice, "")
}

func (h *server) signRemoval(payload string) string {
	mac := hmac.New(sha256.New, h.signingKey)
	mac.Write([]byte("uninstall:" + payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (h *server) uninstall(w http.ResponseWriter, r *http.Request, csrf string) {
	now := time.Now()
	n, err := h.store.requestRemoval(r.Context(), r.PathValue("id"), now)
	if errors.Is(err, errMissing) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	payload := n.ID + "." + strconv.FormatInt(now.Add(time.Hour).Unix(), 10)
	ticket := payload + "." + h.signRemoval(payload)
	action := "uninstall"
	if n.Caddy {
		action = "uninstall-caddy"
	}
	h.managementPage(w, r, csrf, h.command(action, n.ID, ticket),
		"在 "+n.Name+" 上执行。命令 1 小时内有效，卸载成功后会删除该节点的全部记录。", "")
}

func (h *server) remove(w http.ResponseWriter, r *http.Request, _ string) {
	if err := h.store.remove(r.Context(), r.PathValue("id")); err != nil {
		internalError(w, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func readJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	limit := int64(256 << 10)
	if _, ok := value.(*wire.Report); ok {
		limit = 3 << 20
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	d := json.NewDecoder(r.Body)
	if err := d.Decode(value); err == nil && errors.Is(d.Decode(&json.RawMessage{}), io.EOF) {
		return true
	}
	http.Error(w, "invalid JSON", http.StatusBadRequest)
	return false
}

func validToken(s string) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && len(b) == 32
}

func (h *server) enroll(w http.ResponseWriter, r *http.Request) {
	var request wire.Enrollment
	if !readJSON(w, r, &request) {
		return
	}
	if !validToken(request.Ticket) || !validToken(request.AgentToken) || len(request.NodeID) != 24 || request.MonitorFrom <= 0 {
		http.Error(w, "invalid enrollment", http.StatusBadRequest)
		return
	}
	writeAPIResult(w, h.store.enroll(r.Context(), request, time.Now()))
}

func (h *server) report(w http.ResponseWriter, r *http.Request) {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !validToken(token) {
		writeAPIResult(w, errRejected)
		return
	}
	var report wire.Report
	if !readJSON(w, r, &report) {
		return
	}
	if len(report.Connections) > wire.BatchSize || (report.Active != nil && *report.Active < 0) {
		http.Error(w, "invalid report", http.StatusBadRequest)
		return
	}
	for i := range report.Connections {
		c := &report.Connections[i]
		if !c.NormalizeAndValidate() {
			http.Error(w, "invalid connection", http.StatusBadRequest)
			return
		}
	}
	err := h.store.report(r.Context(), token, report, time.Now())
	if err == nil && len(report.Connections) > 0 {
		ips := make([]string, len(report.Connections))
		for i, c := range report.Connections {
			ips[i] = c.SourceIP
		}
		h.ipLookup.enqueue(ips...)
	}
	writeAPIResult(w, err)
}

func (h *server) uninstallDone(w http.ResponseWriter, r *http.Request) {
	var request wire.Uninstall
	if !readJSON(w, r, &request) {
		return
	}
	fields := strings.Split(request.Ticket, ".")
	if len(fields) != 3 || fields[0] != request.NodeID || len(request.NodeID) != 24 {
		writeAPIResult(w, errRejected)
		return
	}
	expires, err := strconv.ParseInt(fields[1], 10, 64)
	signature := h.signRemoval(fields[0] + "." + fields[1])
	if err != nil || expires < time.Now().Unix() || !hmac.Equal([]byte(fields[2]), []byte(signature)) {
		writeAPIResult(w, errRejected)
		return
	}
	if request.VerifyOnly {
		var present bool
		err := h.store.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM nodes WHERE id = ?)", request.NodeID).Scan(&present)
		if err == nil && present {
			http.Error(w, "node still registered", http.StatusConflict)
			return
		}
		writeAPIResult(w, err)
		return
	}
	writeAPIResult(w, h.store.remove(r.Context(), request.NodeID))
}

func writeAPIResult(w http.ResponseWriter, err error) {
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errRejected):
		http.Error(w, "credential rejected", http.StatusUnauthorized)
	default:
		internalError(w, err)
	}
}

func internalError(w http.ResponseWriter, err error) {
	slog.Error("Hub request failed", "error", err)
	http.Error(w, "服务暂不可用", http.StatusInternalServerError)
}
