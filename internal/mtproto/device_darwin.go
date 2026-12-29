//go:build darwin

package mtproto

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

func detectDeviceName() string {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--get", "ComputerName").Output(); err == nil {
		if name := strings.TrimSpace(string(out)); name != "" {
			return name
		}
	}
	if host := fallbackHostname(); host != "" {
		return host
	}
	return "Mac"
}

func detectOSVersion() string {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "/usr/bin/sw_vers", "-productVersion").Output(); err == nil {
		if ver := strings.TrimSpace(string(out)); ver != "" {
			return "macOS " + ver
		}
	}
	return "macOS " + runtime.GOARCH
}
