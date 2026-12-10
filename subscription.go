package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type SubscriptionResult struct {
	GroupName string
	Groups    []NodeGroup
	Nodes     []Node
	Errors    []string
	Mode      string
}

const (
	maxSubscriptionBytes       = 8 * 1024 * 1024
	subscriptionProxyAttempts  = 2
	subscriptionProxyRetryWait = 300 * time.Millisecond
)

var allowLocalSubscriptionForTest = false

func isDisallowedSubscriptionIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if allowLocalSubscriptionForTest && ip.IsLoopback() {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func validateSubscriptionURL(rawURL string) (*url.URL, error) {
	parsed, err := url.ParseRequestURI(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, errors.New("订阅链接无效")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, errors.New("订阅链接仅支持 HTTP/HTTPS 协议")
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return nil, errors.New("订阅链接缺少主机地址")
	}
	if !allowLocalSubscriptionForTest && (host == "localhost" || strings.HasSuffix(host, ".localhost")) {
		return nil, errors.New("拒绝访问本机回环订阅地址")
	}
	if ip := net.ParseIP(host); ip != nil && isDisallowedSubscriptionIP(ip) {
		return nil, errors.New("拒绝访问本机或内网私网订阅地址")
	}
	return parsed, nil
}

func sanitizeSubscriptionErr(err error) error {
	if err == nil {
		return nil
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		safeURL := redactSensitiveLogText(urlErr.URL)
		if u, perr := url.Parse(urlErr.URL); perr == nil && u.Host != "" {
			safeURL = u.Scheme + "://" + u.Host + u.Path
		}
		return fmt.Errorf("%s %s: %w", urlErr.Op, safeURL, urlErr.Err)
	}
	return errors.New(redactSensitiveLogText(err.Error()))
}

func FetchSubscription(ctx context.Context, subURL string, proxyPort int) (SubscriptionResult, error) {
	subURL = strings.TrimSpace(subURL)
	if subURL == "" {
		return SubscriptionResult{}, errors.New("订阅链接不能为空")
	}
	if _, err := validateSubscriptionURL(subURL); err != nil {
		return SubscriptionResult{}, err
	}
	body, headers, mode, err := fetchSubscriptionWithFallback(ctx, subURL, proxyPort)
	if err != nil {
		return SubscriptionResult{}, sanitizeSubscriptionErr(err)
	}
	result := ParseSubscriptionContent(body, subURL, headers)
	result.Mode = mode
	return result, nil
}

func fetchSubscriptionWithFallback(ctx context.Context, subURL string, proxyPort int) (string, http.Header, string, error) {
	if proxyPort > 0 && localProxyReady(proxyPort) {
		var proxyErr error
		for attempt := 1; attempt <= subscriptionProxyAttempts; attempt++ {
			body, headers, mode, err := fetchSubscriptionBody(ctx, subURL, proxyPort)
			if err == nil {
				return body, headers, mode, nil
			}
			proxyErr = err
			if attempt == subscriptionProxyAttempts || !isRetryableNetworkError(err) {
				break
			}
			select {
			case <-ctx.Done():
				return "", nil, mode, ctx.Err()
			case <-time.After(subscriptionProxyRetryWait):
			}
		}
		body, headers, mode, err := fetchSubscriptionBody(ctx, subURL, 0)
		if err == nil {
			return body, headers, mode, nil
		}
		return "", nil, mode, fmt.Errorf("代理抓取失败：%v；直连失败：%w", proxyErr, err)
	}
	return fetchSubscriptionBody(ctx, subURL, 0)
}

func localProxyReady(port int) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func ParseSubscriptionContent(content, sourceURL string, headers http.Header) SubscriptionResult {
	groupName := subscriptionGroupName(sourceURL, headers)
	nodes, groups, errs := parseSubscriptionPayload(content, sourceURL)
	if len(nodes) == 0 {
		if decoded, err := decodeBase64Text(content); err == nil && decoded != content {
			nodes, groups, errs = parseSubscriptionPayload(decoded, sourceURL)
		}
	}
	return SubscriptionResult{
		GroupName: groupName,
		Groups:    groups,
		Nodes:     dedupeNodes(nodes),
		Errors:    compactErrors(errs),
	}
}

func parseSubscriptionPayload(content, sourceURL string) ([]Node, []NodeGroup, []string) {
	var groups []NodeGroup
	var nodes []Node
	var errs []string

	parsed, parsedGroups, parseErrs := parseClashSubscription(content, sourceURL)
	if len(parsed) > 0 {
		nodes = append(nodes, parsed...)
		groups = append(groups, parsedGroups...)
	}
	errs = append(errs, parseErrs...)
	if len(nodes) == 0 {
		parsed, parseErrs := parseJSONSubscription(content)
		nodes = append(nodes, parsed...)
		errs = append(errs, parseErrs...)
	}
	if len(nodes) == 0 {
		parsed, parseErrs := ParseNodes(content)
		nodes = append(nodes, parsed...)
		errs = append(errs, parseErrs...)
	}
	return dedupeNodes(nodes), dedupeGroups(groups), compactErrors(errs)
}

func fetchSubscriptionBody(ctx context.Context, subURL string, proxyPort int) (string, http.Header, string, error) {
	initialParsed, err := validateSubscriptionURL(subURL)
	if err != nil {
		return "", nil, "direct", err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	mode := "direct"
	if proxyPort > 0 {
		proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", proxyPort))
		transport.Proxy = http.ProxyURL(proxyURL)
		mode = "proxy"
	} else {
		baseDialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		transport.DialContext = func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, splitErr
			}
			ips, lookupErr := net.DefaultResolver.LookupIPAddr(dialCtx, host)
			if lookupErr != nil || len(ips) == 0 {
				return nil, fmt.Errorf("解析订阅主机失败：%w", lookupErr)
			}
			for _, ipAddr := range ips {
				if isDisallowedSubscriptionIP(ipAddr.IP) {
					return nil, errors.New("拒绝连接解析到本机或内网的订阅地址")
				}
			}
			return baseDialer.DialContext(dialCtx, network, net.JoinHostPort(ips[0].IP.String(), port))
		}
	}
	client := &http.Client{
		Timeout:   18 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("订阅重定向次数过多")
			}
			nextParsed, verr := validateSubscriptionURL(req.URL.String())
			if verr != nil {
				return verr
			}
			if strings.EqualFold(initialParsed.Scheme, "https") && !strings.EqualFold(nextParsed.Scheme, "https") {
				return errors.New("拒绝订阅链接从 HTTPS 降级重定向到 HTTP")
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, subURL, nil)
	if err != nil {
		return "", nil, mode, sanitizeSubscriptionErr(err)
	}
	req.Header.Set("User-Agent", "ClashforWindows/0.20 GoSingBox")
	req.Header.Set("Accept", "*/*")
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, mode, sanitizeSubscriptionErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", resp.Header, mode, fmt.Errorf("订阅返回状态：%d", resp.StatusCode)
	}
	if resp.ContentLength > maxSubscriptionBytes {
		return "", resp.Header, mode, errors.New("订阅内容超过 8 MB 限制")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSubscriptionBytes+1))
	if err != nil {
		return "", resp.Header, mode, err
	}
	if len(data) > maxSubscriptionBytes {
		return "", resp.Header, mode, errors.New("订阅内容超过 8 MB 限制")
	}
	return string(data), resp.Header, mode, nil
}

func parseJSONSubscription(content string) ([]Node, []string) {
	var data interface{}
	if err := json.Unmarshal([]byte(content), &data); err != nil {
		return nil, nil
	}
	var items []interface{}
	switch value := data.(type) {
	case []interface{}:
		items = value
	case map[string]interface{}:
		if raw, ok := value["outbounds"].([]interface{}); ok {
			items = raw
		} else if raw, ok := value["proxies"].([]interface{}); ok {
			items = raw
		}
	}
	nodes := make([]Node, 0, len(items))
	errs := make([]string, 0)
	for _, item := range items {
		outbound, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		typ := strings.ToLower(stringFromAny(outbound["type"]))
		if typ == "selector" || typ == "urltest" || typ == "direct" || typ == "block" || typ == "dns" {
			continue
		}
		raw, err := json.Marshal(outbound)
		if err != nil {
			errs = append(errs, fmt.Sprintf("JSON 节点：%v", err))
			continue
		}
		node, err := parseJSONOutbound(string(raw))
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s：%v", firstNonEmpty(stringFromAny(outbound["tag"]), "JSON 节点"), err))
			continue
		}
		nodes = append(nodes, node)
	}
	return dedupeNodes(nodes), errs
}

func parseClashSubscription(content, sourceURL string) ([]Node, []NodeGroup, []string) {
	var data map[string]interface{}
	if err := yaml.Unmarshal([]byte(content), &data); err != nil {
		return nil, nil, nil
	}
	rawProxies, ok := data["proxies"].([]interface{})
	if !ok || len(rawProxies) == 0 {
		return nil, nil, nil
	}
	groupNames := clashGroupNames(data["proxy-groups"])
	groups := make([]NodeGroup, 0)
	groupExists := map[string]bool{}
	nodes := make([]Node, 0, len(rawProxies))
	errs := make([]string, 0)
	for _, item := range rawProxies {
		proxy, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		node, err := parseClashProxy(proxy)
		if err != nil {
			name := stringFromAny(proxy["name"])
			errs = append(errs, fmt.Sprintf("%s：%v", firstNonEmpty(name, "Clash 节点"), err))
			continue
		}
		if groupName := groupNames[node.Name]; groupName != "" {
			groupID := groupIDFromName(sourceURL + "|" + groupName)
			node.GroupID = groupID
			if !groupExists[groupID] {
				groups = append(groups, NodeGroup{ID: groupID, Name: groupName, Source: "subscription", URL: sourceURL})
				groupExists[groupID] = true
			}
		}
		nodes = append(nodes, node)
	}
	return dedupeNodes(nodes), groups, errs
}

func parseClashProxy(proxy map[string]interface{}) (Node, error) {
	typ := strings.ToLower(strings.ReplaceAll(stringFromAny(proxy["type"]), "-", ""))
	switch typ {
	case "ss", "shadowsocks":
		raw := buildClashSS(proxy)
		return parseShadowsocks(raw)
	case "vmess":
		raw, err := buildClashVMess(proxy)
		if err != nil {
			return Node{}, err
		}
		return parseVMess(raw)
	case "vless":
		raw := buildClashStandardURL("vless", proxy, firstNonEmpty(stringFromAny(proxy["uuid"]), stringFromAny(proxy["id"])))
		return parseVLESS(raw)
	case "trojan":
		raw := buildClashStandardURL("trojan", proxy, stringFromAny(proxy["password"]))
		return parseTrojan(raw)
	case "hysteria2", "hy2":
		raw := buildClashStandardURL("hysteria2", proxy, stringFromAny(proxy["password"]))
		return parseHysteria2(raw)
	case "tuic":
		raw := buildClashTUIC(proxy)
		return parseTUIC(raw)
	case "anytls":
		raw := buildClashStandardURL("anytls", proxy, firstNonEmpty(stringFromAny(proxy["password"]), stringFromAny(proxy["uuid"]), stringFromAny(proxy["id"])))
		return parseAnyTLS(raw)
	case "socks5", "socks":
		raw := buildClashSOCKS(proxy)
		return parseSOCKS(raw)
	case "http", "https":
		return parseClashHTTP(proxy)
	case "wireguard":
		return parseClashWireGuard(proxy)
	default:
		return Node{}, fmt.Errorf("暂不支持 Clash 协议：%s", firstNonEmpty(stringFromAny(proxy["type"]), "未知"))
	}
}

func clashSmuxEnabled(proxy map[string]interface{}) bool {
	if isTruthy(proxy["mux"]) {
		return true
	}
	if smux, ok := proxy["smux"].(map[string]interface{}); ok {
		return isTruthy(smux["enabled"])
	}
	return false
}

func clashHeaderHost(headers map[string]interface{}) string {
	if headers == nil {
		return ""
	}
	return firstNonEmpty(stringFromAny(headers["Host"]), stringFromAny(headers["host"]))
}

func extractClashHTTPTransportOpts(proxy map[string]interface{}) (path string, host string) {
	if h2, ok := proxy["h2-opts"].(map[string]interface{}); ok {
		if paths := stringListFromAny(h2["path"]); len(paths) > 0 {
			path = paths[0]
		}
		if hosts := stringListFromAny(h2["host"]); len(hosts) > 0 {
			host = strings.Join(hosts, ",")
		}
		if path != "" || host != "" {
			return path, host
		}
	}
	if httpOpts, ok := proxy["http-opts"].(map[string]interface{}); ok {
		if paths := stringListFromAny(httpOpts["path"]); len(paths) > 0 {
			path = paths[0]
		}
		if headers, ok := httpOpts["headers"].(map[string]interface{}); ok {
			if hosts := stringListFromAny(headers["Host"]); len(hosts) > 0 {
				host = strings.Join(hosts, ",")
			} else if hosts := stringListFromAny(headers["host"]); len(hosts) > 0 {
				host = strings.Join(hosts, ",")
			}
		}
	}
	return path, host
}

func buildClashSS(proxy map[string]interface{}) string {
	method := stringFromAny(proxy["cipher"])
	password := stringFromAny(proxy["password"])
	main := base64.RawURLEncoding.EncodeToString([]byte(method + ":" + password))
	hostPort := net.JoinHostPort(stringFromAny(proxy["server"]), strconv.Itoa(intFromAny(proxy["port"])))
	q := url.Values{}
	if isTruthy(proxy["udp-over-tcp"]) || isTruthy(proxy["uot"]) {
		q.Set("udp_over_tcp", "1")
	}
	if clashSmuxEnabled(proxy) {
		q.Set("mux", "1")
	}
	query := ""
	if len(q) > 0 {
		query = "?" + q.Encode()
	}
	return fmt.Sprintf("ss://%s@%s%s#%s", main, hostPort, query, url.QueryEscape(stringFromAny(proxy["name"])))
}

func buildClashVMess(proxy map[string]interface{}) (string, error) {
	network := firstNonEmpty(stringFromAny(proxy["network"]), stringFromAny(proxy["net"]))
	data := map[string]interface{}{
		"v":    "2",
		"ps":   stringFromAny(proxy["name"]),
		"add":  stringFromAny(proxy["server"]),
		"port": strconv.Itoa(intFromAny(proxy["port"])),
		"id":   firstNonEmpty(stringFromAny(proxy["uuid"]), stringFromAny(proxy["id"])),
		"aid":  strconv.Itoa(firstNonZero(intFromAny(proxy["alterId"]), intFromAny(proxy["alter-id"]))),
		"scy":  firstNonEmpty(stringFromAny(proxy["cipher"]), "auto"),
		"net":  network,
		"tls":  clashTLSValue(proxy),
		"sni":  firstNonEmpty(stringFromAny(proxy["servername"]), stringFromAny(proxy["sni"])),
	}
	if isTruthy(proxy["skip-cert-verify"]) {
		data["allowInsecure"] = true
	}
	if clashSmuxEnabled(proxy) {
		data["mux"] = true
	}
	if pe := firstNonEmpty(stringFromAny(proxy["packet-encoding"]), stringFromAny(proxy["packet_encoding"]), stringFromAny(proxy["packetEncoding"])); pe != "" {
		data["packetEncoding"] = pe
	}
	if fp := firstNonEmpty(stringFromAny(proxy["client-fingerprint"]), stringFromAny(proxy["fingerprint"])); fp != "" {
		data["fp"] = fp
	}
	if alpn := strings.Join(stringListFromAny(proxy["alpn"]), ","); alpn != "" {
		data["alpn"] = alpn
	}
	if reality, ok := proxy["reality-opts"].(map[string]interface{}); ok {
		if publicKey := firstNonEmpty(stringFromAny(reality["public-key"]), stringFromAny(reality["publicKey"])); publicKey != "" {
			data["pbk"] = publicKey
		}
		if shortID := firstNonEmpty(stringFromAny(reality["short-id"]), stringFromAny(reality["shortId"])); shortID != "" {
			data["sid"] = shortID
		}
	}
	if ws, ok := proxy["ws-opts"].(map[string]interface{}); ok {
		if isTruthy(ws["v2ray-http-upgrade"]) {
			data["net"] = "httpupgrade"
		}
		data["path"] = stringFromAny(ws["path"])
		if headers, ok := ws["headers"].(map[string]interface{}); ok {
			if host := clashHeaderHost(headers); host != "" {
				data["host"] = host
			}
		}
	}
	if hPath, hHost := extractClashHTTPTransportOpts(proxy); hPath != "" || hHost != "" {
		if hPath != "" {
			data["path"] = hPath
		}
		if hHost != "" {
			data["host"] = hHost
		}
	}
	if grpc, ok := proxy["grpc-opts"].(map[string]interface{}); ok {
		data["path"] = firstNonEmpty(stringFromAny(grpc["grpc-service-name"]), stringFromAny(grpc["serviceName"]), stringFromAny(grpc["service-name"]))
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	return "vmess://" + base64.StdEncoding.EncodeToString(raw), nil
}

func buildClashStandardURL(scheme string, proxy map[string]interface{}, user string) string {
	q := url.Values{}
	if tls := clashTLSValue(proxy); tls != "" {
		q.Set("security", tls)
	} else if (scheme == "trojan" || scheme == "anytls" || scheme == "hysteria2") && !isExplicitFalse(boolLikeString(proxy["tls"])) {
		q.Set("security", "tls")
	}
	if sni := firstNonEmpty(stringFromAny(proxy["servername"]), stringFromAny(proxy["sni"])); sni != "" {
		q.Set("sni", sni)
	}
	if fp := firstNonEmpty(stringFromAny(proxy["client-fingerprint"]), stringFromAny(proxy["fingerprint"])); fp != "" {
		q.Set("fp", fp)
	}
	if alpn := strings.Join(stringListFromAny(proxy["alpn"]), ","); alpn != "" {
		q.Set("alpn", alpn)
	}
	if network := firstNonEmpty(stringFromAny(proxy["network"]), stringFromAny(proxy["net"])); network != "" {
		q.Set("type", network)
	}
	if flow := stringFromAny(proxy["flow"]); flow != "" {
		q.Set("flow", flow)
	}
	if pe := firstNonEmpty(stringFromAny(proxy["packet-encoding"]), stringFromAny(proxy["packet_encoding"]), stringFromAny(proxy["packetEncoding"])); pe != "" {
		q.Set("packetEncoding", pe)
	}
	if clashSmuxEnabled(proxy) {
		q.Set("mux", "1")
	}
	if reality, ok := proxy["reality-opts"].(map[string]interface{}); ok {
		if publicKey := firstNonEmpty(stringFromAny(reality["public-key"]), stringFromAny(reality["publicKey"])); publicKey != "" {
			q.Set("pbk", publicKey)
		}
		if shortID := firstNonEmpty(stringFromAny(reality["short-id"]), stringFromAny(reality["shortId"])); shortID != "" {
			q.Set("sid", shortID)
		}
	}
	if isTruthy(proxy["skip-cert-verify"]) {
		q.Set("allowInsecure", "1")
	}
	if interval := firstNonEmpty(stringFromAny(proxy["idle-session-check-interval"]), stringFromAny(proxy["idle_session_check_interval"])); interval != "" {
		q.Set("idle_session_check_interval", interval)
	}
	if timeout := firstNonEmpty(stringFromAny(proxy["idle-session-timeout"]), stringFromAny(proxy["idle_session_timeout"])); timeout != "" {
		q.Set("idle_session_timeout", timeout)
	}
	if minIdle := firstNonZero(intFromAny(proxy["min-idle-session"]), intFromAny(proxy["min_idle_session"])); minIdle > 0 {
		q.Set("min_idle_session", strconv.Itoa(minIdle))
	}
	if ports := firstNonEmpty(strings.Join(stringListFromAny(proxy["ports"]), ","), strings.Join(stringListFromAny(proxy["mport"]), ",")); ports != "" {
		q.Set("mport", ports)
	}
	if hop := firstNonEmpty(stringFromAny(proxy["hop-interval"]), stringFromAny(proxy["hop_interval"])); hop != "" {
		q.Set("hop", hop)
	}
	if up := firstNonEmpty(stringFromAny(proxy["up"]), stringFromAny(proxy["up-mbps"]), stringFromAny(proxy["up_mbps"])); up != "" {
		q.Set("up", up)
	}
	if down := firstNonEmpty(stringFromAny(proxy["down"]), stringFromAny(proxy["down-mbps"]), stringFromAny(proxy["down_mbps"])); down != "" {
		q.Set("down", down)
	}
	if obfsType := strings.ToLower(strings.TrimSpace(stringFromAny(proxy["obfs"]))); obfsType == "" || obfsType == "salamander" {
		if obfsPw := firstNonEmpty(stringFromAny(proxy["obfs-password"]), stringFromAny(proxy["obfs_password"])); obfsPw != "" {
			q.Set("obfs-password", obfsPw)
		}
	}
	if ws, ok := proxy["ws-opts"].(map[string]interface{}); ok {
		if isTruthy(ws["v2ray-http-upgrade"]) {
			q.Set("type", "httpupgrade")
		}
		if path := stringFromAny(ws["path"]); path != "" {
			q.Set("path", path)
		}
		if headers, ok := ws["headers"].(map[string]interface{}); ok {
			if host := clashHeaderHost(headers); host != "" {
				q.Set("host", host)
			}
		}
	}
	if hPath, hHost := extractClashHTTPTransportOpts(proxy); hPath != "" || hHost != "" {
		if hPath != "" {
			q.Set("path", hPath)
		}
		if hHost != "" {
			q.Set("host", hHost)
		}
	}
	if grpc, ok := proxy["grpc-opts"].(map[string]interface{}); ok {
		if serviceName := firstNonEmpty(stringFromAny(grpc["grpc-service-name"]), stringFromAny(grpc["serviceName"]), stringFromAny(grpc["service-name"])); serviceName != "" {
			q.Set("serviceName", serviceName)
		}
	}
	hostPort := net.JoinHostPort(stringFromAny(proxy["server"]), strconv.Itoa(intFromAny(proxy["port"])))
	return fmt.Sprintf("%s://%s@%s?%s#%s", scheme, url.User(user).String(), hostPort, q.Encode(), url.QueryEscape(stringFromAny(proxy["name"])))
}

func buildClashTUIC(proxy map[string]interface{}) string {
	user := firstNonEmpty(stringFromAny(proxy["uuid"]), stringFromAny(proxy["id"]))
	password := stringFromAny(proxy["password"])
	q := url.Values{}
	if sni := firstNonEmpty(stringFromAny(proxy["servername"]), stringFromAny(proxy["sni"])); sni != "" {
		q.Set("sni", sni)
	}
	if fp := firstNonEmpty(stringFromAny(proxy["client-fingerprint"]), stringFromAny(proxy["fingerprint"])); fp != "" {
		q.Set("fp", fp)
	}
	if alpn := strings.Join(stringListFromAny(proxy["alpn"]), ","); alpn != "" {
		q.Set("alpn", alpn)
	}
	if cc := firstNonEmpty(stringFromAny(proxy["congestion-controller"]), stringFromAny(proxy["congestion_controller"]), stringFromAny(proxy["congestion-control"]), stringFromAny(proxy["congestion_control"])); cc != "" {
		q.Set("congestion_control", cc)
	}
	if relayMode := firstNonEmpty(stringFromAny(proxy["udp-relay-mode"]), stringFromAny(proxy["udp_relay_mode"])); relayMode != "" {
		q.Set("udp_relay_mode", relayMode)
	}
	if isTruthy(proxy["reduce-rtt"]) || isTruthy(proxy["reduce_rtt"]) || isTruthy(proxy["zero-rtt-handshake"]) || isTruthy(proxy["zero_rtt_handshake"]) {
		q.Set("zero_rtt_handshake", "1")
	}
	if isTruthy(proxy["skip-cert-verify"]) {
		q.Set("allowInsecure", "1")
	}
	hostPort := net.JoinHostPort(stringFromAny(proxy["server"]), strconv.Itoa(intFromAny(proxy["port"])))
	return fmt.Sprintf("tuic://%s@%s?%s#%s", url.UserPassword(user, password).String(), hostPort, q.Encode(), url.QueryEscape(stringFromAny(proxy["name"])))
}

func buildClashSOCKS(proxy map[string]interface{}) string {
	auth := shareUserInfo(stringFromAny(proxy["username"]), stringFromAny(proxy["password"]))
	hostPort := net.JoinHostPort(stringFromAny(proxy["server"]), strconv.Itoa(intFromAny(proxy["port"])))
	return fmt.Sprintf("socks5://%s%s#%s", auth, hostPort, url.QueryEscape(stringFromAny(proxy["name"])))
}

func parseClashHTTP(proxy map[string]interface{}) (Node, error) {
	host := stringFromAny(proxy["server"])
	port := intFromAny(proxy["port"])
	if host == "" || port < 1 || port > 65535 {
		return Node{}, errors.New("HTTP 节点缺少有效地址或端口")
	}
	scheme := "http"
	if isTruthy(proxy["tls"]) || strings.EqualFold(stringFromAny(proxy["type"]), "https") {
		scheme = "https"
	}
	q := url.Values{}
	if scheme == "https" {
		if sni := firstNonEmpty(stringFromAny(proxy["sni"]), stringFromAny(proxy["servername"])); sni != "" {
			q.Set("sni", sni)
		}
		if isTruthy(proxy["skip-cert-verify"]) {
			q.Set("allowInsecure", "1")
		}
		if fp := firstNonEmpty(stringFromAny(proxy["client-fingerprint"]), stringFromAny(proxy["fingerprint"])); fp != "" {
			q.Set("fp", fp)
		}
		if alpn := strings.Join(stringListFromAny(proxy["alpn"]), ","); alpn != "" {
			q.Set("alpn", alpn)
		}
	}
	if path := stringFromAny(proxy["path"]); path != "" {
		q.Set("path", path)
	}
	if headers, ok := proxy["headers"].(map[string]interface{}); ok {
		if hHost := clashHeaderHost(headers); hHost != "" {
			q.Set("host", hHost)
		}
	}
	auth := shareUserInfo(stringFromAny(proxy["username"]), stringFromAny(proxy["password"]))
	query := ""
	if len(q) > 0 {
		query = "?" + q.Encode()
	}
	name := firstNonEmpty(stringFromAny(proxy["name"]), strings.ToUpper(scheme))
	rawURL := fmt.Sprintf("%s://%s%s%s#%s", scheme, auth, net.JoinHostPort(host, strconv.Itoa(port)), query, url.QueryEscape(name))
	return parseHTTPProxy(rawURL)
}

func parseClashWireGuard(proxy map[string]interface{}) (Node, error) {
	host := stringFromAny(proxy["server"])
	port := intFromAny(proxy["port"])
	publicKey := firstNonEmpty(stringFromAny(proxy["public-key"]), stringFromAny(proxy["publicKey"]), stringFromAny(proxy["peer-public-key"]))
	psk := firstNonEmpty(stringFromAny(proxy["pre-shared-key"]), stringFromAny(proxy["preshared-key"]), stringFromAny(proxy["preSharedKey"]))
	reserved := strings.Join(stringListFromAny(proxy["reserved"]), ",")

	if peers, ok := proxy["peers"].([]interface{}); ok && len(peers) > 0 {
		if peer, ok := peers[0].(map[string]interface{}); ok {
			if host == "" {
				host = stringFromAny(peer["server"])
			}
			if port == 0 {
				port = intFromAny(peer["port"])
			}
			if publicKey == "" {
				publicKey = firstNonEmpty(stringFromAny(peer["public-key"]), stringFromAny(peer["publicKey"]))
			}
			if psk == "" {
				psk = firstNonEmpty(stringFromAny(peer["pre-shared-key"]), stringFromAny(peer["preshared-key"]))
			}
			if reserved == "" {
				reserved = strings.Join(stringListFromAny(peer["reserved"]), ",")
			}
		}
	}

	privateKey := firstNonEmpty(stringFromAny(proxy["private-key"]), stringFromAny(proxy["privateKey"]))
	var addrs []string
	for _, field := range []string{"ip", "ipv6"} {
		if v := strings.TrimSpace(stringFromAny(proxy[field])); v != "" {
			if !strings.Contains(v, "/") {
				if strings.Contains(v, ":") {
					v += "/128"
				} else {
					v += "/32"
				}
			}
			addrs = append(addrs, v)
		}
	}
	q := url.Values{}
	if publicKey != "" {
		q.Set("publickey", publicKey)
	}
	if len(addrs) > 0 {
		q.Set("address", strings.Join(addrs, ","))
	}
	if psk != "" {
		q.Set("presharedkey", psk)
	}
	if reserved != "" {
		q.Set("reserved", reserved)
	}
	if mtu := intFromAny(proxy["mtu"]); mtu > 0 {
		q.Set("mtu", strconv.Itoa(mtu))
	}
	hostPort := net.JoinHostPort(host, strconv.Itoa(port))
	name := firstNonEmpty(stringFromAny(proxy["name"]), "WireGuard")
	rawURL := fmt.Sprintf("wireguard://%s@%s?%s#%s", url.User(privateKey).String(), hostPort, q.Encode(), url.QueryEscape(name))
	return parseWireGuard(rawURL)
}

func clashTLSValue(proxy map[string]interface{}) string {
	if isTruthy(proxy["reality-opts"]) {
		return "reality"
	}
	if isTruthy(proxy["tls"]) {
		return "tls"
	}
	return stringFromAny(proxy["tls"])
}

func clashGroupNames(raw interface{}) map[string]string {
	result := map[string]string{}
	groups, ok := raw.([]interface{})
	if !ok {
		return result
	}
	for _, item := range groups {
		group, ok := item.(map[string]interface{})
		if !ok {
			continue
		}
		name := stringFromAny(group["name"])
		proxies, ok := group["proxies"].([]interface{})
		if name == "" || !ok {
			continue
		}
		for _, proxyName := range proxies {
			pn := stringFromAny(proxyName)
			if pn != "" && result[pn] == "" {
				result[pn] = name
			}
		}
	}
	return result
}

func subscriptionGroupName(sourceURL string, headers http.Header) string {
	for _, key := range []string{"Profile-Title", "profile-title", "Subscription-Title", "Group-Name", "group-name"} {
		if value := strings.TrimSpace(headers.Get(key)); value != "" {
			return decodeHeaderName(value)
		}
	}
	if u, err := url.Parse(sourceURL); err == nil {
		name := strings.TrimSpace(u.Query().Get("name"))
		if name == "" {
			name = strings.TrimSpace(u.Query().Get("tag"))
		}
		if name != "" {
			return decodeName(name, name)
		}
		if u.Host != "" {
			return u.Host
		}
	}
	return "订阅组"
}

func decodeHeaderName(value string) string {
	if decoded, err := url.QueryUnescape(value); err == nil {
		return decoded
	}
	return value
}

func decodeBase64Text(value string) (string, error) {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "\ufeff")
	value = strings.ReplaceAll(value, "\n", "")
	value = strings.ReplaceAll(value, "\r", "")
	value = strings.ReplaceAll(value, " ", "")
	if value == "" {
		return "", errors.New("内容为空")
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if data, err := enc.DecodeString(value); err == nil && len(data) > 0 {
			return string(data), nil
		}
	}
	return "", errors.New("Base64 解码失败")
}

func groupIDFromName(name string) string {
	hash := tagFromRaw("group|" + name)
	return "group-" + strings.TrimPrefix(hash, "node-")
}

func dedupeNodes(nodes []Node) []Node {
	result := make([]Node, 0, len(nodes))
	seen := map[string]bool{}
	for _, node := range nodes {
		if node.ID == "" || seen[node.ID] {
			continue
		}
		seen[node.ID] = true
		result = append(result, node)
	}
	return result
}

func dedupeGroups(groups []NodeGroup) []NodeGroup {
	result := make([]NodeGroup, 0, len(groups))
	seen := map[string]bool{}
	for _, group := range groups {
		if group.ID == "" || seen[group.ID] {
			continue
		}
		seen[group.ID] = true
		result = append(result, group)
	}
	return result
}

func compactErrors(errs []string) []string {
	result := make([]string, 0, len(errs))
	seen := map[string]bool{}
	for _, err := range errs {
		err = strings.TrimSpace(err)
		if err == "" || seen[err] {
			continue
		}
		seen[err] = true
		result = append(result, err)
		if len(result) >= 20 {
			break
		}
	}
	return result
}

func isTruthy(value interface{}) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return isTrue(v)
	default:
		return value != nil
	}
}

func firstNonZero(values ...int) int {
	for _, value := range values {
		if value != 0 {
			return value
		}
	}
	return 0
}
