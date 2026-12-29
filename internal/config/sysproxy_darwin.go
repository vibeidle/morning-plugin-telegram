//go:build darwin

package config

import (
	"context"
	"os/exec"
	"time"
)

func readOSProxy() SystemProxy {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/sbin/scutil", "--proxy").Output()
	if err != nil {
		return SystemProxy{}
	}
	return ParseScutilProxy(string(out))
}
