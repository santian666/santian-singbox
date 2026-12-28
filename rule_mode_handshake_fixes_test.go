package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestMinimalRuleModeSubtractionInvariants(t *testing.T) {
	realCore := filepath.Join("bin", "sing-box.exe")
	_, err := os.Stat(realCore)
	hasCore := err == nil

	tmpDir := t.TempDir()
	ruleDir := filepath.Join(tmpDir, "rules")
	if err := os.MkdirAll(ruleDir, 0700); err != nil {
		t.Fatal(err)
	}
	ruleFixtures := map[string]string{
		"loyalsoldier-proxy.json":  `{"version":3,"rules":[{"domain_suffix":["microsoft.com","windowsupdate.com","apple.com","mzstatic.com"]}]}`,
		"loyalsoldier-direct.json": `{"version":3,"rules":[{"domain_suffix":["ctldl.windowsupdate.com","qq.com"]}]}`,
		"loyalsoldier-china.json":  `{"version":3,"rules":[{"domain_suffix":["163.com"]}]}`,
		"geoip-cn.json":            `{"version":3,"rules":[{"ip_cidr":["223.5.5.0/24"]}]}`,
	}
	for name, content := range ruleFixtures {
		if err := os.WriteFile(filepath.Join(ruleDir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cachePath := filepath.Join(tmpDir, "cache.db")

	nodes, errs := ParseNodes("anytls://secret@14.23.28.124:47033?security=tls&sni=bing.com&allowInsecure=1#SG-AnyTLS")
	if len(errs) > 0 || len(nodes) != 1 {
		t.Fatalf("ParseNodes failed: nodes=%d errs=%v", len(nodes), errs)
	}
	node := nodes[0]
	plan := autoDNSPlan{
		Direct:         dnsProbeCandidate{Type: "udp", Server: "223.5.5.5"},
		BackupServer:   "119.29.29.29",
		Remote:         remoteDNSCandidates[0],
		DirectSource:   "public",
		IntranetServer: "192.168.1.1",
	}

	modes := []struct {
		name        string
		mode        string
		tun         bool
		systemProxy bool
	}{
		{"TUN+Rule", "rule", true, false},
		{"SystemProxy+Rule", "rule", false, true},
		{"TUN+Global", "global", true, false},
		{"SystemProxy+Global", "global", false, true},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			state := PersistState{
				Nodes:      []Node{node},
				SelectedID: node.ID,
				Settings: Settings{
					Mode:          tc.mode,
					Tun:           tc.tun,
					SystemProxy:   tc.systemProxy,
					MixedPort:     20808,
					RuleSource:    ruleSourceLoyalsoldier,
					DirectDomains: "wps.cn\nnas.lan",
				},
			}
			cfg, err := buildSingBoxConfig(state, node, cachePath, true, plan)
			if err != nil {
				t.Fatalf("buildSingBoxConfig(%s) failed: %v", tc.name, err)
			}

			if hasGlobalModeBlockRule(cfg) {
				t.Fatalf("hasGlobalModeBlockRule(%s) must remain false for runtime mode validator", tc.name)
			}

			routeRules := cfg["route"].(map[string]any)["rules"].([]map[string]any)
			v6ProbeRejectIdx, antiDetectIdx, winUpdateDirectIdx, proxySetIdx, builtinDomainIdx, geoIPIdx := -1, -1, -1, -1, -1, -1
			for i, r := range routeRules {
				suffixes := configStringValues(r["domain_suffix"])
				if v6ProbeRejectIdx < 0 && slices.Contains(suffixes, "ipv6.msftncsi.com") && slices.Contains(suffixes, "brunhild.challenges.cloudflare.com") && r["action"] == "reject" {
					v6ProbeRejectIdx = i
				}
				if antiDetectIdx < 0 && slices.Contains(suffixes, "challenges.cloudflare.com") && r["outbound"] == "proxy" {
					antiDetectIdx = i
				}
				if slices.Contains(suffixes, "ctldl.windowsupdate.com") && slices.Contains(suffixes, "do.dsp.mp.microsoft.com") && r["outbound"] == "direct" {
					winUpdateDirectIdx = i
				}
				if slices.Contains(suffixes, "mzstatic.com") && r["outbound"] == "direct" {
					t.Fatalf("Apple/Store CDN domains like mzstatic.com must NOT be forced direct: %v", r)
				}
				if slices.Contains(suffixes, "qq.com") && slices.Contains(suffixes, "360buy.com") && r["outbound"] == "direct" {
					builtinDomainIdx = i
				}
				if r["rule_set"] == "loyalsoldier-proxy" {
					proxySetIdx = i
				}
				if r["rule_set"] == "geoip-cn" {
					geoIPIdx = i
				}
			}
			if v6ProbeRejectIdx < 0 || antiDetectIdx < 0 || winUpdateDirectIdx < 0 || proxySetIdx < 0 || builtinDomainIdx < 0 || geoIPIdx < 0 {
				t.Fatalf("missing expected route layers: v6Reject=%d anti=%d winUpdate=%d proxy=%d builtin=%d geoip=%d",
					v6ProbeRejectIdx, antiDetectIdx, winUpdateDirectIdx, proxySetIdx, builtinDomainIdx, geoIPIdx)
			}
			if !(v6ProbeRejectIdx < winUpdateDirectIdx && winUpdateDirectIdx < antiDetectIdx && antiDetectIdx < proxySetIdx && proxySetIdx < builtinDomainIdx && builtinDomainIdx < geoIPIdx) {
				t.Fatalf("invalid route priority order: v6Reject=%d winUpdate=%d anti=%d proxy=%d builtin=%d geoip=%d",
					v6ProbeRejectIdx, winUpdateDirectIdx, antiDetectIdx, proxySetIdx, builtinDomainIdx, geoIPIdx)
			}

			dnsRules := cfg["dns"].(map[string]any)["rules"].([]map[string]any)
			dnsV6NoDataIdx, dnsCloudflareFakeIdx, dnsWinUpdateIdx, dnsProxyIdx, dnsFakeIPAllIdx := -1, -1, -1, -1, -1
			for i, r := range dnsRules {
				suffixes := configStringValues(r["domain_suffix"])
				if dnsV6NoDataIdx < 0 && slices.Contains(suffixes, "ipv6.msftncsi.com") && slices.Contains(suffixes, "brunhild.challenges.cloudflare.com") && r["action"] == "predefined" && r["rcode"] == "NOERROR" {
					dnsV6NoDataIdx = i
				}
				if dnsCloudflareFakeIdx < 0 && slices.Contains(suffixes, "challenges.cloudflare.com") {
					dnsCloudflareFakeIdx = i
				}
				if dnsWinUpdateIdx < 0 && slices.Contains(suffixes, "ctldl.windowsupdate.com") && r["server"] == "direct-dns" {
					dnsWinUpdateIdx = i
				}
				if dnsProxyIdx < 0 && r["rule_set"] == "loyalsoldier-proxy" {
					dnsProxyIdx = i
				}
				if dnsFakeIPAllIdx < 0 && r["server"] == "fakeip" && r["domain_suffix"] == nil && r["rule_set"] == nil {
					dnsFakeIPAllIdx = i
				}
				if slices.Contains(suffixes, "wps.cn") && r["action"] == "evaluate" {
					t.Fatalf("DirectDomains must remain a single direct route without 800ms evaluate amplification: %v", r)
				}
			}
			if dnsWinUpdateIdx < 0 || dnsProxyIdx < 0 || dnsWinUpdateIdx >= dnsProxyIdx {
				t.Fatalf("expected Windows Update direct-dns rule (%d) before loyalsoldier-proxy (%d)", dnsWinUpdateIdx, dnsProxyIdx)
			}
			if tc.tun {
				if dnsV6NoDataIdx < 0 || dnsCloudflareFakeIdx < 0 || dnsFakeIPAllIdx < 0 {
					t.Fatalf("expected TUN IPv6-only probe NODATA DNS rule before FakeIP rules (v6NoData=%d cf=%d fakeAll=%d)",
						dnsV6NoDataIdx, dnsCloudflareFakeIdx, dnsFakeIPAllIdx)
				}
				if !(dnsV6NoDataIdx < dnsCloudflareFakeIdx && dnsV6NoDataIdx < dnsWinUpdateIdx && dnsV6NoDataIdx < dnsFakeIPAllIdx) {
					t.Fatalf("IPv6-only probe NODATA rule (%d) must precede challenges.cloudflare.com (%d), msftncsi (%d), and global fakeip (%d)",
						dnsV6NoDataIdx, dnsCloudflareFakeIdx, dnsWinUpdateIdx, dnsFakeIPAllIdx)
				}
			}

			if hasCore {
				cfgPath := filepath.Join(tmpDir, tc.name+".json")
				raw, _ := json.MarshalIndent(cfg, "", "  ")
				if err := os.WriteFile(cfgPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
				absCore, _ := filepath.Abs(realCore)
				if err := checkCoreConfigExecutable(absCore, tmpDir, cfgPath); err != nil {
					t.Fatalf("sing-box check failed for %s: %v", tc.name, err)
				}
			}
		})
	}
}

func TestShutdownClosedNetworkConnectionDowngradedToInfo(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "app.log")
	logger := NewLogger(logPath)
	t.Cleanup(func() { logger.Close() })

	mgr := &SingBoxManager{logger: logger}
	mgr.logSingboxLine(`+0800 2026-12-26 00:53:32 ERROR [340004821 2ms] dns: exchange failed for ttnet-doh.feishu.cn. IN A: use of closed network connection`)
	for _, e := range logger.Logs() {
		if e.Level == "ERROR" {
			t.Fatalf("shutdown 'use of closed network connection' when core is stopped should be INFO, got ERROR: %+v", e)
		}
	}
}

func TestIPv6CapableNodePreservesIPv6ProbeDomains(t *testing.T) {
	wgV6 := Node{
		ID:      "wg-v6",
		Name:    "WG-DualStack",
		Type:    "wireguard",
		Address: "198.51.100.9",
		Port:    51820,
		Outbound: map[string]any{
			"type":            "wireguard",
			"server":          "198.51.100.9",
			"server_port":     51820,
			"local_address":   []string{"10.0.0.2/32", "fd00::2/128"},
			"private_key":     "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			"peer_public_key": "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=",
		},
	}
	if !nodeSupportsIPv6(wgV6) {
		t.Fatal("expected WireGuard dual-stack node to report nodeSupportsIPv6=true")
	}
	state := PersistState{
		Nodes:      []Node{wgV6},
		SelectedID: wgV6.ID,
		Settings: Settings{
			Mode:      "global",
			Tun:       true,
			MixedPort: 20808,
		},
	}
	cfg, err := buildSingBoxConfig(state, wgV6, "", false, defaultAutoDNSPlan())
	if err != nil {
		t.Fatalf("buildSingBoxConfig(wgV6) failed: %v", err)
	}
	for _, r := range cfg["route"].(map[string]any)["rules"].([]map[string]any) {
		if slices.Contains(configStringValues(r["domain_suffix"]), "ipv6.msftncsi.com") && r["action"] == "reject" {
			t.Fatalf("IPv6-capable node must not reject IPv6 probe domains: %v", r)
		}
	}
	for _, r := range cfg["dns"].(map[string]any)["rules"].([]map[string]any) {
		if slices.Contains(configStringValues(r["domain_suffix"]), "ipv6.msftncsi.com") && r["action"] == "predefined" {
			t.Fatalf("IPv6-capable node must not predefined-NODATA IPv6 probe domains: %v", r)
		}
	}
}

func TestStopGroupNodeTestAndMergedDiagnoseTool(t *testing.T) {
	logger := NewLogger(filepath.Join(t.TempDir(), "app.log"))
	t.Cleanup(func() { logger.Close() })

	app := &App{
		logger: logger,
		store: &Store{
			state: PersistState{
				Settings: Settings{MixedPort: 20808},
			},
		},
	}

	ctx, cleanup := app.registerGroupTestCancel("g-demo")
	defer cleanup()
	if ctx.Err() != nil {
		t.Fatal("group test context should start active")
	}
	if !app.StopGroupNodeTest("g-demo") {
		t.Fatal("expected StopGroupNodeTest('g-demo') to report true")
	}
	if ctx.Err() == nil {
		t.Fatal("expected group test context to be canceled after StopGroupNodeTest")
	}
	if app.StopGroupNodeTest("g-demo") {
		t.Fatal("expected second StopGroupNodeTest('g-demo') to report false")
	}

	diag, err := app.RunNetworkTool("diagnose_proxy_env")
	if err != nil {
		t.Fatalf("RunNetworkTool(diagnose_proxy_env) failed: %v", err)
	}
	for _, section := range []string{"【1. 本地代理端口监听】", "【2. Windows 系统代理】", "【3. WinHTTP 系统服务代理】"} {
		if !slices.ContainsFunc([]string{diag.Output}, func(s string) bool { return len(s) > 0 && containsSubstring(s, section) }) {
			t.Fatalf("diagnose_proxy_env missing section %q in output:\n%s", section, diag.Output)
		}
	}
}

func containsSubstring(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
