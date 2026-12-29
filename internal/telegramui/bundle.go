// Package telegramui embeds and validates the multi-file custom Telegram Channel view bundle,
// deriving deterministic RFC 9562 UUIDv7 file_ IDs, Morning Snapshot digests, UIManifest
// declarations, and read-only HTTP static asset serving exempt from account login/offline gates.
package telegramui

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	channelmodel "github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"
	"github.com/vibeidle/morning/pkg/mediaref"
)

const (
	// EntryPath is the canonical HTML entry document path matching Morning's ChannelBundleEntry.
	EntryPath = "index.html"
	// MaxAssets is Morning's ui.manifest non-entry asset count ceiling.
	MaxAssets = 256
	// MaxAssetNameLen is Morning's ui.manifest asset relative path length ceiling.
	MaxAssetNameLen = 256
	// MaxBundleBytes is Morning's pluginview.MaxOutput total bundle size ceiling (32 MiB).
	MaxBundleBytes = 32 << 20
)

var (
	headTagPattern       = regexp.MustCompile(`(?i)<head\b[^>]*>`)
	scriptSrcTagPattern  = regexp.MustCompile(`(?i)<script\b[^>]*\bsrc\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	stylesheetTagPattern = regexp.MustCompile(`(?i)<link\b[^>]*\brel\s*=\s*(?:"[^"]*\bstylesheet\b[^"]*"|'[^']*\bstylesheet\b[^']*'|stylesheet)[^>]*>`)
	hrefAttrPattern      = regexp.MustCompile(`(?i)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	sha256HexPattern     = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Asset describes one embedded static file (entry HTML or bundled JS/CSS/media asset).
type Asset struct {
	Path        string
	FileID      string
	Ref         string
	SHA256      string
	ContentType string
	Bytes       []byte
}

// ManifestOptions controls display metadata emitted in channelmodel.UIManifest.
type ManifestOptions struct {
	BuiltinView string
	Title       string
	Icon        string
}

// Bundle holds an immutable, validated embedded multi-file custom Channel view bundle.
type Bundle struct {
	entry        Asset
	bundleSHA256 string
	assets       []Asset
	byPath       map[string]Asset
	byFileID     map[string]Asset
}

// Load reads and validates a multi-file view bundle from rootFS using entryFileID for index.html.
// All non-entry assets derive deterministic RFC 9562 UUIDv7 file_ IDs from (entryFileID, relPath).
func Load(rootFS fs.FS, entryFileID string) (*Bundle, error) {
	if rootFS == nil {
		return nil, fmt.Errorf("telegramui: nil fs")
	}
	if !id.ValidTypeID(entryFileID, "file") {
		return nil, fmt.Errorf("telegramui: invalid entry file ID %q", entryFileID)
	}

	rawFiles := make(map[string][]byte)
	var totalBytes int64
	err := fs.WalkDir(rootFS, ".", func(relPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if !validAssetPath(relPath) {
			return fmt.Errorf("telegramui: invalid asset path %q", relPath)
		}
		data, err := fs.ReadFile(rootFS, relPath)
		if err != nil {
			return fmt.Errorf("telegramui: read %q: %w", relPath, err)
		}
		totalBytes += int64(len(data))
		if totalBytes > MaxBundleBytes {
			return fmt.Errorf("telegramui: bundle exceeds %d bytes", MaxBundleBytes)
		}
		rawFiles[relPath] = data
		return nil
	})
	if err != nil {
		return nil, err
	}

	entryBytes, ok := rawFiles[EntryPath]
	if !ok {
		return nil, fmt.Errorf("telegramui: missing entry %q", EntryPath)
	}
	if len(entryBytes) == 0 {
		return nil, fmt.Errorf("telegramui: entry %q is empty", EntryPath)
	}
	if !utf8.Valid(entryBytes) {
		return nil, fmt.Errorf("telegramui: entry %q is not valid UTF-8", EntryPath)
	}
	if !headTagPattern.Match(entryBytes) {
		return nil, fmt.Errorf("telegramui: entry %q missing <head> tag", EntryPath)
	}

	nonEntryCount := len(rawFiles) - 1
	if nonEntryCount > MaxAssets {
		return nil, fmt.Errorf("telegramui: asset count %d exceeds limit %d", nonEntryCount, MaxAssets)
	}

	byPath := make(map[string]Asset, len(rawFiles))
	byFileID := make(map[string]Asset, len(rawFiles))

	entryAsset, err := buildAsset(EntryPath, entryFileID, entryBytes)
	if err != nil {
		return nil, err
	}
	byPath[EntryPath] = entryAsset
	byFileID[entryAsset.FileID] = entryAsset

	assets := make([]Asset, 0, nonEntryCount)
	for _, relPath := range slices.Sorted(maps.Keys(rawFiles)) {
		if relPath == EntryPath {
			continue
		}
		fileID := deriveAssetFileID(entryFileID, relPath)
		if _, exists := byFileID[fileID]; exists {
			return nil, fmt.Errorf("telegramui: derived file ID collision for %q", relPath)
		}
		asset, err := buildAsset(relPath, fileID, rawFiles[relPath])
		if err != nil {
			return nil, err
		}
		byPath[relPath] = asset
		byFileID[asset.FileID] = asset
		assets = append(assets, asset)
	}

	b := &Bundle{
		entry:        entryAsset,
		bundleSHA256: ComputeSnapshotDigest(EntryPath, rawFiles),
		assets:       assets,
		byPath:       byPath,
		byFileID:     byFileID,
	}
	if err := b.Validate(); err != nil {
		return nil, err
	}
	return b, nil
}

// MustLoad loads a bundle from a subdirectory of embedFS and panics on contract violations.
func MustLoad(embedFS fs.FS, subdir, entryFileID string) *Bundle {
	sub, err := fs.Sub(embedFS, subdir)
	if err != nil {
		panic(fmt.Errorf("telegramui: sub %q: %w", subdir, err))
	}
	b, err := Load(sub, entryFileID)
	if err != nil {
		panic(err)
	}
	return b
}

// ComputeSnapshotDigest computes the byte-for-byte identical digest of Morning's
// pluginview.Snapshot{Entry, Files}.Digest().
func ComputeSnapshotDigest(entry string, files map[string][]byte) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%d:%s", len(entry), entry)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(sum, "%d:%s:%d:", len(name), name, len(files[name]))
		sum.Write(files[name])
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// Entry returns the entry HTML asset.
func (b *Bundle) Entry() Asset {
	if b == nil {
		return Asset{}
	}
	return b.entry
}

// BundleSHA256 returns the 64-char lowercase hex snapshot digest across entry and all assets.
func (b *Bundle) BundleSHA256() string {
	if b == nil {
		return ""
	}
	return b.bundleSHA256
}

// Assets returns a copy of non-entry assets sorted by relative path.
func (b *Bundle) Assets() []Asset {
	if b == nil || len(b.assets) == 0 {
		return nil
	}
	out := make([]Asset, len(b.assets))
	copy(out, b.assets)
	return out
}

// AllAssets returns the entry HTML asset followed by all non-entry assets sorted by path.
func (b *Bundle) AllAssets() []Asset {
	if b == nil {
		return nil
	}
	out := make([]Asset, 0, 1+len(b.assets))
	out = append(out, b.entry)
	out = append(out, b.assets...)
	return out
}

// TotalBytes returns the combined byte size of the entry HTML and all bundled assets.
func (b *Bundle) TotalBytes() int64 {
	if b == nil {
		return 0
	}
	total := int64(len(b.entry.Bytes))
	for _, a := range b.assets {
		total += int64(len(a.Bytes))
	}
	return total
}

// AssetByFileID looks up any asset (entry or non-entry) by its file_ UUIDv7 ID.
func (b *Bundle) AssetByFileID(fileID string) (Asset, bool) {
	if b == nil || fileID == "" {
		return Asset{}, false
	}
	asset, ok := b.byFileID[fileID]
	return asset, ok
}

// AssetByPath looks up any asset by its relative path inside dist/.
func (b *Bundle) AssetByPath(relPath string) (Asset, bool) {
	if b == nil || relPath == "" {
		return Asset{}, false
	}
	asset, ok := b.byPath[relPath]
	return asset, ok
}

// ResolveFile implements Channel file.resolve short-circuiting for embedded UI assets.
// Returns ("", true) for known UI assets so Morning proxies GET /files/<fileID> directly
// without hitting account login/offline gates; returns ("", false) for non-UI file IDs.
func (b *Bundle) ResolveFile(fileID string) (string, bool) {
	if _, ok := b.AssetByFileID(fileID); !ok {
		return "", false
	}
	return "", true
}

// ServeFile serves an embedded UI asset over HTTP if fileID belongs to this bundle.
// Returns true if the request was handled (including 405 Method Not Allowed for non-GET/HEAD),
// or false when fileID is not a UI asset so callers can fall through to media storage.
func (b *Bundle) ServeFile(w http.ResponseWriter, r *http.Request, fileID string) bool {
	asset, ok := b.AssetByFileID(fileID)
	if !ok {
		return false
	}
	ServeAsset(w, r, asset)
	return true
}

// Manifest builds Morning's ui://manifest declaration with Bundle=true, Bridge=1,
// Header="view", and Capabilities=nil.
func (b *Bundle) Manifest(opts ManifestOptions) channelmodel.UIManifest {
	var assets map[string]channelmodel.UIAsset
	if len(b.assets) > 0 {
		assets = make(map[string]channelmodel.UIAsset, len(b.assets))
		for _, asset := range b.assets {
			assets[asset.Path] = channelmodel.UIAsset{
				Ref:    asset.Ref,
				SHA256: asset.SHA256,
			}
		}
	}
	return channelmodel.UIManifest{
		BuiltinView: opts.BuiltinView,
		UI: &channelmodel.CustomUI{
			Document:     b.entry.Ref,
			SHA256:       b.entry.SHA256,
			Bundle:       true,
			BundleSHA256: b.bundleSHA256,
			Bridge:       1,
			Title:        opts.Title,
			Icon:         opts.Icon,
			Header:       channelmodel.CustomUIHeaderView,
			Assets:       assets,
			Capabilities: nil,
		},
	}
}

// Validate verifies asset digests, media:// refs, path constraints, and HTML relative asset closure.
func (b *Bundle) Validate() error {
	if b == nil {
		return fmt.Errorf("telegramui: nil bundle")
	}
	if err := validateAsset(b.entry, true); err != nil {
		return err
	}
	if !headTagPattern.Match(b.entry.Bytes) {
		return fmt.Errorf("telegramui: entry missing <head> tag")
	}
	if len(b.assets) > MaxAssets {
		return fmt.Errorf("telegramui: asset count %d exceeds limit %d", len(b.assets), MaxAssets)
	}
	if b.TotalBytes() > MaxBundleBytes {
		return fmt.Errorf("telegramui: total size %d exceeds limit %d", b.TotalBytes(), MaxBundleBytes)
	}

	files := make(map[string][]byte, 1+len(b.assets))
	files[EntryPath] = b.entry.Bytes
	for _, asset := range b.assets {
		if asset.Path == EntryPath {
			return fmt.Errorf("telegramui: duplicate entry path in assets")
		}
		if err := validateAsset(asset, false); err != nil {
			return err
		}
		if got, ok := b.byFileID[asset.FileID]; !ok || got.Path != asset.Path {
			return fmt.Errorf("telegramui: missing file ID index for %q", asset.Path)
		}
		files[asset.Path] = asset.Bytes
	}
	if !sha256HexPattern.MatchString(b.bundleSHA256) {
		return fmt.Errorf("telegramui: invalid bundleSHA256 %q", b.bundleSHA256)
	}
	if want := ComputeSnapshotDigest(EntryPath, files); b.bundleSHA256 != want {
		return fmt.Errorf("telegramui: bundleSHA256 mismatch: got %s, want %s", b.bundleSHA256, want)
	}

	markup := string(b.entry.Bytes)
	for _, match := range scriptSrcTagPattern.FindAllStringSubmatch(markup, -1) {
		src := firstNonEmpty(match[1], match[2], match[3])
		if strings.HasPrefix(src, "data:") {
			continue
		}
		resolved, err := resolveHTMLAssetRef(EntryPath, src)
		if err != nil {
			return fmt.Errorf("telegramui: invalid script src %q: %w", src, err)
		}
		if _, ok := b.byPath[resolved]; !ok {
			return fmt.Errorf("telegramui: script src %q resolves to missing asset %q", src, resolved)
		}
	}
	for _, linkTag := range stylesheetTagPattern.FindAllString(markup, -1) {
		match := hrefAttrPattern.FindStringSubmatch(linkTag)
		if match == nil {
			continue
		}
		href := firstNonEmpty(match[1], match[2], match[3])
		if strings.HasPrefix(href, "data:") {
			continue
		}
		resolved, err := resolveHTMLAssetRef(EntryPath, href)
		if err != nil {
			return fmt.Errorf("telegramui: invalid stylesheet href %q: %w", href, err)
		}
		if _, ok := b.byPath[resolved]; !ok {
			return fmt.Errorf("telegramui: stylesheet href %q resolves to missing asset %q", href, resolved)
		}
	}
	return nil
}

// ServeAsset writes one embedded static UI asset for GET/HEAD requests, returning 405 otherwise.
func ServeAsset(w http.ResponseWriter, r *http.Request, asset Asset) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", asset.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(asset.Bytes)))
	w.Header().Set("Cache-Control", "private, no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(asset.Bytes)
	}
}

func buildAsset(relPath, fileID string, data []byte) (Asset, error) {
	if !validAssetPath(relPath) {
		return Asset{}, fmt.Errorf("telegramui: invalid asset path %q", relPath)
	}
	if !id.ValidTypeID(fileID, "file") {
		return Asset{}, fmt.Errorf("telegramui: invalid file ID %q for %q", fileID, relPath)
	}
	sum := sha256.Sum256(data)
	ref := formatAssetRef(fileID, relPath)
	parsed, err := mediaref.Parse(ref)
	if err != nil || parsed.FileID != fileID {
		return Asset{}, fmt.Errorf("telegramui: generated invalid ref %q for %q: %w", ref, relPath, err)
	}
	copied := make([]byte, len(data))
	copy(copied, data)
	return Asset{
		Path:        relPath,
		FileID:      fileID,
		Ref:         ref,
		SHA256:      hex.EncodeToString(sum[:]),
		ContentType: contentTypeForPath(relPath),
		Bytes:       copied,
	}, nil
}

func validateAsset(asset Asset, isEntry bool) error {
	if !validAssetPath(asset.Path) {
		return fmt.Errorf("telegramui: invalid asset path %q", asset.Path)
	}
	if isEntry && asset.Path != EntryPath {
		return fmt.Errorf("telegramui: entry path = %q, want %q", asset.Path, EntryPath)
	}
	if !id.ValidTypeID(asset.FileID, "file") {
		return fmt.Errorf("telegramui: invalid file ID %q for %q", asset.FileID, asset.Path)
	}
	parsed, err := mediaref.Parse(asset.Ref)
	if err != nil {
		return fmt.Errorf("telegramui: invalid media ref %q for %q: %w", asset.Ref, asset.Path, err)
	}
	if parsed.FileID != asset.FileID {
		return fmt.Errorf("telegramui: ref FileID %q != %q for %q", parsed.FileID, asset.FileID, asset.Path)
	}
	if isEntry && parsed.Ext != "html" {
		return fmt.Errorf("telegramui: entry ref ext = %q, want html", parsed.Ext)
	}
	if len(asset.Bytes) == 0 {
		return fmt.Errorf("telegramui: asset %q is empty", asset.Path)
	}
	if isEntry && !utf8.Valid(asset.Bytes) {
		return fmt.Errorf("telegramui: entry %q is not valid UTF-8", asset.Path)
	}
	if asset.ContentType == "" {
		return fmt.Errorf("telegramui: asset %q missing Content-Type", asset.Path)
	}
	if !sha256HexPattern.MatchString(asset.SHA256) {
		return fmt.Errorf("telegramui: asset %q sha256 %q is not 64 lowercase hex chars", asset.Path, asset.SHA256)
	}
	sum := sha256.Sum256(asset.Bytes)
	if actual := hex.EncodeToString(sum[:]); actual != asset.SHA256 {
		return fmt.Errorf("telegramui: asset %q sha256 mismatch: got %s, actual %s", asset.Path, asset.SHA256, actual)
	}
	return nil
}

func validAssetPath(name string) bool {
	return name != "" && len(name) <= MaxAssetNameLen && fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\%\x00\r\n")
}

func deriveAssetFileID(entryFileID, relPath string) string {
	sum := sha256.Sum256([]byte("telegram.uibundle.v1:" + entryFileID + "\x00" + relPath))
	var raw [16]byte
	copy(raw[:], sum[:16])
	// Set RFC 9562 UUIDv7 version=7 (0111) and variant=2 (10xx) so morning/pkg/id and pkg/mediaref validate strictly.
	raw[6] = (raw[6] & 0x0f) | 0x70
	raw[8] = (raw[8] & 0x3f) | 0x80
	return "file_" + id.Encode128(raw)
}

func formatAssetRef(fileID, relPath string) string {
	ext := strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	if ext != "" && len(ext) <= 255 && ext != "." && ext != ".." && !strings.ContainsFunc(ext, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("._-+", c))
	}) {
		return "media://" + fileID + "." + ext
	}
	return "media://" + fileID
}

func contentTypeForPath(relPath string) string {
	switch strings.ToLower(path.Ext(relPath)) {
	case ".html", ".htm":
		return "text/html; charset=utf-8"
	case ".js", ".mjs":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json; charset=utf-8"
	case ".svg":
		return "image/svg+xml"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".ico":
		return "image/x-icon"
	case ".woff":
		return "font/woff"
	case ".woff2":
		return "font/woff2"
	case ".wasm":
		return "application/wasm"
	}
	if guessed := mime.TypeByExtension(path.Ext(relPath)); guessed != "" {
		return guessed
	}
	return "application/octet-stream"
}

func resolveHTMLAssetRef(importer, ref string) (string, error) {
	u, err := url.Parse(ref)
	if err != nil || u.IsAbs() || u.Host != "" || strings.HasPrefix(ref, "/") || strings.ContainsAny(ref, "\\%\x00\r\n") {
		return "", fmt.Errorf("external or absolute asset reference is not supported")
	}
	resolved := path.Join(path.Dir(importer), u.Path)
	if !validAssetPath(resolved) {
		return "", fmt.Errorf("invalid relative path %q", resolved)
	}
	return resolved, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
