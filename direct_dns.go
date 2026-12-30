package main

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

func nodeServerHost(node Node) string {
	host := strings.ToLower(strings.TrimSpace(stringFromAny(node.Outbound["server"])))
	if host == "" {
		host = strings.ToLower(strings.TrimSpace(node.Address))
	}
	if strings.Contains(host, ":") {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
	}
	return strings.TrimSuffix(strings.Trim(host, "[]"), ".")
}

func isDomesticPublicDoHIP(server string) bool {
	switch strings.TrimSpace(server) {
	case "223.5.5.5", "223.6.6.6", "1.12.12.12", "120.53.53.53":
		return true
	default:
		return false
	}
}

var (
	directDoHSupportMu sync.RWMutex
	directDoHBlocked   = make(map[string]bool)
)

func setDirectDoHBlocked(server string, blocked bool) {
	server = strings.TrimSpace(server)
	if server == "" {
		return
	}
	directDoHSupportMu.Lock()
	if blocked {
		directDoHBlocked[server] = true
	} else {
		delete(directDoHBlocked, server)
	}
	directDoHSupportMu.Unlock()
}

func directDNSTypeForRuntime(server string) string {
	server = strings.TrimSpace(server)
	if !isDomesticPublicDoHIP(server) {
		return "udp"
	}
	directDoHSupportMu.RLock()
	blocked := directDoHBlocked[server]
	directDoHSupportMu.RUnlock()
	if blocked {
		return "udp"
	}
	return "https"
}

// RFC 8484 wireformat query for www.qq.com IN A (ID=0x0000 per RFC 8484 Section 4.1).
var directDoHProbeQueryB64 = base64.RawURLEncoding.EncodeToString([]byte{
	0x00, 0x00, 0x01, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	3, 'w', 'w', 'w', 2, 'q', 'q', 3, 'c', 'o', 'm', 0,
	0x00, 0x01, 0x00, 0x01,
})

func probeDirectPublicDoH(server string, timeout time.Duration) (time.Duration, bool) {
	ip := net.ParseIP(strings.TrimSpace(server))
	if ip == nil || !isDomesticPublicDoHIP(server) {
		return 0, false
	}
	dialer := newDirectPhysicalDialerForTarget(ip, timeout)
	tr := &http.Transport{
		DialContext:       dialer.DialContext,
		TLSClientConfig:   &tls.Config{ServerName: ip.String()},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: timeout}
	start := time.Now()
	req, err := http.NewRequest(http.MethodGet, "https://"+ip.String()+"/dns-query?dns="+directDoHProbeQueryB64, nil)
	if err != nil {
		return 0, false
	}
	req.Header.Set("Accept", "application/dns-message")
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2048))
	// Valid DNS wire response header is at least 12 bytes, RCODE (low 4 bits of byte 3) == 0 (NOERROR), ANCOUNT (bytes 6..7) > 0
	if err != nil || resp.StatusCode != http.StatusOK || len(body) < 16 || (body[3]&0x0f) != 0 || (uint16(body[6])<<8|uint16(body[7])) == 0 {
		return 0, false
	}
	return time.Since(start), true
}

func probeDirectUDPDNS(server string) (time.Duration, bool) {
	if isDomesticPublicDoHIP(server) {
		if lat, ok := probeDirectPublicDoH(server, 700*time.Millisecond); ok {
			setDirectDoHBlocked(server, false)
			return lat, true
		}
		// 若企业/校园防火墙拦截公网 443 DoH，则自动降级探测 UDP 53 并记录本次降级。
		setDirectDoHBlocked(server, true)
	}
	// 与 TUN 直连检查使用相同的 A 记录目标，单站异常不能否决整台解析器。
	start := time.Now()
	for _, host := range []string{"www.qq.com", "www.jd.com"} {
		if _, ok := probeDNSAddress(server, host, "ip4", 500*time.Millisecond); ok {
			return time.Since(start), true
		}
	}
	return 0, false
}

func physicalDNSResolver(ip net.IP) *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		dialer := newDirectPhysicalUDPDialerForTarget(ip, 800*time.Millisecond)
		if strings.HasPrefix(network, "tcp") {
			dialer = newDirectPhysicalDialerForTarget(ip, 800*time.Millisecond)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), "53"))
	}}
}

func probeDirectDNSHost(server, host string) (time.Duration, bool) {
	return probeDNSAddress(server, host, "ip", time.Second)
}

func probeDNSAddress(server, host, network string, timeout time.Duration) (time.Duration, bool) {
	ip := net.ParseIP(server)
	if ip == nil || host == "" || isIntranetOnlyDomain(host) {
		return 0, false
	}
	start := time.Now()
	resolver := physicalDNSResolver(ip)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ips, err := resolver.LookupIP(ctx, network, host+".")
	if err == nil {
		for _, addr := range ips {
			if addr.IsGlobalUnicast() && !isTunSubnetIP(addr) && (network != "ip4" || !addr.IsPrivate()) {
				return time.Since(start), true
			}
		}
	}
	return 0, false
}

var directDNSFallbackCandidates = []string{"223.5.5.5", "1.12.12.12"}

type networkFingerprint struct {
	IfIndex uint32
	LocalIP string
	DNS     string
}

func (fp networkFingerprint) Equal(other networkFingerprint) bool {
	return fp.IfIndex == other.IfIndex && fp.LocalIP == other.LocalIP && fp.DNS == other.DNS
}

type directDNSProbeResult struct {
	latency time.Duration
	ok      bool
}

type directDNSCacheEntry struct {
	ifIndex   uint32
	server    string
	source    string
	backup    string
	expiresAt time.Time
}

var (
	directDNSCacheMu    sync.Mutex
	directDNSCache      directDNSCacheEntry
	directDNSGeneration uint64

	timeNowFunc                = time.Now
	getDefaultRouteIfIndexFunc = func() uint32 {
		return getDefaultRouteIfIndex()
	}
	detectPhysicalDNSServersFunc  = detectPhysicalDNSServers
	probeDirectUDPDNSFunc         = probeDirectUDPDNS
	currentNetworkFingerprintFunc = currentNetworkFingerprint
)

func invalidateDirectDNSCache() {
	directDNSCacheMu.Lock()
	directDNSGeneration++
	directDNSCache = directDNSCacheEntry{}
	directDNSCacheMu.Unlock()
}

func isTunSubnetIP(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	// 172.19.0.0/16 is SanTian TUN, 198.18.0.0/15 is FakeIP
	return (ip4[0] == 172 && ip4[1] == 19) || (ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19))
}

func isFakeIPv4(ip net.IP) bool {
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19)
}

func filterDirectDNSServers(ips []string) []string {
	var result []string
	seen := make(map[string]bool)

	for _, s := range ips {
		parsed := net.ParseIP(strings.TrimSpace(s))
		if parsed == nil {
			continue
		}
		ip4 := parsed.To4()
		if ip4 == nil {
			continue
		}
		// 去掉：0.0.0.0/8、127.0.0.0/8、169.254.0.0/16、172.19.0.0/16、198.18.0.0/15、组播和广播地址
		if ip4[0] == 0 {
			continue
		}
		if ip4[0] == 127 || ip4.IsLoopback() {
			continue
		}
		if ip4[0] == 169 && ip4[1] == 254 {
			continue
		}
		if isTunSubnetIP(ip4) || isFakeIPv4(ip4) {
			continue
		}
		if ip4.IsMulticast() || (ip4[0] >= 224 && ip4[0] <= 239) {
			continue
		}
		if ip4.Equal(net.IPv4bcast) || (ip4[0] == 255 && ip4[1] == 255 && ip4[2] == 255 && ip4[3] == 255) {
			continue
		}

		str := ip4.String()
		if seen[str] {
			continue
		}
		seen[str] = true
		result = append(result, str)
		if len(result) == 3 {
			break
		}
	}
	return result
}

func chooseDirectDNS(
	primary []string,
	secondary []string,
	fallbacks []string,
	probe func(server string) (time.Duration, bool),
	totalTimeout time.Duration,
) (server, source, backup string) {
	if totalTimeout <= 0 {
		totalTimeout = 1000 * time.Millisecond
	}

	// 收集所有需要探测的非重复 IP
	var allServers []string
	seen := make(map[string]bool)
	for _, list := range [][]string{fallbacks, primary, secondary} {
		for _, s := range list {
			if s != "" && !seen[s] {
				seen[s] = true
				allServers = append(allServers, s)
			}
		}
	}

	if len(allServers) == 0 {
		return "", "unavailable", ""
	}

	type probeItem struct {
		server  string
		latency time.Duration
		ok      bool
	}

	resCh := make(chan probeItem, len(allServers))
	for _, srv := range allServers {
		srv := srv
		go func() {
			lat, ok := probe(srv)
			resCh <- probeItem{server: srv, latency: lat, ok: ok}
		}()
	}

	results := make(map[string]directDNSProbeResult, len(allServers))
	timer := time.NewTimer(totalTimeout)
	defer timer.Stop()

	remaining := len(allServers)
	for remaining > 0 {
		select {
		case item := <-resCh:
			results[item.server] = directDNSProbeResult{latency: item.latency, ok: item.ok}
			remaining--
		case <-timer.C:
			remaining = 0
		}
	}

	findBestIn := func(list []string) string {
		var bestSrv string
		for _, s := range list {
			if res := results[s]; res.ok && s != server && (bestSrv == "" || res.latency < results[bestSrv].latency) {
				bestSrv = s
			}
		}
		return bestSrv
	}

	// 公网直连优先选择高并发、无抢答污染的国内权威公共 DNS（223.5.5.5 / 119.29.29.29），
	// 避免把脆弱的家用光猫/路由器推上公网高并发主解析位；
	// 仅当企业/校园防火墙封锁外网 UDP 53 时，自动回退到物理网卡 DNS。
	server, source = findBestIn(fallbacks), "public"
	if server != "" {
		backup = findBestIn(fallbacks)
		if backup == "" {
			backup = findBestIn(allServers)
		}
		return server, source, backup
	}
	server, source = findBestIn(primary), "physical"
	if server == "" {
		server, source = findBestIn(secondary), "physical-secondary"
	}
	if server == "" {
		return "", "unavailable", ""
	}
	return server, source, findBestIn(allServers)
}

func resolveDirectDNSWithConfig(
	nowFunc func() time.Time,
	getIfIndex func() uint32,
	detectDNS func() (primary, secondary []string),
	probe func(server string) (time.Duration, bool),
	fallbacks []string,
	totalTimeout time.Duration,
) (string, string, string) {
	now := nowFunc()
	currentIfIndex := getIfIndex()

	directDNSCacheMu.Lock()
	if directDNSCache.server != "" && directDNSCache.ifIndex == currentIfIndex && now.Before(directDNSCache.expiresAt) {
		entry := directDNSCache
		directDNSCacheMu.Unlock()
		return entry.server, entry.source, entry.backup
	}
	generation := directDNSGeneration
	directDNSCacheMu.Unlock()

	var primary, secondary []string
	if detectDNS != nil {
		primary, secondary = detectDNS()
	}
	srv, src, backup := chooseDirectDNS(primary, secondary, fallbacks, probe, totalTimeout)

	if srv != "" {
		directDNSCacheMu.Lock()
		// 清理前发起的探测不能重新写入旧网络的 DNS。
		if generation == directDNSGeneration {
			directDNSCache = directDNSCacheEntry{
				ifIndex:   currentIfIndex,
				server:    srv,
				source:    src,
				backup:    backup,
				expiresAt: now.Add(60 * time.Second),
			}
		}
		directDNSCacheMu.Unlock()
	}

	return srv, src, backup
}

func detectPrivateIntranetDNS() string {
	if detectPhysicalDNSServersFunc == nil {
		return ""
	}
	primary, secondary := detectPhysicalDNSServersFunc()
	for _, list := range [][]string{primary, secondary} {
		for _, raw := range list {
			addr := strings.TrimSpace(raw)
			ip := net.ParseIP(addr)
			if ip == nil || isFakeIPv4(ip) || isTunSubnetIP(ip) {
				continue
			}
			if ip.IsPrivate() || ip.IsLinkLocalUnicast() {
				return ip.String()
			}
		}
	}
	return ""
}

func resolveDirectDNSPlan(logger *Logger) autoDNSPlan {
	server, source, backup := resolveDirectDNSWithConfig(
		timeNowFunc, getDefaultRouteIfIndexFunc, detectPhysicalDNSServersFunc,
		probeDirectUDPDNSFunc, directDNSFallbackCandidates, 1000*time.Millisecond,
	)
	sourceDesc := "国内公共优选"
	switch source {
	case "physical":
		sourceDesc = "网卡"
	case "physical-secondary":
		sourceDesc = "其他网卡"
	}
	directType := directDNSTypeForRuntime(server)
	if logger != nil && server != "" {
		protoLabel := strings.ToUpper(directType)
		if directType == "https" {
			protoLabel = "DoH"
		}
		logger.Info("直连 DNS：%s（协议：%s，来源：%s）", server, protoLabel, sourceDesc)
	}
	return autoDNSPlan{
		Direct: dnsProbeCandidate{
			Type:   directType,
			Server: server,
		},
		Remote:         remoteDNSCandidates[0],
		DirectSource:   source,
		BackupServer:   backup,
		IntranetServer: detectPrivateIntranetDNS(),
	}
}

type directDNSAction int

const (
	directDNSKeep directDNSAction = iota
	directDNSRestart
)

func decideDirectDNSAction(running string, runningReachable bool, resolved string, resolvedSource string) directDNSAction {
	if runningReachable {
		return directDNSKeep
	}
	if resolved == "" || resolvedSource == "default" || resolvedSource == "unavailable" {
		return directDNSKeep
	}
	if resolved == running {
		return directDNSKeep
	}
	return directDNSRestart
}

const (
	// 因网络切换/直连 DNS 失效触发的内核重启，每小时最多次数；超过后暂停自动切换，
	// 直到下一次物理网络指纹变化或系统唤醒。
	directDNSMaxRestartsPerHour = 3
)

type directDNSHealthChecker struct {
	mu                     sync.Mutex
	hasRecordedFingerprint bool
	lastFingerprint        networkFingerprint
	forceReselect          bool
	lastNoRestartLogAt     map[string]time.Time
	restartHistory         []time.Time
	autoSwitchPaused       bool

	// Dependencies:
	getFingerprint  func() networkFingerprint
	probeDNS        func(server string) (time.Duration, bool)
	invalidateCache func()
	resolvePlan     func() (server string, source string)
	restart         func(server, backup string) error
	app             *App
	runningDNS      func() string
	now             func() time.Time
	sleep           func(time.Duration)
	tryLockProxyOp  func() bool
	unlockProxyOp   func()
	getLastRestart  func() time.Time
	setLastRestart  func(time.Time)
	logInfo         func(format string, args ...any)
	logError        func(format string, args ...any)

	lastRestartAt time.Time
}

func newDirectDNSHealthChecker(a *App) *directDNSHealthChecker {
	return &directDNSHealthChecker{
		app:             a,
		getFingerprint:  currentNetworkFingerprintFunc,
		probeDNS:        probeDirectUDPDNSFunc,
		invalidateCache: invalidateDirectDNSCache,
		restart:         a.restartForDirectDNS,
		runningDNS: func() string {
			if a == nil || a.manager == nil {
				return ""
			}
			return a.manager.RunningDirectDNS()
		},
		now:   time.Now,
		sleep: time.Sleep,
		tryLockProxyOp: func() bool {
			if a == nil {
				return true
			}
			return a.proxyOpMu.TryLock()
		},
		unlockProxyOp: func() {
			if a != nil {
				a.proxyOpMu.Unlock()
			}
		},
		getLastRestart: func() time.Time {
			if a == nil {
				return time.Time{}
			}
			a.healthMu.Lock()
			defer a.healthMu.Unlock()
			return a.lastHealthRestart
		},
		setLastRestart: func(t time.Time) {
			if a != nil {
				a.healthMu.Lock()
				a.lastHealthRestart = t
				a.healthMu.Unlock()
			}
		},
		logInfo: func(format string, args ...any) {
			if a != nil && a.logger != nil {
				a.logger.Info(format, args...)
			}
		},
		logError: func(format string, args ...any) {
			if a != nil && a.logger != nil {
				a.logger.Error(format, args...)
			}
		},
	}
}

// AutoSwitchPaused 返回是否因频繁切换而暂停了自动切换（供测试与诊断使用）。
func (c *directDNSHealthChecker) AutoSwitchPaused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.autoSwitchPaused
}

// recentRestartCountLocked 清理一小时以前的重启记录并返回剩余次数。调用方必须持有 c.mu。
func (c *directDNSHealthChecker) recentRestartCountLocked(now time.Time) int {
	kept := c.restartHistory[:0]
	for _, t := range c.restartHistory {
		if now.Sub(t) < time.Hour {
			kept = append(kept, t)
		}
	}
	c.restartHistory = kept
	return len(c.restartHistory)
}

func (c *directDNSHealthChecker) SetForceReselect() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.forceReselect = true
}

func (c *directDNSHealthChecker) HasForceReselect() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.forceReselect
}

// PendingNetworkChangeOrForce 在不发包的情况下判断物理网络指纹是否变化或是否待强制重选。
func (c *directDNSHealthChecker) PendingNetworkChangeOrForce() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.forceReselect {
		return true
	}
	if !c.hasRecordedFingerprint || c.getFingerprint == nil {
		return false
	}
	return c.getFingerprint() != c.lastFingerprint
}

func (c *directDNSHealthChecker) lastRestartTime() time.Time {
	if c.getLastRestart != nil {
		return c.getLastRestart()
	}
	return c.lastRestartAt
}

func (c *directDNSHealthChecker) updateLastRestart(t time.Time) {
	if c.setLastRestart != nil {
		c.setLastRestart(t)
	} else {
		c.lastRestartAt = t
	}
}

func (c *directDNSHealthChecker) logNoRestartThrottled(reason string, now time.Time) {
	c.mu.Lock()
	if c.lastNoRestartLogAt == nil {
		c.lastNoRestartLogAt = make(map[string]time.Time)
	}
	last, ok := c.lastNoRestartLogAt[reason]
	if ok && now.Sub(last) < 5*time.Minute {
		c.mu.Unlock()
		return
	}
	c.lastNoRestartLogAt[reason] = now
	c.mu.Unlock()

	if c.logInfo != nil {
		c.logInfo("直连 DNS 暂不切换：%s", reason)
	}
}

// CheckHealth 纯事件驱动（仅在物理网卡指纹变更或系统休眠恢复/接口闪断设置 forceReselect 时复核），
// 稳定运行期间 0 网络发包、0 内核重启干扰。
func (c *directDNSHealthChecker) CheckHealth() bool {
	var epoch uint64
	var pid int
	if a := c.app; a != nil {
		epoch = a.operationEpoch.Load()
		pid = a.manager.CurrentPID()
		if pid == 0 || !a.manager.Running() {
			return false
		}
	}

	c.mu.Lock()
	now := time.Now()
	if c.now != nil {
		now = c.now()
	}

	force := c.forceReselect
	c.forceReselect = false

	var currentFP networkFingerprint
	if c.getFingerprint != nil {
		currentFP = c.getFingerprint()
	}

	needStabilizeSleep := false
	var oldFP networkFingerprint
	if !c.hasRecordedFingerprint {
		c.hasRecordedFingerprint = true
		c.lastFingerprint = currentFP
	} else if currentFP != c.lastFingerprint {
		oldFP = c.lastFingerprint
		c.lastFingerprint = currentFP
		needStabilizeSleep = true
	}

	if !needStabilizeSleep && !force {
		c.mu.Unlock()
		return false
	}

	// 物理网络变化或系统休眠唤醒时解除“频繁切换暂停”，并清空旧网络重启记录。
	if c.autoSwitchPaused {
		c.autoSwitchPaused = false
		c.restartHistory = nil
	}
	c.mu.Unlock()

	if needStabilizeSleep {
		if c.logInfo != nil {
			c.logInfo("检测到网络变化：%d/%s → %d/%s", oldFP.IfIndex, oldFP.LocalIP, currentFP.IfIndex, currentFP.LocalIP)
		}
		if c.sleep != nil {
			c.sleep(3 * time.Second)
		}
	}

	if c.invalidateCache != nil {
		c.invalidateCache()
	}

	var running string
	if c.runningDNS != nil {
		running = c.runningDNS()
	}

	runningReachable := false
	if running != "" && c.probeDNS != nil {
		_, runningReachable = c.probeDNS(running)
	}
	if runningReachable {
		c.logNoRestartThrottled("当前直连 DNS 仍可用，暂不切换", now)
		return false
	}

	rearmForceIfDeferred := func() {
		if a := c.app; a != nil && epoch != a.operationEpoch.Load() {
			return
		}
		c.SetForceReselect()
	}

	if a := c.app; a != nil {
		if epoch != a.operationEpoch.Load() {
			return false
		}
		if !a.recoveryInProgress.CompareAndSwap(false, true) {
			rearmForceIfDeferred()
			return false
		}
		defer a.recoveryInProgress.Store(false)
	}

	var resolved, resolvedSource, nextBackup string
	if c.resolvePlan != nil {
		resolved, resolvedSource = c.resolvePlan()
	} else if c.probeDNS != nil {
		primary, secondary := detectPhysicalDNSServersFunc()
		resolved, resolvedSource, nextBackup = chooseDirectDNS(primary, secondary, directDNSFallbackCandidates, c.probeDNS, 1000*time.Millisecond)
	}

	if decideDirectDNSAction(running, runningReachable, resolved, resolvedSource) == directDNSKeep {
		reason := "直连 DNS 保持不变"
		if resolved == "" || resolvedSource == "default" || resolvedSource == "unavailable" {
			reason = "没有通过验证的替代 DNS，保留当前内核"
		} else if resolved == running {
			reason = "新解析直连 DNS 与当前运行一致，暂不切换"
		}
		c.logNoRestartThrottled(reason, now)
		return false
	}

	coolingDown := func() bool {
		last := c.lastRestartTime()
		if last.IsZero() || now.Sub(last) >= 20*time.Second {
			return false
		}
		rearmForceIfDeferred()
		c.logNoRestartThrottled("距离上次自动恢复过近，暂不切换", now)
		return true
	}
	if coolingDown() {
		return false
	}

	c.mu.Lock()
	if c.recentRestartCountLocked(now) >= directDNSMaxRestartsPerHour {
		c.autoSwitchPaused = true
		c.mu.Unlock()
		if c.logError != nil {
			c.logError("直连 DNS 频繁切换，已暂停自动切换，等待网络变化")
		}
		return false
	}
	c.mu.Unlock()

	if a := c.app; a != nil {
		if epoch != a.operationEpoch.Load() || a.isQuitting() {
			return false
		}
		if running != "" && c.probeDNS != nil {
			if _, ok := c.probeDNS(running); ok {
				c.logNoRestartThrottled("原解析路径已恢复，保留现有连接", now)
				return false
			}
		}
	}

	if c.tryLockProxyOp != nil {
		if !c.tryLockProxyOp() {
			rearmForceIfDeferred()
			return false
		}
		if c.unlockProxyOp != nil {
			defer c.unlockProxyOp()
		}
	}

	if coolingDown() {
		return false
	}

	if a := c.app; a != nil {
		settings, _ := a.store.settingsAndNodeName()
		if !shouldRunProxy(settings) || (c.getFingerprint != nil && c.getFingerprint() != currentFP) {
			return false
		}
		if a.isQuitting() || epoch != a.operationEpoch.Load() || pid != a.manager.CurrentPID() || running != a.manager.RunningDirectDNS() {
			return false
		}
		a.cancelBackgroundChecks()
	}

	c.updateLastRestart(now)
	c.mu.Lock()
	c.restartHistory = append(c.restartHistory, now)
	c.mu.Unlock()
	if c.restart != nil {
		if err := c.restart(resolved, nextBackup); err != nil {
			if c.logError != nil {
				c.logError("直连 DNS 切换重启失败：%v", err)
			}
			return false
		}
	}
	if c.logInfo != nil {
		c.logInfo("直连 DNS 已切换：%s → %s，已重启内核", running, resolved)
	}
	return true
}
