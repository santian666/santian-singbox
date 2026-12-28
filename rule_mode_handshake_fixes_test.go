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

			routeRules := cfg["route"].(map[string]any)["rules"].([]map[string]any)
			winUpdateDirectIdx, proxySetIdx, builtinDomainIdx, geoIPIdx := -1, -1, -1, -1
			for i, r := range routeRules {
				suffixes := configStringValues(r["domain_suffix"])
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
			if winUpdateDirectIdx < 0 || proxySetIdx < 0 || builtinDomainIdx < 0 || geoIPIdx < 0 {
				t.Fatalf("missing expected route layers: winUpdate=%d proxy=%d builtin=%d geoip=%d",
					winUpdateDirectIdx, proxySetIdx, builtinDomainIdx, geoIPIdx)
			}
			if !(winUpdateDirectIdx < proxySetIdx && proxySetIdx < builtinDomainIdx && builtinDomainIdx < geoIPIdx) {
				t.Fatalf("invalid route priority order: winUpdate=%d proxy=%d builtin=%d geoip=%d",
					winUpdateDirectIdx, proxySetIdx, builtinDomainIdx, geoIPIdx)
			}

			dnsRules := cfg["dns"].(map[string]any)["rules"].([]map[string]any)
			dnsWinUpdateIdx, dnsProxyIdx := -1, -1
			for i, r := range dnsRules {
				suffixes := configStringValues(r["domain_suffix"])
				if dnsWinUpdateIdx < 0 && slices.Contains(suffixes, "ctldl.windowsupdate.com") && r["server"] == "direct-dns" {
					dnsWinUpdateIdx = i
				}
				if dnsProxyIdx < 0 && r["rule_set"] == "loyalsoldier-proxy" {
					dnsProxyIdx = i
				}
				if slices.Contains(suffixes, "wps.cn") && r["action"] == "evaluate" {
					t.Fatalf("DirectDomains must remain a single direct route without 800ms evaluate amplification: %v", r)
				}
			}
			if dnsWinUpdateIdx < 0 || dnsProxyIdx < 0 || dnsWinUpdateIdx >= dnsProxyIdx {
				t.Fatalf("expected Windows Update direct-dns rule (%d) before loyalsoldier-proxy (%d)", dnsWinUpdateIdx, dnsProxyIdx)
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
