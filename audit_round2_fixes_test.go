package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestRound2IntranetDNSChannelIsolatesLanAndCustomDirectFromPublicFallback(t *testing.T) {
	for _, host := range []string{"nas.internal", "printer.CORP.", "dev.intra", "server.intranet", "pc", "local.lan"} {
		store := &Store{state: PersistState{SelectedID: "node", Nodes: []Node{{ID: "node", Address: host}}}}
		if id, target := store.selectedDNSHost(); id != "node" || target != "" {
			t.Fatalf("后台健康检查不得向公共 DNS 查询内网节点 %s", host)
		}
	}
	realCore := filepath.Join("bin", "sing-box.exe")
	hasCore := false
	if _, err := os.Stat(realCore); err == nil {
		hasCore = true
	}

	node := Node{
		ID:      "node-1",
		Name:    "Node1",
		Type:    "socks",
		Address: "entry.public.example",
		Port:    1080,
		Outbound: map[string]any{
			"type":        "socks",
			"server":      "entry.public.example",
			"server_port": 1080,
		},
	}

	t.Run("WithPhysicalLANRouterAndPublicDirectDNS", func(t *testing.T) {
		tmpDir := t.TempDir()
		state := PersistState{
			Nodes:      []Node{node},
			SelectedID: node.ID,
			Settings: Settings{
				Mode:          "rule",
				MixedPort:     20808,
				Tun:           true,
				DirectDomains: "erp.company.cn\nnas.internal",
				RuleSource:    ruleSourceBuiltin,
			},
		}
		plan := autoDNSPlan{
			Direct:         dnsProbeCandidate{Type: "udp", Server: "223.5.5.5"},
			Remote:         remoteDNSCandidates[0],
			DirectSource:   "fallback",
			IntranetServer: "192.168.1.1",
		}
		cfg, err := buildSingBoxConfig(state, node, filepath.Join(tmpDir, "cache.db"), false, plan)
		if err != nil {
			t.Fatalf("buildSingBoxConfig: %v", err)
		}
		dnsMap := cfg["dns"].(map[string]any)
		servers := dnsMap["servers"].([]map[string]any)
		if !hasConfigItem(servers, "tag", "intranet-dns") {
			t.Fatalf("expected dedicated intranet-dns server in dns.servers, got %v", servers)
		}
		for _, r := range dnsMap["rules"].([]map[string]any) {
			suffixes := configStringValues(r["domain_suffix"])
			if slices.Contains(suffixes, "lan") || slices.Contains(suffixes, "internal") {
				if r["server"] != "intranet-dns" {
					t.Fatalf(".lan/.internal rule must route to intranet-dns, not %v (rule=%v)", r["server"], r)
				}
			}
			if slices.Contains(suffixes, "erp.company.cn") {
				if r["server"] != "intranet-dns" {
					t.Fatalf("custom DirectDomains should prefer intranet-dns when direct-dns fell back to public 223.5.5.5, got %v", r["server"])
				}
			}
		}
		if hasCore {
			cfgPath := filepath.Join(tmpDir, "cfg-intranet.json")
			raw, _ := json.MarshalIndent(cfg, "", "  ")
			_ = os.WriteFile(cfgPath, raw, 0600)
			absCore, _ := filepath.Abs(realCore)
			if err := checkCoreConfigExecutable(absCore, tmpDir, cfgPath); err != nil {
				t.Fatalf("sing-box check failed with intranet-dns: %v", err)
			}
		}
	})

	t.Run("WithoutPrivateLANRouterBlocksLanFromLeakingToPublicDNS", func(t *testing.T) {
		tmpDir := t.TempDir()
		state := PersistState{
			Nodes:      []Node{node},
			SelectedID: node.ID,
			Settings: Settings{
				Mode:          "rule",
				MixedPort:     20808,
				Tun:           true,
				DirectDomains: "intranet-nas\nprinter.corp",
				RuleSource:    ruleSourceBuiltin,
			},
		}
		plan := autoDNSPlan{
			Direct:         dnsProbeCandidate{Type: "udp", Server: "223.5.5.5"},
			Remote:         remoteDNSCandidates[0],
			DirectSource:   "default",
			IntranetServer: "",
		}
		cfg, err := buildSingBoxConfig(state, node, filepath.Join(tmpDir, "cache.db"), false, plan)
		if err != nil {
			t.Fatalf("buildSingBoxConfig: %v", err)
		}
		dnsMap := cfg["dns"].(map[string]any)
		for _, r := range dnsMap["rules"].([]map[string]any) {
			suffixes := configStringValues(r["domain_suffix"])
			if slices.Contains(suffixes, "lan") || slices.Contains(suffixes, "printer.corp") {
				if r["action"] != "predefined" || r["rcode"] != "NXDOMAIN" {
					t.Fatalf("expected .lan / .corp without private LAN DNS to return predefined NXDOMAIN instead of leaking to 223.5.5.5, got %v", r)
				}
			}
		}
		if hasCore {
			cfgPath := filepath.Join(tmpDir, "cfg-no-lan.json")
			raw, _ := json.MarshalIndent(cfg, "", "  ")
			_ = os.WriteFile(cfgPath, raw, 0600)
			absCore, _ := filepath.Abs(realCore)
			if err := checkCoreConfigExecutable(absCore, tmpDir, cfgPath); err != nil {
				t.Fatalf("sing-box check failed with predefined NXDOMAIN intranet rule: %v", err)
			}
		}
	})
}

func TestRound2FakeIPCleanupOnlyMatchesSanTianTunLocalSubnet(t *testing.T) {
	sanTianIP := [4]byte{172, 19, 0, 1}
	clashIP := [4]byte{198, 18, 0, 1}
	v2rayNIP := [4]byte{172, 18, 0, 1}
	lanIP := [4]byte{192, 168, 1, 5}

	if !isSanTianTunLocalIPv4(&sanTianIP) {
		t.Fatal("expected SanTian TUN 172.19.0.1 to match")
	}
	for _, other := range []*[4]byte{&clashIP, &v2rayNIP, &lanIP, nil} {
		if isSanTianTunLocalIPv4(other) {
			t.Fatalf("must NOT match foreign adapter IP %v", other)
		}
	}
}

func TestRound2GlobalModeSwitchPreservesExternalProxyAndSelfBypassDirectConns(t *testing.T) {
	settings := Settings{
		ExternalProxyEndpoints: []ExternalProxyEndpoint{
			{Host: "203.0.113.50", Port: 1080, Enabled: true},
		},
	}
	snap := ConnectionsSnapshot{
		Connections: []ConnectionItem{
			{ID: "browser-direct", Host: "www.baidu.com", DestinationIP: "220.181.38.148", Port: "443", Chains: []string{"direct"}},
			{ID: "ext-socks", Host: "203.0.113.50", DestinationIP: "203.0.113.50", Port: "1080", Chains: []string{"direct"}},
			{ID: "self-proc", Host: "1.1.1.1", DestinationIP: "1.1.1.1", Port: "443", Process: "SanTian-Singbox.exe", Chains: []string{"direct"}},
			{ID: "proxymap-conn", Host: "example.com", Port: "443", Chains: []string{"proxy-map-out-1", "direct"}},
		},
	}
	ids := modeConnectionIDsWithSettings(snap, "global", "node-1", settings)
	if !slices.Equal(ids, []string{"browser-direct"}) {
		t.Fatalf("expected ONLY browser-direct to be closed on global switch, got %v", ids)
	}
}

func TestRound2DownloadPrematureEOFRejectedInsteadOfFakeSpeed(t *testing.T) {
	tinyPayload := make([]byte, 2048) // only 2KB before premature EOF!
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(tinyPayload)
	}))
	defer srv.Close()

	mbps, err := measureMultiStreamDownload(srv.Client(), srv.URL, 1500*time.Millisecond, 50_000_000, nil)
	if err == nil || mbps != 0 {
		t.Fatalf("premature 2KB EOF must fail and return 0 Mbps instead of fake speed, got mbps=%.2f err=%v", mbps, err)
	}
}

func TestRound2NetshIPResetRejectsMultipleFailures(t *testing.T) {
	multiFailEN := "Resetting Interface, OK!\r\nResetting Neighbor, OK!\r\nResetting Path, OK!\r\nResetting Compartment, failed.\r\nAccess is denied.\r\nResetting Unicast, failed.\r\nAccess is denied.\r\nRestart the computer to complete this action.\r\n"
	multiFailZH := "正在重置 接口，完成!\r\n正在重置 邻居，完成!\r\n正在重置 路径，完成!\r\n正在重置 分区，失败。\r\n拒绝访问。\r\n正在重置 单播地址，失败。\r\n拒绝访问。\r\n重新启动计算机以完成此操作。\r\n"
	if netshResetError(multiFailEN, nil) == nil || netshResetError(multiFailZH, nil) == nil {
		t.Fatal("multiple netsh reset failures must NOT be treated as benign success")
	}
}

func TestRound2ProbeProxyPathOuterDeadlineLeaves55PercentForFallback(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"delay":30}`))
	}))
	defer api.Close()
	origAPI := clashAPIAddress
	clashAPIAddress = api.Listener.Addr().String()
	defer func() { clashAPIAddress = origAPI }()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "first.hang.invalid" || r.URL.Host == "first.hang.invalid" {
			// Hang longer than firstBudget so firstBudget times out
			time.Sleep(800 * time.Millisecond)
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxySrv.Close()
	port := testServerPort(t, proxySrv.URL)

	origURLs := tunConnectivityProbeURLs
	tunConnectivityProbeURLs = []string{
		"http://fallback1.ok.invalid/generate_204",
		"http://fallback2.ok.invalid/generate_204",
		"http://first.hang.invalid/generate_204",
	}
	defer func() { tunConnectivityProbeURLs = origURLs }()

	mgr := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}}
	stageTimeout := 400 * time.Millisecond
	outerCtx, cancel := context.WithTimeout(context.Background(), probeProxyPathOuterTimeout(stageTimeout))
	defer cancel()

	res := mgr.probeProxyPath(outerCtx, Settings{MixedPort: port}, stageTimeout)
	if res.err() != nil {
		t.Fatalf("expected outer deadline (%v) to leave ample budget for fallback site, got err=%v", probeProxyPathOuterTimeout(stageTimeout), res.err())
	}
}

func TestRound2AutoFailoverPreSwitchCheckNotAbortedByTunDNS(t *testing.T) {
	originalDNS := checkTunDNSFunc
	checkTunDNSFunc = func(context.Context, bool) error { return errors.New("模拟 TUN DNS 持续异常") }
	defer func() { checkTunDNSFunc = originalDNS }()
	var currentOutbound atomic.Value
	currentOutbound.Store("node-dead")
	var putGoodAttempts atomic.Int32

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/proxies/proxy" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(map[string]any{"now": currentOutbound.Load()})
		case r.URL.Path == "/proxies/proxy" && r.Method == http.MethodPut:
			var body struct{ Name string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Name == "node-good" {
				putGoodAttempts.Add(1)
			}
			currentOutbound.Store(body.Name)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/proxies/node-good/delay":
			w.Write([]byte(`{"delay":42}`))
		case r.URL.Path == "/proxies/proxy/delay":
			if currentOutbound.Load() == "node-good" {
				w.Write([]byte(`{"delay":42}`))
				return
			}
			w.WriteHeader(http.StatusGatewayTimeout)
			w.Write([]byte(`{"message":"Timeout"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer api.Close()
	origAPI := clashAPIAddress
	clashAPIAddress = api.Listener.Addr().String()
	defer func() { clashAPIAddress = origAPI }()

	mixedProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if currentOutbound.Load() == "node-good" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer mixedProxy.Close()
	mixedPort := testServerPort(t, mixedProxy.URL)

	origURLs := tunConnectivityProbeURLs
	tunConnectivityProbeURLs = []string{
		"http://probe1.ok.invalid/generate_204",
		"http://probe2.ok.invalid/generate_204",
		"http://probe3.ok.invalid/generate_204",
	}
	defer func() { tunConnectivityProbeURLs = origURLs }()

	deadNode := Node{ID: "node-dead", Name: "DeadNode", GroupID: defaultGroupID, Type: "socks", Address: "127.0.0.1", Port: 1, Outbound: map[string]any{"type": "socks", "server": "127.0.0.1", "server_port": 1}}
	goodNode := Node{ID: "node-good", Name: "GoodNode", GroupID: defaultGroupID, Type: "socks", Address: "127.0.0.1", Port: mixedPort, Outbound: map[string]any{"type": "socks", "server": "127.0.0.1", "server_port": mixedPort}}

	store := &Store{
		selectionPath: filepath.Join(t.TempDir(), "selected.dat"),
		state: PersistState{
			Nodes:      []Node{deadNode, goodNode},
			Groups:     defaultGroups(),
			SelectedID: deadNode.ID,
			Settings: Settings{
				AutoFailover: true,
				Tun:          true,
				Mode:         "global",
				MixedPort:    mixedPort,
			},
		},
	}
	mgr := &SingBoxManager{
		cmd:                 &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}},
		runtimeOutboundTags: runtimeOutboundTagSet([]Node{deadNode, goodNode}),
	}
	defer func() {
		mgr.mu.Lock()
		if mgr.selectionTimer != nil {
			mgr.selectionTimer.Stop()
			mgr.selectionTimer = nil
		}
		mgr.mu.Unlock()
	}()
	app := &App{store: store, manager: mgr, logger: &Logger{}}

	name, err := app.autoFailoverWithPreempt(context.Background(), store.Snapshot(), errors.New("出站与 TUN DNS 同时异常"))
	if err != nil || name != goodNode.Name || putGoodAttempts.Load() != 1 || currentOutbound.Load() != goodNode.ID || store.Snapshot().SelectedID != goodNode.ID {
		t.Fatalf("新节点未保持：名称=%s，实际出站=%s，保存节点=%s，错误=%v", name, currentOutbound.Load(), store.Snapshot().SelectedID, err)
	}
	if status, _, _, _ := app.currentNetworkHealth(); status != "degraded" {
		t.Fatalf("TUN DNS 持续异常时应显示降级，实际为 %s", status)
	}
	for _, path := range []proxyPathResult{{selector: errors.New("选择器失败")}, {mixed: errors.New("入口失败")}, {system: errors.New("系统代理异常")}} {
		if path.candidateError() == nil {
			t.Fatal("不能跳过候选节点出站或入口校验")
		}
	}
}
