package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/daemon"
)

func newCtlAccountCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	accountCmd := &cobra.Command{
		Use:   "account",
		Short: "Manage Telegram Bot and User accounts",
	}
	accountCmd.AddCommand(
		newCtlAccountVerifyBotCmd(deps, resolve, asJSON),
		newCtlAccountAddBotCmd(deps, resolve, asJSON),
		newCtlAccountImportSessionCmd(deps, resolve, asJSON),
		newCtlAccountListCmd(deps, resolve, asJSON),
		newCtlAccountLifecycleCmd(deps, resolve, asJSON, "start", "Start a configured account"),
		newCtlAccountLifecycleCmd(deps, resolve, asJSON, "stop", "Stop a running account"),
		newCtlAccountLifecycleCmd(deps, resolve, asJSON, "reconnect", "Reconnect an account"),
		newCtlAccountLifecycleCmd(deps, resolve, asJSON, "logout", "Log out an account and clear credentials"),
		newCtlAccountRemoveCmd(deps, resolve, asJSON),
		newCtlAccountResetCmd(deps, resolve, asJSON),
	)
	return accountCmd
}

func newCtlAccountVerifyBotCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "verify-bot",
		Short: "Verify a Telegram Bot token via getMe without saving",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !useStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply botToken safely"}
			}
			var req daemon.BotVerifyRequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			locked, err := layout.IsDaemonLocked()
			if err != nil {
				return err
			}

			var resp daemon.BotVerifyResponse
			if locked {
				if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, "/v1/auth/bot/verify", req, &resp); err != nil {
					return err
				}
			} else {
				accs, err := layout.LoadAccounts()
				if err != nil {
					return err
				}
				resp, err = daemon.VerifyBotToken(cmd.Context(), req.BotToken, accs.Proxy)
				if err != nil {
					return err
				}
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "bot: %d (@%s) %s\n", resp.Bot.ID, resp.Bot.Username, resp.Bot.FirstName)
			return err
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read JSON {botToken} from stdin")
	return cmd
}

func newCtlAccountAddBotCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "add-bot",
		Short: "Verify and add a Telegram Bot account",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !useStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply botToken safely"}
			}
			var req daemon.BotAddRequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			var resp daemon.AccountActionResponse
			forwardToDaemon := func() error {
				return doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, "/v1/auth/bot/add", req, &resp)
			}

			locked, err := layout.IsDaemonLocked()
			if err != nil {
				return err
			}
			if locked {
				if err := forwardToDaemon(); err != nil {
					return err
				}
			} else {
				// Perform read-only getMe verification first, then take exclusive daemon.lock before writing (M5).
				// If daemon came online during getMe, seamlessly hand off to daemon via control.sock!
				accs, err := layout.LoadAccounts()
				if err != nil {
					return err
				}
				if _, err := daemon.VerifyBotToken(cmd.Context(), req.BotToken, accs.Proxy); err != nil {
					return err
				}
				err = runExclusiveWrite(cmd.Context(), layout, forwardToDaemon, func() error {
					latestAccs, loadErr := layout.LoadAccounts()
					if loadErr != nil {
						return loadErr
					}
					accID, bot, addErr := daemon.AddBotAccount(cmd.Context(), layout, req.BotToken, req.Label, latestAccs.Proxy)
					if addErr != nil {
						return addErr
					}
					displayName := req.Label
					if displayName == "" {
						displayName = bot.FirstName
						if bot.Username != "" {
							displayName = fmt.Sprintf("%s (@%s)", bot.FirstName, bot.Username)
						}
					}
					resp = daemon.AccountActionResponse{
						OK: true,
						Account: &contract.AccountSummary{
							ID:              accID,
							AccountType:     contract.AccountTypeBot,
							Engine:          contract.EngineBotAPI,
							DisplayName:     displayName,
							Username:        bot.Username,
							ConnectionState: contract.ConnectionStateStopped,
							Enabled:         true,
							MediaQuotaBytes: contract.DefaultMediaQuotaBytes,
						},
					}
					return nil
				})
				if err != nil {
					return err
				}
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			if resp.Account != nil {
				_, err = fmt.Fprintf(deps.Stdout, "added %s (%s)\n", resp.Account.ID, resp.Account.DisplayName)
				return err
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read JSON {botToken, label?} from stdin")
	return cmd
}

func newCtlAccountListCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List configured Telegram accounts",
		RunE: func(cmd *cobra.Command, _ []string) error {
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			locked, err := layout.IsDaemonLocked()
			if err != nil {
				return err
			}
			var resp daemon.AccountsListResponse
			if locked {
				if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodGet, "/v1/accounts", nil, &resp); err != nil {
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
				resp = daemon.AccountsListResponse{
					OK:       true,
					Accounts: summaries,
				}
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			for _, a := range resp.Accounts {
				if _, err := fmt.Fprintf(deps.Stdout, "%s\t%s\t%s\t%s\n", a.ID, a.Engine, a.ConnectionState, a.DisplayName); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func newCtlAccountLifecycleCmd(deps Deps, resolve func() config.Options, asJSON *bool, action, short string) *cobra.Command {
	var id string
	cmd := &cobra.Command{
		Use:   action,
		Short: short,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(id) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			if _, _, _, err := config.ParseAccountID(id); err != nil {
				return err
			}
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			var resp daemon.AccountActionResponse
			route := fmt.Sprintf("/v1/accounts/%s/%s", url.PathEscape(id), action)
			err = runExclusiveWrite(cmd.Context(), layout,
				func() error {
					return doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, route, nil, &resp)
				},
				func() error {
					switch action {
					case "start", "reconnect":
						if err := daemon.SetAccountEnabled(cmd.Context(), layout, id, true); err != nil {
							return err
						}
					case "stop":
						if err := daemon.SetAccountEnabled(cmd.Context(), layout, id, false); err != nil {
							return err
						}
					case "logout":
						if err := daemon.LogoutAccount(cmd.Context(), layout, id); err != nil {
							return err
						}
					}
					resp = daemon.AccountActionResponse{OK: true}
					return nil
				},
			)
			if err != nil {
				return err
			}

			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "%s: %s\n", action, id)
			return err
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "Account ID (bot:<id> or user:<id>)")
	return cmd
}

func newCtlAccountRemoveCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var (
		id    string
		purge bool
	)
	cmd := &cobra.Command{
		Use:   "remove",
		Short: "Remove an account from accounts.json (optionally purging its data directory)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(id) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			if _, _, _, err := config.ParseAccountID(id); err != nil {
				return err
			}
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			var resp daemon.AccountActionResponse
			route := fmt.Sprintf("/v1/accounts/%s", url.PathEscape(id))
			if purge {
				route += "?purge=1"
			}
			err = runExclusiveWrite(cmd.Context(), layout,
				func() error {
					return doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodDelete, route, nil, &resp)
				},
				func() error {
					if err := daemon.RemoveAccount(cmd.Context(), layout, id, purge); err != nil {
						return err
					}
					resp = daemon.AccountActionResponse{OK: true}
					return nil
				},
			)
			if err != nil {
				return err
			}

			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "removed: %s\n", id)
			return err
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "Account ID (bot:<id> or user:<id>)")
	cmd.Flags().BoolVar(&purge, "purge", false, "Also delete the account's local database and media files")
	return cmd
}

func newCtlAccountResetCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var (
		id    string
		force bool
	)
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "Clear local messages/conversations/media while keeping bound_tg_id and bumping directory_seq",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(id) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			if !force {
				return &config.Error{Code: "invalid_argument", Message: "--force is required to reset local account data"}
			}
			if _, _, _, err := config.ParseAccountID(id); err != nil {
				return err
			}
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			var resp daemon.ResetAccountResponse
			route := fmt.Sprintf("/v1/accounts/%s/reset", url.PathEscape(id))
			err = runExclusiveWrite(cmd.Context(), layout,
				func() error {
					return doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, route, map[string]bool{"force": true}, &resp)
				},
				func() error {
					seq, resetErr := daemon.ResetAccount(cmd.Context(), layout, id)
					if resetErr != nil {
						return resetErr
					}
					resp = daemon.ResetAccountResponse{OK: true, DirectorySeq: seq}
					return nil
				},
			)
			if err != nil {
				return err
			}

			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "reset %s (directory_seq=%d)\n", id, resp.DirectorySeq)
			return err
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "Account ID (bot:<id> or user:<id>)")
	cmd.Flags().BoolVar(&force, "force", false, "Confirm clearing local messages, conversations, and media cache")
	return cmd
}
