package main

import (
	"context"
	"encoding/json"
	"errors"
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

func TestBatch2DirectDNSRecoversForIPNodeAndHealthyProxy(t *testing.T) {
	t.Run("按实际启用的备用解析区分兼容内核", func(t *testing.T) {
		state := benchmarkState(1)
		state.Settings = Settings{Mode: "rule", Tun: true}
		state.Nodes[0].Outbound = map[string]any{"server": "192.0.2.1"}
		for _, legacy := range []bool{false, true} {
			plan := defaultAutoDNSPlan()
			plan.legacyDNS = legacy
			plan.Direct.Server, plan.BackupServer = "192.168.1.1", "223.5.5.5"
			manager := &SingBoxManager{
				cmd:              &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}},
				runningDirectDNS: plan.Direct.Server,
				runningDNSBackup: plan.requestBackup(state.Settings),
			}
			checker := newDirectDNSHealthChecker(&App{store: &Store{state: state}, manager: manager})
			checker.getFingerprint = nil
			checker.invalidateCache = nil
			checker.checkCycleInterval = 1
			checker.probeDNS = func(server string) (time.Duration, bool) { return time.Millisecond, server == "223.5.5.5" }
			checker.resolvePlan = func() (string, string) { return "223.5.5.5", "fallback" }
			var restarts int
			checker.restart = func(string, string) error { restarts++; return nil }
			for i := 0; i < directDNSFailThreshold; i++ {
				checker.CheckHealth()
			}
			if (legacy && restarts != 1) || (!legacy && restarts != 0) {
				t.Fatalf("兼容模式=%v，错误的重启次数：%d", legacy, restarts)
			}
		}
	})
	t.Run("IPNodeRecoversAfterSustainedDNSOutage", func(t *testing.T) {
		state := benchmarkState(1)
		state.Nodes[0].Address = "14.23.28.124"
		state.Nodes[0].Outbound = map[string]any{"type": "anytls", "server": "14.23.28.124", "server_port": 443}
		state.Settings.SystemProxy = true
		state.Settings.Tun = false

		manager := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}, runningDirectDNS: "192.168.1.1"}
		app := &App{store: &Store{state: state}, manager: manager}

		var restarts atomic.Int32
		var switchedTo string
		checker := newDirectDNSHealthChecker(app)
		checker.checkCycleInterval = 1
		checker.getFingerprint = func() networkFingerprint {
			return networkFingerprint{IfIndex: 3, LocalIP: "192.168.0.5", DNS: "192.168.1.1"}
		}
		checker.invalidateCache = nil
		checker.probeDNS = func(server string) (time.Duration, bool) {
			if server == "192.168.1.1" {
				return 0, false
			}
			return 12 * time.Millisecond, server == "223.5.5.5"
		}
		checker.resolvePlan = func() (string, string) {
			return "223.5.5.5", "fallback"
		}
		checker.restart = func(server, _ string) error {
			restarts.Add(1)
			switchedTo = server
			return nil
		}

		// 1st and 2nd failure: transient -> must NOT restart
		if checker.CheckHealth() || checker.CheckHealth() || restarts.Load() != 0 {
			t.Fatalf("transient 1-2 DNS failures on IP node must not restart core (restarts=%d)", restarts.Load())
		}
		// 3rd consecutive failure without TUN request-level fallback -> must recover independently even with domain == ""
		if !checker.CheckHealth() || restarts.Load() != 1 || switchedTo != "223.5.5.5" {
			t.Fatalf("expected IP node to recover direct DNS to 223.5.5.5 on 3rd failure, restarts=%d switchedTo=%q", restarts.Load(), switchedTo)
		}
	})

	t.Run("SingleDomainFailureNeverRestartsHealthyProxyWhenGeneralDNSWorks", func(t *testing.T) {
		state := benchmarkState(1)
		state.Nodes[0].Address = "flaky-domain.example.com"
		state.Nodes[0].Outbound = map[string]any{"type": "anytls", "server": "flaky-domain.example.com", "server_port": 443}
		state.Settings.Tun = true
		state.Settings.Mode = "rule"

		manager := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}, runningDirectDNS: "192.168.1.1"}
		app := &App{store: &Store{state: state}, manager: manager}
		app.recordPartialProbe(proxyPathResult{tunDNS: errors.New("dns glitch")})
		app.recordPartialProbe(proxyPathResult{tunDNS: errors.New("dns glitch")})

		var restarts atomic.Int32
		checker := newDirectDNSHealthChecker(app)
		checker.getFingerprint = func() networkFingerprint {
			return networkFingerprint{IfIndex: 3, LocalIP: "192.168.0.5", DNS: "192.168.1.1"}
		}
		checker.invalidateCache = nil
		checker.probeHost = func(server, host string) (time.Duration, bool) {
			return 0, false // only flaky-domain.example.com fails
		}
		checker.probeDNS = func(server string) (time.Duration, bool) {
			return 10 * time.Millisecond, true // 192.168.1.1 still resolves general domains fine!
		}
		checker.resolvePlan = func() (string, string) {
			return "223.5.5.5", "fallback"
		}
		checker.restart = func(string, string) error {
			restarts.Add(1)
			return nil
		}

		if checker.CheckHealth() || restarts.Load() != 0 {
			t.Fatalf("must NEVER restart core when 192.168.1.1 general DNS still works and only 1 domain failed, restarts=%d", restarts.Load())
		}
	})

	t.Run("DomainNodeHealthyProxyRecoversWithoutLeakingDomainToPublicFallback", func(t *testing.T) {
		state := benchmarkState(1)
		state.Nodes[0].Address = "secret-entry.example.com"
		state.Nodes[0].Outbound = map[string]any{"type": "anytls", "server": "secret-entry.example.com", "server_port": 443}
		state.Settings.Tun = true

		manager := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}, runningDirectDNS: "192.168.1.1"}
		app := &App{store: &Store{state: state}, manager: manager}
		// Simulate 2 consecutive TUN DNS partial failures while proxy outbound itself is healthy (outage == false)
		app.recordPartialProbe(proxyPathResult{tunDNS: errors.New("直连域名解析超时")})
		app.recordPartialProbe(proxyPathResult{tunDNS: errors.New("直连域名解析超时")})
		if app.recentOutage() {
			t.Fatal("partial TUN DNS failure must not mark proxy outbound as outage")
		}
		if !app.recentTunDNSOutage() {
			t.Fatal("2 consecutive TUN DNS failures must mark recentTunDNSOutage")
		}

		var restarts atomic.Int32
		checker := newDirectDNSHealthChecker(app)
		checker.getFingerprint = func() networkFingerprint {
			return networkFingerprint{IfIndex: 3, LocalIP: "192.168.0.5", DNS: "192.168.1.1"}
		}
		checker.invalidateCache = nil
		checker.probeHost = func(server, host string) (time.Duration, bool) {
			if server == "223.5.5.5" {
				t.Fatalf("must NEVER broadcast private node domain %q to public fallback DNS %s", host, server)
			}
			return 0, false // 192.168.1.1 is dead
		}
		checker.probeDNS = func(server string) (time.Duration, bool) {
			return 15 * time.Millisecond, server == "223.5.5.5"
		}
		checker.resolvePlan = func() (string, string) {
			return "223.5.5.5", "fallback"
		}
		checker.restart = func(server, _ string) error {
			restarts.Add(1)
			return nil
		}

		if !checker.CheckHealth() || restarts.Load() != 1 {
			t.Fatalf("expected independent direct DNS recovery when TUN DNS fails repeatedly while proxy is healthy, restarts=%d", restarts.Load())
		}
	})
}

func TestDirectDNSBackupRecovery(t *testing.T) {
	const primary, backup = "192.168.1.1", "223.5.5.5"
	original := detectPhysicalDNSServersFunc
	detectPhysicalDNSServersFunc = func() ([]string, []string) { return []string{primary, backup}, nil }
	defer func() { detectPhysicalDNSServersFunc = original }()
	for _, tc := range []struct {
		name                 string
		noCandidate, recover bool
	}{
		{name: "代理正常但主备持续失败"},
		{name: "没有可用候选", noCandidate: true},
		{name: "候选复核期间备用恢复", recover: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := benchmarkState(1)
			state.Settings = Settings{Tun: true, Mode: "rule"}
			state.Nodes[0].Outbound = map[string]any{"server": "entry.example.com"}
			manager := &SingBoxManager{
				cmd:              &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}},
				runningDirectDNS: primary, runningDNSBackup: backup,
			}
			app := &App{store: &Store{state: state}, manager: manager}
			checker := newDirectDNSHealthChecker(app)
			checker.getFingerprint, checker.invalidateCache = nil, nil
			checker.checkCycleInterval = 1
			checker.probeHost = func(string, string) (time.Duration, bool) {
				t.Fatal("正常出网时不得外发节点域名")
				return 0, true
			}
			var backupChecks atomic.Int32
			checker.probeDNS = func(server string) (time.Duration, bool) {
				switch server {
				case backup:
					return time.Millisecond, backupChecks.Add(1) > 1 && tc.recover
				case "119.29.29.29":
					return time.Millisecond, !tc.noCandidate
				case "9.9.9.9":
					return 2 * time.Millisecond, !tc.noCandidate
				}
				return 0, false
			}
			switches := 0
			checker.restart = func(server, nextBackup string) error {
				switches++
				if server != "119.29.29.29" || nextBackup != "9.9.9.9" {
					t.Fatalf("未沿用实测主备：%s / %s", server, nextBackup)
				}
				return nil
			}
			for i := 1; i < directDNSFailThreshold; i++ {
				if checker.CheckHealth() || switches != 0 {
					t.Fatal("不应因短时波动重启")
				}
			}
			want := !tc.noCandidate && !tc.recover
			if checker.CheckHealth() != want || (switches == 1) != want || backupChecks.Load() == 0 || app.recoveryInProgress.Load() {
				t.Fatalf("切换次数=%d，备用复核次数=%d", switches, backupChecks.Load())
			}
		})
	}
}

func TestNodeDNSRecoveryAfterConfirmedOutage(t *testing.T) {
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	oldAPI, oldDNS := clashAPIAddress, checkTunDNSFunc
	clashAPIAddress = api.Listener.Addr().String()
	checkTunDNSFunc = func(context.Context, bool) error { return nil }
	defer func() { clashAPIAddress, checkTunDNSFunc = oldAPI, oldDNS }()
	const primary, backup = "192.168.1.1", "223.5.5.5"
	for _, tc := range []struct {
		name, host                                      string
		recoverAt                                       int
		backupFails, pathRecovered, preempt, wantSwitch bool
	}{
		{name: "通用解析正常但节点持续被拒绝", host: "entry.example.com", wantSwitch: true},
		{name: "备用也解析失败", host: "entry.example.com", backupFails: true},
		{name: "主解析已恢复", host: "entry.example.com", recoverAt: 2},
		{name: "备用通过后主解析恢复", host: "entry.example.com", recoverAt: 3},
		{name: "备用通过后用户接管", host: "entry.example.com", preempt: true},
		{name: "本地代理已恢复", host: "entry.example.com", pathRecovered: true},
		{name: "内网节点", host: "entry.lan"},
		{name: "自定义直连子域", host: "entry.office.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.pathRecovered {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer proxy.Close()
			oldURLs := tunConnectivityProbeURLs
			tunConnectivityProbeURLs = []string{"http://a.invalid/", "http://b.invalid/", "http://c.invalid/"}
			defer func() { tunConnectivityProbeURLs = oldURLs }()
			state := benchmarkState(1)
			state.Nodes[0].Outbound = map[string]any{"type": "anytls", "server": tc.host}
			state.Settings = Settings{Tun: true, Mode: "rule", MixedPort: testServerPort(t, proxy.URL), DirectDomains: "office.example.com"}
			manager := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}, runningDirectDNS: primary, runningDNSBackup: backup}
			app := &App{store: &Store{state: state}, manager: manager}
			app.recordProxyProbeResult(state.Settings, false)
			app.recordProxyProbeResult(state.Settings, false)
			checker := newDirectDNSHealthChecker(app)
			checker.getFingerprint, checker.invalidateCache = nil, nil
			checker.resolvePlan = func() (string, string) { return backup, "fallback" }
			checker.probeDNS = func(string) (time.Duration, bool) { return time.Millisecond, true }
			primaryCalls, backupCalls, switches := 0, 0, 0
			checker.probeHost = func(server, host string) (time.Duration, bool) {
				if server == primary {
					primaryCalls++
					return 0, tc.recoverAt != 0 && primaryCalls >= tc.recoverAt
				}
				if server != backup || host != "entry.example.com" {
					t.Fatalf("不应向 %s 发送 %s", server, host)
				}
				backupCalls++
				if tc.preempt {
					app.preemptBackgroundChecks()
				}
				return time.Millisecond, !tc.backupFails
			}
			checker.restart = func(server, _ string) error {
				if server != backup || primaryCalls < 2 || backupCalls != 1 {
					t.Fatal("切换前未确认主备对同一节点的解析差异")
				}
				switches++
				return nil
			}
			if switched := checker.CheckHealth(); switched != tc.wantSwitch || switches > 1 || (switches == 1) != tc.wantSwitch {
				t.Fatalf("切换=%v，主复核=%d，备复核=%d，重启=%d", switched, primaryCalls, backupCalls, switches)
			}
			wantBackup := tc.wantSwitch || tc.backupFails || tc.preempt || tc.recoverAt == 3
			if (backupCalls > 0) != wantBackup || backupCalls > 1 || app.recoveryInProgress.Load() {
				t.Fatalf("备用查询次数=%d，恢复标志=%v", backupCalls, app.recoveryInProgress.Load())
			}
		})
	}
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

	foundKeywordEvaluate := false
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
	}
	if !foundKeywordEvaluate {
		t.Fatal("expected domestic domain_keyword rule to include direct-backup evaluate fallback")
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
