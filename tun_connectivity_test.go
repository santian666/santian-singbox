package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestVerifyLocalProxyConnectivityAcceptsAnyHealthyProbe(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxyServer.Close()

	port := testServerPort(t, proxyServer.URL)
	err := verifyLocalProxyConnectivityURLs(port, time.Second, []string{
		"http://probe.invalid/fail",
		"http://probe.invalid/ok",
	})
	if err != nil {
		t.Fatalf("存在可用验证地址时不应失败：%v", err)
	}
}

func TestVerifyLocalProxyConnectivityRejectsProxyFailures(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/generate_204" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxyServer.Close()

	port := testServerPort(t, proxyServer.URL)
	if err := verifyLocalProxyConnectivityURLs(port, time.Second, []string{"http://probe.invalid/fail"}); err == nil {
		t.Fatal("代理返回 5xx 时应判定实际出网失败")
	}
	if err := verifyLocalProxyConnectivityURLs(port, time.Second, []string{"http://probe.invalid/generate_204"}); err == nil {
		t.Fatal("入口返回登录页面不能算出网成功")
	}
}

func TestProxyPathRecheck(t *testing.T) {
	var attempts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.URL.Query().Get("url") == tunConnectivityProbeURLs[0] {
			w.WriteHeader(http.StatusGatewayTimeout)
			w.Write([]byte(`{"message":"Timeout"}`))
			return
		}
		w.Write([]byte(`{"delay":61}`))
	}))
	defer api.Close()
	original := clashAPIAddress
	clashAPIAddress = api.Listener.Addr().String()
	defer func() { clashAPIAddress = original }()
	mgr := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}}
	r := mgr.probeProxyPath(context.Background(), Settings{}, time.Second)
	if r.delayMS != 61 || attempts.Load() != 2 || r.selector != nil || r.mixed == nil || r.outboundFailed() || r.err() == nil {
		t.Fatalf("备用站点或本地入口误判：%+v", r)
	}
	r.selector = errors.New("超时")
	if !r.outboundFailed() {
		t.Fatal("双路失败未识别")
	}
	r.system = errors.New("系统入口未生效")
	if r.outboundFailed() || r.err() == nil {
		t.Fatal("系统入口异常不应触发换节点")
	}
}

func TestPartialProbeBreaksOutageWithoutRecordingSuccess(t *testing.T) {
	app := &App{}
	settings := Settings{Tun: true}
	failure := errors.New("超时")
	for _, path := range []proxyPathResult{{tunDNS: failure}, {selector: failure}, {mixed: failure}, {system: failure}} {
		app.recordProxyProbeResult(settings, false)
		app.recordProxyProbeResult(settings, false)
		count, score := app.proxyProbeWindowLen, app.tunConnectivityConsecutiveFails
		if !app.recentOutage() {
			t.Fatal("连续两次失败应允许复核")
		}
		app.recordPartialProbe(path)
		if app.recentOutage() || app.proxyProbeWindowLen != count || app.tunConnectivityConsecutiveFails != score || !app.lastTunConnectivityCheck.IsZero() {
			t.Fatalf("单侧失败被算作成功或连续断流：%s", path.title())
		}
		app.recordProxyProbeResult(settings, false)
		if app.recentOutage() {
			t.Fatal("单侧异常前后的两次失败不能合并")
		}
	}
}

func TestTunProbeRequiresRealDirectAnswer(t *testing.T) {
	lookup := func(_ context.Context, _, host string) ([]net.IP, error) {
		if host == "正常" {
			return []net.IP{net.ParseIP("203.0.113.1")}, nil
		}
		return []net.IP{net.ParseIP("198.18.0.10")}, nil
	}
	ctx := context.Background()
	if probeTunHosts(ctx, lookup, false, "代理") != nil || probeTunHosts(ctx, lookup, true, "代理") == nil ||
		probeTunHosts(ctx, lookup, true, "代理", "正常") != nil {
		t.Fatal("FakeIP 仅能证明虚拟 DNS 入口有响应，直连需要真实地址")
	}
}

func TestTunFallbackScope(t *testing.T) {
	for _, backup := range []string{"", "223.5.5.5", "9.9.9.9"} {
		plan := defaultAutoDNSPlan()
		plan.BackupServer = backup
		dns := buildDNSConfig(Settings{Tun: true, Mode: "rule"}, "proxy", plan, true, nil)
		servers := dns["servers"].([]map[string]interface{})
		if hasConfigItem(servers, "tag", "direct-backup") != (backup == "9.9.9.9") {
			t.Fatalf("备用不存在或与主地址相同时不应生成备用配置：%s", backup)
		}
		for _, s := range servers {
			if s["tag"] == "direct-backup" && s["server"] != backup {
				t.Fatalf("备用 DNS 未使用实测地址：%v", s)
			}
		}
	}
	for _, tc := range []struct{ tun, legacy bool }{{true, false}, {true, true}, {false, false}} {
		plan := defaultAutoDNSPlan()
		plan.legacyDNS = tc.legacy
		if (plan.dialResolver()["timeout"] == "2500ms") == tc.legacy {
			t.Fatalf("拨号解析超时与内核兼容标记不符：%+v", tc)
		}
		dns := buildDNSConfig(Settings{Tun: tc.tun, Mode: "global"}, "proxy", plan, true, nil)
		enabled := tc.tun && !tc.legacy
		servers := dns["servers"].([]map[string]interface{})
		if hasConfigItem(servers, "tag", "direct-backup") != enabled {
			t.Fatalf("备用 DNS 启用范围错误：%+v", tc)
		}
		for _, rule := range dns["rules"].([]map[string]interface{}) {
			if rule["server"] == "direct-backup" || rule["action"] == "evaluate" {
				if !enabled || rule["clash_mode"] != "rule" || !stringSliceContains(configStringValues(rule["inbound"]), "tun-in") {
					t.Fatalf("全局模式或非 TUN 请求不应走备用 DNS：%v", rule)
				}
			}
		}
	}
}

func TestTunPublicDirectDNSFallbackDoesNotCoverProtectedDomains(t *testing.T) {
	plan := defaultAutoDNSPlan()
	plan.Direct = dnsProbeCandidate{Type: "udp", Server: "192.168.1.1"}
	plan.BackupServer = "223.5.5.5"
	settings := Settings{
		Tun:           true,
		Mode:          "rule",
		DirectDomains: "custom.example.com\nnas.lan",
	}
	nodes := []Node{{ID: "node", Address: "entry.node.example", Port: 443}}
	dns := buildDNSConfig(settings, "proxy", plan, false, nodes)
	rules := dns["rules"].([]map[string]interface{})

	hasPublicFallback := false
	for _, rule := range rules {
		if rule["action"] == "evaluate" && rule["server"] == "direct-dns" {
			hasPublicFallback = true
			if !stringSliceContains(configStringValues(rule["query_type"]), "A") ||
				!stringSliceContains(configStringValues(rule["query_type"]), "AAAA") {
				t.Fatalf("公网备用规则必须同时覆盖 A/AAAA：%v", rule)
			}
		}
		if rule["action"] == "respond" && rule["match_response"] == true {
			if !stringSliceContains(configStringValues(rule["response_rcode"]), "NOERROR") {
				t.Fatalf("备用链只能在主 DNS 正常响应时结束：%v", rule)
			}
		}
	}
	if !hasPublicFallback {
		t.Fatal("TUN 规则模式应生成公网直连 DNS 备用链")
	}

	assertNoBackupForDomain := func(domain string) {
		t.Helper()
		for _, rule := range rules {
			if rule["server"] != "direct-backup" {
				continue
			}
			for _, key := range []string{"domain", "domain_suffix"} {
				if stringSliceContains(configStringValues(rule[key]), domain) {
					t.Fatalf("%s 不应命中公共备用 DNS：%v", domain, rule)
				}
			}
		}
	}
	assertNoBackupForDomain("custom.example.com")
	assertNoBackupForDomain("nas.lan")
	assertNoBackupForDomain("entry.node.example")
}

// 用本地 UDP 模拟主备 DNS，隔离内核不创建虚拟网卡、不设置系统代理。
func TestTunDNSFallbackLocalCore(t *testing.T) {
	const core = "./bin/sing-box.exe"
	if _, err := os.Stat(core); err != nil {
		t.Skip("未安装内置内核")
	}
	listen := func() *net.UDPConn {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	var backups atomic.Int32
	serve := func(backup bool) int {
		conn := listen()
		go func() {
			buf := make([]byte, 1500)
			for {
				n, addr, err := conn.ReadFromUDP(buf)
				if err != nil {
					return
				}
				if n < 18 || int(buf[12]) > n-13 {
					continue
				}
				name := string(buf[13 : 13+int(buf[12])])
				if backup {
					backups.Add(1)
				}
				if name == "both" || (!backup && (name == "timeout" || name == "api" || name == "api100-eeft-gateway-quic-v6-lf")) {
					continue
				}
				end := bytes.IndexByte(buf[12:n], 0) + 17
				if end < 17 || end > n {
					continue
				}
				buf[2], buf[3] = 0x81, 0x80
				clear(buf[6:12])
				reply := buf[:end]
				if name == "missing" && !backup {
					reply[3] = 0x83
				} else {
					reply[7] = 1
					reply = append(reply, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4, 192, 0, 2, 1)
				}
				conn.WriteToUDP(reply, addr)
			}
		}()
		return conn.LocalAddr().(*net.UDPAddr).Port
	}
	settings := Settings{Tun: true, Mode: "rule", RuleSource: ruleSourceLoyalsoldier, DirectDomains: "private.cn", ProxyMap: true, ProxyMapStartPort: 52001}
	dns := buildDNSConfig(settings, "proxy", defaultAutoDNSPlan(), true, testConfigState("rule").Nodes)
	if dns["rules"].([]map[string]any)[0]["remove_client_subnet"] != true {
		t.Fatal("所有入口在选择上游前必须移除客户端子网")
	}
	for _, server := range dns["servers"].([]map[string]interface{}) {
		if tag := server["tag"]; tag == "direct-dns" || tag == "direct-backup" || tag == "remote" || tag == proxyMapDNSTag(0) {
			delete(server, "detour")
			server["type"] = "udp"
			server["server"], server["server_port"] = "127.0.0.1", serve(tag == "direct-backup")
		}
	}
	var sets []any
	for tag, suffix := range map[string]string{"loyalsoldier-proxy": "proxy.cn", "loyalsoldier-direct": "feishu.cn", "loyalsoldier-china": "163.com"} {
		sets = append(sets, map[string]any{"type": "inline", "tag": tag, "rules": []any{map[string]any{"domain_suffix": suffix}}})
	}
	in := listen()
	mapped := listen()
	mapAddress := mapped.LocalAddr().String()
	address := in.LocalAddr().String()
	config := map[string]any{
		"dns": dns, "experimental": map[string]any{"clash_api": map[string]any{"default_mode": "rule"}},
		"inbounds": []any{
			map[string]any{"type": "direct", "tag": "tun-in", "network": "udp", "listen": "127.0.0.1", "listen_port": in.LocalAddr().(*net.UDPAddr).Port},
			map[string]any{"type": "direct", "tag": proxyMapInboundTag(0), "network": "udp", "listen": "127.0.0.1", "listen_port": mapped.LocalAddr().(*net.UDPAddr).Port},
		},
		"route": map[string]any{"default_domain_resolver": "direct-dns", "rule_set": sets, "rules": []any{map[string]any{"action": "hijack-dns"}}},
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	in.Close()
	mapped.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, core, "run", "-c", "stdin")
	hideCommandWindow(cmd)
	var output bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(data), &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cancel()
		cmd.Wait()
		if t.Failed() {
			t.Log(output.String())
		}
	}()
	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp4", address)
	}}
	for i := 0; i < 30; i++ {
		probe, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		ips, err := resolver.LookupIP(probe, "ip4", "normal.cn.")
		stop()
		if err == nil && len(ips) == 1 && ips[0].String() == "192.0.2.1" {
			break
		}
		if i == 29 {
			t.Fatalf("隔离内核主 DNS 未就绪：%v %v", ips, err)
		}
		time.Sleep(40 * time.Millisecond)
	}
	var dnsErr *net.DNSError
	mapResolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp4", mapAddress)
	}}
	if ips, err := mapResolver.LookupIP(ctx, "ip4", "public.example."); err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.1" {
		t.Fatalf("映射入口应保留独立公网解析：%v %v", ips, err)
	}
	for _, host := range []string{"printer.", "nas.lan.", "1.1.168.192.in-addr.arpa.", "1.0.18.198.in-addr.arpa."} {
		if _, err := mapResolver.LookupIP(ctx, "ip4", host); !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
			t.Fatalf("映射入口不应将 %s 转交公网解析：%v", host, err)
		}
	}
	if ips, err := resolver.LookupIP(ctx, "ip4", "missing.cn."); err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.1" || backups.Load() != 1 {
		t.Fatalf("公网直连域名的 NXDOMAIN 应继续查询备用 DNS：%v %v，备用次数 %d", ips, err, backups.Load())
	}
	protectedBackupCount := backups.Load()
	if ips, err := resolver.LookupIP(ctx, "ip4", "timeout.proxy.cn."); err != nil || len(ips) != 1 || !isFakeIPv4(ips[0]) {
		t.Fatalf("代理域名不应回退到直连 DNS：%v %v", ips, err)
	}
	for _, host := range []string{"timeout.private.cn.", "timeout.lan."} {
		probe, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
		_, err := resolver.LookupIP(probe, "ip4", host)
		stop()
		if err == nil || backups.Load() != protectedBackupCount {
			t.Fatalf("自定义直连和局域网不应发送到备用 DNS：%s", host)
		}
	}
	for i, host := range []string{"timeout.cn.", "api100-eeft-gateway-quic-v6-lf.feishu.cn.", "api.nrd.nie.163.com."} {
		start := time.Now()
		ips, err := resolver.LookupIP(ctx, "ip4", host)
		if err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.1" || backups.Load() != int32(i+2) || time.Since(start) > 1800*time.Millisecond {
			t.Fatalf("%s 主 DNS 超时后未按时回退：%v %v，备用次数 %d", host, ips, err, backups.Load())
		}
		t.Logf("%s 主 DNS 无响应，备用解析耗时 %s", host, time.Since(start))
	}
	probe, stop := context.WithTimeout(ctx, 2300*time.Millisecond)
	defer stop()
	if ips, err := resolver.LookupIP(probe, "ip4", "both.cn."); err == nil || len(ips) != 0 || backups.Load() != 5 {
		t.Fatalf("主备均超时不能返回其他出口的解析结果：%v，%v，备用次数 %d", ips, err, backups.Load())
	}
}

func TestTunRecoveryRequiresConfirmedFault(t *testing.T) {
	app := &App{}
	state := PersistState{SelectedID: "node-a"}
	for _, code := range []string{"MISSING_ADAPTER", "MISSING_ROUTE:192.0.2.0/24", "MISSING_DNS"} {
		if !app.recoverMissingTun(context.Background(), 123, state, code) || app.tunFault.attempted {
			t.Fatal("首次故障或故障类型变化必须先复核")
		}
	}
	if app.recoverMissingTun(context.Background(), 123, state, "网卡读取失败") || app.tunFault.code != "" {
		t.Fatal("Windows 查询失败不能重建网卡")
	}
	app.lastHealthRestart = time.Now()
	app.tunFault = tunFaultState{pid: 123, id: state.SelectedID, code: "MISSING_DNS", first: time.Now().Add(-time.Minute)}
	if app.recoverMissingTun(context.Background(), 123, state, "MISSING_DNS") {
		t.Fatal("限频期间不应再次恢复")
	}
}

func testServerPort(t *testing.T, rawURL string) int {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	_, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}
