package telegramui

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	channelmodel "github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"
	"github.com/vibeidle/morning/pkg/mediaref"
)

var dynamicImportPattern = regexp.MustCompile(`\bimport\s*\(`)

// validateManifestLikeMorning mirrors morning/internal/morning/model.ParseChannelUIManifest
// wire-format round-trip and validation rules identically.
func validateManifestLikeMorning(t *testing.T, manifest channelmodel.UIManifest) {
	t.Helper()

	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal UIManifest: %v", err)
	}
	var decoded channelmodel.UIManifest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal UIManifest: %v", err)
	}
	switch decoded.BuiltinView {
	case "", "conversation", "agent-turn":
	default:
		t.Fatalf("invalid builtinView %q", decoded.BuiltinView)
	}
	if decoded.UI == nil {
		t.Fatalf("expected non-nil UI in manifest")
	}
	ui := decoded.UI
	if ui.Bridge != 1 {
		t.Fatalf("ui.bridge = %d, want 1", ui.Bridge)
	}
	if _, err := mediaref.Parse(ui.Document); err != nil {
		t.Fatalf("invalid ui.document %q: %v", ui.Document, err)
	}
	if !sha256HexPattern.MatchString(ui.SHA256) {
		t.Fatalf("invalid ui.sha256 %q", ui.SHA256)
	}
	if !ui.Bundle {
		t.Fatalf("ui.bundle = false, want true")
	}
	if !sha256HexPattern.MatchString(ui.BundleSHA256) {
		t.Fatalf("invalid ui.bundleSHA256 %q", ui.BundleSHA256)
	}
	if len(ui.Title) > 256 || len(ui.Icon) > 256 {
		t.Fatalf("ui title/icon exceeds 256 bytes")
	}
	if ui.Header != channelmodel.CustomUIHeaderView {
		t.Fatalf("ui.header = %q, want %q", ui.Header, channelmodel.CustomUIHeaderView)
	}
	if ui.Capabilities != nil {
		t.Fatalf("ui.capabilities = %+v, want nil", ui.Capabilities)
	}
	if len(ui.Assets) > MaxAssets {
		t.Fatalf("ui.assets len = %d, exceeds %d", len(ui.Assets), MaxAssets)
	}
	for name, asset := range ui.Assets {
		if name == "" || len(name) > MaxAssetNameLen {
			t.Fatalf("invalid asset name %q", name)
		}
		if !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\%\x00\r\n") {
			t.Fatalf("invalid bundle asset path %q", name)
		}
		if name == EntryPath && (asset.Ref != ui.Document || asset.SHA256 != ui.SHA256) {
			t.Fatalf("entry asset mismatch for %q", name)
		}
		if _, err := mediaref.Parse(asset.Ref); err != nil {
			t.Fatalf("invalid asset ref %q for %q: %v", asset.Ref, name, err)
		}
		if !sha256HexPattern.MatchString(asset.SHA256) {
			t.Fatalf("invalid asset sha256 %q for %q", asset.SHA256, name)
		}
	}
}

// pluginviewReferenceDigest reproduces morning/internal/base/pluginview.Snapshot.Digest() verbatim.
func pluginviewReferenceDigest(entry string, files map[string][]byte) string {
	sum := sha256.New()
	fmt.Fprintf(sum, "%d:%s", len(entry), entry)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(sum, "%d:%s:%d:", len(name), name, len(files[name]))
		sum.Write(files[name])
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func TestEmbeddedBundleContract(t *testing.T) {
	b := Default()
	if err := b.Validate(); err != nil {
		t.Fatalf("embedded bundle failed validation: %v", err)
	}

	entry := b.Entry()
	if entry.FileID != FileID {
		t.Fatalf("entry.FileID = %q, want %q", entry.FileID, FileID)
	}
	if !id.ValidTypeID(entry.FileID, "file") {
		t.Fatalf("entry.FileID %q is not a valid file_ UUIDv7 TypeID", entry.FileID)
	}

	assets := b.Assets()
	if len(assets) < 2 {
		t.Fatalf("expected multi-file bundle with JS + CSS assets, got %d assets", len(assets))
	}
	if len(assets) > MaxAssets {
		t.Fatalf("asset count %d exceeds MaxAssets %d", len(assets), MaxAssets)
	}
	if b.TotalBytes() > MaxBundleBytes {
		t.Fatalf("total bundle size %d exceeds MaxBundleBytes %d", b.TotalBytes(), MaxBundleBytes)
	}

	var hasJS, hasCSS bool
	for _, asset := range assets {
		if !id.ValidTypeID(asset.FileID, "file") {
			t.Fatalf("derived asset %q FileID %q is not valid RFC 9562 UUIDv7", asset.Path, asset.FileID)
		}
		switch {
		case strings.HasSuffix(asset.Path, ".js"):
			hasJS = true
			if dynamicImportPattern.Match(asset.Bytes) {
				t.Fatalf("JS asset %q contains dynamic import() forbidden by Morning pluginview.BundleWeb", asset.Path)
			}
		case strings.HasSuffix(asset.Path, ".css"):
			hasCSS = true
		}
		got, ok := AssetByFileID(asset.FileID)
		if !ok || got.Path != asset.Path {
			t.Fatalf("AssetByFileID(%q) = (%+v, %v), want path %q", asset.FileID, got, ok, asset.Path)
		}
	}
	if !hasJS || !hasCSS {
		t.Fatalf("expected both JS and CSS assets in dist bundle (hasJS=%v hasCSS=%v)", hasJS, hasCSS)
	}

	manifest := Manifest()
	validateManifestLikeMorning(t, manifest)

	if manifest.BuiltinView != "conversation" || manifest.UI == nil {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	if manifest.UI.Title != "Telegram" || manifest.UI.Icon != "message" {
		t.Fatalf("unexpected manifest title/icon: %+v", manifest.UI)
	}

	// Verify bundleSHA256 matches Morning pluginview.Snapshot.Digest() byte-for-byte
	files := map[string][]byte{EntryPath: entry.Bytes}
	for name, decl := range manifest.UI.Assets {
		parsed, err := mediaref.Parse(decl.Ref)
		if err != nil {
			t.Fatalf("invalid asset ref %q for %q: %v", decl.Ref, name, err)
		}
		asset, ok := AssetByFileID(parsed.FileID)
		if !ok || asset.Path != name || asset.SHA256 != decl.SHA256 {
			t.Fatalf("asset %q mismatch: ok=%v asset=%+v decl=%+v", name, ok, asset, decl)
		}
		files[name] = asset.Bytes
	}
	wantDigest := pluginviewReferenceDigest(EntryPath, files)
	if manifest.UI.BundleSHA256 != wantDigest || b.BundleSHA256() != wantDigest {
		t.Fatalf("BundleSHA256 mismatch: manifest=%s bundle=%s want=%s", manifest.UI.BundleSHA256, b.BundleSHA256(), wantDigest)
	}

	// Verify Provider wrapper returns identical values
	p := NewProvider()
	if p.Manifest().UI.BundleSHA256 != wantDigest {
		t.Fatalf("Provider.Manifest() digest mismatch")
	}
}

func TestDeterministicDerivation(t *testing.T) {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		t.Fatalf("fs.Sub: %v", err)
	}
	b1, err := Load(sub, FileID)
	if err != nil {
		t.Fatalf("Load #1: %v", err)
	}
	b2, err := Load(sub, FileID)
	if err != nil {
		t.Fatalf("Load #2: %v", err)
	}
	if b1.BundleSHA256() != b2.BundleSHA256() {
		t.Fatalf("non-deterministic BundleSHA256: %s vs %s", b1.BundleSHA256(), b2.BundleSHA256())
	}
	a1, a2 := b1.Assets(), b2.Assets()
	if len(a1) != len(a2) {
		t.Fatalf("asset count mismatch: %d vs %d", len(a1), len(a2))
	}
	for i := range a1 {
		if a1[i].FileID != a2[i].FileID || a1[i].Ref != a2[i].Ref || a1[i].SHA256 != a2[i].SHA256 {
			t.Fatalf("non-deterministic asset[%d]: %+v vs %+v", i, a1[i], a2[i])
		}
	}
}

func TestServeFileAndResolveFile(t *testing.T) {
	entry := Default().Entry()
	jsAsset := Default().Assets()[0]

	// ResolveFile hits embedded entry and assets with empty URL (Morning proxy mode)
	if urlStr, ok := ResolveFile(entry.FileID); !ok || urlStr != "" {
		t.Fatalf("ResolveFile(entry) = (%q, %v), want (\"\", true)", urlStr, ok)
	}
	if urlStr, ok := ResolveFile(jsAsset.FileID); !ok || urlStr != "" {
		t.Fatalf("ResolveFile(asset) = (%q, %v), want (\"\", true)", urlStr, ok)
	}
	if urlStr, ok := ResolveFile("file_01mat7ydh5exr98xxzp33e38ph"); ok || urlStr != "" {
		t.Fatalf("ResolveFile(unknown) = (%q, %v), want (\"\", false)", urlStr, ok)
	}

	// GET hit
	getRec := httptest.NewRecorder()
	handled := ServeFile(getRec, httptest.NewRequest(http.MethodGet, "/files/"+entry.FileID+".html", nil), entry.FileID)
	if !handled {
		t.Fatalf("ServeFile GET returned false for entry asset")
	}
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", getRec.Code)
	}
	if ct := getRec.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("GET Content-Type = %q, want text/html; charset=utf-8", ct)
	}
	if !bytes.Equal(getRec.Body.Bytes(), entry.Bytes) {
		t.Fatalf("GET body bytes mismatch")
	}

	// HEAD hit: headers present, body empty
	headRec := httptest.NewRecorder()
	handled = ServeFile(headRec, httptest.NewRequest(http.MethodHead, "/files/"+jsAsset.FileID, nil), jsAsset.FileID)
	if !handled || headRec.Code != http.StatusOK {
		t.Fatalf("HEAD handled=%v status=%d, want (true, 200)", handled, headRec.Code)
	}
	if headRec.Body.Len() != 0 {
		t.Fatalf("HEAD body len = %d, want 0", headRec.Body.Len())
	}
	if headRec.Header().Get("Content-Length") == "" {
		t.Fatalf("HEAD missing Content-Length")
	}

	// POST hit -> 405 Method Not Allowed with Allow: GET, HEAD
	postRec := httptest.NewRecorder()
	handled = ServeFile(postRec, httptest.NewRequest(http.MethodPost, "/files/"+entry.FileID+".html", nil), entry.FileID)
	if !handled {
		t.Fatalf("ServeFile POST returned false for known asset")
	}
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", postRec.Code)
	}
	if allow := postRec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Fatalf("POST Allow header = %q, want %q", allow, "GET, HEAD")
	}

	// Miss -> returns false without writing response
	missRec := httptest.NewRecorder()
	handled = ServeFile(missRec, httptest.NewRequest(http.MethodGet, "/files/unknown", nil), "file_01mat7ydh5exr98xxzp33e38ph")
	if handled {
		t.Fatalf("ServeFile returned true for unknown fileID")
	}
	if missRec.Body.Len() != 0 {
		t.Fatalf("ServeFile wrote body on miss")
	}

	// Provider methods mirror package functions
	p := NewProvider()
	if _, ok := p.ResolveFile(entry.FileID); !ok {
		t.Fatalf("Provider.ResolveFile missed entry")
	}
	pRec := httptest.NewRecorder()
	if !p.ServeFile(pRec, httptest.NewRequest(http.MethodGet, "/files/"+entry.FileID+".html", nil), entry.FileID) || pRec.Code != http.StatusOK {
		t.Fatalf("Provider.ServeFile GET failed: code=%d", pRec.Code)
	}
}

func TestLoadValidationErrors(t *testing.T) {
	cases := []struct {
		name  string
		files fstest.MapFS
	}{
		{
			name:  "missing index.html",
			files: fstest.MapFS{"assets/app.js": {Data: []byte("console.log(1)")}},
		},
		{
			name:  "missing head tag",
			files: fstest.MapFS{"index.html": {Data: []byte("<html><body>hi</body></html>")}},
		},
		{
			name: "broken relative script src",
			files: fstest.MapFS{
				"index.html": {Data: []byte(`<!doctype html><html><head><script type="module" src="./assets/missing.js"></script></head><body></body></html>`)},
			},
		},
		{
			name: "broken relative stylesheet href",
			files: fstest.MapFS{
				"index.html": {Data: []byte(`<!doctype html><html><head><link rel="stylesheet" href="./assets/missing.css"></head><body></body></html>`)},
			},
		},
		{
			name: "external script src rejected",
			files: fstest.MapFS{
				"index.html": {Data: []byte(`<!doctype html><html><head><script src="https://cdn.example.com/app.js"></script></head><body></body></html>`)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Load(tc.files, FileID); err == nil {
				t.Fatalf("expected Load error for %s, got nil", tc.name)
			}
		})
	}

	t.Run("asset count exceeds MaxAssets", func(t *testing.T) {
		over := fstest.MapFS{
			"index.html": {Data: []byte(`<!doctype html><html><head></head><body></body></html>`)},
		}
		for i := range MaxAssets + 1 {
			over[fmt.Sprintf("assets/f_%03d.js", i)] = &fstest.MapFile{Data: []byte("1")}
		}
		if _, err := Load(over, FileID); err == nil {
			t.Fatalf("expected Load error when asset count exceeds %d", MaxAssets)
		}
	})
}
