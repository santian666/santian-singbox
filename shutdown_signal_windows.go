//go:build windows

package main

import (
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	wmQueryEndSession = 0x0011
	wmEndSession      = 0x0016
	smShuttingDown    = 0x2000
	wsPopup           = 0x80000000
)

var (
	procSetProcessShutdownParameters = kernel32ConsoleDLL.NewProc("SetProcessShutdownParameters")
	procGetModuleHandleW             = kernel32ConsoleDLL.NewProc("GetModuleHandleW")
	procGetSystemMetrics             = user32.NewProc("GetSystemMetrics")
	procRegisterClassExW             = user32.NewProc("RegisterClassExW")
	procCreateWindowExW              = user32.NewProc("CreateWindowExW")
	procDefWindowProcW               = user32.NewProc("DefWindowProcW")
	procGetMessageW                  = user32.NewProc("GetMessageW")
	procTranslateMessage             = user32.NewProc("TranslateMessage")
	procDispatchMessageW             = user32.NewProc("DispatchMessageW")

	shutdownListenerOnce sync.Once
	shutdownAppMu        sync.RWMutex
	shutdownActiveApp    *App
)

type wndClassExW struct {
	cbSize        uint32
	style         uint32
	lpfnWndProc   uintptr
	cbClsExtra    int32
	cbWndExtra    int32
	hInstance     uintptr
	hIcon         uintptr
	hCursor       uintptr
	hbrBackground uintptr
	lpszMenuName  *uint16
	lpszClassName *uint16
	hIconSm       uintptr
}

type winPoint struct {
	x int32
	y int32
}

type winMsg struct {
	hwnd    uintptr
	message uint32
	wParam  uintptr
	lParam  uintptr
	time    uint32
	pt      winPoint
}

func isOSShuttingDown() bool {
	r, _, _ := procGetSystemMetrics.Call(smShuttingDown)
	return r != 0
}

func shutdownWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmQueryEndSession:
		return 1
	case wmEndSession:
		if wParam != 0 {
			shutdownAppMu.RLock()
			app := shutdownActiveApp
			shutdownAppMu.RUnlock()
			if app != nil {
				app.shutdownSyncForOS("系统关机或注销")
			}
		}
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

func ensureWindowsEndSessionWatcher(a *App) {
	shutdownAppMu.Lock()
	shutdownActiveApp = a
	shutdownAppMu.Unlock()

	// 提升当前 GUI 进程在 Windows 关机序列中的通知优先级（0x3FF > 默认 0x280），
	// 确保在 Windows 强杀子进程 sing-box (0x40010004) 前先由本程序优雅卸载 TUN 网卡并归位配置。
	_, _, _ = procSetProcessShutdownParameters.Call(0x3FF, 0)

	shutdownListenerOnce.Do(func() {
		safeGo(a.logger, "系统关机注销会话监听", func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			className, err := windows.UTF16PtrFromString("SanTianShutdownWatcherWindow")
			if err != nil {
				return
			}
			winName, err := windows.UTF16PtrFromString("SanTianShutdownWatcher")
			if err != nil {
				return
			}
			hInst, _, _ := procGetModuleHandleW.Call(0)
			wc := wndClassExW{
				cbSize:        uint32(unsafe.Sizeof(wndClassExW{})),
				lpfnWndProc:   windows.NewCallback(shutdownWndProc),
				hInstance:     hInst,
				lpszClassName: className,
			}
			atom, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
			if atom == 0 {
				return
			}
			hwnd, _, _ := procCreateWindowExW.Call(
				0,
				uintptr(unsafe.Pointer(className)),
				uintptr(unsafe.Pointer(winName)),
				wsPopup,
				0, 0, 0, 0,
				0, 0, hInst, 0,
			)
			if hwnd == 0 {
				return
			}
			var m winMsg
			for {
				ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
				if int32(ret) <= 0 {
					return
				}
				_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
				_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
			}
		})
	})
}

func (a *App) startShutdownSignalWatcher() {
	ensureWindowsEndSessionWatcher(a)

	var once sync.Once
	handle := func(reason string) {
		once.Do(func() {
			a.shutdownForSignal(reason)
		})
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	safeGo(a.logger, "系统退出信号监听", func() {
		sig := <-signals
		reason := "系统退出信号"
		if sig != nil {
			reason += "：" + sig.String()
		}
		handle(reason)
	})
}
