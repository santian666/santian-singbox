package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func TestVerifyLocalProxyConnectivityAcceptsAnyHealthyProbe(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxyServer.Close()

	port := testServerPort(t, proxyServer.URL)
	err := verifyLocalProxyConnectivityURLs(port, time.Second, []string{
		"http://probe.invalid/fail",
		"http://probe.invalid/ok",
	})
	if err != nil {
		t.Fatalf("存在可用验证地址时不应失败：%v", err)
	}
}

func TestVerifyLocalProxyConnectivityRejectsProxyFailures(t *testing.T) {
	proxyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/generate_204" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer proxyServer.Close()

	port := testServerPort(t, proxyServer.URL)
	if err := verifyLocalProxyConnectivityURLs(port, time.Second, []string{"http://probe.invalid/fail"}); err == nil {
		t.Fatal("代理返回 5xx 时应判定实际出网失败")
	}
	if err := verifyLocalProxyConnectivityURLs(port, time.Second, []string{"http://probe.invalid/generate_204"}); err == nil {
		t.Fatal("入口返回登录页面不能算出网成功")
	}
}

func TestProxyPathRecheck(t *testing.T) {
	var attempts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if r.URL.Query().Get("url") == tunConnectivityProbeURLs[0] {
			w.WriteHeader(http.StatusGatewayTimeout)
			w.Write([]byte(`{"message":"Timeout"}`))
			return
		}
		w.Write([]byte(`{"delay":61}`))
	}))
	defer api.Close()
	original := clashAPIAddress
	clashAPIAddress = api.Listener.Addr().String()
	defer func() { clashAPIAddress = original }()
	mgr := &SingBoxManager{cmd: &exec.Cmd{Process: &os.Process{Pid: 0x7fffffff}}}
	r := mgr.probeProxyPath(context.Background(), Settings{}, time.Second)
	if r.delayMS != 61 || attempts.Load() != 2 || r.selector != nil || r.mixed == nil || r.outboundFailed() || r.err() == nil {
		t.Fatalf("备用站点或本地入口误判：%+v", r)
	}
	r.selector = errors.New("超时")
	if !r.outboundFailed() {
		t.Fatal("双路失败未识别")
	}
	r.system = errors.New("系统入口未生效")
	if r.outboundFailed() || r.err() == nil {
		t.Fatal("系统入口异常不应触发换节点")
	}
}

func TestTunRecoveryRequiresConfirmedFault(t *testing.T) {
	app := &App{}
	state := PersistState{SelectedID: "node-a"}
	for _, code := range []string{"MISSING_ADAPTER", "MISSING_ROUTE:192.0.2.0/24", "MISSING_DNS"} {
		if !app.recoverMissingTun(context.Background(), 123, state, code) || app.tunFault.attempted {
			t.Fatal("首次故障或故障类型变化必须先复核")
		}
	}
	if app.recoverMissingTun(context.Background(), 123, state, "网卡读取失败") || app.tunFault.code != "" {
		t.Fatal("Windows 查询失败不能重建网卡")
	}
	app.lastHealthRestart = time.Now()
	app.tunFault = tunFaultState{pid: 123, id: state.SelectedID, code: "MISSING_DNS", first: time.Now().Add(-time.Minute)}
	if app.recoverMissingTun(context.Background(), 123, state, "MISSING_DNS") {
		t.Fatal("限频期间不应再次恢复")
	}
}

func testServerPort(t *testing.T, rawURL string) int {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	_, portText, err := net.SplitHostPort(parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatal(err)
	}
	return port
}
