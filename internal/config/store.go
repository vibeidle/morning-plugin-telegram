package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

// ProxyConfig stores global proxy settings on disk (including secrets).
// Use Summary() whenever serializing to CLI/HTTP responses or logs.
type ProxyConfig struct {
	Mode     string `json:"mode"`
	Host     string `json:"host,omitempty"`
	Port     int    `json:"port,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	Secret   string `json:"secret,omitempty"`
}

// Summary returns a redacted ProxySummary without plaintext credentials.
func (p ProxyConfig) Summary() contract.ProxySummary {
	mode := p.Mode
	if mode == "" {
		mode = contract.ProxyModeSystem
	}
	summary := contract.ProxySummary{
		Mode:        mode,
		Host:        p.Host,
		Port:        p.Port,
		Username:    p.Username,
		HasPassword: p.Password != "",
		HasSecret:   p.Secret != "",
	}
	if mode == contract.ProxyModeSystem {
		summary.Effective = ResolveSystemProxy().EffectiveSummary()
	}
	return summary
}

// AccountEntry represents one registered account in accounts.json.
type AccountEntry struct {
	ID          string    `json:"id"`
	AccountType string    `json:"accountType"`
	Engine      string    `json:"engine"`
	Label       string    `json:"label,omitempty"`
	Enabled     bool      `json:"enabled"`
	BoundTGID   int64     `json:"boundTGID"`
	CreatedAt   time.Time `json:"createdAt,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt,omitempty"`
}

// AccountsFile is persisted at <dataDir>/accounts.json (0600).
type AccountsFile struct {
	Generation     int64          `json:"generation"`
	DefaultAPIID   int            `json:"defaultApiID,omitempty"`
	DefaultAPIHash string         `json:"defaultApiHash,omitempty"`
	Proxy          ProxyConfig    `json:"proxy"`
	Accounts       []AccountEntry `json:"accounts"`
}

// CredentialsFile is persisted at <accountDir>/credentials.json (0600).
type CredentialsFile struct {
	Generation  int64     `json:"generation"`
	AccountID   string    `json:"account_id"`
	AccountType string    `json:"account_type"`
	BoundTGID   int64     `json:"bound_tg_id"`
	Engine      string    `json:"engine"`
	BotToken    string    `json:"token,omitempty"`
	APIID       int       `json:"api_id,omitempty"`
	APIHash     string    `json:"api_hash,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

// WriteAtomic writes data to a temporary file in the same directory with perm,
// fsyncs it, atomically renames it onto path, and fsyncs the parent directory.
func WriteAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := ensureDir(dir); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", path, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("fsync temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		cleanup()
		return fmt.Errorf("rename temp file to %s: %w", path, err)
	}
	if df, err := os.Open(dir); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// LoadAccounts reads <dataDir>/accounts.json. If the file does not exist,
// returns a zero-generation default AccountsFile with system proxy mode.
func (l Layout) LoadAccounts() (*AccountsFile, error) {
	raw, err := os.ReadFile(l.AccountsFilePath())
	if errors.Is(err, os.ErrNotExist) {
		return &AccountsFile{
			Generation: 0,
			Proxy:      ProxyConfig{Mode: contract.ProxyModeSystem},
			Accounts:   []AccountEntry{},
		}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read accounts.json: %w", err)
	}
	var cfg AccountsFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode accounts.json: %w", err)
	}
	if cfg.Proxy.Mode == "" {
		cfg.Proxy.Mode = contract.ProxyModeSystem
	}
	if cfg.Accounts == nil {
		cfg.Accounts = []AccountEntry{}
	}
	return &cfg, nil
}

// SaveAccounts acquires credentials.lock, verifies disk generation equals expectedGeneration,
// increments generation by 1, and writes accounts.json atomically with 0600 permissions.
func (l Layout) SaveAccounts(ctx context.Context, expectedGeneration int64, cfg *AccountsFile) error {
	lock, err := l.AcquireCredentialsLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	return l.SaveAccountsLocked(expectedGeneration, cfg)
}

// SaveAccountsLocked saves accounts.json assuming caller already holds credentials.lock.
func (l Layout) SaveAccountsLocked(expectedGeneration int64, cfg *AccountsFile) error {
	if cfg == nil {
		return fmt.Errorf("accounts config is nil")
	}
	current, err := l.LoadAccounts()
	if err != nil {
		return err
	}
	if current.Generation != expectedGeneration {
		return &Error{
			Code:    ErrCodeGenerationConflict,
			Message: fmt.Sprintf("accounts.json generation conflict: expected %d, found %d", expectedGeneration, current.Generation),
		}
	}
	if cfg.Proxy.Mode == "" {
		cfg.Proxy.Mode = contract.ProxyModeSystem
	}
	if cfg.Accounts == nil {
		cfg.Accounts = []AccountEntry{}
	}
	cfg.Generation = expectedGeneration + 1
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode accounts.json: %w", err)
	}
	raw = append(raw, '\n')
	return WriteAtomic(l.AccountsFilePath(), raw, FilePerm)
}

// LoadCredentials reads <accountDir>/credentials.json.
func (l Layout) LoadCredentials(accountID string) (*CredentialsFile, error) {
	path, err := l.CredentialsFilePath(accountID)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var creds CredentialsFile
	if err := json.Unmarshal(raw, &creds); err != nil {
		return nil, fmt.Errorf("decode credentials.json for %s: %w", accountID, err)
	}
	return &creds, nil
}

// SaveCredentials acquires credentials.lock, checks generation and bound_tg_id immutability,
// increments generation by 1, and writes credentials.json atomically with 0600 permissions.
func (l Layout) SaveCredentials(ctx context.Context, accountID string, expectedGeneration int64, creds *CredentialsFile) error {
	lock, err := l.AcquireCredentialsLock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	return l.SaveCredentialsLocked(accountID, expectedGeneration, creds)
}

// SaveCredentialsLocked saves credentials.json assuming caller already holds credentials.lock.
func (l Layout) SaveCredentialsLocked(accountID string, expectedGeneration int64, creds *CredentialsFile) error {
	if creds == nil {
		return fmt.Errorf("credentials is nil")
	}
	accountType, parsedTGID, _, err := ParseAccountID(accountID)
	if err != nil {
		return err
	}
	if creds.AccountID != "" && creds.AccountID != accountID {
		return &Error{
			Code:    ErrCodeAccountConflict,
			Message: fmt.Sprintf("credentials account_id %q does not match target %q", creds.AccountID, accountID),
		}
	}
	if creds.BoundTGID != 0 && creds.BoundTGID != parsedTGID {
		return &Error{
			Code:    ErrCodeAccountConflict,
			Message: fmt.Sprintf("credentials bound_tg_id %d does not match account id %q", creds.BoundTGID, accountID),
		}
	}
	if _, err := l.EnsureAccountDirs(accountID); err != nil {
		return err
	}
	path, err := l.CredentialsFilePath(accountID)
	if err != nil {
		return err
	}

	var currentGen int64
	existing, err := l.LoadCredentials(accountID)
	switch {
	case err == nil:
		currentGen = existing.Generation
		if existing.BoundTGID != 0 && existing.BoundTGID != parsedTGID {
			return &Error{
				Code:    ErrCodeAccountConflict,
				Message: fmt.Sprintf("bound_tg_id mismatch: existing %d vs new %d", existing.BoundTGID, parsedTGID),
			}
		}
	case errors.Is(err, os.ErrNotExist):
		currentGen = 0
	default:
		return err
	}

	if currentGen != expectedGeneration {
		return &Error{
			Code:    ErrCodeGenerationConflict,
			Message: fmt.Sprintf("credentials.json generation conflict for %s: expected %d, found %d", accountID, expectedGeneration, currentGen),
		}
	}

	creds.AccountID = accountID
	creds.AccountType = accountType
	creds.BoundTGID = parsedTGID
	creds.Generation = expectedGeneration + 1
	if creds.UpdatedAt.IsZero() {
		creds.UpdatedAt = time.Now().UTC()
	}

	raw, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return fmt.Errorf("encode credentials.json for %s: %w", accountID, err)
	}
	raw = append(raw, '\n')
	return WriteAtomic(path, raw, FilePerm)
}
