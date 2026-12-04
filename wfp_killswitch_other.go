//go:build !windows

package main

type wfpProtectionMode uint8

const (
	wfpModeOff              wfpProtectionMode = 0
	wfpModeSystemProxyGuard wfpProtectionMode = 1
	wfpModeTunLeakGuard     wfpProtectionMode = 2
	wfpModeTunFull          wfpProtectionMode = 3
)

func wfpProtectionModeForSettings(settings Settings) wfpProtectionMode {
	return wfpModeOff
}

func shouldUseAlwaysOnWFPKillSwitch(settings Settings) bool {
	return false
}

func enableWFPProtection(mode wfpProtectionMode, logger *Logger, corePath string, appPath string) error {
	return nil
}

func enableWFPKillSwitch(logger *Logger, corePath string, appPath string) error {
	return nil
}

func disableWFPKillSwitch(logger *Logger) error {
	return nil
}

func isWFPKillSwitchActive() bool {
	return false
}

func currentWFPProtectionMode() wfpProtectionMode {
	return wfpModeOff
}
