package telegramui

import (
	"embed"
	"net/http"

	channelmodel "github.com/vibeidle/morning/pkg/channel/model"
)

// FileID is the fixed RFC 9562 UUIDv7 file_ identifier for the embedded Telegram view entry index.html.
// Morning caches and verifies bundles by SHA-256 / bundleSHA256, so the entry FileID remains stable across rebuilds.
const FileID = "file_01mav4s3c0ewpva0zfsjde2heb"

//go:embed all:dist
var distFS embed.FS

var (
	embeddedBundle   = MustLoad(distFS, "dist", FileID)
	manifestDefaults = ManifestOptions{
		BuiltinView: "conversation",
		Title:       "Telegram",
		Icon:        "message",
	}
)

// Default returns the validated embedded multi-file Telegram custom Channel view bundle.
func Default() *Bundle {
	return embeddedBundle
}

// Manifest returns the ui://manifest declaration for the embedded Telegram custom Channel view.
func Manifest() channelmodel.UIManifest {
	return embeddedBundle.Manifest(manifestDefaults)
}

// AssetByFileID looks up any embedded UI asset (entry HTML or bundled JS/CSS) by its file_ ID.
func AssetByFileID(id string) (Asset, bool) {
	return embeddedBundle.AssetByFileID(id)
}

// ServeFile serves an embedded UI asset over HTTP for GET/HEAD requests (returning 405 for other methods).
// Returns false when fileID does not belong to the embedded UI bundle.
func ServeFile(w http.ResponseWriter, r *http.Request, fileID string) bool {
	return embeddedBundle.ServeFile(w, r, fileID)
}

// ResolveFile resolves an embedded UI asset for Channel file.resolve requests.
// Returns ("", true) for known UI assets so Morning proxies GET /files/<fileID> directly.
func ResolveFile(fileID string) (string, bool) {
	return embeddedBundle.ResolveFile(fileID)
}

// Provider exposes the embedded Telegram UI bundle as a value implementing UIProvider-style interfaces.
type Provider struct {
	bundle *Bundle
	opts   ManifestOptions
}

// NewProvider returns a Provider backed by the embedded Telegram UI bundle.
func NewProvider() *Provider {
	return &Provider{
		bundle: embeddedBundle,
		opts:   manifestDefaults,
	}
}

// Manifest returns the ui://manifest declaration for this provider.
func (p *Provider) Manifest() channelmodel.UIManifest {
	return p.bundle.Manifest(p.opts)
}

// AssetByFileID looks up an embedded UI asset by its file_ ID.
func (p *Provider) AssetByFileID(id string) (Asset, bool) {
	return p.bundle.AssetByFileID(id)
}

// ServeFile serves an embedded UI asset for GET/HEAD requests and returns false on miss.
func (p *Provider) ServeFile(w http.ResponseWriter, r *http.Request, fileID string) bool {
	return p.bundle.ServeFile(w, r, fileID)
}

// ResolveFile resolves an embedded UI asset for file.resolve and returns false on miss.
func (p *Provider) ResolveFile(fileID string) (string, bool) {
	return p.bundle.ResolveFile(fileID)
}
