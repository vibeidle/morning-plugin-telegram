//go:build !testdouble

package daemon

import (
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// botAPIBaseURLOverride always returns empty in production builds (SPEC P5).
func botAPIBaseURLOverride() string {
	return ""
}

// newTestdoubleUserBackend always returns nil in production builds (SPEC P5).
func newTestdoubleUserBackend(_ int64, _ *store.Store, _ *media.Manager) (mtproto.UserBackend, func(pullCount int)) {
	return nil, nil
}
