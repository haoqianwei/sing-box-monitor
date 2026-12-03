package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/haoqianwei/sing-box-monitor/internal/singbox"
)

const (
	coreUnit     = "sing-box.service"
	fragmentName = "99-sing-box-monitor.json"
)

type layout struct {
	Binary, Directory, WorkingDir string
	UID, GID                      int
}

type apiOptions struct {
	Type      string `json:"type"`
	Tag       string `json:"tag"`
	Listen    string `json:"listen"`
	Port      uint16 `json:"listen_port"`
	Secret    string `json:"secret"`
	Dashboard bool   `json:"dashboard"`
	TLS       struct {
		Enabled bool `json:"enabled"`
	} `json:"tls,omitzero"`
}

type coreOptions struct {
	Services []apiOptions `json:"services"`
}

func command(ctx context.Context, executable string, args ...string) ([]byte, error) {
	out, err := exec.CommandContext(ctx, executable, args...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", filepath.Base(executable), strings.TrimSpace(string(out)), err)
	}
	return out, nil
}

func systemctl(ctx context.Context, args ...string) error {
	_, err := command(ctx, "systemctl", args...)
	return err
}

func discover(ctx context.Context) (layout, error) {
	var result layout
	out, err := command(ctx, "systemctl", "show", "--property=MainPID", "--value", coreUnit)
	if err != nil {
		return result, err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		return result, errors.New("sing-box.service must be running for installation")
	}
	proc := filepath.Join("/proc", strconv.Itoa(pid))
	cmdline, err := os.ReadFile(filepath.Join(proc, "cmdline"))
	if err != nil {
		return result, err
	}
	result.Binary, err = os.Readlink(filepath.Join(proc, "exe"))
	if err != nil {
		return result, err
	}
	result.WorkingDir, err = os.Readlink(filepath.Join(proc, "cwd"))
	if err != nil {
		return result, err
	}
	result.Directory, err = configDirectory(strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00"), result.WorkingDir)
	if err != nil {
		return result, err
	}
	status, err := os.ReadFile(filepath.Join(proc, "status"))
	if err != nil {
		return result, err
	}
	result.UID, err = processID(string(status), "Uid:")
	if err != nil {
		return result, err
	}
	result.GID, err = processID(string(status), "Gid:")
	return result, err
}

func processID(status, name string) (int, error) {
	for line := range strings.SplitSeq(status, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[0] == name {
			return strconv.Atoi(fields[2])
		}
	}
	return 0, fmt.Errorf("cannot read %s for sing-box", name)
}

func configDirectory(args []string, working string) (string, error) {
	var directory string
	for i := 1; i < len(args); i++ {
		flag, value, explicit := strings.Cut(args[i], "=")
		switch flag {
		case "-c", "--config":
			return "", errors.New("installer requires one sing-box configuration directory (-C)")
		case "-C", "--config-directory":
			if !explicit && i+1 < len(args) {
				i++
				value = args[i]
			}
			if value == "" || directory != "" {
				return "", errors.New("installer requires one sing-box configuration directory (-C)")
			}
			directory = value
		}
	}
	if directory == "" {
		return "", errors.New("sing-box was not started with -C")
	}
	if !filepath.IsAbs(directory) {
		directory = filepath.Join(working, directory)
	}
	return filepath.Clean(directory), nil
}

func (l layout) existingAPI(ctx context.Context) (address, secret string, err error) {
	workspace, err := os.MkdirTemp("", "sbm-merge-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(workspace)
	target := filepath.Join(workspace, "merged.json")
	if _, err := command(ctx, l.Binary, "merge", target, "-D", l.WorkingDir, "-C", l.Directory); err != nil {
		return "", "", err
	}
	b, err := os.ReadFile(target)
	if err != nil {
		return "", "", err
	}
	var config coreOptions
	if err := json.Unmarshal(b, &config); err != nil {
		return "", "", err
	}
	for _, service := range config.Services {
		if service.Type != "api" || service.Port == 0 || service.TLS.Enabled {
			continue
		}
		host := service.Listen
		if host == "" {
			host = "127.0.0.1"
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !ip.IsLoopback() {
			continue
		}
		address := netip.AddrPortFrom(ip, service.Port).String()
		probe, stop := context.WithTimeout(ctx, 3*time.Second)
		err = singbox.Probe(probe, address, service.Secret)
		stop()
		if err == nil {
			return address, service.Secret, nil
		}
		if service.Tag == "sing-box-monitor" {
			return "", "", errors.New("monitor API fragment already exists on this machine; inspect its installation state")
		}
	}
	return "", "", nil
}

// check stages a configuration directory while preserving the production working directory.
func (l layout) check(ctx context.Context, fragment []byte) error {
	stage, err := os.MkdirTemp("", "sbm-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	items, err := os.ReadDir(l.Directory)
	if err != nil {
		return err
	}
	for _, item := range items {
		name := item.Name()
		if item.IsDir() || !strings.HasSuffix(name, ".json") || name == fragmentName {
			continue
		}
		if err := os.Symlink(filepath.Join(l.Directory, name), filepath.Join(stage, name)); err != nil {
			return err
		}
	}
	if len(fragment) > 0 {
		if err := os.WriteFile(filepath.Join(stage, fragmentName), fragment, 0600); err != nil {
			return err
		}
	}
	_, err = command(ctx, l.Binary, "check", "-D", l.WorkingDir, "-C", stage)
	return err
}
