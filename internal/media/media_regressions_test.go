package media

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"
	"github.com/vibeidle/morning/pkg/id"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestM3OpenLocalReturnsMorningErrNotFound(t *testing.T) {
	t.Parallel()
	mgr, _, _ := openTestMediaManager(t, 1<<20, CacheThresholdBytes, &stubFetcher{}, nil)

	missingID := id.NewTypeID("file")
	_, _, err := mgr.OpenLocal(context.Background(), missingID+".jpg")
	if !errors.Is(err, errors.ErrNotFound) {
		t.Fatalf("OpenLocal missing file err = %v, want errors.ErrNotFound", err)
	}
}

func TestM10UpstreamGateBlocksUncachedGetAllowsHeadAndCached(t *testing.T) {
	t.Parallel()
	fetcher := &stubFetcher{
		payloads: map[string][]byte{
			"bf_cached":   []byte("cached-bytes"),
			"bf_uncached": []byte("uncached-bytes"),
		},
	}
	mgr, _, _ := openTestMediaManager(t, 1<<20, CacheThresholdBytes, fetcher, nil)

	_, cachedAsset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "bot:m10_cached",
		Kind:      model.MediaTypeImage,
		BotFileID: "bf_cached",
		MIMEType:  "image/jpeg",
		Ext:       "jpg",
		SizeBytes: 12,
	})
	if err != nil {
		t.Fatalf("Register cached: %v", err)
	}
	// Populate cache while healthy.
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+cachedAsset.FileID+".jpg", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("initial cached GET = %d", rec.Code)
	}

	_, uncachedAsset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "bot:m10_uncached",
		Kind:      model.MediaTypeImage,
		BotFileID: "bf_uncached",
		MIMEType:  "image/jpeg",
		Ext:       "jpg",
		SizeBytes: 14,
	})
	if err != nil {
		t.Fatalf("Register uncached: %v", err)
	}

	// Simulate auth_expired upstream gate.
	mgr.SetUpstreamGate(func() error {
		return errors.ErrUnavailable.New("auth_expired")
	})
	callsBefore := fetcher.calls.Load()

	// 1. Uncached GET -> 503 with 0 upstream calls.
	recUncached := httptest.NewRecorder()
	mgr.ServeHTTP(recUncached, httptest.NewRequest(http.MethodGet, "/files/"+uncachedAsset.FileID+".jpg", nil))
	if recUncached.Code != http.StatusServiceUnavailable {
		t.Fatalf("uncached GET while gated = %d, want 503", recUncached.Code)
	}
	if fetcher.calls.Load() != callsBefore {
		t.Fatalf("uncached GET called upstream (%d -> %d)", callsBefore, fetcher.calls.Load())
	}

	// 2. HEAD on uncached -> 200 with 0 upstream calls.
	recHead := httptest.NewRecorder()
	mgr.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, "/files/"+uncachedAsset.FileID+".jpg", nil))
	if recHead.Code != http.StatusOK || fetcher.calls.Load() != callsBefore {
		t.Fatalf("HEAD while gated = (%d, calls=%d)", recHead.Code, fetcher.calls.Load())
	}

	// 3. Cached GET -> 200 from local disk with 0 upstream calls.
	recCached := httptest.NewRecorder()
	mgr.ServeHTTP(recCached, httptest.NewRequest(http.MethodGet, "/files/"+cachedAsset.FileID+".jpg", nil))
	if recCached.Code != http.StatusOK || recCached.Body.String() != "cached-bytes" || fetcher.calls.Load() != callsBefore {
		t.Fatalf("cached GET while gated = (%d, %q, calls=%d)", recCached.Code, recCached.Body.String(), fetcher.calls.Load())
	}
}

type pipeFetcher struct {
	reader io.ReadCloser
	size   int64
}

func (p *pipeFetcher) Fetch(_ context.Context, asset store.MediaAssetRecord) (FetchResult, error) {
	return FetchResult{
		Body:        p.reader,
		SizeBytes:   p.size,
		ContentType: asset.MIMEType,
	}, nil
}

func TestM13CleanTempFilesSkipsInFlightDownload(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	pf := &pipeFetcher{reader: pr, size: 10}
	mgr, _, _ := openTestMediaManager(t, 1<<20, CacheThresholdBytes, pf, nil)

	// Create a genuine orphan temp file that SHOULD be removed.
	orphanPath := filepath.Join(mgr.MediaDir(), ".file_orphan.tmp-12345")
	if err := os.WriteFile(orphanPath, []byte("orphan"), 0o600); err != nil {
		t.Fatalf("write orphan: %v", err)
	}

	_, asset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "bot:m13_inflight",
		Kind:      model.MediaTypeFile,
		BotFileID: "bf_m13",
		MIMEType:  "application/octet-stream",
		Ext:       "bin",
		SizeBytes: 10,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	getDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".bin", nil))
		getDone <- rec
	}()

	// Write first 5 bytes so temp file is created and actively written.
	if _, err := pw.Write([]byte("12345")); err != nil {
		t.Fatalf("pipe write 1: %v", err)
	}
	// Wait until the active temp file appears in mediaDir.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mgr.inFlightMu.Lock()
		n := len(mgr.inFlightTemps)
		mgr.inFlightMu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Clean temp_files with olderThanDays=0 MUST remove only the orphan, NOT the in-flight temp file!
	stats, err := mgr.Clean(context.Background(), "temp_files", 0)
	if err != nil {
		t.Fatalf("Clean temp_files: %v", err)
	}
	if stats.RemovedFiles != 1 {
		t.Fatalf("RemovedFiles = %d, want 1 (orphan only)", stats.RemovedFiles)
	}
	if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
		t.Fatalf("orphan temp file was not removed")
	}

	// Finish writing remaining 5 bytes -> GET must succeed with 200 and full 10 bytes!
	if _, err := pw.Write([]byte("67890")); err != nil {
		t.Fatalf("pipe write 2: %v", err)
	}
	_ = pw.Close()

	rec := <-getDone
	if rec.Code != http.StatusOK || rec.Body.String() != "1234567890" {
		t.Fatalf("in-flight GET after clean = (%d, %q), want (200, 1234567890)", rec.Code, rec.Body.String())
	}

	// Subsequent Range request must reuse the cached file.
	rangeReq := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".bin", nil)
	rangeReq.Header.Set("Range", "bytes=5-9")
	rangeRec := httptest.NewRecorder()
	mgr.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || rangeRec.Body.String() != "67890" {
		t.Fatalf("subsequent Range = (%d, %q), want (206, 67890)", rangeRec.Code, rangeRec.Body.String())
	}
}
