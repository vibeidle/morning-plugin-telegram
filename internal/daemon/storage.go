package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// AccountStorageStat reports disk usage for one account.
type AccountStorageStat struct {
	AccountID  string `json:"accountID"`
	DBBytes    int64  `json:"dbBytes"`
	MediaBytes int64  `json:"mediaBytes"`
}

// StorageStatsResponse is the payload of GET /v1/storage/stats and `ctl storage stats`.
type StorageStatsResponse struct {
	OK              bool                 `json:"ok"`
	TotalBytes      int64                `json:"totalBytes"`
	DBBytes         int64                `json:"dbBytes"`
	MediaCacheBytes int64                `json:"mediaCacheBytes"`
	Accounts        []AccountStorageStat `json:"accounts"`
}

// StorageCleanResponse is the payload of POST /v1/storage/clean and `ctl storage clean`.
type StorageCleanResponse struct {
	OK           bool  `json:"ok"`
	FreedBytes   int64 `json:"freedBytes"`
	RemovedFiles int   `json:"removedFiles"`
}

// ComputeStorageStats computes database and media directory byte sizes for all or one account.
func ComputeStorageStats(layout config.Layout, filterAccountID string) (StorageStatsResponse, error) {
	accs, err := layout.LoadAccounts()
	if err != nil {
		return StorageStatsResponse{}, err
	}
	res := StorageStatsResponse{
		OK:       true,
		Accounts: make([]AccountStorageStat, 0, len(accs.Accounts)),
	}
	for _, entry := range accs.Accounts {
		if filterAccountID != "" && entry.ID != filterAccountID {
			continue
		}
		dbBytes := dbFileSize(layout, entry.ID)
		mediaBytes := mediaDirSize(layout, entry.ID)
		res.Accounts = append(res.Accounts, AccountStorageStat{
			AccountID:  entry.ID,
			DBBytes:    dbBytes,
			MediaBytes: mediaBytes,
		})
		res.DBBytes += dbBytes
		res.MediaCacheBytes += mediaBytes
	}
	res.TotalBytes = res.DBBytes + res.MediaCacheBytes
	return res, nil
}

// CleanStorageOffline cleans media_cache or temp_files when daemon is stopped.
func CleanStorageOffline(ctx context.Context, layout config.Layout, target string, olderThanDays int, filterAccountID string) (StorageCleanResponse, error) {
	accs, err := layout.LoadAccounts()
	if err != nil {
		return StorageCleanResponse{}, err
	}
	var out StorageCleanResponse
	out.OK = true
	for _, entry := range accs.Accounts {
		if filterAccountID != "" && entry.ID != filterAccountID {
			continue
		}
		// M13: Skip cleaning temp_files for any account whose account.lock is held by an active process
		// (e.g. standalone `serve --account`), protecting active downloads across processes.
		var accLock *config.FileLock
		if target == "temp_files" {
			l, lockErr := layout.AcquireAccountLock(entry.ID)
			if lockErr != nil {
				if config.CodeOf(lockErr) == config.ErrCodeLockHeld {
					continue
				}
				return out, lockErr
			}
			accLock = l
		}
		dbPath, err := layout.DBPath(entry.ID)
		if err != nil {
			if accLock != nil {
				_ = accLock.Unlock()
			}
			continue
		}
		mediaDir, err := layout.MediaDir(entry.ID)
		if err != nil {
			if accLock != nil {
				_ = accLock.Unlock()
			}
			continue
		}
		st, err := store.Open(ctx, dbPath)
		if err != nil {
			if accLock != nil {
				_ = accLock.Unlock()
			}
			return out, err
		}
		mgr, err := media.NewManager(media.Options{
			ServiceCtx: ctx,
			Store:      st,
			MediaDir:   mediaDir,
		})
		if err != nil {
			_ = st.Close()
			if accLock != nil {
				_ = accLock.Unlock()
			}
			return out, err
		}
		stats, cleanErr := mgr.Clean(ctx, target, olderThanDays)
		mgr.Close()
		_ = st.Close()
		if accLock != nil {
			_ = accLock.Unlock()
		}
		if cleanErr != nil {
			return out, cleanErr
		}
		out.FreedBytes += stats.FreedBytes
		out.RemovedFiles += stats.RemovedFiles
	}
	return out, nil
}

func dbFileSize(layout config.Layout, accountID string) int64 {
	dbPath, err := layout.DBPath(accountID)
	if err != nil {
		return 0
	}
	var total int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if info, err := os.Stat(dbPath + suffix); err == nil && !info.IsDir() {
			total += info.Size()
		}
	}
	return total
}

func mediaDirSize(layout config.Layout, accountID string) int64 {
	mediaDir, err := layout.MediaDir(accountID)
	if err != nil {
		return 0
	}
	entries, err := os.ReadDir(mediaDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		return 0
	}
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if info, err := e.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func removeMediaFiles(mediaDir string) {
	entries, err := os.ReadDir(mediaDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		_ = os.Remove(filepath.Join(mediaDir, e.Name()))
	}
}
