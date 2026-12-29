package mtproto

import (
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func TestOpusGateM1EngineFloodWaitAutoClearsOnExpiry(t *testing.T) {
	t.Parallel()

	e := &Engine{
		logger: zerolog.Nop(),
		state:  BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	t.Cleanup(func() { _ = e.Close() })

	var (
		mu     sync.Mutex
		states []BackendState
	)
	e.SetCallbacks(UpdateCallbacks{
		OnStateChanged: func(st BackendState) {
			mu.Lock()
			states = append(states, st)
			mu.Unlock()
		},
	})

	e.updateState(BackendState{
		ConnectionState: contract.ConnectionStateFloodWait,
		StateDetail:     "FLOOD_WAIT_301",
		FloodWaitUntil:  time.Now().Add(120 * time.Millisecond),
	})

	if got := e.State().ConnectionState; got != contract.ConnectionStateFloodWait {
		t.Fatalf("expected flood_wait immediately after updateState, got %q", got)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := e.State()
		if st.ConnectionState == contract.ConnectionStateConnected && st.FloodWaitUntil.IsZero() && st.DCID == 5 {
			mu.Lock()
			last := states[len(states)-1]
			mu.Unlock()
			if last.ConnectionState == contract.ConnectionStateConnected {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("Engine flood_wait did not auto-clear back to connected; current=%+v", e.State())
}
