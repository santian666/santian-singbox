//go:build windows

package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPhysicalMTRProbeAndTableFormat(t *testing.T) {
	// 1. Loopback ICMP hop probe works cleanly without admin privileges
	rep := probePhysicalICMPHop(net.ParseIP("127.0.0.1"), net.ParseIP("127.0.0.1"), 1, 500*time.Millisecond)
	if !rep.Valid || rep.Addr == nil || rep.Addr.String() != "127.0.0.1" {
		t.Fatalf("expected loopback ICMP reply from 127.0.0.1, got %+v", rep)
	}

	// 2. If physical NIC is up, TTL=1 to public IP must return a real router hop (NOT 172.19.0.1 TUN virtual IP)
	_, localIP, err := findPhysicalNetworkInterface()
	if err == nil && localIP != nil && localIP.To4() != nil {
		hop1 := probePhysicalICMPHop(localIP.To4(), net.ParseIP("223.5.5.5"), 1, 900*time.Millisecond)
		if hop1.Valid && hop1.Addr != nil {
			if hop1.Addr.String() == "172.19.0.1" {
				t.Fatalf("expected physical gateway hop, but got TUN virtual IP %s", hop1.Addr.String())
			}
		}
	}

	// 3. Snapshot formatter renders clean aligned hop rows and TCP fallback when final ICMP is silent
	stats := make([]*mtrHopStat, 5)
	for i := 1; i <= 4; i++ {
		stats[i] = &mtrHopStat{Hop: i}
	}
	stats[1].record("192.168.1.1", true, 0.8)
	stats[2].record("100.119.0.1", true, 4.2)
	stats[3].record("", false, 0)

	tcpFallback := &mtrHopStat{Hop: 4, IP: "209.248.57.144"}
	tcpFallback.record("209.248.57.144", true, 175.4)

	table := formatMTRSnapshotTable(
		"209.248.57.144",
		"209.248.57.144",
		"192.168.0.5",
		"ICMP 逐跳路由 + TCP 443 终点连通探测",
		1, 60, 3, stats, tcpFallback,
		map[string]string{"209.248.57.144": "AS49304 美国 加利福尼亚州 洛杉矶"},
		false,
	)
	for _, want := range []string{
		"192.168.1.1",
		"局域网网关",
		"100.119.0.1",
		"运营商城域网 (CGNAT)",
		"209.248.57.144",
		"AS49304 美国 加利福尼亚州 洛杉矶",
	} {
		if !strings.Contains(table, want) {
			t.Fatalf("expected table to contain %q, got:\n%s", want, table)
		}
	}

	// 4. End-to-end NextTrace --nali GeoIP batch enrichment verification
	app := &App{root: "."}
	geo := app.annotateMTRGeoBatch(context.Background(), []string{"192.168.1.1", "100.119.0.1", "209.248.57.144"})
	if geo["192.168.1.1"] != "局域网网关" && geo["192.168.1.1"] != "内网路由节点" {
		t.Fatalf("unexpected LAN geo label: %q", geo["192.168.1.1"])
	}
	if geo["100.119.0.1"] != "运营商城域网 (CGNAT)" {
		t.Fatalf("unexpected CGNAT geo label: %q", geo["100.119.0.1"])
	}
	t.Logf("209.248.57.144 geo enrichment: %q", geo["209.248.57.144"])
}

func TestPublicDirectDoHConfigAndEvaluateLogDenoise(t *testing.T) {
	defer setDirectDoHBlocked("223.5.5.5", false)
	defer setDirectDoHBlocked("1.12.12.12", false)

	plan := defaultAutoDNSPlan()
	if plan.Direct.Type != "https" || plan.Direct.Server != "223.5.5.5" || plan.BackupServer != "1.12.12.12" {
		t.Fatalf("expected default direct DoH 223.5.5.5 + backup 1.12.12.12, got %+v", plan)
	}

	state := testConfigState("rule")
	state.Settings.Tun = true
	state.Settings.Mode = "rule"
	cfg, err := buildSingBoxConfig(state, state.Nodes[0], "", false, plan)
	if err != nil {
		t.Fatalf("buildSingBoxConfig failed: %v", err)
	}
	dns := cfg["dns"].(map[string]interface{})
	servers := dns["servers"].([]map[string]interface{})
	foundPrimaryDoH, foundBackupDoH := false, false
	for _, s := range servers {
		if s["tag"] == "direct-dns" && s["type"] == "https" && s["server"] == "223.5.5.5" {
			foundPrimaryDoH = true
		}
		if s["tag"] == "direct-backup" && s["type"] == "https" && s["server"] == "1.12.12.12" {
			foundBackupDoH = true
		}
	}
	if !foundPrimaryDoH || !foundBackupDoH {
		t.Fatalf("expected both direct-dns and direct-backup to use DoH https, got %v", servers)
	}

	// Verify real sing-box.exe v1.14.12 accepts the generated DoH config
	if _, statErr := os.Stat("./bin/sing-box.exe"); statErr == nil {
		rawJSON, mErr := json.Marshal(cfg)
		if mErr != nil {
			t.Fatalf("json.Marshal failed: %v", mErr)
		}
		tmpCfg := filepath.Join(t.TempDir(), "sing-box-doh-check.json")
		if wErr := os.WriteFile(tmpCfg, rawJSON, 0o600); wErr != nil {
			t.Fatalf("WriteFile failed: %v", wErr)
		}
		out, cErr := exec.Command("./bin/sing-box.exe", "check", "-c", tmpCfg).CombinedOutput()
		if cErr != nil {
			t.Fatalf("sing-box.exe check rejected DoH direct config: %v\n%s", cErr, string(out))
		}
	}

	// Firewall fallback check: blocking 443 DoH cleanly downgrades runtime type to UDP
	setDirectDoHBlocked("223.5.5.5", true)
	if got := directDNSTypeForRuntime("223.5.5.5"); got != "udp" {
		t.Fatalf("expected UDP fallback when DoH blocked, got %q", got)
	}

	// Intermediate evaluate timeout (<1.15s) is downgraded from ERROR, while dual timeout (>=1.15s) stays ERROR
	evalLine := "+0800 2026-12-29 17:46:16 ERROR [2748284892 750ms] dns: exchange failed for internal-api-space-sg.feishu.cn. IN A: context deadline exceeded"
	if isSingboxErrorLog(evalLine) {
		t.Fatalf("expected intermediate 750ms evaluate timeout to be downgraded from ERROR")
	}
	dualFailLine := "+0800 2026-12-29 20:21:57 ERROR [4037011343 1.70s] dns: exchange failed for accounts.feishu.cn. IN A: context deadline exceeded"
	if !isSingboxErrorLog(dualFailLine) {
		t.Fatalf("expected 1.70s dual DNS failure to remain classified as ERROR")
	}
}
