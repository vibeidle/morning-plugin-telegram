package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

const (
	// DirPerm is the mandatory permission mask for all data directories.
	DirPerm os.FileMode = 0o700
	// FilePerm is the mandatory permission mask for sensitive files, locks, SQLite DBs, and control.sock.
	FilePerm os.FileMode = 0o600
)

// FlagValues holds explicit CLI flag overrides.
type FlagValues struct {
	DataDir    string
	MorningURL string
	MorningKey string
}

// Options holds resolved runtime paths and endpoints.
type Options struct {
	MorningHome string
	DataDir     string
	MorningURL  string
	MorningKey  string
	Supervised  bool
}

// ResolveOptions resolves CLI/env configuration using SPEC §2.2 precedence:
//   - DataDir: --data-dir > TELEGRAM_DATA_DIR > MORNING_PLUGIN_DATA_DIR > $MORNING_HOME/data/plugins/telegram
//   - MorningURL: --morning-url > MORNING_CHANNEL_ADDRESS > TELEGRAM_MORNING_URL > unix://$MORNING_HOME/run/channel.sock
//   - MorningKey: --key > MORNING_API_KEY > TELEGRAM_MORNING_KEY
//   - Supervised: MORNING_SERVICE_SUPERVISED == "1"
func ResolveOptions(flags FlagValues, lookupEnv func(string) string) Options {
	useDefaultEnv := lookupEnv == nil
	if useDefaultEnv {
		lookupEnv = os.Getenv
	}
	getEnv := func(k string) string {
		return strings.TrimSpace(lookupEnv(k))
	}

	morningHome := getEnv("MORNING_HOME")
	if morningHome == "" {
		home := firstNonEmpty(getEnv("HOME"), getEnv("USERPROFILE"))
		if home == "" && useDefaultEnv {
			if h, err := os.UserHomeDir(); err == nil {
				home = strings.TrimSpace(h)
			}
		}
		if home != "" {
			morningHome = filepath.Join(home, ".morning")
		}
	}

	dataDir := firstNonEmpty(
		strings.TrimSpace(flags.DataDir),
		getEnv("TELEGRAM_DATA_DIR"),
		getEnv("MORNING_PLUGIN_DATA_DIR"),
	)
	if dataDir == "" && morningHome != "" {
		dataDir = filepath.Join(morningHome, "data", "plugins", "telegram")
	}

	morningURL := firstNonEmpty(
		strings.TrimSpace(flags.MorningURL),
		getEnv("MORNING_CHANNEL_ADDRESS"),
		getEnv("TELEGRAM_MORNING_URL"),
	)
	if morningURL == "" && morningHome != "" {
		morningURL = "unix://" + filepath.Join(morningHome, "run", "channel.sock")
	}

	morningKey := firstNonEmpty(
		strings.TrimSpace(flags.MorningKey),
		getEnv("MORNING_API_KEY"),
		getEnv("TELEGRAM_MORNING_KEY"),
	)

	return Options{
		MorningHome: morningHome,
		DataDir:     dataDir,
		MorningURL:  morningURL,
		MorningKey:  morningKey,
		Supervised:  getEnv("MORNING_SERVICE_SUPERVISED") == "1",
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// ParseAccountID validates an accountID ("bot:<tg_id>" or "user:<tg_id>") and returns
// its accountType, numeric Telegram ID, and filesystem-safe directory name ("bot_<id>" / "user_<id>").
func ParseAccountID(accountID string) (accountType string, tgID int64, dirName string, err error) {
	kind, idStr, ok := strings.Cut(accountID, ":")
	if !ok || (kind != contract.AccountTypeBot && kind != contract.AccountTypeUser) {
		return "", 0, "", &Error{
			Code:    ErrCodeInvalidAccountID,
			Message: fmt.Sprintf("invalid account id %q", accountID),
		}
	}
	id, parseErr := strconv.ParseInt(idStr, 10, 64)
	if parseErr != nil || id <= 0 || strconv.FormatInt(id, 10) != idStr {
		return "", 0, "", &Error{
			Code:    ErrCodeInvalidAccountID,
			Message: fmt.Sprintf("invalid numeric id in account id %q", accountID),
		}
	}
	return kind, id, kind + "_" + idStr, nil
}

// Layout manages the on-disk directory structure under DataDir.
type Layout struct {
	DataDir string
}

// NewLayout creates a Layout rooted at dataDir.
func NewLayout(dataDir string) Layout {
	return Layout{DataDir: filepath.Clean(dataDir)}
}

// EnsureRoot creates the root data directory and accounts directory with 0700 permissions.
func (l Layout) EnsureRoot() error {
	if err := ensureDir(l.DataDir); err != nil {
		return err
	}
	return ensureDir(l.AccountsRootDir())
}

// DaemonLockPath returns <dataDir>/daemon.lock.
func (l Layout) DaemonLockPath() string {
	return filepath.Join(l.DataDir, "daemon.lock")
}

// CredentialsLockPath returns <dataDir>/credentials.lock.
func (l Layout) CredentialsLockPath() string {
	return filepath.Join(l.DataDir, "credentials.lock")
}

// ControlSocketPath returns <dataDir>/control.sock on Unix or a per-user named pipe on Windows.
func (l Layout) ControlSocketPath() string {
	return controlSocketPath(l.DataDir)
}

// AccountsFilePath returns <dataDir>/accounts.json.
func (l Layout) AccountsFilePath() string {
	return filepath.Join(l.DataDir, "accounts.json")
}

// AccountsRootDir returns <dataDir>/accounts.
func (l Layout) AccountsRootDir() string {
	return filepath.Join(l.DataDir, "accounts")
}

// AccountDir returns <dataDir>/accounts/{bot|user}_<id>.
func (l Layout) AccountDir(accountID string) (string, error) {
	_, _, dirName, err := ParseAccountID(accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(l.AccountsRootDir(), dirName), nil
}

// EnsureAccountDirs creates the account directory and its state/ and media/ subdirectories with 0700 permissions.
func (l Layout) EnsureAccountDirs(accountID string) (string, error) {
	if err := l.EnsureRoot(); err != nil {
		return "", err
	}
	dir, err := l.AccountDir(accountID)
	if err != nil {
		return "", err
	}
	for _, sub := range []string{dir, filepath.Join(dir, "state"), filepath.Join(dir, "media")} {
		if err := ensureDir(sub); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// AccountLockPath returns <accountDir>/account.lock.
func (l Layout) AccountLockPath(accountID string) (string, error) {
	dir, err := l.AccountDir(accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "account.lock"), nil
}

// CredentialsFilePath returns <accountDir>/credentials.json.
func (l Layout) CredentialsFilePath(accountID string) (string, error) {
	dir, err := l.AccountDir(accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

// SessionFilePath returns <accountDir>/session.json.
func (l Layout) SessionFilePath(accountID string) (string, error) {
	dir, err := l.AccountDir(accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "session.json"), nil
}

// StateDir returns <accountDir>/state.
func (l Layout) StateDir(accountID string) (string, error) {
	dir, err := l.AccountDir(accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "state"), nil
}

// DBPath returns <accountDir>/telegram.db.
func (l Layout) DBPath(accountID string) (string, error) {
	dir, err := l.AccountDir(accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "telegram.db"), nil
}

// MediaDir returns <accountDir>/media.
func (l Layout) MediaDir(accountID string) (string, error) {
	dir, err := l.AccountDir(accountID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "media"), nil
}

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, DirPerm); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	if err := os.Chmod(dir, DirPerm); err != nil {
		return fmt.Errorf("chmod dir %s: %w", dir, err)
	}
	return nil
}
