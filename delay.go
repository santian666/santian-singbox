package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/proxy"
)

var delayTestURLs = []string{
	"https://www.google.com/generate_204",
	"https://www.gstatic.com/generate_204",
	"http://www.msftconnecttest.com/connecttest.txt",
	"https://cp.cloudflare.com/generate_204",
}

const delayTestSampleCount = 2

const delayTestTimeout = 3 * time.Second

const delayCoreCheckTimeout = 8 * time.Second

const fastDelayTestSampleCount = 1

const fastDelayTestTimeout = 2500 * time.Millisecond

const fastDelayCoreCheckTimeout = 8 * time.Second

const fastDelayPortWaitTimeout = 2 * time.Second

const tcpPingResolveTimeout = 2 * time.Second

const tcpPingConnectTimeout = 2 * time.Second

const defaultSpeedTestTrafficMB = 20

const defaultSpeedTestDurationSec = 3

const speedTestRequestExtraTimeout = 6 * time.Second

const speedProgressInterval = 500 * time.Millisecond

const speedTestStreams = 4

type delayTestResult struct {
	delay int
	err   error
}

type delayRuntimeOptions struct {
	timeout      time.Duration
	sampleCount  int
	checkTimeout time.Duration
	portWait     time.Duration
}

type speedProgressFunc func(SpeedProgress)

type speedSampleFunc func(float64)

type speedTestConfig struct {
	trafficMB   int
	durationSec int
	bytes       int
	duration    time.Duration
}

var countryNames = map[string]string{
	"HK": "香港",
	"TW": "台湾",
	"MO": "澳门",
	"JP": "日本",
	"SG": "新加坡",
	"US": "美国",
	"KR": "韩国",
	"GB": "英国",
	"UK": "英国",
	"DE": "德国",
	"FR": "法国",
	"IT": "意大利",
	"ES": "西班牙",
	"CH": "瑞士",
	"SE": "瑞典",
	"NO": "挪威",
	"FI": "芬兰",
	"DK": "丹麦",
	"IE": "爱尔兰",
	"PL": "波兰",
	"PT": "葡萄牙",
	"CA": "加拿大",
	"AU": "澳大利亚",
	"IN": "印度",
	"MY": "马来西亚",
	"TH": "泰国",
	"VN": "越南",
	"PH": "菲律宾",
	"ID": "印度尼西亚",
	"AE": "阿联酋",
	"RU": "俄罗斯",
	"UA": "乌克兰",
	"CN": "中国",
	"NL": "荷兰",
	"TR": "土耳其",
	"BR": "巴西",
	"MX": "墨西哥",
	"AR": "阿根廷",
	"CL": "智利",
	"ZA": "南非",
}

var cloudflareColoCountryCodes = map[string]string{
	"HKG": "HK",
	"TPE": "TW",
	"NRT": "JP",
	"KIX": "JP",
	"SIN": "SG",
	"ICN": "KR",
	"LAX": "US",
	"SJC": "US",
	"SEA": "US",
	"DFW": "US",
	"ORD": "US",
	"JFK": "US",
	"IAD": "US",
	"LHR": "GB",
	"FRA": "DE",
	"CDG": "FR",
	"AMS": "NL",
	"SYD": "AU",
	"MEL": "AU",
	"YYZ": "CA",
	"YVR": "CA",
}

const maxCountryCacheEntries = 2048

var countryCache = struct {
	sync.RWMutex
	values map[string]string
}{values: make(map[string]string)}

type tcpPingResolveCall struct {
	done chan struct{}
	ip   string
	err  error
}

type tcpPingDNSCacheItem struct {
	ip        string
	expiresAt time.Time
}

var tcpPingDNSCache = struct {
	sync.RWMutex
	items map[string]tcpPingDNSCacheItem
}{items: make(map[string]tcpPingDNSCacheItem)}

var tcpPingResolveState = struct {
	sync.Mutex
	calls map[string]*tcpPingResolveCall
}{calls: make(map[string]*tcpPingResolveCall)}

var lookupTCPPingIP = net.DefaultResolver.LookupIPAddr

var temporaryDelayCoreSlots = make(chan struct{}, temporaryCoreDelayTestMaxConcurrency)

type geoResponse struct {
	IP          string
	Country     string
	CountryCode string
}

func defaultSpeedTestConfig() speedTestConfig {
	return speedTestConfig{
		trafficMB:   defaultSpeedTestTrafficMB,
		durationSec: defaultSpeedTestDurationSec,
		bytes:       defaultSpeedTestTrafficMB * 1000 * 1000,
		duration:    time.Duration(defaultSpeedTestDurationSec) * time.Second,
	}
}

func delayRuntimeFromOptions(options SpeedTestOptions) delayRuntimeOptions {
	opts := delayRuntimeOptions{
		timeout:      delayTestTimeout,
		sampleCount:  delayTestSampleCount,
		checkTimeout: delayCoreCheckTimeout,
		portWait:     5 * time.Second,
	}
	if options.FastDelay {
		opts = delayRuntimeOptions{
			timeout:      fastDelayTestTimeout,
			sampleCount:  fastDelayTestSampleCount,
			checkTimeout: fastDelayCoreCheckTimeout,
			portWait:     fastDelayPortWaitTimeout,
		}
	}
	if options.CustomTimeout > 0 {
		opts.timeout = options.CustomTimeout
		if opts.checkTimeout > options.CustomTimeout+2*time.Second {
			opts.checkTimeout = options.CustomTimeout + 2*time.Second
		}
	}
	return opts
}

func normalizeSpeedTestOptions(options SpeedTestOptions) (speedTestConfig, error) {
	if options.TrafficMB == 0 {
		options.TrafficMB = defaultSpeedTestTrafficMB
	}
	if options.DurationSec == 0 {
		options.DurationSec = defaultSpeedTestDurationSec
	}
	if options.TrafficMB != 20 && options.TrafficMB != 50 && options.TrafficMB != 100 && options.TrafficMB != 200 {
		return speedTestConfig{}, errors.New("测速流量只能选择 20M、50M、100M、200M")
	}
	if options.DurationSec != 3 && options.DurationSec != 5 && options.DurationSec != 8 {
		return speedTestConfig{}, errors.New("测速时间只能选择 3s、5s、8s")
	}
	return speedTestConfig{
		trafficMB:   options.TrafficMB,
		durationSec: options.DurationSec,
		bytes:       options.TrafficMB * 1000 * 1000,
		duration:    time.Duration(options.DurationSec) * time.Second,
	}, nil
}

func (m *SingBoxManager) testNodeDelayViaClashAPI(tag string, testURL string, timeout time.Duration) (int, error) {
	return m.testNodeDelayViaClashAPIContext(context.Background(), tag, testURL, timeout)
}

func (m *SingBoxManager) testNodeDelayViaClashAPIContext(ctx context.Context, tag string, testURL string, timeout time.Duration) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !m.Running() {
		return 0, errors.New("sing-box 内核未运行")
	}
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return 0, errors.New("节点 tag 不能为空")
	}
	if timeout <= 0 {
		timeout = delayTestTimeout
	}
	targets := tunConnectivityProbeURLs[:2]
	if strings.TrimSpace(testURL) != "" {
		targets = []string{strings.TrimSpace(testURL)}
	}
	// 两个目标共用截止时间，首站异常不能让整批测速耗时翻倍。
	ctx, cancel := context.WithTimeout(ctx, timeout+1200*time.Millisecond)
	defer cancel()
	escapedTag := url.PathEscape(strings.ReplaceAll(tag, "/", "%2F"))
	var lastErr error
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		end, _ := ctx.Deadline()
		budget := time.Until(end)
		if i+1 < len(targets) {
			budget = min(timeout+200*time.Millisecond, budget*2/3)
		}
		if budget <= 0 {
			return 0, context.DeadlineExceeded
		}
		timeoutMS := max(1, min(timeout, budget*9/10).Milliseconds())
		apiURL := fmt.Sprintf("http://%s/proxies/%s/delay?url=%s&timeout=%d",
			clashAPIAddress,
			escapedTag,
			url.QueryEscape(target),
			timeoutMS,
		)
		client := http.Client{Transport: clashAPIHTTPTransport, Timeout: budget}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
		if err != nil {
			lastErr = err
			continue
		}
		m.applyClashAuth(req)
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if isClashAPIDialError(err) {
				return 0, err
			}
			lastErr = err
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return 0, fmt.Errorf("Clash API 延迟测试返回 HTTP %d", resp.StatusCode)
		}
		if err != nil {
			lastErr = err
			continue
		}
		var res struct {
			Delay   *int   `json:"delay"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(data, &res); err != nil {
			lastErr = fmt.Errorf("解析 Clash API 延迟响应失败：%w", err)
			continue
		}
		if resp.StatusCode != http.StatusOK || res.Delay == nil || *res.Delay < 0 || (res.Message != "" && *res.Delay == 0) {
			if res.Message != "" {
				lastErr = errors.New(res.Message)
			} else if resp.StatusCode == http.StatusOK {
				lastErr = errors.New("Clash API 未返回有效延迟")
			} else {
				lastErr = fmt.Errorf("Clash API 延迟测试返回 HTTP %d", resp.StatusCode)
			}
			if isClashAPINotFoundError(lastErr) {
				return 0, lastErr
			}
			continue
		}
		return max(1, *res.Delay), nil
	}
	if lastErr != nil {
		return 0, lastErr
	}
	return 0, errors.New("延迟测试超时或失败")
}

func (m *SingBoxManager) TestNode(node Node) (int, error) {
	return m.TestNodeWithOptions(node, SpeedTestOptions{})
}

func (m *SingBoxManager) TestNodeWithOptions(node Node, options SpeedTestOptions) (int, error) {
	result, err := m.TestNodeMetricWithProgressAndOptions(node, "delay", nil, options)
	if err != nil {
		return 0, err
	}
	return result.DelayMS, nil
}

func (m *SingBoxManager) TestNodeMetric(node Node, metric string) (SpeedResult, error) {
	return m.TestNodeMetricWithProgress(node, metric, nil)
}

func (m *SingBoxManager) TestNodeMetricWithProgress(node Node, metric string, progress speedProgressFunc) (SpeedResult, error) {
	return m.TestNodeMetricWithProgressAndOptions(node, metric, progress, SpeedTestOptions{})
}

func (m *SingBoxManager) TestNodeMetricWithProgressAndOptions(node Node, metric string, progress speedProgressFunc, options SpeedTestOptions) (SpeedResult, error) {
	if node.ID == "" {
		return SpeedResult{}, errors.New("节点无效")
	}
	result := SpeedResult{
		ID:          node.ID,
		Name:        node.Name,
		Type:        node.Type,
		Address:     node.Address,
		Port:        node.Port,
		Country:     node.Country,
		PingAddress: node.Address,
	}
	if metric == "ping" {
		// TCP 延迟测试严格采用本地物理网络直连，确保测量真实网络时延
		ping, err := testNodePing(node)
		if err != nil {
			return SpeedResult{}, err
		}
		result.PingMS = ping
		result.DelayMS = ping
		return result, nil
	}
	if metric != "delay" && metric != "url" && metric != "ip" && metric != "speed" {
		return SpeedResult{}, errors.New("测速类型无效")
	}
	speedConfig := defaultSpeedTestConfig()
	delayRuntime := delayRuntimeFromOptions(options)
	if metric == "speed" {
		var err error
		speedConfig, err = normalizeSpeedTestOptions(options)
		if err != nil {
			return SpeedResult{}, err
		}
	}
	if (metric == "delay" || metric == "url") && m.Running() && !options.UseSystemProxy && m.RuntimeHasOutbound(nodeOutboundTag(node)) {
		delay, err := m.testNodeDelayViaClashAPI(nodeOutboundTag(node), "", delayRuntime.timeout)
		if err == nil {
			result.URLDelayMS = delay
			result.DelayMS = delay
			return result, nil
		}
		if !isClashAPIDialError(err) && !isClashAPINotFoundError(err) {
			return SpeedResult{}, err
		}
	}
	if !options.PreferCore {
		upstreamPort := 0
		if options.UseSystemProxy {
			upstreamPort = m.getSOCKS5TestProxyPort()
		}
		nativeTimeout := nativeProxyTimeout(options)
		if metric == "speed" && nativeTimeout < 6*time.Second {
			nativeTimeout = 6 * time.Second
		}
		client, ok, err := buildNativeProxyClientWithUpstreamTimeout(node, upstreamPort, nativeTimeout)
		if err != nil {
			return SpeedResult{}, err
		}
		if ok {
			return testNodeMetricWithClient(result, client, metric, progress, speedConfig, delayRuntime)
		}
	}
	temporaryDelayCoreSlots <- struct{}{}
	defer func() { <-temporaryDelayCoreSlots }()
	delayCorePath := m.corePath
	if _, err := os.Stat(delayCorePath); err != nil {
		return SpeedResult{}, fmt.Errorf("未找到延迟测试内核：%s", delayCorePath)
	}
	port, err := pickFreePort()
	if err != nil {
		return SpeedResult{}, err
	}
	upstreamPort := 0
	if options.UseSystemProxy {
		upstreamPort = m.getSOCKS5TestProxyPort()
	}
	directDNSServer := ""
	if resolveDirectDNSPlanFunc != nil {
		directDNSServer = resolveDirectDNSPlanFunc(m.logger).Direct.Server
	}
	dataDir := filepath.Join(m.rootDir, "data")
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return SpeedResult{}, err
	}
	config := buildDelayConfigWithUpstreamAndDNS(node, port, upstreamPort, directDNSServer)
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return SpeedResult{}, err
	}
	tmpFile, err := os.CreateTemp(dataDir, "delay-*.json")
	if err != nil {
		return SpeedResult{}, err
	}
	configPath := tmpFile.Name()
	_, writeErr := tmpFile.Write(data)
	closeErr := tmpFile.Close()
	if writeErr != nil {
		_ = os.Remove(configPath)
		return SpeedResult{}, writeErr
	}
	if closeErr != nil {
		_ = os.Remove(configPath)
		return SpeedResult{}, closeErr
	}
	defer os.Remove(configPath)

	checkCtx, checkCancel := context.WithTimeout(context.Background(), delayRuntime.checkTimeout)
	defer checkCancel()
	if out, err := runTransientSingBoxCommand(checkCtx, m.rootDir, delayCorePath, directNetworkEnv(os.Environ()), true, "check", "-c", configPath); err != nil {
		if checkCtx.Err() == context.DeadlineExceeded {
			return SpeedResult{}, errors.New("节点配置检查超时")
		}
		return SpeedResult{}, fmt.Errorf("节点配置检查失败：%s", trimForLog(string(out)))
	}

	runArgs := []string{"run", "-c", configPath}
	cmd := exec.Command(delayCorePath, runArgs...)
	cmd.Dir = m.rootDir
	cmd.Env = directNetworkEnv(os.Environ())
	hideCommandWindow(cmd)
	if err := cmd.Start(); err != nil {
		return SpeedResult{}, err
	}
	testPID := 0
	if cmd.Process != nil {
		testPID = cmd.Process.Pid
		registerTransientSingBoxPID(testPID)
	}
	processJob, _ := createKillOnCloseJob(cmd.Process)
	defer func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		unregisterTransientSingBoxPID(testPID)
		closeKillOnCloseJob(processJob)
	}()
	if err := waitPort("127.0.0.1", port, delayRuntime.portWait); err != nil {
		return SpeedResult{}, fmt.Errorf("测试代理端口未就绪：%w", err)
	}

	client, err := buildLocalSOCKS5Client(port, delayRuntime.timeout)
	if err != nil {
		return SpeedResult{}, err
	}
	switch metric {
	case "delay", "url":
		return testNodeMetricWithClient(result, client, metric, progress, speedConfig, delayRuntime)
	case "ip":
		return testNodeMetricWithClient(result, client, metric, progress, speedConfig, delayRuntime)
	case "speed":
		return testNodeMetricWithClient(result, client, metric, progress, speedConfig, delayRuntime)
	default:
		return SpeedResult{}, errors.New("测速类型无效")
	}
}

func testNodeMetricWithClient(result SpeedResult, client *http.Client, metric string, progress speedProgressFunc, speedConfig speedTestConfig, delayRuntime delayRuntimeOptions) (SpeedResult, error) {
	switch metric {
	case "delay", "url":
		delayClient := *client
		delayClient.Timeout = delayRuntime.timeout
		delay, err := testDelay(&delayClient, delayRuntime)
		if err != nil {
			return SpeedResult{}, err
		}
		result.URLDelayMS = delay
		result.DelayMS = delay
	case "ip":
		ip, country, err := testOutboundInfo(client)
		if err != nil {
			return SpeedResult{}, err
		}
		result.OutboundIP = ip
		result.Country = firstNonEmpty(country, result.Country)
	case "speed":
		speedClient := *client
		speedClient.Timeout = speedConfig.duration + speedTestRequestExtraTimeout
		testLabel := fmt.Sprintf("%dM / %ds", speedConfig.trafficMB, speedConfig.durationSec)
		emitSpeedProgress(progress, result, "download", fmt.Sprintf("正在测试下载速度（%s）", testLabel), 0, 0)
		download, err := testDownload(&speedClient, speedConfig, func(mbps float64) {
			emitSpeedProgress(progress, result, "download", fmt.Sprintf("下载 %.2f Mbps（%s）", mbps, testLabel), mbps, 0)
		})
		if err != nil {
			return SpeedResult{}, fmt.Errorf("下载测速失败：%w", err)
		}
		result.DownloadMbps = download
		emitSpeedProgress(progress, result, "upload", fmt.Sprintf("下载 %.2f Mbps，正在测试上传（%s）", download, testLabel), download, 0)
		upload, err := testUpload(&speedClient, speedConfig, func(mbps float64) {
			emitSpeedProgress(progress, result, "upload", fmt.Sprintf("下载 %.2f Mbps，上传 %.2f Mbps（%s）", download, mbps, testLabel), download, mbps)
		})
		if err != nil {
			return SpeedResult{}, fmt.Errorf("上传测速失败：%w", err)
		}
		result.UploadMbps = upload
		emitSpeedProgress(progress, result, "done", fmt.Sprintf("下载 %.2f Mbps，上传 %.2f Mbps", download, upload), download, upload)
	default:
		return SpeedResult{}, errors.New("测速类型无效")
	}
	return result, nil
}

func emitSpeedProgress(progress speedProgressFunc, result SpeedResult, phase string, status string, download float64, upload float64) {
	if progress == nil {
		return
	}
	progress(SpeedProgress{
		ID:           result.ID,
		Raw:          "",
		Name:         result.Name,
		Phase:        phase,
		Status:       status,
		DownloadMbps: download,
		UploadMbps:   upload,
	})
}

func testNodePing(node Node) (int, error) {
	return testNodePingWithUpstream(node, 0)
}

func testNodePingWithUpstream(node Node, upstreamPort int) (int, error) {
	if node.Port > 0 {
		return testTCPAddressWithUpstream(node.Address, node.Port, upstreamPort)
	}
	if upstreamPort > 0 {
		return testTCPAddressWithUpstream(node.Address, 80, upstreamPort)
	}
	return testPingAddress(node.Address)
}

func testTCPAddress(address string, port int) (int, error) {
	return testTCPAddressWithUpstream(address, port, 0)
}

func testTCPAddressWithUpstream(address string, port int, upstreamPort int) (int, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return 0, errors.New("TCP 测试地址为空")
	}
	if port <= 0 || port > 65535 {
		return 0, errors.New("TCP 测试端口无效")
	}
	if upstreamPort > 0 {
		if !localProxyReady(upstreamPort) {
			return 0, fmt.Errorf("代理测试需要先启动本地代理端口：127.0.0.1:%d", upstreamPort)
		}
		dialer, err := proxy.SOCKS5("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(upstreamPort)), nil, &net.Dialer{Timeout: tcpPingConnectTimeout})
		if err != nil {
			return 0, fmt.Errorf("连接本地代理失败：%w", err)
		}
		type dialRes struct {
			conn net.Conn
			err  error
		}
		ch := make(chan dialRes, 1)
		start := time.Now()
		go func() {
			c, e := dialer.Dial("tcp", net.JoinHostPort(address, strconv.Itoa(port)))
			ch <- dialRes{conn: c, err: e}
		}()
		select {
		case r := <-ch:
			if r.err != nil {
				return 0, fmt.Errorf("通过代理测试 TCP 失败：%w", r.err)
			}
			_ = r.conn.Close()
			delay := int(time.Since(start).Milliseconds())
			if delay < 1 {
				delay = 1
			}
			return delay, nil
		case <-time.After(tcpPingConnectTimeout):
			go func() {
				if r := <-ch; r.conn != nil {
					_ = r.conn.Close()
				}
			}()
			return 0, errors.New("通过代理测试 TCP 超时")
		}
	}
	resolvedAddress, err := resolveTCPPingAddress(address)
	if err != nil {
		return 0, fmt.Errorf("TCP 地址解析失败：%w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), tcpPingConnectTimeout)
	defer cancel()
	dialer := newDirectPhysicalDialerForTarget(net.ParseIP(resolvedAddress), tcpPingConnectTimeout)
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(resolvedAddress, strconv.Itoa(port)))
	if err != nil {
		return 0, fmt.Errorf("TCP 连接失败：%w", err)
	}
	_ = conn.Close()
	delay := int(time.Since(start).Milliseconds())
	if delay < 1 {
		delay = 1
	}
	return delay, nil
}

func resolveTCPPingAddress(address string) (string, error) {
	host := strings.Trim(strings.TrimSpace(address), "[]")
	if ip := net.ParseIP(host); ip != nil {
		if isFakeIPv4(ip) {
			return "", fmt.Errorf("目标地址属于 TUN FakeIP 保留段，无法用于本地测试：%s", host)
		}
		return ip.String(), nil
	}
	key := strings.ToLower(host)

	// 1. 优先读取 5 分钟 DNS 解析缓存，大幅提升批量节点测速效率（同域名仅需解析一次）
	tcpPingDNSCache.RLock()
	if cached, ok := tcpPingDNSCache.items[key]; ok && time.Now().Before(cached.expiresAt) {
		tcpPingDNSCache.RUnlock()
		return cached.ip, nil
	}
	tcpPingDNSCache.RUnlock()

	tcpPingResolveState.Lock()
	if call, ok := tcpPingResolveState.calls[key]; ok {
		tcpPingResolveState.Unlock()
		<-call.done
		return call.ip, call.err
	}
	call := &tcpPingResolveCall{done: make(chan struct{})}
	tcpPingResolveState.calls[key] = call
	tcpPingResolveState.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), tcpPingResolveTimeout)
	resolved, err := resolveDirectPhysicalIP(ctx, host)
	cancel()
	call.ip = resolved
	call.err = err

	// 清缓存前启动的查询只通知原等待者，不回填旧结果。
	tcpPingResolveState.Lock()
	current := tcpPingResolveState.calls[key] == call
	if current && err == nil && resolved != "" {
		now := time.Now()
		tcpPingDNSCache.Lock()
		if len(tcpPingDNSCache.items) >= 2048 {
			for k, item := range tcpPingDNSCache.items {
				if now.After(item.expiresAt) {
					delete(tcpPingDNSCache.items, k)
				}
			}
			if len(tcpPingDNSCache.items) >= 2048 {
				tcpPingDNSCache.items = make(map[string]tcpPingDNSCacheItem, 256)
			}
		}
		tcpPingDNSCache.items[key] = tcpPingDNSCacheItem{
			ip:        resolved,
			expiresAt: now.Add(5 * time.Minute),
		}
		tcpPingDNSCache.Unlock()
	}

	if current {
		delete(tcpPingResolveState.calls, key)
	}
	close(call.done)
	tcpPingResolveState.Unlock()
	return call.ip, call.err
}

func clearTestDNSCache() {
	tcpPingResolveState.Lock()
	clear(tcpPingResolveState.calls)
	tcpPingDNSCache.Lock()
	clear(tcpPingDNSCache.items)
	tcpPingDNSCache.Unlock()
	tcpPingResolveState.Unlock()
	invalidateDirectDNSCache()
}

func preferredTCPPingIP(addresses []net.IPAddr) (string, error) {
	for _, address := range addresses {
		if ipv4 := address.IP.To4(); ipv4 != nil && !isFakeIPv4(ipv4) {
			return ipv4.String(), nil
		}
	}
	for _, address := range addresses {
		if address.IP != nil && !isFakeIPv4(address.IP) {
			return address.IP.String(), nil
		}
	}
	return "", errors.New("域名没有可用 IP 地址（或被 TUN FakeIP 拦截）")
}

func testPingAddress(address string) (int, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return 0, errors.New("Ping 地址为空")
	}
	if strings.HasPrefix(address, "-") || strings.ContainsAny(address, " \t\r\n/\\;|&") {
		return 0, errors.New("Ping 地址格式无效")
	}
	if resolved, err := resolveTCPPingAddress(address); err == nil && resolved != "" {
		address = resolved
	}
	if strings.HasPrefix(address, "-") {
		return 0, errors.New("Ping 地址格式无效")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()

	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "ping", "-n", "1", "-w", "1000", address)
	} else {
		cmd = exec.CommandContext(ctx, "ping", "-c", "1", "-W", "1", address)
	}
	hideCommandWindow(cmd)
	cmd.Env = directNetworkEnv(os.Environ())
	out, err := cmd.CombinedOutput()
	text := string(out)
	if ctx.Err() == context.DeadlineExceeded {
		return 0, errors.New("Ping 超时")
	}
	if delay, ok := parsePingDelay(text); ok {
		return delay, nil
	}
	if err != nil {
		return 0, fmt.Errorf("Ping 失败：%s", trimForLog(text))
	}
	return 0, errors.New("未解析到 Ping 延迟")
}

func parsePingDelay(output string) (int, bool) {
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:time|时间)[=<]\s*(\d+)\s*ms`),
		regexp.MustCompile(`(?i)(?:average|平均)\s*=\s*(\d+)\s*ms`),
	}
	for _, pattern := range patterns {
		match := pattern.FindStringSubmatch(output)
		if len(match) < 2 {
			continue
		}
		delay, err := strconv.Atoi(match[1])
		if err == nil {
			if delay < 1 {
				delay = 1
			}
			return delay, true
		}
	}
	return 0, false
}

func lookupIPCountry(value string) string {
	ip := net.ParseIP(strings.TrimSpace(value))
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() {
		return ""
	}
	cacheKey := ip.String()
	if cached, ok := loadCountryCache(cacheKey); ok {
		return cached
	}
	client := http.Client{Timeout: 1500 * time.Millisecond}
	country := lookupIPCountryWithClient(&client, cacheKey)
	if country != "" {
		storeCountryCache(cacheKey, country)
	}
	return country
}

func loadCountryCache(key string) (string, bool) {
	countryCache.RLock()
	value, ok := countryCache.values[key]
	countryCache.RUnlock()
	return value, ok
}

func storeCountryCache(key, value string) {
	countryCache.Lock()
	if _, exists := countryCache.values[key]; !exists && len(countryCache.values) >= maxCountryCacheEntries {
		clear(countryCache.values)
	}
	countryCache.values[key] = value
	countryCache.Unlock()
}

func lookupIPCountryWithClient(client *http.Client, ip string) string {
	escapedIP := url.PathEscape(ip)
	services := []struct {
		endpoint string
		decode   func(io.Reader) (geoResponse, error)
	}{
		{"https://ipwho.is/" + escapedIP, decodeIPWhoisGeo},
		{"https://ipapi.co/" + escapedIP + "/json/", decodeIPAPICoGeo},
		{"http://ip-api.com/json/" + escapedIP + "?fields=status,country,countryCode", decodeIPAPIGeo},
	}
	for _, service := range services {
		data, err := requestGeo(client, service.endpoint, service.decode)
		if err != nil {
			continue
		}
		if country := geoCountryName(data.CountryCode, data.Country); country != "" {
			return country
		}
	}
	return ""
}

func buildNativeProxyClient(node Node) (*http.Client, bool, error) {
	return buildNativeProxyClientWithUpstream(node, 0)
}

func (m *SingBoxManager) buildNativeProxyClient(node Node) (*http.Client, bool, error) {
	return buildNativeProxyClientWithUpstream(node, 0)
}

func buildNativeProxyClientWithUpstream(node Node, upstreamPort int) (*http.Client, bool, error) {
	return buildNativeProxyClientWithUpstreamTimeout(node, upstreamPort, 4*time.Second)
}

func nativeProxyTimeout(options SpeedTestOptions) time.Duration {
	if options.CustomTimeout > 0 {
		return options.CustomTimeout
	}
	if options.FastDelay {
		return fastDelayTestTimeout
	}
	return 4 * time.Second
}

func buildNativeProxyClientWithUpstreamTimeout(node Node, upstreamPort int, timeout time.Duration) (*http.Client, bool, error) {
	if timeout <= 0 {
		timeout = fastDelayTestTimeout
	}
	proxyType := strings.ToLower(firstNonEmpty(stringFromAny(node.Outbound["type"]), node.Type))
	switch proxyType {
	case "socks", "socks5":
		dialer, err := buildSOCKS5Dialer(node, upstreamPort, timeout)
		if err != nil {
			return nil, true, err
		}
		return &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				DialContext:           dialContextFromProxy(dialer),
				DisableKeepAlives:     true,
				TLSHandshakeTimeout:   timeout,
				ResponseHeaderTimeout: timeout,
			},
		}, true, nil
	case "http", "https":
		proxyURL, err := buildHTTPProxyURL(node)
		if err != nil {
			return nil, true, err
		}
		if upstreamPort > 0 {
			if !localProxyReady(upstreamPort) {
				return nil, true, fmt.Errorf("HTTP 代理测试需要先启动本地代理端口：127.0.0.1:%d", upstreamPort)
			}
			upstreamDialer, err := proxy.SOCKS5("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(upstreamPort)), nil, &net.Dialer{Timeout: timeout})
			if err != nil {
				return nil, true, err
			}
			return &http.Client{
				Timeout: timeout,
				Transport: &http.Transport{
					Proxy:                 http.ProxyURL(proxyURL),
					DialContext:           dialContextFromProxy(upstreamDialer),
					DisableKeepAlives:     true,
					TLSHandshakeTimeout:   timeout,
					ResponseHeaderTimeout: timeout,
				},
			}, true, nil
		}
		directDialer := directPhysicalProxyDialer{timeout: timeout}
		return &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				Proxy:                 http.ProxyURL(proxyURL),
				DialContext:           directDialer.DialContext,
				DisableKeepAlives:     true,
				TLSHandshakeTimeout:   timeout,
				ResponseHeaderTimeout: timeout,
			},
		}, true, nil
	default:
		return nil, false, nil
	}
}

var (
	sharedLocalProxyTransportMu   sync.Mutex
	sharedLocalProxyTransportPort int
	sharedLocalProxyTransportInst *http.Transport
)

func resetSharedLocalProxyTransport() {
	sharedLocalProxyTransportMu.Lock()
	tr := sharedLocalProxyTransportInst
	sharedLocalProxyTransportInst = nil
	sharedLocalProxyTransportPort = 0
	sharedLocalProxyTransportMu.Unlock()
	if tr != nil {
		tr.CloseIdleConnections()
	}
}

func sharedLocalMixedProxyTransport(mixedPort int) (*http.Transport, error) {
	if mixedPort <= 0 || mixedPort > 65535 {
		return nil, fmt.Errorf("本地代理端口 %d 无效", mixedPort)
	}
	sharedLocalProxyTransportMu.Lock()
	defer sharedLocalProxyTransportMu.Unlock()
	if sharedLocalProxyTransportInst != nil && sharedLocalProxyTransportPort == mixedPort {
		return sharedLocalProxyTransportInst, nil
	}
	if sharedLocalProxyTransportInst != nil {
		old := sharedLocalProxyTransportInst
		go old.CloseIdleConnections()
	}
	proxyURL := &url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(mixedPort))}
	tr := &http.Transport{
		Proxy:               http.ProxyURL(proxyURL),
		DialContext:         (&net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout: 4 * time.Second,
		MaxIdleConns:        4,
		MaxIdleConnsPerHost: 2,
		IdleConnTimeout:     45 * time.Second,
		DisableKeepAlives:   false,
	}
	sharedLocalProxyTransportPort = mixedPort
	sharedLocalProxyTransportInst = tr
	return tr, nil
}

func localMixedProxyHTTPClient(mixedPort int, timeout time.Duration) (*http.Client, error) {
	tr, err := sharedLocalMixedProxyTransport(mixedPort)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}, nil
}

func isSOCKS5Node(node Node) bool {
	proxyType := strings.ToLower(firstNonEmpty(stringFromAny(node.Outbound["type"]), node.Type))
	return proxyType == "socks" || proxyType == "socks5"
}

func usesNativeProxyClient(node Node) bool {
	proxyType := strings.ToLower(firstNonEmpty(stringFromAny(node.Outbound["type"]), node.Type))
	return proxyType == "socks" || proxyType == "socks5" || proxyType == "http" || proxyType == "https"
}

func buildSOCKS5Dialer(node Node, upstreamPort int, timeout time.Duration) (proxy.Dialer, error) {
	if timeout <= 0 {
		timeout = fastDelayTestTimeout
	}
	host := strings.TrimSpace(firstNonEmpty(stringFromAny(node.Outbound["server"]), node.Address))
	port := intFromAny(node.Outbound["server_port"])
	if port == 0 {
		port = node.Port
	}
	if host == "" || port <= 0 || port > 65535 {
		return nil, errors.New("SOCKS5 节点地址或端口无效")
	}
	username := stringFromAny(node.Outbound["username"])
	password := stringFromAny(node.Outbound["password"])
	var auth *proxy.Auth
	if username != "" || password != "" {
		auth = &proxy.Auth{User: username, Password: password}
	}
	if upstreamPort > 0 {
		if !localProxyReady(upstreamPort) {
			return nil, fmt.Errorf("SOCKS5 测试需要先启动本地系统代理端口：127.0.0.1:%d", upstreamPort)
		}
		upstream, err := proxy.SOCKS5("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(upstreamPort)), nil, &net.Dialer{Timeout: timeout})
		if err != nil {
			return nil, err
		}
		return proxy.SOCKS5("tcp", net.JoinHostPort(host, strconv.Itoa(port)), auth, upstream)
	}
	return proxy.SOCKS5("tcp", net.JoinHostPort(host, strconv.Itoa(port)), auth, directPhysicalProxyDialer{timeout: timeout})
}

// directPhysicalProxyDialer 在本地直连测速时通过防 FakeIP 污染解析并绑定物理网卡，
// 既避免临时粘贴或尚未重载进运行规则的域名节点被解析成 198.18.0.0/15，又免除大流量测速经过 TUN 用户态栈的开销。
type directPhysicalProxyDialer struct {
	timeout time.Duration
}

func (d directPhysicalProxyDialer) Dial(network, addr string) (net.Conn, error) {
	timeout := d.timeout
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, addr)
}

func (d directPhysicalProxyDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	timeout := d.timeout
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, addr)
	}
	cleanHost := strings.Trim(strings.TrimSpace(host), "[]")
	if parsedIP := net.ParseIP(cleanHost); parsedIP != nil {
		if isFakeIPv4(parsedIP) {
			return nil, fmt.Errorf("目标代理地址属于 TUN FakeIP 保留段，无法用于本地直连测速：%s", cleanHost)
		}
		if parsedIP.IsLoopback() || parsedIP.IsUnspecified() {
			return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, addr)
		}
		return newDirectPhysicalDialerForTarget(parsedIP, timeout).DialContext(ctx, network, net.JoinHostPort(parsedIP.String(), portStr))
	}
	if strings.EqualFold(cleanHost, "localhost") {
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, network, addr)
	}
	resolvedIPStr, err := resolveTCPPingAddress(cleanHost)
	if err != nil {
		return nil, err
	}
	targetIP := net.ParseIP(resolvedIPStr)
	return newDirectPhysicalDialerForTarget(targetIP, timeout).DialContext(ctx, network, net.JoinHostPort(resolvedIPStr, portStr))
}

func buildHTTPProxyURL(node Node) (*url.URL, error) {
	host := strings.TrimSpace(firstNonEmpty(stringFromAny(node.Outbound["server"]), node.Address))
	port := intFromAny(node.Outbound["server_port"])
	if port == 0 {
		port = node.Port
	}
	if host == "" || port <= 0 || port > 65535 {
		return nil, errors.New("HTTP 代理节点地址或端口无效")
	}
	scheme := "http"
	if strings.EqualFold(node.Type, "https") {
		scheme = "https"
	}
	if tlsConfig, ok := node.Outbound["tls"].(map[string]interface{}); ok && tlsConfig["enabled"] == true {
		scheme = "https"
	}
	proxyURL := &url.URL{Scheme: scheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}
	username := stringFromAny(node.Outbound["username"])
	password := stringFromAny(node.Outbound["password"])
	if username != "" || password != "" {
		proxyURL.User = url.UserPassword(username, password)
	}
	return proxyURL, nil
}

func dialContextFromProxy(dialer proxy.Dialer) func(context.Context, string, string) (net.Conn, error) {
	if cd, ok := dialer.(proxy.ContextDialer); ok {
		return cd.DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		type dialResult struct {
			conn net.Conn
			err  error
		}
		done := make(chan dialResult, 1)
		go func() {
			conn, err := dialer.Dial(network, address)
			select {
			case done <- dialResult{conn: conn, err: err}:
			case <-ctx.Done():
				if conn != nil {
					_ = conn.Close()
				}
			}
		}()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result := <-done:
			return result.conn, result.err
		}
	}
}

func testDelay(client *http.Client, options delayRuntimeOptions) (int, error) {
	if len(delayTestURLs) == 0 {
		return 0, errors.New("URL 延迟测试地址为空")
	}
	ctx, cancel := context.WithTimeout(context.Background(), options.timeout)
	defer cancel()
	results := make(chan delayTestResult, len(delayTestURLs))
	for _, target := range delayTestURLs {
		target := target
		go func() {
			delay, err := requestBestDelay(ctx, client, target, options.sampleCount)
			results <- delayTestResult{delay: delay, err: err}
		}()
	}
	var lastErr error
	for range delayTestURLs {
		var result delayTestResult
		select {
		case result = <-results:
		case <-ctx.Done():
			return 0, fmt.Errorf("URL 延迟测试超时：%w", ctx.Err())
		}
		if result.err == nil {
			cancel()
			return result.delay, nil
		}
		lastErr = result.err
	}
	return 0, fmt.Errorf("所有 URL 延迟测试地址失败：%w", lastErr)
}

func requestBestDelay(ctx context.Context, client *http.Client, target string, sampleCount int) (int, error) {
	best := 0
	var lastErr error
	if sampleCount < 1 {
		sampleCount = 1
	}
	for i := 0; i < sampleCount; i++ {
		sampleCtx, cancel := delaySampleContext(ctx, sampleCount-i)
		delay, err := requestDelay(sampleCtx, client, target)
		cancel()
		if err != nil {
			lastErr = err
			continue
		}
		if best == 0 || delay < best {
			best = delay
		}
	}
	if best > 0 {
		return best, nil
	}
	return 0, lastErr
}

func delaySampleContext(parent context.Context, remainingSamples int) (context.Context, context.CancelFunc) {
	if remainingSamples < 1 {
		remainingSamples = 1
	}
	deadline, ok := parent.Deadline()
	if !ok {
		return context.WithCancel(parent)
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, remaining/time.Duration(remainingSamples))
}

func requestDelay(ctx context.Context, client *http.Client, target string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", stealthBrowserUserAgent)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	delay := int(time.Since(start).Milliseconds())
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusProxyAuthRequired || resp.StatusCode >= 500 {
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if delay < 1 {
		delay = 1
	}
	return delay, nil
}

func buildLocalSOCKS5Client(port int, timeout time.Duration) (*http.Client, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("本地 SOCKS5 端口 %d 无效", port)
	}
	dialer, err := proxy.SOCKS5("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil, &net.Dialer{Timeout: timeout})
	if err != nil {
		return nil, fmt.Errorf("创建本地 SOCKS5 客户端失败：%w", err)
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:           dialContextFromProxy(dialer),
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
		},
	}, nil
}

func testOutboundInfo(client *http.Client) (string, string, error) {
	return testOutboundInfoContext(context.Background(), client)
}

func testOutboundInfoContext(ctx context.Context, client *http.Client) (string, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ip, country, err := testCloudflareTraceGeoContext(ctx, client)
	if err == nil && country != "" {
		return ip, country, nil
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	ip, country, err = testOutboundGeoContext(ctx, client)
	if err == nil {
		return ip, country, nil
	}
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	ip, err = testOutboundIPContext(ctx, client)
	if err != nil {
		return "", "", err
	}
	return ip, lookupIPCountry(ip), nil
}

func testCloudflareTraceGeo(client *http.Client) (string, string, error) {
	return testCloudflareTraceGeoContext(context.Background(), client)
}

func testCloudflareTraceGeoContext(ctx context.Context, client *http.Client) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://cp.cloudflare.com/cdn-cgi/trace", nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", stealthBrowserUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return "", "", fmt.Errorf("Cloudflare Trace 返回状态：%d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", "", err
	}
	values := parseTraceValues(string(data))
	ip := strings.TrimSpace(values["ip"])
	if net.ParseIP(ip) == nil {
		return "", "", errors.New("Cloudflare Trace 返回 IP 无效")
	}
	return ip, traceCountryName(values["colo"], values["loc"]), nil
}

func parseTraceValues(text string) map[string]string {
	values := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && key != "" {
			values[key] = value
		}
	}
	return values
}

func traceCountryName(colo string, loc string) string {
	if country := geoCountryName(loc, ""); country != "" {
		return country
	}
	if code := cloudflareColoCountryCodes[strings.ToUpper(strings.TrimSpace(colo))]; code != "" {
		return geoCountryName(code, "")
	}
	return ""
}

func testOutboundGeo(client *http.Client) (string, string, error) {
	return testOutboundGeoContext(context.Background(), client)
}

func testOutboundGeoContext(ctx context.Context, client *http.Client) (string, string, error) {
	services := []struct {
		endpoint string
		decode   func(io.Reader) (geoResponse, error)
	}{
		{"https://ipwho.is/", decodeIPWhoisGeo},
		{"https://ipapi.co/json/", decodeIPAPICoGeo},
		{"http://ip-api.com/json/?fields=status,country,countryCode,query", decodeIPAPIGeo},
	}
	var lastErr error
	for _, service := range services {
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		data, err := requestGeoContext(ctx, client, service.endpoint, service.decode)
		if err != nil {
			lastErr = err
			continue
		}
		ip := strings.TrimSpace(data.IP)
		country := geoCountryName(data.CountryCode, data.Country)
		if net.ParseIP(ip) == nil || country == "" {
			lastErr = errors.New("出站地理位置返回格式无效")
			continue
		}
		return ip, country, nil
	}
	if lastErr == nil {
		lastErr = errors.New("出站地理位置查询失败")
	}
	return "", "", lastErr
}

func requestGeo(client *http.Client, endpoint string, decode func(io.Reader) (geoResponse, error)) (geoResponse, error) {
	return requestGeoContext(context.Background(), client, endpoint, decode)
}

func requestGeoContext(ctx context.Context, client *http.Client, endpoint string, decode func(io.Reader) (geoResponse, error)) (geoResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return geoResponse{}, err
	}
	req.Header.Set("User-Agent", stealthBrowserUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return geoResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return geoResponse{}, fmt.Errorf("地理位置查询返回状态：%d", resp.StatusCode)
	}
	return decode(io.LimitReader(resp.Body, 2048))
}

func decodeIPWhoisGeo(reader io.Reader) (geoResponse, error) {
	var data struct {
		Success     bool   `json:"success"`
		IP          string `json:"ip"`
		Country     string `json:"country"`
		CountryCode string `json:"country_code"`
		Message     string `json:"message"`
	}
	if err := json.NewDecoder(reader).Decode(&data); err != nil {
		return geoResponse{}, err
	}
	if !data.Success {
		if data.Message != "" {
			return geoResponse{}, errors.New(data.Message)
		}
		return geoResponse{}, errors.New("ipwho.is 查询失败")
	}
	return geoResponse{IP: data.IP, Country: data.Country, CountryCode: data.CountryCode}, nil
}

func decodeIPAPICoGeo(reader io.Reader) (geoResponse, error) {
	var data struct {
		IP          string `json:"ip"`
		Country     string `json:"country_name"`
		CountryCode string `json:"country_code"`
		Error       bool   `json:"error"`
		Reason      string `json:"reason"`
	}
	if err := json.NewDecoder(reader).Decode(&data); err != nil {
		return geoResponse{}, err
	}
	if data.Error {
		if data.Reason != "" {
			return geoResponse{}, errors.New(data.Reason)
		}
		return geoResponse{}, errors.New("ipapi.co 查询失败")
	}
	return geoResponse{IP: data.IP, Country: data.Country, CountryCode: data.CountryCode}, nil
}

func decodeIPAPIGeo(reader io.Reader) (geoResponse, error) {
	var data struct {
		Status      string `json:"status"`
		Country     string `json:"country"`
		CountryCode string `json:"countryCode"`
		Query       string `json:"query"`
		Message     string `json:"message"`
	}
	if err := json.NewDecoder(reader).Decode(&data); err != nil {
		return geoResponse{}, err
	}
	if data.Status != "success" {
		if data.Message != "" {
			return geoResponse{}, errors.New(data.Message)
		}
		return geoResponse{}, errors.New("ip-api 查询失败")
	}
	return geoResponse{IP: data.Query, Country: data.Country, CountryCode: data.CountryCode}, nil
}

func geoCountryName(code string, name string) string {
	if country := countryNames[strings.ToUpper(strings.TrimSpace(code))]; country != "" {
		return country
	}
	name = strings.TrimSpace(name)
	switch strings.ToLower(name) {
	case "hong kong":
		return "香港"
	case "taiwan":
		return "台湾"
	case "japan":
		return "日本"
	case "singapore":
		return "新加坡"
	case "united states":
		return "美国"
	case "south korea":
		return "韩国"
	case "united kingdom":
		return "英国"
	case "germany":
		return "德国"
	case "france":
		return "法国"
	case "canada":
		return "加拿大"
	case "australia":
		return "澳大利亚"
	case "india":
		return "印度"
	case "russia":
		return "俄罗斯"
	case "china":
		return "中国"
	}
	return name
}

func testOutboundIP(client *http.Client) (string, error) {
	return testOutboundIPContext(context.Background(), client)
}

func testOutboundIPContext(ctx context.Context, client *http.Client) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", stealthBrowserUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return "", fmt.Errorf("出站 IP 查询返回状态：%d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return "", err
	}
	ip := strings.TrimSpace(string(data))
	if net.ParseIP(ip) == nil {
		return "", errors.New("出站 IP 返回格式无效")
	}
	return ip, nil
}

func testDownload(client *http.Client, config speedTestConfig, sample speedSampleFunc) (float64, error) {
	perStreamBytes := config.bytes
	if perStreamBytes < 20*1000*1000 {
		perStreamBytes = 20 * 1000 * 1000
	}
	targets := []string{
		fmt.Sprintf("https://speed.cloudflare.com/__down?bytes=%d", perStreamBytes),
		"https://cachefly.cachefly.net/50mb.test",
	}
	if config.trafficMB >= 100 {
		targets = append(targets, "https://proof.ovh.net/files/100Mb.dat")
	}
	var lastErr error
	for _, target := range targets {
		speed, err := measureMultiStreamDownload(client, target, config.duration, int64(config.bytes), sample)
		if err == nil {
			return speed, nil
		}
		lastErr = err
	}
	return 0, lastErr
}

func testUpload(client *http.Client, config speedTestConfig, sample speedSampleFunc) (float64, error) {
	return measureMultiStreamUpload(client, "https://speed.cloudflare.com/__up", config.duration, int64(config.bytes), sample)
}

type multiStreamSpeedMeter struct {
	mu         sync.Mutex
	start      time.Time
	timer      *time.Timer
	duration   time.Duration
	maxBytes   int64
	totalBytes int64
	cancel     context.CancelFunc
}

func (m *multiStreamSpeedMeter) begin() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.start.IsZero() && m.cancel != nil {
		m.start = time.Now()
		m.timer = time.AfterFunc(m.duration, m.cancel)
	}
}

func (m *multiStreamSpeedMeter) stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.timer != nil {
		m.timer.Stop()
	}
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
}

func (m *multiStreamSpeedMeter) record(n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.maxBytes > 0 {
		n = min(n, m.maxBytes-m.totalBytes)
	}
	m.totalBytes += n
	if m.maxBytes > 0 && m.totalBytes >= m.maxBytes && m.cancel != nil {
		m.cancel()
	}
}

func tuneSpeedTestWorkerTransport(tr *http.Transport) {
	if tr == nil {
		return
	}
	tr.DisableKeepAlives = false
	if tr.MaxIdleConnsPerHost < 2 {
		tr.MaxIdleConnsPerHost = 2
	}
	if tr.TLSHandshakeTimeout > 0 && tr.TLSHandshakeTimeout < 8*time.Second {
		tr.TLSHandshakeTimeout = 8 * time.Second
	}
	if tr.ResponseHeaderTimeout > 0 && tr.ResponseHeaderTimeout < 10*time.Second {
		tr.ResponseHeaderTimeout = 10 * time.Second
	}
}

func cloneSpeedTestWorkerClient(base *http.Client) (*http.Client, func()) {
	if base == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tuneSpeedTestWorkerTransport(tr)
		return &http.Client{Transport: tr}, tr.CloseIdleConnections
	}
	cloned := *base
	// 带宽测速生命周期由 measureMultiStream 的 ctx 控制，清零延迟测速遗留的短 Timeout，避免大文件传输在 2.5s~4s 被截断。
	cloned.Timeout = 0
	if tr, ok := base.Transport.(*http.Transport); ok && tr != nil {
		workerTr := tr.Clone()
		tuneSpeedTestWorkerTransport(workerTr)
		cloned.Transport = workerTr
		return &cloned, workerTr.CloseIdleConnections
	}
	if base.Transport == nil {
		workerTr := http.DefaultTransport.(*http.Transport).Clone()
		tuneSpeedTestWorkerTransport(workerTr)
		cloned.Transport = workerTr
		return &cloned, workerTr.CloseIdleConnections
	}
	return &cloned, func() {}
}

func (m *multiStreamSpeedMeter) currentMbps() float64 {
	mbps, _, _ := m.sampleStats()
	return mbps
}

func (m *multiStreamSpeedMeter) sampleStats() (mbps float64, totalBytes int64, elapsed time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.start.IsZero() {
		return 0, m.totalBytes, 0
	}
	elapsed = time.Since(m.start)
	return mbpsFromBytes(m.totalBytes, elapsed), m.totalBytes, elapsed
}

func measureMultiStreamDownload(client *http.Client, target string, duration time.Duration, totalLimit int64, sample speedSampleFunc) (float64, error) {
	return measureMultiStream(client, target, duration, totalLimit, sample, false)
}

func measureMultiStreamUpload(client *http.Client, target string, duration time.Duration, totalLimit int64, sample speedSampleFunc) (float64, error) {
	return measureMultiStream(client, target, duration, totalLimit, sample, true)
}

func measureMultiStream(client *http.Client, target string, duration time.Duration, totalLimit int64, sample speedSampleFunc, upload bool) (float64, error) {
	var payload []byte
	if upload {
		payload = make([]byte, 2_000_000)
		if _, err := rand.Read(payload); err != nil {
			return 0, err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), duration+speedTestRequestExtraTimeout)
	defer cancel()
	meter := &multiStreamSpeedMeter{duration: duration, maxBytes: totalLimit, cancel: cancel}
	var reserved atomic.Int64

	var tickerDone chan struct{}
	if sample != nil {
		tickerDone = make(chan struct{})
		go func() {
			defer close(tickerDone)
			ticker := time.NewTicker(speedProgressInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if mbps := meter.currentMbps(); mbps > 0 {
						sample(mbps)
					}
				}
			}
		}()
	}

	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
	for i := 0; i < speedTestStreams; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			workerClient, cleanup := cloneSpeedTestWorkerClient(client)
			defer cleanup()
			workerClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			buf := make([]byte, 64*1024)
			// 慢速线路从 32KB 小块起步并复用长连接，确保低带宽节点也能在计时窗口内完成服务端 HTTP 200 确认，同时高速线路按 4 倍快速爬坡至 2MB。
			chunk := int64(32_000)
			for ctx.Err() == nil {
				var err error
				if upload {
					size := chunk
					if totalLimit > 0 {
						offset := reserved.Add(size) - size
						size = min(size, totalLimit-offset)
						if size <= 0 {
							return
						}
					}
					err = meter.upload(ctx, workerClient, target, payload[:size])
					chunk = min(chunk*4, int64(len(payload)))
				} else {
					err = meter.download(ctx, workerClient, target, buf)
				}
				if err != nil {
					if ctx.Err() == nil {
						errOnce.Do(func() { firstErr = err })
					}
					return
				}
			}
		}()
	}
	wg.Wait()
	meter.stop()
	if tickerDone != nil {
		<-tickerDone
	}

	mbps, totalBytes, elapsed := meter.sampleStats()
	minValidBytes := int64(64 * 1024)
	if totalLimit > 0 && totalLimit < minValidBytes {
		minValidBytes = totalLimit
	}
	minValidElapsed := min(duration/2, 500*time.Millisecond)
	reachedLimit := totalLimit > 0 && totalBytes >= totalLimit
	substantialBytes := totalBytes >= 512*1024 || (totalLimit > 0 && totalBytes >= max(minValidBytes, totalLimit/2))

	if firstErr != nil {
		// 仅当健康分流已完成足量数据（>=512KB 或过半配额）或满足有效采样时长+64KB 时才保留确认吞吐；若提前异常/EOF 仅收到零星残片，必须返回错误防止虚高假速度。
		if mbps > 0 && totalBytes >= minValidBytes && (reachedLimit || substantialBytes || elapsed >= minValidElapsed) {
			return mbps, nil
		}
		return 0, firstErr
	}
	if !upload && totalBytes < minValidBytes && !reachedLimit && elapsed < minValidElapsed {
		return 0, errors.New("下载测速数据量不足（远端提前关闭连接）")
	}
	if mbps > 0 {
		return mbps, nil
	}
	return 0, errors.New("测速未收到有效数据")
}

func (m *multiStreamSpeedMeter) download(ctx context.Context, client *http.Client, target string, buf []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", stealthBrowserUserAgent)
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return fmt.Errorf("下载测速响应无效：HTTP %d", resp.StatusCode)
	}
	started := false
	var streamBytes int64
	for ctx.Err() == nil {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if !started {
				m.begin()
				started = true
			}
			streamBytes += int64(n)
			m.record(int64(n))
		}
		if readErr == io.EOF {
			if !started {
				return errors.New("下载测速响应为空")
			}
			if ctx.Err() == nil && streamBytes < 16*1024 && (m.maxBytes <= 0 || m.maxBytes >= 64*1024) {
				return fmt.Errorf("下载测速远端提前结束（仅返回 %d 字节）", streamBytes)
			}
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
	return ctx.Err()
}

func (m *multiStreamSpeedMeter) upload(ctx context.Context, client *http.Client, target string, data []byte) error {
	reader := &meteredSliceReader{data: data, meter: m}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, reader)
	if err != nil {
		return err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", stealthBrowserUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return fmt.Errorf("上传测速响应无效：HTTP %d", resp.StatusCode)
	}
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		return err
	}
	if reader.offset.Load() != req.ContentLength {
		return errors.New("上传未完成，测速服务提前返回")
	}
	// 写入本地代理缓冲区不代表上传完成，只统计收到成功响应的完整请求。
	if ctx.Err() == nil {
		m.record(req.ContentLength)
	}
	return ctx.Err()
}

type meteredSliceReader struct {
	data   []byte
	offset atomic.Int64
	meter  *multiStreamSpeedMeter
}

func (r *meteredSliceReader) Read(p []byte) (int, error) {
	offset := r.offset.Load()
	if offset >= int64(len(r.data)) {
		return 0, io.EOF
	}
	if offset == 0 {
		r.meter.begin()
	}
	n := copy(p, r.data[offset:])
	r.offset.Add(int64(n))
	return n, nil
}

func mbpsFromBytes(bytesCount int64, elapsed time.Duration) float64 {
	seconds := elapsed.Seconds()
	if bytesCount <= 0 || seconds <= 0 {
		return 0
	}
	return float64(bytesCount) * 8 / seconds / 1000 / 1000
}

func buildDelayConfig(node Node, port int) map[string]interface{} {
	return buildDelayConfigWithUpstream(node, port, 0)
}

func outboundSupportsDetour(outbound map[string]interface{}) bool {
	if outbound == nil {
		return false
	}
	proxyType := strings.ToLower(strings.TrimSpace(stringFromAny(outbound["type"])))
	switch proxyType {
	case "", "direct", "block", "dns":
		return false
	default:
		return true
	}
}

func isClashAPIDialError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "actively refused") ||
		strings.Contains(msg, "connectex") ||
		strings.Contains(msg, "dial tcp")
}

func isClashAPINotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "404")
}

func buildDelayConfigWithUpstream(node Node, port int, upstreamPort int) map[string]interface{} {
	return buildDelayConfigWithUpstreamAndDNS(node, port, upstreamPort, "")
}

func buildDelayConfigWithUpstreamAndDNS(node Node, port int, upstreamPort int, directDNSServer string) map[string]interface{} {
	directDNSServer = strings.TrimSpace(directDNSServer)
	if directDNSServer == "" {
		directDNSServer = defaultAutoDNSPlan().Direct.Server
	}
	proxy := applyOutboundStealthDefaults(sanitizeOutboundForSingBox(node.Outbound))
	proxy["tag"] = "selected"
	outbounds := []map[string]interface{}{
		{"type": "direct", "tag": "direct"},
	}
	if upstreamPort > 0 && outboundSupportsDetour(proxy) {
		outbounds = append(outbounds, map[string]interface{}{
			"type":        "socks",
			"tag":         "upstream",
			"server":      "127.0.0.1",
			"server_port": upstreamPort,
		})
		proxy["detour"] = "upstream"
	}
	var endpoints []map[string]interface{}
	if endpoint := wireGuardEndpointFromOutbound(proxy); endpoint != nil {
		endpoints = append(endpoints, endpoint)
	} else {
		outbounds = append([]map[string]interface{}{proxy}, outbounds...)
	}
	config := map[string]interface{}{
		"log": map[string]interface{}{
			"level":     "error",
			"timestamp": true,
		},
		"dns": map[string]interface{}{
			"servers": []map[string]interface{}{
				{"tag": "direct-dns", "type": "udp", "server": directDNSServer},
			},
			"final": "direct-dns",
		},
		"inbounds": []map[string]interface{}{
			{
				"type":        "mixed",
				"tag":         "mixed-in",
				"listen":      "127.0.0.1",
				"listen_port": port,
			},
		},
		"outbounds": outbounds,
		"route": map[string]interface{}{
			"auto_detect_interface": true,
			"default_domain_resolver": map[string]interface{}{
				"server":   "direct-dns",
				"strategy": "prefer_ipv4",
			},
			"rules": []map[string]interface{}{
				{"inbound": []string{"mixed-in"}, "action": "route", "outbound": "selected"},
			},
			"final": "direct",
		},
	}
	if len(endpoints) > 0 {
		config["endpoints"] = endpoints
	}
	return config
}

func pickFreePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}
