package main

import (
	"context"
	"net"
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

func probeDirectUDPDNS(server string) (time.Duration, bool) {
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

var directDNSFallbackCandidates = []string{"223.5.5.5", "119.29.29.29", "1.1.1.1", "8.8.8.8", "9.9.9.9"}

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
		totalTimeout = 1200 * time.Millisecond
	}

	// 收集所有需要探测的非重复 IP
	var allServers []string
	seen := make(map[string]bool)
	for _, list := range [][]string{primary, secondary, fallbacks} {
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

	source = "physical"
	server = findBestIn(primary)
	if server == "" {
		server, source = findBestIn(secondary), "physical-secondary"
	}
	if server == "" {
		server, source = findBestIn(fallbacks), "fallback"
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
		probeDirectUDPDNSFunc, directDNSFallbackCandidates, 1200*time.Millisecond,
	)
	sourceDesc := "公共候选测速"
	switch source {
	case "physical":
		sourceDesc = "网卡"
	case "physical-secondary":
		sourceDesc = "其他网卡"
	}
	if logger != nil && server != "" {
		logger.Info("直连 DNS：%s（来源：%s）", server, sourceDesc)
	}
	return autoDNSPlan{
		Direct: dnsProbeCandidate{
			Type:   "udp",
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
	if resolved == "" || resolvedSource == "default" {
		return directDNSKeep
	}
	if resolved == running {
		return directDNSKeep
	}
	return directDNSRestart
}

const (
	// 常规巡检每 30 秒一次，代理双路持续失败时提前复核。
	// 路由器 DNS 偶尔丢一个 UDP 包是正常现象，阈值不能太低。
	directDNSFailThreshold = 3
	// 因直连 DNS 触发的内核重启，每小时最多次数；超过后暂停自动切换，
	// 直到下一次网络指纹变化或系统唤醒。
	directDNSMaxRestartsPerHour = 3
)

type directDNSHealthChecker struct {
	mu                     sync.Mutex
	hasRecordedFingerprint bool
	lastFingerprint        networkFingerprint
	directDNSCycleCount    int
	directDNSFailCount     int
	forceReselect          bool
	lastNoRestartLogAt     map[string]time.Time
	checkCycleInterval     int
	restartHistory         []time.Time
	autoSwitchPaused       bool

	// Dependencies:
	getFingerprint  func() networkFingerprint
	probeDNS        func(server string) (time.Duration, bool)
	probeHost       func(server, host string) (time.Duration, bool)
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
		probeHost:       probeDirectDNSHost,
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

// 只复核当前节点，不能把订阅里的所有域名交给公共候选 DNS。
func allowNodeDNSFallback(host string, settings Settings) bool {
	if host == "" || isIntranetOnlyDomain(host) || net.ParseIP(host) != nil || normalizeDirectDomainItem(host) != host {
		return false
	}
	domains, _ := parseDirectEntries(settings.DirectDomains)
	for _, d := range domains {
		if host == d || strings.HasSuffix(host, "."+d) {
			return false
		}
	}
	return true
}

func (c *directDNSHealthChecker) CheckHealth() bool {
	var epoch uint64
	var pid int
	var selected, domain string
	var outage, tunDNSOutage bool
	if a := c.app; a != nil {
		epoch = a.operationEpoch.Load()
		pid = a.manager.CurrentPID()
		selected, domain = a.store.selectedDNSHost()
		if pid == 0 || selected == "" {
			return false
		}
		outage = a.recentOutage()
		tunDNSOutage = a.recentTunDNSOutage()
	}
	probe := c.probeDNS
	nodeOutage := outage && domain != "" && c.probeHost != nil
	if nodeOutage {
		settings, _ := c.app.store.settingsAndNodeName()
		if !allowNodeDNSFallback(domain, settings) {
			c.logNoRestartThrottled("节点属于受保护域名，不向备用 DNS 发送", time.Now())
			return false
		}
		probe = func(server string) (time.Duration, bool) {
			return c.probeHost(server, domain)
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
	shouldReselect := needStabilizeSleep || force || tunDNSOutage

	// 网络变化或系统唤醒时解除“频繁切换暂停”，并清空重启记录。
	if (needStabilizeSleep || force) && c.autoSwitchPaused {
		c.autoSwitchPaused = false
		c.restartHistory = nil
	}
	paused := c.autoSwitchPaused

	interval := c.checkCycleInterval
	if interval <= 0 {
		interval = 3
	}
	c.directDNSCycleCount++
	runPeriodicProbe := c.directDNSCycleCount >= interval || outage || tunDNSOutage
	if runPeriodicProbe {
		c.directDNSCycleCount = 0
	}
	c.mu.Unlock()

	if paused || (!runPeriodicProbe && !shouldReselect) {
		return false
	}
	if needStabilizeSleep {
		if c.logInfo != nil {
			c.logInfo("检测到网络变化：%d/%s → %d/%s", oldFP.IfIndex, oldFP.LocalIP, currentFP.IfIndex, currentFP.LocalIP)
		}
		if c.sleep != nil {
			c.sleep(3 * time.Second)
		}
	}

	var running string
	if c.runningDNS != nil {
		running = c.runningDNS()
	}

	// 唤醒、网络变化与周期检查可能同时触发，同一轮只初筛一次。
	runningReachable := false
	if running != "" && probe != nil {
		_, runningReachable = probe(running)
	}
	periodicThresholdReached := false
	if runningReachable {
		c.mu.Lock()
		c.directDNSFailCount = 0
		c.mu.Unlock()
		if shouldReselect {
			c.logNoRestartThrottled("当前直连 DNS 仍可用，暂不切换", now)
		}
		return false
	}
	if runPeriodicProbe && running != "" && probe != nil {
		c.mu.Lock()
		c.directDNSFailCount++
		periodicThresholdReached = c.directDNSFailCount >= directDNSFailThreshold
		if periodicThresholdReached || outage || tunDNSOutage {
			c.directDNSFailCount = 0
			shouldReselect = true
		}
		c.mu.Unlock()
	}
	if !shouldReselect {
		return false
	}

	// 仅规则模式的公网查询可使用请求级备用；它不能代替节点引导解析。
	var backup string
	backupReachable := func() bool {
		if backup == "" || backup == running || c.probeDNS == nil {
			return false
		}
		_, ok := c.probeDNS(backup)
		return ok
	}
	if a := c.app; a != nil {
		outage = outage && a.recentOutage()
		tunDNSOutage = tunDNSOutage && a.recentTunDNSOutage()
		if nodeOutage && !outage {
			return false
		}
		if !outage {
			s, _ := a.store.settingsAndNodeName()
			normalizeSettings(&s)
			if effectiveTun(s) && s.Mode == "rule" {
				backup = a.manager.runningDNSPlan().BackupServer
			}
			if backupReachable() {
				c.logNoRestartThrottled("主解析无响应，备用 DNS 实测可用，保留现有连接", now)
				return false
			}
		}
	}
	confirmedDNSOutage := needStabilizeSleep || tunDNSOutage || force || periodicThresholdReached
	rearmForceIfDeferred := func() {
		if !force && !needStabilizeSleep {
			return
		}
		if a := c.app; a != nil && epoch != a.operationEpoch.Load() {
			return
		}
		c.SetForceReselect()
	}

	// 不因单次偶发解析波动打断已有连接；仅在代理连续断流或直连 DNS 持续故障/网络切换确认不可达时进入切换复核。
	if a := c.app; a != nil {
		if (!outage && !confirmedDNSOutage) || epoch != a.operationEpoch.Load() {
			return false
		}
		if !a.recoveryInProgress.CompareAndSwap(false, true) {
			rearmForceIfDeferred()
			return false
		}
		defer a.recoveryInProgress.Store(false)
		if c.logInfo != nil {
			if outage {
				c.logInfo("出网连续失败且当前直连 DNS 异常，正在复核候选直连 DNS")
			} else {
				c.logInfo("当前直连 DNS 持续无响应，正在独立复核候选直连 DNS")
			}
		}
	}
	if c.invalidateCache != nil {
		c.invalidateCache()
	}

	var resolved, resolvedSource, nextBackup string
	if c.resolvePlan != nil {
		resolved, resolvedSource = c.resolvePlan()
	} else if c.probeDNS != nil {
		primary, secondary := detectPhysicalDNSServersFunc()
		resolved, resolvedSource, nextBackup = chooseDirectDNS(primary, secondary, directDNSFallbackCandidates, func(server string) (time.Duration, bool) {
			if server == running || server == backup {
				return 0, false
			}
			return c.probeDNS(server)
		}, 1200*time.Millisecond)
	}

	action := decideDirectDNSAction(running, runningReachable, resolved, resolvedSource)
	if action == directDNSKeep {
		reason := "直连 DNS 保持不变"
		if resolved == "" || resolvedSource == "default" {
			reason = "没有通过验证的替代 DNS，保留当前内核"
		} else if resolved == running {
			reason = "新解析直连 DNS 与当前运行一致，暂不切换"
		}
		c.logNoRestartThrottled(reason, now)
		c.mu.Lock()
		c.directDNSFailCount = 0
		c.mu.Unlock()
		return false
	}

	// 需要重启时：遵守现有的 lastHealthRestart 20 秒间隔限制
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

	// 每小时最多 directDNSMaxRestartsPerHour 次，超过后暂停自动切换
	c.mu.Lock()
	if c.recentRestartCountLocked(now) >= directDNSMaxRestartsPerHour {
		c.autoSwitchPaused = true
		c.directDNSFailCount = 0
		c.mu.Unlock()
		if c.logError != nil {
			c.logError("直连 DNS 频繁切换，已暂停自动切换，等待网络变化")
		}
		return false
	}
	c.mu.Unlock()

	// 出网连续失败时，通用域名可解析并不能证明节点入口也可解析。
	requireOutage := nodeOutage || !confirmedDNSOutage
	// 复测不占操作锁，避免 DNS 超时阻塞手动停止或切换。
	if a := c.app; a != nil {
		if epoch != a.operationEpoch.Load() || (requireOutage && !a.recentOutage()) || probe == nil || running == "" {
			return false
		}
		settings, _ := a.store.settingsAndNodeName()
		if _, ok := probe(running); ok {
			c.logNoRestartThrottled("当前 DNS 已通过解析复核", now)
			return false
		}
		if requireOutage && !a.manager.probeProxyPath(a.ctx, settings, 3*time.Second).outboundFailed() {
			c.logNoRestartThrottled("代理双路失败未复现，保留现有连接", now)
			return false
		}
		if epoch != a.operationEpoch.Load() || (requireOutage && !a.recentOutage()) || a.isQuitting() {
			return false
		}
		if nodeOutage && !allowNodeDNSFallback(domain, settings) {
			return false
		}
		if _, ok := probe(resolved); !ok {
			c.logNoRestartThrottled("候选 DNS 未能解析验证目标", now)
			return false
		}
		if _, ok := probe(running); ok || backupReachable() {
			c.logNoRestartThrottled("原解析路径已恢复，保留现有连接", now)
			return false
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
		// DNS 探测期间可能已停止代理、换节点或重建内核，锁内复核再提交。
		settings, _ := a.store.settingsAndNodeName()
		if !shouldRunProxy(settings) || (c.getFingerprint != nil && c.getFingerprint() != currentFP) {
			return false
		}
		id, host := a.store.selectedDNSHost()
		if tunDNSOutage && !periodicThresholdReached && !force && !needStabilizeSleep && !outage && !a.recentTunDNSOutage() {
			return false
		}
		if a.isQuitting() || (requireOutage && !a.recentOutage()) || epoch != a.operationEpoch.Load() || pid != a.manager.CurrentPID() ||
			selected != id || domain != host || running != a.manager.RunningDirectDNS() {
			return false
		}
		a.cancelBackgroundChecks()
	}
	// 失败也计入限频，避免连续重启。
	c.updateLastRestart(now)
	c.mu.Lock()
	c.directDNSFailCount = 0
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
		if nodeOutage {
			c.logInfo("节点域名仅备用 DNS 解析成功，直连 DNS 已切换：%s → %s，等待出网复核", running, resolved)
		} else {
			c.logInfo("直连 DNS 已切换：%s → %s，已重启内核", running, resolved)
		}
	}
	return true
}
