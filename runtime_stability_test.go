package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestModeConnectionIDsPreserveMappings(t *testing.T) {
	snapshot := ConnectionsSnapshot{Connections: []ConnectionItem{
		{ID: "mapped", Chains: []string{"proxy", "proxy-map-out-1"}},
		{ID: "regular", Chains: []string{"node", "proxy"}},
		{ID: "local", Chains: []string{"direct"}},
		{ID: "unknown"},
	}}
	for mode, expected := range map[string]string{"rule": "regular", "global": "local"} {
		if ids := modeConnectionIDs(snapshot, mode, "node"); !slices.Equal(ids, []string{expected}) {
			t.Fatalf("切换到 %s 时清理范围错误：%v", mode, ids)
		}
	}
}

func TestHotSwitch3000MockNodes(t *testing.T) {
	root := t.TempDir()
	logger := NewLogger(filepath.Join(root, "test.log"))
	defer logger.Close()
	state := benchmarkState(3000)
	// 仅验证选择器与落盘，不启动真实进程，也不访问出网服务。
	state.Settings.MixedPort = 0
	store := &Store{state: state, selectionPath: filepath.Join(root, "selection.dat")}
	manager := &SingBoxManager{
		cmd:                 &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}},
		runtimeOutboundTags: runtimeOutboundTagSet(state.Nodes),
	}
	defer func() {
		manager.mu.Lock()
		defer manager.mu.Unlock()
		if manager.selectionTimer != nil {
			manager.selectionTimer.Stop()
			manager.selectionTimer = nil
		}
	}()
	app := &App{store: store, logger: logger, manager: manager}
	var actual atomic.Value
	actual.Store(state.SelectedID)
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/proxies/proxy" {
			t.Errorf("热切换不应访问 %s", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPut {
			var body struct{ Name string }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writes.Add(1)
			actual.Store(body.Name)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"now": actual.Load()})
	}))
	defer server.Close()
	original := clashAPIAddress
	clashAPIAddress = server.Listener.Addr().String()
	defer func() { clashAPIAddress = original }()
	var seq uint64
	for _, tun := range []bool{false, true} {
		for _, mode := range []string{"global", "rule"} {
			store.state.Settings.SystemProxy, store.state.Settings.Tun = !tun, tun
			store.state.Settings.Mode = mode
			var samples []time.Duration
			for range 100 {
				seq++
				id := state.Nodes[int(seq)*997%len(state.Nodes)].ID
				start := time.Now()
				if err := app.SelectNodeRequest(id, seq); err != nil {
					t.Fatal(err)
				}
				samples = append(samples, time.Since(start))
				if actual.Load() != id || store.state.SelectedID != id || writes.Load() != int32(seq) {
					t.Fatalf("第 %d 次切换结果不一致或有多余请求", seq)
				}
			}
			slices.Sort(samples)
			t.Logf("TUN=%v，模式=%s，100 次模拟切换：P50=%v，P95=%v", tun, mode, samples[49], samples[94])
		}
	}
}

func TestDNSRecheckSupersededByUser(t *testing.T) {
	state := benchmarkState(1)
	state.Settings.ProxyMap, state.Settings.ProxyMapDetour = true, true
	state.Settings.MixedPort = 0
	state.Nodes[0].Address = "192.0.2.10"
	state.Nodes[0].Outbound = map[string]any{"server": "Entry.Example."}
	api := httptest.NewServer(http.NotFoundHandler())
	defer api.Close()
	original := clashAPIAddress
	clashAPIAddress = api.Listener.Addr().String()
	defer func() { clashAPIAddress = original }()
	manager := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}, runningDirectDNS: "192.0.2.1"}
	app := &App{store: &Store{state: state}, manager: manager}
	app.recordProxyProbeResult(state.Settings, false)
	if app.recentOutage() {
		t.Fatal("单次失败不能触发恢复")
	}
	app.recordProxyProbeResult(state.Settings, false)
	checker := newDirectDNSHealthChecker(app)
	checker.getFingerprint = func() networkFingerprint { return networkFingerprint{} }
	checker.invalidateCache = nil
	checker.probeHost = func(server, host string) (time.Duration, bool) {
		if host != "entry.example" {
			t.Fatalf("未使用实际出站域名：%s", host)
		}
		return 0, server == "192.0.2.2"
	}
	checker.resolvePlan = func() (string, string) { return "192.0.2.2", "physical" }
	checker.tryLockProxyOp = func() bool {
		app.preemptBackgroundChecks()
		return app.proxyOpMu.TryLock()
	}
	checker.restart = func(string, string) error {
		t.Fatal("已过期的 DNS 决策不得重启内核")
		return nil
	}
	checker.SetForceReselect()
	if checker.CheckHealth() {
		t.Fatal("不应切换 DNS")
	}
	if app.operationEpoch.Load() == 0 || app.recoveryInProgress.Load() {
		t.Fatal("未执行手动抢占，或恢复标记未释放")
	}
}

func TestVerifiedSelectorReadback(t *testing.T) {
	for _, tc := range []struct {
		name            string
		applyAt, writes int32
	}{
		{"立即生效", 1, 1}, {"第二次才生效", 2, 2}, {"始终不生效", 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var writes, reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/proxies/proxy" {
					t.Errorf("出现无关操作：%s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				switch r.Method {
				case http.MethodPut:
					writes.Add(1)
					w.WriteHeader(http.StatusNoContent)
				case http.MethodGet:
					reads.Add(1)
					if tc.applyAt > 0 && writes.Load() >= tc.applyAt {
						io.WriteString(w, `{"now":"new"}`)
					} else {
						io.WriteString(w, `{"now":"old"}`)
					}
				default:
					t.Errorf("意外请求：%s", r.Method)
				}
			}))
			defer server.Close()
			original := clashAPIAddress
			clashAPIAddress = server.Listener.Addr().String()
			defer func() { clashAPIAddress = original }()
			manager := &SingBoxManager{}
			committed := false
			err := switchOutboundThenCommit("new", manager.CurrentOutbound, manager.SelectOutboundVerified, func() error {
				committed = true
				return nil
			})
			if committed != (tc.applyAt > 0) || (err == nil) != committed || writes.Load() != tc.writes || reads.Load() < 2 {
				t.Fatalf("提交=%v，写=%d，读=%d，错误=%v", committed, writes.Load(), reads.Load(), err)
			}
			if tc.applyAt == 1 && reads.Load() != 2 {
				t.Fatal("正常切换只需一次原值读取和一次目标确认")
			}
		})
	}
}

func TestCandidateValidationAndRollbackFailure(t *testing.T) {
	actual := "old"
	err := switchOutboundThenCommit("new", func() (string, error) { return actual, nil }, func(tag string) error {
		if tag == "old" {
			return errors.New("回滚失败")
		}
		actual = tag
		return nil
	}, func() error { return context.Canceled })
	if !errors.Is(err, errSelectionUnknown) || !errors.Is(err, context.Canceled) || actual != "new" {
		t.Fatalf("验证取消且回滚失败时必须中止后续切换：%v", err)
	}
}

func TestQueuedSelectionSuperseded(t *testing.T) {
	app := &App{store: &Store{}, selectionRequestSeq: 10}
	if err := app.SelectNodeRequest("old", 9); err == nil || app.operationEpoch.Load() != 0 {
		t.Fatal("迟到请求不应抢占新操作")
	}
	app.proxyOpMu.Lock()
	defer app.proxyOpMu.Unlock()
	done := make(chan error, 1)
	go func() { done <- app.SelectNodeRequest("new", 11) }()
	until := time.Now().Add(time.Second)
	for app.operationEpoch.Load() == 0 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	app.preemptBackgroundChecks()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "过期") {
			t.Fatalf("排队中的选择未被取消：%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("过期选择仍在等待操作锁")
	}
}

func TestProxyPortsShareDeadline(t *testing.T) {
	var ports []int
	for range 8 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		ports = append(ports, ln.Addr().(*net.TCPAddr).Port)
	}
	start := time.Now()
	err := waitProxyPortsFree(append(ports, ports...), 120*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "8 个端口") || time.Since(start) > 700*time.Millisecond {
		t.Fatalf("未按共享截止时间去重等待：%v，耗时 %v", err, time.Since(start))
	}
}

func TestProxyMapPortChecksCoverMiddlePort(t *testing.T) {
	listeners := make([]net.Listener, 0, 3)
	ports := make([]int, 0, 3)
	for range 3 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("创建测试监听端口失败：%v", err)
		}
		listeners = append(listeners, listener)
		port, err := strconv.Atoi(strings.TrimPrefix(listener.Addr().String(), "127.0.0.1:"))
		if err != nil {
			t.Fatalf("读取测试监听端口失败：%v", err)
		}
		ports = append(ports, port)
	}
	defer func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}()

	if port := firstUnboundTCPPort("127.0.0.1", ports); port != 0 {
		t.Fatalf("全部端口监听时不应报告异常端口，实际：%d", port)
	}
	if err := listeners[1].Close(); err != nil {
		t.Fatalf("关闭中间测试端口失败：%v", err)
	}
	if port := firstUnboundTCPPort("127.0.0.1", ports); port != ports[1] {
		t.Fatalf("应检测到中间端口 %d，实际：%d", ports[1], port)
	}
}

func TestRunCommandOutputTimeout(t *testing.T) {
	if os.Getenv("SANTIAN_COMMAND_TIMEOUT_HELPER") == "1" {
		time.Sleep(3 * time.Second)
		return
	}

	started := time.Now()
	_, err := runCommandOutputWithEnvTimeout(
		150*time.Millisecond,
		map[string]string{"SANTIAN_COMMAND_TIMEOUT_HELPER": "1"},
		os.Args[0],
		"-test.run=^TestRunCommandOutputTimeout$",
	)
	if err == nil || !strings.Contains(err.Error(), "命令执行超时") {
		t.Fatalf("应返回命令执行超时，实际：%v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("命令超时返回过慢：%s", elapsed)
	}
}

func TestWaitOutputReadersTimeout(t *testing.T) {
	done := make(chan struct{}, 2)
	done <- struct{}{}
	done <- struct{}{}
	if !waitOutputReaders(done, 2, 100*time.Millisecond) {
		t.Fatal("已完成的输出读取不应超时")
	}

	started := time.Now()
	if waitOutputReaders(make(chan struct{}), 1, 50*time.Millisecond) {
		t.Fatal("未完成的输出读取应返回超时")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("输出读取超时返回过慢：%s", elapsed)
	}
}

func TestSwitchOutboundThenCommitSwitchesBeforeCommit(t *testing.T) {
	actual := "old"
	order := make([]string, 0, 2)
	err := switchOutboundThenCommit(
		"new",
		func() (string, error) { return actual, nil },
		func(tag string) error {
			order = append(order, "switch:"+tag)
			actual = tag
			return nil
		},
		func() error {
			order = append(order, "commit")
			if actual != "new" {
				t.Fatalf("提交前实际出站节点应已切换，实际：%s", actual)
			}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("切换节点失败：%v", err)
	}
	if got := strings.Join(order, ","); got != "switch:new,commit" {
		t.Fatalf("节点切换顺序错误：%s", got)
	}
}

func TestSwitchOutboundThenCommitDoesNotCommitWhenAPISelectionFails(t *testing.T) {
	committed := false
	err := switchOutboundThenCommit(
		"new",
		func() (string, error) { return "old", nil },
		func(string) error { return errors.New("selector 未切换") },
		func() error {
			committed = true
			return nil
		},
	)
	if err == nil || !strings.Contains(err.Error(), "Clash API 切换失败") {
		t.Fatalf("应返回 Clash API 切换失败，实际：%v", err)
	}
	if committed {
		t.Fatal("Clash API 切换失败时不应提交已选择状态")
	}
}

func TestSwitchOutboundThenCommitRollsBackWhenCommitFails(t *testing.T) {
	actual := "old"
	err := switchOutboundThenCommit(
		"new",
		func() (string, error) { return actual, nil },
		func(tag string) error {
			actual = tag
			return nil
		},
		func() error { return errors.New("磁盘写入失败") },
	)
	if err == nil || !strings.Contains(err.Error(), "实际出站已回滚") {
		t.Fatalf("应返回保存失败并说明已回滚，实际：%v", err)
	}
	if actual != "old" {
		t.Fatalf("保存失败后应恢复原出站节点，实际：%s", actual)
	}
}

func TestConfirmOutboundSelectionSendsCommandOnceAndPolls(t *testing.T) {
	selectCount := 0
	readCount := 0
	err := confirmOutboundSelection(
		"new",
		func() error {
			selectCount++
			return nil
		},
		func() (string, error) {
			readCount++
			if readCount < 3 {
				return "old", nil
			}
			return "new", nil
		},
		200*time.Millisecond,
		time.Millisecond,
	)
	if err != nil {
		t.Fatalf("selector 延迟更新不应判定失败：%v", err)
	}
	if selectCount != 1 {
		t.Fatalf("切换命令发送次数 = %d，期望 1", selectCount)
	}
}

func TestConfirmOutboundSelectionAcceptsAppliedCommandAfterEOF(t *testing.T) {
	err := confirmOutboundSelection(
		"new",
		func() error { return io.EOF },
		func() (string, error) { return "new", nil },
		50*time.Millisecond,
		time.Millisecond,
	)
	if err != nil {
		t.Fatalf("命令返回 EOF 但 selector 已切换时应成功：%v", err)
	}
}

func TestRetryableClashAPIErrorsIncludeTransientFailures(t *testing.T) {
	for _, err := range []error{
		io.EOF,
		errors.New("context deadline exceeded"),
		errors.New("An existing connection was forcibly closed by the remote host"),
	} {
		if !isRetryableClashAPIError(err) {
			t.Fatalf("Clash API 瞬时错误应允许重试：%v", err)
		}
	}
}

func TestLockProxyOperationTimeout(t *testing.T) {
	app := &App{}
	app.proxyOpMu.Lock()
	started := time.Now()
	if app.lockProxyOperation(50 * time.Millisecond) {
		t.Fatal("代理操作锁被占用时不应获取成功")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("等待代理操作锁返回过慢：%s", elapsed)
	}
	app.proxyOpMu.Unlock()

	if !app.lockProxyOperation(50 * time.Millisecond) {
		t.Fatal("代理操作锁空闲时应获取成功")
	}
	app.proxyOpMu.Unlock()
}

func TestOwnCoreProcessRequiresExactPath(t *testing.T) {
	root := t.TempDir()
	ownCore := filepath.Join(root, "bin", "sing-box.exe")
	otherCore := filepath.Join(root, "v2rayN", "sing-box.exe")
	app := &App{manager: NewSingBoxManager(root, ownCore, "", "", nil)}

	if !app.isOwnCoreProcess(portProcess{PID: 100, Name: "sing-box.exe", Path: ownCore}) {
		t.Fatal("完整路径一致时应识别为本软件内核")
	}
	if app.isOwnCoreProcess(portProcess{PID: 101, Name: "sing-box.exe", Path: otherCore}) {
		t.Fatal("其他软件的同名 sing-box 不应识别为本软件内核")
	}
	if app.isOwnCoreProcess(portProcess{PID: 102, Name: "sing-box.exe"}) {
		t.Fatal("无法读取路径时不得仅按进程名判定为本软件内核")
	}
}
