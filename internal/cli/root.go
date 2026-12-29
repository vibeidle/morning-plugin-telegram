package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/daemon"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/version"
)

// Deps injects standard streams and environment lookup for CLI commands.
type Deps struct {
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	LookupEnv func(string) string
}

// Execute runs the root CLI command with OS stdio and returns the process exit code.
func Execute() int {
	deps := Deps{
		Stdin:     os.Stdin,
		Stdout:    os.Stdout,
		Stderr:    os.Stderr,
		LookupEnv: os.Getenv,
	}
	cmd := NewRootCmd(deps)
	if err := cmd.Execute(); err != nil {
		writeStructuredError(deps.Stderr, err)
		return 1
	}
	return 0
}

// NewRootCmd constructs the cobra root command tree for telegram-engine.
func NewRootCmd(deps Deps) *cobra.Command {
	if deps.Stdin == nil {
		deps.Stdin = os.Stdin
	}
	if deps.Stdout == nil {
		deps.Stdout = os.Stdout
	}
	if deps.Stderr == nil {
		deps.Stderr = os.Stderr
	}
	if deps.LookupEnv == nil {
		deps.LookupEnv = os.Getenv
	}

	var (
		flags    config.FlagValues
		logLevel string
	)

	resolve := func() config.Options {
		return config.ResolveOptions(flags, deps.LookupEnv)
	}

	newLogger := func() zerolog.Logger {
		lvl, err := zerolog.ParseLevel(strings.ToLower(strings.TrimSpace(logLevel)))
		if err != nil {
			lvl = zerolog.InfoLevel
		}
		return zerolog.New(deps.Stderr).Level(lvl).With().Timestamp().Logger()
	}

	root := &cobra.Command{
		Use:           "telegram-engine",
		Short:         "Morning Channel adapter daemon and CLI for Telegram Bot and User accounts",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetIn(deps.Stdin)
	root.SetOut(deps.Stdout)
	root.SetErr(deps.Stderr)

	root.PersistentFlags().StringVar(&flags.DataDir, "data-dir", "", "Plugin data directory (overrides TELEGRAM_DATA_DIR / MORNING_PLUGIN_DATA_DIR)")
	root.PersistentFlags().StringVar(&flags.MorningURL, "morning-url", "", "Morning channel socket/URL (overrides MORNING_CHANNEL_ADDRESS / TELEGRAM_MORNING_URL)")
	root.PersistentFlags().StringVar(&flags.MorningKey, "key", "", "Morning API key (overrides MORNING_API_KEY / TELEGRAM_MORNING_KEY)")
	root.PersistentFlags().StringVar(&logLevel, "log-level", "info", "Log level (debug, info, warn, error)")

	root.AddCommand(
		newDaemonCmd(deps, resolve, newLogger),
		newServeCmd(resolve, newLogger),
		newCtlCmd(deps, resolve),
		newVersionCmd(deps),
	)

	return root
}

func newDaemonCmd(deps Deps, resolve func() config.Options, newLogger func() zerolog.Logger) *cobra.Command {
	return &cobra.Command{
		Use:   "daemon",
		Short: "Run the singleton Telegram channel daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts := resolve()
			d, err := daemon.New(opts, newLogger(), deps.Stdin)
			if err != nil {
				return err
			}
			return d.Run(cmd.Context())
		},
	}
}

func newServeCmd(resolve func() config.Options, newLogger func() zerolog.Logger) *cobra.Command {
	var accountID string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run a single Telegram account worker in the foreground",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(accountID) == "" {
				return &config.Error{
					Code:    "invalid_argument",
					Message: "--account is required",
				}
			}
			if _, _, _, err := config.ParseAccountID(accountID); err != nil {
				return err
			}
			opts := resolve()
			if opts.DataDir == "" {
				return &config.Error{
					Code:    "invalid_argument",
					Message: "data directory could not be resolved",
				}
			}
			return daemon.RunServe(cmd.Context(), opts, accountID, newLogger(), nil)
		},
	}
	cmd.Flags().StringVar(&accountID, "account", "", "Account ID to serve (bot:<id> or user:<id>)")
	return cmd
}

func newCtlCmd(deps Deps, resolve func() config.Options) *cobra.Command {
	var asJSON bool
	ctlCmd := &cobra.Command{
		Use:   "ctl",
		Short: "Control and inspect the Telegram channel daemon",
	}
	ctlCmd.PersistentFlags().BoolVar(&asJSON, "json", false, "Output machine-readable JSON")

	ctlCmd.AddCommand(
		newCtlStatusCmd(deps, resolve, &asJSON),
		newCtlDoctorCmd(deps, resolve, &asJSON),
		newCtlAuthCmd(deps, resolve, &asJSON),
		newCtlAccountCmd(deps, resolve, &asJSON),
		newCtlProxyCmd(deps, resolve, &asJSON),
		newCtlStorageCmd(deps, resolve, &asJSON),
		newCtlSyncCmd(deps, resolve, &asJSON),
		newCtlUpdateCmd(deps, resolve, &asJSON),
	)
	return ctlCmd
}

func resolveLayout(resolve func() config.Options) (config.Layout, error) {
	opts := resolve()
	if opts.DataDir == "" {
		return config.Layout{}, &config.Error{Code: "invalid_argument", Message: "data directory could not be resolved"}
	}
	layout := config.NewLayout(opts.DataDir)
	if err := config.ValidateSocketPath(layout.ControlSocketPath()); err != nil {
		return config.Layout{}, err
	}
	return layout, nil
}

func offlineAccountSummary(ctx context.Context, layout config.Layout, entry config.AccountEntry) contract.AccountSummary {
	summary := contract.AccountSummary{
		ID:              entry.ID,
		AccountType:     entry.AccountType,
		Engine:          entry.Engine,
		DisplayName:     entry.Label,
		ConnectionState: contract.ConnectionStateStopped,
		Enabled:         entry.Enabled,
		MediaQuotaBytes: contract.DefaultMediaQuotaBytes,
	}
	if summary.DisplayName == "" {
		summary.DisplayName = entry.ID
	}
	dbPath, err := layout.DBPath(entry.ID)
	if err != nil {
		return summary
	}
	if _, err := os.Stat(dbPath); errors.Is(err, os.ErrNotExist) {
		return summary
	}
	st, err := store.Open(ctx, dbPath)
	if err != nil {
		return summary
	}
	defer func() { _ = st.Close() }()
	if meta, ok, err := st.GetAccountMeta(ctx); err == nil && ok {
		summary.Username = meta.Username
		summary.PhoneMasked = meta.PhoneMasked
	}
	if stats, err := st.Stats(ctx); err == nil {
		summary.SessionCount = stats.SessionCount
		summary.MessageCount = stats.MessageCount
		summary.MediaCacheBytes = stats.MediaCacheBytes
	}
	return summary
}

func newCtlStatusCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show daemon and account status",
		RunE: func(cmd *cobra.Command, _ []string) error {
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			locked, err := layout.IsDaemonLocked()
			if err != nil {
				return err
			}

			var resp contract.StatusResponse
			if locked {
				if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodGet, "/v1/status", nil, &resp); err != nil {
					return err
				}
			} else {
				accs, err := layout.LoadAccounts()
				if err != nil {
					return err
				}
				summaries := make([]contract.AccountSummary, 0, len(accs.Accounts))
				for _, entry := range accs.Accounts {
					summaries = append(summaries, offlineAccountSummary(cmd.Context(), layout, entry))
				}
				resp = contract.StatusResponse{
					OK:                       true,
					Version:                  version.Version,
					DataDir:                  layout.DataDir,
					DaemonReachable:          false,
					MorningConnected:         false,
					HasBuiltinAPICredentials: config.HasBuiltinAPICredentials(),
					Accounts:                 summaries,
					Proxy:                    accs.Proxy.Summary(),
				}
			}

			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			state := "stopped"
			if resp.DaemonReachable {
				state = "running"
			}
			_, err = fmt.Fprintf(deps.Stdout, "daemon: %s\ndata_dir: %s\naccounts: %d\n", state, resp.DataDir, len(resp.Accounts))
			return err
		},
	}
}

func newCtlDoctorCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Run local diagnostics for the Telegram channel",
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts := resolve()
			if opts.DataDir == "" {
				return &config.Error{Code: "invalid_argument", Message: "data directory could not be resolved"}
			}
			layout := config.NewLayout(opts.DataDir)
			sockPath := layout.ControlSocketPath()

			var resp contract.DoctorResponse
			if err := config.ValidateSocketPath(sockPath); err != nil {
				resp = contract.DoctorResponse{
					OK:      true,
					Overall: "blocked",
					Checks: []contract.DoctorCheck{
						{
							ID:      "socket_path",
							Status:  "blocked",
							Summary: err.Error(),
							Hint:    "shorten MORNING_HOME or --data-dir",
						},
					},
				}
			} else {
				locked, lockErr := layout.IsDaemonLocked()
				if lockErr != nil {
					return lockErr
				}
				if locked {
					if err := doControlJSON(cmd.Context(), sockPath, http.MethodGet, "/v1/doctor", nil, &resp); err != nil {
						return err
					}
				} else {
					resp = contract.DoctorResponse{
						OK:      true,
						Overall: "warn",
						Checks: []contract.DoctorCheck{
							{
								ID:      "socket_path",
								Status:  "ready",
								Summary: fmt.Sprintf("control.sock path length %d/%d", len(sockPath), config.MaxUnixSocketPathLen()),
							},
							{
								ID:      "daemon",
								Status:  "warn",
								Summary: "daemon is not running",
								Hint:    "start the telegram-engine daemon before managing accounts",
							},
						},
					}
				}
			}

			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err := fmt.Fprintf(deps.Stdout, "overall: %s\n", resp.Overall)
			if err != nil {
				return err
			}
			for _, c := range resp.Checks {
				if _, err := fmt.Fprintf(deps.Stdout, "- [%s] %s: %s\n", c.Status, c.ID, c.Summary); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func newVersionCmd(deps Deps) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print telegram-engine version",
		RunE: func(_ *cobra.Command, _ []string) error {
			if asJSON {
				return encodeStdoutJSON(deps.Stdout, map[string]any{
					"ok":      true,
					"version": version.Version,
				})
			}
			_, err := fmt.Fprintln(deps.Stdout, version.Version)
			return err
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output machine-readable JSON")
	return cmd
}

func encodeStdoutJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writeStructuredError(w io.Writer, err error) {
	var ce *config.Error
	if errors.As(err, &ce) {
		_ = json.NewEncoder(w).Encode(contract.ErrorResponse{
			Code:    ce.Code,
			Message: ce.Message,
			Hint:    ce.Hint,
		})
		return
	}
	if kind := botapi.KindOf(err); kind != "" {
		_ = json.NewEncoder(w).Encode(contract.ErrorResponse{
			Code:    string(kind),
			Message: err.Error(),
		})
		return
	}
	_ = json.NewEncoder(w).Encode(contract.ErrorResponse{
		Code:    "command_failed",
		Message: err.Error(),
	})
}
