//go:build !darwin

package mtproto

import "runtime"

func detectDeviceName() string {
	if host := fallbackHostname(); host != "" {
		return host
	}
	return friendlyOSLabel(runtime.GOOS)
}

func detectOSVersion() string {
	return friendlyOSLabel(runtime.GOOS) + " " + runtime.GOARCH
}
