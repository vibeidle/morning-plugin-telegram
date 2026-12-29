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

func newCtlAuthCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	authCmd := &cobra.Command{
		Use:   "auth",
		Short: "Interactive Telegram User MTProto authentication (QR, phone+email, 2FA)",
	}
	authCmd.AddCommand(
		newCtlAuthQRCmd(deps, resolve, asJSON),
		newCtlAuthPhoneCmd(deps, resolve, asJSON),
		newCtlAuth2FACmd(deps, resolve, asJSON),
	)
	return authCmd
}

func requireDaemonOnlineControl(resolve func() config.Options) (config.Layout, error) {
	layout, err := resolveLayout(resolve)
	if err != nil {
		return config.Layout{}, err
	}
	locked, err := layout.IsDaemonLocked()
	if err != nil {
		return config.Layout{}, err
	}
	if !locked {
		return config.Layout{}, &config.Error{
			Code:    config.ErrCodeServiceUnreachable,
			Message: "daemon is not running; start telegram-engine daemon before interactive authentication",
			Hint:    "start the telegram-engine daemon first",
		}
	}
	return layout, nil
}

func newCtlAuthQRCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	qrCmd := &cobra.Command{
		Use:   "qr",
		Short: "Sign in to a Telegram User account via QR code",
	}

	// ctl auth qr start --stdin
	var startStdin bool
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Start a QR login flow",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !startStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply optional apiID/apiHash safely"}
			}
			var req daemon.AuthQRStartRequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp contract.AuthFlowResponse
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, "/v1/auth/qr/start", req, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "id: %s\nstate: %s\nqr: %s\n", resp.AuthSessionID, resp.State, resp.QRURI)
			return err
		},
	}
	startCmd.Flags().BoolVar(&startStdin, "stdin", false, "Read JSON {label?, apiID?, apiHash?} from stdin")

	// ctl auth qr poll --id <id>
	var pollID string
	pollCmd := &cobra.Command{
		Use:   "poll",
		Short: "Poll an active QR login flow",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(pollID) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp contract.AuthFlowResponse
			route := fmt.Sprintf("/v1/auth/flows/%s", url.PathEscape(strings.TrimSpace(pollID)))
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodGet, route, nil, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "state: %s\n", resp.State)
			return err
		},
	}
	pollCmd.Flags().StringVar(&pollID, "id", "", "Auth session ID")

	// ctl auth qr cancel --id <id>
	var cancelID string
	cancelCmd := &cobra.Command{
		Use:   "cancel",
		Short: "Cancel an active QR login flow",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(cancelID) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp map[string]any
			route := fmt.Sprintf("/v1/auth/flows/%s", url.PathEscape(strings.TrimSpace(cancelID)))
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodDelete, route, nil, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "canceled: %s\n", cancelID)
			return err
		},
	}
	cancelCmd.Flags().StringVar(&cancelID, "id", "", "Auth session ID")

	qrCmd.AddCommand(startCmd, pollCmd, cancelCmd)
	return qrCmd
}

func newCtlAuthPhoneCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	phoneCmd := &cobra.Command{
		Use:   "phone",
		Short: "Sign in to a Telegram User account via phone number and verification code",
	}

	// ctl auth phone start --stdin
	var startStdin bool
	startCmd := &cobra.Command{
		Use:   "start",
		Short: "Send a login verification code to a phone number",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !startStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply phone and API credentials safely"}
			}
			var req daemon.AuthPhoneStartRequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp contract.AuthFlowResponse
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, "/v1/auth/phone/start", req, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "id: %s\nstate: %s\n", resp.AuthSessionID, resp.State)
			return err
		},
	}
	startCmd.Flags().BoolVar(&startStdin, "stdin", false, "Read JSON {phone, label?, apiID?, apiHash?} from stdin")

	// ctl auth phone code --id <id> --stdin
	var (
		codeID    string
		codeStdin bool
	)
	codeCmd := &cobra.Command{
		Use:   "code",
		Short: "Submit a phone or email login verification code",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(codeID) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			if !codeStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply code safely"}
			}
			var req daemon.AuthCodeRequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp contract.AuthFlowResponse
			route := fmt.Sprintf("/v1/auth/flows/%s/code", url.PathEscape(strings.TrimSpace(codeID)))
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, route, req, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "state: %s\n", resp.State)
			return err
		},
	}
	codeCmd.Flags().StringVar(&codeID, "id", "", "Auth session ID")
	codeCmd.Flags().BoolVar(&codeStdin, "stdin", false, "Read JSON {code} from stdin")

	// ctl auth phone resend --id <id>
	var resendID string
	resendCmd := &cobra.Command{
		Use:   "resend",
		Short: "Request resending the verification code",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(resendID) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp contract.AuthFlowResponse
			route := fmt.Sprintf("/v1/auth/flows/%s/resend", url.PathEscape(strings.TrimSpace(resendID)))
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, route, nil, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "state: %s\n", resp.State)
			return err
		},
	}
	resendCmd.Flags().StringVar(&resendID, "id", "", "Auth session ID")

	phoneCmd.AddCommand(startCmd, codeCmd, resendCmd)
	return phoneCmd
}

func newCtlAuth2FACmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var (
		id       string
		useStdin bool
	)
	cmd := &cobra.Command{
		Use:   "2fa",
		Short: "Submit a Telegram two-factor authentication password",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(id) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--id is required"}
			}
			if !useStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply password safely"}
			}
			var req daemon.Auth2FARequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp contract.AuthFlowResponse
			route := fmt.Sprintf("/v1/auth/flows/%s/password", url.PathEscape(strings.TrimSpace(id)))
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, route, req, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "state: %s\n", resp.State)
			return err
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "Auth session ID")
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read JSON {password} from stdin")
	return cmd
}

func newCtlAccountImportSessionCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "import-session",
		Short: "Import a Telethon StringSession as a Telegram User MTProto account",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !useStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply stringSession safely"}
			}
			var req daemon.TelethonImportRequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp daemon.TelethonImportResponse
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, "/v1/auth/telethon/import", req, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			if resp.Account != nil {
				_, err = fmt.Fprintf(deps.Stdout, "imported %s (%s)\nwarning: %s\n", resp.Account.ID, resp.Account.DisplayName, resp.Warning)
				return err
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read JSON {stringSession, label?, apiID?, apiHash?} from stdin")
	return cmd
}

func newCtlSyncCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var (
		accountID string
		sessionID string
		maxPages  int
	)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Trigger directory or conversation history backfill for a running User account",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(accountID) == "" {
				return &config.Error{Code: "invalid_argument", Message: "--account is required"}
			}
			if _, _, _, err := config.ParseAccountID(accountID); err != nil {
				return err
			}
			layout, err := requireDaemonOnlineControl(resolve)
			if err != nil {
				return err
			}
			var resp daemon.SyncAccountResponse
			route := fmt.Sprintf("/v1/accounts/%s/sync", url.PathEscape(accountID))
			if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, route, daemon.SyncAccountRequest{
				SessionID: strings.TrimSpace(sessionID),
				MaxPages:  maxPages,
			}, &resp); err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "synced %s: fetched=%d oldest=%s exhausted=%v\n", accountID, resp.FetchedMessages, resp.OldestCoveredMsgID, resp.HistoryExhausted)
			return err
		},
	}
	cmd.Flags().StringVar(&accountID, "account", "", "Account ID (user:<id>)")
	cmd.Flags().StringVar(&sessionID, "session", "", "Optional target sessionID to backfill")
	cmd.Flags().IntVar(&maxPages, "max-pages", 5, "Maximum history pages to fetch (1..50)")
	return cmd
}
