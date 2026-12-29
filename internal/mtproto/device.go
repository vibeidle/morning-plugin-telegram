package mtproto

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"

	"github.com/vibeidle/morning-plugin-telegram/internal/version"
)

var (
	deviceMetaOnce sync.Once
	cachedHostName string
	cachedOSVer    string
)

// DefaultDeviceConfig builds the MTProto initConnection DeviceConfig reported to Telegram
// (shown under Telegram Settings -> Devices).
// Instead of gotd's raw defaults ("go1.27.3" / "v0.180.1-..."), it reports a clear,
// human-friendly device & app identity such as:
//   - DeviceModel:   "<DeviceName> · Morning macOS Plugin"
//   - SystemVersion: "macOS 15.x" (or OS + arch)
//   - AppVersion:    version.Version (e.g. "0.1.0")
func DefaultDeviceConfig() telegram.DeviceConfig {
	deviceMetaOnce.Do(func() {
		cachedHostName = sanitizeDeviceField(detectDeviceName(), 48)
		cachedOSVer = sanitizeDeviceField(detectOSVersion(), 48)
	})
	return buildDeviceConfig(cachedHostName, runtime.GOOS, runtime.GOARCH, cachedOSVer, version.Version)
}

func buildDeviceConfig(deviceName, goos, goarch, osVer, appVer string) telegram.DeviceConfig {
	osLabel := friendlyOSLabel(goos)
	deviceName = sanitizeDeviceField(deviceName, 48)
	if deviceName == "" {
		deviceName = osLabel
	}
	sysVer := sanitizeDeviceField(osVer, 48)
	if sysVer == "" {
		sysVer = fmt.Sprintf("%s %s", osLabel, goarch)
	}
	appVer = strings.TrimSpace(appVer)
	if appVer == "" {
		appVer = "0.1.0"
	}
	return telegram.DeviceConfig{
		DeviceModel:    fmt.Sprintf("%s · Morning %s Plugin", deviceName, osLabel),
		SystemVersion:  sysVer,
		AppVersion:     appVer,
		SystemLangCode: "en",
		LangCode:       "en",
		Params:         telegram.TimezoneParams(time.Local),
	}
}

func friendlyOSLabel(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	case "linux":
		return "Linux"
	default:
		if goos == "" {
			return "Desktop"
		}
		return goos
	}
}

func fallbackHostname() string {
	host, err := os.Hostname()
	if err != nil {
		return ""
	}
	host = strings.TrimSpace(host)
	host = strings.TrimSuffix(host, ".local")
	return host
}

func sanitizeDeviceField(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if maxRunes > 0 && len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return s
}
