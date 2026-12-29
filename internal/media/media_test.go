package media

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/mediaref"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

type stubFetcher struct {
	calls     atomic.Int64
	blockCh   chan struct{}
	startedCh chan struct{}
	once      sync.Once
	payloads  map[string][]byte
	errByID   map[string]error
}

func (f *stubFetcher) Fetch(ctx context.Context, asset store.MediaAssetRecord) (FetchResult, error) {
	f.calls.Add(1)
	if f.startedCh != nil {
		f.once.Do(func() { close(f.startedCh) })
	}
	if f.blockCh != nil {
		select {
		case <-f.blockCh:
		case <-ctx.Done():
			return FetchResult{}, ctx.Err()
		}
	}
	if err, ok := f.errByID[asset.BotFileID]; ok {
		return FetchResult{}, err
	}
	data := f.payloads[asset.BotFileID]
	return FetchResult{
		Body:        io.NopCloser(bytes.NewReader(data)),
		SizeBytes:   int64(len(data)),
		ContentType: asset.MIMEType,
	}, nil
}

type stubStreamFetcher struct {
	calls   atomic.Int64
	payload []byte
}

func (s *stubStreamFetcher) OpenStream(_ context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
	s.calls.Add(1)
	if offset < 0 || offset > int64(len(s.payload)) {
		return nil, 0, "", io.EOF
	}
	end := int64(len(s.payload))
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(s.payload[offset:end])), int64(len(s.payload)), "application/octet-stream", nil
}

func openTestMediaManager(t *testing.T, quota int64, threshold int64, fetcher SourceFetcher, streamer StreamFetcher) (*Manager, *store.Store, *time.Time) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	svcCtx, cancel := context.WithCancel(context.Background())
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	mgr, err := NewManager(Options{
		ServiceCtx:     svcCtx,
		Store:          st,
		MediaDir:       filepath.Join(dir, "media"),
		QuotaBytes:     quota,
		CacheThreshold: threshold,
		Fetcher:        fetcher,
		StreamFetcher:  streamer,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		cancel()
		_ = st.Close()
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		mgr.Close()
		_ = st.Close()
	})
	return mgr, st, &now
}

func TestHeadNeverDownloadsAndFileResolve(t *testing.T) {
	t.Parallel()
	fetcher := &stubFetcher{payloads: map[string][]byte{"bf1": []byte("hello world")}}
	mgr, _, _ := openTestMediaManager(t, 1<<20, CacheThresholdBytes, fetcher, nil)

	ref, asset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "bot:uniq1",
		Kind:      model.MediaTypeImage,
		BotFileID: "bf1",
		MIMEType:  "image/jpeg",
		Ext:       "jpg",
		SizeBytes: 11,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := mediaref.Parse(ref); err != nil {
		t.Fatalf("generated invalid mediaref %q: %v", ref, err)
	}

	// file.resolve: known -> empty URL; unknown -> not_found; invalid -> invalid.
	res := mgr.Resolve(context.Background(), []string{ref, "media://file_01mat7ydh5exr98xxzp33e38ph.jpg", "not-a-ref"})
	if len(res.Items) != 3 {
		t.Fatalf("Resolve items = %d, want 3", len(res.Items))
	}
	if res.Items[0].URL != "" || res.Items[0].Error != "" {
		t.Fatalf("known file resolve = %+v, want empty url & error", res.Items[0])
	}
	if res.Items[1].Error != model.FileErrorNotFound {
		t.Fatalf("unknown file resolve = %+v, want not_found", res.Items[1])
	}
	if res.Items[2].Error != model.FileErrorInvalid {
		t.Fatalf("invalid file resolve = %+v, want invalid", res.Items[2])
	}

	// HEAD /files/<id>.jpg MUST NOT trigger Fetch.
	req := httptest.NewRequest(http.MethodHead, "/files/"+asset.FileID+".jpg", nil)
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "image/jpeg" || rec.Header().Get("Content-Length") != "11" {
		t.Fatalf("HEAD headers = %+v", rec.Header())
	}
	if fetcher.calls.Load() != 0 {
		t.Fatalf("HEAD triggered upstream download (%d calls)", fetcher.calls.Load())
	}
}

func TestSingleflightFiveConcurrentAndFirstCancelDoesNotAbort(t *testing.T) {
	t.Parallel()
	fetcher := &stubFetcher{
		blockCh:   make(chan struct{}),
		startedCh: make(chan struct{}),
		payloads:  map[string][]byte{"bf_sf": []byte("0123456789abcdef")},
	}
	mgr, _, _ := openTestMediaManager(t, 1<<20, CacheThresholdBytes, fetcher, nil)

	_, asset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "bot:sf1",
		Kind:      model.MediaTypeFile,
		BotFileID: "bf_sf",
		MIMEType:  "application/octet-stream",
		Ext:       "bin",
		SizeBytes: 16,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	results := make([]*httptest.ResponseRecorder, 5)

	// Request 0 will be cancelled while download is in-flight.
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".bin", nil).WithContext(ctx1)
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		results[0] = rec
	}()

	<-fetcher.startedCh

	// Launch 4 more concurrent requests joining the same singleflight.
	for i := 1; i < 5; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".bin", nil)
			rec := httptest.NewRecorder()
			mgr.ServeHTTP(rec, req)
			results[idx] = rec
		}(i)
	}

	// Cancel first caller before unblocking download.
	cancel1()
	close(fetcher.blockCh)
	wg.Wait()

	if fetcher.calls.Load() != 1 {
		t.Fatalf("singleflight upstream calls = %d, want 1", fetcher.calls.Load())
	}
	for i := 1; i < 5; i++ {
		if results[i].Code != http.StatusOK || results[i].Body.String() != "0123456789abcdef" {
			t.Fatalf("caller %d = (%d, %q), want (200, payload)", i, results[i].Code, results[i].Body.String())
		}
	}

	// Range 206 on cached file.
	rangeReq := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".bin", nil)
	rangeReq.Header.Set("Range", "bytes=4-9")
	rangeRec := httptest.NewRecorder()
	mgr.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusPartialContent || rangeRec.Body.String() != "456789" {
		t.Fatalf("Range 206 = (%d, %q), want (206, 456789)", rangeRec.Code, rangeRec.Body.String())
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("Range on cached file triggered extra fetch (%d)", fetcher.calls.Load())
	}
}

func TestLRUEvictionAndTransparentRefetch(t *testing.T) {
	t.Parallel()
	// Quota 100 bytes -> high watermark 95, low watermark 80.
	// Store 4 files of 30 bytes each: after 4th file (120 > 95), oldest 2 are evicted -> 60 <= 80.
	payloads := map[string][]byte{
		"f1": bytes.Repeat([]byte("a"), 30),
		"f2": bytes.Repeat([]byte("b"), 30),
		"f3": bytes.Repeat([]byte("c"), 30),
		"f4": bytes.Repeat([]byte("d"), 30),
	}
	fetcher := &stubFetcher{payloads: payloads}
	mgr, st, now := openTestMediaManager(t, 100, CacheThresholdBytes, fetcher, nil)

	assets := make([]store.MediaAssetRecord, 4)
	for i, key := range []string{"f1", "f2", "f3", "f4"} {
		*now = now.Add(time.Minute)
		_, a, err := mgr.Register(context.Background(), RegisterInput{
			SourceKey: "bot:" + key,
			Kind:      model.MediaTypeFile,
			BotFileID: key,
			Ext:       "bin",
			SizeBytes: 30,
		})
		if err != nil {
			t.Fatalf("Register %s: %v", key, err)
		}
		assets[i] = a

		req := httptest.NewRequest(http.MethodGet, "/files/"+a.FileID+".bin", nil)
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.Len() != 30 {
			t.Fatalf("GET %s = (%d, %d)", key, rec.Code, rec.Body.Len())
		}
	}

	// f1 and f2 should now be evicted; f3 and f4 remain cached (60 <= 80).
	a1, ok, err := st.GetMediaAssetByFileID(context.Background(), assets[0].FileID)
	if err != nil || !ok || a1.Status != store.MediaStatusEvicted {
		t.Fatalf("f1 after LRU = (%+v, %v, %v), want evicted", a1, ok, err)
	}
	totalBytes, err := st.TotalCachedMediaBytes(context.Background())
	if err != nil || totalBytes > 80 {
		t.Fatalf("cached bytes after LRU = %d, want <= 80", totalBytes)
	}
	if _, err := os.Stat(filepath.Join(mgr.MediaDir(), assets[0].FileID+".bin")); !os.IsNotExist(err) {
		t.Fatalf("evicted local file still exists on disk")
	}

	// Re-fetching evicted f1 transparently downloads again and returns 200.
	*now = now.Add(time.Minute)
	req := httptest.NewRequest(http.MethodGet, "/files/"+assets[0].FileID+".bin", nil)
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != string(payloads["f1"]) {
		t.Fatalf("re-fetch evicted f1 = (%d, len=%d)", rec.Code, rec.Body.Len())
	}
	if fetcher.calls.Load() != 5 {
		t.Fatalf("expected 5 total fetches (4 initial + 1 re-fetch), got %d", fetcher.calls.Load())
	}
}

func TestLargeFileStreamingPassthroughR7(t *testing.T) {
	t.Parallel()
	// Use a small threshold (64 bytes) to test >32MiB passthrough semantics without allocating 33 MiB.
	data := bytes.Repeat([]byte("0123456789"), 10) // 100 bytes > 64 threshold
	streamer := &stubStreamFetcher{payload: data}
	fetcher := &stubFetcher{}
	mgr, st, _ := openTestMediaManager(t, 1024, 64, fetcher, streamer)

	_, asset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "mtproto:large1",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: int64(len(data)),
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 1. Non-Range GET -> 200 full stream, zero cache disk usage.
	req200 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
	rec200 := httptest.NewRecorder()
	mgr.ServeHTTP(rec200, req200)
	if rec200.Code != http.StatusOK || !bytes.Equal(rec200.Body.Bytes(), data) {
		t.Fatalf("large GET 200 = (%d, len=%d)", rec200.Code, rec200.Body.Len())
	}

	// 2. Range GET -> 206 partial stream, zero cache disk usage.
	req206 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
	req206.Header.Set("Range", "bytes=10-29")
	rec206 := httptest.NewRecorder()
	mgr.ServeHTTP(rec206, req206)
	if rec206.Code != http.StatusPartialContent || !bytes.Equal(rec206.Body.Bytes(), data[10:30]) {
		t.Fatalf("large GET 206 = (%d, %q)", rec206.Code, rec206.Body.String())
	}
	if rec206.Header().Get("Content-Range") != "bytes 10-29/100" {
		t.Fatalf("Content-Range = %q", rec206.Header().Get("Content-Range"))
	}

	// Verify zero cache disk footprint and zero cache fetcher calls.
	if fetcher.calls.Load() != 0 {
		t.Fatalf("large stream unexpectedly called cache fetcher")
	}
	if total, _ := st.TotalCachedMediaBytes(context.Background()); total != 0 {
		t.Fatalf("large stream consumed %d bytes of cache quota, want 0", total)
	}
}

func TestBotAPIDownload20MiBBoundary(t *testing.T) {
	t.Parallel()
	const token = "7123456:SYNTH_MEDIA_20MB"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/getFile") {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"over20","file_unique_id":"uover20","file_size":` + strconv.FormatInt(botapi.MaxDownloadBytes+1, 10) + `,"file_path":"docs/huge.zip"}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	client, err := botapi.NewClient(token, botapi.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	mgr, st, _ := openTestMediaManager(t, 1<<30, CacheThresholdBytes, &BotAPIFetcher{Client: client}, nil)
	_, asset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "bot:uover20",
		Kind:      model.MediaTypeFile,
		BotFileID: "over20",
		Ext:       "zip",
		SizeBytes: botapi.MaxDownloadBytes + 1,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".zip", nil)
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("20MiB+1 status = %d, want 413", rec.Code)
	}
	saved, _, _ := st.GetMediaAssetByFileID(context.Background(), asset.FileID)
	if saved.Status != store.MediaStatusTooLarge {
		t.Fatalf("asset status = %q, want too_large", saved.Status)
	}
}

func TestUncachedVideoRangeStreamsWithoutFullDownload(t *testing.T) {
	t.Parallel()
	const fiveMiB = 5 << 20
	videoBytes := make([]byte, fiveMiB)
	for i := range videoBytes {
		videoBytes[i] = byte(i % 251)
	}
	streamer := &stubStreamFetcher{payload: videoBytes}
	blockCh := make(chan struct{})
	startedCh := make(chan struct{})
	fetcher := &stubFetcher{
		blockCh:   blockCh,
		startedCh: startedCh,
		payloads: map[string][]byte{
			"vid_5mib": videoBytes,
			"img1":     []byte("synthetic-image-payload"),
		},
	}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, fetcher, streamer)

	// 1. Uncached 5 MiB video/mp4 (1 MiB < size <= 32 MiB) with Range: bytes=0-65535 ->
	// streams 206 IMMEDIATELY via sparse cache WITHOUT triggering competing Fetcher.Fetch!
	_, videoAsset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "mtproto:vid_5mib",
		Kind:      model.MediaTypeVideo,
		BotFileID: "vid_5mib",
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: fiveMiB,
	})
	if err != nil {
		t.Fatalf("Register video: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/files/"+videoAsset.FileID+".mp4", nil)
	req.Header.Set("Range", "bytes=0-65535")
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("uncached video Range status = %d, want 206", rec.Code)
	}
	if rec.Header().Get("Content-Range") != "bytes 0-65535/5242880" {
		t.Fatalf("Content-Range = %q, want bytes 0-65535/5242880", rec.Header().Get("Content-Range"))
	}
	if rec.Body.Len() != 65536 || !bytes.Equal(rec.Body.Bytes(), videoBytes[:65536]) {
		t.Fatalf("Range body len=%d mismatch", rec.Body.Len())
	}
	if streamer.calls.Load() == 0 {
		t.Fatalf("expected StreamFetcher chunk calls > 0")
	}
	if fetcher.calls.Load() != 0 {
		t.Fatalf("Range on uncached mid-tier video MUST NOT trigger competing Fetcher.Fetch, got %d calls", fetcher.calls.Load())
	}
	mgr.WaitBackground()

	// Complete the rest of the file via Range -> sparse cache promotes to permanent disk cache!
	reqRest := httptest.NewRequest(http.MethodGet, "/files/"+videoAsset.FileID+".mp4", nil)
	reqRest.Header.Set("Range", "bytes=65536-5242879")
	recRest := httptest.NewRecorder()
	mgr.ServeHTTP(recRest, reqRest)
	if recRest.Code != http.StatusPartialContent || !bytes.Equal(recRest.Body.Bytes(), videoBytes[65536:]) {
		t.Fatalf("rest Range GET = (%d, len=%d), want 206", recRest.Code, recRest.Body.Len())
	}
	mgr.WaitBackground()

	if total, _ := st.TotalCachedMediaBytes(context.Background()); total != fiveMiB {
		t.Fatalf("promoted cache bytes = %d, want %d", total, fiveMiB)
	}

	// Subsequent Range request hits promoted local disk with ZERO extra StreamFetcher calls!
	callsAfterPromote := streamer.calls.Load()
	req2 := httptest.NewRequest(http.MethodGet, "/files/"+videoAsset.FileID+".mp4", nil)
	req2.Header.Set("Range", "bytes=1048576-1114111")
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), videoBytes[1048576:1114112]) {
		t.Fatalf("post-promote Range GET = (%d, len=%d), want 206", rec2.Code, rec2.Body.Len())
	}
	if streamer.calls.Load() != callsAfterPromote {
		t.Fatalf("expected 0 extra StreamFetcher calls after sparse promotion, got %d -> %d", callsAfterPromote, streamer.calls.Load())
	}

	// 2. Non-Range image request still uses ensureCached / Fetcher.Fetch normally.
	close(blockCh)
	_, imgAsset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "mtproto:img_small",
		Kind:      model.MediaTypeImage,
		BotFileID: "img1",
		MIMEType:  "image/jpeg",
		Ext:       "jpg",
		SizeBytes: int64(len("synthetic-image-payload")),
	})
	if err != nil {
		t.Fatalf("Register image: %v", err)
	}
	imgReq := httptest.NewRequest(http.MethodGet, "/files/"+imgAsset.FileID+".jpg", nil)
	imgRec := httptest.NewRecorder()
	mgr.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK || imgRec.Body.String() != "synthetic-image-payload" {
		t.Fatalf("image GET = (%d, %q), want (200, payload)", imgRec.Code, imgRec.Body.String())
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("expected 1 Fetcher.Fetch call (image only, no competing video bg cache), got %d", fetcher.calls.Load())
	}
}

func TestStickerWebMRangeUsesDiskCacheWhileRegularWebMStreams(t *testing.T) {
	t.Parallel()
	stickerBytes := bytes.Repeat([]byte("S"), 2<<20) // 2 MiB video sticker (> 1 MiB, still always disk-first!)
	videoBytes := bytes.Repeat([]byte("V"), 2<<20)   // 2 MiB regular video (> 1 MiB, streams immediately!)

	streamer := &stubStreamFetcher{payload: videoBytes}
	blockVideo := make(chan struct{})
	fetcher := &stubFetcher{
		payloads: map[string][]byte{
			"stk_webm": stickerBytes,
			"vid_webm": videoBytes,
		},
	}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, fetcher, streamer)

	_, stickerAsset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "mtproto:stk_webm",
		Kind:      model.MediaTypeSticker,
		BotFileID: "stk_webm",
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: int64(len(stickerBytes)),
	})
	if err != nil {
		t.Fatalf("Register sticker: %v", err)
	}

	_, videoAsset, err := mgr.Register(context.Background(), RegisterInput{
		SourceKey: "mtproto:vid_webm",
		Kind:      model.MediaTypeVideo,
		BotFileID: "vid_webm",
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: int64(len(videoBytes)),
	})
	if err != nil {
		t.Fatalf("Register video: %v", err)
	}

	// 1. Two consecutive Range: bytes=0-65535 requests for a >1 MiB video/webm sticker:
	// first caches to disk via Fetch, second hits disk cache with 0 OpenStream calls.
	for i := 1; i <= 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/files/"+stickerAsset.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-65535")
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("sticker Range #%d status = %d, want 206", i, rec.Code)
		}
		if rec.Body.Len() != 65536 || !bytes.Equal(rec.Body.Bytes(), stickerBytes[:65536]) {
			t.Fatalf("sticker Range #%d body mismatch", i)
		}
	}
	if fetcher.calls.Load() != 1 {
		t.Fatalf("sticker Fetcher.Fetch calls = %d, want 1", fetcher.calls.Load())
	}
	if streamer.calls.Load() != 0 {
		t.Fatalf("sticker StreamFetcher.OpenStream calls = %d, want 0", streamer.calls.Load())
	}
	if total, _ := st.TotalCachedMediaBytes(context.Background()); total != int64(len(stickerBytes)) {
		t.Fatalf("cached bytes after sticker = %d, want %d", total, len(stickerBytes))
	}

	// 2. Same MIME (video/webm) with Kind: "video" (> 1 MiB) streams immediately via sparse cache
	// without waiting for blocked Fetcher.Fetch, and second sub-range hits cached chunk 0 without extra fetches.
	fetcher.blockCh = blockVideo
	reqV1 := httptest.NewRequest(http.MethodGet, "/files/"+videoAsset.FileID+".webm", nil)
	reqV1.Header.Set("Range", "bytes=0-65535")
	recV1 := httptest.NewRecorder()
	mgr.ServeHTTP(recV1, reqV1)
	if recV1.Code != http.StatusPartialContent || recV1.Body.Len() != 65536 || !bytes.Equal(recV1.Body.Bytes(), videoBytes[:65536]) {
		t.Fatalf("video/webm Range #1 = (%d, len=%d)", recV1.Code, recV1.Body.Len())
	}
	mgr.WaitBackground()
	callsAfterFirst := streamer.calls.Load()

	reqV2 := httptest.NewRequest(http.MethodGet, "/files/"+videoAsset.FileID+".webm", nil)
	reqV2.Header.Set("Range", "bytes=0-65535")
	recV2 := httptest.NewRecorder()
	mgr.ServeHTTP(recV2, reqV2)
	if recV2.Code != http.StatusPartialContent || recV2.Body.Len() != 65536 || !bytes.Equal(recV2.Body.Bytes(), videoBytes[:65536]) {
		t.Fatalf("video/webm Range #2 = (%d, len=%d)", recV2.Code, recV2.Body.Len())
	}
	if streamer.calls.Load() != callsAfterFirst {
		t.Fatalf("video/webm Range #2 triggered extra upstream fetches: %d -> %d", callsAfterFirst, streamer.calls.Load())
	}
	close(blockVideo)
	mgr.WaitBackground()
}
