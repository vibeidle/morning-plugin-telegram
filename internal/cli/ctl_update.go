package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/updater"
	"github.com/vibeidle/morning-plugin-telegram/internal/version"
)

func loadProxyConfigForUpdate(resolve func() config.Options) config.ProxyConfig {
	opts := resolve()
	if opts.DataDir != "" {
		layout := config.NewLayout(opts.DataDir)
		if accs, err := layout.LoadAccounts(); err == nil {
			return accs.Proxy
		}
	}
	return config.ProxyConfig{Mode: contract.ProxyModeSystem}
}

func newCtlUpdateCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	updateCmd := &cobra.Command{
		Use:   "update",
		Short: "Check for and apply telegram-engine updates",
	}

	var (
		checkChannel     string
		checkManifestURL string
	)
	checkCmd := &cobra.Command{
		Use:   "check",
		Short: "Check whether a newer telegram-engine release is available",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := updater.Check(cmd.Context(), updater.CheckOptions{
				CurrentVersion: version.Version,
				Channel:        checkChannel,
				ManifestURL:    updater.ResolveManifestURL(checkManifestURL, deps.LookupEnv),
				Proxy:          loadProxyConfigForUpdate(resolve),
			})
			if err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, res)
			}
			if res.UpdateAvailable {
				_, err = fmt.Fprintf(deps.Stdout, "update available: %s -> %s (%s)\n", res.CurrentVersion, res.LatestVersion, res.Platform)
			} else {
				_, err = fmt.Fprintf(deps.Stdout, "up to date: %s (%s)\n", res.CurrentVersion, res.Platform)
			}
			return err
		},
	}
	checkCmd.Flags().StringVar(&checkChannel, "channel", updater.DefaultChannel, "Release channel (e.g. latest, beta)")
	checkCmd.Flags().StringVar(&checkManifestURL, "manifest-url", "", "Override engine manifest URL")

	var (
		applyChannel     string
		applyVersion     string
		applyManifestURL string
		applyTarget      string
		applyForce       bool
	)
	applyCmd := &cobra.Command{
		Use:   "apply",
		Short: "Download, verify SHA-256, and atomically update the telegram-engine binary",
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := updater.Apply(cmd.Context(), updater.ApplyOptions{
				CheckOptions: updater.CheckOptions{
					CurrentVersion: version.Version,
					Channel:        applyChannel,
					TargetVersion:  applyVersion,
					ManifestURL:    updater.ResolveManifestURL(applyManifestURL, deps.LookupEnv),
					Proxy:          loadProxyConfigForUpdate(resolve),
				},
				TargetPath: applyTarget,
				Force:      applyForce,
			})
			if err != nil {
				return err
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, res)
			}
			if res.Updated {
				_, err = fmt.Fprintf(deps.Stdout, "updated %s -> %s at %s (restart daemon to take effect)\n", res.PreviousVersion, res.Version, res.BinaryPath)
			} else {
				_, err = fmt.Fprintf(deps.Stdout, "already up to date (%s)\n", res.Version)
			}
			return err
		},
	}
	applyCmd.Flags().StringVar(&applyChannel, "channel", updater.DefaultChannel, "Release channel (e.g. latest, beta)")
	applyCmd.Flags().StringVar(&applyVersion, "version", "", "Install a specific SemVer version (optional)")
	applyCmd.Flags().StringVar(&applyManifestURL, "manifest-url", "", "Override engine manifest URL")
	applyCmd.Flags().StringVar(&applyTarget, "target", "", "Override target binary path")
	applyCmd.Flags().BoolVar(&applyForce, "force", false, "Reinstall even if already at target version")

	updateCmd.AddCommand(checkCmd, applyCmd)
	return updateCmd
}
