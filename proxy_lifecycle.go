package main

import (
	"context"
	"fmt"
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
		a.verifyActiveExitIPAsync(state.SelectedID, node, state.Settings.MixedPort)
	}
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
