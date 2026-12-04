package main

import (
	"errors"
	"fmt"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	swRestore          = 9
	activateSignalName = `Local\SanTianSingboxActivate`
)

var (
	user32                  = windows.NewLazySystemDLL("user32.dll")
	procFindWindowW         = user32.NewProc("FindWindowW")
	procShowWindow          = user32.NewProc("ShowWindow")
	procSetForegroundWindow = user32.NewProc("SetForegroundWindow")
)

func sameUserMediumILSecurityAttributes() (*windows.SecurityAttributes, *windows.SECURITY_DESCRIPTOR) {
	sddl := "D:P(A;;GA;;;OW)(A;;GA;;;BA)(A;;GA;;;SY)S:(ML;;NW;;;ME)"
	if tok := windows.GetCurrentProcessToken(); tok != 0 {
		if tu, err := tok.GetTokenUser(); err == nil && tu != nil && tu.User.Sid != nil {
			if sidStr := tu.User.Sid.String(); sidStr != "" {
				sddl = fmt.Sprintf("D:P(A;;GA;;;%s)(A;;GA;;;BA)(A;;GA;;;SY)S:(ML;;NW;;;ME)", sidStr)
			}
		}
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil || sd == nil {
		return restrictedLocalIPCSecurityAttributes()
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	return sa, sd
}

func activateRunningInstance() {
	if name, err := windows.UTF16PtrFromString(activateSignalName); err == nil {
		if h, openErr := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, name); openErr == nil {
			_ = windows.SetEvent(h)
			_ = windows.CloseHandle(h)
			return
		}
	}
	title, err := windows.UTF16PtrFromString(appTitle)
	if err != nil {
		return
	}
	hwnd, _, _ := procFindWindowW.Call(0, uintptr(unsafe.Pointer(title)))
	if hwnd == 0 {
		return
	}
	procShowWindow.Call(hwnd, swRestore)
	procSetForegroundWindow.Call(hwnd)
}

func (a *App) startActivateSignalWatcher() {
	safeGo(a.logger, "窗口唤醒信号监听", func() {
		name, err := windows.UTF16PtrFromString(activateSignalName)
		if err != nil {
			return
		}
		sa, sd := sameUserMediumILSecurityAttributes()
		handle, err := windows.CreateEvent(sa, 0, 0, name)
		runtime.KeepAlive(sd)
		runtime.KeepAlive(sa)
		if err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return
		}
		if handle == 0 {
			return
		}
		defer windows.CloseHandle(handle)
		for {
			status, waitErr := windows.WaitForSingleObject(handle, windows.INFINITE)
			if waitErr != nil {
				return
			}
			if status != windows.WAIT_OBJECT_0 {
				continue
			}
			if a.isQuitting() {
				return
			}
			a.showWindow()
		}
	})
}
