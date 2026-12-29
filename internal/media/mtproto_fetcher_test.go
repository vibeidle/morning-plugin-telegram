package media_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

type fakeMTProtoDownloader struct {
	data          []byte
	partSize      int64
	lastAligned   atomic.Int64
	downloadCalls atomic.Int32
}

func (f *fakeMTProtoDownloader) DownloadChunk(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
	f.downloadCalls.Add(1)
	f.lastAligned.Store(offset)
	if offset < 0 || offset >= int64(len(f.data)) {
		return nil, io.EOF
	}
	end := int64(len(f.data))
	if expectedLen > 0 && offset+expectedLen < end {
		end = offset + expectedLen
	}
	out := make([]byte, end-offset)
	copy(out, f.data[offset:end])
	return out, nil
}

func (f *fakeMTProtoDownloader) DownloadToWriterAt(_ context.Context, _ store.MediaAssetRecord, w io.WriterAt) (int64, error) {
	f.downloadCalls.Add(1)
	f.lastAligned.Store(0)
	n, err := w.WriteAt(f.data, 0)
	return int64(n), err
}

func TestMTProtoFetcherCacheAndLargeStreamPassthroughAndUpstreamGate(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Use small cacheThreshold (4096 B) and partSize (1024 B) so test stays fast & deterministic.
	payload := bytes.Repeat([]byte("0123456789abcdef"), 640) // 10240 bytes (> 4096 threshold)
	dl := &fakeMTProtoDownloader{data: payload, partSize: 1024}
	fetcher := &media.MTProtoFetcher{Downloader: dl, PartSize: 1024}

	var gateErr atomic.Pointer[error]
	mgr, err := media.NewManager(media.Options{
		ServiceCtx:     ctx,
		Store:          st,
		MediaDir:       filepath.Join(t.TempDir(), "media"),
		CacheThreshold: 4096,
		QuotaBytes:     1 << 20,
		Fetcher:        fetcher,
		StreamFetcher:  fetcher,
		UpstreamGate: func() error {
			if p := gateErr.Load(); p != nil {
				return *p
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// Register small file (<= threshold) and large file (> threshold).
	smallData := []byte("small-mtproto-image-bytes")
	smallDL := &fakeMTProtoDownloader{data: smallData, partSize: 1024}
	smallFetcher := &media.MTProtoFetcher{Downloader: smallDL, PartSize: 1024}
	mgr.SetFetcher(smallFetcher)

	smallRef, smallAsset, err := mgr.Register(ctx, media.RegisterInput{
		SourceKey:     "tg:photo:101",
		SessionID:     "10001",
		MsgID:         1,
		Kind:          "image",
		DCID:          5,
		TGFileID:      101,
		TGAccessHash:  999,
		FileReference: []byte{1, 2},
		ThumbSize:     "x",
		MIMEType:      "image/jpeg",
		SizeBytes:     int64(len(smallData)),
	})
	if err != nil {
		t.Fatalf("Register small: %v", err)
	}

	largeRef, _, err := mgr.Register(ctx, media.RegisterInput{
		SourceKey:    "tg:doc:202",
		SessionID:    "10001",
		MsgID:        2,
		Kind:         "video",
		DCID:         5,
		TGFileID:     202,
		TGAccessHash: 888,
		MIMEType:     "video/mp4",
		SizeBytes:    int64(len(payload)),
	})
	if err != nil {
		t.Fatalf("Register large: %v", err)
	}

	// 1. Fetch small file -> cached on disk.
	pathSmall := "/files/" + strings.TrimPrefix(smallRef, "media://")
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pathSmall, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallData) {
		t.Fatalf("small GET = (%d, %q), want (200, %q)", rec.Code, rec.Body.String(), smallData)
	}
	cachedBefore, _ := st.TotalCachedMediaBytes(ctx)
	if cachedBefore != int64(len(smallData)) {
		t.Fatalf("cached bytes = %d, want %d", cachedBefore, len(smallData))
	}

	// 2. R7: Large file non-Range GET -> 200 full stream, zero disk cache usage!
	pathLarge := "/files/" + strings.TrimPrefix(largeRef, "media://")
	rec = httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pathLarge, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("large non-Range GET = (%d, len=%d), want (200, len=%d)", rec.Code, rec.Body.Len(), len(payload))
	}

	// 3. R7: Large file Range GET across unaligned offset (bytes=2500-4999 -> chunks 2..4 starting at offset 2048).
	reqRange := httptest.NewRequest(http.MethodGet, pathLarge, nil)
	reqRange.Header.Set("Range", "bytes=2500-4999")
	rec = httptest.NewRecorder()
	mgr.ServeHTTP(rec, reqRange)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("large Range GET status = %d, want 206", rec.Code)
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 2500-4999/10240" {
		t.Fatalf("Content-Range = %q, want bytes 2500-4999/10240", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), payload[2500:5000]) {
		t.Fatalf("large Range body mismatch (got len %d)", rec.Body.Len())
	}
	if dl.lastAligned.Load()%1024 != 0 {
		t.Fatalf("Range alignedOffset = %d, want multiple of 1024", dl.lastAligned.Load())
	}
	// Verify large stream NEVER wrote to disk cache quota.
	cachedAfter, _ := st.TotalCachedMediaBytes(ctx)
	if cachedAfter != cachedBefore {
		t.Fatalf("large stream consumed disk cache quota: before=%d after=%d", cachedBefore, cachedAfter)
	}

	// 4. UpstreamGate active (auth_expired / frozen): uncached large file returns 503, already-cached small file still returns 200!
	authErr := errors.New("auth_expired")
	gateErr.Store(&authErr)

	rec = httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pathLarge, nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("uncached GET under UpstreamGate = %d, want 503", rec.Code)
	}

	rec = httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, pathSmall, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallData) {
		t.Fatalf("cached GET under UpstreamGate = (%d, %q), want (200, cached bytes)", rec.Code, rec.Body.String())
	}

	// Verify MTProto fields persisted on smallAsset.
	reloaded, ok, err := st.GetMediaAssetByFileID(ctx, smallAsset.FileID)
	if err != nil || !ok || reloaded.DCID != 5 || reloaded.TGFileID != 101 || reloaded.TGAccessHash != 999 {
		t.Fatalf("reloaded smallAsset = (%+v, %v, %v)", reloaded, ok, err)
	}
}
