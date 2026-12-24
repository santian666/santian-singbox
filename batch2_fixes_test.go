package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestEventDrivenDirectDNSAndTrafficAwareHealthPatrol(t *testing.T) {
	t.Run("NetworkChangeSwitchesFromEnterpriseToPublicDNSWithoutBackupBlacklist", func(t *testing.T) {
		origDetect := detectPhysicalDNSServersFunc
		detectPhysicalDNSServersFunc = func() ([]string, []string) { return []string{"192.168.1.1"}, nil }
		defer func() { detectPhysicalDNSServersFunc = origDetect }()

		state := benchmarkState(1)
		state.Settings = Settings{Mode: "rule", Tun: true}
		manager := &SingBoxManager{
			cmd:              &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}},
			runningDirectDNS: "10.0.0.1",
			runningDNSBackup: "223.5.5.5",
		}
		app := &App{store: &Store{state: state}, manager: manager}
		checker := newDirectDNSHealthChecker(app)
		currentFP := networkFingerprint{IfIndex: 10, LocalIP: "10.0.0.8", DNS: "10.0.0.1"}
		checker.getFingerprint = func() networkFingerprint { return currentFP }
		checker.sleep = func(time.Duration) {}
		checker.probeDNS = func(server string) (time.Duration, bool) {
			switch server {
			case "223.5.5.5":
				return 12 * time.Millisecond, true
			case "119.29.29.29":
				return 18 * time.Millisecond, true
			default:
				return 0, false
			}
		}

		var switchedTo, switchedBackup string
		var restarts atomic.Int32
		checker.restart = func(server, backup string) error {
			restarts.Add(1)
			switchedTo = server
			switchedBackup = backup
			return nil
		}

		// Record initial fingerprint: 0 restarts
		if checker.CheckHealth() || restarts.Load() != 0 {
			t.Fatal("initial fingerprint record must not restart")
		}
		// Move from enterprise LAN (10.0.0.1) to home LAN (192.168.1.x): must promote 223.5.5.5 (not blacklist runningDNSBackup!)
		currentFP = networkFingerprint{IfIndex: 11, LocalIP: "192.168.1.8", DNS: "192.168.1.1"}
		if !checker.CheckHealth() || restarts.Load() != 1 || switchedTo != "223.5.5.5" || switchedBackup != "119.29.29.29" {
			t.Fatalf("expected switch to 223.5.5.5 / 119.29.29.29, got restarts=%d server=%q backup=%q", restarts.Load(), switchedTo, switchedBackup)
		}
	})

	t.Run("PeriodicPatrolSkipsExternalProbesWhenFixedNodeOrTrafficActive", func(t *testing.T) {
		fakeWFP := &fakeWFPBackend{}
		resetWFPTestState(t, fakeWFP, true)

		var apiCalls atomic.Int32
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/proxies/proxy" && r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{"now": "node-1"})
				return
			}
			apiCalls.Add(1)
			w.Write([]byte(`{"delay":30}`))
		}))
		defer api.Close()
		origAPI := clashAPIAddress
		clashAPIAddress = api.Listener.Addr().String()
		defer func() { clashAPIAddress = origAPI }()

		state := benchmarkState(1)
		state.Nodes[0].ID = "node-1"
		state.SelectedID = "node-1"
		state.Settings = Settings{
			Mode:         "rule",
			MixedPort:    20808,
			ProxyMap:     false,
			SystemProxy:  false,
			Tun:          false,
			AppProxy:     true,
			AutoFailover: false,
			AppProxyTargets: []AppProxyTarget{
				{ID: "t1", Type: "app", Name: "demo.exe", Path: `C:\Demo\demo.exe`, Enabled: true},
			},
		}
		mgr := &SingBoxManager{
			corePath: `C:\SanTian\bin\sing-box.exe`,
			cmd:      &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}},
		}
		app := &App{
			store:        &Store{state: state},
			manager:      mgr,
			startupReady: true,
		}

		// 1) AutoFailover == false: periodic patrol must make 0 external delay/HTTP probes
		app.ensureProxyHealth("定时自检")
		if apiCalls.Load() != 0 {
			t.Fatalf("expected 0 external delay probes when AutoFailover=false, got %d", apiCalls.Load())
		}

		// 2) AutoFailover == true, but real downstream traffic is flowing: must mark verified and skip external probes!
		app.store.state.Settings.AutoFailover = true
		app.setTrafficRates(TrafficSnapshot{DownloadRate: 64 * 1024})
		app.setNetworkHealth("degraded", "待复核", "", false)
		app.ensureProxyHealth("定时自检")
		if apiCalls.Load() != 0 {
			t.Fatalf("expected 0 external delay probes when downstream traffic is active, got %d", apiCalls.Load())
		}
		if st, _, _, _ := app.currentNetworkHealth(); st != "verified" {
			t.Fatalf("expected active downstream traffic to confirm verified status, got %q", st)
		}
	})
}

func TestBatch2ProbeTunHostsSurvivesBackupDNSFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()

	lookup := func(pCtx context.Context, _, host string) ([]net.IP, error) {
		select {
		case <-time.After(1300 * time.Millisecond): // 主解析 800ms，备用响应 500ms
			return []net.IP{net.ParseIP("183.3.226.35")}, nil
		case <-pCtx.Done():
			return nil, pCtx.Err()
		}
	}
	if err := probeTunHosts(ctx, lookup, true, "www.qq.com.", "www.jd.com."); err != nil {
		t.Fatalf("probeTunHosts truncated 1300ms backup DNS response prematurely: %v", err)
	}
}

func TestBatch2ProbeProxyPathFallbackGetsIndependentBudget(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"delay":45}`))
	}))
	defer api.Close()
	origAPI := clashAPIAddress
	clashAPIAddress = api.Listener.Addr().String()
	defer func() { clashAPIAddress = origAPI }()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "first.slow.invalid" || r.URL.Host == "first.slow.invalid" {
			time.Sleep(220 * time.Millisecond)
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		time.Sleep(180 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxySrv.Close()
	port := testServerPort(t, proxySrv.URL)

	origURLs := tunConnectivityProbeURLs
	tunConnectivityProbeURLs = []string{
		"http://fallback1.ok.invalid/generate_204",
		"http://fallback2.ok.invalid/generate_204",
		"http://first.slow.invalid/generate_204",
	}
	defer func() { tunConnectivityProbeURLs = origURLs }()

	mgr := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}}
	res := mgr.probeProxyPath(context.Background(), Settings{MixedPort: port}, 320*time.Millisecond)
	if res.err() != nil {
		t.Fatalf("expected fallback mixed probe to succeed with independent budget, got err=%v (selector=%v mixed=%v)", res.err(), res.selector, res.mixed)
	}
}

func TestBatch2DNSRulesBackupAndFakeIPQueryType(t *testing.T) {
	realCore := filepath.Join("bin", "sing-box.exe")
	if _, err := os.Stat(realCore); err != nil {
		t.Skip("sing-box binary not present in bin/")
	}

	tmpDir := t.TempDir()
	node := Node{
		ID:      "node-1",
		Name:    "Node1",
		Type:    "socks",
		Address: "entry.node.example",
		Port:    1080,
		Outbound: map[string]interface{}{
			"type":        "socks",
			"server":      "entry.node.example",
			"server_port": 1080,
		},
	}
	state := PersistState{
		Nodes:      []Node{node},
		SelectedID: node.ID,
		Settings: Settings{
			Mode:       "rule",
			MixedPort:  20808,
			Tun:        true,
			RuleSource: ruleSourceBuiltin,
		},
	}
	cfg, err := buildSingBoxConfig(state, node, filepath.Join(tmpDir, "cache.db"), false, defaultAutoDNSPlan())
	if err != nil {
		t.Fatalf("buildSingBoxConfig: %v", err)
	}
	dnsMap := cfg["dns"].(map[string]interface{})
	rules := dnsMap["rules"].([]map[string]interface{})
	routeMap := cfg["route"].(map[string]interface{})
	resolverMap := routeMap["default_domain_resolver"].(map[string]interface{})
	if resolverMap["strategy"] != "ipv4_only" {
		t.Fatalf("non-IPv6 node default_domain_resolver must use ipv4_only to avoid blind AAAA queries, got %v", resolverMap)
	}

	foundKeywordEvaluate := false
	foundNTPSuffixEvaluate := false
	for _, r := range rules {
		if r["server"] == "fakeip" {
			qt := configStringValues(r["query_type"])
			if !stringSliceContains(qt, "A") || !stringSliceContains(qt, "AAAA") {
				t.Fatalf("every fakeip rule must restrict query_type to [A, AAAA], got rule: %v", r)
			}
		}
		if r["action"] == "evaluate" && stringSliceContains(configStringValues(r["domain_keyword"]), "bilibili") {
			foundKeywordEvaluate = true
		}
		if r["action"] == "evaluate" && stringSliceContains(configStringValues(r["domain_suffix"]), "pool.ntp.org") {
			foundNTPSuffixEvaluate = true
		}
	}
	if !foundKeywordEvaluate || !foundNTPSuffixEvaluate {
		t.Fatalf("expected domestic keyword evaluate (%v) and NTP domain_suffix evaluate (%v)", foundKeywordEvaluate, foundNTPSuffixEvaluate)
	}

	cfgPath := filepath.Join(tmpDir, "sing-box-dns.json")
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(cfgPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	absCore, _ := filepath.Abs(realCore)
	if err := checkCoreConfigExecutable(absCore, tmpDir, cfgPath); err != nil {
		t.Fatalf("real sing-box check failed on Batch 2 DNS config: %v", err)
	}
}
