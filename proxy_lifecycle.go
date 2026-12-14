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

// 只处理切换前已存在、可能改变路由的连接，映射和无法辨识的连接保持不变。
func modeConnectionIDs(snapshot ConnectionsSnapshot, nextMode, selected string) []string {
	var ids []string
	for _, conn := range snapshot.Connections {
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

func (a *App) switchRunningMode(mode, selected string) error {
	old, readErr := a.manager.FetchConnections()
	if err := a.manager.SetMode(mode); err != nil {
		return err
	}
	if readErr != nil {
		a.logger.Error("模式已切换，读取旧连接失败，仅新连接保证按新模式处理：%v", readErr)
		return nil
	}
	ids := modeConnectionIDs(old, mode, selected)
	deadline := time.Now().Add(time.Second)
	for i, id := range ids {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			a.logger.Error("模式已切换，清理旧连接超时，剩余 %d 条", len(ids)-i)
			break
		}
		if err := a.manager.closeConnectionOnce(id, min(remaining, 500*time.Millisecond)); err != nil {
			a.logger.Error("模式已切换，旧连接清理未完成：%v", err)
			break
		}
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

func (m *SingBoxManager) probeProxyPath(parent context.Context, settings Settings, timeout time.Duration) proxyPathResult {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var result proxyPathResult
	mixed := make(chan error, 1)
	go func() {
		// 正常时只访问一个站点，失败后用剩余预算复核其他站点。
		err := verifyProxyURLsContext(ctx, settings.MixedPort, timeout/2, tunConnectivityProbeURLs[2:])
		if err != nil && ctx.Err() == nil {
			result.mixedFirstErr = err
			err = verifyProxyURLsContext(ctx, settings.MixedPort, timeout, tunConnectivityProbeURLs[:2])
		}
		mixed <- err
	}()
	var dns chan error
	if settings.Tun {
		dns = make(chan error, 1)
		go func() { dns <- checkTunDNS(ctx, settings.Mode == "rule") }()
	}
	result.delayMS, result.selector = m.testNodeDelayViaClashAPIContext(ctx, "proxy", "", timeout)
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
		// 短时复核也要给备用域名留出查询时间。
		budget := timeout
		if deadline, ok := ctx.Deadline(); ok && i+1 < len(hosts) {
			budget = min(budget, time.Until(deadline)/time.Duration(len(hosts)-i))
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
	if path.err() == nil {
		last = &a.lastProbeFallback
	}
	if time.Since(*last) < time.Minute {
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
