//go:build !windows

package main

import (
	"context"
	"os"
	"strconv"
	"strings"
)

func (a *App) runPhysicalMTRSession(ctx context.Context, target string, proto string, tcpPort int) {
	path := a.toolPath("nexttrace")
	var args []string
	if strings.HasPrefix(proto, "tcp") && tcpPort > 0 {
		args = []string{"-4", "--tcp", "-p", strconv.Itoa(tcpPort), "-w", "--no-color", target}
	} else {
		args = []string{"-4", "-w", "--no-color", target}
	}
	a.runMTR(ctx, path, args, directNetworkEnv(os.Environ()))
}
