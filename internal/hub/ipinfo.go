package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/wire"
)

const (
	ipQueueSize       = 256
	ipFailureCooldown = 10 * time.Minute
	ipMaxMemCache     = 2048
	ipLookupInterval  = 500 * time.Millisecond
	ipResponseLimit   = 32 << 10
)

var knownChineseASN = map[int]string{
	// 中国电信
	4134:   "中国电信",
	4809:   "中国电信",
	4811:   "中国电信",
	4812:   "中国电信",
	4813:   "中国电信",
	4816:   "中国电信",
	4847:   "中国电信",
	23724:  "中国电信",
	58461:  "中国电信",
	58466:  "中国电信",
	134764: "中国电信",
	134770: "中国电信",
	134774: "中国电信",
	// 中国联通
	4808:  "中国联通",
	4837:  "中国联通",
	9929:  "中国联通",
	10099: "中国联通",
	17621: "中国联通",
	17622: "中国联通",
	17623: "中国联通",
	17816: "中国联通",
	// 中国移动
	9394:  "中国移动",
	9808:  "中国移动",
	24138: "中国移动",
	24400: "中国移动",
	24444: "中国移动",
	24445: "中国移动",
	24547: "中国移动",
	38019: "中国移动",
	56040: "中国移动",
	56041: "中国移动",
	56042: "中国移动",
	56044: "中国移动",
	56046: "中国移动",
	56047: "中国移动",
	56048: "中国移动",
	58453: "中国移动",
	// 中国广电 / 教育网 / 科技网
	7641:  "中国广电",
	4538:  "中国教育网",
	23910: "中国教育网",
	23911: "中国教育网",
	7497:  "中国科技网",
	// 主流云厂商
	37963:  "阿里云",
	45102:  "阿里云",
	45090:  "腾讯云",
	132203: "腾讯云",
	136907: "华为云",
}

type ispKeywordRule struct {
	name     string
	keywords []string
}

var chineseISPRules = []ispKeywordRule{
	{
		name: "中国电信",
		keywords: []string{
			"中国电信", "china telecom", "chinatelecom", "china telecommunications",
			"chinanet", "china networks inter-exchange", "bjtelecom", "ctnet", "189.cn",
		},
	},
	{
		name: "中国联通",
		keywords: []string{
			"中国联通", "china unicom", "chinaunicom", "china169",
			"cncgroup", "china netcom", "10010.com",
		},
	},
	{
		name: "中国移动",
		keywords: []string{
			"中国移动", "china mobile", "chinamobile", "cmnet",
			"china tietong", "china railcom", "10086.cn",
		},
	},
	{
		name: "中国广电",
		keywords: []string{
			"中国广电", "china broadcasting network", "china broadnet", "cbnet.com.cn",
		},
	},
	{
		name: "中国教育网",
		keywords: []string{
			"中国教育网", "教育网", "cernet", "china education and research network",
		},
	},
	{
		name: "中国科技网",
		keywords: []string{
			"中国科技网", "cstnet", "china science and technology network",
		},
	},
	{
		name: "长城宽带",
		keywords: []string{
			"长城宽带", "鹏博士", "great wall broadband", "dr.peng", "gwbn",
		},
	},
	{
		name: "阿里云",
		keywords: []string{
			"阿里云", "aliyun", "alibaba cloud", "alibaba us technology", "alibaba (china)",
		},
	},
	{
		name: "腾讯云",
		keywords: []string{
			"腾讯云", "tencent cloud", "shenzhen tencent computer", "tencent.com",
		},
	},
	{
		name: "华为云",
		keywords: []string{
			"华为云", "huawei cloud",
		},
	},
}

var (
	cgnatPrefix      = netip.MustParsePrefix("100.64.0.0/10")
	reservedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("2001:db8::/32"),
	}
)

type ipInfoView struct {
	Location string `json:"location"`
	ISP      string `json:"isp"`
	Pending  bool   `json:"pending"`
}

type ipProvider func(ctx context.Context, client *http.Client, ip string) (ipInfo, error)

type ipResolver struct {
	store       *store
	client      *http.Client
	providers   []ipProvider
	cnISP       ipProvider
	queue       chan string
	minInterval time.Duration
	now         func() time.Time

	mu       sync.Mutex
	running  bool
	inflight map[string]struct{}
	fresh    map[string]time.Time
	failed   map[string]time.Time
}

func newIPResolver(s *store) *ipResolver {
	ip9 := ip9Provider("https://ip9.com.cn/get")
	return &ipResolver{
		store:       s,
		client:      &http.Client{Timeout: 5 * time.Second},
		providers:   []ipProvider{ipWhoisProvider("https://ipwho.is"), ipSBProvider("https://api.ip.sb/geoip"), ip9},
		cnISP:       ip9,
		queue:       make(chan string, ipQueueSize),
		minInterval: ipLookupInterval,
		now:         time.Now,
		inflight:    make(map[string]struct{}),
		fresh:       make(map[string]time.Time),
		failed:      make(map[string]time.Time),
	}
}

func (r *ipResolver) start(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	r.mu.Lock()
	r.running = true
	r.mu.Unlock()
	go func() {
		defer close(done)
		defer func() {
			r.mu.Lock()
			r.running = false
			clear(r.inflight)
			r.mu.Unlock()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case ip := <-r.queue:
				fetched := r.process(ctx, ip)
				if fetched && r.minInterval > 0 {
					timer := time.NewTimer(r.minInterval)
					select {
					case <-ctx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}
		}
	}()
	return done
}

func (r *ipResolver) enqueue(ips ...string) {
	now := r.now()
	for _, raw := range ips {
		ip := wire.NormalizeIP(raw)
		if ip == "" {
			continue
		}
		if _, special := specialIPLocation(ip); special {
			continue
		}
		r.mu.Lock()
		if !r.running {
			r.mu.Unlock()
			return
		}
		if _, busy := r.inflight[ip]; busy {
			r.mu.Unlock()
			continue
		}
		if freshUntil, ok := r.fresh[ip]; ok && now.Before(freshUntil) {
			r.mu.Unlock()
			continue
		}
		if retryAt, bad := r.failed[ip]; bad && now.Before(retryAt) {
			r.mu.Unlock()
			continue
		}
		select {
		case r.queue <- ip:
			r.inflight[ip] = struct{}{}
		default:
		}
		r.mu.Unlock()
	}
}

func (r *ipResolver) isPending(ip string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.running {
		return false
	}
	_, ok := r.inflight[ip]
	return ok
}

func (r *ipResolver) process(ctx context.Context, ip string) bool {
	defer func() {
		r.mu.Lock()
		delete(r.inflight, ip)
		r.mu.Unlock()
	}()
	cached, err := r.store.getIPInfos(ctx, []string{ip})
	if err == nil {
		if existing, ok := cached[ip]; ok && !existing.empty() && !looksLikeStreetAddress(existing.ISP) {
			expiresAt := time.UnixMilli(existing.UpdatedAt).Add(ipInfoTTL)
			if r.now().Before(expiresAt) {
				r.recordFresh(ip, expiresAt)
				return false
			}
		}
	}
	var lastErr error
	for _, provider := range r.providers {
		if ctx.Err() != nil {
			return false
		}
		info, err := provider(ctx, r.client, ip)
		if err != nil {
			lastErr = err
			continue
		}
		info = sanitizeIPInfo(info)
		if info.empty() {
			lastErr = errors.New("empty ip info response")
			continue
		}
		info = r.refineChineseISP(ctx, ip, info)
		now := r.now()
		info.UpdatedAt = now.UnixMilli()
		if err := r.store.saveIPInfo(ctx, ip, info); err != nil && ctx.Err() == nil {
			slog.Error("save ip info", "ip", ip, "error", err)
		}
		r.recordFresh(ip, now.Add(ipInfoTTL))
		return true
	}
	if ctx.Err() == nil {
		r.recordFailure(ip, r.now())
		slog.Debug("ip lookup failed", "ip", ip, "error", lastErr)
	}
	return true
}

func (r *ipResolver) recordFresh(ip string, until time.Time) {
	now := r.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.failed, ip)
	if len(r.fresh) >= ipMaxMemCache {
		for k, exp := range r.fresh {
			if !now.Before(exp) {
				delete(r.fresh, k)
			}
		}
		if len(r.fresh) >= ipMaxMemCache {
			clear(r.fresh)
		}
	}
	r.fresh[ip] = until
}

func (r *ipResolver) recordFailure(ip string, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.failed) >= ipMaxMemCache {
		for k, until := range r.failed {
			if !now.Before(until) {
				delete(r.failed, k)
			}
		}
		if len(r.failed) >= ipMaxMemCache {
			clear(r.failed)
		}
	}
	r.failed[ip] = now.Add(ipFailureCooldown)
}

func (r *ipResolver) applySources(rows []rankRow) {
	nowMs := r.now().UnixMilli()
	var toFetch []string
	for i := range rows {
		if loc, special := specialIPLocation(rows[i].Label); special {
			rows[i].Location = loc
			rows[i].ISP = ""
			rows[i].Pending = false
			continue
		}
		rows[i].Location, rows[i].ISP = formatIPInfo(rows[i].Info)
		hasInfo := rows[i].Location != "" || rows[i].ISP != ""
		stale := rows[i].Info.UpdatedAt == 0 ||
			nowMs-rows[i].Info.UpdatedAt >= ipInfoTTL.Milliseconds() ||
			looksLikeStreetAddress(rows[i].Info.ISP)
		if !hasInfo || stale {
			toFetch = append(toFetch, rows[i].Label)
		}
	}
	if len(toFetch) > 0 {
		r.enqueue(toFetch...)
	}
	for i := range rows {
		if rows[i].Location == "" && rows[i].ISP == "" {
			rows[i].Pending = r.isPending(rows[i].Label)
		}
	}
}

func (r *ipResolver) views(ctx context.Context, ips []string) (map[string]ipInfoView, error) {
	result := make(map[string]ipInfoView, len(ips))
	publicIPs := make([]string, 0, len(ips))
	seen := make(map[string]struct{}, len(ips))
	for _, raw := range ips {
		ip := wire.NormalizeIP(raw)
		if ip == "" {
			continue
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		if loc, special := specialIPLocation(ip); special {
			result[ip] = ipInfoView{Location: loc}
			continue
		}
		publicIPs = append(publicIPs, ip)
	}
	cached, err := r.store.getIPInfos(ctx, publicIPs)
	if err != nil {
		return nil, err
	}
	for _, ip := range publicIPs {
		loc, isp := formatIPInfo(cached[ip])
		view := ipInfoView{Location: loc, ISP: isp}
		if loc == "" && isp == "" {
			view.Pending = r.isPending(ip)
		}
		result[ip] = view
	}
	return result, nil
}

func (info ipInfo) empty() bool {
	return info.Country == "" && info.Region == "" && info.City == "" && info.ISP == "" && info.ASN <= 0
}

func specialIPLocation(ip string) (string, bool) {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return "", true
	}
	addr = addr.Unmap()
	switch {
	case addr.IsLoopback():
		return "本机回环", true
	case addr.IsPrivate():
		return "内网地址", true
	case addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast():
		return "链路本地", true
	case addr.IsMulticast():
		return "组播地址", true
	case addr.IsUnspecified():
		return "未指定地址", true
	case cgnatPrefix.Contains(addr):
		return "共享地址 (CGNAT)", true
	}
	for _, prefix := range reservedPrefixes {
		if prefix.Contains(addr) {
			return "保留地址", true
		}
	}
	return "", false
}

func formatIPInfo(info ipInfo) (location, isp string) {
	parts := make([]string, 0, 3)
	for _, raw := range []string{info.Country, info.Region, info.City} {
		part := cleanText(raw)
		if part == "" {
			continue
		}
		dup := false
		for _, existing := range parts {
			if samePlace(existing, part) {
				dup = true
				break
			}
		}
		if !dup {
			parts = append(parts, part)
		}
	}
	location = strings.Join(parts, " ")

	name := cleanText(info.ISP)
	if canonical, ok := normalizeISP(info.ASN, name); ok {
		name = canonical
	}
	if info.ASN > 0 {
		asn := fmt.Sprintf("AS%d", info.ASN)
		switch {
		case name == "":
			isp = asn
		case strings.Contains(strings.ToUpper(name), asn):
			isp = name
		default:
			isp = name + " · " + asn
		}
	} else {
		isp = name
	}
	return location, isp
}

func (r *ipResolver) refineChineseISP(ctx context.Context, ip string, info ipInfo) ipInfo {
	if !isChinaMainland(info.Country) {
		return info
	}
	if canonical, ok := normalizeISP(info.ASN, info.ISP); ok {
		info.ISP = canonical
		return info
	}
	if r.cnISP == nil || ctx.Err() != nil {
		return info
	}
	cn, err := r.cnISP(ctx, r.client, ip)
	if err != nil {
		return info
	}
	cnISP := cleanCNISP(cn.ISP)
	if cnISP != "" {
		info.ISP = cnISP
	}
	return info
}

func isChinaMainland(country string) bool {
	c := strings.TrimSpace(country)
	return c == "中国" || strings.EqualFold(c, "China")
}

func normalizeISP(asn int, hints ...string) (string, bool) {
	if name, ok := knownChineseASN[asn]; ok {
		return name, true
	}
	for _, hint := range hints {
		if name, ok := matchChineseISP(hint); ok {
			return name, true
		}
	}
	return "", false
}

func matchChineseISP(s string) (string, bool) {
	lower := strings.ToLower(cleanText(s))
	if lower == "" {
		return "", false
	}
	for _, rule := range chineseISPRules {
		for _, kw := range rule.keywords {
			if strings.Contains(lower, kw) {
				return rule.name, true
			}
		}
	}
	return "", false
}

func pickISPName(asn int, primary, fallback string, hints ...string) string {
	all := make([]string, 0, 2+len(hints))
	all = append(all, primary, fallback)
	all = append(all, hints...)
	if canonical, ok := normalizeISP(asn, all...); ok {
		return canonical
	}
	p := cleanText(primary)
	f := cleanText(fallback)
	if p == "" || (looksLikeStreetAddress(p) && f != "") {
		return f
	}
	return p
}

func looksLikeStreetAddress(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	if lower == "" {
		return false
	}
	if strings.HasPrefix(lower, "no.") || strings.HasPrefix(lower, "no ") {
		return true
	}
	return strings.Contains(lower, " street") || strings.Contains(lower, " road")
}

func cleanCNISP(s string) string {
	s = cleanText(s)
	if s == "" {
		return ""
	}
	if canonical, ok := matchChineseISP(s); ok {
		return canonical
	}
	s = strings.TrimSuffix(s, "/DNS")
	return strings.TrimSpace(s)
}

func samePlace(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	for _, suffix := range []string{"市", "特别行政区"} {
		if trimmed := strings.TrimSuffix(a, suffix); trimmed != a && trimmed != "" && strings.EqualFold(trimmed, b) {
			return true
		}
		if trimmed := strings.TrimSuffix(b, suffix); trimmed != b && trimmed != "" && strings.EqualFold(a, trimmed) {
			return true
		}
	}
	return false
}

func sanitizeIPInfo(info ipInfo) ipInfo {
	if info.ASN < 0 {
		info.ASN = 0
	}
	info.Country = cleanText(info.Country)
	info.Region = cleanText(info.Region)
	info.City = cleanText(info.City)
	info.ISP = cleanText(info.ISP)
	return info
}

func cleanText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > 128 {
		return string(runes[:128])
	}
	return s
}

type flexASN int

func (a *flexASN) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" || s == `""` {
		*a = 0
		return nil
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n > 0 {
			*a = flexASN(n)
		}
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		*a = 0
		return nil
	}
	text = strings.TrimSpace(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(text)), "AS"))
	if i := strings.IndexFunc(text, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		text = text[:i]
	}
	if n, err := strconv.Atoi(text); err == nil && n > 0 {
		*a = flexASN(n)
	}
	return nil
}

func ipWhoisProvider(baseURL string) ipProvider {
	base := strings.TrimRight(baseURL, "/")
	return func(ctx context.Context, client *http.Client, ip string) (ipInfo, error) {
		var payload struct {
			Success    bool   `json:"success"`
			Country    string `json:"country"`
			Region     string `json:"region"`
			City       string `json:"city"`
			Connection struct {
				ASN    flexASN `json:"asn"`
				Org    string  `json:"org"`
				ISP    string  `json:"isp"`
				Domain string  `json:"domain"`
			} `json:"connection"`
		}
		if err := fetchJSON(ctx, client, base+"/"+ip+"?lang=zh-CN", &payload); err != nil {
			return ipInfo{}, err
		}
		if !payload.Success {
			return ipInfo{}, errors.New("ipwho.is lookup unsuccessful")
		}
		asn := int(payload.Connection.ASN)
		isp := pickISPName(asn, payload.Connection.ISP, payload.Connection.Org, payload.Connection.Domain)
		return ipInfo{
			Country: payload.Country,
			Region:  payload.Region,
			City:    payload.City,
			ISP:     isp,
			ASN:     asn,
		}, nil
	}
}

func ipSBProvider(baseURL string) ipProvider {
	base := strings.TrimRight(baseURL, "/")
	return func(ctx context.Context, client *http.Client, ip string) (ipInfo, error) {
		var payload struct {
			Country         string  `json:"country"`
			Region          string  `json:"region"`
			City            string  `json:"city"`
			ISP             string  `json:"isp"`
			Organization    string  `json:"organization"`
			ASN             flexASN `json:"asn"`
			ASNOrganization string  `json:"asn_organization"`
		}
		if err := fetchJSON(ctx, client, base+"/"+ip, &payload); err != nil {
			return ipInfo{}, err
		}
		asn := int(payload.ASN)
		fallback := strings.TrimSpace(payload.ASNOrganization)
		if fallback == "" {
			fallback = strings.TrimSpace(payload.Organization)
		}
		isp := pickISPName(asn, payload.ISP, fallback, payload.Organization)
		return ipInfo{
			Country: payload.Country,
			Region:  payload.Region,
			City:    payload.City,
			ISP:     isp,
			ASN:     asn,
		}, nil
	}
}

func ip9Provider(baseURL string) ipProvider {
	base := strings.TrimRight(baseURL, "/")
	return func(ctx context.Context, client *http.Client, ip string) (ipInfo, error) {
		var payload struct {
			Ret  int `json:"ret"`
			Data struct {
				Country string `json:"country"`
				Prov    string `json:"prov"`
				City    string `json:"city"`
				ISP     string `json:"isp"`
			} `json:"data"`
		}
		if err := fetchJSON(ctx, client, base+"?ip="+ip, &payload); err != nil {
			return ipInfo{}, err
		}
		if payload.Ret != 200 {
			return ipInfo{}, fmt.Errorf("ip9 ret %d", payload.Ret)
		}
		return ipInfo{
			Country: payload.Data.Country,
			Region:  payload.Data.Prov,
			City:    payload.Data.City,
			ISP:     cleanCNISP(payload.Data.ISP),
		}, nil
	}
}

func fetchJSON(ctx context.Context, client *http.Client, rawURL string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "sing-box-monitor")
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, ipResponseLimit)).Decode(out)
}
