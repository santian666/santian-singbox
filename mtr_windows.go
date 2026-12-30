//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	mtrMaxHops      = 30
	mtrMaxRounds    = 60
	mtrProbeTimeout = 1100 * time.Millisecond

	icmpStatusSuccess           = 0
	icmpStatusDestNetUnreach    = 11002
	icmpStatusDestHostUnreach   = 11003
	icmpStatusDestProtUnreach   = 11004
	icmpStatusDestPortUnreach   = 11005
	icmpStatusReqTimedOut       = 11010
	icmpStatusTTLExpiredTransit = 11013
	icmpStatusTTLExpiredReassem = 11014
)

var (
	mtrIphlpapiDLL        = syscall.NewLazyDLL("iphlpapi.dll")
	procIcmpCreateFile    = mtrIphlpapiDLL.NewProc("IcmpCreateFile")
	procIcmpCloseHandle   = mtrIphlpapiDLL.NewProc("IcmpCloseHandle")
	procIcmpSendEcho2Ex   = mtrIphlpapiDLL.NewProc("IcmpSendEcho2Ex")
)

// mtrIPOptionInfo matches Windows IP_OPTION_INFORMATION on amd64.
type mtrIPOptionInfo struct {
	Ttl         uint8
	Tos         uint8
	Flags       uint8
	OptionsSize uint8
	OptionsData uintptr
}

type mtrProbeReply struct {
	Addr   net.IP
	RTTMs  float64
	Status uint32
	Valid  bool
}

type mtrHopStat struct {
	Hop   int
	IP    string
	Sent  int
	Recv  int
	Last  float64
	Sum   float64
	Best  float64
	Worst float64
}

func (h *mtrHopStat) record(ip string, ok bool, rttMs float64) {
	h.Sent++
	if !ok {
		return
	}
	if ip != "" && ip != "0.0.0.0" {
		h.IP = ip
	}
	h.Recv++
	h.Last = rttMs
	h.Sum += rttMs
	if h.Recv == 1 || rttMs < h.Best {
		h.Best = rttMs
	}
	if h.Recv == 1 || rttMs > h.Worst {
		h.Worst = rttMs
	}
}

func (h *mtrHopStat) lossPercent() float64 {
	if h.Sent == 0 {
		return 0
	}
	return float64(h.Sent-h.Recv) * 100.0 / float64(h.Sent)
}

func (h *mtrHopStat) avgMs() float64 {
	if h.Recv == 0 {
		return 0
	}
	return h.Sum / float64(h.Recv)
}

func ipv4ToNativeU32(ip net.IP) uint32 {
	v4 := ip.To4()
	if v4 == nil {
		return 0
	}
	return binary.LittleEndian.Uint32(v4)
}

func nativeU32ToIPv4(u uint32) net.IP {
	if u == 0 {
		return nil
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], u)
	return net.IPv4(b[0], b[1], b[2], b[3])
}

func probePhysicalICMPHop(srcIP, dstIP net.IP, ttl int, timeout time.Duration) mtrProbeReply {
	handle, _, _ := procIcmpCreateFile.Call()
	if handle == 0 || handle == ^uintptr(0) {
		return mtrProbeReply{}
	}
	defer procIcmpCloseHandle.Call(handle)

	src := ipv4ToNativeU32(srcIP)
	dst := ipv4ToNativeU32(dstIP)
	payload := [24]byte{'S', 'a', 'n', 'T', 'i', 'a', 'n', 'M', 'T', 'R', byte(ttl)}
	opt := mtrIPOptionInfo{Ttl: uint8(ttl)}
	var replyBuf [256]byte

	timeoutMs := uint32(timeout / time.Millisecond)
	if timeoutMs < 200 {
		timeoutMs = 200
	}

	start := time.Now()
	ret, _, _ := procIcmpSendEcho2Ex.Call(
		handle,
		0,
		0,
		0,
		uintptr(src),
		uintptr(dst),
		uintptr(unsafe.Pointer(&payload[0])),
		uintptr(len(payload)),
		uintptr(unsafe.Pointer(&opt)),
		uintptr(unsafe.Pointer(&replyBuf[0])),
		uintptr(len(replyBuf)),
		uintptr(timeoutMs),
	)
	elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0

	addrU32 := binary.LittleEndian.Uint32(replyBuf[0:4])
	status := binary.LittleEndian.Uint32(replyBuf[4:8])
	kernelRTT := float64(binary.LittleEndian.Uint32(replyBuf[8:12]))

	if ret == 0 && status == icmpStatusReqTimedOut {
		return mtrProbeReply{Status: status}
	}
	hopIP := nativeU32ToIPv4(addrU32)
	validStatus := status == icmpStatusSuccess ||
		status == icmpStatusTTLExpiredTransit ||
		status == icmpStatusTTLExpiredReassem ||
		(status >= icmpStatusDestNetUnreach && status <= icmpStatusDestPortUnreach)
	if !validStatus || hopIP == nil {
		return mtrProbeReply{Status: status}
	}

	rtt := elapsedMs
	if kernelRTT > 0 && elapsedMs > kernelRTT+15 {
		rtt = kernelRTT
	}
	if rtt < 0.1 {
		rtt = 0.1
	}
	return mtrProbeReply{
		Addr:   hopIP,
		RTTMs:  rtt,
		Status: status,
		Valid:  true,
	}
}

func probePhysicalTCPTarget(ctx context.Context, dstIP net.IP, port int, timeout time.Duration) (float64, bool) {
	dialer := newDirectPhysicalDialerForTarget(dstIP, timeout)
	addr := net.JoinHostPort(dstIP.String(), strconv.Itoa(port))
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp4", addr)
	elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		// ECONNREFUSED still proves the physical packet reached the destination host stack!
		if strings.Contains(strings.ToLower(err.Error()), "refused") {
			return math.Max(0.1, elapsedMs), true
		}
		return 0, false
	}
	_ = conn.Close()
	return math.Max(0.1, elapsedMs), true
}

func resolveMTRTargetIPv4(ctx context.Context, target string) (net.IP, error) {
	if ip := net.ParseIP(target); ip != nil {
		if ip4 := ip.To4(); ip4 != nil {
			return ip4, nil
		}
		return nil, errors.New("本机物理直连 MTR 当前仅支持 IPv4 地址或域名")
	}

	primary, secondary := detectPhysicalDNSServers()
	candidates := make([]string, 0, 6)
	candidates = append(candidates, "223.5.5.5", "119.29.29.29")
	candidates = append(candidates, primary...)
	candidates = append(candidates, secondary...)

	seen := make(map[string]bool, len(candidates))
	for _, srv := range candidates {
		srv = strings.TrimSpace(srv)
		if srv == "" || seen[srv] {
			continue
		}
		seen[srv] = true
		srvIP := net.ParseIP(srv)
		if srvIP == nil {
			continue
		}
		resolver := physicalDNSResolver(srvIP)
		subCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		ips, err := resolver.LookupIP(subCtx, "ip4", strings.TrimSuffix(target, ".")+".")
		cancel()
		if err != nil {
			continue
		}
		for _, addr := range ips {
			ip4 := addr.To4()
			if ip4 != nil && !isFakeIPv4(ip4) && !isTunSubnetIP(ip4) {
				return ip4, nil
			}
		}
	}
	return nil, fmt.Errorf("无法通过物理网络解析目标域名 %s 的真实 IPv4 地址", target)
}

func builtinMTRGeoLabel(ipStr string, hop int) string {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return ""
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return ""
	}
	if ip4.IsLoopback() {
		return "本机回环"
	}
	if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
		return "运营商城域网 (CGNAT)"
	}
	if ip4.IsPrivate() {
		if hop == 1 {
			return "局域网网关"
		}
		return "内网路由节点"
	}
	return ""
}

func (a *App) annotateMTRGeoBatch(ctx context.Context, ips []string) map[string]string {
	out := make(map[string]string, len(ips))
	var queryIPs []string
	for _, ip := range ips {
		if label := builtinMTRGeoLabel(ip, 0); label != "" {
			out[ip] = label
			continue
		}
		queryIPs = append(queryIPs, ip)
	}
	if len(queryIPs) == 0 {
		return out
	}

	ntPath, err := filepath.Abs(a.toolPath("nexttrace"))
	if err != nil {
		return out
	}
	if _, err := os.Stat(ntPath); err != nil {
		return out
	}

	env := directNetworkEnv(os.Environ())
	if proxyURL := a.localSpeedtestProxyURL(); proxyURL != "" {
		env = proxyNetworkEnv(os.Environ(), proxyURL)
	}
	inputText := strings.Join(queryIPs, "\n") + "\n"

	runNali := func(timeout time.Duration, extraArgs ...string) int {
		subCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		args := append([]string{"--nali", "--no-color", "-g", "cn"}, extraArgs...)
		cmd := exec.CommandContext(subCtx, ntPath, args...)
		cmd.Dir = toolExecDir(ntPath)
		cmd.Env = env
		hideCommandWindow(cmd)
		cmd.Stdin = strings.NewReader(inputText)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		if err := cmd.Run(); err != nil && stdout.Len() == 0 {
			return 0
		}
		added := 0
		for _, rawLine := range strings.Split(stripANSI(stdout.String()), "\n") {
			line := strings.TrimSpace(rawLine)
			if line == "" {
				continue
			}
			openIdx := strings.IndexByte(line, '[')
			closeIdx := strings.LastIndexByte(line, ']')
			if openIdx <= 0 || closeIdx <= openIdx {
				continue
			}
			ipKey := strings.TrimSpace(line[:openIdx])
			desc := strings.TrimSpace(line[openIdx+1 : closeIdx])
			desc = strings.Join(strings.Fields(strings.ReplaceAll(desc, ",", " ")), " ")
			if ipKey != "" && desc != "" && !strings.EqualFold(desc, "RFC1918") && !strings.EqualFold(desc, "RFC6598") {
				out[ipKey] = desc
				added++
			}
		}
		return added
	}

	if runNali(7*time.Second, "--pow-provider", "sakura") == 0 && ctx.Err() == nil {
		runNali(3500*time.Millisecond, "-d", "ip-api.com")
	}
	return out
}

func formatMTRSnapshotTable(
	targetInput string,
	destIP string,
	localIP string,
	protoLabel string,
	round int,
	maxRounds int,
	displayMaxHop int,
	stats []*mtrHopStat,
	tcpFallback *mtrHopStat,
	geoMap map[string]string,
	finished bool,
) string {
	var sb strings.Builder
	targetDesc := destIP
	if targetInput != "" && targetInput != destIP {
		targetDesc = fmt.Sprintf("%s (%s)", targetInput, destIP)
	}
	localDesc := "系统默认出口"
	if localIP != "" {
		localDesc = localIP + " (本机物理网卡直连，自动绕过代理/TUN)"
	}
	statusText := "探测中"
	if finished {
		statusText = "已完成"
	}
	fmt.Fprintf(&sb, "目标地址：%s\n", targetDesc)
	fmt.Fprintf(&sb, "本机出口：%s\n", localDesc)
	fmt.Fprintf(&sb, "探测协议：%s    轮次：%d / %d (%s)\n", protoLabel, round, maxRounds, statusText)
	sep := strings.Repeat("-", 98)
	sb.WriteString(sep + "\n")
	fmt.Fprintf(&sb, "%-4s  %-16s  %6s  %4s  %7s  %7s  %7s  %7s  %s\n",
		"跳数", "路由节点 IP", "丢包率", "已发", "最新", "平均", "最快", "最慢", "归属地 / 运营商 (ASN)")
	sb.WriteString(sep + "\n")

	destShown := false
	for ttl := 1; ttl <= displayMaxHop && ttl < len(stats); ttl++ {
		h := stats[ttl]
		if h == nil || h.Sent == 0 {
			continue
		}
		if h.IP == destIP {
			destShown = true
		}
		if h.IP == "" {
			fmt.Fprintf(&sb, "%3d   %-16s  %5.1f%%  %4d  %7s  %7s  %7s  %7s  %s\n",
				ttl, "*", 100.0, h.Sent, "-", "-", "-", "-", "(该跳路由禁 Ping 不回包)")
			continue
		}
		geo := builtinMTRGeoLabel(h.IP, ttl)
		if geo == "" {
			geo = geoMap[h.IP]
		}
		lastStr, avgStr, bestStr, worstStr := "-", "-", "-", "-"
		if h.Recv > 0 {
			lastStr = fmt.Sprintf("%.1fms", h.Last)
			avgStr = fmt.Sprintf("%.1fms", h.avgMs())
			bestStr = fmt.Sprintf("%.1fms", h.Best)
			worstStr = fmt.Sprintf("%.1fms", h.Worst)
		}
		fmt.Fprintf(&sb, "%3d   %-16s  %5.1f%%  %4d  %7s  %7s  %7s  %7s  %s\n",
			ttl, h.IP, h.lossPercent(), h.Sent, lastStr, avgStr, bestStr, worstStr, geo)
	}

	if tcpFallback != nil && tcpFallback.Sent > 0 && !destShown {
		geo := geoMap[destIP]
		if geo != "" {
			geo += " [目标禁ICMP，TCP直连测得]"
		} else {
			geo = "[目标禁ICMP，TCP直连测得]"
		}
		lastStr, avgStr, bestStr, worstStr := "-", "-", "-", "-"
		if tcpFallback.Recv > 0 {
			lastStr = fmt.Sprintf("%.1fms", tcpFallback.Last)
			avgStr = fmt.Sprintf("%.1fms", tcpFallback.avgMs())
			bestStr = fmt.Sprintf("%.1fms", tcpFallback.Best)
			worstStr = fmt.Sprintf("%.1fms", tcpFallback.Worst)
		}
		fmt.Fprintf(&sb, "%3s   %-16s  %5.1f%%  %4d  %7s  %7s  %7s  %7s  %s\n",
			"目标", destIP, tcpFallback.lossPercent(), tcpFallback.Sent, lastStr, avgStr, bestStr, worstStr, geo)
	}
	return sb.String()
}

func (a *App) runPhysicalMTRSession(ctx context.Context, target string, proto string, tcpPort int) {
	defer func() {
		a.mtrMu.Lock()
		a.mtrCancel = nil
		a.mtrMu.Unlock()
		a.emitMTROutput("MTR 已结束")
	}()

	_, localIP, _ := findPhysicalNetworkInterface()
	localIPStr := ""
	if localIP != nil && localIP.To4() != nil {
		localIP = localIP.To4()
		localIPStr = localIP.String()
	} else {
		localIP = nil
	}

	a.emitMTROutput(fmt.Sprintf("正在通过本机物理网络解析目标 %s ...", target))
	destIP, err := resolveMTRTargetIPv4(ctx, target)
	if err != nil {
		a.emitMTROutput("目标解析失败：" + err.Error())
		return
	}
	destIPStr := destIP.String()

	useTCP := strings.HasPrefix(proto, "tcp") && tcpPort > 0
	protoLabel := "ICMP 逐跳路由追踪"
	if useTCP {
		protoLabel = fmt.Sprintf("ICMP 逐跳路由 + TCP %d 终点连通探测", tcpPort)
	}

	stats := make([]*mtrHopStat, mtrMaxHops+1)
	for i := 1; i <= mtrMaxHops; i++ {
		stats[i] = &mtrHopStat{Hop: i}
	}
	var tcpStat *mtrHopStat
	if useTCP {
		tcpStat = &mtrHopStat{Hop: mtrMaxHops, IP: destIPStr}
	}

	var geoMu sync.Mutex
	geoMap := make(map[string]string)
	geoQueried := make(map[string]bool)

	ensureGeo := func(ips []string) {
		var missing []string
		geoMu.Lock()
		for _, ip := range ips {
			if ip != "" && !geoQueried[ip] {
				geoQueried[ip] = true
				missing = append(missing, ip)
			}
		}
		geoMu.Unlock()
		if len(missing) == 0 {
			return
		}
		res := a.annotateMTRGeoBatch(ctx, missing)
		if len(res) > 0 {
			geoMu.Lock()
			for k, v := range res {
				geoMap[k] = v
			}
			geoMu.Unlock()
		}
	}

	activeMaxTTL := mtrMaxHops
	displayMaxHop := 1

	for round := 1; round <= mtrMaxRounds; round++ {
		if ctx.Err() != nil {
			return
		}

		probeLimit := activeMaxTTL
		if round == 1 || round%10 == 0 {
			probeLimit = mtrMaxHops
		}

		replies := make([]mtrProbeReply, probeLimit+1)
		sem := make(chan struct{}, 10)
		var wg sync.WaitGroup

		for ttl := 1; ttl <= probeLimit; ttl++ {
			if ctx.Err() != nil {
				break
			}
			wg.Add(1)
			sem <- struct{}{}
			go func(t int) {
				defer wg.Done()
				defer func() { <-sem }()
				replies[t] = probePhysicalICMPHop(localIP, destIP, t, mtrProbeTimeout)
			}(ttl)
			// Slight 8ms stagger prevents home gateway ICMP rate-limit bursts
			time.Sleep(8 * time.Millisecond)
		}

		var tcpRTT float64
		var tcpOK bool
		if useTCP && ctx.Err() == nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				tcpRTT, tcpOK = probePhysicalTCPTarget(ctx, destIP, tcpPort, mtrProbeTimeout)
			}()
		}

		wg.Wait()
		if ctx.Err() != nil {
			return
		}

		destTTL := 0
		highestValidTTL := 0
		discoveredIPs := []string{destIPStr}

		for ttl := 1; ttl <= probeLimit; ttl++ {
			rep := replies[ttl]
			if rep.Valid && rep.Addr != nil {
				ipStr := rep.Addr.String()
				discoveredIPs = append(discoveredIPs, ipStr)
				if ttl > highestValidTTL {
					highestValidTTL = ttl
				}
				if ipStr == destIPStr || rep.Status == icmpStatusSuccess {
					destTTL = ttl
					break
				}
			}
		}

		recordLimit := probeLimit
		if destTTL > 0 {
			recordLimit = destTTL
			activeMaxTTL = destTTL
			displayMaxHop = destTTL
		} else if highestValidTTL > 0 {
			displayMaxHop = highestValidTTL + 2
			if displayMaxHop > mtrMaxHops {
				displayMaxHop = mtrMaxHops
			}
			activeMaxTTL = displayMaxHop + 2
			if activeMaxTTL > mtrMaxHops {
				activeMaxTTL = mtrMaxHops
			}
			recordLimit = displayMaxHop
		} else if round == 1 {
			displayMaxHop = 15
			recordLimit = 15
		}

		for ttl := 1; ttl <= recordLimit; ttl++ {
			rep := replies[ttl]
			if rep.Valid && rep.Addr != nil {
				ipStr := rep.Addr.String()
				if useTCP && tcpOK && ipStr == destIPStr {
					stats[ttl].record(ipStr, true, tcpRTT)
				} else {
					stats[ttl].record(ipStr, true, rep.RTTMs)
				}
			} else {
				stats[ttl].record("", false, 0)
			}
		}
		if useTCP && tcpStat != nil {
			tcpStat.record(destIPStr, tcpOK, tcpRTT)
		}

		go ensureGeo(discoveredIPs)

		geoMu.Lock()
		geoCopy := make(map[string]string, len(geoMap))
		for k, v := range geoMap {
			geoCopy[k] = v
		}
		geoMu.Unlock()

		isLast := round == mtrMaxRounds
		snapshot := formatMTRSnapshotTable(
			target, destIPStr, localIPStr, protoLabel,
			round, mtrMaxRounds, displayMaxHop, stats, tcpStat, geoCopy, isLast,
		)
		a.emitMTROutput("[MTR_TABLE]\n" + snapshot)

		if isLast {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(900 * time.Millisecond):
		}
	}
}
