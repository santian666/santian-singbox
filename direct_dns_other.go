//go:build !windows

package main

import (
	"net"
	"time"
)

func getDefaultRouteIfIndex() uint32 {
	return 0
}

func detectPhysicalDNSServers() (primary, secondary []string) {
	return nil, nil
}

func newDirectPhysicalUDPDialerForTarget(_ net.IP, timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout}
}

func currentNetworkFingerprint() networkFingerprint {
	return networkFingerprint{}
}
