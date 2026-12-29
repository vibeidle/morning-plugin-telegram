//go:build testdouble

package daemon

import (
	"context"
	"os"
	"strings"

	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// botAPIBaseURLOverride returns the testdouble Bot API base URL from environment (P5).
// Only compiled into test binaries built with `-tags testdouble`.
func botAPIBaseURLOverride() string {
	return strings.TrimSpace(os.Getenv("TELEGRAM_TESTDOUBLE_BOT_API_URL"))
}

// newTestdoubleUserBackend returns a local synthetic MTProto UserBackend when built with
// `-tags testdouble` and TELEGRAM_TESTDOUBLE_USER=1 (P5 / C7).
// After the 2nd sync.pull completes, it triggers a genuine contact update through UserService's
// production path so `morning channel check --tier t3` verifies sync.delta conflict recovery.
func newTestdoubleUserBackend(boundTGID int64, st *store.Store, mediaMgr *media.Manager) (mtproto.UserBackend, func(pullCount int)) {
	if strings.TrimSpace(os.Getenv("TELEGRAM_TESTDOUBLE_USER")) != "1" {
		return nil, nil
	}
	synth := mtproto.NewSyntheticUserBackend(boundTGID, mediaMgr)
	synth.AttachStore(st)
	onSyncPull := func(pullCount int) {
		if pullCount == 2 {
			_ = synth.TriggerContactChange(context.Background())
		}
	}
	return synth, onSyncPull
}
