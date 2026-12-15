package main

import "testing"

func TestBatch5WinHTTPDirectDetection(t *testing.T) {
	directCases := []string{
		"Current WinHTTP proxy settings:\r\n\r\n    Direct access (no proxy server).\r\n",
		"当前的 WinHTTP 代理服务器设置:\r\n\r\n    直接访问(没有代理服务器)。\r\n",
	}
	for _, out := range directCases {
		if !isWinHTTPProxyDirectOutput(out) {
			t.Fatalf("expected direct WinHTTP output to be recognized as clean: %q", out)
		}
	}

	activeCases := []string{
		"Current WinHTTP proxy settings:\r\n    Proxy Server(s) :  127.0.0.1:20808\r\n    Bypass List     :  (none)\r\n",
		"当前的 WinHTTP 代理服务器设置:\r\n    代理服务器:  127.0.0.1:20808\r\n",
		"当前的 WinHTTP 代理服务器设置:\r\n    代理服务器 :  127.0.0.1:20808\r\n    绕过列表  :  (无)\r\n",
		"",
	}
	for _, out := range activeCases {
		if isWinHTTPProxyDirectOutput(out) {
			t.Fatalf("expected active or empty WinHTTP output NOT to be recognized as clean: %q", out)
		}
	}
}

func TestBatch5WindowsNetshIPResetPartialFailure(t *testing.T) {
	win11EN := "Resetting Interface, OK!\r\nResetting Neighbor, OK!\r\nResetting Path, OK!\r\nResetting , failed.\r\nAccess is denied.\r\n\r\nResetting , OK!\r\nRestart the computer to complete this action.\r\n"
	win11ZH := "正在重置 接口，完成!\r\n正在重置 邻居，完成!\r\n正在重置 路径，完成!\r\n正在重置 ，失败。\r\n拒绝访问。\r\n\r\n重新启动计算机以完成此操作。\r\n"
	if netshResetError(win11EN, nil) == nil || netshResetError(win11ZH, nil) == nil {
		t.Fatal("单项拒绝访问不应误报重置成功")
	}
	if netshResetError("Resetting Interface, OK!", nil) != nil {
		t.Fatal("正常完成的重置不应报错")
	}
}

func TestBatch5ToolOutputParsersIgnoreDriverWarnings(t *testing.T) {
	if got := parseIpv6ToggleOutput("WARNING: Driver notice on adapter\r\nENABLED\r\n"); got != "ENABLED" {
		t.Fatalf("expected ENABLED despite driver warning, got %q", got)
	}
	if got := parseIpv6ToggleOutput("WARNING: Adapter notice\r\nDISABLED\r\n"); got != "DISABLED" {
		t.Fatalf("expected DISABLED despite driver warning, got %q", got)
	}
	c, total, err := parseUwpLoopbackSummary("WARNING: Something\r\n18/18\r\n")
	if err != nil || c != 18 || total != 18 {
		t.Fatalf("expected 18/18 parsed cleanly, got %d/%d err=%v", c, total, err)
	}
}
