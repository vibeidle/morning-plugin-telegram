package mtproto

import (
	"strings"
	"testing"
)

func TestBuildDeviceConfigFormat(t *testing.T) {
	t.Parallel()

	cfg := buildDeviceConfig("SarvMBP5", "darwin", "arm64", "macOS 15.3", "0.2.0")
	if cfg.DeviceModel != "SarvMBP5 · Morning macOS Plugin" {
		t.Fatalf("DeviceModel = %q", cfg.DeviceModel)
	}
	if cfg.SystemVersion != "macOS 15.3" {
		t.Fatalf("SystemVersion = %q", cfg.SystemVersion)
	}
	if cfg.AppVersion != "0.2.0" {
		t.Fatalf("AppVersion = %q", cfg.AppVersion)
	}
	if strings.Contains(cfg.DeviceModel, "go1.") || strings.Contains(cfg.AppVersion, "gotd") {
		t.Fatalf("device config leaked Go/gotd internal strings: %+v", cfg)
	}

	// DefaultDeviceConfig on live host must never return empty DeviceModel / AppVersion.
	live := DefaultDeviceConfig()
	if live.DeviceModel == "" || live.SystemVersion == "" || live.AppVersion == "" {
		t.Fatalf("DefaultDeviceConfig returned empty field: %+v", live)
	}
	if !strings.Contains(live.DeviceModel, "Morning") {
		t.Fatalf("DefaultDeviceConfig.DeviceModel = %q, expected Morning branding", live.DeviceModel)
	}
}
