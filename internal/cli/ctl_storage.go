package cli

import (
	"fmt"
	"net/http"
	"net/url"

	"github.com/spf13/cobra"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/daemon"
)

func newCtlStorageCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	storageCmd := &cobra.Command{
		Use:   "storage",
		Short: "Inspect and clean local database and media cache storage",
	}
	storageCmd.AddCommand(
		newCtlStorageStatsCmd(deps, resolve, asJSON),
		newCtlStorageCleanCmd(deps, resolve, asJSON),
	)
	return storageCmd
}

func newCtlStorageStatsCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var accountID string
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Show SQLite database and media cache byte sizes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			locked, err := layout.IsDaemonLocked()
			if err != nil {
				return err
			}
			var resp daemon.StorageStatsResponse
			if locked {
				route := "/v1/storage/stats"
				if accountID != "" {
					route += "?account=" + url.QueryEscape(accountID)
				}
				if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodGet, route, nil, &resp); err != nil {
					return err
				}
			} else {
				resp, err = daemon.ComputeStorageStats(layout, accountID)
				if err != nil {
					return err
				}
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "total: %d bytes (db: %d, media: %d)\n", resp.TotalBytes, resp.DBBytes, resp.MediaCacheBytes)
			return err
		},
	}
	cmd.Flags().StringVar(&accountID, "account", "", "Filter stats to a single account ID")
	return cmd
}

func newCtlStorageCleanCmd(deps Deps, resolve func() config.Options, asJSON *bool) *cobra.Command {
	var (
		target        string
		olderThanDays int
		accountID     string
	)
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Clean media_cache or temp_files",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if target != "media_cache" && target != "temp_files" {
				return &config.Error{Code: "invalid_argument", Message: "--target must be media_cache or temp_files"}
			}
			layout, err := resolveLayout(resolve)
			if err != nil {
				return err
			}
			locked, err := layout.IsDaemonLocked()
			if err != nil {
				return err
			}
			req := daemon.StorageCleanRequest{
				Target:        target,
				OlderThanDays: olderThanDays,
				AccountID:     accountID,
			}
			var resp daemon.StorageCleanResponse
			if locked {
				if err := doControlJSON(cmd.Context(), layout.ControlSocketPath(), http.MethodPost, "/v1/storage/clean", req, &resp); err != nil {
					return err
				}
			} else {
				resp, err = daemon.CleanStorageOffline(cmd.Context(), layout, target, olderThanDays, accountID)
				if err != nil {
					return err
				}
			}
			if *asJSON {
				return encodeStdoutJSON(deps.Stdout, resp)
			}
			_, err = fmt.Fprintf(deps.Stdout, "freed %d bytes across %d file(s)\n", resp.FreedBytes, resp.RemovedFiles)
			return err
		},
	}
	cmd.Flags().StringVar(&target, "target", "", "Target to clean: media_cache or temp_files")
	cmd.Flags().IntVar(&olderThanDays, "older-than-days", 0, "Only clean files older than N days (0 = all)")
	cmd.Flags().StringVar(&accountID, "account", "", "Limit cleaning to a single account ID")
	return cmd
}
