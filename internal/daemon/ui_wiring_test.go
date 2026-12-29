package daemon

import (
	"context"
	"testing"

	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/telegramui"
)

func TestDaemonAndSupervisorDefaultToEmbeddedUIProvider(t *testing.T) {
	t.Parallel()
	opts := config.Options{
		DataDir:    t.TempDir(),
		MorningURL: "http://127.0.0.1:1",
	}

	d, err := New(opts, zerolog.Nop(), nil)
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	if d.uiProvider == nil {
		t.Fatalf("daemon.New uiProvider is nil, want embedded telegramui.Provider")
	}
	wantSHA := telegramui.Manifest().UI.BundleSHA256
	if got := d.uiProvider.Manifest().UI.BundleSHA256; got != wantSHA {
		t.Fatalf("daemon.New uiProvider bundleSHA256 = %q, want %q", got, wantSHA)
	}

	sup := NewAccountSupervisor(context.Background(), opts, zerolog.Nop(), nil)
	if sup.uiProvider == nil {
		t.Fatalf("NewAccountSupervisor(nil uiProvider) left uiProvider nil, want default telegramui.Provider")
	}
	if got := sup.uiProvider.Manifest().UI.BundleSHA256; got != wantSHA {
		t.Fatalf("supervisor uiProvider bundleSHA256 = %q, want %q", got, wantSHA)
	}
}
