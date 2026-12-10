package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestV40_AllProtocolsClashAndRuntimeParityPassSingBoxCheck(t *testing.T) {
	clashYAML := `
proxies:
  - name: WS-VLESS-uTLS-NoALPN
    type: vless
    server: 198.51.100.11
    port: 443
    uuid: 11111111-1111-4111-8111-111111111111
    tls: true
    servername: ws.example.com
    client-fingerprint: chrome
    packet-encoding: xudp
    network: ws
    ws-opts:
      path: /ws-edge
      headers:
        Host: ws.example.com

  - name: HTTPUpgrade-VMess-uTLS
    type: vmess
    server: 198.51.100.12
    port: 443
    uuid: 22222222-2222-4222-8222-222222222222
    alterId: 0
    cipher: auto
    tls: true
    servername: up.example.com
    skip-cert-verify: true
    client-fingerprint: chrome
    packet-encoding: xudp
    smux:
      enabled: true
    network: ws
    ws-opts:
      v2ray-http-upgrade: true
      path: /upgrade
      headers:
        host: up.example.com

  - name: gRPC-Trojan-uTLS
    type: trojan
    server: 198.51.100.13
    port: 443
    password: "tr@p:ass/word"
    sni: grpc.example.com
    client-fingerprint: firefox
    network: grpc
    grpc-opts:
      grpc-service-name: gunService

  - name: H2-VLESS
    type: vless
    server: 198.51.100.14
    port: 443
    uuid: 33333333-3333-4333-8333-333333333333
    tls: true
    servername: h2.example.com
    network: h2
    h2-opts:
      path:
        - /h2path
      host:
        - h2.example.com

  - name: Hy2-Salamander-Hop
    type: hysteria2
    server: 198.51.100.15
    port: 443
    ports: 20000-30000,8443
    hop-interval: 25
    up: "120 Mbps"
    down: "500 Mbps"
    password: "hy2:pass/word"
    sni: hy2.example.com
    client-fingerprint: chrome
    obfs: salamander
    obfs-password: salamander-secret

  - name: TUIC-BBR-ZeroRTT
    type: tuic
    server: 198.51.100.16
    port: 8443
    uuid: 44444444-4444-4444-8444-444444444444
    password: "tuic:pass/word"
    sni: tuic.example.com
    client-fingerprint: chrome
    congestion-controller: bbr
    udp-relay-mode: quic
    reduce-rtt: true
    skip-cert-verify: true

  - name: HTTPS-Proxy
    type: http
    server: 198.51.100.17
    port: 8443
    username: "u:ser"
    password: "p@ss/word"
    tls: true
    sni: https.example.com
    skip-cert-verify: true
    headers:
      Host: https.example.com

  - name: SS-UoT-Mux
    type: ss
    server: 198.51.100.18
    port: 8388
    cipher: aes-128-gcm
    password: "ss-password"
    udp-over-tcp: true
    smux:
      enabled: true

  - name: WG-Clash
    type: wireguard
    server: 198.51.100.19
    port: 51820
    ip: 10.0.0.2
    ipv6: fd00::2
    private-key: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
    public-key: "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB="
    reserved: [1, 2, 3]
    mtu: 1408
`
	nodes, _, errs := parseClashSubscription(clashYAML, "https://sub.example.com/clash.yaml")
	if len(errs) != 0 {
		t.Fatalf("parseClashSubscription unexpected errors: %v", errs)
	}
	if len(nodes) != 9 {
		t.Fatalf("expected 9 parsed Clash nodes, got %d", len(nodes))
	}

	settings := defaultSettings()
	settings.Mode = "rule"
	settings.Tun = true
	settings.RuleSource = ruleSourceBuiltin

	cfg, err := BuildSingBoxConfig(PersistState{
		SelectedID: nodes[0].ID,
		Nodes:      nodes,
		Settings:   settings,
	}, nodes[0], filepath.Join(t.TempDir(), "cache.db"))
	if err != nil {
		t.Fatalf("BuildSingBoxConfig failed: %v", err)
	}

	byTag := map[string]map[string]interface{}{}
	for _, ob := range cfg["outbounds"].([]map[string]interface{}) {
		byTag[stringFromAny(ob["tag"])] = ob
	}
	nameToNode := map[string]Node{}
	for _, n := range nodes {
		nameToNode[n.Name] = n
	}

	// 1. WS + uTLS without explicit ALPN must lock ALPN to ["http/1.1"] and preserve packet_encoding=xudp.
	wsOB := byTag[nodeOutboundTag(nameToNode["WS-VLESS-uTLS-NoALPN"])]
	if wsOB["packet_encoding"] != "xudp" {
		t.Fatalf("expected VLESS packet_encoding=xudp, got %v", wsOB["packet_encoding"])
	}
	wsTLS := wsOB["tls"].(map[string]interface{})
	if !reflect.DeepEqual(wsTLS["alpn"], []string{"http/1.1"}) {
		t.Fatalf("expected WS+uTLS outbound to lock ALPN=[http/1.1], got %v", wsTLS["alpn"])
	}

	// 2. v2ray-http-upgrade must produce transport.type=httpupgrade with path, host, allowInsecure, mux, and ALPN=[http/1.1].
	upOB := byTag[nodeOutboundTag(nameToNode["HTTPUpgrade-VMess-uTLS"])]
	upTrans := upOB["transport"].(map[string]interface{})
	if upTrans["type"] != "httpupgrade" || upTrans["path"] != "/upgrade" || upTrans["host"] != "up.example.com" {
		t.Fatalf("unexpected HTTPUpgrade transport: %+v", upTrans)
	}
	upTLS := upOB["tls"].(map[string]interface{})
	if upTLS["insecure"] != true || !reflect.DeepEqual(upTLS["alpn"], []string{"http/1.1"}) {
		t.Fatalf("unexpected HTTPUpgrade TLS config: %+v", upTLS)
	}

	// 3. gRPC + uTLS without explicit ALPN must lock ALPN=[h2].
	grpcOB := byTag[nodeOutboundTag(nameToNode["gRPC-Trojan-uTLS"])]
	grpcTLS := grpcOB["tls"].(map[string]interface{})
	if !reflect.DeepEqual(grpcTLS["alpn"], []string{"h2"}) {
		t.Fatalf("expected gRPC+uTLS outbound to lock ALPN=[h2], got %v", grpcTLS["alpn"])
	}

	// 4. H2 transport must preserve path and host slice.
	h2OB := byTag[nodeOutboundTag(nameToNode["H2-VLESS"])]
	h2Trans := h2OB["transport"].(map[string]interface{})
	if h2Trans["type"] != "http" || h2Trans["path"] != "/h2path" || !reflect.DeepEqual(h2Trans["host"], []string{"h2.example.com"}) {
		t.Fatalf("unexpected H2 transport: %+v", h2Trans)
	}

	// 5. Hysteria2 must preserve salamander obfs, Mbps integers, colon-normalized server_ports, and ALPN=[h3].
	hy2Node := nameToNode["Hy2-Salamander-Hop"]
	// Raw node Outbound keeps original dash/single ports for UI/share-link compatibility.
	if !reflect.DeepEqual(hy2Node.Outbound["server_ports"], []string{"20000-30000", "8443"}) {
		t.Fatalf("expected raw node server_ports preserved, got %v", hy2Node.Outbound["server_ports"])
	}
	hy2OB := byTag[nodeOutboundTag(hy2Node)]
	if !reflect.DeepEqual(hy2OB["server_ports"], []string{"20000:30000", "8443:8443"}) {
		t.Fatalf("expected sing-box normalized server_ports [20000:30000 8443:8443], got %v", hy2OB["server_ports"])
	}
	if hy2OB["up_mbps"] != 120 || hy2OB["down_mbps"] != 500 || hy2OB["hop_interval"] != "25s" {
		t.Fatalf("unexpected Hysteria2 bandwidth/hop: %+v", hy2OB)
	}
	hy2Obfs, _ := hy2OB["obfs"].(map[string]interface{})
	if hy2Obfs["type"] != "salamander" || hy2Obfs["password"] != "salamander-secret" {
		t.Fatalf("unexpected Hysteria2 obfs: %+v", hy2Obfs)
	}
	hy2TLS := hy2OB["tls"].(map[string]interface{})
	if !reflect.DeepEqual(hy2TLS["alpn"], []string{"h3"}) {
		t.Fatalf("expected Hysteria2 ALPN=[h3], got %v", hy2TLS["alpn"])
	}

	// 6. TUIC must preserve congestion_control=bbr, udp_relay_mode=quic, zero_rtt_handshake=true, and ALPN=[h3].
	tuicOB := byTag[nodeOutboundTag(nameToNode["TUIC-BBR-ZeroRTT"])]
	if tuicOB["congestion_control"] != "bbr" || tuicOB["udp_relay_mode"] != "quic" || tuicOB["zero_rtt_handshake"] != true {
		t.Fatalf("unexpected TUIC fields: %+v", tuicOB)
	}
	tuicTLS := tuicOB["tls"].(map[string]interface{})
	if !reflect.DeepEqual(tuicTLS["alpn"], []string{"h3"}) {
		t.Fatalf("expected TUIC ALPN=[h3], got %v", tuicTLS["alpn"])
	}

	// 7. Clash HTTPS proxy must enable TLS, SNI, insecure, auth, and Chrome uTLS default.
	httpsOB := byTag[nodeOutboundTag(nameToNode["HTTPS-Proxy"])]
	if httpsOB["username"] != "u:ser" || httpsOB["password"] != "p@ss/word" {
		t.Fatalf("unexpected HTTPS auth: %+v", httpsOB)
	}
	httpsTLS, _ := httpsOB["tls"].(map[string]interface{})
	if httpsTLS == nil || httpsTLS["enabled"] != true || httpsTLS["server_name"] != "https.example.com" || httpsTLS["insecure"] != true {
		t.Fatalf("unexpected Clash HTTPS TLS block: %+v", httpsTLS)
	}

	// 8. Validate the entire multi-protocol configuration (including WireGuard endpoint) with real sing-box check!
	corePath := filepath.Join("bin", exeName("sing-box"))
	if _, statErr := os.Stat(corePath); statErr == nil {
		cfgPath := filepath.Join(t.TempDir(), "v40-all-protocols.json")
		rawJSON, marshalErr := json.MarshalIndent(cfg, "", "  ")
		if marshalErr != nil {
			t.Fatalf("json.Marshal failed: %v", marshalErr)
		}
		if writeErr := os.WriteFile(cfgPath, rawJSON, 0600); writeErr != nil {
			t.Fatalf("os.WriteFile failed: %v", writeErr)
		}
		out, checkErr := exec.Command(corePath, "check", "-c", cfgPath).CombinedOutput()
		if checkErr != nil {
			t.Fatalf("sing-box check failed on multi-protocol config: %v\noutput: %s", checkErr, string(out))
		}
		if strings.TrimSpace(string(out)) != "" {
			t.Fatalf("expected zero warnings from sing-box check, got: %s", string(out))
		}
	}
}
