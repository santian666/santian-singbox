package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"time"
)

// 只处理切换前已存在、可能改变路由的连接，映射、显式放行的外部代理入口直连、自身绕行进程及无法辨识的连接保持不变。
func modeConnectionIDs(snapshot ConnectionsSnapshot, nextMode, selected string) []string {
	return modeConnectionIDsWithSettings(snapshot, nextMode, selected, Settings{})
}

func isExplicitlyAllowedGlobalDirectConn(conn ConnectionItem, endpoints []ExternalProxyEndpoint) bool {
	if proc := strings.TrimSpace(conn.Process); proc != "" {
		for _, bypassName := range tunBypassProcessNames() {
			if strings.EqualFold(proc, bypassName) {
				return true
			}
		}
	}
	if len(endpoints) == 0 {
		return false
	}
	connHost := strings.ToLower(strings.Trim(strings.TrimSpace(conn.Host), "[]"))
	connIP := strings.Trim(strings.TrimSpace(conn.DestinationIP), "[]")
	connPort := strings.TrimSpace(conn.Port)
	for _, ep := range endpoints {
		if !ep.Enabled {
			continue
		}
		if ep.Port > 0 && connPort != "" && connPort != fmt.Sprintf("%d", ep.Port) {
			continue
		}
		epHost := strings.ToLower(strings.Trim(strings.TrimSpace(ep.Host), "[]"))
		if epHost != "" && (connHost == epHost || strings.EqualFold(connIP, epHost)) {
			return true
		}
		for _, ipStr := range ep.ResolvedIPs {
			ipStr = strings.Trim(strings.TrimSpace(ipStr), "[]")
			if ipStr != "" && (strings.EqualFold(connIP, ipStr) || strings.EqualFold(connHost, ipStr)) {
				return true
			}
		}
	}
	return false
}

func modeConnectionIDsWithSettings(snapshot ConnectionsSnapshot, nextMode, selected string, settings Settings) []string {
	endpoints := normalizeExternalProxyEndpoints(settings.ExternalProxyEndpoints)
	var ids []string
	for _, conn := range snapshot.Connections {
		if nextMode == "global" && isExplicitlyAllowedGlobalDirectConn(conn, endpoints) {
			continue
		}
		affected := false
		for _, tag := range conn.Chains {
			if strings.HasPrefix(tag, "proxy-map-") {
				affected = false
				break
			}
			if (nextMode == "global" && tag == "direct") ||
				(nextMode == "rule" && (tag == "proxy" || (selected != "" && tag == selected))) {
				affected = true
			}
		}
		if affected && conn.ID != "" {
			ids = append(ids, conn.ID)
		}
	}
	return ids
}

func isClashConnectionNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "404") || strings.Contains(msg, "not found")
}

func (a *App) switchRunningMode(mode, selected string) error {
	var currentSettings Settings
	if a.store != nil {
		currentSettings = a.store.healthSnapshot().Settings
	}
	old, readErr := a.manager.FetchConnections()
	if err := a.manager.SetMode(mode); err != nil {
		return err
	}
	idSeen := make(map[string]struct{})
	ids := make([]string, 0)
	addIDs := func(list []string) {
		for _, id := range list {
			if id == "" {
				continue
			}
			if _, ok := idSeen[id]; !ok {
				idSeen[id] = struct{}{}
				ids = append(ids, id)
			}
		}
	}
	if readErr == nil {
		addIDs(modeConnectionIDsWithSettings(old, mode, selected, currentSettings))
	}
	// 切换到全局模式（或切换前读取失败）时在模式生效后再补读一次，消除切换时间窗内新建直连连接遗漏。
	if mode == "global" || readErr != nil {
		if post, postErr := a.manager.FetchConnections(); postErr == nil {
			addIDs(modeConnectionIDsWithSettings(post, mode, selected, currentSettings))
			readErr = nil
		} else if readErr != nil {
			readErr = postErr
		}
	}
	if readErr != nil {
		if a.logger != nil {
			a.logger.Error("模式已切换，读取旧连接失败，仅新连接保证按新模式处理：%v", readErr)
		}
		return nil
	}
	deadline := time.Now().Add(1500 * time.Millisecond)
	closeFailures := 0
	var lastCloseErr error
	for i, id := range ids {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			if a.logger != nil {
				a.logger.Error("模式已切换，清理旧连接超时，剩余 %d 条", len(ids)-i)
			}
			break
		}
		if err := a.manager.closeConnectionOnce(id, min(remaining, 500*time.Millisecond)); err != nil {
			if isClashConnectionNotFoundError(err) {
				continue
			}
			closeFailures++
			lastCloseErr = err
			continue
		}
	}
	if closeFailures > 0 && a.logger != nil {
		a.logger.Error("模式已切换，部分旧连接（%d 条）未能关闭：%v", closeFailures, lastCloseErr)
	}
	return nil
}

func waitProxyPortsFree(ports []int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	pending := make(map[int]struct{}, len(ports))
	for _, port := range ports {
		pending[port] = struct{}{}
	}
	for len(pending) != 0 {
		for port := range pending {
			if time.Now().After(deadline) {
				return fmt.Errorf("等待端口释放超时，仍待确认 %d 个端口（含 %d）", len(pending), port)
			}
			if isTCPPortFree("127.0.0.1", port) {
				delete(pending, port)
			}
		}
		if len(pending) != 0 {
			time.Sleep(min(time.Until(deadline), 80*time.Millisecond))
		}
	}
	return nil
}

// 同一内核热切换时沿用已入账的流量基线，不在点击路径拉取完整连接列表。
func (a *App) handoffTraffic(id, group string) {
	a.trafficMu.Lock()
	defer a.trafficMu.Unlock()
	a.traffic.NodeID = id
	a.traffic.GroupID = normalizeGroupID(group)
	a.trafficSnapshot.UploadRate = 0
	a.trafficSnapshot.DownloadRate = 0
}

func (a *App) probeCurrent(ctx context.Context, pid int, id string) bool {
	if ctx.Err() != nil || pid == 0 || a.manager.CurrentPID() != pid || a.isQuitting() {
		return false
	}
	current, _ := a.store.TrafficTarget()
	return current == id
}

// 只在发布探测结果时占用操作锁，网络请求期间允许用户切换或停止。
func (a *App) lockProbeResult(ctx context.Context, pid int, id string) bool {
	if !a.proxyOpMu.TryLock() {
		return false
	}
	if !a.probeCurrent(ctx, pid, id) {
		a.proxyOpMu.Unlock()
		return false
	}
	return true
}

type tunFaultState struct {
	pid       int
	id, code  string
	first     time.Time
	attempted bool
}

// 仅处理已确认的设备、路由或 DNS 配置消失，不把 Windows 查询错误当成网卡掉线。
func tunFaultKind(code string) string {
	kind, _, _ := strings.Cut(code, ":")
	switch kind {
	case "MISSING_ADAPTER", "ADAPTER_DOWN", "MISSING_ROUTE", "MISSING_DNS":
		return kind
	}
	return ""
}

// 调用方持有代理操作锁。每次持续故障只重建一次，保留原节点及所有入口设置。
func (a *App) recoverMissingTun(ctx context.Context, pid int, latest PersistState, code string) bool {
	kind := tunFaultKind(code)
	now := time.Now()
	a.healthMu.Lock()
	f := &a.tunFault
	if kind == "" {
		*f = tunFaultState{}
		a.healthMu.Unlock()
		return false
	}
	if f.pid != pid || f.id != latest.SelectedID || f.code != kind {
		*f = tunFaultState{pid: pid, id: latest.SelectedID, code: kind, first: now}
	}
	wait := now.Sub(f.first) < 3*time.Second
	limited := f.attempted || now.Sub(a.lastHealthRestart) < time.Minute
	a.healthMu.Unlock()
	if wait {
		a.setNetworkHealth("degraded", "TUN 接管待复核", tunReadyMessage(code), false)
		return true
	}
	if limited || isOSShuttingDown() || !a.recoveryInProgress.CompareAndSwap(false, true) {
		return false
	}
	defer a.recoveryInProgress.Store(false)
	state := a.store.Snapshot()
	if !effectiveTun(state.Settings) || !a.probeCurrent(ctx, pid, state.SelectedID) || state.SelectedID != latest.SelectedID {
		return true
	}
	a.persistTraffic()
	if current, ok := tunReadyState(); ok || tunFaultKind(current) != kind {
		a.healthMu.Lock()
		a.tunFault = tunFaultState{}
		a.healthMu.Unlock()
		return true
	}
	if !a.probeCurrent(ctx, pid, state.SelectedID) || isOSShuttingDown() {
		return true
	}
	a.healthMu.Lock()
	f.attempted = true
	a.lastHealthRestart = now
	a.healthMu.Unlock()
	a.logger.Info("TUN 连续异常，保留当前节点并重建入口：%s", tunReadyMessage(code))
	a.cancelBackgroundChecks()
	if err := a.manager.restartWithDNS(state, true, a.manager.RunningDirectDNS()); err != nil {
		a.logger.Error("TUN 自动恢复失败：%v", err)
		a.enableTunKillSwitchIfConfigured(state.Settings)
		a.setNetworkHealth("core_down", "TUN 自动恢复失败", err.Error(), true)
		return true
	}
	a.syncAlwaysOnWFPKillSwitch(state.Settings)
	_ = disableKillSwitch(a.root, a.logger)
	a.initTrafficBaseline(state.SelectedID, state.Nodes)
	a.checkSelectedExit(state)
	return true
}

func (a *App) ensureSelectedOutbound(ctx context.Context, pid int, state PersistState) bool {
	node, ok := findSelectedNode(state.Nodes, state.SelectedID)
	if !ok {
		return false
	}
	want := nodeOutboundTag(node)
	actual, err := a.manager.CurrentOutbound()
	if !a.probeCurrent(ctx, pid, state.SelectedID) {
		return false
	}
	if err == nil && want != "" && actual == want {
		return true
	}
	if !a.lockProbeResult(ctx, pid, state.SelectedID) {
		return false
	}
	defer a.proxyOpMu.Unlock()
	a.clearExitInfo()
	if err != nil || actual == "" || want == "" {
		a.setNetworkHealth("unconfirmed", "出站待核实", "内核未返回当前节点", false)
		return false
	}
	if err := a.manager.SelectOutboundVerified(want); err != nil {
		a.setNetworkHealth("unconfirmed", "出站待核实", "内核当前节点与选择不一致", false)
		a.logger.Error("内核出站纠偏未确认：%v", err)
		return false
	}
	a.manager.queueSelectedDefault(want)
	a.logger.Info("自检已确认当前出站：%s", want)
	a.checkSelectedExit(state)
	return false
}

// 只在内核、选择器和入口初始化完成后发起一次出口验证。
func (a *App) checkSelectedExit(state PersistState) {
	a.healthMu.Lock()
	a.lastTunConnectivityCheck = time.Time{}
	a.resetProxyProbeHealthLocked()
	a.healthMu.Unlock()
	a.setCircuitBreakerActive(false, "")
	if !state.Settings.SystemProxy && !effectiveTun(state.Settings) && state.Settings.ProxyMap && !state.Settings.ProxyMapDetour {
		a.clearExitInfo()
		a.clearNetworkHealth()
		return
	}
	if node, ok := findSelectedNode(state.Nodes, state.SelectedID); ok {
		a.setNetworkHealth("checking", "出网验证中", "", false)
		a.verifyActiveExitIPAsync(state.SelectedID, node, state.Settings)
	}
}

// 选择器与入口必须分别通过。单侧失败不能证明当前节点已经失效。
type proxyPathResult struct {
	delayMS                         int
	selector, mixed, tunDNS, system error
	mixedFirstErr                   error
}

func (r proxyPathResult) outboundFailed() bool {
	return r.system == nil && r.selector != nil && r.mixed != nil
}

// 共享的 TUN DNS 故障不能否决已通过选择器和本地入口验证的候选节点。
func (r proxyPathResult) candidateError() error {
	r.tunDNS = nil
	return r.err()
}

func (r proxyPathResult) title() string {
	switch {
	case r.system != nil:
		return "系统代理入口异常"
	case r.outboundFailed() && r.tunDNS != nil:
		return "代理出网和 TUN DNS 均异常"
	case r.outboundFailed():
		return "出网待复核"
	case r.selector != nil:
		return "节点出站待复核"
	case r.mixed != nil:
		return "本地代理入口异常"
	case r.tunDNS != nil:
		return "TUN DNS 异常"
	}
	return "出网正常"
}

func (r proxyPathResult) err() error {
	switch {
	case r.system != nil:
		return fmt.Errorf("系统代理入口未确认：%w", r.system)
	case r.outboundFailed():
		return fmt.Errorf("节点出站与本地代理均未通过：%w", errors.Join(r.selector, r.mixed, r.tunDNS))
	case r.selector != nil:
		return fmt.Errorf("本地代理可用，节点出站待复核：%w", errors.Join(r.selector, r.tunDNS))
	case r.mixed != nil:
		return fmt.Errorf("节点出站可用，本地代理入口异常：%w", errors.Join(r.mixed, r.tunDNS))
	case r.tunDNS != nil:
		return fmt.Errorf("代理出站可用，TUN DNS 异常：%w", r.tunDNS)
	}
	return nil
}

func probeProxyPathOuterTimeout(stageTimeout time.Duration) time.Duration {
	if stageTimeout <= 0 {
		stageTimeout = 4 * time.Second
	}
	return stageTimeout + stageTimeout*3/5 + 300*time.Millisecond
}

func (m *SingBoxManager) probeProxyPath(parent context.Context, settings Settings, timeout time.Duration) proxyPathResult {
	if parent == nil {
		parent = context.Background()
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var result proxyPathResult
	selectorDone := make(chan struct{})
	mixed := make(chan error, 1)
	go func() {
		// 稍微错峰等待 selector 预热复用会话（最长 180ms），避免冷连接池下同时发起两条上游 TLS 握手触发中转并发丢包。
		stagger := min(180*time.Millisecond, timeout/6)
		if stagger > 0 {
			timer := time.NewTimer(stagger)
			select {
			case <-selectorDone:
			case <-timer.C:
			case <-parent.Done():
			}
			timer.Stop()
		}
		firstBudget := timeout / 2
		if timeout >= 4*time.Second {
			firstBudget = timeout * 3 / 5
		}
		// 若外层调用方在 parent 上设置了总截止时间，首站最多占用剩余总预算的 45%，确保备用站始终留有至少 55% 的完整复核窗口。
		if deadline, ok := parent.Deadline(); ok {
			if rem := time.Until(deadline); rem > 0 {
				firstBudget = min(firstBudget, rem*9/20)
			}
		}
		err := verifyProxyURLsContext(parent, settings.MixedPort, firstBudget, tunConnectivityProbeURLs[2:])
		if err != nil && parent.Err() == nil {
			result.mixedFirstErr = err
			fallbackBudget := timeout
			if deadline, ok := parent.Deadline(); ok {
				if rem := time.Until(deadline); rem > 0 && rem < fallbackBudget {
					fallbackBudget = rem
				}
			}
			fallbackCtx, fallbackCancel := context.WithTimeout(parent, fallbackBudget)
			err = verifyProxyURLsContext(fallbackCtx, settings.MixedPort, fallbackBudget, tunConnectivityProbeURLs[:2])
			fallbackCancel()
		}
		mixed <- err
	}()
	var dns chan error
	if settings.Tun {
		dns = make(chan error, 1)
		go func() { dns <- checkTunDNSFunc(ctx, settings.Mode == "rule") }()
	}
	result.delayMS, result.selector = m.testNodeDelayViaClashAPIContext(ctx, "proxy", "", timeout)
	close(selectorDone)
	result.mixed = <-mixed
	if dns != nil {
		result.tunDNS = <-dns
	}
	if runtime.GOOS == "windows" && settings.SystemProxy && parent.Err() == nil {
		issue, err := systemProxyConfigurationIssueForPort(settings.MixedPort)
		result.system = err
		if issue != "" {
			result.system = errors.New(issue)
		}
	}
	return result
}

var checkTunDNSFunc = checkTunDNS

// GUI 自身会被分流，显式绑定虚拟网卡查询。
func checkTunDNS(ctx context.Context, ruleMode bool) error {
	dialer := net.Dialer{LocalAddr: &net.UDPAddr{IP: net.ParseIP("172.19.0.1")}}
	resolver := net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "udp4", "172.19.0.2:53")
	}}
	if err := probeTunHosts(ctx, resolver.LookupIP, false, "cp.cloudflare.com.", "connectivitycheck.gstatic.com."); err != nil {
		return fmt.Errorf("虚拟网卡 DNS 入口：%w", err)
	}
	// 全局模式允许 FakeIP；规则模式还要验证直连解析链路。
	if ruleMode {
		if err := probeTunHosts(ctx, resolver.LookupIP, true, "www.qq.com.", "www.jd.com."); err != nil {
			return fmt.Errorf("直连域名解析：%w", err)
		}
	}
	return nil
}

func probeTunHosts(ctx context.Context, lookup func(context.Context, string, string) ([]net.IP, error), realIP bool, hosts ...string) error {
	timeout := time.Second
	if realIP {
		timeout = 3300 * time.Millisecond
	}
	lastErr := errors.New("虚拟网卡未返回有效地址")
	for i, host := range hosts {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 短时复核也要给备用域名留出查询时间，同时确保首个直连域名足以完成内核 1200ms 备用 DNS 回退。
		budget := timeout
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(hosts) {
			remaining := time.Until(deadline)
			evenShare := remaining / time.Duration(len(hosts)-i)
			if realIP && remaining > 1800*time.Millisecond {
				evenShare = max(evenShare, min(remaining-500*time.Millisecond, 1900*time.Millisecond))
			}
			budget = min(budget, evenShare)
		}
		probe, cancel := context.WithTimeout(ctx, budget)
		ips, err := lookup(probe, "ip4", host)
		cancel()
		if err != nil {
			lastErr = err
		} else {
			for _, ip := range ips {
				if ip.To4() != nil && ip.IsGlobalUnicast() && (!realIP || (!ip.IsPrivate() && !isTunSubnetIP(ip))) {
					return nil
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return lastErr
}

func (a *App) logProbeDiagnostic(reason string, path proxyPathResult, counters tunProbeCounters) {
	if a.logger == nil {
		return
	}
	a.healthMu.Lock()
	last := &a.lastProbeDiagnostic
	throttle := time.Minute
	if path.err() == nil {
		last = &a.lastProbeFallback
		throttle = 15 * time.Minute
	}
	if time.Since(*last) < throttle {
		a.healthMu.Unlock()
		return
	}
	*last = time.Now()
	a.healthMu.Unlock()
	mixed := "通过"
	if path.mixedFirstErr != nil {
		mixed = fmt.Sprintf("首站失败（%v），备用站", path.mixedFirstErr)
		if path.mixed == nil {
			mixed += "通过"
		} else {
			mixed += "失败：" + path.mixed.Error()
		}
	} else if path.mixed != nil {
		mixed = "未通过：" + path.mixed.Error()
	}
	selector := fmt.Sprintf("%dms", path.delayMS)
	if path.selector != nil {
		selector = "未通过：" + path.selector.Error()
	}
	dns := ""
	if path.tunDNS != nil {
		dns = "，TUN DNS=" + path.tunDNS.Error()
	}
	a.logger.Info("%s：主动自检，节点出站=%s，本地入口=%s，结果=%s%s%s",
		reason, selector, mixed, path.title(), dns, counters.delta())
}

func (a *App) scheduleDNSHealth() {
	if a.store == nil || a.manager == nil || !a.manager.Running() || a.isQuitting() {
		return
	}
	a.healthMu.Lock()
	ready := a.startupReady
	a.healthMu.Unlock()
	if !ready || !a.dnsChecking.CompareAndSwap(false, true) {
		return
	}
	safeGo(a.logger, "直连 DNS 独立自检", func() {
		defer a.dnsChecking.Store(false)
		a.getDirectDNSChecker().CheckHealth()
	})
}
