package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	ruleSourceBuiltin      = "builtin"
	ruleSourceLoyalsoldier = "loyalsoldier"
	ruleSourceV2rayN       = "v2rayn"
	ruleSourceSagerNet     = "sagernet"
	ruleSourceMetaCube     = "metacubex"
	tunInterfaceName       = "SanTian"
	defaultProxyMapPort    = 52001
	startupPortTimeout     = 30 * time.Second
	tunConnectivityTimeout = 6 * time.Second
	coreVersionTimeout     = 3 * time.Second
	coreCandidateTimeout   = 20 * time.Second
	configCheckTimeout     = 15 * time.Second
	commandOutputTimeout   = 30 * time.Second
)

var (
	clashAPIAddress = "127.0.0.1:20990"
	clashAPIPort    = 20990
)

const (
	loyalsoldierRuleVersion     = "202606042304"
	loyalsoldierRuleDownloadURL = "https://github.com/Loyalsoldier/v2ray-rules-dat/releases/download/" + loyalsoldierRuleVersion
	ruleVersionCheckTimeout     = 5 * time.Second
	ruleFileDownloadTimeout     = 20 * time.Second
	maxRuleDownloadBytes        = 64 * 1024 * 1024
	maxReleaseMetadataBytes     = 4 * 1024 * 1024
	maxCoreDownloadBytes        = 256 * 1024 * 1024
	localProxyDownloadAttempts  = 2
	downloadRetryDelay          = 500 * time.Millisecond
)

var localMetadataIPCIDRs = []string{"169.254.169.254/32"}

var tunConnectivityProbeURLs = []string{
	"https://cp.cloudflare.com/generate_204",
	"https://www.google.com/generate_204",
	"https://connectivitycheck.gstatic.com/generate_204",
}

var tunRouteExcludeIPCIDRs = []string{
	"10.0.0.0/8",
	"100.64.0.0/10",
	"127.0.0.0/8",
	"169.254.0.0/16",
	"172.16.0.0/15",
	"172.18.0.0/16",
	"172.20.0.0/14",
	"172.24.0.0/13",
	"192.168.0.0/16",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"255.255.255.255/32",
	"::1/128",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
}

var domesticDoHBypassDomains = []string{
	"dns.alidns.com",
	"doh.pub",
	"sm2.doh.pub",
	"dot.pub",
	"dns.pub",
	"doh.360.cn",
	"dot.360.cn",
	"dns.rubyfish.cn",
}

var domesticDoHBypassIPCIDRs = []string{
	"223.5.5.5/32",
	"223.6.6.6/32",
	"2400:3200::1/128",
	"2400:3200:baba::1/128",
	"1.12.12.12/32",
	"120.53.53.53/32",
	"119.29.29.29/32",
	"182.254.116.116/32",
	"114.114.114.114/32",
	"114.114.115.115/32",
	"180.76.76.76/32",
}

var stealthBrowserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

var webRTCSTUNBlockPorts = []int{
	3478, 3479, 3480, 3481,
	5349,
	19302, 19303, 19304, 19305, 19306, 19307, 19308, 19309,
}

var webRTCBrowserNames = []string{
	"SunBrowser.exe", "BitBrowser.exe", "AdsPower.exe", "MoreLogin.exe", "Hubstudio.exe", "ixBrowser.exe", "orbita.exe",
	"chrome.exe", "msedge.exe", "firefox.exe", "brave.exe", "opera.exe", "vivaldi.exe",
}

var tunBlockIPCIDRs = []string{
	"0.0.0.0/8",          // 广播/本网络 (Broadcast / this host)
	"127.0.0.0/8",        // IPv4 回环 (IPv4 loopback)
	"::1/128",            // IPv6 回环 (IPv6 loopback)
	"169.254.0.0/16",     // IPv4 链路本地与云元数据 (Link-local & cloud metadata)
	"fe80::/10",          // IPv6 链路本地 (IPv6 link-local)
	"224.0.0.0/4",        // IPv4 组播 (IPv4 multicast)
	"240.0.0.0/4",        // IPv4 保留 (IPv4 reserved)
	"255.255.255.255/32", // IPv4 受限广播 (IPv4 limited broadcast)
	"ff00::/8",           // IPv6 组播 (IPv6 multicast)
}

type ruleSetDef struct {
	Tag      string
	URL      string
	FileName string
}

type ruleSetBackup struct {
	path   string
	exists bool
	data   []byte
}

type dnsProbeCandidate struct {
	Type   string
	Server string
}

type autoDNSPlan struct {
	Direct         dnsProbeCandidate
	Remote         dnsProbeCandidate
	DirectSource   string
	BackupServer   string
	IntranetServer string
	legacyDNS      bool
}

var rulePresetDefs = map[string][]ruleSetDef{
	ruleSourceLoyalsoldier: {
		{Tag: "loyalsoldier-proxy", URL: loyalsoldierRuleDownloadURL + "/proxy-list.txt", FileName: "loyalsoldier-proxy.json"},
		{Tag: "loyalsoldier-direct", URL: loyalsoldierRuleDownloadURL + "/direct-list.txt", FileName: "loyalsoldier-direct.json"},
		{Tag: "loyalsoldier-china", URL: loyalsoldierRuleDownloadURL + "/china-list.txt", FileName: "loyalsoldier-china.json"},
		{Tag: "geoip-cn", URL: "https://raw.githubusercontent.com/Loyalsoldier/geoip/release/text/cn.txt", FileName: "geoip-cn.json"},
	},
}

var remoteDNSCandidates = []dnsProbeCandidate{
	{Type: "https", Server: "1.1.1.1"},
	{Type: "https", Server: "1.0.0.1"},
}

func RulePresets() []RulePreset {
	return []RulePreset{
		{ID: ruleSourceLoyalsoldier, Name: "Loyalsoldier", Description: "使用 v2ray-rules-dat " + loyalsoldierRuleVersion + " 规则"},
		{ID: ruleSourceBuiltin, Name: "内置简单规则", Description: "不拉取远程规则，仅使用内置直连规则"},
	}
}

func normalizeSettings(settings *Settings) {
	if settings.Mode != "rule" && settings.Mode != "global" {
		settings.Mode = "rule"
	}
	enforceProxyEntryExclusivity(settings)
	if settings.MixedPort < 1 || settings.MixedPort > 65535 {
		settings.MixedPort = 20808
	}
	if settings.ProxyMapStartPort < 1 || settings.ProxyMapStartPort > 65535 {
		settings.ProxyMapStartPort = defaultProxyMapPort
	}
	settings.ProxyMapGroupIDs = normalizeProxyMapGroupIDs(settings.ProxyMapGroupIDs, settings.ProxyMapGroupID)
	if len(settings.ProxyMapGroupIDs) > 0 {
		settings.ProxyMapGroupID = settings.ProxyMapGroupIDs[0]
	} else {
		settings.ProxyMapGroupID = ""
	}
	if settings.RuleSource == "" {
		settings.RuleSource = ruleSourceLoyalsoldier
	}
	if settings.RuleSource == ruleSourceV2rayN || settings.RuleSource == ruleSourceSagerNet || settings.RuleSource == ruleSourceMetaCube {
		settings.RuleSource = ruleSourceLoyalsoldier
	}
	if _, ok := rulePresetDefs[settings.RuleSource]; !ok && settings.RuleSource != ruleSourceBuiltin {
		settings.RuleSource = ruleSourceLoyalsoldier
	}
	if settings.RuleUpdateInterval == "" {
		settings.RuleUpdateInterval = "168h"
	}
	if settings.CoreLogLevel != "" && settings.CoreLogLevel != "debug" && settings.CoreLogLevel != "info" && settings.CoreLogLevel != "warn" && settings.CoreLogLevel != "error" {
		settings.CoreLogLevel = ""
	}
	if settings.Theme != "" && settings.Theme != "dark" {
		settings.Theme = "light"
	}
	settings.AppProxyTargets = normalizeAppProxyTargets(settings.AppProxyTargets)
	settings.ExternalProxyEndpoints = normalizeExternalProxyEndpoints(settings.ExternalProxyEndpoints)
	settings.DirectDomains = strings.Join(normalizeDirectDomains(settings.DirectDomains), "\n")
}

func enforceProxyEntryExclusivity(settings *Settings) {
	if settings == nil {
		return
	}
	if settings.Tun || settings.AppProxy {
		settings.SystemProxy = false
	}
}

func enforceProxyEntryTransition(current Settings, next *Settings) {
	if next == nil {
		return
	}
	switch {
	case next.SystemProxy && !current.SystemProxy:
		next.Tun = false
		next.AppProxy = false
	case next.Tun && !current.Tun:
		next.SystemProxy = false
	case next.AppProxy && !current.AppProxy:
		next.SystemProxy = false
	default:
		enforceProxyEntryExclusivity(next)
	}
}

func appProxyActive(settings Settings) bool {
	return settings.AppProxy && len(enabledAppProxyTargets(settings.AppProxyTargets)) > 0
}

func effectiveTun(settings Settings) bool {
	return settings.Tun || appProxyActive(settings)
}

func appProxyOnlyTun(settings Settings) bool {
	return appProxyActive(settings) && !settings.Tun
}

type SingBoxManager struct {
	mu                     sync.Mutex
	configFileMu           sync.RWMutex
	selectionTimer         *time.Timer
	pendingSelectedTag     string
	stateMu                sync.RWMutex
	rootDir                string
	corePath               string
	cachePath              string
	coreVerMu              sync.Mutex
	coreVer                string
	latestCoreVer          string
	latestCoreCheckedAt    time.Time
	latestCoreCheckErr     string
	latestCoreChecking     bool
	ruleVersionChecker     func(string) (string, error)
	config                 string
	cmd                    *exec.Cmd
	processJob             uintptr
	cancel                 chan struct{}
	done                   chan error
	tunActive              bool
	logger                 *Logger
	traffic                trafficCache
	socks5TestProxyPort    int
	lastMixedPort          int
	proxyMapStartPort      int
	proxyMapPortCount      int
	disabledProxyMapPorts  map[int]bool
	disabledProxyMapList   []int
	runtimeOutboundTags    map[string]struct{}
	repairedRemovedTags    []string
	clashSecretMu          sync.Mutex
	clashAPISecret         string
	missingFakeIPLogCount  int
	lastMissingFakeIPLogAt time.Time
	runningDirectDNS       string
	runningDNSBackup       string
	lastVerifiedConfigHash string
	cachedConfigMode       ConfigMode
	cachedConfigModes      map[string]ConfigMode
	cachedTunActive        bool
	hasCachedConfigMode    bool
	coreMissingUntil       time.Time
	coreVersionFailedUntil time.Time
	onUnexpectedExit       func(error)
	onNetworkInterfaceLost func()
	netLossNotifyMu        sync.Mutex
	lastNetLossNotifyAt    time.Time
}

func newRandomClashSecret() string {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())))
		return hex.EncodeToString(sum[:])
	}
	return hex.EncodeToString(raw[:])
}

func (m *SingBoxManager) clashSecret() string {
	if m == nil {
		return ""
	}
	m.clashSecretMu.Lock()
	defer m.clashSecretMu.Unlock()
	if m.clashAPISecret == "" {
		m.clashAPISecret = newRandomClashSecret()
	}
	return m.clashAPISecret
}

func (m *SingBoxManager) applyClashAuth(req *http.Request) {
	if req == nil || m == nil {
		return
	}
	if secret := m.clashSecret(); secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
}

type TrafficSnapshot struct {
	UploadRate    int64 `json:"uploadRate"`
	DownloadRate  int64 `json:"downloadRate"`
	UploadTotal   int64 `json:"uploadTotal"`
	DownloadTotal int64 `json:"downloadTotal"`
}

type trafficCache struct {
	snapshot TrafficSnapshot
	lastTime time.Time
}

func NewSingBoxManager(rootDir, corePath, config, cachePath string, logger *Logger) *SingBoxManager {
	if strings.TrimSpace(corePath) != "" {
		if abs, err := filepath.Abs(corePath); err == nil {
			corePath = abs
		}
	}
	return &SingBoxManager{
		rootDir:        rootDir,
		corePath:       corePath,
		cachePath:      cachePath,
		config:         config,
		logger:         logger,
		clashAPISecret: newRandomClashSecret(),
	}
}

func (m *SingBoxManager) SetSOCKS5TestProxyPort(port int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.socks5TestProxyPort = port
}

func (m *SingBoxManager) getSOCKS5TestProxyPort() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.socks5TestProxyPort
}

func (m *SingBoxManager) Running() bool {
	if m == nil {
		return false
	}
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.cmd != nil && m.cmd.Process != nil
}

func (m *SingBoxManager) RunningDirectDNS() string {
	if m == nil {
		return ""
	}
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.runningDirectDNS
}

func (m *SingBoxManager) runningDNSPlan() autoDNSPlan {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return pinnedDNSPlan(m.runningDirectDNS, m.runningDNSBackup)
}

func pinnedDNSPlan(server, backup string) autoDNSPlan {
	return autoDNSPlan{
		Direct:       dnsProbeCandidate{Type: directDNSTypeForRuntime(server), Server: server},
		Remote:       remoteDNSCandidates[0],
		DirectSource: "pinned",
		BackupServer: backup,
	}
}

func (m *SingBoxManager) CurrentPID() int {
	if m == nil {
		return 0
	}
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if m.cmd != nil && m.cmd.Process != nil {
		return m.cmd.Process.Pid
	}
	return 0
}

func (m *SingBoxManager) RuntimeHasOutbound(tag string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.runtimeOutboundTags[strings.TrimSpace(tag)]
	return ok
}

func (m *SingBoxManager) HealthCheck(settings Settings) error {
	normalizeSettings(&settings)
	m.mu.Lock()
	running := m.cmd != nil && m.cmd.Process != nil
	activePorts := m.activeProxyMapPortsLocked()
	proxyMapPortCount := m.proxyMapPortCount
	m.mu.Unlock()
	if !running {
		return errors.New("sing-box 内核未运行")
	}
	if !tcpPortOpen("127.0.0.1", settings.MixedPort, 800*time.Millisecond) {
		return fmt.Errorf("本地代理端口 %d 未监听", settings.MixedPort)
	}
	if err := m.pingClashAPI(); err != nil {
		return err
	}
	if settings.ProxyMap {
		if proxyMapPortCount <= 0 {
			return errors.New("代理映射运行端口未初始化")
		}
		if len(activePorts) > 0 {
			var checkPorts []int
			if len(activePorts) <= 8 {
				checkPorts = activePorts
			} else {
				checkPorts = []int{
					activePorts[0],
					activePorts[len(activePorts)/2],
					activePorts[len(activePorts)-1],
				}
			}
			if port := firstUnboundTCPPort("127.0.0.1", checkPorts); port != 0 {
				return fmt.Errorf("代理映射端口 %d 未监听", port)
			}
		}
	}
	return nil
}

func (m *SingBoxManager) pingClashAPI() error {
	req, err := http.NewRequest(http.MethodGet, "http://"+clashAPIAddress+"/configs", nil)
	if err != nil {
		return err
	}
	m.applyClashAuth(req)
	client := http.Client{Transport: clashAPIHTTPTransport, Timeout: 2500 * time.Millisecond}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("内核控制接口不可用：%w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("内核控制接口异常：HTTP %d", resp.StatusCode)
	}
	return nil
}

func (m *SingBoxManager) TrafficSnapshot() (TrafficSnapshot, error) {
	total, err := m.fetchTrafficTotal()
	if err != nil {
		return TrafficSnapshot{}, err
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	last := m.traffic.snapshot
	elapsed := now.Sub(m.traffic.lastTime).Seconds()
	snapshot := total
	if !m.traffic.lastTime.IsZero() && elapsed > 0 {
		uploadDelta := total.UploadTotal - last.UploadTotal
		downloadDelta := total.DownloadTotal - last.DownloadTotal
		if uploadDelta > 0 {
			snapshot.UploadRate = int64(float64(uploadDelta) / elapsed)
		}
		if downloadDelta > 0 {
			snapshot.DownloadRate = int64(float64(downloadDelta) / elapsed)
		}
	}
	m.traffic = trafficCache{snapshot: snapshot, lastTime: now}
	return snapshot, nil
}

func (m *SingBoxManager) selectOutbound(tag string, fast bool) error {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return errors.New("节点出站标识为空")
	}
	resetSharedLocalProxyTransport()
	payload, err := json.Marshal(map[string]string{"name": tag})
	if err != nil {
		return err
	}
	req, err := newClashAPIRequest(http.MethodPut, "http://"+clashAPIAddress+"/proxies/proxy", payload)
	if err != nil {
		return err
	}
	m.applyClashAuth(req)
	if !fast {
		return doClashAPIOnce(req, 1500*time.Millisecond)
	}
	return doClashAPIOnce(req, 700*time.Millisecond)
}

func (m *SingBoxManager) CurrentOutbound() (string, error) {
	return m.currentOutbound(true)
}

func (m *SingBoxManager) currentOutbound(fast bool) (string, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+clashAPIAddress+"/proxies/proxy", nil)
	if err != nil {
		return "", err
	}
	m.applyClashAuth(req)
	var data []byte
	if fast {
		data, err = doClashAPIBytesOnce(req, 700*time.Millisecond)
	} else {
		data, err = doClashAPIBytesOnce(req, 1500*time.Millisecond)
	}
	if err != nil {
		return "", err
	}
	var result struct {
		Now string `json:"now"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	return strings.TrimSpace(result.Now), nil
}

func (m *SingBoxManager) SelectOutboundVerified(tag string) error {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return errors.New("节点出站标识为空")
	}
	// 写请求成功和超时都不能代替回读。正常路径立即检查，不固定等待。
	err := confirmOutboundSelection(tag, func() error { return m.selectOutbound(tag, true) },
		m.CurrentOutbound, 100*time.Millisecond, 50*time.Millisecond)
	if err == nil {
		return nil
	}
	return m.SelectOutboundReliable(tag)
}

func (m *SingBoxManager) SelectOutboundReliable(tag string) error {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return errors.New("节点出站标识为空")
	}
	return confirmOutboundSelection(
		tag,
		func() error { return m.selectOutbound(tag, false) },
		func() (string, error) { return m.currentOutbound(false) },
		2500*time.Millisecond,
		150*time.Millisecond,
	)
}

func confirmOutboundSelection(
	tag string,
	selectOutbound func() error,
	currentOutbound func() (string, error),
	confirmTimeout time.Duration,
	pollInterval time.Duration,
) error {
	tag = strings.TrimSpace(tag)
	if tag == "" {
		return errors.New("节点出站标识为空")
	}
	if confirmTimeout <= 0 {
		confirmTimeout = time.Second
	}
	if pollInterval <= 0 {
		pollInterval = 50 * time.Millisecond
	}
	// 命令返回 EOF 或超时时也可能已被内核接收，因此仍需读取 selector 状态确认。
	lastErr := selectOutbound()
	deadline := time.Now().Add(confirmTimeout)
	for {
		current, err := currentOutbound()
		if err == nil {
			current = strings.TrimSpace(current)
			if current == tag {
				return nil
			}
			lastErr = fmt.Errorf("selector 当前节点仍为 %s", current)
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			break
		}
		remaining := time.Until(deadline)
		pause := pollInterval
		if remaining < pause {
			pause = remaining
		}
		if pause > 0 {
			time.Sleep(pause)
		}
	}
	if lastErr == nil {
		lastErr = errors.New("selector 未返回当前节点")
	}
	return lastErr
}

func (m *SingBoxManager) SetMode(mode string) error {
	wanted := clashMode(mode)
	payload, err := json.Marshal(map[string]string{"mode": wanted})
	if err != nil {
		return err
	}
	req, err := newClashAPIRequest(http.MethodPatch, "http://"+clashAPIAddress+"/configs", payload)
	if err != nil {
		return err
	}
	m.applyClashAuth(req)
	applyErr := doClashAPIFast(req)
	confirmErr := confirmModeSelection(wanted, m.currentMode, 1200*time.Millisecond, 80*time.Millisecond)
	if confirmErr == nil {
		m.stateMu.Lock()
		if m.hasCachedConfigMode {
			if cached, ok := m.cachedConfigModes[wanted]; ok {
				m.cachedConfigMode = cached
			} else {
				m.cachedConfigMode.Mode = wanted
			}
		}
		m.stateMu.Unlock()
		return nil
	}
	if applyErr != nil {
		return fmt.Errorf("模式切换请求失败：%v；回读确认失败：%w", applyErr, confirmErr)
	}
	return fmt.Errorf("模式切换未确认生效：%w", confirmErr)
}

func (m *SingBoxManager) currentMode() (string, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+clashAPIAddress+"/configs", nil)
	if err != nil {
		return "", err
	}
	m.applyClashAuth(req)
	data, err := doClashAPIBytesOnce(req, 500*time.Millisecond)
	if err != nil {
		return "", err
	}
	var result struct {
		Mode string `json:"mode"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", err
	}
	return strings.ToLower(strings.TrimSpace(result.Mode)), nil
}

func confirmModeSelection(wanted string, current func() (string, error), timeout, pollInterval time.Duration) error {
	wanted = strings.ToLower(strings.TrimSpace(wanted))
	if wanted == "" {
		return errors.New("目标模式为空")
	}
	if timeout <= 0 {
		timeout = time.Second
	}
	if pollInterval <= 0 {
		pollInterval = 50 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		actual, err := current()
		if err == nil {
			actual = strings.ToLower(strings.TrimSpace(actual))
			if actual == wanted {
				return nil
			}
			lastErr = fmt.Errorf("当前模式仍为 %s", firstNonEmpty(actual, "未知"))
		} else {
			lastErr = err
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(pollInterval)
	}
	return lastErr
}

func (m *SingBoxManager) CloseConnections() error {
	req, err := http.NewRequest(http.MethodDelete, "http://"+clashAPIAddress+"/connections", nil)
	if err != nil {
		return err
	}
	m.applyClashAuth(req)
	return doClashAPIFast(req)
}

func (m *SingBoxManager) CloseConnection(id string) error {
	return m.closeConnectionOnce(id, 0)
}

func (m *SingBoxManager) closeConnectionOnce(id string, timeout time.Duration) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("连接 ID 不能为空")
	}
	req, err := http.NewRequest(http.MethodDelete, "http://"+clashAPIAddress+"/connections/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	m.applyClashAuth(req)
	if timeout > 0 {
		return doClashAPIOnce(req, timeout)
	}
	return doClashAPIFast(req)
}

func (m *SingBoxManager) FetchConnections() (ConnectionsSnapshot, error) {
	req, err := http.NewRequest(http.MethodGet, "http://"+clashAPIAddress+"/connections", nil)
	if err != nil {
		return ConnectionsSnapshot{}, err
	}
	m.applyClashAuth(req)
	data, err := doClashAPIBytesFast(req)
	if err != nil {
		return ConnectionsSnapshot{}, err
	}
	var raw struct {
		UploadTotal   int64 `json:"uploadTotal"`
		DownloadTotal int64 `json:"downloadTotal"`
		Connections   []struct {
			ID       string   `json:"id"`
			Upload   int64    `json:"upload"`
			Download int64    `json:"download"`
			Start    string   `json:"start"`
			Chains   []string `json:"chains"`
			Rule     string   `json:"rule"`
			Payload  string   `json:"rulePayload"`
			Metadata struct {
				Network         string `json:"network"`
				Type            string `json:"type"`
				DestinationIP   string `json:"destinationIP"`
				DestinationPort string `json:"destinationPort"`
				Host            string `json:"host"`
				Process         string `json:"process"`
				ProcessPath     string `json:"processPath"`
			} `json:"metadata"`
		} `json:"connections"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return ConnectionsSnapshot{}, fmt.Errorf("解析活跃连接列表失败：%w", err)
	}
	items := make([]ConnectionItem, 0, len(raw.Connections))
	for _, c := range raw.Connections {
		proc := strings.TrimSpace(c.Metadata.Process)
		if proc == "" && strings.TrimSpace(c.Metadata.ProcessPath) != "" {
			proc = filepath.Base(c.Metadata.ProcessPath)
		}
		ruleText := strings.TrimSpace(c.Rule)
		if p := strings.TrimSpace(c.Payload); p != "" {
			if ruleText != "" {
				ruleText += "(" + p + ")"
			} else {
				ruleText = p
			}
		}
		host := strings.TrimSpace(c.Metadata.Host)
		if host == "" {
			host = strings.TrimSpace(c.Metadata.DestinationIP)
		}
		items = append(items, ConnectionItem{
			ID:            c.ID,
			Host:          host,
			DestinationIP: c.Metadata.DestinationIP,
			Port:          c.Metadata.DestinationPort,
			Network:       c.Metadata.Network,
			Type:          c.Metadata.Type,
			Rule:          ruleText,
			Chains:        c.Chains,
			Process:       proc,
			Upload:        c.Upload,
			Download:      c.Download,
			Start:         c.Start,
		})
	}
	return ConnectionsSnapshot{
		UploadTotal:   raw.UploadTotal,
		DownloadTotal: raw.DownloadTotal,
		Count:         len(items),
		Connections:   items,
	}, nil
}

func (m *SingBoxManager) StreamTraffic(ctx context.Context, onSample func(TrafficSnapshot)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+clashAPIAddress+"/traffic", nil)
	if err != nil {
		return err
	}
	m.applyClashAuth(req)
	streamTransport := &http.Transport{
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: 2 * time.Second,
	}
	defer streamTransport.CloseIdleConnections()
	client := http.Client{Transport: streamTransport, Timeout: 0}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("订阅实时流量失败：HTTP %d", resp.StatusCode)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 4096), 64*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame struct {
			Up   int64 `json:"up"`
			Down int64 `json:"down"`
		}
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			continue
		}
		snapshot := m.recordStreamTraffic(frame.Up, frame.Down)
		if onSample != nil {
			onSample(snapshot)
		}
	}
	return scanner.Err()
}

func (m *SingBoxManager) recordStreamTraffic(up, down int64) TrafficSnapshot {
	if up < 0 {
		up = 0
	}
	if down < 0 {
		down = 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	snapshot := m.traffic.snapshot
	snapshot.UploadRate = up
	snapshot.DownloadRate = down
	snapshot.UploadTotal += up
	snapshot.DownloadTotal += down
	m.traffic = trafficCache{snapshot: snapshot, lastTime: time.Now()}
	return snapshot
}

func (m *SingBoxManager) CachedRuntimeInfo() (ConfigMode, bool, bool) {
	if m == nil {
		return ConfigMode{}, false, false
	}
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if !m.hasCachedConfigMode {
		return ConfigMode{}, false, false
	}
	return m.cachedConfigMode, m.cachedTunActive, true
}

func (m *SingBoxManager) writeCacheSelectedTag(selectedTag string) {
	if m == nil || strings.TrimSpace(m.cachePath) == "" || strings.TrimSpace(selectedTag) == "" {
		return
	}
	markerPath := filepath.Join(filepath.Dir(m.cachePath), "cache-selected.tag")
	_ = os.MkdirAll(filepath.Dir(markerPath), 0755)
	if err := atomicWriteFile(markerPath, []byte(selectedTag), 0644); err != nil && m.logger != nil {
		m.logger.Error("保存节点缓存标记失败：%v", err)
	}
}

func (m *SingBoxManager) ensureCacheDBSelectedTag(selectedTag string) {
	if m == nil || strings.TrimSpace(m.cachePath) == "" || strings.TrimSpace(selectedTag) == "" {
		return
	}
	markerPath := filepath.Join(filepath.Dir(m.cachePath), "cache-selected.tag")
	prevBytes, err := os.ReadFile(markerPath)
	prevTag := strings.TrimSpace(string(prevBytes))
	if err != nil || prevTag != selectedTag {
		if _, statErr := os.Stat(m.cachePath); statErr == nil {
			if rmErr := os.Remove(m.cachePath); rmErr == nil && m.logger != nil {
				m.logger.Info("检测到目标节点变更或旧版缓存（%q -> %q），已清理旧 cache.db 防止选区覆盖", prevTag, selectedTag)
			}
		}
	}
	m.writeCacheSelectedTag(selectedTag)
}

func (m *SingBoxManager) queueSelectedDefault(selectedTag string) {
	selectedTag = strings.TrimSpace(selectedTag)
	if selectedTag == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.selectionTimer != nil {
		m.selectionTimer.Stop()
	}
	m.pendingSelectedTag = selectedTag
	cmd := m.cmd
	var pending *time.Timer
	pending = time.AfterFunc(250*time.Millisecond, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.selectionTimer != pending || cmd == nil || m.cmd != cmd {
			return
		}
		m.selectionTimer = nil
		m.pendingSelectedTag = ""
		m.syncSelectedDefaultLocked(selectedTag)
	})
	m.selectionTimer = pending
}

func (m *SingBoxManager) SyncSelectedDefault(selectedTag string) {
	if m == nil || strings.TrimSpace(m.config) == "" || strings.TrimSpace(selectedTag) == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.selectionTimer != nil {
		m.selectionTimer.Stop()
		m.selectionTimer = nil
	}
	m.pendingSelectedTag = ""
	m.syncSelectedDefaultLocked(selectedTag)
}

func (m *SingBoxManager) flushPendingSelectedDefaultLocked() {
	if m.selectionTimer != nil {
		m.selectionTimer.Stop()
		m.selectionTimer = nil
	}
	pendingTag := strings.TrimSpace(m.pendingSelectedTag)
	m.pendingSelectedTag = ""
	if pendingTag == "" {
		return
	}
	if strings.TrimSpace(m.config) != "" {
		if _, err := os.Stat(m.config); err == nil {
			m.syncSelectedDefaultLocked(pendingTag)
			return
		}
	}
	m.writeCacheSelectedTag(pendingTag)
}

func (m *SingBoxManager) syncSelectedDefaultLocked(selectedTag string) {
	if err := m.saveSelectorConfigLocked(selectedTag); err != nil {
		if m.logger != nil {
			m.logger.Error("同步节点默认配置失败：%v", err)
		}
		m.writeCacheSelectedTag(selectedTag)
		return
	}
	m.writeCacheSelectedTag(selectedTag)
}

func (m *SingBoxManager) saveSelectorConfigLocked(selectedTag string) error {
	m.configFileMu.Lock()
	defer m.configFileMu.Unlock()
	data, err := os.ReadFile(m.config)
	if err != nil {
		return err
	}
	var cfg map[string]interface{}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return err
	}
	outbounds, ok := cfg["outbounds"].([]interface{})
	if !ok {
		return errors.New("配置缺少出站集合")
	}
	updated := false
	for _, ob := range outbounds {
		obMap, ok := ob.(map[string]interface{})
		if !ok {
			continue
		}
		if obMap["type"] == "selector" && obMap["tag"] == "proxy" {
			if obMap["default"] == selectedTag {
				return nil
			}
			obMap["default"] = selectedTag
			updated = true
			break
		}
	}
	if !updated {
		return errors.New("配置缺少代理选择器")
	}
	newData, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicWriteFile(m.config, newData, 0600); err != nil {
		return err
	}
	m.lastVerifiedConfigHash = m.computeConfigVerificationHash(newData)
	return nil
}

func (m *SingBoxManager) FlushDNS() error {
	req, err := http.NewRequest(http.MethodPost, "http://"+clashAPIAddress+"/cache/dns/flush", nil)
	if err != nil {
		return err
	}
	m.applyClashAuth(req)
	return doClashAPIFast(req)
}

func newClashAPIRequest(method string, url string, payload []byte) (*http.Request, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(payload)), nil
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

func doClashAPIFast(req *http.Request) error {
	_, err := doClashAPIBytesWithRetry(req, 1200*time.Millisecond, 500*time.Millisecond, 60*time.Millisecond)
	return err
}

func doClashAPIBytesFast(req *http.Request) ([]byte, error) {
	return doClashAPIBytesWithRetry(req, 1200*time.Millisecond, 500*time.Millisecond, 60*time.Millisecond)
}

var clashAPIHTTPTransport = &http.Transport{
	MaxIdleConns:        16,
	MaxIdleConnsPerHost: 8,
	IdleConnTimeout:     30 * time.Second,
}

func doClashAPIOnce(req *http.Request, timeout time.Duration) error {
	_, err := doClashAPIBytesOnce(req, timeout)
	return err
}

func doClashAPIBytesOnce(req *http.Request, timeout time.Duration) ([]byte, error) {
	if timeout <= 0 {
		timeout = time.Second
	}
	tryReq := req.Clone(req.Context())
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		tryReq.Body = body
	}
	resp, err := (&http.Client{Transport: clashAPIHTTPTransport, Timeout: timeout}).Do(tryReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	limit := int64(8 << 20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		limit = 512
	}
	data, readErr := io.ReadAll(io.LimitReader(resp.Body, limit))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if readErr != nil {
			return nil, readErr
		}
		return data, nil
	}
	message := strings.TrimSpace(string(data))
	if message == "" {
		message = resp.Status
	}
	return nil, fmt.Errorf("Clash API 返回 %d：%s", resp.StatusCode, message)
}

func doClashAPIBytesWithRetry(req *http.Request, totalTimeout time.Duration, requestTimeout time.Duration, retryDelay time.Duration) ([]byte, error) {
	deadline := time.Now().Add(totalTimeout)
	for {
		ctx := req.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		tryReq := req.Clone(ctx)
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			tryReq.Body = body
		}
		client := http.Client{Transport: clashAPIHTTPTransport, Timeout: requestTimeout}
		resp, err := client.Do(tryReq)
		if err == nil {
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				data, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
				_ = resp.Body.Close()
				if readErr != nil {
					return nil, readErr
				}
				return data, nil
			}
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			_ = resp.Body.Close()
			message := strings.TrimSpace(string(data))
			if message == "" {
				message = resp.Status
			}
			err := fmt.Errorf("Clash API 返回 %d：%s", resp.StatusCode, message)
			if resp.StatusCode >= 500 && time.Now().Before(deadline) {
				time.Sleep(retryDelay)
				continue
			}
			return nil, err
		}
		if time.Now().After(deadline) || !isRetryableClashAPIError(err) {
			return nil, err
		}
		time.Sleep(retryDelay)
	}
}

func isRetryableClashAPIError(err error) bool {
	return isRetryableNetworkError(err)
}

func isRetryableNetworkError(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) && (netErr.Timeout() || netErr.Temporary()) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "connection refused") ||
		strings.Contains(message, "actively refused") ||
		strings.Contains(message, "connectex") ||
		strings.Contains(message, "timeout") ||
		strings.Contains(message, "deadline exceeded") ||
		strings.Contains(message, "connection reset") ||
		strings.Contains(message, "forcibly closed") ||
		strings.Contains(message, "use of closed network connection") ||
		strings.TrimSpace(message) == "eof"
}

func (m *SingBoxManager) DisabledProxyMapPorts() []int {
	if m == nil {
		return nil
	}
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if len(m.disabledProxyMapList) == 0 {
		return nil
	}
	return append([]int(nil), m.disabledProxyMapList...)
}

func (m *SingBoxManager) syncDisabledProxyMapListLocked() {
	var list []int
	if len(m.disabledProxyMapPorts) > 0 {
		list = make([]int, 0, len(m.disabledProxyMapPorts))
		for port, disabled := range m.disabledProxyMapPorts {
			if disabled && port > 0 {
				list = append(list, port)
			}
		}
		slices.Sort(list)
	}
	m.stateMu.Lock()
	m.disabledProxyMapList = list
	m.stateMu.Unlock()
}

func (m *SingBoxManager) activeProxyMapPortsLocked() []int {
	if m.proxyMapPortCount <= 0 || m.proxyMapStartPort <= 0 {
		return nil
	}
	all := sequentialPorts(m.proxyMapStartPort, m.proxyMapPortCount)
	if len(m.disabledProxyMapPorts) == 0 {
		return all
	}
	active := make([]int, 0, len(all))
	for _, port := range all {
		if !m.disabledProxyMapPorts[port] {
			active = append(active, port)
		}
	}
	return active
}

var transientSingBoxPIDs sync.Map

func registerTransientSingBoxPID(pid int) {
	if pid > 0 {
		transientSingBoxPIDs.Store(pid, struct{}{})
	}
}

func unregisterTransientSingBoxPID(pid int) {
	if pid > 0 {
		transientSingBoxPIDs.Delete(pid)
	}
}

func isTransientSingBoxPID(pid int) bool {
	if pid <= 0 {
		return false
	}
	_, ok := transientSingBoxPIDs.Load(pid)
	return ok
}

func runTransientSingBoxCommand(ctx context.Context, rootDir, executable string, env []string, combined bool, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	if rootDir != "" {
		cmd.Dir = rootDir
	}
	if len(env) > 0 {
		cmd.Env = env
	}
	hideCommandWindow(cmd)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	if combined {
		cmd.Stderr = &outBuf
	} else {
		cmd.Stderr = &errBuf
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
		registerTransientSingBoxPID(pid)
	}
	defer unregisterTransientSingBoxPID(pid)
	err := cmd.Wait()
	return outBuf.Bytes(), err
}

func (m *SingBoxManager) resetCoreVersionCache() {
	m.stateMu.Lock()
	m.coreVer = ""
	m.coreMissingUntil = time.Time{}
	m.coreVersionFailedUntil = time.Time{}
	m.stateMu.Unlock()
}

func (m *SingBoxManager) CoreVersion() string {
	m.stateMu.RLock()
	if m.coreVer != "" {
		ver := m.coreVer
		m.stateMu.RUnlock()
		return ver
	}
	now := time.Now()
	if !m.coreMissingUntil.IsZero() && now.Before(m.coreMissingUntil) {
		m.stateMu.RUnlock()
		return "未安装"
	}
	if !m.coreVersionFailedUntil.IsZero() && now.Before(m.coreVersionFailedUntil) {
		m.stateMu.RUnlock()
		return "未知"
	}
	corePath := m.corePath
	rootDir := m.rootDir
	m.stateMu.RUnlock()

	m.coreVerMu.Lock()
	defer m.coreVerMu.Unlock()

	m.stateMu.RLock()
	if m.coreVer != "" {
		ver := m.coreVer
		m.stateMu.RUnlock()
		return ver
	}
	now = time.Now()
	if !m.coreMissingUntil.IsZero() && now.Before(m.coreMissingUntil) {
		m.stateMu.RUnlock()
		return "未安装"
	}
	if !m.coreVersionFailedUntil.IsZero() && now.Before(m.coreVersionFailedUntil) {
		m.stateMu.RUnlock()
		return "未知"
	}
	corePath = m.corePath
	rootDir = m.rootDir
	m.stateMu.RUnlock()

	if _, err := os.Stat(corePath); err != nil {
		m.stateMu.Lock()
		m.coreMissingUntil = time.Now().Add(5 * time.Second)
		m.stateMu.Unlock()
		return "未安装"
	}

	ctx, cancel := context.WithTimeout(context.Background(), coreVersionTimeout)
	defer cancel()
	out, err := runTransientSingBoxCommand(ctx, rootDir, corePath, nil, false, "version")
	if err != nil {
		m.stateMu.Lock()
		m.coreMissingUntil = time.Time{}
		m.coreVersionFailedUntil = time.Now().Add(10 * time.Second)
		m.stateMu.Unlock()
		return "未知"
	}
	version := strings.TrimSpace(strings.Split(string(out), "\n")[0])
	m.stateMu.Lock()
	m.coreMissingUntil = time.Time{}
	m.coreVersionFailedUntil = time.Time{}
	if version != "" {
		m.coreVer = version
	}
	m.stateMu.Unlock()
	if version == "" {
		return "未知"
	}
	return version
}

func (m *SingBoxManager) CoreUpdateStatus() (latest string, available bool) {
	current := normalizeCoreVersionTag(m.CoreVersion())
	if current == "" {
		return "", false
	}

	m.mu.Lock()
	latest = m.latestCoreVer
	checkedAt := m.latestCoreCheckedAt
	shouldCheck := false
	if !m.latestCoreChecking {
		if checkedAt.IsZero() {
			shouldCheck = true
		} else if latest == "" {
			shouldCheck = time.Since(checkedAt) >= 15*time.Minute
		} else {
			shouldCheck = time.Since(checkedAt) >= time.Hour
		}
	}
	if shouldCheck {
		m.latestCoreChecking = true
	}
	m.mu.Unlock()

	if shouldCheck {
		go m.refreshCoreUpdateStatus()
	}
	latestTag := normalizeCoreVersionTag(latest)
	return latest, latestTag != "" && latestTag != current
}

func (m *SingBoxManager) refreshCoreUpdateStatus() {
	m.mu.Lock()
	proxyPort := m.socks5TestProxyPort
	m.mu.Unlock()

	_, latest, err := latestCoreAsset(proxyPort)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.latestCoreCheckedAt = time.Now()
	m.latestCoreChecking = false
	if err != nil {
		m.latestCoreCheckErr = err.Error()
		return
	}
	m.latestCoreVer = latest
	m.latestCoreCheckErr = ""
}

type stagedFilePair struct {
	targetPath string
	stagedPath string
}

type coreUpdateCandidate struct {
	version     string
	stagedPath  string
	stagedFiles []stagedFilePair
}

func (candidate *coreUpdateCandidate) Cleanup() {
	if candidate == nil {
		return
	}
	if candidate.stagedPath != "" {
		_ = os.Remove(candidate.stagedPath)
	}
	for _, pair := range candidate.stagedFiles {
		if pair.stagedPath != "" {
			_ = os.Remove(pair.stagedPath)
		}
	}
}

func validateCoreCandidate(executable, rootDir, configPath, expectedVersion string, checkConfig bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), coreCandidateTimeout)
	defer cancel()
	out, err := runTransientSingBoxCommand(ctx, rootDir, executable, nil, false, "version")
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("新内核版本检查超时（%d 秒）", int(coreCandidateTimeout/time.Second))
		}
		return fmt.Errorf("新内核无法运行：%w", err)
	}
	actualVersion := normalizeCoreVersionTag(string(out))
	if actualVersion == "" || actualVersion != normalizeCoreVersionTag(expectedVersion) {
		return fmt.Errorf("新内核版本不匹配：期望 %s，实际 %s", expectedVersion, strings.TrimSpace(string(out)))
	}
	if checkConfig {
		if err := checkCoreConfigExecutable(executable, rootDir, configPath); err != nil {
			return fmt.Errorf("新内核与当前配置不兼容：%w", err)
		}
	}
	return nil
}

func (m *SingBoxManager) PrepareCoreUpdate() (string, *coreUpdateCandidate, error) {
	m.mu.Lock()
	proxyPort := m.socks5TestProxyPort
	m.mu.Unlock()

	asset, version, err := latestCoreAsset(proxyPort)
	if err != nil {
		return "", nil, err
	}
	if current := normalizeCoreVersionTag(m.CoreVersion()); current != "" && current == normalizeCoreVersionTag(version) {
		if m.logger != nil {
			m.logger.Info("sing-box 内核已是最新版本：%s", version)
		}
		return version, nil, nil
	}
	tmpDir, err := os.MkdirTemp("", "go-singbox-core-*")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(tmpDir)

	zipPath := filepath.Join(tmpDir, "sing-box.zip")
	if err := downloadCoreAsset(asset, version, zipPath, proxyPort, m.logger); err != nil {
		return "", nil, fmt.Errorf("下载 sing-box %s 失败：%w", version, err)
	}
	extracted, err := extractCore(zipPath, tmpDir)
	if err != nil {
		return "", nil, err
	}
	binDir := filepath.Dir(m.corePath)
	if err := os.MkdirAll(binDir, 0755); err != nil {
		return "", nil, err
	}
	stagedPath := m.corePath + ".new"
	_ = os.Remove(stagedPath)
	if err := copyFile(extracted.coreExe, stagedPath); err != nil {
		return "", nil, fmt.Errorf("准备新内核失败：%w", err)
	}
	stagedPairs := []stagedFilePair{
		{
			targetPath: m.corePath,
			stagedPath: stagedPath,
		},
	}
	for _, comp := range extracted.companionFiles {
		compTarget := filepath.Join(binDir, filepath.Base(comp))
		compStaged := compTarget + ".new"
		_ = os.Remove(compStaged)
		if err := copyFile(comp, compStaged); err != nil {
			_ = os.Remove(stagedPath)
			for _, p := range stagedPairs {
				_ = os.Remove(p.stagedPath)
			}
			return "", nil, fmt.Errorf("准备新内核配套组件失败：%w", err)
		}
		stagedPairs = append(stagedPairs, stagedFilePair{
			targetPath: compTarget,
			stagedPath: compStaged,
		})
	}
	candidate := &coreUpdateCandidate{
		version:     version,
		stagedPath:  stagedPath,
		stagedFiles: stagedPairs,
	}
	if err := validateCoreCandidate(stagedPath, m.rootDir, m.config, version, m.Running()); err != nil {
		candidate.Cleanup()
		return "", nil, err
	}
	if m.logger != nil {
		m.logger.Info("sing-box %s 已下载并校验，当前代理保持运行", version)
	}
	return version, candidate, nil
}

func (m *SingBoxManager) ApplyCoreUpdate(candidate *coreUpdateCandidate, state PersistState) error {
	if candidate == nil || (candidate.stagedPath == "" && len(candidate.stagedFiles) == 0) {
		return errors.New("待安装的 sing-box 内核无效")
	}
	normalizeSettings(&state.Settings)
	m.mu.Lock()
	defer m.mu.Unlock()

	wasRunning := m.cmd != nil && m.cmd.Process != nil
	cleanupTun := wasRunning && effectiveTun(state.Settings)
	previousDNS := m.runningDNSPlan()
	if wasRunning {
		if m.logger != nil {
			m.logger.Info("新内核已准备完成，正在快速切换 sing-box")
		}
		if err := m.stopLocked(false, cleanupTun, true); err != nil {
			return fmt.Errorf("替换内核前停止 sing-box 失败：%w", err)
		}
	}

	pairs := candidate.stagedFiles
	if len(pairs) == 0 && candidate.stagedPath != "" {
		pairs = []stagedFilePair{{targetPath: m.corePath, stagedPath: candidate.stagedPath}}
	}
	swapped, err := swapCoreFiles(pairs)
	if err != nil {
		if wasRunning {
			if startErr := m.startLocked(state, previousDNS); startErr != nil {
				_ = m.stopLocked(true, true, true)
				return errors.Join(fmt.Errorf("替换 sing-box 组件失败：%w", err), fmt.Errorf("恢复旧内核代理失败：%w", startErr))
			}
		}
		return fmt.Errorf("替换 sing-box 组件失败：%w", err)
	}
	candidate.stagedPath = ""
	candidate.stagedFiles = nil
	m.resetCoreVersionCache()

	if wasRunning {
		if err := m.startLocked(state, previousDNS); err != nil {
			_ = m.stopLocked(false, cleanupTun, true)
			rollbackErr := rollbackCoreFiles(swapped)
			m.resetCoreVersionCache()
			if rollbackErr != nil {
				_ = m.stopLocked(true, true, true)
				return errors.Join(fmt.Errorf("新内核启动失败：%w", err), fmt.Errorf("恢复旧内核文件失败：%w", rollbackErr))
			}
			if restoreErr := m.startLocked(state, previousDNS); restoreErr != nil {
				_ = m.stopLocked(true, true, true)
				return errors.Join(fmt.Errorf("新内核启动失败：%w", err), fmt.Errorf("旧内核恢复启动失败：%w", restoreErr))
			}
			return fmt.Errorf("新内核启动失败，已恢复旧内核和代理：%w", err)
		}
	}
	cleanupCoreBackups(swapped)
	m.resetCoreVersionCache()
	m.latestCoreVer = candidate.version
	m.latestCoreCheckedAt = time.Now()
	m.latestCoreCheckErr = ""
	if m.logger != nil {
		m.logger.Info("sing-box 内核已更新到 %s", candidate.version)
	}
	return nil
}

var resolveDirectDNSPlanFunc = resolveDirectDNSPlan

func (m *SingBoxManager) startupDNSPlan(state PersistState) (autoDNSPlan, error) {
	_, wasTun, _ := m.CachedRuntimeInfo()
	if effectiveTun(state.Settings) && !wasTun {
		// 首次接管前不能直接沿用测速或系统代理留下的旧网络缓存。
		invalidateDirectDNSCache()
	}
	plan := resolveDirectDNSPlanFunc(m.logger)
	if plan.Direct.Server == "" {
		// 更新交接或网卡刚恢复时可能短暂无响应，仅追加一轮有界探测。
		plan = resolveDirectDNSPlanFunc(m.logger)
	}
	if plan.Direct.Server != "" {
		return plan, nil
	}
	if previous := m.runningDNSPlan(); previous.Direct.Server != "" {
		previous.IntranetServer = detectPrivateIntranetDNS()
		if m.logger != nil {
			m.logger.Warn("直连 DNS 复测暂时超时，沿用上次可用解析配置（%s），不阻断代理启动", previous.Direct.Server)
		}
		return previous, nil
	}
	// 启动瞬时网络波动时绝不阻断 TUN 或全局/IP 节点启动，直接使用高可用国内公共主备 DNS + 物理私网内网通道。
	fallbackPlan := defaultAutoDNSPlan()
	fallbackPlan.IntranetServer = detectPrivateIntranetDNS()
	if m.logger != nil {
		m.logger.Warn("直连 DNS 探测暂时超时，启用默认国内公共 DNS（主 %s，备 %s）直接启动代理", fallbackPlan.Direct.Server, fallbackPlan.BackupServer)
	}
	return fallbackPlan, nil
}

func (m *SingBoxManager) Start(state PersistState) error {
	return m.startWithDNS(state, autoDNSPlan{})
}

func (m *SingBoxManager) startWithDNS(state PersistState, plan autoDNSPlan) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.startWithTunRetryLocked(state, plan)
}

var errTunNotReady = errors.New("TUN 网卡或路由未就绪")

func (m *SingBoxManager) startWithTunRetryLocked(state PersistState, directDNS autoDNSPlan) error {
	err := m.startLocked(state, directDNS)
	if !errors.Is(err, errTunNotReady) || !effectiveTun(state.Settings) || runtime.GOOS != "windows" {
		return err
	}
	if m.logger != nil {
		m.logger.Info("TUN 首次启动未就绪，清理后重试一次：%v", err)
	}
	time.Sleep(600 * time.Millisecond)
	return m.startLocked(state, directDNS)
}

var (
	errMapStartup     = errors.New("代理映射无法启动")
	errBatchOutbounds = errors.New("异常出站超过自动隔离范围")
)

func (m *SingBoxManager) startLocked(state PersistState, directDNS autoDNSPlan) error {
	normalizeSettings(&state.Settings)
	if m.cmd != nil && m.cmd.Process != nil {
		return errors.New("sing-box 已在运行")
	}
	err := m.startRuntimeLocked(state, directDNS)
	if err == nil || !state.Settings.ProxyMap || (!state.Settings.SystemProxy && !effectiveTun(state.Settings)) {
		return err
	}
	if !errors.Is(err, errMapStartup) && !errors.Is(err, errBatchOutbounds) {
		return err
	}
	// 批量配置损坏或监听失败时只重试一次，不改持久化的节点和映射设置。
	count := len(proxyMapNodesForSettings(state.Nodes, state.Settings))
	state.Settings.ProxyMap = false
	if errors.Is(err, errBatchOutbounds) {
		selected, _ := findSelectedNode(state.Nodes, state.SelectedID)
		state.Nodes = []Node{selected}
	}
	if retryErr := m.startRuntimeLocked(state, directDNS); retryErr != nil {
		return errors.Join(err, retryErr)
	}
	m.proxyMapStartPort, m.proxyMapPortCount = state.Settings.ProxyMapStartPort, count
	m.disabledProxyMapPorts = make(map[int]bool, count)
	for i := 0; i < count; i++ {
		m.disabledProxyMapPorts[proxyMapPort(state.Settings, i)] = true
	}
	m.syncDisabledProxyMapListLocked()
	m.logger.Error("已临时停用全部 %d 个映射端口，主代理已启动：%v", count, err)
	return nil
}

func (m *SingBoxManager) startRuntimeLocked(state PersistState, dnsPlan autoDNSPlan) error {
	m.repairedRemovedTags = nil
	m.disabledProxyMapPorts = nil
	m.syncDisabledProxyMapListLocked()
	node, ok := findSelectedNode(state.Nodes, state.SelectedID)
	if !ok {
		if len(state.Nodes) == 0 {
			return errors.New("请先导入并选择一个代理节点")
		}
		return errors.New("请先选择节点")
	}
	if _, err := os.Stat(m.corePath); err != nil {
		return fmt.Errorf("未找到 sing-box 内核：%s", m.corePath)
	}
	proxyMapNodes := proxyMapNodesForSettings(state.Nodes, state.Settings)
	if err := validateProxyMapSettings(state.Settings, len(proxyMapNodes)); err != nil {
		return err
	}
	if state.Settings.ProxyMap {
		for index := range proxyMapNodes {
			port := proxyMapPort(state.Settings, index)
			if !isTCPPortFree("127.0.0.1", port) {
				if m.disabledProxyMapPorts == nil {
					m.disabledProxyMapPorts = make(map[int]bool)
				}
				m.disabledProxyMapPorts[port] = true
			}
		}
		if count := len(m.disabledProxyMapPorts); count > 0 {
			m.syncDisabledProxyMapListLocked()
			state.Settings.disabledMapPorts = m.disabledProxyMapPorts
			m.logger.Error("已隔离 %d 个被占用的映射端口，其余映射保持原端口", count)
			if count == len(proxyMapNodes) && !state.Settings.SystemProxy && !effectiveTun(state.Settings) {
				return errors.New("全部映射端口已被占用，请调整映射起始端口")
			}
		}
	}
	if dnsPlan.Direct.Server == "" {
		var err error
		dnsPlan, err = m.startupDNSPlan(state)
		if err != nil {
			return err
		}
	}
	if dnsPlan.DirectSource == "pinned" {
		dnsPlan.IntranetServer = detectPrivateIntranetDNS()
	}
	if err := m.ensureRuleSets(state.Settings); err != nil {
		return err
	}
	m.ensureCompiledRuleSets(state.Settings)
	config, err := buildSingBoxConfig(state, node, m.cachePath, true, dnsPlan)
	if err != nil {
		return err
	}
	if exp, ok := config["experimental"].(map[string]interface{}); ok {
		if clashAPI, ok := exp["clash_api"].(map[string]interface{}); ok {
			if secret := m.clashSecret(); secret != "" {
				clashAPI["secret"] = secret
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(m.config), 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.cachePath), 0700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}
	m.configFileMu.Lock()
	writeErr := atomicWriteFile(m.config, data, 0600)
	m.configFileMu.Unlock()
	if writeErr != nil {
		return writeErr
	}
	externalProxyCount := 0
	for _, endpoint := range state.Settings.ExternalProxyEndpoints {
		if endpoint.Enabled {
			externalProxyCount++
		}
	}
	if externalProxyCount > 0 {
		m.logger.Info("运行配置已写入：外部代理入口直连 %d 个", externalProxyCount)
	}
	m.lastMixedPort = state.Settings.MixedPort
	m.proxyMapStartPort = 0
	m.proxyMapPortCount = 0
	if state.Settings.ProxyMap && len(proxyMapNodes) > 0 {
		m.proxyMapStartPort = state.Settings.ProxyMapStartPort
		m.proxyMapPortCount = len(proxyMapNodes)
	}
	configHash := m.computeConfigVerificationHash(data)
	if configHash == "" || configHash != m.lastVerifiedConfigHash {
		checkErr := m.checkConfig()
		if checkErr != nil && unsupportedDNSFallback(checkErr) {
			// 仅回退旧内核不支持的解析参数，保留出口和内网隔离规则。
			dnsPlan.legacyDNS = true
			config["route"].(map[string]interface{})["default_domain_resolver"] = dnsPlan.dialResolverForSelected(node)
			config["dns"] = buildDNSConfigForSelected(state.Settings, "proxy", dnsPlan, true, state.Nodes, node)
			data, err = json.MarshalIndent(config, "", "  ")
			if err != nil {
				return err
			}
			m.configFileMu.Lock()
			writeErr := atomicWriteFile(m.config, data, 0600)
			m.configFileMu.Unlock()
			if writeErr != nil {
				return writeErr
			}
			configHash = m.computeConfigVerificationHash(data)
			checkErr = m.checkConfig()
			if m.logger != nil {
				m.logger.Warn("当前内核使用兼容 DNS 配置，不支持解析超时回退或客户端子网过滤，请更新内核")
			}
		}
		if err := checkErr; err != nil {
			if repaired, repairErr := m.tryAutoRepairOutboundConfig(err, node); repairErr == nil && repaired {
				if m.logger != nil {
					m.logger.Info("内核配置包含异常节点，已自动隔离修复并成功通过校验")
				}
				if updatedData, readErr := os.ReadFile(m.config); readErr == nil {
					configHash = m.computeConfigVerificationHash(updatedData)
					var updatedCfg map[string]interface{}
					if json.Unmarshal(updatedData, &updatedCfg) == nil {
						config = updatedCfg
					}
				}
			} else if repairErr != nil && repaired && (outboundErrRegex.MatchString(repairErr.Error()) || endpointErrRegex.MatchString(repairErr.Error())) {
				return errors.Join(errBatchOutbounds, repairErr)
			} else {
				return err
			}
		}
		m.lastVerifiedConfigHash = configHash
	}
	if !isTCPPortFree("127.0.0.1", state.Settings.MixedPort) {
		if owner := m.portConflictOwnerSummary(state.Settings.MixedPort); owner != "" {
			return fmt.Errorf("本地代理端口 %d 已被占用（%s），请关闭占用程序或在运行设置中修改端口", state.Settings.MixedPort, owner)
		}
		return fmt.Errorf("本地代理端口 %d 已被占用，请在运行设置中修改端口或关闭占用该端口的程序", state.Settings.MixedPort)
	}
	if !isTCPPortFree("127.0.0.1", clashAPIPort) {
		if owner := m.portConflictOwnerSummary(clashAPIPort); owner != "" {
			return fmt.Errorf("内核控制端口 %d 已被占用（%s），请先关闭对应程序后重试", clashAPIPort, owner)
		}
		return fmt.Errorf("内核控制端口 %d 已被占用，请停止残留 sing-box 后重试", clashAPIPort)
	}
	if effectiveTun(state.Settings) && runtime.GOOS == "windows" {
		ensureCleanTunBeforeStart(m.logger)
		// 仅在新 TUN 拉起前清理上一轮遗留的 FakeIP 连接，绝不在新 TUN 接管后再扫表误杀新连接。
		closeStaleFakeIPTCPConnections(m.logger)
	}
	m.ensureCacheDBSelectedTag(nodeOutboundTag(node))

	cmd := exec.Command(m.corePath, "run", "-c", m.config)
	cmd.Dir = m.rootDir
	configureSingBoxCmd(cmd)
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return err
	}
	processJob, err := createKillOnCloseJob(cmd.Process)
	if err != nil {
		processJob = 0
		m.logger.Error("无法建立 sing-box Job Object 保护，将由独立 watchdog 兜底：%v", err)
	}
	cancel := make(chan struct{})
	done := make(chan error, 1)
	m.stateMu.Lock()
	m.cmd = cmd
	m.stateMu.Unlock()
	m.processJob = processJob
	m.cancel = cancel
	m.done = done
	m.traffic = trafficCache{}
	safeGo(m.logger, "读取内核标准输出", func() {
		m.pipeLog(cancel, stdout)
	})
	safeGo(m.logger, "读取内核错误输出", func() {
		m.pipeLog(cancel, stderr)
	})
	safeGo(m.logger, "监听内核退出", func() {
		m.watchExit(cmd, done)
	})

	cleanupTun := effectiveTun(state.Settings)
	if err := waitPortOrProcessExit("127.0.0.1", state.Settings.MixedPort, startupPortTimeout, done); err != nil {
		mappingPorts := m.activeProxyMapPortsLocked()
		reason := m.stopLocked(false, cleanupTun, true)
		// 内核已退出后原计划监听的映射仍被占用，说明端口在预检之后发生冲突。
		for _, port := range mappingPorts {
			if !isTCPPortFree("127.0.0.1", port) {
				return fmt.Errorf("%w：映射端口 %d 在启动期间被占用：%w", errMapStartup, port, errors.Join(err, reason))
			}
		}
		if reason != nil {
			return fmt.Errorf("sing-box 启动后已退出：%w", reason)
		}
		return fmt.Errorf("sing-box 未能监听本地代理端口 %d，请检查端口是否被占用、节点配置是否可用或内核初始化是否超时：%w", state.Settings.MixedPort, err)
	}
	if err := waitPortOrProcessExit("127.0.0.1", clashAPIPort, startupPortTimeout, done); err != nil {
		reason := m.stopLocked(false, cleanupTun, true)
		if reason != nil {
			return fmt.Errorf("sing-box 启动后已退出：%w", reason)
		}
		return fmt.Errorf("sing-box 未能监听内核控制端口 %d：%w", clashAPIPort, err)
	}
	if effectiveTun(state.Settings) && runtime.GOOS == "windows" {
		if err := waitTunReadyOrProcessExit(20*time.Second, done); err != nil {
			reason := m.stopLocked(false, true, true)
			if reason != nil {
				return errors.Join(fmt.Errorf("TUN 未能真实接管系统网络：%w", err), fmt.Errorf("停止残留进程：%w", reason))
			}
			return fmt.Errorf("TUN 未能真实接管系统网络：%w", err)
		}
		flushWindowsDNSCache(m.logger)
		m.logger.Info("TUN 已接管系统网络：%s", tunInterfaceName)
	}
	if state.Settings.ProxyMap && len(proxyMapNodes) > 0 {
		ports := m.activeProxyMapPortsLocked()
		if len(ports) == 0 {
			// 映射故障只影响映射服务本身：若系统代理或 TUN/应用接管主代理已启用，绝不因映射节点损坏拖垮主代理。
			if !state.Settings.SystemProxy && !effectiveTun(state.Settings) {
				_ = m.stopLocked(false, cleanupTun, true)
				return errors.New("代理映射所选节点配置均无效，未开启任何映射端口")
			}
			if m.logger != nil {
				m.logger.Error("代理映射所选分组节点配置均无效，已停用全部映射端口（主代理继续正常运行）")
			}
		} else {
			port, err := waitPortsOrProcessExit("127.0.0.1", ports, startupPortTimeout, done)
			if err != nil {
				_ = m.stopLocked(false, cleanupTun, true)
				return fmt.Errorf("%w：端口 %d 未能监听：%w", errMapStartup, port, err)
			}
		}
	}
	if selectedTag := nodeOutboundTag(node); selectedTag != "" {
		// 启动前配置已设置 default 且对齐过 cache.db；若当前回读已匹配则不再重复发送 PUT 以免打断首波连接。
		if current, err := m.CurrentOutbound(); err != nil || current != selectedTag {
			if err := m.SelectOutboundReliable(selectedTag); err != nil {
				_ = m.stopLocked(false, cleanupTun, true)
				return fmt.Errorf("启动同步所选节点失败：%w", err)
			}
		}
	}
	if err := m.ValidateRuntimeSettings(state.Settings); err != nil {
		_ = m.stopLocked(false, cleanupTun, true)
		return fmt.Errorf("运行配置校验失败：%w", err)
	}
	if externalProxyCount > 0 {
		m.logger.Info("运行配置已回读验证：外部代理入口直连规则已生效")
	}
	if state.Settings.SystemProxy && runtime.GOOS == "windows" {
		if err := EnableSystemProxy(state.Settings.MixedPort); err != nil {
			_ = m.stopLocked(false, cleanupTun, true)
			return err
		}
		m.logger.Info("系统代理已开启：127.0.0.1:%d", state.Settings.MixedPort)
	}
	m.tunActive = effectiveTun(state.Settings)
	runtimeTags := runtimeOutboundTagSet(state.Nodes)
	for _, removedTag := range m.repairedRemovedTags {
		delete(runtimeTags, removedTag)
	}
	m.runtimeOutboundTags = runtimeTags
	modeRule := configModeFromConfigDetails(config, "rule", state.Settings.ExternalProxyEndpoints, appProxyActive(state.Settings))
	modeGlobal := configModeFromConfigDetails(config, "global", state.Settings.ExternalProxyEndpoints, appProxyActive(state.Settings))
	m.stateMu.Lock()
	m.runningDirectDNS = dnsPlan.Direct.Server
	m.runningDNSBackup = dnsPlan.requestBackup(state.Settings)
	m.cachedConfigModes = map[string]ConfigMode{"rule": modeRule, "global": modeGlobal}
	if clashMode(state.Settings.Mode) == "global" {
		m.cachedConfigMode = modeGlobal
	} else {
		m.cachedConfigMode = modeRule
	}
	m.cachedTunActive = hasTunInbound(config)
	m.hasCachedConfigMode = true
	backup := m.runningDNSBackup
	m.stateMu.Unlock()
	if backup != "" {
		m.logger.Info("TUN 规则模式直连 DNS：主 %s，备 %s", dnsPlan.Direct.Server, backup)
	}
	resetSharedLocalProxyTransport()
	m.logger.Info("sing-box 已启动，本地混合代理端口：%d", state.Settings.MixedPort)
	return nil
}

func (m *SingBoxManager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(true, m.tunActive, m.tunActive)
}

func (m *SingBoxManager) StopWithoutSystemProxyCleanup() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stopLocked(false, m.tunActive, m.tunActive)
}

func (m *SingBoxManager) Restart(state PersistState, cleanupTun bool) error {
	return m.restartWithDNS(state, cleanupTun, autoDNSPlan{})
}

func (m *SingBoxManager) restartWithDNS(state PersistState, cleanupTun bool, directDNS autoDNSPlan) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	previousDNS := m.runningDNSPlan()
	normalizeSettings(&state.Settings)
	pinned := directDNS.Direct.Server != ""
	if !pinned && previousDNS.Direct.Server != "" {
		var err error
		directDNS, err = m.startupDNSPlan(state)
		if err != nil {
			return err
		}
	}
	if effectiveTun(state.Settings) {
		cleanupTun = true
	}
	prevProxyMapCount := m.proxyMapPortCount
	nextProxyMapCount := 0
	if state.Settings.ProxyMap {
		nextProxyMapCount = len(proxyMapNodesForSettings(state.Nodes, state.Settings))
	}
	waitProcessGone := cleanupTun || prevProxyMapCount > 0 || nextProxyMapCount > 0
	if err := m.stopLocked(false, cleanupTun, waitProcessGone); err != nil {
		return err
	}
	// 只等待必需入口释放；映射端口在生成新配置时逐个检查并隔离。
	ports := []int{state.Settings.MixedPort, clashAPIPort}
	if err := waitProxyPortsFree(ports, 3*time.Second); err != nil {
		return err
	}
	err := m.startWithTunRetryLocked(state, directDNS)
	if err == nil || !pinned || previousDNS.Direct.Server == "" || previousDNS.Direct.Server == directDNS.Direct.Server || errors.Is(err, errTunNotReady) {
		return err
	}
	if restoreErr := m.startLocked(state, previousDNS); restoreErr != nil {
		return errors.Join(err, fmt.Errorf("恢复原 DNS 配置失败：%w", restoreErr))
	}
	return fmt.Errorf("已恢复原 DNS 配置，等待出网复核：%w", err)
}

func (m *SingBoxManager) CleanupStale() error {
	if runtime.GOOS != "windows" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cmd != nil && m.cmd.Process != nil {
		return nil
	}
	selfPID := os.Getpid()
	pids, err := staleSingBoxPIDsForCleanup(m.corePath, selfPID)
	if err != nil {
		return fmt.Errorf("查找残留 sing-box 失败：%w", err)
	}
	stopped := make([]string, 0, len(pids))
	for _, pid := range pids {
		process, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		if err := process.Kill(); err == nil {
			stopped = append(stopped, strconv.Itoa(pid))
			continue
		}
		if _, err := runCommandOutput("taskkill", "/PID", strconv.Itoa(pid), "/T", "/F"); err == nil {
			stopped = append(stopped, strconv.Itoa(pid))
		}
	}
	if len(stopped) > 0 {
		if m.logger != nil {
			m.logger.Info("已清理残留 sing-box 进程：%s", strings.Join(stopped, ","))
		}
		waitStaleSingBoxGone(m.corePath, selfPID, 3*time.Second)
	}
	// 复查与异目录冲突提示共用同一份进程快照，保留父进程归属判断。
	processes, err := listProcesses()
	if err != nil {
		return fmt.Errorf("复查残留 sing-box 失败：%w", err)
	}
	m.warnForeignSanTianCoresIfConflicting(processes)
	remaining := staleSingBoxPIDsFromProcesses(m.corePath, processes, selfPID, isTransientSingBoxPID)
	if len(remaining) > 0 {
		ids := make([]string, 0, len(remaining))
		for _, pid := range remaining {
			ids = append(ids, strconv.Itoa(pid))
		}
		return fmt.Errorf("仍有 sing-box 进程未退出：%s", strings.Join(ids, ","))
	}
	return nil
}

// 其他安装目录的进程不归当前实例管理，仅在核实到实际占用本实例端口的 PID 属于异目录内核时才精准提示，绝不误报或静默强杀。
func (m *SingBoxManager) warnForeignSanTianCoresIfConflicting(processes []processInfo) {
	if m.logger == nil {
		return
	}
	mixedPort := m.lastMixedPort
	if mixedPort <= 0 {
		mixedPort = 20808
	}
	foreignByPID := make(map[int]processInfo)
	for _, item := range orphanedForeignSanTianCores(m.corePath, processes, sanTianAppExeExists) {
		foreignByPID[item.PID] = item
	}
	if len(foreignByPID) == 0 {
		return
	}
	portMap, err := findTCPPortsProcesses("127.0.0.1", []int{clashAPIPort, mixedPort})
	if err != nil {
		return
	}
	warned := make(map[int]bool)
	for _, port := range []int{clashAPIPort, mixedPort} {
		for _, holder := range portMap[port] {
			if foreign, ok := foreignByPID[holder.PID]; ok && !warned[foreign.PID] {
				warned[foreign.PID] = true
				m.logger.Info("检测到端口 %d 被其他目录的 SanTian 内核占用（PID %d，路径 %s），未静默结束该进程；如启动冲突请先关闭对应实例", port, foreign.PID, foreign.Path)
			}
		}
	}
}

func (m *SingBoxManager) portConflictOwnerSummary(port int) string {
	holders, err := findTCPPortProcesses("127.0.0.1", port)
	if err != nil || len(holders) == 0 {
		return ""
	}
	foreignByPID := make(map[int]processInfo)
	if processes, pErr := listProcesses(); pErr == nil {
		for _, item := range orphanedForeignSanTianCores(m.corePath, processes, sanTianAppExeExists) {
			foreignByPID[item.PID] = item
		}
	}
	parts := make([]string, 0, len(holders))
	seen := make(map[int]bool)
	for _, h := range holders {
		if h.PID <= 0 || seen[h.PID] {
			continue
		}
		seen[h.PID] = true
		if foreign, ok := foreignByPID[h.PID]; ok {
			parts = append(parts, fmt.Sprintf("其他目录 SanTian 内核 PID=%d [%s]", foreign.PID, filepath.Dir(filepath.Dir(foreign.Path))))
		} else {
			parts = append(parts, fmt.Sprintf("进程 %s PID=%d", firstNonEmpty(h.Name, "未知程序"), h.PID))
		}
	}
	return strings.Join(parts, "；")
}

func sanTianAppExeExists(dir string) bool {
	return fileExists(filepath.Join(dir, "SanTian-Singbox.exe"))
}

// orphanedForeignSanTianCores 找出可能由其他 SanTian 副本遗留的内核：
//   - 进程名是 sing-box.exe，路径可读，且与当前内核路径不同；
//   - 位于某个目录的 bin 子目录下，且该目录里有 SanTian-Singbox.exe（即另一份 SanTian）；
//   - 父进程不存在于当前活跃进程表中，或既不是同名 SanTian-Singbox.exe 也不位于同一安装目录。
func orphanedForeignSanTianCores(corePath string, processes []processInfo, isSanTianDir func(dir string) bool) []processInfo {
	target := normalizeAppProxyPath(corePath)
	byPID := make(map[int]processInfo, len(processes))
	liveApps := make(map[int]bool)
	for _, item := range processes {
		if item.PID > 0 {
			byPID[item.PID] = item
		}
		if strings.EqualFold(item.Name, "SanTian-Singbox.exe") {
			liveApps[item.PID] = true
		}
	}
	result := make([]processInfo, 0)
	for _, item := range processes {
		if item.PID <= 0 || !strings.EqualFold(item.Name, "sing-box.exe") || strings.TrimSpace(item.Path) == "" {
			continue
		}
		path := normalizeAppProxyPath(item.Path)
		if target != "" && strings.EqualFold(path, target) {
			continue
		}
		binDir := filepath.Dir(path)
		if !strings.EqualFold(filepath.Base(binDir), "bin") {
			continue
		}
		installDir := filepath.Dir(binDir)
		if isSanTianDir == nil || !isSanTianDir(installDir) {
			continue
		}
		if liveApps[item.ParentPID] {
			continue
		}
		if parent, ok := byPID[item.ParentPID]; ok {
			parentPath := normalizeAppProxyPath(parent.Path)
			if parentPath != "" && strings.EqualFold(filepath.Dir(parentPath), normalizeAppProxyPath(installDir)) {
				continue
			}
		}
		result = append(result, item)
	}
	return result
}

func staleSingBoxPIDsFromProcesses(corePath string, processes []processInfo, excludeParentPID int, isTransient func(int) bool) []int {
	target := normalizeAppProxyPath(corePath)
	if target == "" {
		return nil
	}
	pids := make([]int, 0)
	for _, item := range processes {
		if item.PID <= 0 || !strings.EqualFold(item.Name, "sing-box.exe") {
			continue
		}
		if excludeParentPID > 0 && item.ParentPID == excludeParentPID {
			continue
		}
		if isTransient != nil && isTransient(item.PID) {
			continue
		}
		if strings.EqualFold(normalizeAppProxyPath(item.Path), target) {
			pids = append(pids, item.PID)
		}
	}
	return pids
}

func staleSingBoxPIDsForCleanup(corePath string, selfPID int) ([]int, error) {
	if normalizeAppProxyPath(corePath) == "" {
		return nil, nil
	}
	processes, err := listProcessesMatching([]string{"sing-box.exe"})
	if err != nil {
		return nil, err
	}
	return staleSingBoxPIDsFromProcesses(corePath, processes, selfPID, isTransientSingBoxPID), nil
}

func waitStaleSingBoxGone(path string, selfPID int, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pids, err := staleSingBoxPIDsForCleanup(path, selfPID)
		if err == nil && len(pids) == 0 {
			return
		}
		time.Sleep(120 * time.Millisecond)
	}
}

func (m *SingBoxManager) stopLocked(disableSystemProxy bool, cleanupTun bool, waitProcessGone bool) error {
	resetSharedLocalProxyTransport()
	m.flushPendingSelectedDefaultLocked()
	m.proxyMapStartPort = 0
	m.proxyMapPortCount = 0
	m.disabledProxyMapPorts = nil
	m.syncDisabledProxyMapListLocked()
	m.runtimeOutboundTags = nil
	m.tunActive = false
	m.stateMu.Lock()
	m.runningDirectDNS = ""
	m.runningDNSBackup = ""
	m.stateMu.Unlock()
	if m.cancel != nil {
		defer close(m.cancel)
		m.cancel = nil
	}
	if m.cmd == nil || m.cmd.Process == nil {
		m.traffic = trafficCache{}
		if runtime.GOOS == "windows" {
			if cleanupTun {
				cleanupTunInterface(m.logger)
				closeStaleFakeIPTCPConnections(m.logger)
			}
			if disableSystemProxy {
				m.disableSystemProxyIfOwnedLocked()
			}
		}
		return nil
	}
	cmd := m.cmd
	processJob := m.processJob
	done := m.done
	m.stateMu.Lock()
	m.cmd = nil
	m.hasCachedConfigMode = false
	m.cachedConfigMode = ConfigMode{}
	m.cachedConfigModes = nil
	m.cachedTunActive = false
	m.stateMu.Unlock()
	m.processJob = 0
	m.done = nil
	m.traffic = trafficCache{}
	var err error
	gracefullyExited := false
	if runtime.GOOS == "windows" && cmd.Process.Pid > 0 && done != nil {
		if ctrlErr := gracefulStopSingBox(cmd.Process.Pid); ctrlErr == nil {
			select {
			case exitErr := <-done:
				done = nil
				gracefullyExited = true
				err = exitErr
			case <-time.After(2 * time.Second):
			}
		}
	}
	if !gracefullyExited {
		err = terminateProcess(cmd)
		if err != nil && strings.Contains(err.Error(), "process already finished") {
			err = nil
		}
		if done != nil {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				m.logger.Error("等待 sing-box 退出超时，继续清理")
			}
		}
	} else if err != nil && strings.Contains(err.Error(), "exit status") {
		// CTRL_BREAK_EVENT 触发的优雅退出在 Windows 上可能返回非零控制台退出码，属正常退出。
		err = nil
	}
	closeKillOnCloseJob(processJob)
	if runtime.GOOS == "windows" && waitProcessGone {
		waitStaleSingBoxGone(m.corePath, 0, 3*time.Second)
	}
	if runtime.GOOS == "windows" {
		if cleanupTun {
			cleanupTunInterface(m.logger)
			closeStaleFakeIPTCPConnections(m.logger)
		}
		if disableSystemProxy {
			m.disableSystemProxyIfOwnedLocked()
		}
	}
	m.logger.Info("sing-box 已停止")
	return err
}

func runtimeOutboundTagSet(nodes []Node) map[string]struct{} {
	tags := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		if tag := nodeOutboundTag(node); tag != "" {
			tags[tag] = struct{}{}
		}
	}
	return tags
}

func (m *SingBoxManager) disableSystemProxyIfOwnedLocked() {
	if m.lastMixedPort <= 0 {
		return
	}
	ok, err := systemProxyEnabledForPort(m.lastMixedPort)
	if err != nil {
		if m.logger != nil {
			m.logger.Error("读取系统代理失败：%v", err)
		}
		return
	}
	if !ok {
		return
	}
	if err := DisableSystemProxy(); err != nil {
		if m.logger != nil {
			m.logger.Error("关闭系统代理失败：%v", err)
		}
	}
}

func (m *SingBoxManager) checkConfig() error {
	return checkCoreConfigExecutable(m.corePath, m.rootDir, m.config)
}

func checkCoreConfigExecutable(executable, rootDir, configPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), configCheckTimeout)
	defer cancel()
	out, err := runTransientSingBoxCommand(ctx, rootDir, executable, nil, true, "check", "-c", configPath)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return errors.New("sing-box 配置检查超时")
		}
		return fmt.Errorf("sing-box 配置检查失败：%s", strings.TrimSpace(string(out)))
	}
	return nil
}

func scrubRemovedInboundFromRules(rules []interface{}, removedInbound string) []interface{} {
	if removedInbound == "" {
		return rules
	}
	filtered := make([]interface{}, 0, len(rules))
	for _, r := range rules {
		rMap, ok := r.(map[string]interface{})
		if !ok {
			filtered = append(filtered, r)
			continue
		}
		rawInbounds, hasInbound := rMap["inbound"]
		if !hasInbound {
			filtered = append(filtered, r)
			continue
		}
		inbounds := configStringValues(rawInbounds)
		if len(inbounds) == 0 {
			filtered = append(filtered, r)
			continue
		}
		kept := make([]string, 0, len(inbounds))
		removedAny := false
		for _, ib := range inbounds {
			if ib == removedInbound {
				removedAny = true
				continue
			}
			kept = append(kept, ib)
		}
		if !removedAny {
			filtered = append(filtered, r)
			continue
		}
		if len(kept) == 0 {
			continue
		}
		cloned := maps.Clone(rMap)
		cloned["inbound"] = kept
		filtered = append(filtered, cloned)
	}
	return filtered
}

func isIsolatedProxyMapBlockRule(rule map[string]interface{}) bool {
	action, _ := rule["action"].(string)
	outbound, _ := rule["outbound"].(string)
	if action != "reject" && outbound != "block" {
		return false
	}
	inbounds := configStringValues(rule["inbound"])
	if len(inbounds) == 0 {
		return false
	}
	for _, ib := range inbounds {
		if !strings.HasPrefix(ib, "proxy-map-in-") {
			return false
		}
	}
	return true
}

var (
	outboundErrRegex = regexp.MustCompile(`(?:initialize\s+)?outbounds?\[(\d+)\]`)
	endpointErrRegex = regexp.MustCompile(`(?:initialize\s+)?endpoints?\[(\d+)\]`)
)

func (m *SingBoxManager) tryAutoRepairOutboundConfig(initialErr error, selected Node) (bool, error) {
	if initialErr == nil {
		return false, nil
	}
	currentErr := initialErr
	repairedAny := false
	selectedTag := nodeOutboundTag(selected)

	for attempt := 0; attempt < 10; attempt++ {
		sectionKey := "outbounds"
		match := outboundErrRegex.FindStringSubmatch(currentErr.Error())
		if len(match) != 2 {
			match = endpointErrRegex.FindStringSubmatch(currentErr.Error())
			if len(match) != 2 {
				break
			}
			sectionKey = "endpoints"
		}
		failedIdx, err := strconv.Atoi(match[1])
		if err != nil {
			break
		}

		m.configFileMu.RLock()
		data, err := os.ReadFile(m.config)
		m.configFileMu.RUnlock()
		if err != nil {
			break
		}
		var cfg map[string]interface{}
		if err := json.Unmarshal(data, &cfg); err != nil {
			break
		}
		items, ok := cfg[sectionKey].([]interface{})
		if !ok || failedIdx < 0 || failedIdx >= len(items) {
			break
		}
		badItem, ok := items[failedIdx].(map[string]interface{})
		if !ok {
			break
		}
		badTag := stringFromAny(badItem["tag"])
		if badTag == "" || badTag == selectedTag || badTag == "proxy" || badTag == "direct" || badTag == "block" {
			break
		}

		newItems := append(items[:failedIdx], items[failedIdx+1:]...)
		if sectionKey == "endpoints" && len(newItems) == 0 {
			delete(cfg, "endpoints")
		} else {
			cfg[sectionKey] = newItems
		}

		var removedMapInTag string
		var disabledMapPort int
		isProxyMapOutbound := strings.HasPrefix(badTag, "proxy-map-out-")
		var mapInTag string
		if isProxyMapOutbound {
			mapInTag = "proxy-map-in-" + strings.TrimPrefix(badTag, "proxy-map-out-")
			if inbounds, ok := cfg["inbounds"].([]interface{}); ok {
				filteredInbounds := make([]interface{}, 0, len(inbounds))
				for _, ib := range inbounds {
					if ibMap, ok := ib.(map[string]interface{}); ok && stringFromAny(ibMap["tag"]) == mapInTag {
						removedMapInTag = mapInTag
						disabledMapPort = intFromAny(ibMap["listen_port"])
						continue
					}
					filteredInbounds = append(filteredInbounds, ib)
				}
				cfg["inbounds"] = filteredInbounds
			}
		}

		if outbounds, ok := cfg["outbounds"].([]interface{}); ok {
			for _, ob := range outbounds {
				if obMap, ok := ob.(map[string]interface{}); ok && obMap["type"] == "selector" {
					if tags, ok := obMap["outbounds"].([]interface{}); ok {
						var newTags []interface{}
						for _, t := range tags {
							if stringFromAny(t) != badTag {
								newTags = append(newTags, t)
							}
						}
						obMap["outbounds"] = newTags
					}
				}
			}
		}
		if routeMap, ok := cfg["route"].(map[string]interface{}); ok {
			if rules, ok := routeMap["rules"].([]interface{}); ok {
				filtered := make([]interface{}, 0, len(rules))
				for _, r := range rules {
					if rMap, ok := r.(map[string]interface{}); ok && stringFromAny(rMap["outbound"]) == badTag {
						// 若该映射入站未被移除，绝不直接删路由放行到主节点，改为强制拒绝以严守端口隔离。
						if isProxyMapOutbound && removedMapInTag == "" && mapInTag != "" {
							filtered = append(filtered, map[string]interface{}{
								"inbound": []string{mapInTag},
								"action":  "reject",
							})
						}
						continue
					}
					filtered = append(filtered, r)
				}
				if removedMapInTag != "" {
					filtered = scrubRemovedInboundFromRules(filtered, removedMapInTag)
				}
				routeMap["rules"] = filtered
			}
		}
		if dnsMap, ok := cfg["dns"].(map[string]interface{}); ok {
			removedDNSTags := map[string]bool{}
			if servers, ok := dnsMap["servers"].([]interface{}); ok {
				filteredServers := make([]interface{}, 0, len(servers))
				for _, srv := range servers {
					if srvMap, ok := srv.(map[string]interface{}); ok && stringFromAny(srvMap["detour"]) == badTag {
						if srvTag := stringFromAny(srvMap["tag"]); srvTag != "" {
							removedDNSTags[srvTag] = true
						}
						continue
					}
					filteredServers = append(filteredServers, srv)
				}
				dnsMap["servers"] = filteredServers
			}
			if dnsRules, ok := dnsMap["rules"].([]interface{}); ok {
				filteredDNSRules := make([]interface{}, 0, len(dnsRules))
				for _, r := range dnsRules {
					if rMap, ok := r.(map[string]interface{}); ok && len(removedDNSTags) > 0 && removedDNSTags[stringFromAny(rMap["server"])] {
						if isProxyMapOutbound && removedMapInTag == "" && mapInTag != "" {
							filteredDNSRules = append(filteredDNSRules, map[string]interface{}{
								"inbound": []string{mapInTag},
								"action":  "reject",
							})
						}
						continue
					}
					filteredDNSRules = append(filteredDNSRules, r)
				}
				if removedMapInTag != "" {
					filteredDNSRules = scrubRemovedInboundFromRules(filteredDNSRules, removedMapInTag)
				}
				dnsMap["rules"] = filteredDNSRules
			}
		}
		if disabledMapPort > 0 {
			if m.disabledProxyMapPorts == nil {
				m.disabledProxyMapPorts = make(map[int]bool)
			}
			m.disabledProxyMapPorts[disabledMapPort] = true
			m.syncDisabledProxyMapListLocked()
			if m.logger != nil {
				m.logger.Error("代理映射端口 %d 对应节点配置无效（%s），已停用该映射端口以严防流量串入主节点", disabledMapPort, badTag)
			}
		}
		m.repairedRemovedTags = append(m.repairedRemovedTags, badTag)
		if m.runtimeOutboundTags != nil {
			delete(m.runtimeOutboundTags, badTag)
		}

		newData, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			break
		}
		m.configFileMu.Lock()
		writeErr := atomicWriteFile(m.config, newData, 0600)
		m.configFileMu.Unlock()
		if writeErr != nil {
			break
		}

		repairedAny = true
		if m.logger != nil {
			m.logger.Info("节点 [%s] 导致内核校验失败 (%v)，已自动从内核运行时配置中排除", badTag, currentErr)
		}

		currentErr = m.checkConfig()
		if currentErr == nil {
			return true, nil
		}
	}

	return repairedAny, currentErr
}

func (m *SingBoxManager) pipeLog(cancel <-chan struct{}, reader io.Reader) {
	bufReader := bufio.NewReaderSize(reader, 64*1024)
	for {
		line, err := bufReader.ReadString('\n')
		if len(line) > 0 {
			if len(line) > 16*1024 {
				line = line[:16*1024] + "...(truncated)"
			}
			select {
			case <-cancel:
				return
			default:
				m.logSingboxLine(line)
			}
		}
		if err != nil {
			return
		}
	}
}

func formatSingboxLogLine(line string) string {
	return strings.TrimSpace(stripANSI(line))
}

func (m *SingBoxManager) notifyNetworkInterfaceLost() {
	if m == nil {
		return
	}
	m.netLossNotifyMu.Lock()
	cb := m.onNetworkInterfaceLost
	if cb == nil {
		m.netLossNotifyMu.Unlock()
		return
	}
	now := time.Now()
	if !m.lastNetLossNotifyAt.IsZero() && now.Sub(m.lastNetLossNotifyAt) < 5*time.Second {
		m.netLossNotifyMu.Unlock()
		return
	}
	m.lastNetLossNotifyAt = now
	m.netLossNotifyMu.Unlock()
	safeGo(m.logger, "物理网卡闪断恢复联动", cb)
}

func (m *SingBoxManager) logSingboxLine(line string) {
	text := formatSingboxLogLine(line)
	if text == "" {
		return
	}
	lower := strings.ToLower(text)
	if strings.Contains(lower, "missing default interface") {
		m.notifyNetworkInterfaceLost()
	}
	if (strings.Contains(lower, "context canceled") ||
		strings.Contains(lower, "operation was canceled") ||
		strings.Contains(lower, "use of closed network connection")) && (!m.Running() || isOSShuttingDown()) {
		m.logger.Info("内核：%s", text)
		return
	}
	if isSingboxErrorLog(text) {
		m.logger.Error("内核：%s", text)
		return
	}
	m.logger.Info("内核：%s", text)
}

func isSingboxErrorLog(text string) bool {
	if isSingboxBlockLog(text) {
		return false
	}
	if isSingboxLocalClientCloseLog(text) {
		return false
	}
	if isSingboxRemoteNodeOpenConnectionError(text) {
		return false
	}
	if isSingboxMissingFakeIPLog(text) {
		return false
	}
	if isSingboxIntermediateDNSEvaluateLog(text) {
		return false
	}
	upper := strings.ToUpper(text)
	return strings.Contains(upper, " ERROR ") || strings.Contains(upper, " FATAL") || strings.HasPrefix(upper, "ERROR ") || strings.HasPrefix(upper, "FATAL")
}

func isSingboxMissingFakeIPLog(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "missing fakeip record")
}

// isSingboxIntermediateDNSEvaluateLog 过滤主直连 DNS evaluate 第一跳（750ms）超时但已被备用 DNS 接管的中间过程日志，
// 避免备用 DNS 正常兜底成功时仍在界面刷出假故障红字；主备同时失败（总耗时 >= 1.2s 或 router: process DNS packet）仍保留为 ERROR。
func isSingboxIntermediateDNSEvaluateLog(text string) bool {
	lower := strings.ToLower(text)
	if !strings.Contains(lower, "dns: exchange failed for ") || !strings.Contains(lower, "context deadline exceeded") {
		return false
	}
	openBracket := strings.IndexByte(text, '[')
	closeBracket := strings.IndexByte(text, ']')
	if openBracket < 0 || closeBracket <= openBracket {
		return false
	}
	fields := strings.Fields(text[openBracket+1 : closeBracket])
	if len(fields) < 2 {
		return false
	}
	dur, err := time.ParseDuration(fields[len(fields)-1])
	if err != nil {
		return false
	}
	return dur > 0 && dur < 1150*time.Millisecond
}

func isSingboxLocalClientCloseLog(text string) bool {
	lower := strings.ToLower(text)
	isAbortOrReset := strings.Contains(lower, "forcibly closed by the remote host") ||
		strings.Contains(lower, "aborted by the software in your host machine") ||
		strings.Contains(lower, "connection reset by peer")
	if !isAbortOrReset {
		return false
	}

	loopback := strings.Contains(lower, " 127.0.0.1:") &&
		(strings.Contains(lower, "->127.0.0.1:") || strings.Contains(lower, "→127.0.0.1:") || strings.Contains(lower, "<-127.0.0.1:"))
	tunLocal := (strings.Contains(lower, " 172.19.0.1:") &&
		(strings.Contains(lower, "->172.19.0.2:") || strings.Contains(lower, "→172.19.0.2:"))) ||
		(strings.Contains(lower, " 172.19.0.2:") &&
			(strings.Contains(lower, "->172.19.0.1:") || strings.Contains(lower, "→172.19.0.1:")))

	if strings.Contains(lower, "connection upload closed: raw-read tcp") {
		return loopback || tunLocal
	}

	if strings.Contains(lower, "inbound/") && (strings.Contains(lower, "process connection from 127.0.0.1:") || strings.Contains(lower, "inbound connection from 127.0.0.1:")) {
		return loopback || strings.Contains(lower, "from 127.0.0.1:")
	}

	return false
}

func isSingboxBlockLog(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "using outbound/block[block]") && strings.Contains(lower, "operation not permitted")
}

func extractBlockTarget(text string) string {
	lower := strings.ToLower(text)
	idx := strings.Index(lower, "open connection to ")
	if idx != -1 {
		rest := text[idx+len("open connection to "):]
		if usingIdx := strings.Index(strings.ToLower(rest), " using outbound/block"); usingIdx != -1 {
			return strings.TrimSpace(rest[:usingIdx])
		}
		parts := strings.Fields(rest)
		if len(parts) > 0 {
			return parts[0]
		}
	}
	return ""
}

func isSingboxRemoteNodeOpenConnectionError(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "connection download closed: remote: open connection to ") &&
		strings.Contains(lower, " using outbound/") &&
		(strings.Contains(lower, "lookup ") || strings.Contains(lower, "dial tcp ") || strings.Contains(lower, "i/o timeout"))
}

func (m *SingBoxManager) shouldLogMissingFakeIPSummary() (int, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	m.missingFakeIPLogCount++
	if m.lastMissingFakeIPLogAt.IsZero() || now.Sub(m.lastMissingFakeIPLogAt) >= 30*time.Second {
		count := m.missingFakeIPLogCount
		m.missingFakeIPLogCount = 0
		m.lastMissingFakeIPLogAt = now
		return count, true
	}
	return 0, false
}

func (m *SingBoxManager) watchExit(cmd *exec.Cmd, done chan<- error) {
	err := cmd.Wait()
	if done != nil {
		done <- err
		close(done)
	}
	m.mu.Lock()
	expected := m.cmd != cmd
	processJob := uintptr(0)
	onUnexpectedExit := m.onUnexpectedExit
	if m.cmd == cmd {
		m.stateMu.Lock()
		m.cmd = nil
		m.runningDirectDNS = ""
		m.runningDNSBackup = ""
		m.hasCachedConfigMode = false
		m.cachedConfigMode = ConfigMode{}
		m.cachedConfigModes = nil
		m.cachedTunActive = false
		m.stateMu.Unlock()
		processJob = m.processJob
		m.processJob = 0
		m.done = nil
		m.proxyMapStartPort = 0
		m.proxyMapPortCount = 0
		m.disabledProxyMapPorts = nil
		m.syncDisabledProxyMapListLocked()
	}
	m.mu.Unlock()
	closeKillOnCloseJob(processJob)
	if !expected {
		if err != nil {
			m.logger.Error("sing-box 已退出：%v", err)
		}
		if onUnexpectedExit != nil {
			safeGo(m.logger, "内核意外退出处理", func() {
				onUnexpectedExit(err)
			})
		}
	}
}

func BuildSingBoxConfig(state PersistState, selected Node, cachePath string) (map[string]interface{}, error) {
	return buildSingBoxConfig(state, selected, cachePath, true, defaultAutoDNSPlan())
}

func BuildSingBoxStartupConfig(state PersistState, selected Node, cachePath string) (map[string]interface{}, error) {
	return buildSingBoxConfig(state, selected, cachePath, false, defaultAutoDNSPlan())
}

func buildSingBoxStartupConfigWithDNSPlan(state PersistState, selected Node, cachePath string, dnsPlan autoDNSPlan) (map[string]interface{}, error) {
	return buildSingBoxConfig(state, selected, cachePath, false, dnsPlan)
}

func buildSingBoxConfig(state PersistState, selected Node, cachePath string, includeRemoteRuleSets bool, dnsPlan autoDNSPlan) (map[string]interface{}, error) {
	settings := state.Settings
	normalizeSettings(&settings)
	if selected.ID == "" {
		return nil, errors.New("未选择代理节点")
	}
	if settings.MixedPort == clashAPIPort {
		return nil, fmt.Errorf("本地端口不能使用内核控制端口 %d", clashAPIPort)
	}
	proxyMapNodes := proxyMapNodesForSettings(state.Nodes, settings)
	if err := validateProxyMapSettings(settings, len(proxyMapNodes)); err != nil {
		return nil, err
	}

	inbounds := []map[string]interface{}{
		{
			"type":             "mixed",
			"tag":              "mixed-in",
			"listen":           "127.0.0.1",
			"listen_port":      settings.MixedPort,
			"set_system_proxy": false,
		},
	}
	if effectiveTun(settings) {
		routeExclude := append([]string(nil), tunRouteExcludeIPCIDRs...)
		tunInbound := map[string]interface{}{
			"type":                     "tun",
			"tag":                      "tun-in",
			"interface_name":           tunInterfaceName,
			"address":                  []string{"172.19.0.1/30", "fdfe:dcba:9876::1/126"},
			"mtu":                      1400,
			"auto_route":               true,
			"strict_route":             true,
			"endpoint_independent_nat": true,
			"stack":                    "mixed",
			"dns_mode":                 "native",
			"route_exclude_address":    routeExclude,
		}
		inbounds = append(inbounds, tunInbound)
	}
	if settings.ProxyMap {
		for index := range proxyMapNodes {
			if settings.disabledMapPorts[proxyMapPort(settings, index)] {
				continue
			}
			inbounds = append(inbounds, map[string]interface{}{
				"type":        "mixed",
				"tag":         proxyMapInboundTag(index),
				"listen":      "127.0.0.1",
				"listen_port": proxyMapPort(settings, index),
			})
		}
	}

	outbounds := []map[string]interface{}{
		{"type": "direct", "tag": "direct"},
		{"type": "block", "tag": "block"},
	}
	endpoints := []map[string]interface{}{}
	selectorTags := make([]string, 0, len(state.Nodes))
	selectorTagSet := map[string]bool{}
	for _, node := range state.Nodes {
		tag := nodeOutboundTag(node)
		if tag == "" || selectorTagSet[tag] {
			continue
		}
		selectorTagSet[tag] = true
		selectorTags = append(selectorTags, tag)
		proxy := applyOutboundStealthDefaults(sanitizeOutboundForSingBox(node.Outbound))
		proxy["tag"] = tag
		if endpoint := wireGuardEndpointFromOutbound(proxy); endpoint != nil {
			endpoints = append(endpoints, endpoint)
		} else {
			outbounds = append(outbounds, proxy)
		}
	}
	selectedTag := nodeOutboundTag(selected)
	if selectedTag == "" {
		return nil, errors.New("所选节点缺少 ID")
	}
	if !selectorTagSet[selectedTag] {
		selectorTags = append(selectorTags, selectedTag)
		proxy := applyOutboundStealthDefaults(sanitizeOutboundForSingBox(selected.Outbound))
		proxy["tag"] = selectedTag
		if endpoint := wireGuardEndpointFromOutbound(proxy); endpoint != nil {
			endpoints = append(endpoints, endpoint)
		} else {
			outbounds = append(outbounds, proxy)
		}
	}
	if settings.ProxyMap {
		for index, node := range proxyMapNodes {
			if settings.disabledMapPorts[proxyMapPort(settings, index)] {
				continue
			}
			proxy := applyOutboundStealthDefaults(sanitizeOutboundForSingBox(node.Outbound))
			proxy["tag"] = proxyMapOutboundTag(index)
			if settings.ProxyMapDetour && node.ID != selected.ID && isPlainProxyOutbound(proxy) {
				proxy["detour"] = "proxy"
			}
			if endpoint := wireGuardEndpointFromOutbound(proxy); endpoint != nil {
				endpoints = append(endpoints, endpoint)
			} else {
				outbounds = append(outbounds, proxy)
			}
		}
	}
	outbounds = append([]map[string]interface{}{
		{
			"type":                        "selector",
			"tag":                         "proxy",
			"outbounds":                   selectorTags,
			"default":                     selectedTag,
			"interrupt_exist_connections": true,
		},
	}, outbounds...)

	final := "proxy"
	route := map[string]interface{}{
		"auto_detect_interface":   true,
		"default_domain_resolver": dnsPlan.dialResolverForSelected(selected),
		"rules":                   buildRouteRulesForSelected(settings, state.Nodes, selected, includeRemoteRuleSets),
		"final":                   final,
	}
	if includeRemoteRuleSets {
		if ruleSets := buildRuleSets(settings, cachePath); len(ruleSets) > 0 {
			route["rule_set"] = ruleSets
		}
	}

	storeFakeIP := settings.Tun || settings.FakeDNS
	cacheFileConfig := map[string]interface{}{
		"enabled":      true,
		"store_fakeip": storeFakeIP,
	}
	if strings.TrimSpace(cachePath) != "" {
		cacheFileConfig["path"] = cachePath
	}

	config := map[string]interface{}{
		"log": map[string]interface{}{
			"level":     coreLogLevel(settings),
			"timestamp": true,
		},
		"dns":       buildDNSConfigForSelected(settings, final, dnsPlan, includeRemoteRuleSets, state.Nodes, selected),
		"inbounds":  inbounds,
		"outbounds": outbounds,
		"route":     route,
		"experimental": map[string]interface{}{
			"cache_file": cacheFileConfig,
			"clash_api": map[string]interface{}{
				"external_controller":         clashAPIAddress,
				"default_mode":                clashMode(settings.Mode),
				"access_control_allow_origin": []string{},
			},
		},
	}
	if len(endpoints) > 0 {
		config["endpoints"] = endpoints
	}
	if err := validateGeneratedConfig(config, settings); err != nil {
		return nil, err
	}
	return config, nil
}

func coreLogLevel(settings Settings) string {
	level := strings.TrimSpace(strings.ToLower(settings.CoreLogLevel))
	switch level {
	case "debug", "info", "warn", "error":
		return level
	}
	return "warn"
}

func configModeSummary(state PersistState) ConfigMode {
	settings := state.Settings
	normalizeSettings(&settings)
	summary := ConfigMode{Mode: settings.Mode, Final: "proxy"}
	if settings.Mode == "rule" {
		summary.HasDirect = true
		summary.DirectHits = []string{"内置直连规则"}
		if _, ok := rulePresetDefs[settings.RuleSource]; ok {
			summary.RuleSets = []string{"loyalsoldier-proxy", "loyalsoldier-direct", "loyalsoldier-china", "geoip-cn"}
		}
	}
	return summary
}

func (m *SingBoxManager) ValidateRuntimeSettings(settings Settings) error {
	normalizeSettings(&settings)
	config, err := m.readRuntimeConfig()
	if err != nil {
		return err
	}
	summary := configModeFromConfigDetails(config, settings.Mode, settings.ExternalProxyEndpoints, appProxyActive(settings))
	if settings.Mode == "global" && (summary.HasDirect || len(summary.RuleSets) > 0) {
		return fmt.Errorf("全局模式未真实生效：运行配置仍包含直连规则或规则集")
	}
	if settings.Mode == "global" && hasGlobalModeBlockRule(config) {
		return fmt.Errorf("全局模式未真实生效：运行配置仍包含普通拦截规则")
	}
	if settings.Mode == "rule" && !summary.HasDirect {
		return fmt.Errorf("规则模式未真实生效：运行配置缺少直连分流规则")
	}
	wantTun := effectiveTun(settings)
	if hasTunInbound(config) != wantTun {
		return fmt.Errorf("TUN 状态未真实生效：期望 %v，运行配置为 %v", wantTun, hasTunInbound(config))
	}
	if appProxyActive(settings) && !hasAppProxyRouteRule(config, settings) {
		return fmt.Errorf("应用接管未真实生效：运行配置缺少进程路由规则")
	}
	if !hasExternalProxyRoutes(config, settings.ExternalProxyEndpoints) {
		return fmt.Errorf("外部代理入口直连未真实生效：运行配置缺少端点规则")
	}
	return nil
}

func (m *SingBoxManager) readRuntimeConfig() (map[string]interface{}, error) {
	m.configFileMu.RLock()
	data, err := os.ReadFile(m.config)
	m.configFileMu.RUnlock()
	if err != nil {
		return nil, err
	}
	var config map[string]interface{}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	return config, nil
}

func configModeFromConfig(config map[string]interface{}, fallbackMode string) ConfigMode {
	return configModeFromConfigWithExternalEndpoints(config, fallbackMode, nil)
}

func configModeFromConfigWithExternalEndpoints(config map[string]interface{}, fallbackMode string, externalProxyEndpoints []ExternalProxyEndpoint) ConfigMode {
	return configModeFromConfigDetails(config, fallbackMode, externalProxyEndpoints, false)
}

func configModeFromConfigDetails(config map[string]interface{}, fallbackMode string, externalProxyEndpoints []ExternalProxyEndpoint, allowAppProxyFallback bool) ConfigMode {
	if fallbackMode != "rule" && fallbackMode != "global" {
		fallbackMode = modeFromRuntimeConfig(config)
	}
	summary := ConfigMode{Mode: fallbackMode}
	route, ok := config["route"].(map[string]interface{})
	if !ok {
		return summary
	}
	if final, ok := route["final"].(string); ok {
		summary.Final = final
	}
	for _, rule := range configRules(route["rules"]) {
		if !ruleAppliesToMode(rule, fallbackMode) {
			continue
		}
		summary.RuleCount++
		outbound, _ := rule["outbound"].(string)
		if outbound == "direct" &&
			!isTunStabilityDirectRule(rule) &&
			!isSavedExternalProxyDirectRule(rule, externalProxyEndpoints) &&
			!(allowAppProxyFallback && isAppProxyFallbackDirectRule(rule)) {
			summary.HasDirect = true
			summary.DirectHits = append(summary.DirectHits, routeRuleLabel(rule))
		}
	}
	for _, item := range configRules(route["rule_set"]) {
		if fallbackMode == "global" {
			continue
		}
		if tag, ok := item["tag"].(string); ok {
			summary.RuleSets = append(summary.RuleSets, tag)
		}
	}
	if summary.Mode != "rule" && summary.Mode != "global" {
		if summary.HasDirect || len(summary.RuleSets) > 0 {
			summary.Mode = "rule"
		} else {
			summary.Mode = "global"
		}
	}
	return summary
}

func modeFromRuntimeConfig(config map[string]interface{}) string {
	experimental, ok := config["experimental"].(map[string]interface{})
	if !ok {
		return ""
	}
	clashAPI, ok := experimental["clash_api"].(map[string]interface{})
	if !ok {
		return ""
	}
	return appModeFromClashMode(stringFromConfig(clashAPI["default_mode"]))
}

func appModeFromClashMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), "global") {
		return "global"
	}
	if strings.EqualFold(strings.TrimSpace(mode), "rule") {
		return "rule"
	}
	return ""
}

func stringFromConfig(value interface{}) string {
	if text, ok := value.(string); ok {
		return text
	}
	return ""
}

func ruleAppliesToMode(rule map[string]interface{}, mode string) bool {
	if mode != "rule" && mode != "global" {
		return true
	}
	value, ok := rule["clash_mode"].(string)
	if !ok || strings.TrimSpace(value) == "" {
		return true
	}
	return strings.EqualFold(value, mode)
}

func hasTunInbound(config map[string]interface{}) bool {
	for _, inbound := range configRules(config["inbounds"]) {
		if inbound["type"] == "tun" {
			return true
		}
	}
	return false
}

func hasAppProxyRouteRule(config map[string]interface{}, settings Settings) bool {
	expectedRules := appProxyRouteRules(settings)
	if len(expectedRules) == 0 {
		return false
	}
	route, ok := config["route"].(map[string]interface{})
	if !ok {
		return false
	}
	actualRules := configRules(route["rules"])
	for _, expected := range expectedRules {
		expectedInbounds := configStringValues(expected["inbound"])
		expectedPaths := configStringValues(expected["process_path"])
		expectedPatterns := configStringValues(expected["process_path_regex"])
		matched := false
		for _, rule := range actualRules {
			if rule["action"] == "route" && rule["outbound"] == "proxy" &&
				stringSlicesEqual(configStringValues(rule["inbound"]), expectedInbounds) &&
				stringSlicesEqual(configStringValues(rule["process_path"]), expectedPaths) &&
				stringSlicesEqual(configStringValues(rule["process_path_regex"]), expectedPatterns) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func hasGlobalModeBlockRule(config map[string]interface{}) bool {
	route, ok := config["route"].(map[string]interface{})
	if !ok {
		return false
	}
	for _, rule := range configRules(route["rules"]) {
		action, _ := rule["action"].(string)
		outbound, _ := rule["outbound"].(string)
		if (outbound != "block" && action != "reject") || !ruleAppliesToMode(rule, "global") {
			continue
		}
		if isTunStabilityBlockRule(rule) || isLocalMetadataBlockRule(rule) || isIsolatedProxyMapBlockRule(rule) {
			continue
		}
		return true
	}
	return false
}

func isTunStabilityBlockRule(rule map[string]interface{}) bool {
	inbounds := configStringValues(rule["inbound"])
	if len(inbounds) == 0 {
		return false
	}
	for _, ib := range inbounds {
		if ib != "tun-in" && ib != "mixed-in" && !strings.HasPrefix(ib, "proxy-map-in-") {
			return false
		}
	}
	return rule["port"] != nil ||
		rule["ip_cidr"] != nil ||
		rule["source_ip_cidr"] != nil ||
		rule["protocol"] != nil ||
		rule["ip_version"] != nil ||
		rule["domain"] != nil ||
		rule["process_name"] != nil ||
		rule["process_path"] != nil ||
		rule["process_path_regex"] != nil
}

func isLocalMetadataBlockRule(rule map[string]interface{}) bool {
	if rule["action"] != "reject" && rule["outbound"] != "block" {
		return false
	}
	return stringSlicesEqual(configStringValues(rule["ip_cidr"]), localMetadataIPCIDRs)
}

func isTunStabilityDirectRule(rule map[string]interface{}) bool {
	if rule["outbound"] != "direct" {
		return false
	}
	inbounds := configStringValues(rule["inbound"])
	if !stringSliceContains(inbounds, "tun-in") {
		return false
	}
	if configStringSetEqual(rule["network"], []string{"udp"}) && configPortExact(rule["port"], []int{123}) {
		return true
	}
	return rule["process_path_regex"] != nil || rule["process_name"] != nil
}

func isAppProxyFallbackDirectRule(rule map[string]interface{}) bool {
	return len(rule) == 3 &&
		rule["action"] == "route" &&
		rule["outbound"] == "direct" &&
		stringSlicesEqual(configStringValues(rule["inbound"]), []string{"tun-in"})
}

func configStringValues(value interface{}) []string {
	switch items := value.(type) {
	case string:
		if items == "" {
			return nil
		}
		return []string{items}
	case []string:
		return items
	case []interface{}:
		result := make([]string, 0, len(items))
		for _, item := range items {
			if text, ok := item.(string); ok {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}

func stringSliceContainsFold(items []string, value string) bool {
	for _, item := range items {
		if strings.EqualFold(item, value) {
			return true
		}
	}
	return false
}

func stringSliceContains(items []string, value string) bool {
	for _, item := range items {
		if item == value {
			return true
		}
	}
	return false
}

func stringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func configRules(value interface{}) []map[string]interface{} {
	switch items := value.(type) {
	case []map[string]interface{}:
		return items
	case []interface{}:
		result := make([]map[string]interface{}, 0, len(items))
		for _, item := range items {
			if rule, ok := item.(map[string]interface{}); ok {
				result = append(result, rule)
			}
		}
		return result
	default:
		return nil
	}
}

func routeRuleLabel(rule map[string]interface{}) string {
	for _, key := range []string{"rule_set", "domain", "domain_suffix", "domain_keyword", "ip_is_private"} {
		if value, ok := rule[key]; ok {
			return fmt.Sprintf("%s=%v", key, value)
		}
	}
	return "direct"
}

func (m *SingBoxManager) fetchTrafficTotal() (TrafficSnapshot, error) {
	client := http.Client{Transport: clashAPIHTTPTransport, Timeout: 1200 * time.Millisecond}
	req, err := http.NewRequest(http.MethodGet, "http://"+clashAPIAddress+"/connections", nil)
	if err != nil {
		return TrafficSnapshot{}, err
	}
	m.applyClashAuth(req)
	resp, err := client.Do(req)
	if err != nil {
		return TrafficSnapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return TrafficSnapshot{}, fmt.Errorf("读取流量失败：HTTP %d", resp.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 8<<20))
	var total TrafficSnapshot
	if err := readTrafficTotals(decoder, &total); err != nil {
		return TrafficSnapshot{}, err
	}
	return total, nil
}

func readTrafficTotals(decoder *json.Decoder, total *TrafficSnapshot) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '{' {
		return errors.New("读取流量失败：响应格式无效")
	}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return err
		}
		key, _ := keyToken.(string)
		switch key {
		case "uploadTotal":
			if err := decoder.Decode(&total.UploadTotal); err != nil {
				return err
			}
		case "downloadTotal":
			if err := decoder.Decode(&total.DownloadTotal); err != nil {
				return err
			}
		case "connections":
			if err := readTrafficConnections(decoder, total); err != nil {
				return err
			}
		default:
			var skip interface{}
			if err := decoder.Decode(&skip); err != nil {
				return err
			}
		}
	}
	_, err = decoder.Token()
	return err
}

func readTrafficConnections(decoder *json.Decoder, total *TrafficSnapshot) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok || delim != '[' {
		return errors.New("读取流量失败：连接列表格式无效")
	}
	sumConnections := total.UploadTotal == 0 && total.DownloadTotal == 0
	for decoder.More() {
		var conn struct {
			Upload   int64 `json:"upload"`
			Download int64 `json:"download"`
		}
		if err := decoder.Decode(&conn); err != nil {
			return err
		}
		if sumConnections {
			total.UploadTotal += conn.Upload
			total.DownloadTotal += conn.Download
		}
	}
	_, err = decoder.Token()
	return err
}

func (m *SingBoxManager) computeConfigVerificationHash(data []byte) string {
	info, err := os.Stat(m.corePath)
	var coreSig string
	if err == nil {
		coreSig = fmt.Sprintf("|%d|%d", info.Size(), info.ModTime().UnixNano())
	}
	sum := sha256.Sum256(append(append([]byte(nil), data...), coreSig...))
	return hex.EncodeToString(sum[:])
}

func compiledRuleSetPath(jsonPath string) string {
	trimmed := strings.TrimSpace(jsonPath)
	if strings.HasSuffix(strings.ToLower(trimmed), ".json") {
		return trimmed[:len(trimmed)-5] + ".srs"
	}
	return trimmed + ".srs"
}

func (m *SingBoxManager) ensureCompiledRuleSets(settings Settings) {
	if m == nil || strings.TrimSpace(m.corePath) == "" {
		return
	}
	coreBin := m.corePath
	if abs, err := filepath.Abs(coreBin); err == nil {
		coreBin = abs
	}
	if _, err := os.Stat(coreBin); err != nil {
		return
	}
	normalizeSettings(&settings)
	defs := rulePresetDefs[settings.RuleSource]
	if len(defs) == 0 {
		return
	}
	ruleDir := ruleSetDirFromCachePath(m.cachePath)
	for _, def := range defs {
		srcPath := filepath.Join(ruleDir, def.FileName)
		srcInfo, err := os.Stat(srcPath)
		if err != nil || srcInfo.Size() == 0 {
			continue
		}
		srsPath := compiledRuleSetPath(srcPath)
		if srsInfo, err := os.Stat(srsPath); err == nil && srsInfo.Size() > 0 && !srsInfo.ModTime().Before(srcInfo.ModTime()) {
			continue
		}
		tmpSRS := srsPath + ".tmp"
		_ = os.Remove(tmpSRS)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		out, err := runTransientSingBoxCommand(ctx, m.rootDir, coreBin, nil, true, "rule-set", "compile", srcPath, "-o", tmpSRS)
		cancel()
		if err != nil {
			_ = os.Remove(tmpSRS)
			if m.logger != nil {
				m.logger.Warn("编译二进制规则集 %s 失败（将回退源码格式）：%v %s", def.FileName, err, trimForLog(string(out)))
			}
			continue
		}
		if err := replaceFileWithRetry(tmpSRS, srsPath, 3); err != nil {
			_ = os.Remove(tmpSRS)
			continue
		}
		_ = os.Chtimes(srsPath, srcInfo.ModTime(), srcInfo.ModTime())
	}
}

func (m *SingBoxManager) ensureRuleSets(settings Settings) error {
	normalizeSettings(&settings)
	defs := rulePresetDefs[settings.RuleSource]
	if len(defs) == 0 {
		return nil
	}
	ruleDir := ruleSetDirFromCachePath(m.cachePath)
	missing := make([]string, 0)
	for _, def := range defs {
		target := filepath.Join(ruleDir, def.FileName)
		info, err := os.Stat(target)
		if err == nil && info.Size() > 0 {
			continue
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, def.FileName)
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("本地规则缓存缺失：%s，请先点击“更新规则”", strings.Join(missing, "、"))
}

func (m *SingBoxManager) UpdateRuleSetsIfNeeded(settings Settings) (RuleUpdateResult, error) {
	normalizeSettings(&settings)
	targetVersion, err := m.ruleUpdateTargetVersion(settings)
	if err != nil {
		return RuleUpdateResult{Version: ruleSourceVersion(settings.RuleSource)}, err
	}
	defs := rulePresetDefsForVersion(settings.RuleSource, targetVersion)
	if len(defs) == 0 {
		return RuleUpdateResult{Latest: true}, nil
	}
	if m.localRuleSetsCurrent(settings, targetVersion) {
		if err := m.writeRuleSetVersion(settings, targetVersion); err != nil {
			return RuleUpdateResult{Version: targetVersion}, err
		}
		if m.logger != nil {
			m.logger.Info("规则已是最新版本：%s", targetVersion)
		}
		return RuleUpdateResult{Latest: true, Version: targetVersion}, nil
	}
	count, err := m.updateRuleSets(settings, targetVersion)
	if err != nil {
		return RuleUpdateResult{Version: targetVersion}, err
	}
	if err := m.writeRuleSetVersion(settings, targetVersion); err != nil {
		return RuleUpdateResult{Count: count, Version: targetVersion}, err
	}
	return RuleUpdateResult{Count: count, Latest: count == 0, Version: targetVersion}, nil
}

func (m *SingBoxManager) updateRuleSets(settings Settings, version string) (int, error) {
	normalizeSettings(&settings)
	m.mu.Lock()
	proxyPort := m.socks5TestProxyPort
	m.mu.Unlock()
	defs := rulePresetDefsForVersion(settings.RuleSource, version)
	if len(defs) == 0 {
		return 0, nil
	}
	ruleDir := ruleSetDirFromCachePath(m.cachePath)
	if err := os.MkdirAll(ruleDir, 0755); err != nil {
		return 0, err
	}
	staged := make([]stagedRuleSetFile, 0, len(defs))
	defer func() {
		for _, item := range staged {
			if item.tempPath != "" {
				_ = os.Remove(item.tempPath)
			}
		}
	}()
	for _, def := range defs {
		target := filepath.Join(ruleDir, def.FileName)
		if _, err := os.Stat(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return 0, err
		}
		if m.logger != nil {
			m.logger.Info("正在更新规则源：%s", def.URL)
		}
		body, err := httpGetBytesFromOptions(coreNetworkOptions("规则源", def.URL, proxyPort), ruleFileDownloadTimeout, maxRuleDownloadBytes)
		if err != nil {
			if _, statErr := os.Stat(target); statErr == nil {
				if m.logger != nil {
					m.logger.Error("规则源手动更新失败，当前仍保留本地缓存：%v", err)
				}
			}
			return 0, fmt.Errorf("下载 Loyalsoldier 规则失败：%w", err)
		}
		var data []byte
		if def.Tag == "geoip-cn" {
			data, err = convertLoyalsoldierIPList(body)
		} else {
			data, err = convertLoyalsoldierDomainList(body)
		}
		if err != nil {
			return 0, fmt.Errorf("转换 Loyalsoldier 规则失败：%w", err)
		}
		tempPath, err := writeRuleSetStage(ruleDir, def.FileName, data)
		if err != nil {
			return 0, err
		}
		staged = append(staged, stagedRuleSetFile{targetPath: target, tempPath: tempPath})
	}
	if err := commitStagedRuleSets(staged); err != nil {
		return 0, err
	}
	m.ensureCompiledRuleSets(settings)
	return len(staged), nil
}

type stagedRuleSetFile struct {
	targetPath    string
	tempPath      string
	backupPath    string
	originalMoved bool
	installed     bool
}

func writeRuleSetStage(dir, name string, data []byte) (string, error) {
	file, err := os.CreateTemp(dir, filepath.Base(name)+"-update-*")
	if err != nil {
		return "", err
	}
	path := file.Name()
	cleanup := true
	defer func() {
		_ = file.Close()
		if cleanup {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.Write(data); err != nil {
		return "", err
	}
	if err := file.Sync(); err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0644); err != nil {
		return "", err
	}
	cleanup = false
	return path, nil
}

func commitStagedRuleSets(files []stagedRuleSetFile) error {
	for index := range files {
		item := &files[index]
		item.backupPath = item.targetPath + ".update.bak"
		if _, err := os.Stat(item.backupPath); err == nil {
			if _, targetErr := os.Stat(item.targetPath); errors.Is(targetErr, os.ErrNotExist) {
				if err := os.Rename(item.backupPath, item.targetPath); err != nil {
					return rollbackRuleSetCommit(files, err)
				}
			} else if targetErr != nil {
				return rollbackRuleSetCommit(files, targetErr)
			} else if err := os.Remove(item.backupPath); err != nil {
				return rollbackRuleSetCommit(files, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return rollbackRuleSetCommit(files, err)
		}
		if _, err := os.Stat(item.targetPath); err == nil {
			if err := os.Rename(item.targetPath, item.backupPath); err != nil {
				return rollbackRuleSetCommit(files, err)
			}
			item.originalMoved = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return rollbackRuleSetCommit(files, err)
		}
		if err := os.Rename(item.tempPath, item.targetPath); err != nil {
			return rollbackRuleSetCommit(files, err)
		}
		item.tempPath = ""
		item.installed = true
	}
	for index := range files {
		if files[index].originalMoved {
			_ = os.Remove(files[index].backupPath)
		}
	}
	return nil
}

func rollbackRuleSetCommit(files []stagedRuleSetFile, commitErr error) error {
	var rollbackErr error
	for index := len(files) - 1; index >= 0; index-- {
		item := files[index]
		if item.installed {
			if err := os.Remove(item.targetPath); err != nil && !errors.Is(err, os.ErrNotExist) && rollbackErr == nil {
				rollbackErr = err
			}
		}
		if item.originalMoved {
			if err := os.Rename(item.backupPath, item.targetPath); err != nil && rollbackErr == nil {
				rollbackErr = err
			}
		}
	}
	if rollbackErr != nil {
		return fmt.Errorf("提交规则文件失败：%v；恢复旧规则失败：%w", commitErr, rollbackErr)
	}
	return fmt.Errorf("提交规则文件失败，旧规则已恢复：%w", commitErr)
}

func (m *SingBoxManager) localRuleSetsCurrent(settings Settings, version string) bool {
	normalizeSettings(&settings)
	defs := rulePresetDefs[settings.RuleSource]
	if len(defs) == 0 {
		return true
	}
	version = strings.TrimSpace(version)
	if version == "" {
		return false
	}
	cachedVersion := strings.TrimSpace(m.readRuleSetVersion(settings))
	ruleDir := ruleSetDirFromCachePath(m.cachePath)
	for _, def := range defs {
		info, err := os.Stat(filepath.Join(ruleDir, def.FileName))
		if err != nil || info.Size() <= 0 {
			return false
		}
	}
	return cachedVersion == version || cachedVersion == "" && version == ruleSourceVersion(settings.RuleSource)
}

func (m *SingBoxManager) readRuleSetVersion(settings Settings) string {
	data, err := os.ReadFile(ruleSetVersionPath(m.cachePath, settings.RuleSource))
	if err != nil {
		return ""
	}
	var item struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &item); err != nil {
		return ""
	}
	return item.Version
}

func (m *SingBoxManager) writeRuleSetVersion(settings Settings, version string) error {
	version = strings.TrimSpace(version)
	if version == "" {
		return nil
	}
	data, err := json.MarshalIndent(map[string]string{"version": version}, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(ruleSetVersionPath(m.cachePath, settings.RuleSource), data, 0644)
}

func ruleSourceVersion(source string) string {
	if source == ruleSourceLoyalsoldier {
		return loyalsoldierRuleVersion
	}
	return ""
}

func (m *SingBoxManager) ruleUpdateTargetVersion(settings Settings) (string, error) {
	current := ruleSourceVersion(settings.RuleSource)
	if settings.RuleSource != ruleSourceLoyalsoldier {
		return current, nil
	}

	latest, err := m.checkLatestRuleVersion(settings.RuleSource)
	if err != nil {
		return "", err
	}
	latest = normalizeRuleVersionTag(latest)
	if latest == "" {
		return current, nil
	}
	return latest, nil
}

func (m *SingBoxManager) checkLatestRuleVersion(source string) (string, error) {
	if m.ruleVersionChecker != nil {
		return m.ruleVersionChecker(source)
	}
	m.mu.Lock()
	proxyPort := m.socks5TestProxyPort
	m.mu.Unlock()
	return latestRuleVersion(source, proxyPort)
}

func rulePresetDefsForVersion(source string, version string) []ruleSetDef {
	if source != ruleSourceLoyalsoldier {
		return rulePresetDefs[source]
	}
	version = normalizeRuleVersionTag(version)
	if version == "" {
		version = loyalsoldierRuleVersion
	}
	baseURL := "https://github.com/Loyalsoldier/v2ray-rules-dat/releases/download/" + version
	return []ruleSetDef{
		{Tag: "loyalsoldier-direct", URL: baseURL + "/direct-list.txt", FileName: "loyalsoldier-direct.json"},
		{Tag: "loyalsoldier-china", URL: baseURL + "/china-list.txt", FileName: "loyalsoldier-china.json"},
		{Tag: "geoip-cn", URL: "https://raw.githubusercontent.com/Loyalsoldier/geoip/release/text/cn.txt", FileName: "geoip-cn.json"},
		{Tag: "loyalsoldier-proxy", URL: baseURL + "/proxy-list.txt", FileName: "loyalsoldier-proxy.json"},
	}
}

func latestRuleVersion(source string, proxyPort int) (string, error) {
	if source != ruleSourceLoyalsoldier {
		return "", nil
	}
	const releaseURL = "https://api.github.com/repos/Loyalsoldier/v2ray-rules-dat/releases/latest"
	body, err := httpGetBytesFromOptions(coreNetworkOptions("规则版本地址", releaseURL, proxyPort), ruleVersionCheckTimeout, maxReleaseMetadataBytes)
	if err != nil {
		return "", fmt.Errorf("检测规则源版本失败：%w", err)
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return "", err
	}
	version := normalizeRuleVersionTag(release.TagName)
	if version == "" {
		return "", fmt.Errorf("规则源版本号无效：%s", release.TagName)
	}
	return version, nil
}

func normalizeRuleVersionTag(version string) string {
	version = strings.TrimSpace(strings.ToLower(version))
	version = strings.TrimPrefix(version, "v")
	version = strings.TrimPrefix(version, "tag/")
	version = strings.TrimSpace(version)
	if index := strings.IndexAny(version, " \r\n\t"); index >= 0 {
		version = version[:index]
	}
	return version
}

func ruleSetVersionPath(cachePath string, source string) string {
	return filepath.Join(ruleSetDirFromCachePath(cachePath), strings.TrimSpace(source)+"-version.json")
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if fi, err := os.Stat(path); err == nil && fi.Mode()&0200 == 0 {
		_ = os.Chmod(path, 0600)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+"-tmp-*")
	if err == nil {
		tmpPath := tmp.Name()
		cleanup := true
		defer func() {
			if cleanup {
				_ = os.Remove(tmpPath)
			}
		}()
		if _, err := tmp.Write(data); err == nil {
			_ = tmp.Sync()
			if err := tmp.Close(); err == nil {
				_ = os.Chmod(tmpPath, perm)
				if err := replaceFileWithRetry(tmpPath, path, 3); err == nil {
					cleanup = false
					return nil
				}
			}
		} else {
			_ = tmp.Close()
		}
	}
	_ = os.Chmod(path, 0600)
	return os.WriteFile(path, data, perm)
}

func convertLoyalsoldierDomainList(data []byte) ([]byte, error) {
	var domains, domainSuffixes, domainRegexes []string
	seenDomain := map[string]bool{}
	seenSuffix := map[string]bool{}
	seenRegex := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	add := func(items *[]string, seen map[string]bool, value string) {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			return
		}
		seen[value] = true
		*items = append(*items, value)
	}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "full:"):
			add(&domains, seenDomain, strings.TrimPrefix(line, "full:"))
		case strings.HasPrefix(line, "regexp:"):
			add(&domainRegexes, seenRegex, strings.TrimPrefix(line, "regexp:"))
		default:
			add(&domainSuffixes, seenSuffix, line)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	rule := map[string]interface{}{}
	if len(domains) > 0 {
		rule["domain"] = domains
	}
	if len(domainSuffixes) > 0 {
		rule["domain_suffix"] = domainSuffixes
	}
	if len(domainRegexes) > 0 {
		rule["domain_regex"] = domainRegexes
	}
	source := map[string]interface{}{
		"version": 3,
		"rules":   []map[string]interface{}{rule},
	}
	return json.MarshalIndent(source, "", "  ")
}

func convertLoyalsoldierIPList(data []byte) ([]byte, error) {
	var ipCIDRs []string
	seenCIDR := map[string]bool{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		if _, _, err := net.ParseCIDR(line); err == nil {
			if !seenCIDR[line] {
				seenCIDR[line] = true
				ipCIDRs = append(ipCIDRs, line)
			}
		} else if ip := net.ParseIP(line); ip != nil {
			cidr := line + "/32"
			if ip.To4() == nil {
				cidr = line + "/128"
			}
			if !seenCIDR[cidr] {
				seenCIDR[cidr] = true
				ipCIDRs = append(ipCIDRs, cidr)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	rule := map[string]interface{}{}
	if len(ipCIDRs) > 0 {
		rule["ip_cidr"] = ipCIDRs
	}
	source := map[string]interface{}{
		"version": 3,
		"rules":   []map[string]interface{}{rule},
	}
	return json.MarshalIndent(source, "", "  ")
}

func ruleSetDirFromCachePath(cachePath string) string {
	if strings.TrimSpace(cachePath) == "" {
		return filepath.Join("data", "gui", "rules")
	}
	return filepath.Join(filepath.Dir(cachePath), "rules")
}

func ruleSetLocalPath(cachePath string, fileName string) string {
	return filepath.Join(ruleSetDirFromCachePath(cachePath), fileName)
}

func buildRuleSets(settings Settings, cachePath string) []map[string]interface{} {
	defs := rulePresetDefs[settings.RuleSource]
	if len(defs) == 0 {
		return nil
	}
	useCompiled := strings.TrimSpace(cachePath) != ""
	ruleSets := make([]map[string]interface{}, 0, len(defs))
	for _, def := range defs {
		localJSON := ruleSetLocalPath(cachePath, def.FileName)
		if useCompiled {
			srsPath := compiledRuleSetPath(localJSON)
			if info, err := os.Stat(srsPath); err == nil && info.Size() > 0 {
				ruleSets = append(ruleSets, map[string]interface{}{
					"type":   "local",
					"tag":    def.Tag,
					"format": "binary",
					"path":   srsPath,
				})
				continue
			}
		}
		ruleSets = append(ruleSets, map[string]interface{}{
			"type":   "local",
			"tag":    def.Tag,
			"format": "source",
			"path":   localJSON,
		})
	}
	return ruleSets
}

var aiAntiDetectProxyDomainSuffixes = []string{
	// Anthropic / Claude 全系及配套校验、遥测域名（避免 IP/DNS 割裂触发代理识别）
	"anthropic.com",
	"claude.ai",
	"claude.com",
	"clau.de",
	"claudeusercontent.com",
	// OpenAI / ChatGPT / Sora
	"openai.com",
	"chatgpt.com",
	"oaistatic.com",
	"oaiusercontent.com",
	"sora.com",
	// Google / BotGuard / Gstatic / GoogleAPIs / YouTube（防止 Loyalsoldier 直连 gstatic/recaptcha 导致出口 IP 割裂）
	"google.com",
	"gstatic.com",
	"googleapis.com",
	"1e100.net",
	"gvt1.com",
	"gvt2.com",
	"pki.goog",
	"youtube.com",
	"ytimg.com",
	"ggpht.com",
	"googlevideo.com",
	"google-analytics.com",
	"googletagmanager.com",
	"googlesyndication.com",
	"doubleclick.net",
	"gemini.google.com",
	"generativelanguage.googleapis.com",
	"aistudio.google.com",
	"makersuite.google.com",
	"deepmind.com",
	"deepmind.google",
	// 其他主流 AI 与海外社交开发平台
	"x.ai",
	"x.com",
	"twitter.com",
	"twimg.com",
	"grok.com",
	"perplexity.ai",
	"cursor.sh",
	"cursor.com",
	"github.com",
	"githubusercontent.com",
	"githubassets.com",
	"discord.com",
	"discordapp.com",
	"discord.gg",
	"telegram.org",
	"t.me",
	"reddit.com",
	"redd.it",
	"redditstatic.com",
	"facebook.com",
	"fbcdn.net",
	"instagram.com",
	"cdninstagram.com",
	"whatsapp.com",
	"threads.net",
	// TikTok / 字节海外 / 跨境电商全链路（防止 tiktokrow-cdn / lazada / aliexpress 被归入国内直连触发风控）
	"tiktok.com",
	"tiktokv.com",
	"tiktokcdn.com",
	"tiktokcdn-us.com",
	"tiktokcdn-eu.com",
	"tiktokrow-cdn.com",
	"tiktoknewaccount.com",
	"ttwstatic.com",
	"byteoversea.com",
	"ibytedtos.com",
	"ibyteimg.com",
	"sgsnssdk.com",
	"musical.ly",
	"capcut.com",
	"shopee.com",
	"shopee.sg",
	"shopee.tw",
	"shopee.co.th",
	"shopee.co.id",
	"shopee.com.my",
	"shopee.ph",
	"shopee.vn",
	"shopee.com.br",
	"shopeemobile.com",
	"shp.ee",
	"lazada.com",
	"lazada.sg",
	"lazada.co.th",
	"lazada.co.id",
	"lazada.com.my",
	"lazada.com.ph",
	"lazada.vn",
	"aliexpress.com",
	"temu.com",
	"shein.com",
	"amazon.com",
	"amazon.co.jp",
	"amazon.co.uk",
	"amazon.de",
	"ssl-images-amazon.com",
	"shopify.com",
	"myshopify.com",
	"shopifycdn.com",
	"ebay.com",
	"etsy.com",
	// 人机校验、反爬虫指纹、风控评分、身份认证与支付网关（必须与主站保持 100% 同一出口 IP 与同地区 DNS）
	"challenges.cloudflare.com",
	"turnstile.cloudflare.com",
	"recaptcha.net",
	"hcaptcha.com",
	"arkoselabs.com",
	"funcaptcha.com",
	"datadome.co",
	"captcha-delivery.com",
	"kasada.io",
	"perimeterx.net",
	"px-cdn.net",
	"px-cloud.net",
	"pxchk.net",
	"fingerprint.com",
	"fpjs.io",
	"fpnpmcdn.net",
	"openfpcdn.io",
	"sift.com",
	"siftscience.com",
	"online-metrix.net",
	"threatmetrix.com",
	"iovation.com",
	"kount.com",
	"signifyd.com",
	"riskified.com",
	"forter.com",
	"seon.io",
	"castle.io",
	"maxmind.com",
	"intercom.io",
	"intercomcdn.com",
	"sentry.io",
	"stripe.com",
	"stripecdn.com",
	"stripe.network",
	"paypal.com",
	"paypalobjects.com",
	"braintreegateway.com",
	"braintree-api.com",
	"adyen.com",
	"checkout.com",
	"auth0.com",
	"okta.com",
	"clerk.com",
	"clerk.accounts.dev",
	"workos.com",
	"stytch.com",
	"gs-loc.apple.com",
	// IP / DNS / WebRTC / 浏览器指纹与代理伪装检测站（防止 myip.la / ifconfig.cc / checkip.pw 等走直连暴露真实 IP）
	"browserleaks.com",
	"browserleaks.org",
	"browserleaks.net",
	"ipleak.net",
	"dnsleaktest.com",
	"dnsleak.com",
	"whoer.net",
	"whoerip.com",
	"pixelscan.net",
	"iphey.com",
	"scamalytics.com",
	"ping0.cc",
	"ipinfo.io",
	"ipify.org",
	"ip-api.com",
	"ipapi.co",
	"ipapi.is",
	"ipdata.co",
	"ipqualityscore.com",
	"spur.us",
	"proxydetect.live",
	"incolumitas.com",
	"creepjs.com",
	"amiunique.org",
	"coveryourtracks.eff.org",
	"ifconfig.me",
	"ifconfig.co",
	"ifconfig.cc",
	"icanhazip.com",
	"ident.me",
	"myip.com",
	"myip.la",
	"checkip.pw",
	"checkip.amazonaws.com",
	"whatismyipaddress.com",
	"bgp.he.net",
}

func activeProxyInboundTags(settings Settings, proxyMapCount int) []string {
	tags := []string{"mixed-in"}
	if settings.Tun {
		tags = append(tags, "tun-in")
	}
	if settings.ProxyMap && proxyMapCount > 0 {
		for index := 0; index < proxyMapCount; index++ {
			if settings.disabledMapPorts[proxyMapPort(settings, index)] {
				continue
			}
			tags = append(tags, proxyMapInboundTag(index))
		}
	}
	return tags
}

// 同一入口的 STUN 和加密 DNS 拒绝规则共用匹配范围，应用专用模式另加进程限制。
func antiLeakRules(inbounds []string) []map[string]interface{} {
	return []map[string]interface{}{
		{"inbound": inbounds, "protocol": "stun", "action": "reject"},
		{"inbound": inbounds, "port": append([]int{853}, webRTCSTUNBlockPorts...), "action": "reject"},
		{"inbound": inbounds, "domain": slices.Clone(domesticDoHBypassDomains), "action": "reject"},
		{"inbound": inbounds, "ip_cidr": slices.Clone(domesticDoHBypassIPCIDRs), "port": []int{443}, "action": "reject"},
	}
}

func buildRouteRules(settings Settings, nodes []Node, includeRemoteRuleSets bool) []map[string]interface{} {
	return buildRouteRulesForSelected(settings, nodes, Node{}, includeRemoteRuleSets)
}

func buildRouteRulesForSelected(settings Settings, nodes []Node, selected Node, includeRemoteRuleSets bool) []map[string]interface{} {
	rules := []map[string]interface{}{
		{"action": "sniff", "timeout": "300ms"},
		{"port": []int{53}, "action": "hijack-dns"},
		{"protocol": "dns", "action": "hijack-dns"},
	}
	rules = append(rules, buildLocalMetadataBlockRouteRule())
	proxyMapNodes := proxyMapNodesForSettings(nodes, settings)
	// 先处理泄露风险，再允许外部端点、进程或 NTP 直连。
	inbounds := activeProxyInboundTags(settings, len(proxyMapNodes))
	selfPorts := []int{clashAPIPort}
	if settings.MixedPort > 0 && settings.MixedPort != clashAPIPort {
		selfPorts = append(selfPorts, settings.MixedPort)
	}
	rules = append(rules, map[string]interface{}{
		"inbound": inbounds, "ip_cidr": []string{"127.0.0.0/8", "::1/128"}, "port": selfPorts, "action": "reject",
	})
	rules = append(rules, antiLeakRules(inbounds)...)
	var appRules []map[string]interface{}
	if settings.AppProxy {
		appRules = appProxyRouteRules(settings)
	}
	appOnly := appProxyOnlyTun(settings)
	if !nodeSupportsIPv6(selected) {
		v6GuardInbounds := []string{"mixed-in"}
		if settings.Tun {
			v6GuardInbounds = append(v6GuardInbounds, "tun-in")
		}
		rules = append(rules, map[string]interface{}{
			"inbound":       v6GuardInbounds,
			"domain":        slices.Clone(ipv6OnlyProbeDomains),
			"domain_suffix": slices.Clone(ipv6OnlyProbeDomains),
			"action":        "reject",
		})
	}
	if settings.Tun {
		if !nodeSupportsIPv6(selected) {
			rules = append(rules, map[string]interface{}{
				"inbound":    []string{"tun-in"},
				"ip_version": 6,
				"action":     "reject",
			})
		}
		// 浏览器的非标准端口 UDP 不能命中后面的直连规则或借用其他窗口的映射。
		rules = append(rules, map[string]interface{}{
			"inbound":      []string{"tun-in"},
			"network":      "udp",
			"process_name": slices.Clone(webRTCBrowserNames),
			"action":       "reject",
		})
	} else if appOnly {
		for _, appRule := range appRules {
			// 精确路径和目录正则分别匹配，不能合为同一条规则。
			tun := []string{"tun-in"}
			guards := append(antiLeakRules(tun), map[string]interface{}{"inbound": tun, "network": "udp", "port": []int{443}, "action": "reject"})
			if !nodeSupportsIPv6(selected) {
				guards = append(guards,
					map[string]interface{}{"inbound": tun, "ip_version": 6, "action": "reject"},
					map[string]interface{}{"inbound": tun, "domain": slices.Clone(ipv6OnlyProbeDomains), "domain_suffix": slices.Clone(ipv6OnlyProbeDomains), "action": "reject"},
				)
			}
			for _, guard := range guards {
				for _, key := range []string{"process_path", "process_path_regex"} {
					if matcher, ok := appRule[key]; ok {
						guard[key] = matcher
					}
				}
			}
			rules = append(rules, guards...)
		}
	}
	if settings.Tun || appOnly {
		rules = append(rules, buildTunStabilityRouteRules()...)
	}
	if settings.Tun {
		rules = append(rules, map[string]interface{}{
			"inbound": []string{"tun-in"}, "network": "udp", "port": []int{135, 137, 138, 139, 443, 1900, 5353}, "action": "reject",
		})
	}
	rules = append(rules, buildExternalProxyDirectRules(settings)...)
	if settings.ProxyMap {
		for index := range proxyMapNodes {
			if settings.disabledMapPorts[proxyMapPort(settings, index)] {
				continue
			}
			rules = append(rules, map[string]interface{}{
				"inbound":  []string{proxyMapInboundTag(index)},
				"action":   "route",
				"outbound": proxyMapOutboundTag(index),
			})
		}
	}
	rules = append(rules, appRules...)
	if appOnly {
		rules = append(rules, map[string]interface{}{
			"inbound":  []string{"tun-in"},
			"action":   "route",
			"outbound": "direct",
		})
	}
	rules = append(rules,
		map[string]interface{}{"clash_mode": "global", "action": "route", "outbound": "proxy"},
		map[string]interface{}{"clash_mode": "direct", "action": "route", "outbound": "direct"},
	)
	domains, ipCIDRs := parseDirectEntries(settings.DirectDomains)
	if len(domains) > 0 {
		rules = append(rules, map[string]interface{}{
			"domain":        domains,
			"domain_suffix": domains,
			"clash_mode":    "rule",
			"action":        "route",
			"outbound":      "direct",
		})
	}
	if len(ipCIDRs) > 0 {
		rules = append(rules, map[string]interface{}{
			"ip_cidr":    ipCIDRs,
			"clash_mode": "rule",
			"action":     "route",
			"outbound":   "direct",
		})
	}
	systemDirectSuffixes := append([]string{
		"localhost", "local", "lan", "internal", "home.arpa",
		"msftconnecttest.com", "msftncsi.com", "time.windows.com",
	}, windowsUpdateDirectSuffixes...)
	rules = append(rules,
		map[string]interface{}{"ip_is_private": true, "clash_mode": "rule", "action": "route", "outbound": "direct"},
		map[string]interface{}{"domain_suffix": systemDirectSuffixes, "clash_mode": "rule", "action": "route", "outbound": "direct"},
	)
	rules = append(rules, map[string]interface{}{
		"domain_suffix": append([]string(nil), aiAntiDetectProxyDomainSuffixes...),
		"clash_mode":    "rule",
		"action":        "route",
		"outbound":      "proxy",
	})
	if includeRemoteRuleSets {
		if _, ok := rulePresetDefs[settings.RuleSource]; ok {
			rules = append(rules, map[string]interface{}{"rule_set": "loyalsoldier-proxy", "clash_mode": "rule", "action": "route", "outbound": "proxy"})
			rules = append(rules, map[string]interface{}{"rule_set": "loyalsoldier-direct", "clash_mode": "rule", "action": "route", "outbound": "direct"})
			rules = append(rules, map[string]interface{}{"rule_set": "loyalsoldier-china", "clash_mode": "rule", "action": "route", "outbound": "direct"})
		}
	}
	rules = append(rules,
		map[string]interface{}{"domain_suffix": []string{
			"cn", "jd.com", "qq.com", "gtimg.com", "tenpay.com", "360buy.com",
		}, "clash_mode": "rule", "action": "route", "outbound": "direct"},
		map[string]interface{}{"domain_keyword": []string{
			"baidu", "bilibili", "taobao", "tmall", "alicdn", "aliyun",
			"weixin", "wechat", "douyin", "toutiao", "zhihu", "netease",
		}, "clash_mode": "rule", "action": "route", "outbound": "direct"},
	)
	if includeRemoteRuleSets {
		if _, ok := rulePresetDefs[settings.RuleSource]; ok {
			rules = append(rules, map[string]interface{}{"rule_set": "geoip-cn", "clash_mode": "rule", "action": "route", "outbound": "direct"})
		}
	}
	if settings.FakeDNS || settings.Tun {
		rules = sanitizeRulesForFakeDNS(rules)
	}
	return rules
}

const defaultFakeIPRange = "198.18.0.0/15"

var _, defaultFakeIPNet, _ = net.ParseCIDR(defaultFakeIPRange)

func isFakeIPCIDROverlap(cidr string) bool {
	cidr = strings.TrimSpace(cidr)
	if cidr == "" || defaultFakeIPNet == nil {
		return false
	}
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		parsedIP := net.ParseIP(cidr)
		if parsedIP != nil {
			return defaultFakeIPNet.Contains(parsedIP)
		}
		return false
	}
	if ones, _ := ipNet.Mask.Size(); ones == 0 {
		return false
	}
	return defaultFakeIPNet.Contains(ip) || ipNet.Contains(defaultFakeIPNet.IP)
}

func sanitizeRulesForFakeDNS(rules []map[string]interface{}) []map[string]interface{} {
	sanitized := make([]map[string]interface{}, 0, len(rules))
	for _, rule := range rules {
		action, _ := rule["action"].(string)
		outbound, _ := rule["outbound"].(string)
		isBlock := action == "reject" || outbound == "block"
		if !isBlock {
			sanitized = append(sanitized, rule)
			continue
		}

		modifiedRule := make(map[string]interface{}, len(rule))
		for k, v := range rule {
			modifiedRule[k] = v
		}

		dropped := false
		if cidrRaw, ok := modifiedRule["ip_cidr"]; ok {
			cidrs := configStringValues(cidrRaw)
			clean := make([]string, 0, len(cidrs))
			for _, c := range cidrs {
				if !isFakeIPCIDROverlap(c) {
					clean = append(clean, c)
				}
			}
			if len(clean) == 0 {
				dropped = true
			} else {
				modifiedRule["ip_cidr"] = clean
			}
		}

		if srcRaw, ok := modifiedRule["source_ip_cidr"]; ok && !dropped {
			cidrs := configStringValues(srcRaw)
			clean := make([]string, 0, len(cidrs))
			for _, c := range cidrs {
				if !isFakeIPCIDROverlap(c) {
					clean = append(clean, c)
				}
			}
			if len(clean) == 0 {
				dropped = true
			} else {
				modifiedRule["source_ip_cidr"] = clean
			}
		}

		if !dropped {
			sanitized = append(sanitized, modifiedRule)
		}
	}
	return sanitized
}

func validateGeneratedConfig(config map[string]interface{}, settings Settings) error {
	fakeDNSEnabled := settings.FakeDNS || settings.Tun || isConfigFakeDNSEnabled(config)
	if !fakeDNSEnabled {
		return nil
	}

	route, ok := config["route"].(map[string]interface{})
	if !ok {
		return nil
	}
	rules, ok := route["rules"].([]map[string]interface{})
	if !ok {
		return nil
	}

	for idx, rule := range rules {
		action, _ := rule["action"].(string)
		outbound, _ := rule["outbound"].(string)
		isBlockRule := action == "reject" || outbound == "block"
		if !isBlockRule {
			continue
		}

		for _, cidr := range configStringValues(rule["ip_cidr"]) {
			if isFakeIPCIDROverlap(cidr) {
				return fmt.Errorf("配置校验失败：FakeDNS 开启时不得存在拦截 FakeIP 的 block 规则 (rule #%d, ip_cidr: %s)", idx, cidr)
			}
		}

		for _, cidr := range configStringValues(rule["source_ip_cidr"]) {
			if isFakeIPCIDROverlap(cidr) {
				return fmt.Errorf("配置校验失败：FakeDNS 开启时不得存在拦截 FakeIP 源地址的 block 规则 (rule #%d, source_ip_cidr: %s)", idx, cidr)
			}
		}
	}
	return nil
}

func isConfigFakeDNSEnabled(config map[string]interface{}) bool {
	dns, ok := config["dns"].(map[string]interface{})
	if !ok {
		return false
	}
	servers, ok := dns["servers"].([]map[string]interface{})
	if !ok {
		return false
	}
	for _, s := range servers {
		if s["type"] == "fakeip" || s["tag"] == "fakeip" {
			return true
		}
	}
	return false
}

func buildLocalMetadataBlockRouteRule() map[string]interface{} {
	return map[string]interface{}{
		"ip_cidr": append([]string(nil), localMetadataIPCIDRs...),
		"action":  "reject",
	}
}

func buildTunStabilityRouteRules() []map[string]interface{} {
	return []map[string]interface{}{
		{
			"inbound":            []string{"tun-in"},
			"process_path_regex": tunBypassProcessPathRegex(),
			"action":             "route",
			"outbound":           "direct",
		},
		{
			"inbound":      []string{"tun-in"},
			"process_name": tunBypassProcessNames(),
			"action":       "route",
			"outbound":     "direct",
		},
		{
			"inbound":  []string{"tun-in"},
			"network":  "udp",
			"port":     []int{123},
			"action":   "route",
			"outbound": "direct",
		},
		{
			"inbound": []string{"tun-in"},
			"ip_cidr": append([]string(nil), tunBlockIPCIDRs...),
			"action":  "reject",
		},
		{
			"inbound":        []string{"tun-in"},
			"source_ip_cidr": append([]string(nil), tunBlockIPCIDRs...),
			"action":         "reject",
		},
	}
}

func tunBypassProcessPathRegex() []string {
	regexes := []string{
		`(?i)\\bin\\sing-box\.exe$`,
		`(?i)\\system32\\ping\.exe$`,
		`(?i)\\SanTian-Singbox(\.exe)?$`,
		`(?i)\\SanTian-Singbox-dev(\.exe)?$`,
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		quoted := regexp.QuoteMeta(exe)
		pattern := "(?i)^" + quoted + "$"
		if !stringSliceContains(regexes, pattern) {
			regexes = append(regexes, pattern)
		}
	}
	return regexes
}

func tunBypassProcessNames() []string {
	names := []string{
		"sing-box.exe",
		"sing-box",
		"ping.exe",
		"ping",
		"SanTian-Singbox.exe",
		"SanTian-Singbox",
		"SanTian-Singbox-dev.exe",
		"SanTian-Singbox-dev",
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		base := filepath.Base(exe)
		if base != "" && !stringSliceContains(names, base) {
			names = append(names, base)
		}
		noExt := strings.TrimSuffix(base, filepath.Ext(base))
		if noExt != "" && !stringSliceContains(names, noExt) {
			names = append(names, noExt)
		}
	}
	return names
}

// appProxyRouteRules returns separate route rules for exact process_path and process_path_regex.
// sing-box evaluates multiple matchers inside a single route rule as logical AND, so mixing
// process_path and process_path_regex in the same rule would prevent either folder or child-process
// targets from matching.
func appProxyRouteRules(settings Settings) []map[string]interface{} {
	paths := make([]string, 0, len(settings.AppProxyTargets))
	folderRegex := make([]string, 0)
	seen := map[string]bool{}
	seenRegex := map[string]bool{}
	add := func(path string) {
		path = normalizeAppProxyPath(path)
		if path == "" {
			return
		}
		key := strings.ToLower(path)
		if seen[key] {
			return
		}
		seen[key] = true
		paths = append(paths, path)
	}
	addRegex := func(pattern string) {
		if pattern == "" {
			return
		}
		key := strings.ToLower(pattern)
		if seenRegex[key] {
			return
		}
		seenRegex[key] = true
		folderRegex = append(folderRegex, pattern)
	}
	for _, target := range settings.AppProxyTargets {
		if target.Enabled && target.Type == "folder" {
			if pattern := appProxyFolderRegex(target.Path); pattern != "" {
				addRegex(pattern)
			}
		}
	}
	for _, target := range settings.AppProxyTargets {
		if target.Enabled && target.Type == "app" {
			add(target.Path)
			if appPath := normalizeAppProxyPath(target.Path); appPath != "" {
				if dir := filepath.Dir(appPath); isDedicatedAppInstallDir(dir) {
					addRegex(appProxyFolderRegex(dir))
				}
			}
		}
	}
	if len(paths) == 0 && len(folderRegex) == 0 {
		return nil
	}
	result := make([]map[string]interface{}, 0, 2)
	if len(paths) > 0 {
		result = append(result, map[string]interface{}{
			"inbound":      []string{"tun-in"},
			"action":       "route",
			"outbound":     "proxy",
			"process_path": paths,
		})
	}
	if len(folderRegex) > 0 {
		result = append(result, map[string]interface{}{
			"inbound":            []string{"tun-in"},
			"action":             "route",
			"outbound":           "proxy",
			"process_path_regex": folderRegex,
		})
	}
	return result
}

func isDedicatedAppInstallDir(dir string) bool {
	dir = strings.TrimSpace(dir)
	if dir == "" || dir == "." {
		return false
	}
	clean := filepath.Clean(strings.TrimRight(dir, `\/`))
	if clean == "" || clean == "." {
		return false
	}
	// Drive roots like "C:" or "/" or "C:\"
	if len(clean) <= 3 && (strings.HasSuffix(clean, ":") || clean == `\` || clean == "/") {
		return false
	}
	if filepath.Dir(clean) == clean {
		return false
	}
	base := strings.ToLower(filepath.Base(clean))
	switch base {
	case "windows", "system32", "syswow64",
		"program files", "program files (x86)", "programdata",
		"users", "desktop", "downloads", "documents",
		"temp", "tmp", "appdata", "local", "roaming", "locallow":
		return false
	}
	// Do not auto-expand a user profile root (e.g. C:\Users\Alice)
	if strings.EqualFold(filepath.Base(filepath.Dir(clean)), "users") {
		return false
	}
	return true
}

func appProxyFolderRegex(folder string) string {
	folder = normalizeAppProxyPath(folder)
	if folder == "" {
		return ""
	}
	prefix := regexp.QuoteMeta(strings.TrimRight(folder, `\/`) + string(os.PathSeparator))
	return "(?i)^" + prefix + ".*\\.exe$"
}

func nodeOutboundTag(node Node) string {
	return strings.TrimSpace(node.ID)
}

func clashMode(mode string) string {
	if mode == "global" {
		return "global"
	}
	return "rule"
}

func proxyMapPort(settings Settings, index int) int {
	return settings.ProxyMapStartPort + index
}

func proxyMapInboundTag(index int) string {
	return fmt.Sprintf("proxy-map-in-%d", index+1)
}

func proxyMapOutboundTag(index int) string {
	return fmt.Sprintf("proxy-map-out-%d", index+1)
}

func proxyMapDNSTag(index int) string {
	return fmt.Sprintf("proxy-map-dns-%d", index+1)
}

func isPlainProxyOutbound(outbound map[string]interface{}) bool {
	if outbound == nil {
		return false
	}
	typ, _ := outbound["type"].(string)
	if typ != "socks" && typ != "http" {
		return false
	}
	if tlsMap, ok := outbound["tls"].(map[string]interface{}); ok {
		if enabled, _ := tlsMap["enabled"].(bool); enabled {
			return false
		}
	}
	return true
}

func proxyMapNodesForSettings(nodes []Node, settings Settings) []Node {
	groupSet := proxyMapGroupIDSet(settings)
	if len(groupSet) == 0 {
		return nodes
	}
	filtered := make([]Node, 0, len(nodes))
	for _, node := range nodes {
		if groupSet[normalizeGroupID(node.GroupID)] {
			filtered = append(filtered, node)
		}
	}
	return filtered
}

func normalizeProxyMapGroupIDs(ids []string, legacyID string) []string {
	result := make([]string, 0, len(ids)+1)
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		result = append(result, id)
	}
	legacyID = strings.TrimSpace(legacyID)
	if legacyID != "" && !seen[legacyID] {
		result = append(result, legacyID)
	}
	return result
}

func proxyMapGroupIDSet(settings Settings) map[string]bool {
	ids := normalizeProxyMapGroupIDs(settings.ProxyMapGroupIDs, settings.ProxyMapGroupID)
	result := make(map[string]bool, len(ids))
	for _, id := range ids {
		result[id] = true
	}
	return result
}

func validateProxyMapSettings(settings Settings, nodeCount int) error {
	if !settings.ProxyMap {
		return nil
	}
	if settings.ProxyMapStartPort < 1024 || settings.ProxyMapStartPort > 65535 {
		return fmt.Errorf("代理映射起始端口 %d 无效，范围必须是 1024-65535", settings.ProxyMapStartPort)
	}
	if nodeCount == 0 {
		return nil
	}
	lastPort := settings.ProxyMapStartPort + nodeCount - 1
	if lastPort > 65535 {
		return fmt.Errorf("代理映射端口范围 %d-%d 超出 65535，请调低起始端口或减少节点数量", settings.ProxyMapStartPort, lastPort)
	}
	if settings.MixedPort >= settings.ProxyMapStartPort && settings.MixedPort <= lastPort {
		return fmt.Errorf("代理映射端口范围 %d-%d 与本地端口 %d 冲突", settings.ProxyMapStartPort, lastPort, settings.MixedPort)
	}
	if clashAPIPort >= settings.ProxyMapStartPort && clashAPIPort <= lastPort {
		return fmt.Errorf("代理映射端口范围 %d-%d 与内核控制端口 %d 冲突", settings.ProxyMapStartPort, lastPort, clashAPIPort)
	}
	return nil
}

func defaultAutoDNSPlan() autoDNSPlan {
	primary := directDNSFallbackCandidates[0]
	return autoDNSPlan{
		Direct:       dnsProbeCandidate{Type: directDNSTypeForRuntime(primary), Server: primary},
		BackupServer: directDNSFallbackCandidates[1],
		Remote:       remoteDNSCandidates[0],
		DirectSource: "default",
	}
}

func normalizeAutoDNSPlan(plan autoDNSPlan) autoDNSPlan {
	if plan.Direct.Type == "" || plan.Direct.Server == "" {
		primary := directDNSFallbackCandidates[0]
		plan.Direct = dnsProbeCandidate{Type: directDNSTypeForRuntime(primary), Server: primary}
		if plan.DirectSource == "" {
			plan.DirectSource = "default"
		}
	}
	if plan.Remote.Type == "" || plan.Remote.Server == "" {
		plan.Remote = remoteDNSCandidates[0]
	}
	if plan.DirectSource == "" {
		plan.DirectSource = "default"
	}
	return plan
}

func buildDNSConfig(settings Settings, final string, dnsPlan autoDNSPlan, includeRemoteRuleSets bool, nodes []Node) map[string]interface{} {
	return buildDNSConfigForSelected(settings, final, dnsPlan, includeRemoteRuleSets, nodes, Node{})
}

func unsupportedDNSFallback(err error) bool {
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "route.default_domain_resolver") && strings.Contains(msg, `unknown field "timeout"`) {
		return true
	}
	return strings.Contains(msg, "dns.rules[") && (strings.Contains(msg, "evaluate") ||
		strings.Contains(msg, "match_response") || strings.Contains(msg, `unknown field "timeout"`) ||
		strings.Contains(msg, `unknown field "remove_client_subnet"`))
}

func (plan autoDNSPlan) dialResolver() map[string]interface{} {
	return plan.dialResolverForSelected(Node{})
}

func (plan autoDNSPlan) dialResolverForSelected(selected Node) map[string]interface{} {
	// 节点引导与直连拨号不经过入站 DNS 规则；非 IPv6 节点使用 ipv4_only，砍掉无意义的 exchange6 (AAAA) 双倍请求。
	strategy := "ipv4_only"
	if nodeSupportsIPv6(selected) {
		strategy = "prefer_ipv4"
	}
	resolver := map[string]interface{}{"server": "direct-dns", "strategy": strategy}
	if !plan.legacyDNS {
		resolver["timeout"] = "2500ms"
	}
	return resolver
}

func (plan autoDNSPlan) requestBackup(settings Settings) string {
	if !effectiveTun(settings) || plan.legacyDNS || (plan.Direct.Type != "udp" && plan.Direct.Type != "https") || plan.BackupServer == plan.Direct.Server {
		return ""
	}
	return plan.BackupServer
}

func buildDNSConfigForSelected(settings Settings, final string, dnsPlan autoDNSPlan, includeRemoteRuleSets bool, nodes []Node, selected Node) map[string]interface{} {
	dnsPlan = normalizeAutoDNSPlan(dnsPlan)
	dnsFinal := "remote"
	if !includeRemoteRuleSets {
		if effectiveTun(settings) {
			dnsFinal = "direct-dns"
		} else {
			dnsFinal = "local"
		}
	}
	strategy := "prefer_ipv4"
	if settings.Tun {
		strategy = "ipv4_only"
		settings.FakeDNS = true
	} else if settings.FakeDNS {
		strategy = "ipv4_only"
	}
	intranetServer := strings.TrimSpace(dnsPlan.IntranetServer)
	hasDedicatedIntranetDNS := false
	if intranetServer != "" && intranetServer != dnsPlan.Direct.Server {
		if ip := net.ParseIP(intranetServer); ip != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
			hasDedicatedIntranetDNS = true
		}
	}
	directIsPrivate := false
	if ip := net.ParseIP(dnsPlan.Direct.Server); ip != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		directIsPrivate = true
	}

	servers := []map[string]interface{}{
		{"tag": "local", "type": "local"},
		{"tag": "direct-dns", "type": dnsPlan.Direct.Type, "server": dnsPlan.Direct.Server},
	}
	if hasDedicatedIntranetDNS {
		servers = append(servers, map[string]interface{}{"tag": "intranet-dns", "type": "udp", "server": intranetServer})
	}
	if dnsFinal == "remote" {
		servers = append(servers, map[string]interface{}{"tag": "remote", "type": dnsPlan.Remote.Type, "server": dnsPlan.Remote.Server, "detour": final})
	}
	if settings.FakeDNS {
		servers = append(servers, map[string]interface{}{
			"tag":         "fakeip",
			"type":        "fakeip",
			"inet4_range": "198.18.0.0/15",
		})
	}

	dnsRules := []map[string]interface{}{}
	if !dnsPlan.legacyDNS {
		dnsRules = append(dnsRules, map[string]interface{}{"action": "route-options", "remove_client_subnet": true})
	}
	// 单标签主机名、私网反查和虚拟地址反查都不能送往公网解析器。
	privateNames := map[string]interface{}{
		"domain":        []string{"localhost"},
		"domain_suffix": slices.Clone(intranetDomainSuffixes),
		"domain_regex": []string{
			`^[^.]+\.?$`,
			`(^|\.)(10|127|168\.192|254\.169|(1[6-9]|2[0-9]|3[01])\.172)\.in-addr\.arpa\.?$`,
			`(^|\.)([cd]\.f|[89ab]\.e\.f)\.ip6\.arpa\.?$`,
		},
		"action": "predefined", "rcode": "NXDOMAIN",
	}
	if settings.FakeDNS {
		dnsRules = append(dnsRules, map[string]interface{}{
			"domain_suffix": []string{"18.198.in-addr.arpa", "19.198.in-addr.arpa"},
			"action":        "predefined", "rcode": "NXDOMAIN",
		})
	}
	if settings.ProxyMap {
		proxyMapNodes := proxyMapNodesForSettings(nodes, settings)
		var mapInbounds []string
		mapRulesStart := len(dnsRules)
		for index := range proxyMapNodes {
			if settings.disabledMapPorts[proxyMapPort(settings, index)] {
				continue
			}
			dnsTag := proxyMapDNSTag(index)
			mapInbounds = append(mapInbounds, proxyMapInboundTag(index))
			servers = append(servers, map[string]interface{}{
				"tag":    dnsTag,
				"type":   dnsPlan.Remote.Type,
				"server": dnsPlan.Remote.Server,
				"detour": proxyMapOutboundTag(index),
			})
			dnsRules = append(dnsRules, map[string]interface{}{
				"inbound": []string{proxyMapInboundTag(index)},
				"action":  "route",
				"server":  dnsTag,
			})
		}
		if len(mapInbounds) > 0 {
			// 映射入口对内网名本地否定，不交给映射节点，也不借用本机网关。
			guard := maps.Clone(privateNames)
			guard["inbound"] = mapInbounds
			dnsRules = slices.Insert(dnsRules, mapRulesStart, guard)
		}
	}

	if settings.FakeDNS {
		if settings.Tun {
			if !nodeSupportsIPv6(selected) {
				dnsRules = append(dnsRules,
					map[string]interface{}{
						"inbound":    []string{"tun-in"},
						"query_type": []string{"AAAA"},
						"action":     "predefined",
						"rcode":      "NOERROR",
					},
					map[string]interface{}{
						"inbound":       []string{"tun-in"},
						"domain":        slices.Clone(ipv6OnlyProbeDomains),
						"domain_suffix": slices.Clone(ipv6OnlyProbeDomains),
						"action":        "predefined",
						"rcode":         "NOERROR",
					},
				)
			}
		} else {
			dnsRules = append(dnsRules, map[string]interface{}{
				"query_type": []string{"AAAA"},
				"action":     "predefined",
				"rcode":      "NOERROR",
			})
			if !nodeSupportsIPv6(selected) {
				dnsRules = append(dnsRules, map[string]interface{}{
					"domain":        slices.Clone(ipv6OnlyProbeDomains),
					"domain_suffix": slices.Clone(ipv6OnlyProbeDomains),
					"action":        "predefined",
					"rcode":         "NOERROR",
				})
			}
		}
		dnsRules = append(dnsRules, map[string]interface{}{
			"query_type": []string{"HTTPS", "SVCB"},
			"action":     "reject",
		})
	}

	// 严格隔离纯内网/本地保留后缀（.lan / .local / .internal / .home.arpa / localhost）：
	// 1. 若存在物理私网网关 DNS（intranet-dns 或私网 direct-dns），仅走私网 DNS 解析；
	// 2. 若当前 direct-dns 已切至公共 DNS（如 223.5.5.5）且无可用私网 DNS，直接本地返回 NXDOMAIN（localhost 返回 127.0.0.1），100% 杜绝内网主机名泄露到公网 DNS。
	privateLANServer := ""
	if hasDedicatedIntranetDNS {
		privateLANServer = "intranet-dns"
	} else if directIsPrivate {
		privateLANServer = "direct-dns"
	}
	addPrivateDNS := func(rule map[string]interface{}) {
		if privateLANServer == "" {
			rule["action"], rule["rcode"] = "predefined", "NXDOMAIN"
		} else {
			delete(rule, "rcode")
			rule["action"], rule["server"] = "route", privateLANServer
			if !dnsPlan.legacyDNS {
				rule["timeout"] = "1500ms"
			}
		}
		dnsRules = append(dnsRules, rule)
	}
	if privateLANServer == "" {
		dnsRules = append(dnsRules, map[string]interface{}{
			"domain": []string{"localhost"}, "query_type": []string{"A"},
			"action": "predefined", "rcode": "NOERROR", "answer": []string{"localhost. IN A 127.0.0.1"},
		})
	}
	addPrivateDNS(privateNames)
	directDNSServer := "local"
	if effectiveTun(settings) {
		directDNSServer = "direct-dns"
	}
	dnsRules = append(dnsRules, map[string]interface{}{"clash_mode": "direct", "action": "route", "server": directDNSServer})

	bootstrapDomains := extractNodeServerDomains(nodes)
	bootstrapSeen := make(map[string]bool, len(bootstrapDomains)+4)
	for _, d := range bootstrapDomains {
		bootstrapSeen[d] = true
	}
	for _, endpoint := range normalizeExternalProxyEndpoints(settings.ExternalProxyEndpoints) {
		if !endpoint.Enabled || net.ParseIP(endpoint.Host) != nil {
			continue
		}
		if !bootstrapSeen[endpoint.Host] {
			bootstrapSeen[endpoint.Host] = true
			bootstrapDomains = append(bootstrapDomains, endpoint.Host)
		}
	}
	// 内网引导域名已由前面的单标签和保留后缀规则覆盖。
	if _, publicBootstrap := splitIntranetOnlyDomains(bootstrapDomains); len(publicBootstrap) > 0 {
		bootstrapRule := map[string]interface{}{"domain": publicBootstrap, "action": "route", "server": "direct-dns"}
		if !dnsPlan.legacyDNS {
			bootstrapRule["timeout"] = "2500ms"
		}
		dnsRules = append(dnsRules, bootstrapRule)
	}

	if directDomains, _ := parseDirectEntries(settings.DirectDomains); len(directDomains) > 0 {
		intranetCustom, otherCustom := splitIntranetOnlyDomains(directDomains)
		if len(intranetCustom) > 0 {
			addPrivateDNS(map[string]interface{}{"domain": intranetCustom, "domain_suffix": intranetCustom, "clash_mode": "rule"})
		}
		if len(otherCustom) > 0 {
			customServer := "direct-dns"
			if hasDedicatedIntranetDNS {
				customServer = "intranet-dns"
			}
			directRule := map[string]interface{}{
				"domain":        otherCustom,
				"domain_suffix": otherCustom,
				"clash_mode":    "rule",
				"action":        "route",
				"server":        customServer,
			}
			if !dnsPlan.legacyDNS {
				directRule["timeout"] = "2500ms"
			}
			dnsRules = append(dnsRules, directRule)
		}
	}

	if settings.FakeDNS {
		fakeAIRule := map[string]interface{}{
			"domain_suffix": append([]string(nil), aiAntiDetectProxyDomainSuffixes...),
			"query_type":    []string{"A", "AAAA"},
			"clash_mode":    "rule",
			"action":        "route",
			"server":        "fakeip",
		}
		if settings.Tun {
			fakeAIRule["inbound"] = []string{"tun-in"}
		}
		dnsRules = append(dnsRules, fakeAIRule)
	}
	if dnsFinal == "remote" && (!settings.FakeDNS || settings.Tun) {
		dnsRules = append(dnsRules, map[string]interface{}{
			"domain_suffix": append([]string(nil), aiAntiDetectProxyDomainSuffixes...),
			"clash_mode":    "rule",
			"action":        "route",
			"server":        "remote",
		})
	}

	// 只给明确命中公网直连规则的 TUN 查询增加备用解析；自定义直连、内网和节点引导域名不外发。
	fallback := dnsPlan.requestBackup(settings)
	if fallback != "" {
		backupType := directDNSTypeForRuntime(fallback)
		if dnsPlan.Direct.Type == "udp" && isDomesticPublicDoHIP(dnsPlan.Direct.Server) {
			backupType = "udp"
		}
		servers = append(servers, map[string]interface{}{"tag": "direct-backup", "type": backupType, "server": fallback})
	}
	addPublicDirectDNS := func(key string, value interface{}) {
		rule := map[string]interface{}{key: value, "clash_mode": "rule", "action": "route", "server": "direct-dns"}
		if !dnsPlan.legacyDNS {
			rule["timeout"] = "2500ms"
		}
		if fallback != "" {
			primary := maps.Clone(rule)
			primary["inbound"], primary["query_type"] = []string{"tun-in"}, []string{"A", "AAAA"}
			primary["action"], primary["timeout"] = "evaluate", "750ms"
			// 只有主 DNS 给出正常 NOERROR 响应时才结束评估；超时、SERVFAIL 或被运营商透明缓存劫持的错误 NXDOMAIN 继续由备用 DNS 兜底核验。
			dnsRules = append(dnsRules, primary, map[string]interface{}{
				"inbound":        []string{"tun-in"},
				"query_type":     []string{"A", "AAAA"},
				"match_response": true,
				"response_rcode": "NOERROR",
				"action":         "respond",
			})
			backup := maps.Clone(primary)
			backup["action"], backup["server"], backup["timeout"] = "route", "direct-backup", "950ms"
			dnsRules = append(dnsRules, backup)
		}
		dnsRules = append(dnsRules, rule)
	}
	// NTP 走 domain_suffix（覆盖 0.cn.pool.ntp.org / uk.pool.ntp.org 等子域），规则模式下具备主备回退，全局模式下亦直连解析不落入 FakeIP。
	addPublicDirectDNS("domain_suffix", slices.Clone(ntpDirectDomainSuffixes))
	ntpGlobalRule := map[string]interface{}{
		"domain_suffix": slices.Clone(ntpDirectDomainSuffixes),
		"clash_mode":    "global",
		"action":        "route",
		"server":        "direct-dns",
	}
	if !dnsPlan.legacyDNS {
		ntpGlobalRule["timeout"] = "2500ms"
	}
	dnsRules = append(dnsRules, ntpGlobalRule)
	addPublicDirectDNS("domain_suffix", append([]string{"msftconnecttest.com", "msftncsi.com"}, windowsUpdateDirectSuffixes...))
	if includeRemoteRuleSets {
		if _, ok := rulePresetDefs[settings.RuleSource]; ok {
			if settings.FakeDNS {
				fakeProxyRule := map[string]interface{}{
					"rule_set":   "loyalsoldier-proxy",
					"query_type": []string{"A", "AAAA"},
					"clash_mode": "rule",
					"action":     "route",
					"server":     "fakeip",
				}
				if settings.Tun {
					fakeProxyRule["inbound"] = []string{"tun-in"}
				}
				dnsRules = append(dnsRules, fakeProxyRule)
				if dnsFinal == "remote" && settings.Tun {
					dnsRules = append(dnsRules, map[string]interface{}{
						"rule_set":   "loyalsoldier-proxy",
						"clash_mode": "rule",
						"action":     "route",
						"server":     "remote",
					})
				}
			} else {
				dnsRules = append(dnsRules, map[string]interface{}{"rule_set": "loyalsoldier-proxy", "clash_mode": "rule", "action": "route", "server": "remote"})
			}
			addPublicDirectDNS("rule_set", "loyalsoldier-direct")
			addPublicDirectDNS("rule_set", "loyalsoldier-china")
		}
	}

	addPublicDirectDNS("domain_suffix", []string{"cn", "jd.com", "qq.com", "gtimg.com", "tenpay.com", "360buy.com"})
	addPublicDirectDNS("domain_keyword", []string{
		"baidu", "bilibili", "taobao", "tmall", "alicdn", "aliyun",
		"weixin", "wechat", "douyin", "toutiao", "zhihu", "netease",
	})

	if settings.FakeDNS {
		fakeIPRule := map[string]interface{}{"query_type": []string{"A", "AAAA"}, "action": "route", "server": "fakeip"}
		if settings.Tun {
			fakeIPRule["inbound"] = []string{"tun-in"}
		}
		dnsRules = append(dnsRules, fakeIPRule)
	}
	return map[string]interface{}{
		"servers":  servers,
		"rules":    dnsRules,
		"final":    dnsFinal,
		"strategy": strategy,
	}
}

var ntpDirectDomainSuffixes = []string{"time.windows.com", "time.apple.com", "ntp.aliyun.com", "ntp.tencent.com", "pool.ntp.org"}

// 仅保留纯 Windows 系统底层后台更新与根证书静态补丁域名直连，不触碰 Apple ID / 商店区域接口 / 办公与海外业务流量。
var windowsUpdateDirectSuffixes = []string{
	"ctldl.windowsupdate.com",
	"download.windowsupdate.com",
	"do.dsp.mp.microsoft.com",
	"delivery.mp.microsoft.com",
	"dl.ws.microsoft.com",
}

// 纯 IPv6 连通性与人机探测域名（真实权威 DNS 仅含 AAAA、无 A 记录）：
// 当所选节点不支持 IPv6 时，禁止 FakeIP 为其伪造 198.18.x.x 假 IPv4 地址，并拦截直通代理请求，防止误撞纯 IPv4 住宅 SOCKS5 引发服务端熔断。
var ipv6OnlyProbeDomains = []string{
	"ipv6.msftconnecttest.com",
	"ipv6.msftncsi.com",
	"brunhild.challenges.cloudflare.com",
	"ipv6.google.com",
	"api6.ipify.org",
	"ipv6.icanhazip.com",
	"v6.ident.me",
	"ipv6.whatismyip.akamai.com",
}

var intranetDomainSuffixes = []string{"localhost", "local", "lan", "internal", "home.arpa", "corp", "intra", "intranet"}

func isIntranetOnlyDomain(raw string) bool {
	d := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "."))
	if d == "" {
		return false
	}
	if !strings.Contains(d, ".") {
		return true
	}
	for _, suffix := range intranetDomainSuffixes {
		if d == suffix || strings.HasSuffix(d, "."+suffix) {
			return true
		}
	}
	return false
}

func splitIntranetOnlyDomains(domains []string) (intranet []string, public []string) {
	for _, d := range domains {
		if isIntranetOnlyDomain(d) {
			intranet = append(intranet, d)
		} else {
			public = append(public, d)
		}
	}
	return intranet, public
}

func extractNodeServerDomains(nodes []Node) []string {
	seen := make(map[string]struct{})
	var domains []string
	for _, n := range nodes {
		for _, raw := range []string{n.Address, stringFromAny(n.Outbound["server"])} {
			addr := strings.TrimSpace(raw)
			if addr == "" {
				continue
			}
			if host, _, err := net.SplitHostPort(addr); err == nil {
				addr = host
			}
			addr = strings.Trim(addr, "[]")
			if net.ParseIP(addr) != nil {
				continue
			}
			addr = strings.ToLower(addr)
			if _, ok := seen[addr]; !ok {
				seen[addr] = struct{}{}
				domains = append(domains, addr)
			}
		}
	}
	return domains
}

func extractNodeServerIPs(nodes []Node) []string {
	seen := make(map[string]struct{})
	var ips []string
	for _, n := range nodes {
		for _, raw := range []string{n.Address, stringFromAny(n.Outbound["server"])} {
			addr := strings.TrimSpace(raw)
			if addr == "" {
				continue
			}
			if host, _, err := net.SplitHostPort(addr); err == nil {
				addr = host
			}
			addr = strings.Trim(addr, "[]")
			parsed := net.ParseIP(addr)
			if parsed == nil {
				continue
			}
			var cidr string
			if parsed.To4() != nil {
				cidr = addr + "/32"
			} else {
				cidr = addr + "/128"
			}
			if _, ok := seen[cidr]; !ok {
				seen[cidr] = struct{}{}
				ips = append(ips, cidr)
			}
		}
	}
	return ips
}

func normalizeDirectDomainItem(item string) string {
	item = strings.TrimSpace(strings.ToLower(item))
	if item == "" {
		return ""
	}
	item = strings.TrimPrefix(item, "http://")
	item = strings.TrimPrefix(item, "https://")

	// IPv6 bracketed format: [::1]:8080 or [::1]
	if strings.HasPrefix(item, "[") {
		if end := strings.Index(item, "]"); end > 0 {
			v6 := item[1:end]
			if ip := net.ParseIP(v6); ip != nil {
				return ip.String()
			}
		}
	}

	// CIDR format: 192.168.1.0/24 or 2001:db8::/32
	if strings.Contains(item, "/") {
		if _, ipNet, err := net.ParseCIDR(item); err == nil {
			return ipNet.String()
		}
		// If not a valid CIDR, strip path/query
		if i := strings.IndexAny(item, "/?#"); i >= 0 {
			item = item[:i]
		}
	} else if i := strings.IndexAny(item, "?#"); i >= 0 {
		item = item[:i]
	}

	// Single colon host:port or ip:port (avoid splitting IPv6 addresses with multiple colons)
	if strings.Count(item, ":") == 1 {
		if host, _, err := net.SplitHostPort(item); err == nil {
			item = host
		}
	}

	item = strings.TrimPrefix(item, "*.")
	item = strings.TrimPrefix(item, ".")
	item = strings.TrimSuffix(item, ".")

	if item == "" {
		return ""
	}

	// Validate as IP
	if ip := net.ParseIP(item); ip != nil {
		return ip.String()
	}

	// Validate as CIDR
	if _, ipNet, err := net.ParseCIDR(item); err == nil {
		return ipNet.String()
	}

	// Localhost
	if item == "localhost" {
		return item
	}

	// Validate as domain
	if len(item) <= 253 && !strings.Contains(item, "..") && strings.Contains(item, ".") {
		valid := true
		for _, part := range strings.Split(item, ".") {
			if part == "" || len(part) > 63 {
				valid = false
				break
			}
			for i, r := range part {
				if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_' {
					valid = false
					break
				}
				if (i == 0 || i == len(part)-1) && (r == '-' || r == '_') {
					valid = false
					break
				}
			}
			if !valid {
				break
			}
		}
		if valid {
			return item
		}
	}

	return ""
}

func normalizeDirectDomains(input string) []string {
	fields := strings.FieldsFunc(input, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';' || r == ' ' || r == '\t'
	})
	results := make([]string, 0, len(fields))
	seen := map[string]bool{}
	for _, raw := range fields {
		norm := normalizeDirectDomainItem(raw)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		results = append(results, norm)
	}
	return results
}

func parseDirectEntries(input string) (domains []string, ipCIDRs []string) {
	items := normalizeDirectDomains(input)
	domainSeen := map[string]bool{}
	cidrSeen := map[string]bool{}

	for _, item := range items {
		if _, ipNet, err := net.ParseCIDR(item); err == nil {
			cidr := ipNet.String()
			if !cidrSeen[cidr] {
				cidrSeen[cidr] = true
				ipCIDRs = append(ipCIDRs, cidr)
			}
			continue
		}
		if ip := net.ParseIP(item); ip != nil {
			var cidr string
			if ip.To4() != nil {
				cidr = ip.String() + "/32"
			} else {
				cidr = ip.String() + "/128"
			}
			if !cidrSeen[cidr] {
				cidrSeen[cidr] = true
				ipCIDRs = append(ipCIDRs, cidr)
			}
			continue
		}
		if !domainSeen[item] {
			domainSeen[item] = true
			domains = append(domains, item)
		}
	}
	return domains, ipCIDRs
}

func findSelectedNode(nodes []Node, selectedID string) (Node, bool) {
	if strings.TrimSpace(selectedID) == "" {
		return Node{}, false
	}
	for _, node := range nodes {
		if node.ID == selectedID {
			return node, true
		}
	}
	return Node{}, false
}

func waitPort(host string, port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 300*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err
		time.Sleep(120 * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = errors.New("超时")
	}
	return lastErr
}

func waitPortOrProcessExit(host string, port int, timeout time.Duration, done <-chan error) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			if err == nil {
				return errors.New("sing-box 启动后已退出")
			}
			return err
		default:
		}
		conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 300*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err
		time.Sleep(120 * time.Millisecond)
	}
	select {
	case err := <-done:
		if err == nil {
			return errors.New("sing-box 启动后已退出")
		}
		return err
	default:
	}
	if lastErr == nil {
		lastErr = errors.New("超时")
	}
	return lastErr
}

func waitPortsOrProcessExit(host string, ports []int, timeout time.Duration, done <-chan error) (int, error) {
	if len(ports) == 0 {
		return 0, nil
	}
	pending := append([]int(nil), ports...)
	deadline := time.Now().Add(timeout)
	for len(pending) > 0 {
		next := pending[:0]
		for _, port := range pending {
			select {
			case err := <-done:
				if err == nil {
					err = errors.New("sing-box 启动后已退出")
				}
				return port, err
			default:
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return port, errors.New("超时")
			}
			probeTimeout := 100 * time.Millisecond
			if remaining < probeTimeout {
				probeTimeout = remaining
			}
			if !tcpPortOpen(host, port, probeTimeout) {
				next = append(next, port)
			}
		}
		if len(next) == 0 {
			return 0, nil
		}
		pending = next
		if remaining := time.Until(deadline); remaining > 0 {
			pause := 120 * time.Millisecond
			if remaining < pause {
				pause = remaining
			}
			time.Sleep(pause)
		}
	}
	return 0, nil
}

func sequentialPorts(startPort, count int) []int {
	if startPort <= 0 || count <= 0 {
		return nil
	}
	ports := make([]int, count)
	for index := range ports {
		ports[index] = startPort + index
	}
	return ports
}

func firstUnboundTCPPort(host string, ports []int) int {
	for _, port := range ports {
		if isTCPPortFree(host, port) {
			return port
		}
	}
	return 0
}

func terminateProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		if cmd.Process.Pid > 0 {
			// 先尝试优雅终止（不带 /F 强制终止），给予 sing-box 释放网卡与连接资源的机会
			if _, err := runCommandOutput("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T"); err == nil {
				return nil
			}
		}
		if err := cmd.Process.Kill(); err == nil {
			return nil
		}
		if cmd.Process.Pid > 0 {
			if _, err := runCommandOutput("taskkill", "/PID", strconv.Itoa(cmd.Process.Pid), "/T", "/F"); err == nil {
				return nil
			}
		}
		return cmd.Process.Kill()
	}
	return cmd.Process.Signal(syscall.SIGTERM)
}

func isTCPPortFree(host string, port int) bool {
	listener, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

func tcpPortOpen(host string, port int, timeout time.Duration) bool {
	if port < 1 || port > 65535 {
		return false
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func verifyLocalProxyConnectivity(port int, timeout time.Duration) error {
	return verifyLocalProxyConnectivityURLs(port, timeout, tunConnectivityProbeURLs)
}

func verifyLocalProxyConnectivityURLs(port int, timeout time.Duration, probeURLs []string) error {
	return verifyProxyURLsContext(context.Background(), port, timeout, probeURLs)
}

func verifyProxyURLsContext(parent context.Context, port int, timeout time.Duration, probeURLs []string) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("本地代理端口 %d 无效", port)
	}
	if timeout <= 0 {
		timeout = tunConnectivityTimeout
	}
	if len(probeURLs) == 0 {
		return errors.New("没有可用的网络验证地址")
	}

	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	transport, err := sharedLocalMixedProxyTransport(port)
	if err != nil {
		return err
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	probeOne := func(rawURL string) error {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			return errors.New("验证地址为空")
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if reqErr != nil {
			return reqErr
		}
		req.Header.Set("User-Agent", stealthBrowserUserAgent)
		resp, doErr := client.Do(req)
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if doErr == nil && (resp.StatusCode < 200 || resp.StatusCode >= 300 ||
				(req.URL.Path == "/generate_204" && resp.StatusCode != http.StatusNoContent)) {
				doErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			}
		}
		return doErr
	}

	if len(probeURLs) == 1 {
		if probeErr := probeOne(probeURLs[0]); probeErr != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("代理出网验证超时：%w", ctx.Err())
			}
			return fmt.Errorf("%s：%v", strings.TrimSpace(probeURLs[0]), probeErr)
		}
		return nil
	}

	type probeResult struct {
		url string
		err error
	}
	results := make(chan probeResult, len(probeURLs))
	firstFailed := make(chan struct{})
	for idx, rawURL := range probeURLs {
		idx := idx
		rawURL := strings.TrimSpace(rawURL)
		go func() {
			// 多备用站点采用 Happy-Eyeballs 错峰（首站快速失败或 220ms 未返回才补发次站），避免冷连接同时并发撞击中转机。
			if idx > 0 {
				timer := time.NewTimer(220 * time.Millisecond)
				select {
				case <-firstFailed:
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					results <- probeResult{url: rawURL, err: ctx.Err()}
					return
				}
				timer.Stop()
			}
			probeErr := probeOne(rawURL)
			if idx == 0 && probeErr != nil {
				close(firstFailed)
			}
			results <- probeResult{url: rawURL, err: probeErr}
		}()
	}

	failures := make([]string, 0, len(probeURLs))
	for range probeURLs {
		select {
		case result := <-results:
			if result.err == nil {
				cancel()
				return nil
			}
			failures = append(failures, fmt.Sprintf("%s：%v", result.url, result.err))
		case <-ctx.Done():
			return fmt.Errorf("代理出网验证超时：%w", ctx.Err())
		}
	}
	return fmt.Errorf("代理无法访问验证地址：%s", strings.Join(failures, "；"))
}

func deepCloneValue(value interface{}) interface{} {
	switch v := value.(type) {
	case map[string]interface{}:
		return cloneMap(v)
	case []interface{}:
		out := make([]interface{}, len(v))
		for i, item := range v {
			out[i] = deepCloneValue(item)
		}
		return out
	case []string:
		return append([]string(nil), v...)
	case []map[string]interface{}:
		out := make([]map[string]interface{}, len(v))
		for i, item := range v {
			out[i] = cloneMap(item)
		}
		return out
	default:
		return value
	}
}

func cloneMap(src map[string]interface{}) map[string]interface{} {
	if src == nil {
		return map[string]interface{}{}
	}
	dst := make(map[string]interface{}, len(src))
	for key, value := range src {
		dst[key] = deepCloneValue(value)
	}
	return dst
}

func wireGuardEndpointFromOutbound(outbound map[string]interface{}) map[string]interface{} {
	if strings.ToLower(stringFromAny(outbound["type"])) != "wireguard" {
		return nil
	}
	tag := stringFromAny(outbound["tag"])
	addresses := stringListFromAny(outbound["local_address"])
	if len(addresses) == 0 {
		addresses = stringListFromAny(outbound["address"])
	}
	endpoint := map[string]interface{}{
		"type":        "wireguard",
		"tag":         tag,
		"address":     addresses,
		"private_key": stringFromAny(outbound["private_key"]),
		"peers": []map[string]interface{}{
			{
				"address":     stringFromAny(outbound["server"]),
				"port":        intFromAny(outbound["server_port"]),
				"public_key":  stringFromAny(outbound["peer_public_key"]),
				"allowed_ips": []string{"0.0.0.0/0", "::/0"},
			},
		},
	}
	if mtu := intFromAny(outbound["mtu"]); mtu > 0 {
		endpoint["mtu"] = mtu
	}
	if preSharedKey := stringFromAny(outbound["pre_shared_key"]); preSharedKey != "" {
		endpoint["peers"].([]map[string]interface{})[0]["pre_shared_key"] = preSharedKey
	}
	if reserved := intListFromAny(outbound["reserved"]); len(reserved) == 3 {
		endpoint["peers"].([]map[string]interface{})[0]["reserved"] = reserved
	}
	if detour := strings.TrimSpace(stringFromAny(outbound["detour"])); detour != "" {
		endpoint["detour"] = detour
	}
	return endpoint
}

func normalizeECHConfigToPEMLines(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}

	if strings.Contains(raw, "-----BEGIN ECH CONFIGS-----") {
		block, _ := pem.Decode([]byte(raw))
		if block != nil && block.Type == "ECH CONFIGS" {
			lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
			var cleaned []string
			for _, line := range lines {
				line = strings.TrimSpace(line)
				if line != "" {
					cleaned = append(cleaned, line)
				}
			}
			if len(cleaned) > 0 {
				return cleaned
			}
		}
	}

	cleanB64 := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' || r == ',' || r == '"' || r == '\'' {
			return -1
		}
		return r
	}, raw)
	if cleanB64 == "" {
		return nil
	}

	var decoded []byte
	var err error
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		decoded, err = enc.DecodeString(cleanB64)
		if err == nil && len(decoded) > 0 {
			break
		}
	}
	if err != nil || len(decoded) < 20 {
		return nil
	}

	b64Str := base64.StdEncoding.EncodeToString(decoded)
	pemStr := "-----BEGIN ECH CONFIGS-----\n" + b64Str + "\n-----END ECH CONFIGS-----"
	block, _ := pem.Decode([]byte(pemStr))
	if block != nil && block.Type == "ECH CONFIGS" {
		return []string{
			"-----BEGIN ECH CONFIGS-----",
			b64Str,
			"-----END ECH CONFIGS-----",
		}
	}
	return nil
}

func nodeSupportsIPv6(node Node) bool {
	if len(node.Outbound) == 0 {
		return false
	}
	typ := strings.ToLower(strings.TrimSpace(stringFromAny(node.Outbound["type"])))
	if typ == "wireguard" {
		for _, field := range []string{"local_address", "address"} {
			for _, item := range stringListFromAny(node.Outbound[field]) {
				if strings.Contains(item, ":") {
					return true
				}
			}
		}
	}
	return false
}

func normalizeHysteria2ServerPortsForSingBox(raw interface{}) []string {
	items := stringListFromAny(raw)
	if len(items) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		sep := ""
		if strings.Contains(item, ":") {
			sep = ":"
		} else if strings.Contains(item, "-") {
			sep = "-"
		}
		if sep == "" {
			p, err := strconv.Atoi(item)
			if err != nil || p < 1 || p > 65535 {
				continue
			}
			normalized = append(normalized, fmt.Sprintf("%d:%d", p, p))
			continue
		}
		parts := strings.SplitN(item, sep, 2)
		if len(parts) != 2 {
			continue
		}
		start, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
		end, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err1 != nil || err2 != nil || start < 1 || end < 1 || start > 65535 || end > 65535 || start > end {
			continue
		}
		normalized = append(normalized, fmt.Sprintf("%d:%d", start, end))
	}
	return normalized
}

func applyDefaultTransportALPN(typ string, outbound map[string]interface{}, tls map[string]interface{}, realityEnabled bool) {
	if realityEnabled || len(stringListFromAny(tls["alpn"])) > 0 {
		return
	}
	if typ == "tuic" || typ == "hysteria2" {
		tls["alpn"] = []string{"h3"}
		return
	}
	utlsMap, _ := tls["utls"].(map[string]interface{})
	if utlsMap == nil || !boolFromAny(utlsMap["enabled"]) {
		return
	}
	transport, _ := outbound["transport"].(map[string]interface{})
	if transport == nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(stringFromAny(transport["type"]))) {
	case "ws", "websocket", "httpupgrade":
		// WebSocket / HTTPUpgrade 依赖 HTTP/1.1 Upgrade；若启用 uTLS（如 chrome）而未锁定 ALPN，
		// 服务端协商出 h2 会直接导致握手 EOF 或被远端重置。
		tls["alpn"] = []string{"http/1.1"}
	case "grpc":
		tls["alpn"] = []string{"h2"}
	}
}

func applyOutboundStealthDefaults(outbound map[string]interface{}) map[string]interface{} {
	if outbound == nil {
		return nil
	}
	typ := strings.ToLower(strings.TrimSpace(stringFromAny(outbound["type"])))
	if typ == "anytls" {
		// AnyTLS 协议要求建连首包立即携带目标地址，与 TCP Fast Open 互斥；
		// 同时国内中转/NAT 网关会在 30s 左右静默回收空闲 TCP 连接，设置紧凑的空闲会话巡检可提前剔除半死会话，避免复用已断开连接触发 EOF / wsarecv reset。
		delete(outbound, "tcp_fast_open")
		if strings.TrimSpace(stringFromAny(outbound["idle_session_check_interval"])) == "" {
			outbound["idle_session_check_interval"] = "20s"
		}
		if strings.TrimSpace(stringFromAny(outbound["idle_session_timeout"])) == "" {
			outbound["idle_session_timeout"] = "25s"
		}
	}
	tls, ok := outbound["tls"].(map[string]interface{})
	if !ok || tls == nil || !boolFromAny(tls["enabled"]) {
		return outbound
	}
	realityMap, _ := tls["reality"].(map[string]interface{})
	realityEnabled := realityMap != nil && boolFromAny(realityMap["enabled"])

	utlsRaw, hasUTLS := tls["utls"]
	if hasUTLS && utlsRaw != nil {
		if utlsMap, ok := utlsRaw.(map[string]interface{}); ok && boolFromAny(utlsMap["enabled"]) {
			if strings.TrimSpace(stringFromAny(utlsMap["fingerprint"])) == "" {
				utlsMap["fingerprint"] = "chrome"
			}
		}
		applyDefaultTransportALPN(typ, outbound, tls, realityEnabled)
		return outbound
	}

	// 仅对 HTTPS 正向代理（http + tls）及 Reality 协议自动补齐 Chrome uTLS 指纹；
	// 普通 AnyTLS / VLESS / VMess / Trojan 若节点未显式声明 fp，严禁强行注入 Chrome uTLS（避免大包后量子分片或 h2 ALPN 与国内中转/WS 服务端握手冲突）。
	if typ == "http" || realityEnabled {
		tls["utls"] = map[string]interface{}{
			"enabled":     true,
			"fingerprint": "chrome",
		}
	}
	applyDefaultTransportALPN(typ, outbound, tls, realityEnabled)
	return outbound
}

func sanitizeOutboundForSingBox(outbound map[string]interface{}) map[string]interface{} {
	outbound = cloneMap(outbound)
	if strings.EqualFold(strings.TrimSpace(stringFromAny(outbound["type"])), "hysteria2") {
		if rawPorts, exists := outbound["server_ports"]; exists {
			if normalized := normalizeHysteria2ServerPortsForSingBox(rawPorts); len(normalized) > 0 {
				outbound["server_ports"] = normalized
			} else {
				delete(outbound, "server_ports")
			}
		}
	}
	tls, ok := outbound["tls"].(map[string]interface{})
	if !ok || tls == nil {
		return outbound
	}

	ech, ok := tls["ech"].(map[string]interface{})
	if !ok || ech == nil {
		return outbound
	}

	enabledVal := stringFromAny(ech["enabled"])
	if isExplicitFalse(enabledVal) || (!boolFromAny(ech["enabled"]) && !isExplicitTrue(enabledVal)) {
		delete(tls, "ech")
		return outbound
	}

	ech["enabled"] = true

	if rawConfig := ech["config"]; rawConfig != nil {
		lines := stringListFromAny(rawConfig)
		joined := strings.TrimSpace(strings.Join(lines, "\n"))
		if joined == "" || isExplicitFalse(joined) || isExplicitTrue(joined) {
			delete(ech, "config")
		} else {
			pemLines := normalizeECHConfigToPEMLines(joined)
			if len(pemLines) > 0 {
				ech["config"] = pemLines
			} else {
				delete(ech, "config")
			}
		}
	}

	return outbound
}

func stringListFromAny(value interface{}) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []interface{}:
		items := make([]string, 0, len(v))
		for _, item := range v {
			if text := stringFromAny(item); text != "" {
				items = append(items, text)
			}
		}
		return items
	case string:
		return splitCSV(v)
	default:
		return nil
	}
}

func intListFromAny(value interface{}) []int {
	switch v := value.(type) {
	case []int:
		return v
	case []interface{}:
		items := make([]int, 0, len(v))
		for _, item := range v {
			if n := intFromAny(item); n >= 0 {
				items = append(items, n)
			}
		}
		return items
	case string:
		return parseReserved(v)
	default:
		return nil
	}
}

func runCommandOutput(name string, args ...string) (string, error) {
	return runCommandOutputWithEnv(nil, name, args...)
}

func runCommandOutputWithEnv(env map[string]string, name string, args ...string) (string, error) {
	return runCommandOutputWithEnvTimeout(commandOutputTimeout, env, name, args...)
}

func runCommandOutputWithEnvTimeout(timeout time.Duration, env map[string]string, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideCommandWindow(cmd)
	if len(env) > 0 {
		cmd.Env = os.Environ()
		for key, value := range env {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	var buffer bytes.Buffer
	cmd.Stdout = &buffer
	cmd.Stderr = &buffer
	err := cmd.Run()
	output := strings.TrimSpace(buffer.String())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return output, fmt.Errorf("命令执行超时（%s）", timeout)
	}
	return output, err
}

func hideCommandWindow(cmd *exec.Cmd) {
	if runtime.GOOS == "windows" {
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	}
}

func latestCoreAsset(proxyPort int) (string, string, error) {
	body, err := fetchCoreRelease(proxyPort)
	if err != nil {
		return "", "", err
	}
	var release struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return "", "", err
	}
	target := runtime.GOOS + "-" + runtime.GOARCH
	for _, asset := range release.Assets {
		name := strings.ToLower(asset.Name)
		if strings.HasSuffix(name, ".zip") && strings.Contains(name, target) && !strings.Contains(name, "legacy") {
			return asset.URL, release.TagName, nil
		}
	}
	for _, asset := range release.Assets {
		name := strings.ToLower(asset.Name)
		if strings.HasSuffix(name, ".zip") && strings.Contains(name, target) {
			return asset.URL, release.TagName, nil
		}
	}
	return "", "", fmt.Errorf("未找到适配 %s 的 sing-box 内核包", target)
}

func fetchCoreRelease(proxyPort int) ([]byte, error) {
	const releaseURL = "https://api.github.com/repos/SagerNet/sing-box/releases/latest"
	body, err := httpGetBytesFromOptions(coreNetworkOptions("GitHub API", releaseURL, proxyPort), 45*time.Second, maxReleaseMetadataBytes)
	if err != nil {
		return nil, fmt.Errorf("获取最新内核版本失败：%w", err)
	}
	return body, nil
}

func normalizeCoreVersionTag(version string) string {
	version = strings.TrimSpace(strings.ToLower(version))
	version = strings.TrimPrefix(version, "sing-box version")
	version = strings.TrimSpace(version)
	if index := strings.IndexAny(version, " \r\n\t"); index >= 0 {
		version = version[:index]
	}
	version = strings.TrimPrefix(version, "v")
	if version == "" || version == "未知" || version == "未安装" {
		return ""
	}
	return version
}

func downloadCoreAsset(assetURL, version, path string, proxyPort int, logger *Logger) error {
	var lastErr error
	for _, option := range coreDownloadOptions(assetURL, version, proxyPort) {
		attempts := 1
		if option.proxyURL != "" {
			attempts = localProxyDownloadAttempts
		}
		for attempt := 1; attempt <= attempts; attempt++ {
			if logger != nil {
				if attempt == 1 {
					logger.Info("正在下载 sing-box 内核：%s", option.label)
				} else {
					logger.Info("正在重试 sing-box 内核下载：%s（%d/%d）", option.label, attempt, attempts)
				}
			}
			err := downloadFile(option.url, path, option.proxyURL)
			if err == nil {
				return nil
			}
			lastErr = err
			_ = os.Remove(path)
			if attempt < attempts && isRetryableNetworkError(err) {
				time.Sleep(downloadRetryDelay)
				continue
			}
			if logger != nil {
				logger.Error("sing-box 内核下载失败（%s）：%v", option.label, err)
			}
			break
		}
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("没有可用下载地址")
}

type coreDownloadOption struct {
	label    string
	url      string
	proxyURL string
}

func coreNetworkOptions(label, rawURL string, proxyPort int) []coreDownloadOption {
	result := []coreDownloadOption{{label: label, url: rawURL}}
	if proxyPort > 0 {
		proxyOption := coreDownloadOption{
			label:    "本地代理 " + label,
			url:      rawURL,
			proxyURL: fmt.Sprintf("http://127.0.0.1:%d", proxyPort),
		}
		if !isTCPPortFree("127.0.0.1", proxyPort) {
			return []coreDownloadOption{proxyOption, result[0]}
		}
		result = append(result, proxyOption)
	}
	return result
}

func coreDownloadOptions(assetURL, version string, proxyPort int) []coreDownloadOption {
	fileName := coreAssetFileName(assetURL)
	directURL := ""
	if fileName != "" && strings.TrimSpace(version) != "" {
		directURL = "https://github.com/SagerNet/sing-box/releases/download/" + strings.TrimSpace(version) + "/" + fileName
	}
	proxyURL := ""
	if proxyPort > 0 {
		proxyURL = fmt.Sprintf("http://127.0.0.1:%d", proxyPort)
	}
	baseOptions := []coreDownloadOption{{label: "GitHub 资产地址", url: assetURL}}
	if directURL != "" && directURL != assetURL {
		baseOptions = append(baseOptions, coreDownloadOption{label: "GitHub 直链地址", url: directURL})
	}
	result := append([]coreDownloadOption{}, baseOptions...)
	if proxyURL != "" {
		proxyOptions := []coreDownloadOption{{label: "本地代理 GitHub 资产地址", url: assetURL, proxyURL: proxyURL}}
		if directURL != "" && directURL != assetURL {
			proxyOptions = append(proxyOptions, coreDownloadOption{label: "本地代理 GitHub 直链地址", url: directURL, proxyURL: proxyURL})
		}
		if !isTCPPortFree("127.0.0.1", proxyPort) {
			return append(proxyOptions, baseOptions...)
		}
		result = append(result, proxyOptions...)
	}
	return result
}

func coreAssetFileName(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	name := path.Base(parsed.Path)
	if name == "." || name == "/" {
		return ""
	}
	return name
}

func downloadFile(rawURL, filePath, proxyURL string) error {
	resp, closeTransport, err := openHTTPDownload(rawURL, proxyURL, 45*time.Second)
	if err != nil {
		return err
	}
	defer closeTransport()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxCoreDownloadBytes {
		return fmt.Errorf("下载内容超过 %d MB 限制", maxCoreDownloadBytes/(1024*1024))
	}
	file, err := os.OpenFile(filePath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	removeOnError := true
	defer func() {
		_ = file.Close()
		if removeOnError {
			_ = os.Remove(filePath)
		}
	}()
	written, err := io.Copy(file, io.LimitReader(resp.Body, maxCoreDownloadBytes+1))
	if err != nil {
		return err
	}
	if written > maxCoreDownloadBytes {
		return fmt.Errorf("下载内容超过 %d MB 限制", maxCoreDownloadBytes/(1024*1024))
	}
	if err := file.Close(); err != nil {
		return err
	}
	removeOnError = false
	return nil
}

func httpGetBytes(rawURL, proxyURL string, timeout time.Duration, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, errors.New("下载大小限制无效")
	}
	resp, closeTransport, err := openHTTPDownload(rawURL, proxyURL, timeout)
	if err != nil {
		return nil, err
	}
	defer closeTransport()
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("下载失败：HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("下载内容超过 %d MB 限制", maxBytes/(1024*1024))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("下载内容超过 %d MB 限制", maxBytes/(1024*1024))
	}
	return body, nil
}

func httpGetBytesFromOptions(options []coreDownloadOption, timeout time.Duration, maxBytes int64) ([]byte, error) {
	var lastErr error
	hasProxy := false
	for _, option := range options {
		attempts := 1
		if option.proxyURL != "" {
			hasProxy = true
			attempts = localProxyDownloadAttempts
		}
		for attempt := 1; attempt <= attempts; attempt++ {
			body, err := httpGetBytes(option.url, option.proxyURL, timeout, maxBytes)
			if err == nil {
				return body, nil
			}
			lastErr = err
			if attempt < attempts && isRetryableNetworkError(err) {
				time.Sleep(downloadRetryDelay)
				continue
			}
			break
		}
	}
	if lastErr == nil {
		return nil, errors.New("没有可用下载地址")
	}
	if hasProxy {
		return nil, fmt.Errorf("本地代理与直连下载均失败，最后错误：%w", lastErr)
	}
	return nil, lastErr
}

func openHTTPDownload(rawURL, proxyURL string, timeout time.Duration) (*http.Response, func(), error) {
	if err := validateUpdateDownloadURL(rawURL); err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", stealthBrowserUserAgent)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	client := &http.Client{
		Timeout:       timeout,
		Transport:     transport,
		CheckRedirect: trustedUpdateRedirectCheck,
	}
	if strings.TrimSpace(proxyURL) != "" {
		proxyParsed, err := url.Parse(proxyURL)
		if err != nil {
			transport.CloseIdleConnections()
			return nil, nil, err
		}
		transport.Proxy = http.ProxyURL(proxyParsed)
	}
	resp, err := client.Do(req)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, nil, err
	}
	return resp, transport.CloseIdleConnections, nil
}

type extractedCoreResult struct {
	coreExe        string
	companionFiles []string
}

var allowedCoreCompanionDLLs = map[string]bool{
	"libcronet.dll": true,
}

func extractCore(zipPath, dstDir string) (extractedCoreResult, error) {
	reader, err := zip.OpenReader(zipPath)
	if err != nil {
		return extractedCoreResult{}, err
	}
	defer reader.Close()

	var result extractedCoreResult
	for _, file := range reader.File {
		if file.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if file.FileInfo().IsDir() {
			continue
		}
		base := filepath.Base(file.Name)
		isCore := base == exeName("sing-box")
		isDll := allowedCoreCompanionDLLs[strings.ToLower(base)]
		if !isCore && !isDll {
			continue
		}
		if file.UncompressedSize64 > maxCoreDownloadBytes {
			return extractedCoreResult{}, errors.New("压缩包中的组件超过大小限制")
		}
		src, err := file.Open()
		if err != nil {
			return extractedCoreResult{}, err
		}
		target := filepath.Join(dstDir, base)
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
		if err != nil {
			_ = src.Close()
			return extractedCoreResult{}, err
		}
		written, err := io.Copy(out, io.LimitReader(src, maxCoreDownloadBytes+1))
		_ = src.Close()
		if err != nil {
			_ = out.Close()
			return extractedCoreResult{}, err
		}
		if written > maxCoreDownloadBytes {
			_ = out.Close()
			_ = os.Remove(target)
			return extractedCoreResult{}, errors.New("压缩包中的组件超过大小限制")
		}
		if err := out.Close(); err != nil {
			return extractedCoreResult{}, err
		}
		if isCore {
			result.coreExe = target
		} else if isDll {
			result.companionFiles = append(result.companionFiles, target)
		}
	}
	if result.coreExe == "" {
		return extractedCoreResult{}, errors.New("压缩包中未找到 sing-box 内核")
	}
	return result, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

type swappedFileInfo struct {
	targetPath string
	backupPath string
	hadOld     bool
}

func swapCoreFiles(pairs []stagedFilePair) ([]swappedFileInfo, error) {
	swapped := make([]swappedFileInfo, 0, len(pairs))
	for _, pair := range pairs {
		if pair.stagedPath == "" {
			continue
		}
		if _, err := os.Stat(pair.stagedPath); err != nil {
			_ = rollbackCoreFiles(swapped)
			return nil, fmt.Errorf("读取待安装组件失败：%w", err)
		}
		backupPath := pair.targetPath + ".bak"
		_ = os.Remove(backupPath)
		hadOld := false
		if _, err := os.Stat(pair.targetPath); err == nil {
			hadOld = true
			if err := os.Rename(pair.targetPath, backupPath); err != nil {
				_ = rollbackCoreFiles(swapped)
				return nil, fmt.Errorf("备份组件 %s 失败：%w", filepath.Base(pair.targetPath), err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			_ = rollbackCoreFiles(swapped)
			return nil, fmt.Errorf("检查组件 %s 失败：%w", filepath.Base(pair.targetPath), err)
		}
		if err := os.Rename(pair.stagedPath, pair.targetPath); err != nil {
			if hadOld {
				_ = os.Rename(backupPath, pair.targetPath)
			}
			_ = rollbackCoreFiles(swapped)
			return nil, fmt.Errorf("替换组件 %s 失败：%w", filepath.Base(pair.targetPath), err)
		}
		swapped = append(swapped, swappedFileInfo{
			targetPath: pair.targetPath,
			backupPath: backupPath,
			hadOld:     hadOld,
		})
	}
	return swapped, nil
}

func rollbackCoreFiles(swapped []swappedFileInfo) error {
	var errs []error
	for i := len(swapped) - 1; i >= 0; i-- {
		info := swapped[i]
		_ = os.Remove(info.targetPath)
		if info.hadOld {
			if err := os.Rename(info.backupPath, info.targetPath); err != nil {
				errs = append(errs, fmt.Errorf("恢复原组件 %s 失败：%w", filepath.Base(info.targetPath), err))
			}
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

func cleanupCoreBackups(swapped []swappedFileInfo) {
	for _, info := range swapped {
		if info.backupPath != "" {
			_ = os.Remove(info.backupPath)
		}
	}
}

func swapCoreExecutable(corePath, stagedPath string) (string, bool, error) {
	swapped, err := swapCoreFiles([]stagedFilePair{{targetPath: corePath, stagedPath: stagedPath}})
	if err != nil {
		return "", false, err
	}
	if len(swapped) > 0 {
		return swapped[0].backupPath, swapped[0].hadOld, nil
	}
	return "", false, nil
}

func rollbackCoreExecutable(corePath, backupPath string, hadOld bool) error {
	return rollbackCoreFiles([]swappedFileInfo{{targetPath: corePath, backupPath: backupPath, hadOld: hadOld}})
}
