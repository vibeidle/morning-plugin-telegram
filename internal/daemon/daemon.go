package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/telegramui"
)

// Daemon manages the singleton telegram-engine process, daemon.lock, control.sock,
// concurrent AccountSupervisor runtimes, and unified graceful shutdown on SIGTERM/SIGINT
// and (when supervised) stdin EOF.
type Daemon struct {
	opts          config.Options
	layout        config.Layout
	logger        zerolog.Logger
	stdin         io.Reader
	uiProvider    tgchannel.UIProvider
	supervisor    *AccountSupervisor
	authFlows     *LoginFlowManager
	botAPIBaseURL string // package-internal Go test override only (never wired to CLI/env, P5 / M16)
}

// New creates a Daemon configured with opts, logger, and stdin reader.
func New(opts config.Options, logger zerolog.Logger, stdin io.Reader) (*Daemon, error) {
	if opts.DataDir == "" {
		return nil, fmt.Errorf("daemon: data dir is empty")
	}
	if stdin == nil {
		stdin = os.Stdin
	}
	return &Daemon{
		opts:       opts,
		layout:     config.NewLayout(opts.DataDir),
		logger:     logger,
		stdin:      stdin,
		uiProvider: telegramui.NewProvider(),
	}, nil
}

// SetUIProvider injects an optional embedded custom UIProvider (used by PR #5).
func (d *Daemon) SetUIProvider(p tgchannel.UIProvider) {
	d.uiProvider = p
}

// Run starts the daemon and blocks until graceful shutdown completes.
func (d *Daemon) Run(ctx context.Context) error {
	sockPath := d.layout.ControlSocketPath()
	if err := config.ValidateSocketPath(sockPath); err != nil {
		return err
	}
	if err := d.layout.EnsureRoot(); err != nil {
		return err
	}

	daemonLock, err := d.layout.AcquireDaemonLock()
	if err != nil {
		return err
	}
	defer func() {
		if unlockErr := daemonLock.Unlock(); unlockErr != nil {
			d.logger.Error().Err(unlockErr).Msg("failed to release daemon.lock")
		}
	}()

	// Safe to listen / replace stale control endpoint only after acquiring daemon.lock.
	ln, err := config.ListenControl(sockPath)
	if err != nil {
		return err
	}

	// Unified shutdown context triggered by SIGTERM/SIGINT or (when supervised) stdin EOF (M4 / C8).
	runCtx, stopSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	runCtx, cancelRun := context.WithCancel(runCtx)
	defer cancelRun()

	d.supervisor = NewAccountSupervisor(runCtx, d.opts, d.logger, d.uiProvider)
	d.supervisor.botAPIBaseURL = d.botAPIBaseURL
	d.authFlows = NewLoginFlowManager(d.layout, d.supervisor, d.logger)

	mux := http.NewServeMux()
	d.registerControlRoutes(mux)

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	if d.opts.Supervised {
		go func() {
			_, _ = io.Copy(io.Discard, d.stdin)
			d.logger.Info().Msg("stdin closed under supervised mode; initiating graceful shutdown")
			cancelRun()
		}()
	}

	serveErrCh := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrCh <- err
			return
		}
		serveErrCh <- nil
	}()

	// Start all enabled accounts asynchronously so control.sock is immediately responsive.
	go d.supervisor.StartEnabled()

	d.logger.Info().
		Str("data_dir", d.layout.DataDir).
		Str("control_sock", sockPath).
		Bool("supervised", d.opts.Supervised).
		Msg("telegram-engine daemon started")

	var serveErr error
	select {
	case <-runCtx.Done():
	case serveErr = <-serveErrCh:
		cancelRun()
	}

	// Gracefully stop all account runtimes & close active login flows before shutting down control.sock & releasing daemon.lock.
	d.authFlows.CloseAll()
	d.supervisor.StopAll()

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelShutdown()
	_ = srv.Shutdown(shutdownCtx)
	_ = ln.Close()
	config.CleanupControl(sockPath)

	if serveErr == nil {
		select {
		case serveErr = <-serveErrCh:
		default:
		}
	}

	d.logger.Info().Msg("telegram-engine daemon stopped")
	return serveErr
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
