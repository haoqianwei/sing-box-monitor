package wire

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

const (
	BatchSize = 200
	QueueSize = 4096

	CaddyLogPath = "/run/caddy-log/access.log"
)

type Enrollment struct {
	NodeID      string `json:"node_id"`
	Ticket      string `json:"ticket"`
	AgentToken  string `json:"agent_token"`
	MonitorFrom int64  `json:"monitor_from"`
}

type Report struct {
	StreamOK    bool         `json:"stream_ok"`
	Active      *int         `json:"active"`
	Dropped     uint64       `json:"dropped"`
	Connections []Connection `json:"connections"`
}

type Connection struct {
	ID          string `json:"id"`
	StartedAt   int64  `json:"started_at"`
	SourceIP    string `json:"source_ip"`
	Inbound     string `json:"inbound"`
	Destination string `json:"destination"`
	Domain      string `json:"domain,omitempty"`
	User        string `json:"user,omitempty"`
	Upload      int64  `json:"upload,omitempty"`
	Download    int64  `json:"download,omitempty"`
	ClosedAt    int64  `json:"closed_at,omitempty"`
	ObservedAt  int64  `json:"observed_at,omitempty"`
}

// NormalizeAndValidate canonicalizes the source endpoint and checks report fields.
func (c *Connection) NormalizeAndValidate() bool {
	c.SourceIP = NormalizeIP(c.SourceIP)
	return c.ID != "" && len(c.ID) <= 100 && c.StartedAt > 0 && c.SourceIP != "" &&
		c.Upload >= 0 && c.Download >= 0 && c.ClosedAt >= 0 && c.ObservedAt >= 0 &&
		len(c.User) <= 512 && len(c.Inbound) <= 160 && len(c.Destination) <= 512 && len(c.Domain) <= 512
}

type Uninstall struct {
	NodeID     string `json:"node_id"`
	Ticket     string `json:"ticket"`
	VerifyOnly bool   `json:"verify_only,omitempty"`
}

type AgentConfig struct {
	NodeID      string `json:"node_id"`
	HubURL      string `json:"hub_url"`
	AgentToken  string `json:"agent_token"`
	MonitorFrom int64  `json:"monitor_from"`
	Caddy       bool   `json:"caddy,omitempty"`
	APIAddress  string `json:"api_address"`
	APISecret   string `json:"api_secret"`
}

func Token(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func Hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func NormalizeIP(s string) string {
	addr, err := netip.ParseAddr(s)
	if err != nil {
		endpoint, err := netip.ParseAddrPort(s)
		if err != nil {
			return ""
		}
		addr = endpoint.Addr()
	}
	return addr.WithZone("").Unmap().String()
}

func HubURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") || strings.ContainsAny(raw, "'\"\r\n<>") {
		return "", fmt.Errorf("invalid Hub URL")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (ip.IsLoopback() || u.Hostname() == "localhost")) {
		return "", fmt.Errorf("Hub URL must use HTTPS, except on loopback")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

// PostJSON deliberately ignores redirects so Agent credentials are only sent to its configured Hub.
func PostJSON(ctx context.Context, client *http.Client, addr, token string, body any) (int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addr, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return res.StatusCode, fmt.Errorf("Hub returned HTTP %d", res.StatusCode)
	}
	return res.StatusCode, nil
}
