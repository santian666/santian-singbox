package main

import (
	"errors"
	"strings"
	"testing"
)

func TestNetworkToolKeepsPartialFailure(t *testing.T) {
	result := NetworkToolResult{Success: true}
	result.step("内核 DNS", errors.New("HTTP 404"))
	result.step("系统 DNS", nil)
	if result.Success || result.ExitCode == 0 || !strings.Contains(result.Output, "404") || !strings.Contains(result.Output, "系统 DNS") {
		t.Fatalf("分项结果错误：%+v", result)
	}
}

func TestClearTestDNSCache(t *testing.T) {
	tcpPingDNSCache.Lock()
	tcpPingDNSCache.items["example.invalid"] = tcpPingDNSCacheItem{ip: "192.0.2.1"}
	tcpPingDNSCache.Unlock()
	clearTestDNSCache()
	tcpPingDNSCache.RLock()
	defer tcpPingDNSCache.RUnlock()
	if _, found := tcpPingDNSCache.items["example.invalid"]; found {
		t.Fatal("测速仍保留清理前的解析结果")
	}
}

func TestLocalSpeedtestHTTPProxyDoesNotFallbackToDirect(t *testing.T) {
	env, _, err := (&App{}).localSpeedtestEnv("http_proxy")
	if err == nil || env != nil {
		t.Fatalf("HTTP 代理不可用时不得回退直连：env=%v err=%v", env, err)
	}
}
