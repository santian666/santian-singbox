package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestV39_AnyTLSOutboundNoForcedUTLSAndIdleSessionDefaults(t *testing.T) {
	// 1. Standard AnyTLS node without fp= must NOT get forced Chrome uTLS,
	// and must receive compact idle session defaults + strip tcp_fast_open.
	nodes, errs := ParseNodes("anytls://secretpass@14.23.28.124:47033?security=tls&sni=example.com#SG-AnyTLS")
	if len(errs) != 0 || len(nodes) != 1 {
		t.Fatalf("ParseNodes(anytls) failed: nodes=%d errs=%v", len(nodes), errs)
	}
	node := nodes[0]
	node.Outbound["tcp_fast_open"] = true

	settings := defaultSettings()
	settings.Mode = "rule"
	settings.Tun = true
	settings.RuleSource = ruleSourceBuiltin

	cfg, err := BuildSingBoxConfig(PersistState{
		SelectedID: node.ID,
		Nodes:      []Node{node},
		Settings:   settings,
	}, node, filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatalf("BuildSingBoxConfig failed: %v", err)
	}

	// Verify DNS has no deprecated independent_cache option.
	dnsMap, _ := cfg["dns"].(map[string]interface{})
	if _, exists := dnsMap["independent_cache"]; exists {
		t.Fatalf("dns config must not contain deprecated independent_cache in sing-box 1.14+: %+v", dnsMap)
	}

	var foundAnyTLS map[string]interface{}
	for _, ob := range cfg["outbounds"].([]map[string]interface{}) {
		if ob["tag"] == nodeOutboundTag(node) {
			foundAnyTLS = ob
			break
		}
	}
	if foundAnyTLS == nil {
		t.Fatal("missing AnyTLS outbound in generated config")
	}
	if _, hasTFO := foundAnyTLS["tcp_fast_open"]; hasTFO {
		t.Fatal("AnyTLS outbound must strip tcp_fast_open")
	}
	if foundAnyTLS["idle_session_check_interval"] != "20s" || foundAnyTLS["idle_session_timeout"] != "25s" {
		t.Fatalf("expected AnyTLS compact idle session defaults (20s/25s), got check=%v timeout=%v",
			foundAnyTLS["idle_session_check_interval"], foundAnyTLS["idle_session_timeout"])
	}
	tlsMap, _ := foundAnyTLS["tls"].(map[string]interface{})
	if _, hasUTLS := tlsMap["utls"]; hasUTLS {
		t.Fatalf("AnyTLS without explicit fp= must NOT force-inject uTLS: %+v", tlsMap["utls"])
	}

	// Verify bundled sing-box 1.14.7 validates the config with zero warnings on stderr/stdout.
	corePath := filepath.Join("bin", exeName("sing-box"))
	if _, statErr := os.Stat(corePath); statErr == nil {
		cfgPath := filepath.Join(t.TempDir(), "v39-anytls.json")
		rawJSON, marshalErr := json.MarshalIndent(cfg, "", "  ")
		if marshalErr != nil {
			t.Fatalf("json.Marshal failed: %v", marshalErr)
		}
		if writeErr := os.WriteFile(cfgPath, rawJSON, 0600); writeErr != nil {
			t.Fatalf("os.WriteFile failed: %v", writeErr)
		}
		out, checkErr := exec.Command(corePath, "check", "-c", cfgPath).CombinedOutput()
		if checkErr != nil {
			t.Fatalf("sing-box check failed: %v\noutput: %s", checkErr, string(out))
		}
		if strings.Contains(strings.ToLower(string(out)), "deprecated") {
			t.Fatalf("sing-box check emitted deprecation warning: %s", string(out))
		}
	}

	// 2. Clash YAML AnyTLS with client-fingerprint, alpn, and idle-session fields must preserve all parameters.
	clashYAML := `
proxies:
  - name: 新加坡 AnyTLS
    type: anytls
    server: 14.23.28.124
    port: 47033
    password: secret
    sni: sni.example.com
    client-fingerprint: firefox
    alpn:
      - h2
      - http/1.1
    idle-session-check-interval: 15s
    idle-session-timeout: 20s
    min-idle-session: 2
`
	cNodes, _, cErrs := parseClashSubscription(clashYAML, "测试订阅")
	if len(cErrs) != 0 || len(cNodes) != 1 {
		t.Fatalf("parseClashSubscription(anytls) failed: nodes=%d errs=%v", len(cNodes), cErrs)
	}
	cOB := cNodes[0].Outbound
	if cOB["idle_session_check_interval"] != "15s" || cOB["idle_session_timeout"] != "20s" || cOB["min_idle_session"] != 2 {
		t.Fatalf("Clash AnyTLS idle session params not preserved: %+v", cOB)
	}
	cTLS, _ := cOB["tls"].(map[string]interface{})
	cUTLS, _ := cTLS["utls"].(map[string]interface{})
	if cUTLS["fingerprint"] != "firefox" {
		t.Fatalf("Clash AnyTLS client-fingerprint not preserved: %+v", cTLS)
	}
}

func TestV39_RuleModeSystemDirectPrecedesLoyalsoldierProxy(t *testing.T) {
	nodes, _ := ParseNodes("anytls://secret@14.23.28.124:47033?security=tls&sni=example.com#SG")
	node := nodes[0]

	for _, fakeDNS := range []bool{false, true} {
		settings := defaultSettings()
		settings.Mode = "rule"
		settings.Tun = true
		settings.FakeDNS = fakeDNS
		settings.RuleSource = ruleSourceLoyalsoldier

		cfg, err := BuildSingBoxConfig(PersistState{
			SelectedID: node.ID,
			Nodes:      []Node{node},
			Settings:   settings,
		}, node, filepath.Join(t.TempDir(), "cache.db"))
		if err != nil {
			t.Fatalf("BuildSingBoxConfig(fakeDNS=%v) failed: %v", fakeDNS, err)
		}

		// Check route.rules ordering
		routeRules := cfg["route"].(map[string]interface{})["rules"].([]map[string]interface{})
		msftRouteIdx, proxyRuleSetRouteIdx := -1, -1
		for i, r := range routeRules {
			if r["clash_mode"] == "rule" && r["outbound"] == "direct" && stringSliceContains(configStringValues(r["domain_suffix"]), "msftconnecttest.com") {
				if msftRouteIdx == -1 {
					msftRouteIdx = i
				}
			}
			if r["clash_mode"] == "rule" && r["rule_set"] == "loyalsoldier-proxy" {
				if proxyRuleSetRouteIdx == -1 {
					proxyRuleSetRouteIdx = i
				}
			}
		}
		if msftRouteIdx == -1 || proxyRuleSetRouteIdx == -1 || msftRouteIdx >= proxyRuleSetRouteIdx {
			t.Fatalf("fakeDNS=%v: expected msftconnecttest.com direct route rule (%d) before loyalsoldier-proxy (%d)",
				fakeDNS, msftRouteIdx, proxyRuleSetRouteIdx)
		}

		// Check dns.rules ordering
		dnsRules := cfg["dns"].(map[string]interface{})["rules"].([]map[string]interface{})
		msftDNSIdx, proxyRuleSetDNSIdx := -1, -1
		for i, r := range dnsRules {
			if r["clash_mode"] == "rule" && r["server"] == "direct-dns" && stringSliceContains(configStringValues(r["domain_suffix"]), "msftconnecttest.com") {
				if msftDNSIdx == -1 {
					msftDNSIdx = i
				}
			}
			if r["clash_mode"] == "rule" && r["rule_set"] == "loyalsoldier-proxy" {
				if proxyRuleSetDNSIdx == -1 {
					proxyRuleSetDNSIdx = i
				}
			}
		}
		if msftDNSIdx == -1 || proxyRuleSetDNSIdx == -1 || msftDNSIdx >= proxyRuleSetDNSIdx {
			t.Fatalf("fakeDNS=%v: expected msftconnecttest.com direct-dns rule (%d) before loyalsoldier-proxy (%d)",
				fakeDNS, msftDNSIdx, proxyRuleSetDNSIdx)
		}
	}
}

func TestV39_ProxyProbeSlidingWindowFlappingAndDecay(t *testing.T) {
	app := &App{}
	settings := defaultSettings()
	settings.Tun = true

	// 4 consecutive failures -> 1 lucky pass must decay to 2 (not 0).
	for i := 0; i < 4; i++ {
		app.recordProxyProbeResult(settings, false)
	}
	fails, winFails, winLen := app.recordProxyProbeResult(settings, true)
	if fails != 2 {
		t.Fatalf("expected consecutive fails to decay from 4 to 2 on single pass, got %d", fails)
	}
	if winFails != 4 || winLen != 5 {
		t.Fatalf("expected 4/5 failures in sliding window, got %d/%d", winFails, winLen)
	}

	// Simulate 7 more probes (5 fails, 2 passes) -> 9/12 severe flapping detected even though consecutive fails < 10.
	outcomes := []bool{false, false, true, false, false, true, false}
	for _, ok := range outcomes {
		fails, winFails, winLen = app.recordProxyProbeResult(settings, ok)
	}
	if winLen != proxyProbeWindowSize || winFails < proxyProbeSevereFailCount {
		t.Fatalf("expected severe flapping >=%d/%d in window, got %d/%d (consecutive=%d)",
			proxyProbeSevereFailCount, proxyProbeWindowSize, winFails, winLen, fails)
	}

	// Manual switch / healthy reset clears both counter and window.
	app.markTunConnectivityHealthy(settings)
	app.healthMu.Lock()
	resetFails := app.tunConnectivityConsecutiveFails
	resetLen := app.proxyProbeWindowLen
	app.healthMu.Unlock()
	if resetFails != 0 || resetLen != 0 {
		t.Fatalf("markTunConnectivityHealthy must reset fails (%d) and windowLen (%d) to 0", resetFails, resetLen)
	}
}

func TestV39_MissingDefaultInterfaceTriggersDirectDNSForceReselect(t *testing.T) {
	tmpDir := t.TempDir()
	logger := NewLogger(filepath.Join(tmpDir, "app.log"))
	defer logger.Close()

	mgr := NewSingBoxManager(tmpDir, filepath.Join(tmpDir, "sing-box.exe"), filepath.Join(tmpDir, "cfg.json"), filepath.Join(tmpDir, "cache.db"), logger)
	var called atomic.Int32
	app := &App{logger: logger}
	app.directDNSChecker = newDirectDNSHealthChecker(app)
	defer app.stopResumeHealthChecks()

	mgr.onNetworkInterfaceLost = func() {
		called.Add(1)
		app.handleNetworkInterfaceLost()
	}

	mgr.logSingboxLine("+0800 2026-12-09 19:32:10 ERROR network: missing default interface")
	mgr.logSingboxLine("+0800 2026-12-09 19:32:11 ERROR network: missing default interface")

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !app.getDirectDNSChecker().HasForceReselect() {
		time.Sleep(20 * time.Millisecond)
	}
	if !app.getDirectDNSChecker().HasForceReselect() {
		t.Fatal("expected missing default interface log to trigger directDNSChecker.SetForceReselect()")
	}
	if got := called.Load(); got != 1 {
		t.Fatalf("expected onNetworkInterfaceLost debounce to fire once within 5s, got %d", got)
	}
}
