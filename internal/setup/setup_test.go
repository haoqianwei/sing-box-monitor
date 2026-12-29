package setup

import (
	"strings"
	"testing"
)

func TestAgentServiceIsolation(t *testing.T) {
	native, naive := paths(false), paths(true)
	if native.agentUnit != "sing-box-monitor.service" || native.stateFile != "/etc/sing-box-monitor/agent.json" || native.binaryFile != "/usr/local/lib/sing-box-monitor/sing-box-monitor" {
		t.Fatal("existing installation paths changed")
	}
	if native.unitFile == naive.unitFile || native.stateFile == naive.stateFile || native.binaryFile == naive.binaryFile {
		t.Fatal("installations overlap")
	}
	for _, f := range []installation{native, naive} {
		if !strings.Contains(f.service, "LoadCredential=agent.json:"+f.stateFile+"\n") || !strings.Contains(f.service, "ExecStart="+f.binaryFile+" agent run --config %d/agent.json\n") {
			t.Fatalf("invalid service:\n%s", f.service)
		}
	}
	if strings.Contains(native.service, "naive-log") || !strings.Contains(naive.service, "SupplementaryGroups=naive-log\n") || strings.Contains(naive.service, "sing-box.service") {
		t.Fatal("incorrect group or service dependency")
	}
}
