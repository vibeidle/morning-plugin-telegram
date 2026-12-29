package updater

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func buildTarGz(t *testing.T, name string, content []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name:     name,
		Mode:     0o755,
		Size:     int64(len(content)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func buildZip(t *testing.T, name string, content []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	fw, err := zw.Create(name)
	if err != nil {
		t.Fatalf("zip create: %v", err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

func TestCompareSemVer(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"0.0.1-dev", "0.0.1", -1},
		{"0.0.1", "0.0.1", 0},
		{"v0.0.1", "0.0.2", -1},
		{"0.0.2", "0.0.1", 1},
		{"0.1.0", "0.0.9", 1},
		{"0.0.2-beta.1", "0.0.2", -1},
	}
	for _, tc := range cases {
		if got := CompareSemVer(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareSemVer(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestCheckAndApplyTarGzAndChecksumMismatch(t *testing.T) {
	newBinBytes := []byte("#!/bin/sh\necho telegram-engine 0.0.2\n")
	archiveBytes, archiveSHA := buildTarGz(t, "telegram-engine", newBinBytes)

	var manifest EngineManifest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/engine/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(manifest)
		case "/releases/telegram-engine_0.0.2_darwin_arm64.tar.gz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(archiveBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	manifest = EngineManifest{
		SchemaVersion: 1,
		Channels:      map[string]string{"latest": "0.0.2"},
		Versions: map[string]ManifestEntry{
			"0.0.2": {
				PublishedAt: "2026-12-27T12:00:00Z",
				Changelog:   "Bug fixes",
				Assets: map[string]ManifestAsset{
					"darwin/arm64": {
						URL:    srv.URL + "/releases/telegram-engine_0.0.2_darwin_arm64.tar.gz",
						SHA256: archiveSHA,
						Size:   int64(len(archiveBytes)),
					},
				},
			},
		},
	}

	ctx := context.Background()
	chk, err := Check(ctx, CheckOptions{
		CurrentVersion: "0.0.1",
		Platform:       "darwin/arm64",
		ManifestURL:    srv.URL + "/engine/manifest.json",
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !chk.UpdateAvailable || chk.LatestVersion != "0.0.2" {
		t.Fatalf("unexpected CheckResult: %+v", chk)
	}

	target := filepath.Join(t.TempDir(), "telegram-engine")
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatalf("write old binary: %v", err)
	}

	res, err := Apply(ctx, ApplyOptions{
		CheckOptions: CheckOptions{
			CurrentVersion: "0.0.1",
			Platform:       "darwin/arm64",
			ManifestURL:    srv.URL + "/engine/manifest.json",
			HTTPClient:     srv.Client(),
		},
		TargetPath: target,
	})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if !res.Updated || !res.RestartRequired || res.Version != "0.0.2" {
		t.Fatalf("unexpected ApplyResult: %+v", res)
	}
	gotBytes, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read replaced binary: %v", err)
	}
	if !bytes.Equal(gotBytes, newBinBytes) {
		t.Fatalf("replaced binary content mismatch: got %q", gotBytes)
	}

	// Re-running Apply when already on 0.0.2 must be a no-op.
	noop, err := Apply(ctx, ApplyOptions{
		CheckOptions: CheckOptions{
			CurrentVersion: "0.0.2",
			Platform:       "darwin/arm64",
			ManifestURL:    srv.URL + "/engine/manifest.json",
			HTTPClient:     srv.Client(),
		},
		TargetPath: target,
	})
	if err != nil {
		t.Fatalf("noop Apply: %v", err)
	}
	if noop.Updated || noop.RestartRequired {
		t.Fatalf("expected noop when up-to-date, got %+v", noop)
	}

	// Tampered SHA-256 must fail BEFORE replacing existing binary.
	manifest.Versions["0.0.2"].Assets["darwin/arm64"] = ManifestAsset{
		URL:    srv.URL + "/releases/telegram-engine_0.0.2_darwin_arm64.tar.gz",
		SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
	}
	if _, err := Apply(ctx, ApplyOptions{
		CheckOptions: CheckOptions{
			CurrentVersion: "0.0.1",
			Platform:       "darwin/arm64",
			ManifestURL:    srv.URL + "/engine/manifest.json",
			HTTPClient:     srv.Client(),
		},
		TargetPath: target,
	}); err == nil {
		t.Fatal("expected checksum_mismatch error, got nil")
	}
}

func TestApplyZipWindows(t *testing.T) {
	exeBytes := []byte("MZ-fake-windows-telegram-engine-exe")
	zipBytes, zipSHA := buildZip(t, "telegram-engine.exe", exeBytes)

	var manifest EngineManifest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/engine/manifest.json":
			_ = json.NewEncoder(w).Encode(manifest)
		case "/releases/telegram-engine_0.0.2_windows_amd64.zip":
			_, _ = w.Write(zipBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	manifest = EngineManifest{
		SchemaVersion: 1,
		Channels:      map[string]string{"latest": "0.0.2"},
		Versions: map[string]ManifestEntry{
			"0.0.2": {
				Assets: map[string]ManifestAsset{
					"windows/amd64": {
						URL:    srv.URL + "/releases/telegram-engine_0.0.2_windows_amd64.zip",
						SHA256: zipSHA,
					},
				},
			},
		},
	}

	target := filepath.Join(t.TempDir(), "telegram-engine.exe")
	res, err := Apply(context.Background(), ApplyOptions{
		CheckOptions: CheckOptions{
			CurrentVersion: "0.0.1",
			Platform:       "windows/amd64",
			ManifestURL:    srv.URL + "/engine/manifest.json",
			HTTPClient:     srv.Client(),
		},
		TargetPath: target,
	})
	if err != nil {
		t.Fatalf("Apply zip: %v", err)
	}
	if !res.Updated {
		t.Fatalf("expected updated=true, got %+v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, exeBytes) {
		t.Fatalf("zip extracted bytes = (%q, %v), want %q", got, err, exeBytes)
	}
}

func TestFetchManifestRetriesOnceOn404(t *testing.T) {
	origDelay := manifest404RetryDelay
	manifest404RetryDelay = 10 * time.Millisecond
	t.Cleanup(func() { manifest404RetryDelay = origDelay })

	if DefaultManifestURL != "https://github.com/vibeidle/morning-plugin-telegram/releases/download/engine-latest/engine-manifest.json" {
		t.Fatalf("DefaultManifestURL = %q", DefaultManifestURL)
	}

	t.Run("RecoversOnSecondAttempt", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(EngineManifest{
				SchemaVersion: 1,
				Channels:      map[string]string{"latest": "0.1.0"},
				Versions: map[string]ManifestEntry{
					"0.1.0": {Assets: map[string]ManifestAsset{}},
				},
			})
		}))
		defer srv.Close()

		m, err := FetchManifest(context.Background(), srv.Client(), srv.URL+"/engine-manifest.json")
		if err != nil {
			t.Fatalf("FetchManifest after transient 404: %v", err)
		}
		if m.Channels["latest"] != "0.1.0" {
			t.Fatalf("unexpected manifest: %+v", m)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("FailsAfterOneRetryOnPersistent404", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.NotFound(w, r)
		}))
		defer srv.Close()

		if _, err := FetchManifest(context.Background(), srv.Client(), srv.URL+"/engine-manifest.json"); err == nil {
			t.Fatal("expected error on persistent 404")
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("attempts = %d, want 2", got)
		}
	})

	t.Run("DoesNotRetryOn500", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			http.Error(w, "boom", http.StatusInternalServerError)
		}))
		defer srv.Close()

		if _, err := FetchManifest(context.Background(), srv.Client(), srv.URL+"/engine-manifest.json"); err == nil {
			t.Fatal("expected error on HTTP 500")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("attempts = %d, want 1", got)
		}
	})
}
