package main

import (
	"fmt"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// 1. filterDirectDNSServers 纯函数测试
func TestFilterDirectDNSServers(t *testing.T) {
	input := []string{
		"192.168.1.1", "127.0.0.1", "172.19.0.2", "198.18.0.5",
		"0.0.0.0", "169.254.1.1", "fe80::1", "192.168.1.1",
		"10.0.0.1", "8.8.8.8", "1.1.1.1",
	}
	expected := []string{"192.168.1.1", "10.0.0.1", "8.8.8.8"}
	actual := filterDirectDNSServers(input)
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("filterDirectDNSServers 结果不符合预期。\n期望: %v\n实际: %v", expected, actual)
	}
}

// 2. chooseDirectDNS 探测与优先级选择逻辑测试
func TestChooseDirectDNS(t *testing.T) {
	if !reflect.DeepEqual(directDNSFallbackCandidates, []string{"223.5.5.5", "1.12.12.12"}) {
		t.Fatalf("候选池必须收敛为纯国内权威公共 DoH/UDP DNS，实际: %v", directDNSFallbackCandidates)
	}
	fallbacks := []string{"223.5.5.5", "1.12.12.12"}

	// 2.1 家庭宽带：公共 DNS 与光猫均可达（即使光猫缓存延迟更低）→ 优先国内公共 DNS 为主备，光猫留给 intranet-dns
	latencies1 := map[string]time.Duration{
		"192.168.1.1": 8 * time.Millisecond,  // primary 光猫
		"223.5.5.5":   25 * time.Millisecond, // 国内公共 1 (阿里 DoH)
		"1.12.12.12":  32 * time.Millisecond, // 国内公共 2 (腾讯 DoH)
	}
	probe1 := func(server string) (time.Duration, bool) {
		if lat, ok := latencies1[server]; ok {
			return lat, true
		}
		return 0, false
	}
	srv, src, backup := chooseDirectDNS([]string{"192.168.1.1"}, []string{"10.0.0.1"}, fallbacks, probe1, 500*time.Millisecond)
	if srv != "223.5.5.5" || src != "public" || backup != "1.12.12.12" {
		t.Fatalf("公网直连应优先选国内公共主备，实际: %s, %s, %s", srv, src, backup)
	}

	// 2.2 企业防火墙封锁外网 UDP 53（公共 DNS 不可达）→ 自动回退到物理主网卡 primary
	latencies2 := map[string]time.Duration{
		"192.168.1.1": 35 * time.Millisecond,
		"10.0.0.1":    15 * time.Millisecond,
	}
	probe2 := func(server string) (time.Duration, bool) {
		if lat, ok := latencies2[server]; ok {
			return lat, true
		}
		return 0, false
	}
	srv, src, backup = chooseDirectDNS([]string{"192.168.1.1"}, []string{"10.0.0.1"}, fallbacks, probe2, 500*time.Millisecond)
	if srv != "192.168.1.1" || src != "physical" || backup != "10.0.0.1" {
		t.Fatalf("公共 UDP 53 被封时应回退到网卡 primary，实际: %s, %s, %s", srv, src, backup)
	}

	// 2.3 公共 DNS 与 primary 均不可用、secondary 可用 → 选 secondary 中最快的，source 为 physical-secondary
	latencies3 := map[string]time.Duration{
		"10.0.0.1": 50 * time.Millisecond,
		"10.0.0.2": 20 * time.Millisecond,
	}
	probe3 := func(server string) (time.Duration, bool) {
		if lat, ok := latencies3[server]; ok {
			return lat, true
		}
		return 0, false
	}
	srv, src, backup = chooseDirectDNS([]string{"192.168.1.1"}, []string{"10.0.0.1", "10.0.0.2"}, fallbacks, probe3, 500*time.Millisecond)
	if srv != "10.0.0.2" || src != "physical-secondary" || backup != "10.0.0.1" {
		t.Fatalf("公共与 primary 均不可用时应选 secondary 中最快的，实际: %s, %s, %s", srv, src, backup)
	}

	// 2.4 全部不可用，chooseDirectDNS 返回 unavailable（不写入 60s 缓存，由启动层无阻断兜底）
	probeFail := func(server string) (time.Duration, bool) {
		return 0, false
	}
	srv, src, backup = chooseDirectDNS([]string{"192.168.1.1"}, []string{"10.0.0.1"}, fallbacks, probeFail, 500*time.Millisecond)
	if srv != "" || src != "unavailable" || backup != "" {
		t.Fatalf("全部不可用时不能返回未验证地址，实际: %s, %s, %s", srv, src, backup)
	}

	// 2.5 同一地址同时出现在 primary、secondary 和 fallbacks 中 → probe 只被调用一次
	var callCount int32
	sharedProbe := func(server string) (time.Duration, bool) {
		if server == "223.5.5.5" {
			atomic.AddInt32(&callCount, 1)
		}
		return 20 * time.Millisecond, true
	}
	chooseDirectDNS(
		[]string{"223.5.5.5"},
		[]string{"223.5.5.5", "10.0.0.1"},
		[]string{"223.5.5.5", "119.29.29.29"},
		sharedProbe,
		500*time.Millisecond,
	)
	if count := atomic.LoadInt32(&callCount); count != 1 {
		t.Fatalf("重复地址 223.5.5.5 的 probe 必须仅被调用 1 次，实际调用了 %d 次", count)
	}
}

// 3. 缓存测试：同一 ifIndex 在 60 秒内第二次调用不会触发 probe；ifIndex 变化后会重新 probe
func TestDirectDNSCache(t *testing.T) {
	directDNSCacheMu.Lock()
	directDNSCache = directDNSCacheEntry{}
	directDNSCacheMu.Unlock()

	var probeCount int32
	mockProbe := func(server string) (time.Duration, bool) {
		atomic.AddInt32(&probeCount, 1)
		return 10 * time.Millisecond, true
	}

	currentTime := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	currentIfIndex := uint32(10)
	mockDetectDNS := func() (primary, secondary []string) {
		return []string{"192.168.1.1"}, nil
	}
	fallbacks := []string{"223.5.5.5"}

	// 第一次调用：应触发 probe
	srv1, src1, backup1 := resolveDirectDNSWithConfig(
		func() time.Time { return currentTime },
		func() uint32 { return currentIfIndex },
		mockDetectDNS,
		mockProbe,
		fallbacks,
		500*time.Millisecond,
	)
	if srv1 != "223.5.5.5" || src1 != "public" || backup1 != "192.168.1.1" {
		t.Fatalf("第一次调用解析结果异常: %s, %s, %s", srv1, src1, backup1)
	}
	if count := atomic.LoadInt32(&probeCount); count != 2 { // 192.168.1.1 + 223.5.5.5 (并发探测)
		t.Fatalf("第一次调用应执行 2 次探测 (primary + fallback)，实际: %d", count)
	}

	// 第二次调用（同一 ifIndex，30 秒后，仍在 60 秒有效期内）：不应触发 probe
	currentTime = currentTime.Add(30 * time.Second)
	srv2, src2, backup2 := resolveDirectDNSWithConfig(
		func() time.Time { return currentTime },
		func() uint32 { return currentIfIndex },
		mockDetectDNS,
		mockProbe,
		fallbacks,
		500*time.Millisecond,
	)
	if srv2 != srv1 || src2 != src1 || backup2 != backup1 {
		t.Fatalf("缓存命中时结果应与第一次一致: %s, %s", srv2, src2)
	}
	if count := atomic.LoadInt32(&probeCount); count != 2 {
		t.Fatalf("缓存有效期内第二次调用不应增加探测次数，实际: %d", count)
	}

	// 第三次调用（时间不变，但 ifIndex 改变为 20）：网卡变化，应重新触发 probe
	currentIfIndex = 20
	srv3, src3, _ := resolveDirectDNSWithConfig(
		func() time.Time { return currentTime },
		func() uint32 { return currentIfIndex },
		mockDetectDNS,
		mockProbe,
		fallbacks,
		500*time.Millisecond,
	)
	if srv3 != "223.5.5.5" || src3 != "public" {
		t.Fatalf("网卡变化后解析结果异常: %s, %s", srv3, src3)
	}
	if count := atomic.LoadInt32(&probeCount); count != 4 {
		t.Fatalf("网卡变化后应重新触发探测，探测次数应增加 2 到 4，实际: %d", count)
	}

	// 第四次调用（同一 ifIndex 20，但时间前进 61 秒，缓存已过期）：应重新触发 probe
	currentTime = currentTime.Add(61 * time.Second)
	resolveDirectDNSWithConfig(
		func() time.Time { return currentTime },
		func() uint32 { return currentIfIndex },
		mockDetectDNS,
		mockProbe,
		fallbacks,
		500*time.Millisecond,
	)
	if count := atomic.LoadInt32(&probeCount); count != 6 {
		t.Fatalf("缓存过期后应重新触发探测，探测次数应增加 2 到 6，实际: %d", count)
	}
}

func TestDirectDNSStartupPlan(t *testing.T) {
	logger := NewLogger(filepath.Join(t.TempDir(), "dns.log"))
	defer logger.Close()
	m := &SingBoxManager{logger: logger}
	state := PersistState{Settings: Settings{Tun: true, Mode: "rule"}}
	original := resolveDirectDNSPlanFunc
	origDetect := detectPhysicalDNSServersFunc
	detectPhysicalDNSServersFunc = func() ([]string, []string) { return []string{"192.168.1.1"}, nil }
	defer func() {
		resolveDirectDNSPlanFunc = original
		detectPhysicalDNSServersFunc = origDetect
	}()
	calls := 0
	resolveDirectDNSPlanFunc = func(*Logger) autoDNSPlan {
		calls++
		if calls == 2 {
			plan := defaultAutoDNSPlan()
			plan.Direct.Server, plan.BackupServer = "223.5.5.5", "119.29.29.29"
			plan.DirectSource = "public"
			return plan
		}
		return autoDNSPlan{DirectSource: "unavailable"}
	}
	plan, err := m.startupDNSPlan(state)
	if err != nil || calls != 2 || plan.Direct.Server != "223.5.5.5" || plan.BackupServer != "119.29.29.29" {
		t.Fatalf("交接后未采用第二轮复测结果：%+v，%v", plan, err)
	}
	// 两轮探测瞬时全超时：绝不报错阻断 TUN 启动，自动降级至默认国内公共主备 + 物理私网 intranet-dns
	fallback, err := m.startupDNSPlan(state)
	if err != nil || calls != 4 || fallback.Direct.Server != "223.5.5.5" || fallback.BackupServer != "1.12.12.12" || fallback.IntranetServer != "192.168.1.1" {
		t.Fatalf("两轮探测超时后应无阻断启用默认主备与私网通道，实际：%+v，err=%v", fallback, err)
	}
	// 已有上次成功运行的解析计划时，重启遇瞬时超时应保留原有主备
	m.runningDirectDNS, m.runningDNSBackup = "10.0.0.1", "10.0.0.2"
	if retained, err := m.startupDNSPlan(state); err != nil || retained.Direct.Server != "10.0.0.1" || retained.BackupServer != "10.0.0.2" {
		t.Fatalf("重启时应保留原有主备：%+v，%v", retained, err)
	}
}

// 全部探测失败后不写入缓存。
func TestDirectDNSCacheUnavailableNotCached(t *testing.T) {
	directDNSCacheMu.Lock()
	directDNSCache = directDNSCacheEntry{}
	directDNSCacheMu.Unlock()

	var probeCount int32
	failingProbe := func(server string) (time.Duration, bool) {
		atomic.AddInt32(&probeCount, 1)
		return 0, false
	}

	currentTime := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	currentIfIndex := uint32(10)
	mockDetectDNS := func() (primary, secondary []string) {
		return []string{"192.168.1.1"}, nil
	}
	fallbacks := []string{"223.5.5.5"}

	srv1, src1, _ := resolveDirectDNSWithConfig(
		func() time.Time { return currentTime },
		func() uint32 { return currentIfIndex },
		mockDetectDNS,
		failingProbe,
		fallbacks,
		200*time.Millisecond,
	)
	if srv1 != "" || src1 != "unavailable" {
		t.Fatalf("全失败时应标记不可用，实际: %s, %s", srv1, src1)
	}
	count1 := atomic.LoadInt32(&probeCount)
	if count1 == 0 {
		t.Fatal("第一次调用应当执行探测")
	}

	// 同一网卡仅过去 5 秒也必须再次探测。
	currentTime = currentTime.Add(5 * time.Second)
	srv2, src2, _ := resolveDirectDNSWithConfig(
		func() time.Time { return currentTime },
		func() uint32 { return currentIfIndex },
		mockDetectDNS,
		failingProbe,
		fallbacks,
		200*time.Millisecond,
	)
	if srv2 != "" || src2 != "unavailable" {
		t.Fatalf("第二次调用依然不可用，实际: %s, %s", srv2, src2)
	}
	count2 := atomic.LoadInt32(&probeCount)
	if count2 <= count1 {
		t.Fatalf("失败结果不应写入缓存，第二次调用必须重新触发探测 (count1=%d, count2=%d)", count1, count2)
	}
}

// 5. R2 新增：probe 中有卡住超过总超时的地址时，chooseDirectDNS 依然在超时限制内返回
func TestChooseDirectDNSTimeoutEnforced(t *testing.T) {
	hangingProbe := func(server string) (time.Duration, bool) {
		if server == "1.1.1.1" {
			time.Sleep(2 * time.Second) // 模拟卡住
			return 10 * time.Millisecond, true
		}
		if server == "223.5.5.5" {
			return 20 * time.Millisecond, true
		}
		return 0, false
	}

	// 设置超时为 100ms
	timeout := 100 * time.Millisecond
	start := time.Now()
	srv, src, backup := chooseDirectDNS(
		[]string{"1.1.1.1"}, // 卡住的 primary
		nil,
		[]string{"223.5.5.5"}, // 可用的 fallback
		hangingProbe,
		timeout,
	)
	elapsed := time.Since(start)

	// 耗时应在 100ms 左右，远小于 2 秒
	if elapsed > 500*time.Millisecond {
		t.Fatalf("探测超时未生效，耗时过长: %v (设定超时: %v)", elapsed, timeout)
	}
	// primary 卡住未在 100ms 内返回，结果应选出已响应的公共候选
	if srv != "223.5.5.5" || src != "public" || backup != "" {
		t.Fatalf("超时后未及时返回的节点不应阻塞，实际: %s, %s, %s", srv, src, backup)
	}
}

// 6. T03-3 决策函数单测
func TestDecideDirectDNSAction(t *testing.T) {
	// 6.1 runningReachable == true → Keep (即使有新解析的更优物理网卡 DNS，也绝不重启)
	if act := decideDirectDNSAction("192.168.1.1", true, "10.0.0.1", "physical"); act != directDNSKeep {
		t.Fatalf("runningReachable 为 true 时必须为 Keep，实际: %v", act)
	}

	// 6.2 resolvedSource == "default" → Keep (断网时不重启)
	if act := decideDirectDNSAction("192.168.1.1", false, "223.5.5.5", "default"); act != directDNSKeep {
		t.Fatalf("resolvedSource 为 default 时必须为 Keep，实际: %v", act)
	}

	// 6.3 resolved == running → Keep (解析相同不重启)
	if act := decideDirectDNSAction("192.168.1.1", false, "192.168.1.1", "physical"); act != directDNSKeep {
		t.Fatalf("resolved 与 running 相同时必须为 Keep，实际: %v", act)
	}

	// 6.4 running 不可用且 source 为 physical → Restart
	if act := decideDirectDNSAction("192.168.1.1", false, "10.0.0.1", "physical"); act != directDNSRestart {
		t.Fatalf("running 不可用且 source 为 physical 时必须为 Restart，实际: %v", act)
	}

	// 6.5 running 不可用且 source 为 physical-secondary → Restart
	if act := decideDirectDNSAction("192.168.1.1", false, "10.0.0.2", "physical-secondary"); act != directDNSRestart {
		t.Fatalf("running 不可用且 source 为 physical-secondary 时必须为 Restart，实际: %v", act)
	}

	// 6.6 running 不可用且 source 为 public → Restart
	if act := decideDirectDNSAction("192.168.1.1", false, "223.5.5.5", "public"); act != directDNSRestart {
		t.Fatalf("running 不可用且 source 为 public 时必须为 Restart，实际: %v", act)
	}
	if act := decideDirectDNSAction("192.168.1.1", false, "", "unavailable"); act != directDNSKeep {
		t.Fatalf("resolvedSource 为 unavailable 时必须为 Keep，实际: %v", act)
	}

	// 6.7 running 为空且 resolved 可用 → Restart
	if act := decideDirectDNSAction("", false, "192.168.1.1", "physical"); act != directDNSRestart {
		t.Fatalf("running 为空且 resolved 可用时必须为 Restart，实际: %v", act)
	}
}

// 7. T03-2 指纹比较单测
func TestNetworkFingerprintComparison(t *testing.T) {
	fpBase := networkFingerprint{
		IfIndex: 12,
		LocalIP: "192.168.1.100",
		DNS:     "192.168.1.1,192.168.1.2",
	}

	// 完全相同
	fpSame := networkFingerprint{
		IfIndex: 12,
		LocalIP: "192.168.1.100",
		DNS:     "192.168.1.1,192.168.1.2",
	}
	if !fpBase.Equal(fpSame) || fpBase != fpSame {
		t.Fatal("完全相同的指纹判定为变化")
	}

	// IfIndex 改变
	fpDiffIfIndex := fpBase
	fpDiffIfIndex.IfIndex = 15
	if fpBase.Equal(fpDiffIfIndex) || fpBase == fpDiffIfIndex {
		t.Fatal("IfIndex 改变应判定为变化")
	}

	// LocalIP 改变
	fpDiffIP := fpBase
	fpDiffIP.LocalIP = "192.168.1.101"
	if fpBase.Equal(fpDiffIP) || fpBase == fpDiffIP {
		t.Fatal("LocalIP 改变应判定为变化")
	}

	// DNS 改变
	fpDiffDNS := fpBase
	fpDiffDNS.DNS = "192.168.1.1,8.8.8.8"
	if fpBase.Equal(fpDiffDNS) || fpBase == fpDiffDNS {
		t.Fatal("DNS 改变应判定为变化")
	}
}

// 8. T03-2 缓存清空单测
func TestInvalidateDirectDNSCache(t *testing.T) {
	now := time.Now()
	directDNSCacheMu.Lock()
	directDNSCache = directDNSCacheEntry{
		ifIndex:   10,
		server:    "192.168.1.1",
		source:    "physical",
		expiresAt: now.Add(60 * time.Second),
	}
	directDNSCacheMu.Unlock()

	invalidateDirectDNSCache()

	directDNSCacheMu.Lock()
	clearedServer := directDNSCache.server
	directDNSCacheMu.Unlock()

	if clearedServer != "" {
		t.Fatalf("invalidateDirectDNSCache 后缓存 server 应为空，实际: %s", clearedServer)
	}
}

// 9. T03-4 健康检查接入逻辑单测
func TestDirectDNSHealthCheckerScenarios(t *testing.T) {
	baseTime := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)

	// 9.1 指纹从 A 变为 B，resolve 返回新地址 → restart 被调用 1 次
	t.Run("FingerprintChangedRestartsOnce", func(t *testing.T) {
		fpA := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		fpB := networkFingerprint{IfIndex: 20, LocalIP: "10.0.0.10", DNS: "10.0.0.1"}

		currentFP := fpA
		var restartCount int32
		var sleptDuration time.Duration

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return currentFP },
			probeDNS: func(server string) (time.Duration, bool) {
				if server == "192.168.1.1" {
					return 0, false
				}
				return 10 * time.Millisecond, true
			},
			resolvePlan: func() (string, string) {
				return "10.0.0.1", "physical"
			},
			restart: func(server, _ string) error {
				if server != "10.0.0.1" {
					t.Fatalf("未采用本轮选定的 DNS：%s", server)
				}
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS: func() string { return "192.168.1.1" },
			now:        func() time.Time { return baseTime },
			sleep: func(d time.Duration) {
				sleptDuration = d
			},
		}

		// 第一次执行：只记录指纹，不动作
		restarted := checker.CheckHealth()
		if restarted || atomic.LoadInt32(&restartCount) != 0 {
			t.Fatalf("第一次记录指纹不应重启，实际: restarted=%v, count=%d", restarted, restartCount)
		}

		// 网络切换为 B
		currentFP = fpB
		restarted = checker.CheckHealth()
		if !restarted || atomic.LoadInt32(&restartCount) != 1 {
			t.Fatalf("指纹从 A 变 B 且 resolve 新地址时应重启 1 次，实际: restarted=%v, count=%d", restarted, restartCount)
		}
		if sleptDuration != 3*time.Second {
			t.Fatalf("指纹变化后应等待 3 秒稳定，实际: %v", sleptDuration)
		}
	})

	// 9.2 指纹不变且未强制重选 → 纯事件驱动 0 发包、0 resolve、0 重启
	t.Run("SteadyFingerprintZeroPeriodicProbes", func(t *testing.T) {
		fp := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		var probeCount, resolveCount, restartCount int32

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return fp },
			probeDNS: func(server string) (time.Duration, bool) {
				atomic.AddInt32(&probeCount, 1)
				return 0, false
			},
			resolvePlan: func() (string, string) {
				atomic.AddInt32(&resolveCount, 1)
				return "223.5.5.5", "public"
			},
			restart: func(string, string) error {
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS: func() string { return "192.168.1.1" },
			now:        func() time.Time { return baseTime },
		}

		for i := 0; i < 10; i++ {
			if checker.CheckHealth() {
				t.Fatal("稳定网络指纹下不应触发重启")
			}
		}
		if atomic.LoadInt32(&probeCount) != 0 || atomic.LoadInt32(&resolveCount) != 0 || atomic.LoadInt32(&restartCount) != 0 {
			t.Fatalf("稳定指纹未触发事件时必须 0 探测，实际 probe=%d resolve=%d restart=%d", probeCount, resolveCount, restartCount)
		}
	})

	// 9.3 resolve 返回 default → 不 restart
	t.Run("ResolveDefaultDoesNotRestart", func(t *testing.T) {
		fpA := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		fpB := networkFingerprint{IfIndex: 20, LocalIP: "10.0.0.10", DNS: "10.0.0.1"}

		currentFP := fpA
		var restartCount int32

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return currentFP },
			probeDNS: func(server string) (time.Duration, bool) {
				return 0, false
			},
			resolvePlan: func() (string, string) {
				return "223.5.5.5", "default"
			},
			restart: func(string, string) error {
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS: func() string { return "192.168.1.1" },
			now:        func() time.Time { return baseTime },
		}

		checker.CheckHealth()
		currentFP = fpB
		restarted := checker.CheckHealth()
		if restarted || atomic.LoadInt32(&restartCount) != 0 {
			t.Fatalf("resolve 返回 default 时断网，绝不应重启内核，实际: restarted=%v, restartCount=%d", restarted, restartCount)
		}
	})

	// 9.4 距离上次重启不足 20 秒 → 不 restart
	t.Run("ThrottledUnder20Seconds", func(t *testing.T) {
		fpA := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		fpB := networkFingerprint{IfIndex: 20, LocalIP: "10.0.0.10", DNS: "10.0.0.1"}

		currentFP := fpA
		var restartCount int32
		lastRestart := baseTime.Add(-10 * time.Second)

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return currentFP },
			probeDNS: func(server string) (time.Duration, bool) {
				return 0, false
			},
			resolvePlan: func() (string, string) {
				return "10.0.0.1", "physical"
			},
			restart: func(string, string) error {
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS:     func() string { return "192.168.1.1" },
			now:            func() time.Time { return baseTime },
			getLastRestart: func() time.Time { return lastRestart },
		}

		checker.CheckHealth()
		currentFP = fpB
		restarted := checker.CheckHealth()
		if restarted || atomic.LoadInt32(&restartCount) != 0 {
			t.Fatalf("距离上次重启不足 20 秒时不应重启，实际: restarted=%v, restartCount=%d", restarted, restartCount)
		}
	})

	// 9.5 唤醒后的第一次检查 → 即使指纹未变也会执行“重新选择”：
	//     运行中的 DNS 可达时直接 Keep（不 resolve）；不可达时才 resolve。
	t.Run("ResumeForcesReselectEvenIfFingerprintUnchanged", func(t *testing.T) {
		fp := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		var resolveCount, probeCount, restartCount int32
		reachable := true

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return fp },
			probeDNS: func(server string) (time.Duration, bool) {
				atomic.AddInt32(&probeCount, 1)
				return 10 * time.Millisecond, reachable
			},
			resolvePlan: func() (string, string) {
				atomic.AddInt32(&resolveCount, 1)
				return "10.0.0.1", "physical"
			},
			restart: func(string, string) error {
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS: func() string { return "192.168.1.1" },
			now:        func() time.Time { return baseTime },
		}

		checker.CheckHealth()
		if atomic.LoadInt32(&resolveCount) != 0 || atomic.LoadInt32(&probeCount) != 0 {
			t.Fatalf("初始指纹不应触发探测或 resolve，实际 probe=%d resolve=%d", probeCount, resolveCount)
		}

		// 唤醒：运行中的 DNS 仍可达 → 只探测一次，不 resolve，不重启
		checker.SetForceReselect()
		checker.CheckHealth()
		if atomic.LoadInt32(&probeCount) != 1 {
			t.Fatalf("唤醒后应探测一次运行中的 DNS，实际 probe=%d", probeCount)
		}
		if atomic.LoadInt32(&resolveCount) != 0 || atomic.LoadInt32(&restartCount) != 0 {
			t.Fatalf("运行中的 DNS 可达时不应 resolve/重启，实际 resolve=%d restart=%d", resolveCount, restartCount)
		}

		// 第三轮周期检查与唤醒重叠，不应重复查询。
		checker.SetForceReselect()
		checker.CheckHealth()
		if probeCount != 2 || resolveCount != 0 || restartCount != 0 {
			t.Fatalf("周期和唤醒重叠时应只增加一次检查，实际 probe=%d resolve=%d restart=%d", probeCount, resolveCount, restartCount)
		}

		// 再次唤醒：运行中的 DNS 不可达 → resolve 并重启
		reachable = false
		checker.SetForceReselect()
		checker.CheckHealth()
		if atomic.LoadInt32(&resolveCount) != 1 {
			t.Fatalf("唤醒后运行中的 DNS 不可达时必须 resolve，实际 resolve=%d", resolveCount)
		}
		if atomic.LoadInt32(&restartCount) != 1 {
			t.Fatalf("唤醒后运行中的 DNS 不可达且 resolve 到新地址时应重启 1 次，实际 %d", restartCount)
		}
	})

	// 9.7 稳定网络模拟 1 小时：0 次探测、0 次 resolve、0 次重启
	t.Run("StableNetworkOneHourZeroRestarts", func(t *testing.T) {
		fp := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		var resolveCount, restartCount, probeCount int32
		currTime := baseTime

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return fp },
			probeDNS: func(server string) (time.Duration, bool) {
				atomic.AddInt32(&probeCount, 1)
				return 0, false
			},
			resolvePlan: func() (string, string) {
				n := atomic.AddInt32(&resolveCount, 1)
				return fmt.Sprintf("10.0.0.%d", n), "physical"
			},
			restart: func(string, string) error {
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS: func() string { return "223.5.5.5" },
			now:        func() time.Time { return currTime },
			sleep:      func(time.Duration) {},
		}

		for i := 0; i < 180; i++ {
			checker.CheckHealth()
			currTime = currTime.Add(20 * time.Second)
		}
		if got := atomic.LoadInt32(&probeCount); got != 0 {
			t.Fatalf("稳定网络 1 小时内事件驱动检查应 0 次发包，实际 %d 次", got)
		}
		if got := atomic.LoadInt32(&resolveCount); got != 0 {
			t.Fatalf("稳定网络下不应触发 resolve，实际 %d 次", got)
		}
		if got := atomic.LoadInt32(&restartCount); got != 0 {
			t.Fatalf("稳定网络下重启次数必须为 0，实际 %d 次", got)
		}
	})

	// 9.8 指纹变化，但运行中的 DNS 在新网络仍可达 → 不 resolve、不重启
	t.Run("FingerprintChangedButRunningReachableKeeps", func(t *testing.T) {
		fpA := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		fpB := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.23", DNS: "192.168.1.1"}
		currentFP := fpA
		var resolveCount, restartCount int32

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return currentFP },
			probeDNS:       func(server string) (time.Duration, bool) { return 10 * time.Millisecond, true },
			resolvePlan: func() (string, string) {
				atomic.AddInt32(&resolveCount, 1)
				return "10.0.0.1", "physical"
			},
			restart: func(string, string) error {
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS: func() string { return "192.168.1.1" },
			now:        func() time.Time { return baseTime },
			sleep:      func(time.Duration) {},
		}

		checker.CheckHealth()
		currentFP = fpB
		checker.CheckHealth()
		if got := atomic.LoadInt32(&restartCount); got != 0 {
			t.Fatalf("运行中的 DNS 仍可达时不应重启，实际 %d 次", got)
		}
		if got := atomic.LoadInt32(&resolveCount); got != 0 {
			t.Fatalf("运行中的 DNS 仍可达时不应 resolve，实际 %d 次", got)
		}
	})

	// 9.9 1 小时内频繁网络事件触发第 4 次需要重启 → 不重启并暂停；之后再次网络指纹变化 → 解除暂停
	t.Run("HourlyRestartCapPausesUntilNetworkChange", func(t *testing.T) {
		currentFP := networkFingerprint{IfIndex: 10, LocalIP: "192.168.1.10", DNS: "192.168.1.1"}
		var restartCount int32
		var errorLogs int32
		currTime := baseTime
		running := "192.168.1.1"
		next := 0

		checker := &directDNSHealthChecker{
			getFingerprint: func() networkFingerprint { return currentFP },
			probeDNS:       func(server string) (time.Duration, bool) { return 0, false },
			resolvePlan: func() (string, string) {
				next++
				return fmt.Sprintf("10.0.0.%d", next), "public"
			},
			restart: func(string, string) error {
				atomic.AddInt32(&restartCount, 1)
				return nil
			},
			runningDNS: func() string { return running },
			now:        func() time.Time { return currTime },
			sleep:      func(time.Duration) {},
			logError: func(format string, args ...any) {
				atomic.AddInt32(&errorLogs, 1)
			},
		}

		checker.CheckHealth() // 记录初始指纹
		for i := 1; i <= 5; i++ {
			currTime = currTime.Add(30 * time.Second)
			currentFP.LocalIP = fmt.Sprintf("192.168.1.%d", 10+i)
			checker.CheckHealth()
			if checker.AutoSwitchPaused() {
				break
			}
		}
		if got := atomic.LoadInt32(&restartCount); got != directDNSMaxRestartsPerHour {
			t.Fatalf("1 小时内最多重启 %d 次，实际 %d 次", directDNSMaxRestartsPerHour, got)
		}
		if !checker.AutoSwitchPaused() {
			t.Fatalf("超过上限后应进入暂停状态")
		}
		if got := atomic.LoadInt32(&errorLogs); got != 1 {
			t.Fatalf("进入暂停时应记 1 条 Error 日志，实际 %d 条", got)
		}

		// 暂停期间无新事件不会重启
		for i := 0; i < 5; i++ {
			currTime = currTime.Add(30 * time.Second)
			checker.CheckHealth()
		}
		if got := atomic.LoadInt32(&restartCount); got != directDNSMaxRestartsPerHour {
			t.Fatalf("暂停期间不应重启，实际累计 %d 次", got)
		}

		// 物理网卡变化 → 解除暂停并允许再次切换
		currentFP = networkFingerprint{IfIndex: 20, LocalIP: "10.0.0.10", DNS: "10.0.0.1"}
		currTime = currTime.Add(30 * time.Second)
		checker.CheckHealth()
		if checker.AutoSwitchPaused() {
			t.Fatalf("指纹变化后应解除暂停")
		}
		if got := atomic.LoadInt32(&restartCount); got != directDNSMaxRestartsPerHour+1 {
			t.Fatalf("解除暂停后应允许重启，实际累计 %d 次", got)
		}
	})

	// 9.6 同一未重启原因 5 分钟内只记一次
	t.Run("NoRestartLoggingThrottled5Minutes", func(t *testing.T) {
		var loggedReasons []string
		currTime := baseTime

		checker := &directDNSHealthChecker{
			now: func() time.Time { return currTime },
			logInfo: func(format string, args ...any) {
				loggedReasons = append(loggedReasons, format)
			},
		}

		reason := "网络可能未连通，暂不切换"
		checker.logNoRestartThrottled(reason, currTime)
		if len(loggedReasons) != 1 {
			t.Fatalf("第一次应记录日志，实际条数: %d", len(loggedReasons))
		}

		currTime = currTime.Add(1 * time.Minute)
		checker.logNoRestartThrottled(reason, currTime)
		if len(loggedReasons) != 1 {
			t.Fatalf("5 分钟内相同原因不应重复记录，实际条数: %d", len(loggedReasons))
		}

		currTime = currTime.Add(5 * time.Minute)
		checker.logNoRestartThrottled(reason, currTime)
		if len(loggedReasons) != 2 {
			t.Fatalf("5 分钟后应允许记录相同原因，实际条数: %d", len(loggedReasons))
		}
	})
}

// 10. T03-1 / Section 3-4 RunningDirectDNS() 测试
func TestSingBoxManagerRunningDirectDNS(t *testing.T) {
	manager := NewSingBoxManager(t.TempDir(), "sing-box.exe", "sing-box.json", filepath.Join(t.TempDir(), "cache.db"), nil)

	// 初始状态为空
	if got := manager.RunningDirectDNS(); got != "" {
		t.Fatalf("初始 RunningDirectDNS 必须为空，实际: %s", got)
	}

	// 模拟启动成功赋值
	manager.mu.Lock()
	manager.runningDirectDNS = "192.168.1.1"
	manager.mu.Unlock()

	if got := manager.RunningDirectDNS(); got != "192.168.1.1" {
		t.Fatalf("启动后 RunningDirectDNS 必须返回本次使用的 plan，实际: %s", got)
	}

	// 模拟停止清空
	manager.mu.Lock()
	manager.stopLocked(false, false, false)
	manager.mu.Unlock()

	if got := manager.RunningDirectDNS(); got != "" {
		t.Fatalf("停止后 RunningDirectDNS 必须清空为空字符串，实际: %s", got)
	}
}
