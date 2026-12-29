package updater

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

const (
	// DefaultManifestURL points to the rolling engine-latest GitHub Release pointer asset.
	// Using github.com/.../releases/download avoids GitHub's 60 req/hr unauthenticated API rate limit.
	DefaultManifestURL = "https://github.com/vibeidle/morning-plugin-telegram/releases/download/engine-latest/engine-manifest.json"

	// EnvManifestURL overrides DefaultManifestURL for mirrors or offline self-tests.
	EnvManifestURL = "TELEGRAM_ENGINE_MANIFEST_URL"

	// DefaultChannel is the release channel tracked when no channel is specified.
	DefaultChannel = "latest"

	maxManifestBytes int64 = 1 << 20   // 1 MiB
	maxArchiveBytes  int64 = 128 << 20 // 128 MiB
	maxBinaryBytes   int64 = 128 << 20 // 128 MiB
)

// manifest404RetryDelay is the brief backoff before retrying once on HTTP 404
// (covering the short asset replacement window during `gh release upload --clobber`).
// Tests may override this delay to keep suites fast and deterministic.
var manifest404RetryDelay = 1500 * time.Millisecond

// EngineManifest is the static release index published to engine-latest/engine-manifest.json.
type EngineManifest struct {
	SchemaVersion int                      `json:"schemaVersion"`
	Channels      map[string]string        `json:"channels"`
	Versions      map[string]ManifestEntry `json:"versions"`
}

// ManifestEntry describes one published telegram-engine release.
type ManifestEntry struct {
	PublishedAt string                   `json:"publishedAt,omitempty"`
	Changelog   string                   `json:"changelog,omitempty"`
	Assets      map[string]ManifestAsset `json:"assets"`
}

// ManifestAsset describes one platform archive and its expected SHA-256 digest.
type ManifestAsset struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
}

// CheckOptions configures an update availability check.
type CheckOptions struct {
	CurrentVersion string
	Channel        string
	TargetVersion  string // optional explicit SemVer pin
	ManifestURL    string
	Platform       string // defaults to runtime.GOOS + "/" + runtime.GOARCH
	HTTPClient     *http.Client
	Proxy          config.ProxyConfig
}

// CheckResult is the JSON-serializable output of `ctl update check`.
type CheckResult struct {
	OK              bool   `json:"ok"`
	CurrentVersion  string `json:"currentVersion"`
	LatestVersion   string `json:"latestVersion"`
	Channel         string `json:"channel"`
	Platform        string `json:"platform"`
	UpdateAvailable bool   `json:"updateAvailable"`
	PublishedAt     string `json:"publishedAt,omitempty"`
	Changelog       string `json:"changelog,omitempty"`
	AssetURL        string `json:"assetURL,omitempty"`
	SHA256          string `json:"sha256,omitempty"`
	Size            int64  `json:"size,omitempty"`
}

// ApplyOptions configures downloading, verifying, and installing an engine update.
type ApplyOptions struct {
	CheckOptions
	TargetPath string // defaults to resolved os.Executable()
	Force      bool
}

// ApplyResult is the JSON-serializable output of `ctl update apply`.
type ApplyResult struct {
	OK              bool   `json:"ok"`
	PreviousVersion string `json:"previousVersion"`
	Version         string `json:"version"`
	BinaryPath      string `json:"binaryPath"`
	Updated         bool   `json:"updated"`
	RestartRequired bool   `json:"restartRequired"`
}

// ResolveManifestURL returns the effective manifest URL (explicit > env > DefaultManifestURL).
func ResolveManifestURL(explicit string, lookupEnv func(string) string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if lookupEnv != nil {
		if s := strings.TrimSpace(lookupEnv(EnvManifestURL)); s != "" {
			return s
		}
	}
	return DefaultManifestURL
}

// NewHTTPClient builds an *http.Client honoring proxyCfg (falling back to system proxy for mtproxy).
func NewHTTPClient(proxyCfg config.ProxyConfig, timeout time.Duration) (*http.Client, error) {
	if strings.EqualFold(strings.TrimSpace(proxyCfg.Mode), contract.ProxyModeMTProxy) {
		proxyCfg = config.ProxyConfig{Mode: contract.ProxyModeSystem}
	}
	tr, err := botapi.BuildTransport(proxyCfg)
	if err != nil {
		return nil, err
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("updater: stopped after 10 redirects")
			}
			if err := validateDownloadURL(req.URL.String()); err != nil {
				return err
			}
			// Strip sensitive headers across origins.
			if len(via) > 0 && req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
				req.Header.Del("Cookie")
			}
			return nil
		},
	}, nil
}

func validateDownloadURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u == nil {
		return &config.Error{Code: "invalid_argument", Message: "invalid download URL"}
	}
	if u.User != nil {
		return &config.Error{Code: "invalid_argument", Message: "download URL must not contain userinfo"}
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Host == "" {
			return &config.Error{Code: "invalid_argument", Message: "download URL missing host"}
		}
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return &config.Error{Code: "invalid_argument", Message: fmt.Sprintf("non-loopback HTTP URL rejected: %s", u.Redacted())}
	default:
		return &config.Error{Code: "invalid_argument", Message: fmt.Sprintf("unsupported URL scheme %q", u.Scheme)}
	}
}

// FetchManifest downloads and validates engine-manifest.json.
// On HTTP 404 it retries once after a short delay (1.5s default) to ride out the
// brief asset-replacement window when engine-latest is updated with --clobber.
func FetchManifest(ctx context.Context, client *http.Client, manifestURL string) (*EngineManifest, error) {
	if err := validateDownloadURL(manifestURL); err != nil {
		return nil, err
	}

	var raw []byte
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "morning-telegram-engine-updater")

		resp, err := client.Do(req)
		if err != nil {
			return nil, &config.Error{
				Code:    "network_error",
				Message: fmt.Sprintf("failed to fetch engine manifest: %v", err),
			}
		}

		if resp.StatusCode == http.StatusNotFound && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if manifest404RetryDelay > 0 {
				timer := time.NewTimer(manifest404RetryDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				case <-timer.C:
				}
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			statusCode := resp.StatusCode
			_ = resp.Body.Close()
			return nil, &config.Error{
				Code:    "manifest_fetch_failed",
				Message: fmt.Sprintf("engine manifest HTTP %d", statusCode),
			}
		}

		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		raw = body
		break
	}
	if int64(len(raw)) > maxManifestBytes {
		return nil, &config.Error{Code: "manifest_invalid", Message: "engine manifest exceeds 1 MiB limit"}
	}

	var m EngineManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, &config.Error{Code: "manifest_invalid", Message: fmt.Sprintf("invalid engine manifest JSON: %v", err)}
	}
	if m.SchemaVersion != 1 {
		return nil, &config.Error{Code: "manifest_invalid", Message: fmt.Sprintf("unsupported engine manifest schemaVersion %d", m.SchemaVersion)}
	}
	if len(m.Versions) == 0 {
		return nil, &config.Error{Code: "manifest_invalid", Message: "engine manifest has no versions"}
	}
	return &m, nil
}

// Check queries the engine manifest and reports whether an update is available for this platform.
func Check(ctx context.Context, opts CheckOptions) (CheckResult, error) {
	channel := strings.TrimSpace(opts.Channel)
	if channel == "" {
		channel = DefaultChannel
	}
	platform := strings.TrimSpace(opts.Platform)
	if platform == "" {
		platform = runtime.GOOS + "/" + runtime.GOARCH
	}
	manifestURL := strings.TrimSpace(opts.ManifestURL)
	if manifestURL == "" {
		manifestURL = DefaultManifestURL
	}

	client := opts.HTTPClient
	if client == nil {
		var err error
		client, err = NewHTTPClient(opts.Proxy, 30*time.Second)
		if err != nil {
			return CheckResult{}, err
		}
	}

	m, err := FetchManifest(ctx, client, manifestURL)
	if err != nil {
		return CheckResult{}, err
	}

	targetVer := strings.TrimPrefix(strings.TrimSpace(opts.TargetVersion), "v")
	if targetVer == "" {
		targetVer = strings.TrimPrefix(strings.TrimSpace(m.Channels[channel]), "v")
	}
	if targetVer == "" {
		return CheckResult{}, &config.Error{
			Code:    "not_found",
			Message: fmt.Sprintf("channel %q not found in engine manifest", channel),
		}
	}

	entry, ok := m.Versions[targetVer]
	if !ok {
		return CheckResult{}, &config.Error{
			Code:    "manifest_invalid",
			Message: fmt.Sprintf("version %q referenced by channel %q missing from manifest versions", targetVer, channel),
		}
	}
	asset, ok := entry.Assets[platform]
	if !ok {
		return CheckResult{}, &config.Error{
			Code:    "unsupported_platform",
			Message: fmt.Sprintf("no telegram-engine asset for platform %s in version %s", platform, targetVer),
		}
	}
	if err := validateDownloadURL(asset.URL); err != nil {
		return CheckResult{}, err
	}
	digest := strings.ToLower(strings.TrimSpace(asset.SHA256))
	if len(digest) != 64 {
		return CheckResult{}, &config.Error{Code: "manifest_invalid", Message: "asset sha256 must be a 64-char hex digest"}
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return CheckResult{}, &config.Error{Code: "manifest_invalid", Message: "asset sha256 is not valid hex"}
	}

	cur := strings.TrimPrefix(strings.TrimSpace(opts.CurrentVersion), "v")
	available := CompareSemVer(cur, targetVer) < 0

	return CheckResult{
		OK:              true,
		CurrentVersion:  cur,
		LatestVersion:   targetVer,
		Channel:         channel,
		Platform:        platform,
		UpdateAvailable: available,
		PublishedAt:     entry.PublishedAt,
		Changelog:       entry.Changelog,
		AssetURL:        asset.URL,
		SHA256:          digest,
		Size:            asset.Size,
	}, nil
}

// Apply downloads, SHA-256 verifies, extracts, and atomically replaces the telegram-engine binary.
func Apply(ctx context.Context, opts ApplyOptions) (ApplyResult, error) {
	client := opts.HTTPClient
	if client == nil {
		var err error
		client, err = NewHTTPClient(opts.Proxy, 5*time.Minute)
		if err != nil {
			return ApplyResult{}, err
		}
	}
	checkOpts := opts.CheckOptions
	checkOpts.HTTPClient = client

	chk, err := Check(ctx, checkOpts)
	if err != nil {
		return ApplyResult{}, err
	}

	targetPath := strings.TrimSpace(opts.TargetPath)
	if targetPath == "" {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return ApplyResult{}, fmt.Errorf("updater: resolve executable path: %w", exeErr)
		}
		if resolved, symErr := filepath.EvalSymlinks(exe); symErr == nil && resolved != "" {
			exe = resolved
		}
		targetPath = exe
	}

	if !chk.UpdateAvailable && !opts.Force && strings.TrimSpace(opts.TargetVersion) == "" {
		return ApplyResult{
			OK:              true,
			PreviousVersion: chk.CurrentVersion,
			Version:         chk.CurrentVersion,
			BinaryPath:      targetPath,
			Updated:         false,
			RestartRequired: false,
		}, nil
	}

	targetDir := filepath.Dir(targetPath)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return ApplyResult{}, fmt.Errorf("updater: ensure target dir: %w", err)
	}

	archiveFile, err := os.CreateTemp(targetDir, ".telegram-engine-archive-*")
	if err != nil {
		return ApplyResult{}, fmt.Errorf("updater: create temp archive: %w", err)
	}
	archivePath := archiveFile.Name()
	defer func() { _ = os.Remove(archivePath) }()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, chk.AssetURL, nil)
	if err != nil {
		_ = archiveFile.Close()
		return ApplyResult{}, err
	}
	req.Header.Set("User-Agent", "morning-telegram-engine-updater")

	resp, err := client.Do(req)
	if err != nil {
		_ = archiveFile.Close()
		return ApplyResult{}, &config.Error{
			Code:    "network_error",
			Message: fmt.Sprintf("failed to download engine archive: %v", err),
		}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_ = archiveFile.Close()
		return ApplyResult{}, &config.Error{
			Code:    "download_failed",
			Message: fmt.Sprintf("engine archive HTTP %d", resp.StatusCode),
		}
	}

	h := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(archiveFile, h), io.LimitReader(resp.Body, maxArchiveBytes+1))
	closeErr := archiveFile.Close()
	if copyErr != nil {
		return ApplyResult{}, copyErr
	}
	if closeErr != nil {
		return ApplyResult{}, closeErr
	}
	if written > maxArchiveBytes {
		return ApplyResult{}, &config.Error{Code: "download_failed", Message: "engine archive exceeds 128 MiB limit"}
	}

	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != chk.SHA256 {
		return ApplyResult{}, &config.Error{
			Code:    "checksum_mismatch",
			Message: fmt.Sprintf("engine archive SHA-256 mismatch: got %s, want %s", gotSHA, chk.SHA256),
		}
	}

	binName := expectedBinaryName(chk.Platform)
	stagedFile, err := os.CreateTemp(targetDir, ".telegram-engine-new-*")
	if err != nil {
		return ApplyResult{}, fmt.Errorf("updater: create temp binary: %w", err)
	}
	stagedPath := stagedFile.Name()
	defer func() { _ = os.Remove(stagedPath) }()

	if err := extractBinary(archivePath, chk.AssetURL, binName, stagedFile); err != nil {
		_ = stagedFile.Close()
		return ApplyResult{}, err
	}
	if err := stagedFile.Chmod(0o755); err != nil {
		_ = stagedFile.Close()
		return ApplyResult{}, err
	}
	if err := stagedFile.Sync(); err != nil {
		_ = stagedFile.Close()
		return ApplyResult{}, err
	}
	if err := stagedFile.Close(); err != nil {
		return ApplyResult{}, err
	}

	if err := atomicReplace(stagedPath, targetPath); err != nil {
		return ApplyResult{}, fmt.Errorf("updater: replace binary %s: %w", targetPath, err)
	}

	return ApplyResult{
		OK:              true,
		PreviousVersion: chk.CurrentVersion,
		Version:         chk.LatestVersion,
		BinaryPath:      targetPath,
		Updated:         true,
		RestartRequired: true,
	}, nil
}

func expectedBinaryName(platform string) string {
	if strings.HasPrefix(platform, "windows/") {
		return "telegram-engine.exe"
	}
	return "telegram-engine"
}

func extractBinary(archivePath, assetURL, wantName string, dst io.Writer) error {
	lowerURL := strings.ToLower(assetURL)
	if strings.HasSuffix(lowerURL, ".zip") {
		return extractFromZip(archivePath, wantName, dst)
	}
	return extractFromTarGz(archivePath, wantName, dst)
}

func extractFromTarGz(archivePath, wantName string, dst io.Writer) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return &config.Error{Code: "archive_invalid", Message: fmt.Sprintf("open gzip archive: %v", err)}
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return &config.Error{Code: "archive_invalid", Message: fmt.Sprintf("read tar archive: %v", err)}
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if path.Base(hdr.Name) != wantName {
			continue
		}
		n, err := io.Copy(dst, io.LimitReader(tr, maxBinaryBytes+1))
		if err != nil {
			return err
		}
		if n > maxBinaryBytes {
			return &config.Error{Code: "archive_invalid", Message: "extracted binary exceeds 128 MiB limit"}
		}
		return nil
	}
	return &config.Error{Code: "archive_invalid", Message: fmt.Sprintf("binary %q not found in tar.gz archive", wantName)}
}

func extractFromZip(archivePath, wantName string, dst io.Writer) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return &config.Error{Code: "archive_invalid", Message: fmt.Sprintf("open zip archive: %v", err)}
	}
	defer func() { _ = zr.Close() }()

	for _, f := range zr.File {
		if f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if path.Base(f.Name) != wantName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		n, copyErr := io.Copy(dst, io.LimitReader(rc, maxBinaryBytes+1))
		closeErr := rc.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if n > maxBinaryBytes {
			return &config.Error{Code: "archive_invalid", Message: "extracted binary exceeds 128 MiB limit"}
		}
		return nil
	}
	return &config.Error{Code: "archive_invalid", Message: fmt.Sprintf("binary %q not found in zip archive", wantName)}
}

func atomicReplace(stagedPath, targetPath string) error {
	if err := os.Rename(stagedPath, targetPath); err == nil {
		return nil
	} else if runtime.GOOS != "windows" {
		return err
	}
	// On Windows, a running executable can be renamed out of the way before placing the new binary.
	backupPath := targetPath + ".old"
	_ = os.Remove(backupPath)
	if err := os.Rename(targetPath, backupPath); err != nil {
		return err
	}
	if err := os.Rename(stagedPath, targetPath); err != nil {
		_ = os.Rename(backupPath, targetPath)
		return err
	}
	return nil
}

type semVer struct {
	major int
	minor int
	patch int
	pre   string
	valid bool
}

func parseSemVer(raw string) semVer {
	s := strings.TrimPrefix(strings.TrimSpace(raw), "v")
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	var pre string
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		pre = s[idx+1:]
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return semVer{}
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return semVer{}
	}
	return semVer{major: maj, minor: min, patch: pat, pre: pre, valid: true}
}

// CompareSemVer compares two SemVer strings, returning -1 if a < b, 0 if a == b, +1 if a > b.
// Stable releases compare greater than prereleases of the same core version (e.g. 0.0.1 > 0.0.1-dev).
func CompareSemVer(a, b string) int {
	sa, sb := parseSemVer(a), parseSemVer(b)
	if !sa.valid || !sb.valid {
		return strings.Compare(strings.TrimPrefix(strings.TrimSpace(a), "v"), strings.TrimPrefix(strings.TrimSpace(b), "v"))
	}
	if sa.major != sb.major {
		if sa.major < sb.major {
			return -1
		}
		return 1
	}
	if sa.minor != sb.minor {
		if sa.minor < sb.minor {
			return -1
		}
		return 1
	}
	if sa.patch != sb.patch {
		if sa.patch < sb.patch {
			return -1
		}
		return 1
	}
	if sa.pre == sb.pre {
		return 0
	}
	if sa.pre == "" {
		return 1
	}
	if sb.pre == "" {
		return -1
	}
	return strings.Compare(sa.pre, sb.pre)
}
