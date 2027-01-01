package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/singbox"
	"github.com/haoqianwei/sing-box-monitor/internal/wire"
	"golang.org/x/sys/unix"
)

const (
	agentName  = "sing-box-monitor"
	lockDir    = "/run/" + agentName
	stateFile  = "/etc/" + agentName + "/agent.json"
	binaryFile = "/usr/local/lib/" + agentName + "/" + agentName
	agentUnit  = agentName + ".service"
	unitFile   = "/etc/systemd/system/" + agentUnit
)

const agentService = `[Unit]
Description=sing-box-monitor Agent
Wants=network-online.target
After=network-online.target ` + coreUnit + ` caddy.service

[Service]
Type=simple
DynamicUser=yes
LoadCredential=agent.json:` + stateFile + `
ExecStart=` + binaryFile + ` agent run --config %d/agent.json
Restart=on-failure
RestartSec=5s
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
`

type state struct {
	wire.AgentConfig
	Core          layout `json:"core"`
	OwnedFragment []byte `json:"owned_fragment,omitempty"`
	Enrolled      bool   `json:"enrolled"`
	Installed     bool   `json:"installed"`
	Uninstalling  bool   `json:"uninstalling"`
}

func Run(ctx context.Context, action, rawHub, nodeID, ticket string) error {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		return errors.New("installer requires root on Linux with systemd")
	}
	hub, err := wire.HubURL(rawHub)
	if err != nil {
		return err
	}
	if len(nodeID) != 24 || ticket == "" {
		return errors.New("use the full command from the Hub")
	}
	if err := os.MkdirAll(lockDir, 0700); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(lockDir, "install.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return errors.New("another Agent install or removal is running")
	}
	s, err := load()
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s, err = resume(s, action, hub, nodeID)
	if err != nil {
		return err
	}
	if action == "uninstall" {
		if s == nil {
			request := wire.Uninstall{NodeID: nodeID, Ticket: ticket, VerifyOnly: true}
			if _, err := wire.PostJSON(ctx, client(), hub+"/api/v1/uninstall", "", request); err != nil {
				return fmt.Errorf("no matching local Agent; use force removal if its machine is unavailable: %w", err)
			}
			fmt.Println("Agent was already removed.")
			return nil
		}
		return uninstall(ctx, s, ticket)
	}
	if s == nil {
		s, err = prepare(ctx, hub, nodeID)
		if err != nil {
			return err
		}
		if err := s.save(); err != nil {
			return err
		}
	} else if s.Caddy && !s.Installed && !s.Uninstalling {
		if err := checkCaddyLog(wire.CaddyLogPath); err != nil {
			return err
		}
	}
	return install(ctx, s, ticket)
}

func resume(s *state, action, hub, nodeID string) (*state, error) {
	if s == nil || (s.HubURL == hub && s.NodeID == nodeID) {
		// A retry must keep the original token if the enrollment response was lost.
		return s, nil
	}
	if action == "install" && s.HubURL == hub && !s.Enrolled && !s.Installed && !s.Uninstalling {
		// The Hub may have recreated an unregistered node. Prepare a fresh identity.
		return nil, nil
	}
	return nil, errors.New("local Agent belongs to a different node or Hub")
}

// The installer runs as root, but the service reads the log as a dynamic user.
func checkCaddyLog(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0004 == 0 {
		return fmt.Errorf("expected a regular file readable by other users: %s", path)
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	if dir.Mode().Perm()&0001 == 0 {
		return fmt.Errorf("other users cannot traverse %s", filepath.Dir(path))
	}
	return nil
}

func load() (*state, error) {
	b, err := os.ReadFile(stateFile)
	if err != nil {
		return nil, err
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("read local Agent identity: %w", err)
	}
	return &s, nil
}

func (s *state) save() error {
	if err := os.MkdirAll(filepath.Dir(stateFile), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(stateFile, b, 0600, 0, 0)
}

func detectSources(ctx context.Context, logPath string) (native, caddy bool, err error) {
	// is-active exits 3 for an inactive unit and 4 for a missing unit.
	err = exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", coreUnit).Run()
	native = err == nil
	if err != nil {
		var status *exec.ExitError
		if !errors.As(err, &status) || (status.ExitCode() != 3 && status.ExitCode() != 4) {
			return false, false, fmt.Errorf("check %s via systemctl: %w", coreUnit, err)
		}
	}
	err = checkCaddyLog(logPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, false, err
	}
	caddy = err == nil
	if !native && !caddy {
		return false, false, fmt.Errorf("no monitor source: start %s or configure Caddy access logging at %s", coreUnit, logPath)
	}
	return native, caddy, nil
}

func prepare(ctx context.Context, hub, nodeID string) (*state, error) {
	native, caddy, err := detectSources(ctx, wire.CaddyLogPath)
	if err != nil {
		return nil, err
	}
	s := &state{AgentConfig: wire.AgentConfig{NodeID: nodeID, HubURL: hub, AgentToken: wire.Token(32),
		MonitorFrom: time.Now().UnixMilli(), Caddy: caddy}}
	if !native {
		return s, nil
	}
	s.Core, err = discover(ctx)
	if err != nil {
		return nil, err
	}
	s.APIAddress, s.APISecret, err = s.Core.existingAPI(ctx)
	if err != nil {
		return nil, err
	}
	if s.APIAddress == "" {
		if _, err := os.Lstat(s.fragmentPath()); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return nil, err
			}
			return nil, errors.New("existing monitor fragment has no matching local installation state")
		}
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			return nil, err
		}
		port := uint16(listener.Addr().(*net.TCPAddr).Port)
		_ = listener.Close()
		s.APIAddress = net.JoinHostPort("127.0.0.1", fmt.Sprint(port))
		s.APISecret = wire.Token(32)
		s.OwnedFragment, err = json.MarshalIndent(coreOptions{Services: []apiOptions{{
			Type: "api", Tag: "sing-box-monitor", Listen: "127.0.0.1", Port: port, Secret: s.APISecret,
		}}}, "", "  ")
		if err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *state) fragmentPath() string {
	return filepath.Join(s.Core.Directory, fragmentName)
}

func (s *state) ownedFragmentExists() (bool, error) {
	info, err := os.Lstat(s.fragmentPath())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("monitor API fragment is no longer a regular file")
	}
	b, err := os.ReadFile(s.fragmentPath())
	if err != nil {
		return false, err
	}
	if string(b) != string(s.OwnedFragment) {
		return false, errors.New("monitor API fragment changed since installation; inspect it before continuing")
	}
	return true, nil
}

func (s *state) enableAPI(ctx context.Context) error {
	if len(s.OwnedFragment) == 0 {
		return probeAPI(ctx, s, 5*time.Second)
	}
	exists, err := s.ownedFragmentExists()
	if err != nil {
		return err
	}
	if exists && probeAPI(ctx, s, 2*time.Second) == nil {
		return nil
	}
	if err := s.Core.check(ctx, s.OwnedFragment); err != nil {
		return err
	}
	if !exists {
		if err := writeFile(s.fragmentPath(), s.OwnedFragment, 0600, s.Core.UID, s.Core.GID); err != nil {
			return err
		}
	}
	fmt.Println("Restarting sing-box to enable its local monitoring API.")
	if err = systemctl(ctx, "restart", coreUnit); err == nil {
		err = probeAPI(ctx, s, 12*time.Second)
	}
	if err != nil {
		undo, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		return errors.Join(err, s.disableAPI(undo, true))
	}
	return nil
}

func (s *state) disableAPI(ctx context.Context, restoreCore bool) error {
	if len(s.OwnedFragment) == 0 {
		return nil
	}
	exists, err := s.ownedFragmentExists()
	if err != nil || !exists {
		return err
	}
	if err := s.Core.check(ctx, nil); err != nil {
		return err
	}
	out, err := command(ctx, "systemctl", "show", "--property=ActiveState", "--value", coreUnit)
	if err != nil {
		return err
	}
	if err := os.Remove(s.fragmentPath()); err != nil {
		return err
	}
	if restoreCore || strings.TrimSpace(string(out)) == "active" {
		fmt.Println("Restarting sing-box after removing the monitoring API fragment.")
		if err := systemctl(ctx, "restart", coreUnit); err != nil {
			if restoreCore {
				return err
			}
			undo, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			defer cancel()
			writeErr := writeFile(s.fragmentPath(), s.OwnedFragment, 0600, s.Core.UID, s.Core.GID)
			return errors.Join(err, writeErr, systemctl(undo, "restart", coreUnit))
		}
	}
	return nil
}

func probeAPI(ctx context.Context, s *state, timeout time.Duration) error {
	probe, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	for {
		request, stop := context.WithTimeout(probe, time.Second)
		last = singbox.Probe(request, s.APIAddress, s.APISecret)
		stop()
		if last == nil {
			return nil
		}
		select {
		case <-probe.Done():
			return fmt.Errorf("verify local monitoring API: %w", last)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func client() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func install(ctx context.Context, s *state, ticket string) error {
	if s.Uninstalling {
		return errors.New("this Agent is pending removal; run its uninstall command again")
	}
	if s.Installed {
		fmt.Println("Agent is already installed for this node.")
		return nil
	}
	if !s.Enrolled {
		request := wire.Enrollment{NodeID: s.NodeID, Ticket: ticket, AgentToken: s.AgentToken, MonitorFrom: s.MonitorFrom}
		if _, err := wire.PostJSON(ctx, client(), s.HubURL+"/api/v1/enroll", "", request); err != nil {
			return fmt.Errorf("enroll Agent: %w", err)
		}
		s.Enrolled = true
		if err := s.save(); err != nil {
			return err
		}
	}
	if s.APIAddress != "" {
		if err := s.enableAPI(ctx); err != nil {
			return err
		}
	}
	if err := installService(ctx); err != nil {
		undo, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		return errors.Join(err, removeService(undo), s.disableAPI(undo, false))
	}
	s.Installed = true
	if err := s.save(); err != nil {
		return err
	}
	fmt.Println("Agent installed. Its status will update after the first report.")
	return nil
}

func installService(ctx context.Context) error {
	if err := os.MkdirAll(filepath.Dir(binaryFile), 0755); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	input, err := os.Open(self)
	if err != nil {
		return err
	}
	defer input.Close()
	if err := writeAtomic(binaryFile, input, 0755, 0, 0); err != nil {
		return err
	}
	if err := writeFile(unitFile, []byte(agentService), 0644, 0, 0); err != nil {
		return err
	}
	if err := systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	return systemctl(ctx, "enable", "--now", agentUnit)
}

func removeService(ctx context.Context) error {
	_, err := os.Stat(unitFile)
	if err == nil {
		if err := systemctl(ctx, "disable", "--now", agentUnit); err != nil {
			return err
		}
		if err := os.Remove(unitFile); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := os.Remove(binaryFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func uninstall(ctx context.Context, s *state, ticket string) error {
	request := wire.Uninstall{NodeID: s.NodeID, Ticket: ticket, VerifyOnly: true}
	code, err := wire.PostJSON(ctx, client(), s.HubURL+"/api/v1/uninstall", "", request)
	if err != nil && code != http.StatusConflict {
		return fmt.Errorf("verify removal with Hub: %w", err)
	}
	s.Uninstalling = true
	if err := s.save(); err != nil {
		return err
	}
	if err := removeService(ctx); err != nil {
		return err
	}
	if err := s.disableAPI(ctx, false); err != nil {
		return err
	}
	request.VerifyOnly = false
	if _, err := wire.PostJSON(ctx, client(), s.HubURL+"/api/v1/uninstall", "", request); err != nil {
		return fmt.Errorf("confirm removal with Hub (run the same command again): %w", err)
	}
	if err := os.Remove(stateFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Println("Agent removed. Hub deleted this node and its connection history.")
	return nil
}

func writeFile(path string, data []byte, mode os.FileMode, uid, gid int) error {
	return writeAtomic(path, bytes.NewReader(data), mode, uid, gid)
}

func writeAtomic(path string, input io.Reader, mode os.FileMode, uid, gid int) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sbm-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := io.Copy(tmp, input); err != nil {
		return err
	}
	if err := tmp.Chown(uid, gid); err != nil {
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
