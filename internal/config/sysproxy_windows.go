//go:build windows

package config

import (
	"golang.org/x/sys/windows/registry"
)

func readOSProxy() SystemProxy {
	k, err := registry.OpenKey(
		registry.CURRENT_USER,
		`Software\Microsoft\Windows\CurrentVersion\Internet Settings`,
		registry.QUERY_VALUE,
	)
	if err != nil {
		return SystemProxy{}
	}
	defer func() { _ = k.Close() }()

	enabled, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enabled == 0 {
		return SystemProxy{}
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil || server == "" {
		return SystemProxy{}
	}
	override, _, _ := k.GetStringValue("ProxyOverride")
	return ParseWindowsProxy(server, override)
}
