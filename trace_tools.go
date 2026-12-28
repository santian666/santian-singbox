package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"
	"golang.org/x/sys/windows"
)

var (
	ansiEscapePattern         = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	dnsapiDLL                 = windows.NewLazySystemDLL("dnsapi.dll")
	dnsFlushResolverCacheProc = dnsapiDLL.NewProc("DnsFlushResolverCache")
)

func (a *App) ToolStatus() (result map[string]ToolStatus) {
	result = map[string]ToolStatus{
		"nexttrace": a.toolStatus("nexttrace", "--version"),
		"iperf3":    a.toolStatus("iperf3", "--version"),
		"speedtest": a.toolStatus("speedtest", "--version"),
	}
	return result
}

func (a *App) RunNetworkTool(tool string) (result NetworkToolResult, err error) {
	defer a.recoverError("运行网络工具", &err)
	tool = strings.TrimSpace(strings.ToLower(tool))
	if tool == "network_reset" {
		return a.openNetworkResetSettings(), nil
	}
	switch tool {
	case "check_system_proxy":
		return a.checkSystemProxy(), nil
	case "check_winhttp_proxy":
		return a.runNetworkToolCommand("检查 WinHTTP 代理", "netsh winhttp show proxy", "未读取到 WinHTTP 代理配置。"), nil
	case "check_local_proxy_port":
		return a.checkLocalProxyPort(), nil
	case "diagnose_proxy_env":
		return a.diagnoseProxyEnv(), nil
	case "flush_dns":
		return a.flushDnsTool(), nil
	case "clear_proxy":
		return a.clearProxySettings(false), nil
	case "repair_proxy_residual":
		return a.clearProxySettings(true), nil
	case "clean_all_proxy_residual":
		return a.cleanAllProxyResidual(), nil
	case "renew_dhcp":
		return a.runNetworkToolCommand("刷新 DHCP 租约", "ipconfig /renew", "DHCP 续租命令已完成。"), nil
	case "sync_time":
		return a.syncTimeTool(), nil
	case "kill_occupied_port":
		return a.killOccupiedPort(), nil
	case "clear_terminal_git_proxy":
		return a.clearTerminalGitProxy(), nil
	}
	if !hasAdminPrivileges() {
		if err := a.confirmNetworkToolAdminRestart(); err != nil {
			return NetworkToolResult{}, err
		}
		return NetworkToolResult{}, errors.New("已请求管理员权限重启，请在新窗口中重新执行网络工具")
	}
	switch tool {
	case "repair_uwp_loopback":
		return a.repairUwpLoopback(), nil
	case "repair_winsock":
		return a.runStackResetTool("Winsock/LSP 修复", []string{"winsock", "reset"}, "Winsock/LSP 已修复，部分系统需要重启后完全生效。", false), nil
	case "reset_tcpip":
		return a.runStackResetTool("TCP/IP 协议栈重置", []string{"int", "ip", "reset"}, "TCP/IP 协议栈已重置，部分系统需要重启后完全生效。", true), nil
	case "repair_network_stack":
		return a.repairNetworkStack(), nil
	case "cleanup_tun_residual":
		result = NetworkToolResult{Name: "清理 TUN 残留", Command: "清理并复查 SanTian 虚拟网卡", Success: true}
		if !a.lockProxyOperation(2 * time.Second) {
			result.step("清理 TUN", errProxyOperationBusy)
			return result, nil
		}
		defer a.proxyOpMu.Unlock()
		if a.manager != nil && a.manager.Running() && a.store != nil && effectiveTun(a.store.healthSnapshot().Settings) {
			result.step("停止 TUN 代理", a.stopProxyForUser())
			a.emitState()
			if !result.Success || a.manager.Running() {
				result.step("清理 TUN", errors.New("未确认内核已停止，已取消清理"))
				return result, nil
			}
		}
		summary := cleanupTunInterfaceWithSummary(a.logger)
		if a.manager == nil || !a.manager.Running() {
			a.disableAllKillSwitches()
		}
		if summary != "" {
			result.Output += "\n处理记录：" + summary
		}
		if hasAnyTunAdapterResidual() || hasOrphanedSingTunPnPDevice() || strings.Contains(summary, "ERR:") {
			result.step("复查 TUN", errors.New("仍检测到残留设备或清理错误"))
		} else {
			result.step("复查未发现 TUN 残留网卡", nil)
		}
		return result, nil
	case "fix_firewall_rule":
		return a.fixFirewallRule(), nil
	case "toggle_ipv6":
		return a.toggleIpv6Tool(), nil
	default:
		return NetworkToolResult{}, errors.New("未知网络工具")
	}
}

func (r *NetworkToolResult) step(name string, err error) {
	if r.Output != "" {
		r.Output += "\n"
	}
	if err != nil {
		r.Success = false
		r.ExitCode = 1
		r.Output += fmt.Sprintf("失败：%s：%v", name, err)
		return
	}
	r.Output += "完成：" + name
}

func flushSystemDNS() error {
	if dnsFlushResolverCacheProc.Find() == nil {
		if ok, _, _ := dnsFlushResolverCacheProc.Call(); ok != 0 {
			return nil
		}
	}
	_, err := runCommandOutputWithEnvTimeout(5*time.Second, nil, systemBinaryPath(`WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command", "Clear-DnsClientCache -ErrorAction Stop")
	if err != nil {
		return fmt.Errorf("Windows 刷新失败，请检查 DNS 客户端服务和权限：%w", err)
	}
	return nil
}

func (a *App) flushDnsTool() NetworkToolResult {
	result := NetworkToolResult{Name: "清理电脑 DNS 缓存", Command: "刷新 sing-box、Windows 和测速 DNS 缓存", Success: true}
	// 先刷新上游，避免系统在刷新期间重新缓存旧解析结果。
	if a.manager != nil && a.manager.Running() {
		result.step("刷新 sing-box DNS 缓存", a.manager.FlushDNS())
	} else {
		result.Output = "跳过：sing-box 未运行"
	}
	result.step("刷新 Windows DNS 缓存", flushSystemDNS())
	clearTestDNSCache()
	result.step("清理测速解析缓存和直连 DNS 选择缓存", nil)
	result.Output += "\n新查询会重新填充缓存。保留现有连接和 FakeIP 映射，不清理浏览器独立缓存。"
	return result
}

func (a *App) clearProxySettings(residual bool) NetworkToolResult {
	result := NetworkToolResult{Name: "清除代理设置", Command: "关闭系统代理并重置 WinHTTP", Success: true}
	if residual {
		result.Name = "清理代理残留"
		result.Command += "，清理代理环境变量与 DNS 缓存"
	}
	if !a.lockProxyOperation(2 * time.Second) {
		result.step("关闭系统代理", errProxyOperationBusy)
		return result
	}
	defer a.proxyOpMu.Unlock()
	result.step("关闭并核验 Windows 系统代理", DisableSystemProxy())
	if !result.Success {
		return result
	}
	if a.store != nil {
		settings := a.store.healthSnapshot().Settings
		if settings.SystemProxy {
			settings.SystemProxy = false
			result.step("保存系统代理开关", a.store.UpdateSettings(settings))
			if !result.Success {
				return result
			}
		}
		if !shouldRunProxy(settings) {
			if a.manager != nil && a.manager.Running() {
				a.persistTraffic()
				result.step("停止代理内核", a.manager.StopWithoutSystemProxyCleanup())
				if !result.Success {
					a.emitState()
					return result
				}
				a.resetTrafficTracking()
			}
			a.disableAllKillSwitches()
			a.clearNetworkHealth()
			a.clearExitInfo()
		} else if a.manager != nil && a.manager.Running() {
			a.syncAlwaysOnWFPKillSwitch(settings)
		}
		a.emitState()
	}
	if hasAdminPrivileges() {
		_, err := runCommandOutput(netshExePath(), "winhttp", "reset", "proxy")
		result.step("重置 WinHTTP 代理", err)
	} else {
		winhttpOut, winhttpErr := runCommandOutput(netshExePath(), "winhttp", "show", "proxy")
		if winhttpErr == nil && isWinHTTPProxyDirectOutput(winhttpOut) {
			result.step("核验 WinHTTP 代理未开启（无需管理员重置）", nil)
		} else {
			result.Output += "\n提示：当前用户级系统代理已关闭，但重置或核验系统级 WinHTTP 代理需要管理员权限"
			result.Success = false
			result.ExitCode = 1
		}
	}
	if residual {
		result.step("清理代理环境变量并通知系统", clearProxyEnvironmentVariables(false))
		dns := a.flushDnsTool()
		result.Output += "\n" + dns.Output
		if !dns.Success {
			result.Success, result.ExitCode = false, 1
		}
	}
	return result
}

func clearProxyEnvironmentVariables(includeNoProxy bool) error {
	names := "'HTTP_PROXY','HTTPS_PROXY','ALL_PROXY'"
	if includeNoProxy {
		names += ",'NO_PROXY'"
	}
	envScript := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$targets = @('User')
if ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent().IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  $targets += 'Machine'
}
foreach ($target in $targets) {
  foreach ($name in %s) {
    if ($null -ne [Environment]::GetEnvironmentVariable($name, $target)) {
      [Environment]::SetEnvironmentVariable($name, $null, $target)
      if ($null -ne [Environment]::GetEnvironmentVariable($name, $target)) { exit 1 }
    }
  }
}
`, names)
	_, err := runCommandOutput(systemBinaryPath(`WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command", envScript)
	return err
}

func (a *App) checkSystemProxy() NetworkToolResult {
	settings, err := readSystemProxySettings()
	if err != nil {
		return NetworkToolResult{
			Name:    "检查系统代理",
			Command: "查询注册表 Internet Settings",
			Output:  fmt.Sprintf("读取系统代理设置失败：%v", err),
			Success: false,
		}
	}
	var b strings.Builder
	if settings.enabled {
		b.WriteString("系统代理状态：已启用 (ProxyEnable = 1)\n")
		b.WriteString(fmt.Sprintf("代理服务器 (ProxyServer)：%s\n", settings.server))
		if settings.bypass != "" {
			b.WriteString(fmt.Sprintf("跳过列表 (ProxyOverride)：%s\n", settings.bypass))
		}
	} else {
		b.WriteString("系统代理状态：未启用 (ProxyEnable = 0)\n")
		if settings.server != "" {
			b.WriteString(fmt.Sprintf("残留代理服务器配置：%s\n", settings.server))
		}
	}
	if settings.autoConfigURL != "" {
		b.WriteString(fmt.Sprintf("自动配置脚本 (PAC)：%s\n", settings.autoConfigURL))
	}
	return NetworkToolResult{
		Name:    "检查系统代理",
		Command: `reg query "HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings"`,
		Output:  strings.TrimSpace(b.String()),
		Success: true,
	}
}

func (a *App) checkLocalProxyPort() NetworkToolResult {
	port := 20808
	if a.store != nil {
		port = a.store.Snapshot().Settings.MixedPort
	}
	open := tcpPortOpen("127.0.0.1", port, 800*time.Millisecond)
	items, err := findTCPPortProcesses("127.0.0.1", port)
	var b strings.Builder
	b.WriteString(fmt.Sprintf("本地代理端口：%d\n", port))
	if open {
		b.WriteString("端口状态：正在监听 (Open)\n")
	} else {
		b.WriteString("端口状态：未监听 (Closed)\n")
	}
	if err != nil {
		fmt.Fprintf(&b, "查询监听进程失败：%v\n", err)
	} else if len(items) > 0 {
		b.WriteString("监听进程：\n")
		for _, item := range items {
			b.WriteString(fmt.Sprintf("  - %s\n", processLabel(item)))
		}
	} else if open {
		b.WriteString("端口已打开，未确认监听进程。\n")
	} else {
		b.WriteString("未检测到监听该端口的进程。\n")
	}
	return NetworkToolResult{
		Name:    "检查本地代理端口",
		Command: fmt.Sprintf("netstat -ano | findstr :%d", port),
		Output:  strings.TrimSpace(b.String()),
		Success: open && err == nil && len(items) > 0,
	}
}

func (a *App) openNetworkResetSettings() NetworkToolResult {
	result := NetworkToolResult{
		Name:    "重置网络",
		Command: "打开 Windows 网络重置设置页",
		Output:  "已打开 Windows 设置。请在“网络和 Internet”里进入“网络重置”，由系统页面确认执行重置。",
		Success: true,
	}
	candidates := []string{
		"ms-settings:network-reset",
		"ms-settings:network-advancedsettings",
		"ms-settings:network-status",
	}
	var lastErr error
	for _, uri := range candidates {
		if _, err := runCommandOutput("cmd", "/d", "/c", "start", "", uri); err != nil {
			lastErr = err
			continue
		}
		result.Command = "start " + uri
		if uri != candidates[0] {
			result.Output = "已打开 Windows 网络设置。不同 Windows 版本的“网络重置”入口位置不同，请在“高级网络设置”或“网络状态”页面中点击“网络重置”。"
		}
		if a.logger != nil {
			a.logger.Info("已打开网络重置设置页：%s", uri)
		}
		return result
	}
	result.Success = false
	result.ExitCode = 1
	if lastErr != nil {
		result.Output = "打开 Windows 网络重置设置页失败：" + lastErr.Error()
	}
	if a.logger != nil {
		a.logger.Error("打开网络重置设置页失败：%s", result.Output)
	}
	return result
}

func (a *App) syncTimeTool() NetworkToolResult {
	var steps []string
	ntpServers := []string{
		"ntp.aliyun.com:123",
		"time.windows.com:123",
		"pool.ntp.org:123",
	}

	var netTime time.Time
	var timeSource string
	var queryErr error

	for _, srv := range ntpServers {
		t, err := queryNtpTime(srv, 2*time.Second)
		if err == nil {
			netTime = t
			timeSource = "NTP (" + srv + ")"
			break
		}
		queryErr = err
	}

	if netTime.IsZero() {
		httpServers := []string{
			"https://api.m.taobao.com/rest/api3.do?api=mtop.common.getTimestamp",
			"https://www.qualcomm.com",
			"https://www.cloudflare.com",
		}
		for _, url := range httpServers {
			t, err := queryHttpDate(url, 2*time.Second)
			if err == nil {
				netTime = t
				timeSource = "HTTPS Date (" + url + ")"
				break
			}
		}
	}

	if netTime.IsZero() {
		return NetworkToolResult{
			Name:    "系统时间 NTP 校验与对时",
			Command: "UDP 123 (NTP) & HTTPS Date 校验",
			Output:  fmt.Sprintf("未能从公共网络时间服务器获取到时间基准：%v\n请检查电脑当前直连网络连接。", queryErr),
			Success: false,
		}
	}

	now := time.Now()
	steps = append(steps, fmt.Sprintf("本地系统时间：%s", now.Format("2006-01-02 15:04:05.000 (MST)")))
	steps = append(steps, fmt.Sprintf("网络标准时间：%s (来源：%s)", netTime.Format("2006-01-02 15:04:05.000 (MST)"), timeSource))
	diff := netTime.Sub(now)
	diffSec := diff.Seconds()
	steps = append(steps, fmt.Sprintf("时钟偏差：%+.3f 秒", diffSec))

	admin := hasAdminPrivileges()
	resynced := false
	if admin {
		_, _ = runCommandOutput(systemBinaryPath("net.exe"), "start", "w32time")
		cmdOut, cmdErr := runCommandOutput(systemBinaryPath("w32tm.exe"), "/resync")
		if cmdErr == nil {
			steps = append(steps, "Windows 时间服务已完成对时命令，以上为对时前读数。")
			resynced = true
		} else {
			steps = append(steps, fmt.Sprintf("Windows 对时失败：%v %s", cmdErr, strings.TrimSpace(stripANSI(cmdOut))))
		}
	} else {
		steps = append(steps, "ℹ 当前运行于普通用户权限，无法直接修改系统底层时钟（如需强制修改系统时间，请右键以管理员身份运行）。")
	}

	if mathAbs(diffSec) > 1.5 && !resynced {
		steps = append(steps, fmt.Sprintf("⚠ 警告：时间偏差较大（%+.3f 秒）！VMess 等协议要求时差必须在 90 秒内，建议校准系统时间以防代理节点无法握手建连。", diffSec))
	} else if admin && !resynced {
		steps = append(steps, "ℹ Windows 时间服务未配置可用同步源，但当前系统时钟偏差已在 1.5 秒安全范围内，不影响任何代理协议握手。")
	}

	return NetworkToolResult{
		Name:    "系统时间 NTP 校验与对时",
		Command: "NTP 123 / w32tm /resync",
		Output:  strings.Join(steps, "\n"),
		Success: resynced || mathAbs(diffSec) <= 1.5,
	}
}

func mathAbs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func queryNtpTime(server string, timeout time.Duration) (time.Time, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	dialTarget := server
	if host, portStr, err := net.SplitHostPort(server); err == nil && net.ParseIP(host) == nil {
		if ipStr, rErr := resolveDirectPhysicalIP(ctx, host); rErr == nil && ipStr != "" {
			dialTarget = net.JoinHostPort(ipStr, portStr)
		}
	}
	dialer := newDirectPhysicalUDPDialer(timeout)
	conn, err := dialer.DialContext(ctx, "udp", dialTarget)
	if err != nil {
		return time.Time{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))

	req := make([]byte, 48)
	req[0] = 0x1B // LI = 0, VN = 3, Mode = 3 (client)

	if _, err := conn.Write(req); err != nil {
		return time.Time{}, err
	}

	resp := make([]byte, 48)
	if _, err := conn.Read(resp); err != nil {
		return time.Time{}, err
	}

	sec := binary.BigEndian.Uint32(resp[40:44])
	frac := binary.BigEndian.Uint32(resp[44:48])
	if sec == 0 {
		return time.Time{}, errors.New("无效的 NTP 时间戳")
	}
	unixSec := int64(sec) - 2208988800
	nano := int64(float64(frac) / 4294967296.0 * 1e9)
	return time.Unix(unixSec, nano), nil
}

func queryHttpDate(urlStr string, timeout time.Duration) (time.Time, error) {
	transport := &http.Transport{
		Proxy:             nil,
		DisableKeepAlives: true,
		DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
			dialAddr := addr
			if host, portStr, err := net.SplitHostPort(addr); err == nil && net.ParseIP(host) == nil {
				if ipStr, rErr := resolveDirectPhysicalIP(dialCtx, host); rErr == nil && ipStr != "" {
					dialAddr = net.JoinHostPort(ipStr, portStr)
				}
			}
			return newDirectPhysicalDialer(timeout).DialContext(dialCtx, network, dialAddr)
		},
	}
	defer transport.CloseIdleConnections()
	client := http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
	resp, err := client.Head(urlStr)
	if err != nil {
		return time.Time{}, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	dateStr := resp.Header.Get("Date")
	if dateStr == "" {
		return time.Time{}, errors.New("无 Date 头部")
	}
	return http.ParseTime(dateStr)
}

func parseUwpLoopbackSummary(out string) (int, int, error) {
	lines := strings.Split(strings.TrimSpace(stripANSI(out)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		var c, t int
		if n, err := fmt.Sscanf(line, "%d/%d", &c, &t); err == nil && n == 2 && c >= 0 && t >= 0 {
			return c, t, nil
		}
	}
	return 0, 0, errors.New("未读取到 UWP 回环免除统计输出")
}

func (a *App) repairUwpLoopback() NetworkToolResult {
	script := `
$ErrorActionPreference = 'Stop'
$WarningPreference = 'SilentlyContinue'
$ProgressPreference = 'SilentlyContinue'
$sids = New-Object 'System.Collections.Generic.HashSet[string]' ([System.StringComparer]::OrdinalIgnoreCase)
foreach ($p in @(
  'HKCU:\Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppContainer\Mappings',
  'Registry::HKEY_USERS\*\Software\Classes\Local Settings\Software\Microsoft\Windows\CurrentVersion\AppContainer\Mappings'
)) {
  $items = @(Get-ChildItem -Path $p -ErrorAction SilentlyContinue)
  foreach ($item in $items) {
    if ($item.PSChildName) { [void]$sids.Add($item.PSChildName) }
  }
}
$count = 0
foreach ($sid in $sids) {
  & "$env:SystemRoot\System32\CheckNetIsolation.exe" LoopbackExempt -a "-p=$sid" 2>$null | Out-Null
  if ($LASTEXITCODE -eq 0) { $count++ }
}
Write-Output "$count/$($sids.Count)"
`
	out, err := runCommandOutput(systemBinaryPath(`WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command", script)
	var count, total int
	if err == nil {
		count, total, err = parseUwpLoopbackSummary(out)
	}
	result := NetworkToolResult{Name: "UWP 应用回环代理免除", Command: "CheckNetIsolation.exe LoopbackExempt -a", Success: true}
	if err == nil && total == 0 {
		result.step("当前系统未检测到 UWP 应用容器（0 个），无需配置回环免除", nil)
		return result
	}
	if err == nil && count != total {
		err = fmt.Errorf("命令成功 %d/%d，请检查应用和权限", count, total)
	}
	result.step(fmt.Sprintf("配置 UWP 回环免除（%d 个应用）", total), err)
	return result
}

func (a *App) killOccupiedPort() NetworkToolResult {
	port := 20808
	mapPort := 52001
	var extraPorts []int
	if a.store != nil {
		snap := a.store.Snapshot()
		s := snap.Settings
		if s.MixedPort > 0 {
			port = s.MixedPort
		}
		if s.ProxyMapStartPort > 0 {
			mapPort = s.ProxyMapStartPort
		}
		if s.ProxyMap {
			count := len(proxyMapNodesForSettings(snap.Nodes, s))
			if count > 64 {
				count = 64
			}
			for i := 1; i < count; i++ {
				p := mapPort + i
				if p <= 65535 {
					extraPorts = append(extraPorts, p)
				}
			}
		}
	}

	seen := map[int]bool{}
	ports := make([]int, 0, 3+len(extraPorts))
	for _, p := range append([]int{port, clashAPIPort, mapPort}, extraPorts...) {
		if p > 0 && p <= 65535 && !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	var steps []string
	var ourSingboxPID int
	if a.manager != nil && a.manager.Running() {
		ourSingboxPID = a.manager.CurrentPID()
	}
	ourGuiPID := os.Getpid()

	success := true
	for _, p := range ports {
		items, err := findTCPPortProcesses("127.0.0.1", p)
		if err != nil {
			success = false
			steps = append(steps, fmt.Sprintf("端口 %d 查询失败：%v", p, err))
			continue
		}
		if len(items) == 0 {
			steps = append(steps, fmt.Sprintf("✔ 端口 %d：当前无任何进程监听，处于空闲状态。", p))
			continue
		}
		for _, item := range items {
			if ourSingboxPID > 0 && item.PID == ourSingboxPID {
				steps = append(steps, fmt.Sprintf("✔ 端口 %d：由当前 SanTian SingBox 内核正在正常监听 (PID=%d)。", p, item.PID))
				continue
			}
			if item.PID == ourGuiPID {
				steps = append(steps, fmt.Sprintf("✔ 端口 %d：由当前客户端主程序正常持有 (PID=%d)。", p, item.PID))
				continue
			}
			pName := firstNonEmpty(item.Name, "未知程序")
			killErr := forceKillProcess(item.PID)
			if killErr == nil && !isWindowsProcessRunning(item.PID) {
				steps = append(steps, fmt.Sprintf("端口 %d 的占用进程已退出：%s (PID=%d)", p, pName, item.PID))
			} else {
				success = false
				if killErr == nil {
					killErr = errors.New("进程仍在运行")
				}
				steps = append(steps, fmt.Sprintf("⚠ 尝试终止占用端口 %d 的进程 %s (PID=%d) 失败：%v（若为系统保护进程请以管理员身份运行）", p, pName, item.PID, killErr))
			}
		}
	}

	return NetworkToolResult{
		Name:    "释放被占用的本地代理端口",
		Command: fmt.Sprintf("检测并释放端口 :%d / :%d 占用", port, mapPort),
		Output:  strings.Join(steps, "\n"),
		Success: success,
	}
}

func (a *App) clearTerminalGitProxy() NetworkToolResult {
	result := NetworkToolResult{Name: "清理终端与 Git 代理残留", Command: "git config --global --unset-all 和环境变量回读", Success: true}
	for _, key := range []string{"http.proxy", "https.proxy"} {
		_, err := runCommandOutput("git", "config", "--global", "--get-all", key)
		if err == nil {
			_, err = runCommandOutput("git", "config", "--global", "--unset-all", key)
			if err != nil {
				result.step("清除 Git 全局配置 "+key, err)
				continue
			}
			_, err = runCommandOutput("git", "config", "--global", "--get-all", key)
			if err == nil {
				err = errors.New("回读仍存在配置")
			}
		}
		if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
			err = nil
		}
		result.step("核验 Git 全局配置 "+key+" 已清除", err)
	}
	result.step("清理并核验代理环境变量", clearProxyEnvironmentVariables(true))
	if !hasAdminPrivileges() {
		result.Output += "\n当前只处理用户环境变量，未修改系统环境变量。"
	}
	result.Output += "\n已打开的终端可能仍使用旧值，请重新打开。"
	return result
}

func (a *App) fixFirewallRule() NetworkToolResult {
	singboxPath := a.toolPath("sing-box")
	result := NetworkToolResult{Name: "Windows 防火墙放行修复", Command: "netsh advfirewall firewall add rule", Success: true}
	if info, err := os.Stat(singboxPath); err != nil || info.IsDir() {
		result.step("检查内核路径", errors.New("未找到 sing-box.exe"))
		return result
	}
	netsh := netshExePath()

	// 直接通过参数切片调用 System32\netsh.exe，杜绝 cmd /c 注入
	_, _ = runCommandOutput(netsh, "advfirewall", "firewall", "delete", "rule", "name=SanTian SingBox")
	_, _ = runCommandOutput(netsh, "advfirewall", "firewall", "delete", "rule", "name=SanTian GUI")

	add := func(name, direction, path string) error {
		_, err := runCommandOutput(netsh, "advfirewall", "firewall", "add", "rule", "name="+name, "dir="+direction, "action=allow", "program="+path, "enable=yes", "profile=any")
		return err
	}
	result.step("添加内核入站规则", add("SanTian SingBox", "in", singboxPath))
	result.step("添加内核出站规则", add("SanTian SingBox", "out", singboxPath))
	exePath, err := os.Executable()
	if err == nil {
		err = add("SanTian GUI", "in", exePath)
	}
	result.step("添加客户端入站规则", err)
	return result
}

func parseIpv6ToggleOutput(out string) string {
	lines := strings.Split(strings.TrimSpace(stripANSI(out)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		token := strings.TrimSpace(lines[i])
		if token == "ENABLED" || token == "DISABLED" {
			return token
		}
	}
	return ""
}

func (a *App) toggleIpv6Tool() NetworkToolResult {
	checkScript := `
$ErrorActionPreference = 'Stop'
$WarningPreference = 'SilentlyContinue'
$ProgressPreference = 'SilentlyContinue'
$adapters = @(Get-NetAdapterBinding -ComponentId ms_tcpip6 -WarningAction SilentlyContinue | Where-Object { $_.Name -notlike "*Wintun*" -and $_.Name -notlike "*SanTian*" })
if (!$adapters.Count) { exit 2 }
$enabled = @($adapters | Where-Object { $_.Enabled -eq $true })
$target = ($enabled.Count -eq 0)
foreach ($adapter in $adapters) {
  if ($adapter.Enabled -eq $target) { continue }
  if ($target) { Enable-NetAdapterBinding -InputObject $adapter -WarningAction SilentlyContinue | Out-Null }
  else { Disable-NetAdapterBinding -InputObject $adapter -WarningAction SilentlyContinue | Out-Null }
}
$after = @(Get-NetAdapterBinding -ComponentId ms_tcpip6 -WarningAction SilentlyContinue | Where-Object { $_.Name -in $adapters.Name -and $_.Enabled -eq $target })
if ($after.Count -ne $adapters.Count) { exit 3 }
if ($target) { Write-Output 'ENABLED' } else { Write-Output 'DISABLED' }
`
	out, err := runCommandOutput(systemBinaryPath(`WindowsPowerShell\v1.0\powershell.exe`), "-NoProfile", "-NonInteractive", "-Command", checkScript)
	result := NetworkToolResult{Name: "IPv6 诊断与一键开关", Command: "切换并回读 IPv6 网卡绑定", Success: true}
	parsedState := parseIpv6ToggleOutput(out)
	if err == nil && parsedState == "" {
		err = errors.New("未收到网卡绑定确认")
	}
	if err != nil {
		result.step("切换或复查 IPv6 绑定", err)
		return result
	}
	state := "禁用"
	if parsedState == "ENABLED" {
		state = "启用"
	}
	result.step("已核验 IPv6 绑定状态："+state, nil)
	result.step("刷新 Windows DNS 缓存", flushSystemDNS())
	clearTestDNSCache()
	return result
}

func isWinHTTPProxyDirectOutput(out string) bool {
	lower := strings.ToLower(strings.TrimSpace(stripANSI(out)))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "proxy server(s)") ||
		strings.Contains(lower, "代理服务器:") ||
		strings.Contains(lower, "代理服务器 :") ||
		strings.Contains(lower, "代理服务器：") ||
		strings.Contains(lower, "bypass list") ||
		strings.Contains(lower, "绕过列表") {
		return false
	}
	return strings.Contains(lower, "direct access") ||
		strings.Contains(lower, "no proxy server") ||
		strings.Contains(lower, "直接访问") ||
		strings.Contains(lower, "没有代理服务器")
}

func netshIPResetCounts(out string) (okCount int, failCount int) {
	clean := strings.ToLower(strings.TrimSpace(stripANSI(out)))
	if clean == "" {
		return 0, 0
	}
	okCount = strings.Count(clean, "ok!") + strings.Count(clean, "完成!") + strings.Count(clean, "完成！")
	failCount = strings.Count(clean, "failed") + strings.Count(clean, "失败")
	return okCount, failCount
}

func netshResetError(out string, cmdErr error) error {
	// 未指明失败项的“拒绝访问”不能推断为系统保留项，保留原始退出错误。
	if cmdErr != nil {
		return cmdErr
	}
	_, failed := netshIPResetCounts(out)
	if failed > 0 || strings.Contains(strings.ToLower(out), "access is denied") || strings.Contains(out, "拒绝访问") {
		return errors.New("网络重置输出包含失败项")
	}
	return nil
}

func (a *App) runStackResetTool(name string, netshArgs []string, successText string, ipReset bool) NetworkToolResult {
	cmdText := "netsh " + strings.Join(netshArgs, " ")
	result := NetworkToolResult{Name: name, Command: cmdText, Success: true}
	if !a.lockProxyOperation(2 * time.Second) {
		result.step(name, errProxyOperationBusy)
		return result
	}
	defer a.proxyOpMu.Unlock()

	var prevSettings Settings
	hasPrevSettings := false
	if a.store != nil {
		prevSettings = a.store.Snapshot().Settings
		normalizeSettings(&prevSettings)
		hasPrevSettings = shouldRunProxy(prevSettings)
	}

	wasRunning := a.manager != nil && a.manager.Running()
	if wasRunning {
		stopErr := a.stopProxyForUser()
		a.emitState()
		if stopErr != nil || a.manager.Running() {
			if stopErr == nil {
				stopErr = errors.New("未确认代理内核已停止")
			}
			result.step("重置系统网络栈前安全停止代理与释放防漏规则", stopErr)
			return result
		}
		a.disableAllKillSwitches()
		result.step("已安全停止运行中的代理内核并释放 WFP 防护会话", nil)
	}

	rawOut, err := runCommandOutput(netshExePath(), netshArgs...)
	cleanOut := strings.TrimSpace(stripANSI(rawOut))
	err = netshResetError(cleanOut, err)
	if err != nil && ipReset {
		if okCount, failCount := netshIPResetCounts(cleanOut); failCount > 0 {
			cleanOut += fmt.Sprintf("\n协议栈重置未全部完成：成功 %d 项，失败 %d 项。", okCount, failCount)
		}
	}
	if cleanOut != "" {
		if result.Output != "" {
			result.Output += "\n"
		}
		result.Output += cleanOut
	}
	if err != nil {
		result.Success = false
		result.ExitCode = 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
		}
		if cleanOut == "" {
			result.step(name, err)
		}
		if wasRunning && hasPrevSettings && a.store != nil {
			if uErr := a.store.UpdateSettings(prevSettings); uErr != nil {
				result.Output += fmt.Sprintf("\n【恢复状态】恢复原代理设置失败（%v），请手动检查并重新开启代理。", uErr)
				a.emitState()
			} else {
				if restoreErr := a.startLocked(); restoreErr == nil {
					a.syncAlwaysOnWFPKillSwitch(prevSettings)
					a.emitState()
					result.Output += "\n【恢复状态】底层重置未成功，已自动恢复重置前的代理运行状态。"
					if a.logger != nil {
						a.logger.Info("网络工具 [%s] 未成功，已自动恢复重置前的代理运行状态", result.Name)
					}
				} else {
					_ = a.disableStoredProxyEntrances("网络重置失败回退")
					a.disableAllKillSwitches()
					a.emitState()
					result.Output += fmt.Sprintf("\n【恢复状态】底层重置未成功，尝试自动恢复原代理失败（%v），当前代理已保持关闭，请手动重新开启。", restoreErr)
					if a.logger != nil {
						a.logger.Error("网络工具 [%s] 失败后恢复原代理失败：%v", result.Name, restoreErr)
					}
				}
			}
		}
	} else {
		if cleanOut == "" {
			result.step(successText, nil)
		}
		if wasRunning {
			result.Output += "\n【恢复状态】为确保底层网络栈重置安全，原运行中的代理已关闭并保存为关闭状态；建议重启电脑后再手动重新开启系统代理或 TUN。"
			if a.logger != nil {
				a.logger.Info("网络工具 [%s] 已完成：原运行中的代理已安全关闭并保存关闭状态", result.Name)
			}
		}
	}
	if a.logger != nil {
		if result.Success {
			a.logger.Info("网络工具完成：%s", result.Name)
		} else {
			a.logger.Error("网络工具失败：%s，%s", result.Name, result.Output)
		}
	}
	return result
}

func (a *App) diagnoseProxyEnv() NetworkToolResult {
	portRes := a.checkLocalProxyPort()
	sysRes := a.checkSystemProxy()
	winhttpOut, winhttpErr := runCommandOutput("cmd", "/d", "/c", "chcp 65001>nul & netsh winhttp show proxy")
	winhttpText := strings.TrimSpace(stripANSI(winhttpOut))
	if winhttpText == "" {
		winhttpText = "未读取到 WinHTTP 代理配置。"
	}
	var b strings.Builder
	b.WriteString("【1. 本地代理端口监听】\n")
	b.WriteString(strings.TrimSpace(portRes.Output))
	b.WriteString("\n\n【2. Windows 系统代理】\n")
	b.WriteString(strings.TrimSpace(sysRes.Output))
	b.WriteString("\n\n【3. WinHTTP 系统服务代理】\n")
	b.WriteString(winhttpText)
	ok := portRes.Success && sysRes.Success && winhttpErr == nil
	res := NetworkToolResult{
		Name:    "代理与端口环境自检",
		Command: "本地端口监听 + 注册表系统代理 + WinHTTP 代理综合诊断",
		Output:  b.String(),
		Success: ok,
	}
	if !ok {
		res.ExitCode = 1
	}
	if a.logger != nil {
		a.logger.Info("网络工具完成：%s", res.Name)
	}
	return res
}

func (a *App) cleanAllProxyResidual() NetworkToolResult {
	sysClean := a.clearProxySettings(true)
	gitClean := a.clearTerminalGitProxy()
	var b strings.Builder
	b.WriteString("【系统代理 / WinHTTP / 环境变量 / DNS】\n")
	b.WriteString(strings.TrimSpace(sysClean.Output))
	b.WriteString("\n\n【终端与 Git 全局代理】\n")
	b.WriteString(strings.TrimSpace(gitClean.Output))
	ok := sysClean.Success && gitClean.Success
	res := NetworkToolResult{
		Name:    "全面清理代理残留",
		Command: "关闭系统代理 + 重置 WinHTTP + 清除用户代理环境变量 + 清除 Git 全局代理",
		Output:  b.String(),
		Success: ok,
	}
	if !ok {
		res.ExitCode = 1
	}
	return res
}

func (a *App) repairNetworkStack() NetworkToolResult {
	ws := a.runStackResetTool("Winsock/LSP 修复", []string{"winsock", "reset"}, "Winsock/LSP 已修复。", false)
	ip := a.runStackResetTool("TCP/IP 协议栈重置", []string{"int", "ip", "reset"}, "TCP/IP 协议栈已重置。", true)
	ok := ws.Success && ip.Success
	res := NetworkToolResult{
		Name:    "Winsock 与协议栈修复",
		Command: "netsh winsock reset & netsh int ip reset",
		Output:  "【Winsock 套接字修复】\n" + strings.TrimSpace(ws.Output) + "\n\n【TCP/IP 协议栈重置】\n" + strings.TrimSpace(ip.Output),
		Success: ok,
	}
	if !ok {
		res.ExitCode = 1
	}
	return res
}

func (a *App) runNetworkToolCommand(name string, command string, successText string) NetworkToolResult {
	output, err := runCommandOutput("cmd", "/d", "/c", "chcp 65001>nul & "+command)
	output = strings.TrimSpace(stripANSI(output))
	result := NetworkToolResult{
		Name:    name,
		Command: command,
		Output:  output,
		Success: err == nil,
	}
	if result.Success && result.Output == "" {
		result.Output = successText
	}
	if !result.Success {
		result.ExitCode = 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exitErr.ExitCode()
		}
		if result.Output == "" {
			result.Output = err.Error()
		}
	}
	if a.logger != nil {
		if result.Success {
			a.logger.Info("网络工具完成：%s", result.Name)
		} else {
			a.logger.Error("网络工具失败：%s，%s", result.Name, result.Output)
		}
	}
	return result
}

func (a *App) StartIperf3(options IperfStartOptions) (result IperfStartResult, err error) {
	defer a.recoverError("启动 iperf3", &err)
	target, port, err := parseIperfTarget(options.Target)
	if err != nil {
		return IperfStartResult{}, err
	}
	parallel := options.Parallel
	if parallel <= 0 {
		parallel = 8
	}
	if parallel > 64 {
		return IperfStartResult{}, errors.New("线程不能超过 64")
	}
	mode := strings.ToLower(strings.TrimSpace(options.Mode))
	if mode != "download" {
		mode = "upload"
	}
	path := a.toolPath("iperf3")
	if _, err := os.Stat(path); err != nil {
		return IperfStartResult{}, fmt.Errorf("未找到 iperf3：%s", path)
	}
	netMode := strings.ToLower(strings.TrimSpace(options.NetworkMode))
	if netMode != "proxy" && a.isFullTunRunning() {
		return IperfStartResult{}, errors.New("当前已开启全局 TUN 虚拟网卡接管，无法在不关闭 TUN 的情况下绕过虚拟网卡执行纯本机直连测速；请切换为「当前网络/TUN」模式测试代理出口，或先暂停 TUN 后再测本机直连")
	}
	a.iperfMu.Lock()
	if a.iperfCancel != nil {
		a.iperfMu.Unlock()
		return IperfStartResult{}, errors.New("iperf3 正在运行，请先停止")
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.iperfCancel = cancel
	a.iperfMu.Unlock()

	args := []string{"-c", target, "-P", strconv.Itoa(parallel)}
	if port > 0 {
		args = append(args, "-p", strconv.Itoa(port))
	}
	if mode == "download" {
		args = append(args, "-R")
	}
	command := "iperf3 " + strings.Join(args, " ")
	a.emitIperfOutput("开始执行：" + command)
	var env []string
	if netMode == "proxy" {
		a.emitIperfOutput("网络模式：当前网络/TUN；若 TUN 已开启，测速流量将通过代理节点转发。")
		env = os.Environ()
	} else {
		a.emitIperfOutput("网络模式：本机直连；已清理代理环境变量。")
		env = directNetworkEnv(os.Environ())
	}
	safeGo(a.logger, "运行 iperf3", func() {
		a.runIperf3(ctx, path, args, env)
	})
	return IperfStartResult{Command: command}, nil
}

func (a *App) StopIperf3() (err error) {
	defer a.recoverError("停止 iperf3", &err)
	a.iperfMu.Lock()
	cancel := a.iperfCancel
	a.iperfMu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	a.emitIperfOutput("正在停止 iperf3")
	return nil
}

func (a *App) StartLocalSpeedtest(options LocalSpeedtestStartOptions) (result LocalSpeedtestStartResult, err error) {
	defer a.recoverError("启动本地测速", &err)
	path := a.toolPath("speedtest")
	if _, err := os.Stat(path); err != nil {
		return LocalSpeedtestStartResult{}, fmt.Errorf("未找到 Speedtest CLI：%s", path)
	}
	env, networkText, err := a.localSpeedtestEnv(options.NetworkMode)
	if err != nil {
		return LocalSpeedtestStartResult{}, err
	}
	a.localSpeedtestMu.Lock()
	if a.localSpeedtestCancel != nil {
		a.localSpeedtestMu.Unlock()
		return LocalSpeedtestStartResult{}, errors.New("本地测速正在运行，请先停止")
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.localSpeedtestCancel = cancel
	a.localSpeedtestMu.Unlock()

	args := []string{"--accept-license", "--accept-gdpr", "--progress=yes"}
	serverID := strings.TrimSpace(options.ServerID)
	if serverID != "" {
		if _, err := strconv.Atoi(serverID); err != nil {
			a.localSpeedtestMu.Lock()
			a.localSpeedtestCancel = nil
			a.localSpeedtestMu.Unlock()
			cancel()
			return LocalSpeedtestStartResult{}, errors.New("测速服务器 ID 必须是数字")
		}
		args = append(args, "--server-id", serverID)
	}
	command := "speedtest " + strings.Join(args, " ")
	a.emitLocalSpeedtestOutput("开始执行：" + command)
	a.emitLocalSpeedtestOutput(networkText)
	if serverID == "" {
		a.emitLocalSpeedtestOutput("测速服务器：自动选择")
	} else {
		a.emitLocalSpeedtestOutput("测速服务器 ID：" + serverID)
	}
	if a.logger != nil {
		a.logger.Info("本地测速：Ookla Speedtest CLI")
	}
	safeGo(a.logger, "运行本地测速", func() {
		a.runLocalSpeedtest(ctx, path, args, env)
	})
	return LocalSpeedtestStartResult{Command: command}, nil
}

func (a *App) StopLocalSpeedtest() (err error) {
	defer a.recoverError("停止本地测速", &err)
	a.localSpeedtestMu.Lock()
	cancel := a.localSpeedtestCancel
	a.localSpeedtestMu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	a.emitLocalSpeedtestOutput("正在停止本地测速")
	return nil
}

func (a *App) ListLocalSpeedtestServers(options LocalSpeedtestServerListOptions) (result []LocalSpeedtestServer, err error) {
	defer a.recoverError("获取本地测速服务器", &err)
	path := a.toolPath("speedtest")
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("未找到 Speedtest CLI：%s", path)
	}
	env, networkText, err := a.localSpeedtestEnv(options.NetworkMode)
	if err != nil {
		return nil, err
	}
	a.emitLocalSpeedtestOutput(networkText)
	output, runErr := a.runLocalSpeedtestServerList(path, env)
	servers := parseLocalSpeedtestServers(output)
	if len(servers) == 0 {
		message := strings.TrimSpace(stripANSI(output))
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		if message == "" {
			message = "未获取到服务器列表"
		}
		return nil, errors.New(a.localSpeedtestServerListError(options.NetworkMode, message))
	}
	return servers, nil
}

func (a *App) StartMTR(target string) (result MTRStartResult, err error) {
	return a.startMTR(MTRStartOptions{Target: target, NetworkMode: "local"})
}

func (a *App) StartMTRWithOptions(options MTRStartOptions) (result MTRStartResult, err error) {
	return a.startMTR(options)
}

func (a *App) startMTR(options MTRStartOptions) (result MTRStartResult, err error) {
	defer a.recoverError("启动 MTR", &err)
	target := strings.TrimSpace(options.Target)
	if err := validateMTRTarget(target); err != nil {
		return MTRStartResult{}, err
	}
	path := a.toolPath("nexttrace")
	if _, err := os.Stat(path); err != nil {
		return MTRStartResult{}, fmt.Errorf("未找到 NextTrace：%s", path)
	}
	a.emitMTROutput("NextTrace 路径：" + path)
	networkMode := normalizeMTRNetworkMode(options.NetworkMode)
	env, networkText, err := a.mtrNetworkEnv(networkMode)
	if err != nil {
		return MTRStartResult{}, err
	}
	a.emitMTROutput(networkText)
	var args []string
	proto := strings.ToLower(strings.TrimSpace(options.Protocol))
	if strings.HasPrefix(proto, "tcp") {
		port := options.Port
		if port <= 0 {
			if proto == "tcp_80" {
				port = 80
			} else {
				port = 443
			}
		}
		if port > 65535 {
			return MTRStartResult{}, errors.New("MTR 端口超出有效范围 (1-65535)")
		}
		a.emitMTROutput(fmt.Sprintf("探测协议：TCP SYN (目标端口 %d)", port))
		args = []string{"-4", "--tcp", "-p", strconv.Itoa(port), "--mtr", "--raw", "--no-color", "--queries", "1", "--ttl-time", "800", "--timeout", "1200", "--", target}
	} else {
		a.emitMTROutput("探测协议：ICMP Socket")
		args = []string{"-4", "--icmp-mode", "1", "--mtr", "--raw", "--no-color", "--queries", "1", "--ttl-time", "800", "--timeout", "1200", "--", target}
	}
	a.mtrMu.Lock()
	if a.mtrCancel != nil {
		a.mtrMu.Unlock()
		return MTRStartResult{}, errors.New("MTR 正在运行，请先停止")
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.mtrCancel = cancel
	a.mtrMu.Unlock()

	command := "nexttrace " + strings.Join(args, " ")
	a.emitMTROutput("开始执行：" + command)
	if a.logger != nil {
		a.logger.Info("MTR：%s，网络=%s", target, networkMode)
	}
	safeGo(a.logger, "运行 MTR", func() {
		a.runMTR(ctx, path, args, env)
	})
	return MTRStartResult{Command: command}, nil
}

func normalizeMTRNetworkMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "proxy", "current", "tun":
		return "proxy"
	default:
		return "local"
	}
}

func (a *App) isFullTunRunning() bool {
	if a == nil || a.store == nil || a.manager == nil || !a.manager.Running() {
		return false
	}
	settings := a.store.Snapshot().Settings
	if !settings.Tun {
		return false
	}
	config, err := a.manager.readRuntimeConfig()
	return err == nil && hasTunInbound(config)
}

func (a *App) mtrNetworkEnv(mode string) ([]string, string, error) {
	if mode != "proxy" {
		if a.isFullTunRunning() {
			return nil, "", errors.New("当前已开启全局 TUN 虚拟网卡接管，本机直连 MTR 会被虚拟网卡捕获；请切换为「当前代理节点」追踪，或先暂停 TUN 后再执行本地直连 MTR")
		}
		return directNetworkEnv(os.Environ()), "追踪模式：本地直连，已清理代理环境变量", nil
	}
	if a == nil || a.store == nil {
		return nil, "", errors.New("无法读取代理状态，不能使用当前代理节点追踪")
	}
	settings := a.store.Snapshot().Settings
	if effectiveTun(settings) {
		if a.manager == nil || !a.manager.Running() {
			return nil, "", errors.New("当前代理节点追踪需要 TUN 正在运行，请先开启 TUN")
		}
		config, err := a.manager.readRuntimeConfig()
		if err != nil || !hasTunInbound(config) {
			return nil, "", errors.New("当前代理节点追踪需要 TUN 已真实接管网络，请重新开启 TUN 后再试")
		}
		return directNetworkEnv(os.Environ()), "追踪模式：当前代理节点，检测到 TUN 正在运行，将使用当前 TUN 出口", nil
	}
	if settings.SystemProxy {
		return nil, "", errors.New("系统代理只能代理网页/应用的 HTTP 或 SOCKS 流量，不能接管 ICMP MTR；请切换到 TUN 模式后再使用当前代理节点 MTR")
	}
	return nil, "", errors.New("当前未开启可用于 MTR 的代理入口；请开启 TUN 后再使用当前代理节点 MTR")
}

func (a *App) StopMTR() (err error) {
	defer a.recoverError("停止 MTR", &err)
	a.mtrMu.Lock()
	cancel := a.mtrCancel
	a.mtrMu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	a.emitMTROutput("正在停止 MTR")
	return nil
}

func (a *App) toolStatus(name string, args ...string) ToolStatus {
	path := a.toolPath(name)
	status := ToolStatus{Name: name, Path: path}
	if _, err := os.Stat(path); err != nil {
		status.ErrorText = "未找到工具"
		return status
	}
	output, err := runToolWithTimeout(path, a.root, 8*time.Second, args...)
	status.Version = firstOutputLine(stripANSI(output))
	if err != nil && status.Version == "" {
		status.ErrorText = trimForLog(stripANSI(err.Error()))
		return status
	}
	status.Ready = true
	return status
}

func (a *App) runStreamingTool(
	ctx context.Context,
	path string,
	args []string,
	dir string,
	env []string,
	emit func(string),
	pipe func(io.Reader, chan<- struct{}),
	onFinish func(),
) {
	defer onFinish()
	cmd := exec.CommandContext(ctx, path, args...)
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	hideCommandWindow(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		emit("读取输出失败：" + err.Error())
		return
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		emit("读取错误输出失败：" + err.Error())
		return
	}
	if err := cmd.Start(); err != nil {
		emit("启动失败：" + err.Error())
		return
	}
	done := make(chan struct{}, 2)
	go pipe(stdout, done)
	go pipe(stderr, done)
	// Per Go os/exec contract, drain StdoutPipe/StderrPipe BEFORE cmd.Wait()
	if !waitOutputReaders(done, 2, 10*time.Minute) {
		emit("读取剩余输出超时，任务已结束")
	}
	err = cmd.Wait()
	if ctx.Err() == context.Canceled {
		emit("已停止")
		return
	}
	if err != nil {
		emit("执行失败：" + err.Error())
	}
}

func (a *App) runIperf3(ctx context.Context, path string, args []string, env []string) {
	a.runStreamingTool(ctx, path, args, a.root, env, a.emitIperfOutput, a.pipeIperfOutput, func() {
		a.iperfMu.Lock()
		a.iperfCancel = nil
		a.iperfMu.Unlock()
		a.emitIperfOutput("iperf3 已结束")
	})
}

func (a *App) pipeIperfOutput(reader io.Reader, done chan<- struct{}) {
	defer func() { done <- struct{}{} }()
	scanReaderLines(reader, a.emitIperfOutput)
}

func (a *App) runLocalSpeedtest(ctx context.Context, path string, args []string, env []string) {
	a.runStreamingTool(ctx, path, args, a.root, env, a.emitLocalSpeedtestOutput, a.pipeLocalSpeedtestOutput, func() {
		a.localSpeedtestMu.Lock()
		a.localSpeedtestCancel = nil
		a.localSpeedtestMu.Unlock()
		a.emitLocalSpeedtestOutput("本地测速已结束")
	})
}

func (a *App) pipeLocalSpeedtestOutput(reader io.Reader, done chan<- struct{}) {
	defer func() { done <- struct{}{} }()
	scanReaderChunks(reader, a.emitLocalSpeedtestOutput)
}

func (a *App) runLocalSpeedtestServerList(path string, env []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--accept-license", "--accept-gdpr", "--servers")
	if strings.TrimSpace(a.root) != "" {
		cmd.Dir = a.root
	}
	cmd.Env = env
	hideCommandWindow(cmd)
	var buffer bytes.Buffer
	cmd.Stdout = &buffer
	cmd.Stderr = &buffer
	err := cmd.Run()
	output := buffer.String()
	if ctx.Err() == context.DeadlineExceeded {
		return output, errors.New("获取测速服务器超时")
	}
	return output, err
}

func parseLocalSpeedtestServers(output string) []LocalSpeedtestServer {
	linePattern := regexp.MustCompile(`^\s*(\d+)\s+(.+?)\s{2,}(.+?)\s{2,}(.+?)\s*$`)
	servers := make([]LocalSpeedtestServer, 0)
	for _, line := range strings.Split(stripANSI(output), "\n") {
		line = strings.TrimRight(line, "\r")
		match := linePattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		servers = append(servers, LocalSpeedtestServer{
			ID:       strings.TrimSpace(match[1]),
			Name:     strings.TrimSpace(match[2]),
			Location: strings.TrimSpace(match[3]),
			Country:  strings.TrimSpace(match[4]),
		})
	}
	return servers
}

func (a *App) runMTR(ctx context.Context, path string, args []string, env []string) {
	a.runStreamingTool(ctx, path, args, toolExecDir(path), env, a.emitMTROutput, a.pipeMTROutput, func() {
		a.mtrMu.Lock()
		a.mtrCancel = nil
		a.mtrMu.Unlock()
		a.emitMTROutput("MTR 已结束")
	})
}

func (a *App) pipeMTROutput(reader io.Reader, done chan<- struct{}) {
	defer func() { done <- struct{}{} }()
	scanReaderLines(reader, func(line string) {
		a.emitMTROutput(line)
		if isAdminRequiredToolOutput(line) {
			a.emitMTROutput("权限检查失败：当前运行实例不是有效管理员权限，请退出托盘旧实例后重新以管理员身份运行")
		}
	})
}

func waitOutputReaders(done <-chan struct{}, count int, timeout time.Duration) bool {
	if count <= 0 {
		return true
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for range count {
		select {
		case <-done:
		case <-timer.C:
			return false
		}
	}
	return true
}

func isAdminRequiredToolOutput(line string) bool {
	text := strings.ToLower(strings.TrimSpace(line))
	return strings.Contains(text, "没有管理员权限") ||
		strings.Contains(text, "administrator")
}

func scanReaderLines(reader io.Reader, emit func(string)) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		emit(scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		emit("读取输出异常：" + err.Error())
	}
}

func scanReaderChunks(reader io.Reader, emit func(string)) {
	buffer := make([]byte, 4096)
	var pending strings.Builder
	flush := func() {
		text := strings.TrimSpace(pending.String())
		pending.Reset()
		if text != "" {
			emit(text)
		}
	}
	for {
		n, err := reader.Read(buffer)
		if n > 0 {
			for _, b := range buffer[:n] {
				if b == '\r' || b == '\n' {
					flush()
					continue
				}
				pending.WriteByte(b)
				if pending.Len() >= 64*1024 {
					flush()
				}
			}
		}
		if err != nil {
			flush()
			if err != io.EOF {
				emit("读取输出异常：" + err.Error())
			}
			return
		}
	}
}

func (a *App) emitIperfOutput(line string) {
	if a.ctx == nil {
		return
	}
	wailsRuntime.EventsEmit(a.ctx, "iperf-output", stripANSI(line))
}

func (a *App) emitLocalSpeedtestOutput(line string) {
	if a.ctx == nil {
		return
	}
	wailsRuntime.EventsEmit(a.ctx, "local-speedtest-output", stripANSI(line))
}

func (a *App) emitMTROutput(line string) {
	if a.ctx == nil {
		return
	}
	wailsRuntime.EventsEmit(a.ctx, "mtr-output", stripANSI(line))
}

func directNetworkEnv(env []string) []string {
	blocked := map[string]bool{
		"http_proxy":  true,
		"https_proxy": true,
		"all_proxy":   true,
		"no_proxy":    true,
	}
	result := make([]string, 0, len(env)+4)
	for _, item := range env {
		key, _, ok := strings.Cut(item, "=")
		if !ok {
			result = append(result, item)
			continue
		}
		if blocked[strings.ToLower(key)] {
			continue
		}
		result = append(result, item)
	}
	return append(result, "HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "NO_PROXY=")
}

func (a *App) localSpeedtestEnv(networkMode string) ([]string, string, error) {
	switch strings.ToLower(strings.TrimSpace(networkMode)) {
	case "proxy":
		return directNetworkEnv(os.Environ()), a.localSpeedtestTunText(), nil
	case "http_proxy":
		proxyURL := a.localSpeedtestProxyURL()
		if proxyURL == "" {
			return nil, "", errors.New("HTTP 代理模式需要软件代理正在运行且本地端口可用")
		}
		return proxyNetworkEnv(os.Environ(), proxyURL), "已选择 HTTP 代理兼容模式，测速将使用：" + proxyURL, nil
	default:
		if a.isFullTunRunning() {
			return nil, "", errors.New("当前已开启全局 TUN 虚拟网卡接管，无法在不关闭 TUN 的情况下执行纯本机直连测速；请切换为「当前网络/TUN」或「HTTP 代理」模式，或先暂停 TUN 后再测本机直连")
		}
		return directNetworkEnv(os.Environ()), "已清理代理环境变量，测速将使用本机直连网络", nil
	}
}

func (a *App) localSpeedtestTunText() string {
	prefix := "已选择当前网络/TUN模式，测速不会强制注入 HTTP_PROXY；"
	if a == nil || a.store == nil {
		return prefix + "无法读取 TUN 设置，测速将使用系统当前网络"
	}
	settings := a.store.Snapshot().Settings
	if !effectiveTun(settings) {
		return prefix + "当前未开启 TUN，测速将使用系统当前网络"
	}
	if a.manager == nil || !a.manager.Running() {
		return prefix + "TUN 已开启但 sing-box 内核未运行，测速将使用系统当前网络"
	}
	config, err := a.manager.readRuntimeConfig()
	if err != nil {
		return prefix + "TUN 已开启但无法读取运行配置，测速将使用系统当前网络"
	}
	if !hasTunInbound(config) {
		return prefix + "TUN 已开启但运行配置里没有 TUN 入站，测速将使用系统当前网络"
	}
	return prefix + "检测到 TUN 正在运行，测速将使用当前 TUN/系统路由出口"
}

func (a *App) localSpeedtestProxyURL() string {
	if a == nil || a.manager == nil || !a.manager.Running() || a.store == nil {
		return ""
	}
	port := a.store.Snapshot().Settings.MixedPort
	if port < 1 || port > 65535 {
		return ""
	}
	return "http://127.0.0.1:" + strconv.Itoa(port)
}

func (a *App) localSpeedtestServerListError(networkMode string, message string) string {
	message = trimForLog(message)
	switch strings.ToLower(strings.TrimSpace(networkMode)) {
	case "proxy":
		state := PersistState{}
		if a != nil && a.store != nil {
			state = a.store.Snapshot()
		}
		if !state.Settings.Tun {
			return "当前网络/TUN模式不会强制使用普通代理节点。你现在没有开启 TUN，请切换到 HTTP代理，或先开启 TUN 后再获取服务器。原始错误：" + message
		}
		return "当前网络/TUN模式获取服务器失败，请确认 TUN 已接管系统网络。原始错误：" + message
	case "http_proxy":
		return "HTTP代理模式获取服务器失败，请确认软件代理正在运行且本地端口可用，或切换到当前网络/TUN。原始错误：" + message
	default:
		return "本机直连获取服务器失败，请检查本机网络是否能访问 Ookla。原始错误：" + message
	}
}

func proxyNetworkEnv(env []string, proxyURL string) []string {
	result := directNetworkEnv(env)
	if proxyURL == "" {
		return result
	}
	return append(result, "HTTP_PROXY="+proxyURL, "HTTPS_PROXY="+proxyURL, "ALL_PROXY="+proxyURL, "NO_PROXY=127.0.0.1,localhost")
}

var validHostnameRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

func isValidNetworkTargetHost(host string) bool {
	host = strings.TrimSpace(host)
	if host == "" || len(host) > 253 || strings.HasPrefix(host, "-") {
		return false
	}
	if net.ParseIP(host) != nil {
		return true
	}
	return validHostnameRE.MatchString(host)
}

func parseIperfTarget(value string) (string, int, error) {
	target := strings.TrimSpace(value)
	if target == "" {
		return "", 0, errors.New("请输入目标地址")
	}
	if len(target) > 260 || strings.ContainsAny(target, " \t\r\n/\\") {
		return "", 0, errors.New("目标地址格式无效")
	}
	// 纯 IPv4 / IPv6 地址
	if net.ParseIP(target) != nil {
		return target, 0, nil
	}
	// 支持 host:port 与 [ipv6]:port
	if host, portText, err := net.SplitHostPort(target); err == nil {
		port, perr := strconv.Atoi(strings.TrimSpace(portText))
		if perr != nil || port < 1 || port > 65535 {
			return "", 0, errors.New("目标端口无效")
		}
		host = strings.TrimSpace(host)
		if !isValidNetworkTargetHost(host) {
			return "", 0, errors.New("目标地址格式无效")
		}
		return host, port, nil
	}
	if !isValidNetworkTargetHost(target) {
		return "", 0, errors.New("目标地址格式无效")
	}
	return target, 0, nil
}

func (a *App) toolPath(name string) string {
	root := a.root
	if strings.TrimSpace(root) == "" {
		root = detectAppRoot()
	}
	return filepath.Join(root, "bin", exeName(name))
}

func toolExecDir(path string) string {
	dir := filepath.Dir(strings.TrimSpace(path))
	if dir == "." {
		return ""
	}
	return dir
}

func validateMTRTarget(target string) error {
	if target == "" {
		return errors.New("请输入 MTR 目标")
	}
	if !isValidNetworkTargetHost(target) {
		return errors.New("MTR 目标格式无效")
	}
	return nil
}

func runToolWithTimeout(path string, dir string, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = dir
	}
	hideCommandWindow(cmd)
	var buffer bytes.Buffer
	cmd.Stdout = &buffer
	cmd.Stderr = &buffer
	err := cmd.Run()
	output := buffer.String()
	if ctx.Err() == context.DeadlineExceeded {
		return output, errors.New("工具执行超时")
	}
	return output, err
}

func firstOutputLine(output string) string {
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			return trimForLog(line)
		}
	}
	return ""
}

func stripANSI(value string) string {
	return ansiEscapePattern.ReplaceAllString(value, "")
}
