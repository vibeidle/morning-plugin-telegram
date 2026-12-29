package cli

import (
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/daemon"
)

func newCtlProxyCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	proxyCmd := &cobra.Command{
		Use:   "proxy",
		Short: "Inspect, update, or test global proxy configuration",
	}
	proxyCmd.AddCommand(
		newCtlProxyGetCmd(deps, resolve, asJSON),
		newCtlProxySetCmd(deps, resolve, asJSON),
		newCtlProxyTestCmd(deps, resolve, asJSON),
	)
	return proxyCmd
}

func newCtlProxyGetCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	return &cobra.Command{
		Use:   "get",
		Short: "Show global proxy configuration without plaintext secrets",
		RunE: func(cmd *cobra.Command, _ []string) error {
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			locked, err := layout.IsDaemonLocked()
			if err != nil {
				return err
			}
			var resp contract.ProxyResponse
			if locked {
				if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodGet, "/v1/proxy", nil, &resp); err != nil {
					return err
				}
			} else {
				accs, err := layout.LoadAccounts()
				if err != nil {
					return err
				}
				resp = contract.ProxyResponse{
					OK:    true,
					Proxy: accs.Proxy.Summary(),
				}
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			if resp.Proxy.Host != "" {
				_, err = fmt.Fprintf(deps.Stdout, "mode: %s (%s:%d)\n", resp.Proxy.Mode, resp.Proxy.Host, resp.Proxy.Port)
				return err
			}
			_, err = fmt.Fprintf(deps.Stdout, "mode: %s\n", resp.Proxy.Mode)
			return err
		},
	}
}

func newCtlProxySetCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "set",
		Short: "Update global proxy configuration from JSON stdin",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !useStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply proxy configuration safely"}
			}
			var req daemon.ProxySetRequest
			if err := readStdinJSON(deps.Stdin, &req); err != nil {
				return err
			}
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			var resp contract.ProxyResponse
			err = runExclusiveWrite(cmd.Context(), layout,
				func() error {
					return doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPut, "/v1/proxy", req, &resp)
				},
				func() error {
					cfg, saveErr := daemon.SaveProxyConfig(cmd.Context(), layout, req)
					if saveErr != nil {
						return saveErr
					}
					resp = contract.ProxyResponse{
						OK:    true,
						Proxy: cfg.Summary(),
					}
					return nil
				},
			)
			if err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "proxy updated: %s\n", resp.Proxy.Mode)
			return err
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read JSON proxy config from stdin")
	return cmd
}

func newCtlProxyTestCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var useStdin bool
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Test connectivity through a proxy configuration from JSON stdin",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !useStdin {
				return &config.Error{Code: "invalid_argument", Message: "--stdin is required to supply proxy test parameters safely"}
			}
			var req daemon.ProxyTestRequest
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
			var resp daemon.ProxyTestResponse
			if locked {
				if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, "/v1/proxy/test", req, &resp); err != nil {
					return err
				}
			} else {
				resp = daemon.RunProxyTest(cmd.Context(), layout, req)
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			if resp.Reachable {
				_, err = fmt.Fprintf(deps.Stdout, "reachable (%dms)\n", resp.LatencyMS)
				return err
			}
			_, err = fmt.Fprintf(deps.Stdout, "unreachable: %s\n", resp.Error)
			return err
		},
	}
	cmd.Flags().BoolVar(&useStdin, "stdin", false, "Read JSON proxy test parameters from stdin")
	return cmd
}
