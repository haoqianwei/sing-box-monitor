package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentService(t *testing.T) {
	for _, line := range []string{
		"After=network-online.target sing-box.service caddy.service",
		"LoadCredential=agent.json:/etc/sing-box-monitor/agent.json",
		"ExecStart=/usr/local/lib/sing-box-monitor/sing-box-monitor agent run --config %d/agent.json",
	} {
		if !strings.Contains(agentService, line+"\n") {
			t.Fatalf("missing %q in Agent unit", line)
		}
	}
}

func TestDetectSources(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte("#!/bin/sh\nexit \"$TEST_UNIT_STATUS\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	for _, tc := range []struct {
		name, status  string
		dir, file     os.FileMode
		native, caddy bool
		wantErr       string
	}{
		{"sing-box alone", "0", 0755, 0, true, false, ""},
		{"both", "0", 0755, 0644, true, true, ""},
		{"missing sing-box", "4", 0755, 0644, false, true, ""},
		{"stopped sing-box", "3", 0755, 0644, false, true, ""},
		{"no source", "4", 0755, 0, false, false, "no monitor source"},
		{"systemd failure", "1", 0755, 0644, false, false, "systemctl"},
		{"private directory", "0", 0700, 0644, false, false, "cannot traverse"},
		{"private file", "4", 0755, 0640, false, false, "readable by other users"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_UNIT_STATUS", tc.status)
			dir := t.TempDir()
			if err := os.Chmod(dir, tc.dir); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "access.log")
			if tc.file != 0 {
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, tc.file); err != nil {
					t.Fatal(err)
				}
			}
			native, caddy, err := detectSources(t.Context(), path)
			if native != tc.native || caddy != tc.caddy || (err != nil) != (tc.wantErr != "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("sing-box=%t Caddy=%t error=%v", native, caddy, err)
			}
		})
	}
}

func TestResumeEnrollment(t *testing.T) {
	const hub = "https://hub.example"
	pending := &state{}
	pending.HubURL, pending.NodeID, pending.AgentToken = hub, "original", "saved-token"
	if got, err := resume(pending, "install", hub, "original"); err != nil || got != pending || got.AgentToken != "saved-token" {
		t.Fatalf("same-node retry lost its identity: %v", err)
	}
	if got, err := resume(pending, "install", hub, "replacement"); err != nil || got != nil {
		t.Fatalf("could not restart enrollment for a recreated node: %v", err)
	}
	for _, tc := range []struct {
		name, action, hub                 string
		enrolled, installed, uninstalling bool
	}{
		{"another Hub", "install", "https://other.example", false, false, false},
		{"uninstall command", "uninstall", hub, false, false, false},
		{"enrolled", "install", hub, true, false, false},
		{"installed", "install", hub, false, true, false},
		{"pending removal", "install", hub, false, false, true},
	} {
		s := *pending
		s.Enrolled, s.Installed, s.Uninstalling = tc.enrolled, tc.installed, tc.uninstalling
		if _, err := resume(&s, tc.action, tc.hub, "replacement"); err == nil {
			t.Errorf("%s: accepted a different identity", tc.name)
		}
	}
}
