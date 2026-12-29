package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// fakeChunkDownloader implements MTProtoChunkDownloader for deterministic Wave 2 tests.
type fakeChunkDownloader struct {
	data             []byte
	onChunk          func(ctx context.Context, asset store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error)
	onWriterAt       func(ctx context.Context, asset store.MediaAssetRecord, w io.WriterAt) (int64, error)
	chunkCalls       atomic.Int64
	writerAtCalls    atomic.Int64
	active           atomic.Int64
	maxActive        atomic.Int64
	mu               sync.Mutex
	requestedOffsets []int64
}

func (f *fakeChunkDownloader) trackStart() {
	cur := f.active.Add(1)
	for {
		prev := f.maxActive.Load()
		if cur <= prev || f.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
}

func (f *fakeChunkDownloader) trackEnd() {
	f.active.Add(-1)
}

func (f *fakeChunkDownloader) DownloadChunk(ctx context.Context, asset store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
	f.chunkCalls.Add(1)
	f.trackStart()
	defer f.trackEnd()

	f.mu.Lock()
	f.requestedOffsets = append(f.requestedOffsets, offset)
	f.mu.Unlock()

	if f.onChunk != nil {
		return f.onChunk(ctx, asset, offset, expectedLen)
	}
	if offset < 0 || offset >= int64(len(f.data)) {
		return nil, io.EOF
	}
	end := min(offset+expectedLen, int64(len(f.data)))
	out := make([]byte, end-offset)
	copy(out, f.data[offset:end])
	return out, nil
}

func (f *fakeChunkDownloader) DownloadToWriterAt(ctx context.Context, asset store.MediaAssetRecord, w io.WriterAt) (int64, error) {
	f.writerAtCalls.Add(1)
	if f.onWriterAt != nil {
		return f.onWriterAt(ctx, asset, w)
	}
	n, err := w.WriteAt(f.data, 0)
	return int64(n), err
}

func (f *fakeChunkDownloader) hasRequestedOffset(off int64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, got := range f.requestedOffsets {
		if got == off {
			return true
		}
	}
	return false
}

// fakeGotdDownloadClient implements gotdDownloadClient to test FileDC routing,
// DownloadVia + DownloadScheduler, and single-flight FILE_REFERENCE_EXPIRED refresh.
type fakeGotdDownloadClient struct {
	mu               sync.Mutex
	fileDCCalls      []int
	downloadViaCalls int
	downloadCalls    int
	schedulerCalls   []int
	fileDCErr        error
	invokerByDC      map[int]tg.Invoker
	defaultInvoker   tg.Invoker
	schedulers       map[int]*downloader.Scheduler
	allowCDN         bool
}

func (c *fakeGotdDownloadClient) FileDC(_ context.Context, dc int) (tg.Invoker, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fileDCCalls = append(c.fileDCCalls, dc)
	if c.fileDCErr != nil {
		return nil, c.fileDCErr
	}
	if inv, ok := c.invokerByDC[dc]; ok {
		return inv, nil
	}
	return c.defaultInvoker, nil
}

func (c *fakeGotdDownloadClient) DownloadVia(invoker tg.Invoker, location tg.InputFileLocationClass) *downloader.Builder {
	c.mu.Lock()
	c.downloadViaCalls++
	c.mu.Unlock()
	d := downloader.NewDownloader().WithAllowCDN(c.allowCDN)
	return d.Download(tg.NewClient(invoker), location)
}

func (c *fakeGotdDownloadClient) Download(location tg.InputFileLocationClass) *downloader.Builder {
	c.mu.Lock()
	c.downloadCalls++
	inv := c.defaultInvoker
	c.mu.Unlock()
	d := downloader.NewDownloader().WithAllowCDN(c.allowCDN)
	return d.Download(tg.NewClient(inv), location)
}

func (c *fakeGotdDownloadClient) DownloadScheduler(dc int) *downloader.Scheduler {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.schedulerCalls = append(c.schedulerCalls, dc)
	if c.schedulers == nil {
		c.schedulers = make(map[int]*downloader.Scheduler)
	}
	s, ok := c.schedulers[dc]
	if !ok {
		s = downloader.NewScheduler(downloader.SchedulerOptions{Min: 1, Start: 8, Max: 8})
		c.schedulers[dc] = s
	}
	return s
}

func (c *fakeGotdDownloadClient) API() *tg.Client {
	return tg.NewClient(c.defaultInvoker)
}

type funcInvoker func(ctx context.Context, input bin.Encoder, output bin.Decoder) error

func (f funcInvoker) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	return f(ctx, input, output)
}

func makePatternBytes(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte((i*31 + 17) % 251)
	}
	return out
}

// Test 1: Short chunk (len < expected) is rejected as error and NEVER marked complete or promoted.
func TestWave2ShortChunkRejectedNeverPromoted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const chunkSize = 512 * 1024
	const totalSize = 4 * chunkSize // 2 MiB (> 1 MiB, <= 32 MiB)
	payload := makePatternBytes(totalSize)

	var shortChunk2 atomic.Bool
	shortChunk2.Store(true)

	dl := &fakeChunkDownloader{
		data: payload,
		onChunk: func(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			if offset == 2*chunkSize && shortChunk2.Load() {
				// Return truncated 100 KiB instead of 512 KiB!
				return payload[offset : offset+100*1024], nil
			}
			out := make([]byte, expectedLen)
			copy(out, payload[offset:offset+expectedLen])
			return out, nil
		},
	}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_short",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Request chunk 2 directly -> MUST return 502 (never 206 with zero-padded bytes!).
	req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", 2*chunkSize, 3*chunkSize-1))
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("short chunk Range status = %d (len=%d), want 502", rec.Code, rec.Body.Len())
	}

	// Wait for any background prefetch (chunks 0, 1, 3) -> MUST NOT promote to permanent cache because chunk 2 failed!
	mgr.WaitBackground()
	row, _, _ := st.GetMediaAssetByFileID(ctx, asset.FileID)
	if row.Status == store.MediaStatusCached {
		t.Fatalf("short-chunk file MUST NOT be promoted to permanent cache!")
	}
	if total, _ := st.TotalCachedMediaBytes(ctx); total != 0 {
		t.Fatalf("cached bytes = %d, want 0", total)
	}

	// Now fix chunk 2 and re-request chunk 2 -> MUST succeed and promote once all 4 chunks are present!
	shortChunk2.Store(false)
	for c := int64(0); c < 4; c++ {
		r2 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		r2.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", c*chunkSize, (c+1)*chunkSize-1))
		w2 := httptest.NewRecorder()
		mgr.ServeHTTP(w2, r2)
		if w2.Code != http.StatusPartialContent || !bytes.Equal(w2.Body.Bytes(), payload[c*chunkSize:(c+1)*chunkSize]) {
			t.Fatalf("retry chunk %d = (%d, len=%d), want 206 exact bytes", c, w2.Code, w2.Body.Len())
		}
	}
	mgr.WaitBackground()
	row, _, _ = st.GetMediaAssetByFileID(ctx, asset.FileID)
	if row.Status != store.MediaStatusCached {
		t.Fatalf("expected promoted cached status after valid chunks, got %q", row.Status)
	}
}

// Test 2: Per-file single-flight FILE_REFERENCE_EXPIRED refresh across 8 concurrent chunks
// calls refresh once, persists refreshed reference, and all subsequent chunks reuse the new location.
func TestWave2SingleflightFileReferenceRefreshAcross8ConcurrentChunks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const chunkSize = MTProtoDownloadPartSize
	const numChunks = 12
	const totalSize = numChunks * chunkSize
	payload := makePatternBytes(int(totalSize))

	staleRef := []byte("stale-ref-v0")
	freshRef := []byte("fresh-ref-v1")

	var refreshCalls atomic.Int32
	var persistedCalls atomic.Int32
	var staleRejections atomic.Int32
	var freshRequests atomic.Int32
	var allEightHitStale sync.WaitGroup
	allEightHitStale.Add(8)
	releaseRefresh := make(chan struct{})
	var refreshStarted sync.Once
	refreshEntered := make(chan struct{})

	inv := funcInvoker(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.UploadGetFileRequest)
		if !ok {
			return fmt.Errorf("unexpected rpc %T", input)
		}
		docLoc, ok := req.Location.(*tg.InputDocumentFileLocation)
		if !ok {
			return fmt.Errorf("unexpected location %T", req.Location)
		}
		if !bytes.Equal(docLoc.FileReference, freshRef) {
			if staleRejections.Add(1) <= 8 {
				allEightHitStale.Done()
			}
			return &tgerr.Error{Code: 400, Message: "FILE_REFERENCE_EXPIRED", Type: "FILE_REFERENCE_EXPIRED"}
		}
		freshRequests.Add(1)
		end := min(req.Offset+int64(req.Limit), int64(len(payload)))
		chunkBytes := payload[req.Offset:end]
		if box, ok := output.(*tg.UploadFileBox); ok {
			box.File = &tg.UploadFile{
				Type:  &tg.StorageFileMp4{},
				Bytes: chunkBytes,
			}
			return nil
		}
		return fmt.Errorf("unexpected output decoder %T", output)
	})

	fakeClient := &fakeGotdDownloadClient{
		invokerByDC:    map[int]tg.Invoker{5: inv},
		defaultInvoker: inv,
	}

	dl := &GotdDownloader{
		testClient: fakeClient,
		testRefresh: func(_ context.Context, asset store.MediaAssetRecord, _ tg.InputFileLocationClass) (tg.InputFileLocationClass, error) {
			refreshCalls.Add(1)
			refreshStarted.Do(func() { close(refreshEntered) })
			<-releaseRefresh
			return &tg.InputDocumentFileLocation{
				ID:            asset.TGFileID,
				AccessHash:    asset.TGAccessHash + 1,
				FileReference: freshRef,
			}, nil
		},
		OnFileReferenceRefreshed: func(_ context.Context, _ store.MediaAssetRecord, newRef []byte, _ int64) error {
			if bytes.Equal(newRef, freshRef) {
				persistedCalls.Add(1)
			}
			return nil
		},
	}

	asset := store.MediaAssetRecord{
		FileID:        "file_sf_ref",
		SourceKey:     "tg:doc:7777",
		SessionID:     "10001",
		MsgID:         42,
		Kind:          model.MediaTypeVideo,
		DCID:          5,
		TGFileID:      7777,
		TGAccessHash:  100,
		FileReference: staleRef,
		SizeBytes:     totalSize,
	}

	// Launch 8 concurrent chunk downloads with stale file_reference!
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			got, err := dl.DownloadChunk(ctx, asset, int64(idx)*chunkSize, chunkSize)
			if err != nil {
				errs[idx] = err
				return
			}
			want := payload[int64(idx)*chunkSize : int64(idx+1)*chunkSize]
			if !bytes.Equal(got, want) {
				errs[idx] = fmt.Errorf("chunk %d byte mismatch", idx)
			}
		}(i)
	}

	// Wait for all 8 concurrent chunks to hit FILE_REFERENCE_EXPIRED and enter refresh singleflight.
	allEightHitStale.Wait()
	<-refreshEntered
	close(releaseRefresh)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent chunk %d failed: %v", i, err)
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("singleflight refresh calls = %d, want 1", got)
	}
	if got := persistedCalls.Load(); got != 1 {
		t.Fatalf("OnFileReferenceRefreshed calls = %d, want 1", got)
	}

	// Subsequent chunks 8..11 MUST immediately reuse refreshed location with ZERO FILE_REFERENCE_EXPIRED!
	staleBefore := staleRejections.Load()
	for i := 8; i < numChunks; i++ {
		got, err := dl.DownloadChunk(ctx, asset, int64(i)*chunkSize, chunkSize)
		if err != nil {
			t.Fatalf("subsequent chunk %d failed: %v", i, err)
		}
		want := payload[int64(i)*chunkSize : int64(i+1)*chunkSize]
		if !bytes.Equal(got, want) {
			t.Fatalf("subsequent chunk %d mismatch", i)
		}
	}
	if staleRejections.Load() != staleBefore {
		t.Fatalf("subsequent chunks used stale file_reference! rejections %d -> %d", staleBefore, staleRejections.Load())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("subsequent chunks triggered extra refresh: calls=%d, want 1", refreshCalls.Load())
	}
}

// Test 3: Direct FileDC(asset.DCID) + DownloadVia + DownloadScheduler when DCID > 0 vs Download fallback when DCID == 0.
func TestWave2DirectFileDCRoutingVsFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	payload := makePatternBytes(int(MTProtoDownloadPartSize))
	dc5Inv := funcInvoker(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req := input.(*tg.UploadGetFileRequest)
		end := min(req.Offset+int64(req.Limit), int64(len(payload)))
		output.(*tg.UploadFileBox).File = &tg.UploadFile{
			Type:  &tg.StorageFileMp4{},
			Bytes: payload[req.Offset:end],
		}
		return nil
	})
	fakeClient := &fakeGotdDownloadClient{
		invokerByDC:    map[int]tg.Invoker{5: dc5Inv},
		defaultInvoker: dc5Inv,
	}
	dl := &GotdDownloader{testClient: fakeClient}

	// 1. DCID == 5 -> MUST route via FileDC(5) + DownloadVia + DownloadScheduler(5).
	got5, err := dl.DownloadChunk(ctx, store.MediaAssetRecord{
		FileID:       "file_dc5",
		SourceKey:    "tg:doc:505",
		DCID:         5,
		TGFileID:     505,
		TGAccessHash: 111,
		SizeBytes:    int64(len(payload)),
	}, 0, int64(len(payload)))
	if err != nil || !bytes.Equal(got5, payload) {
		t.Fatalf("DCID=5 DownloadChunk err=%v len=%d", err, len(got5))
	}

	fakeClient.mu.Lock()
	if len(fakeClient.fileDCCalls) != 1 || fakeClient.fileDCCalls[0] != 5 {
		t.Fatalf("FileDC calls = %v, want [5]", fakeClient.fileDCCalls)
	}
	if fakeClient.downloadViaCalls != 1 || fakeClient.downloadCalls != 0 {
		t.Fatalf("DCID=5 routing: downloadVia=%d download=%d, want (1, 0)", fakeClient.downloadViaCalls, fakeClient.downloadCalls)
	}
	if len(fakeClient.schedulerCalls) != 1 || fakeClient.schedulerCalls[0] != 5 {
		t.Fatalf("DownloadScheduler calls = %v, want [5]", fakeClient.schedulerCalls)
	}
	fakeClient.mu.Unlock()

	// 2. DCID == 0 -> MUST fall back to default Client.Download(loc) without calling FileDC.
	got0, err := dl.DownloadChunk(ctx, store.MediaAssetRecord{
		FileID:       "file_dc0",
		SourceKey:    "tg:doc:506",
		DCID:         0,
		TGFileID:     506,
		TGAccessHash: 222,
		SizeBytes:    int64(len(payload)),
	}, 0, int64(len(payload)))
	if err != nil || !bytes.Equal(got0, payload) {
		t.Fatalf("DCID=0 DownloadChunk err=%v len=%d", err, len(got0))
	}

	fakeClient.mu.Lock()
	if len(fakeClient.fileDCCalls) != 1 {
		t.Fatalf("DCID=0 should not call FileDC, calls = %v", fakeClient.fileDCCalls)
	}
	if fakeClient.downloadCalls != 1 {
		t.Fatalf("DCID=0 download fallback calls = %d, want 1", fakeClient.downloadCalls)
	}
	fakeClient.mu.Unlock()
}

// Test 4: Concurrent 8-chunk parallel download + P0 bounded 8-chunk sliding window.
// Slow client on bytes=0- for 40 MiB video NEVER fetches chunk 50 while stalled on chunk 0,
// and an independent seek to chunk 79 completes immediately!
func TestWave2EightChunkParallelAndP0BoundedSlidingWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		numChunks = 80 // 40 MiB (> 32 MiB)
		totalSize = numChunks * chunkSize
	)

	// Part A: Verify 8-chunk parallel concurrency on an 8-chunk Range request.
	gate8 := make(chan struct{})
	var eightEntered atomic.Int32
	reached8 := make(chan struct{})
	var reachOnce sync.Once

	dlPar := &fakeChunkDownloader{
		onChunk: func(cCtx context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			if eightEntered.Add(1) >= 8 {
				reachOnce.Do(func() { close(reached8) })
			}
			select {
			case <-gate8:
			case <-cCtx.Done():
				return nil, cCtx.Err()
			}
			out := make([]byte, expectedLen)
			for i := range out {
				out[i] = byte((offset + int64(i)) % 251)
			}
			return out, nil
		},
	}
	mtfPar := &MTProtoFetcher{Downloader: dlPar, PartSize: chunkSize}
	mgrPar, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtfPar, mtfPar)
	_, assetPar, err := mgrPar.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_par8",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm", // non-MP4 so only P0 [0..7] runs
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register par8: %v", err)
	}

	parDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/files/"+assetPar.FileID+".webm", nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", 8*chunkSize-1))
		rec := httptest.NewRecorder()
		mgrPar.ServeHTTP(rec, req)
		parDone <- rec
	}()

	select {
	case <-reached8:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected 8 concurrent chunk fetches in parallel, only saw %d", eightEntered.Load())
	}
	close(gate8)
	recPar := <-parDone
	if recPar.Code != http.StatusPartialContent || recPar.Body.Len() != 8*chunkSize {
		t.Fatalf("8-chunk Range = (%d, len=%d), want (206, %d)", recPar.Code, recPar.Body.Len(), 8*chunkSize)
	}
	if dlPar.maxActive.Load() < 8 {
		t.Fatalf("max parallel chunks = %d, want 8", dlPar.maxActive.Load())
	}

	// Part B: Slow client stalled on chunk 0 of bytes=0- NEVER fetches chunk 50; independent seek to chunk 79 completes immediately!
	dlSlow := &fakeChunkDownloader{
		onChunk: func(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			out := make([]byte, expectedLen)
			for i := range out {
				out[i] = byte((offset + int64(i)) % 251)
			}
			return out, nil
		},
	}
	mtfSlow := &MTProtoFetcher{Downloader: dlSlow, PartSize: chunkSize}
	mgrSlow, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtfSlow, mtfSlow)
	_, assetSlow, err := mgrSlow.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_slow40",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register slow40: %v", err)
	}

	bw := &blockingWriteResponseWriter{
		firstWrite:  make(chan struct{}),
		unblock:     make(chan struct{}),
		failOnWrite: true,
	}
	c1Ctx, cancelC1 := context.WithCancel(ctx)
	c1Done := make(chan struct{})
	go func() {
		defer close(c1Done)
		req1 := httptest.NewRequest(http.MethodGet, "/files/"+assetSlow.FileID+".webm", nil).WithContext(c1Ctx)
		req1.Header.Set("Range", "bytes=0-")
		mgrSlow.ServeHTTP(bw, req1)
	}()

	select {
	case <-bw.firstWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("slow client did not reach first write on chunk 0")
	}

	// Wait briefly to let the bounded P0 window [0..7] finish.
	time.Sleep(60 * time.Millisecond)
	if dlSlow.hasRequestedOffset(50 * chunkSize) {
		t.Fatalf("P0 bounding violation: chunk 50 was fetched while client was stalled on chunk 0!")
	}
	if dlSlow.hasRequestedOffset(8 * chunkSize) {
		t.Fatalf("P0 bounding violation: chunk 8 was fetched while client was stalled on chunk 0 (window cap = 8 chunks [0..7])!")
	}

	// Independent seek to chunk 79 completes immediately while client 1 is still stalled!
	recSeek := httptest.NewRecorder()
	reqSeek := httptest.NewRequest(http.MethodGet, "/files/"+assetSlow.FileID+".webm", nil)
	reqSeek.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", 79*chunkSize, totalSize-1))
	mgrSlow.ServeHTTP(recSeek, reqSeek)
	if recSeek.Code != http.StatusPartialContent || recSeek.Body.Len() != chunkSize {
		t.Fatalf("independent seek to chunk 79 = (%d, len=%d), want (206, %d)", recSeek.Code, recSeek.Body.Len(), chunkSize)
	}
	if dlSlow.hasRequestedOffset(50 * chunkSize) {
		t.Fatalf("chunk 50 MUST NOT be fetched during seek to chunk 79")
	}

	cancelC1()
	close(bw.unblock)
	<-c1Done
}

// Test 5: MP4/MOV/M4V chunk 0 request speculatively prefetches lastChunk (moov) + chunk 1 in parallel!
func TestWave2MP4SpeculativeHeadTailMoovPrefetch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		numChunks = 24 // 12 MiB MP4
		totalSize = numChunks * chunkSize
	)

	for _, tc := range []struct {
		name string
		mime string
		ext  string
	}{
		{"mp4", "video/mp4", "mp4"},
		{"mov", "video/quicktime", "mov"},
		{"m4v", "video/x-m4v", "m4v"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			chunk0Done := make(chan struct{})
			chunk1Started := make(chan struct{})
			lastChunkStarted := make(chan struct{})
			var c0Once, c1Once, lastOnce sync.Once

			dl := &fakeChunkDownloader{
				onChunk: func(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
					idx := offset / chunkSize
					switch idx {
					case 0:
						c0Once.Do(func() { close(chunk0Done) })
					case 1:
						c1Once.Do(func() { close(chunk1Started) })
					case numChunks - 1:
						lastOnce.Do(func() { close(lastChunkStarted) })
					}
					out := make([]byte, expectedLen)
					for i := range out {
						out[i] = byte((offset + int64(i)) % 251)
					}
					return out, nil
				},
			}
			mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}
			mgr, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)
			_, asset, err := mgr.Register(ctx, RegisterInput{
				SourceKey: "tg:doc:w2_moov_" + tc.name,
				Kind:      model.MediaTypeVideo,
				MIMEType:  tc.mime,
				Ext:       tc.ext,
				SizeBytes: totalSize,
			})
			if err != nil {
				t.Fatalf("Register %s: %v", tc.name, err)
			}

			// Classic Safari/WebKit probe: Range: bytes=0-1.
			req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+"."+tc.ext, nil)
			req.Header.Set("Range", "bytes=0-1")
			rec := httptest.NewRecorder()
			mgr.ServeHTTP(rec, req)
			if rec.Code != http.StatusPartialContent || rec.Body.Len() != 2 {
				t.Fatalf("bytes=0-1 status = (%d, len=%d), want (206, 2)", rec.Code, rec.Body.Len())
			}

			// Both lastChunk (moov) and chunk 1 MUST be speculatively prefetched!
			for label, ch := range map[string]chan struct{}{
				"chunk 0":   chunk0Done,
				"chunk 1":   chunk1Started,
				"lastChunk": lastChunkStarted,
			} {
				select {
				case <-ch:
				case <-time.After(3 * time.Second):
					t.Fatalf("%s was NOT speculatively prefetched on %s bytes=0-1!", label, tc.mime)
				}
			}
			mgr.WaitBackground()

			// Subsequent EOF moov Range request MUST hit sparse cache with ZERO extra chunk fetches!
			callsBefore := dl.chunkCalls.Load()
			reqTail := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+"."+tc.ext, nil)
			reqTail.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", (numChunks-1)*chunkSize, totalSize-1))
			recTail := httptest.NewRecorder()
			mgr.ServeHTTP(recTail, reqTail)
			if recTail.Code != http.StatusPartialContent || recTail.Body.Len() != chunkSize {
				t.Fatalf("tail moov Range = (%d, len=%d), want (206, %d)", recTail.Code, recTail.Body.Len(), chunkSize)
			}
			if dl.chunkCalls.Load() != callsBefore {
				t.Fatalf("tail moov Range missed prefetched sparse cache: calls %d -> %d", callsBefore, dl.chunkCalls.Load())
			}
		})
	}
}

// Test 6: <= 32 MiB full completion atomically promotes .sparse to final cached file with exact SHA-256
// and Last-Modified omitted on BOTH sparse and cached 206 responses!
func TestWave2AtomicPromotionSHA256AndNoLastModified(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		totalSize = 3*chunkSize + 12345 // non-aligned final chunk! (> 1 MiB, <= 32 MiB)
	)
	payload := makePatternBytes(totalSize)
	wantSum := sha256.Sum256(payload)
	wantHex := hex.EncodeToString(wantSum[:])

	dl := &fakeChunkDownloader{data: payload}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_promote",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	path := "/files/" + asset.FileID + ".mp4"

	// 1. Cold Range spanning full file via sparse cache -> 206, empty Last-Modified, no Cache-Control: no-store.
	req1 := httptest.NewRequest(http.MethodGet, path, nil)
	req1.Header.Set("Range", fmt.Sprintf("bytes=0-%d", totalSize-1))
	rec1 := httptest.NewRecorder()
	mgr.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPartialContent || !bytes.Equal(rec1.Body.Bytes(), payload) {
		t.Fatalf("sparse Range #1 = (%d, len=%d), want (206, %d)", rec1.Code, rec1.Body.Len(), totalSize)
	}
	if lm := rec1.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("sparse Range emitted Last-Modified=%q, want empty", lm)
	}
	if cc := rec1.Header().Get("Cache-Control"); cc == "no-store" {
		t.Fatalf("sparse Range MUST NOT emit Cache-Control: no-store")
	}
	mgr.WaitBackground()

	// Verify atomic promotion to permanent cache with exact SHA-256 and 0 leftover sparse files.
	row, ok, err := st.GetMediaAssetByFileID(ctx, asset.FileID)
	if err != nil || !ok {
		t.Fatalf("GetMediaAssetByFileID: (%v, %v)", ok, err)
	}
	if row.Status != store.MediaStatusCached || row.SHA256 != wantHex || row.SizeBytes != totalSize {
		t.Fatalf("promoted row = (status=%q sha=%q size=%d), want (cached, %q, %d)", row.Status, row.SHA256, row.SizeBytes, wantHex, totalSize)
	}
	diskBytes, err := os.ReadFile(row.LocalPath)
	if err != nil || !bytes.Equal(diskBytes, payload) {
		t.Fatalf("promoted file content mismatch: err=%v len=%d", err, len(diskBytes))
	}
	if mgr.sparseCache.TotalDiskBytes() != 0 {
		t.Fatalf("sparse TotalDiskBytes after promotion = %d, want 0", mgr.sparseCache.TotalDiskBytes())
	}

	// 2. Subsequent Range hits promoted cached disk with 0 extra fetches and STILL omits Last-Modified!
	callsBefore := dl.chunkCalls.Load()
	req2 := httptest.NewRequest(http.MethodGet, path, nil)
	req2.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", chunkSize, chunkSize+4095))
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), payload[chunkSize:chunkSize+4096]) {
		t.Fatalf("cached Range #2 = (%d, len=%d)", rec2.Code, rec2.Body.Len())
	}
	if lm := rec2.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("cached Range #2 emitted Last-Modified=%q, want empty", lm)
	}
	if dl.chunkCalls.Load() != callsBefore {
		t.Fatalf("cached Range #2 triggered extra upstream fetches: %d -> %d", callsBefore, dl.chunkCalls.Load())
	}
}

// Test 7: > 32 MiB non-Range GET streams via 4 MiB memory window with 0 bytes written
// to <mediaDir>/.sparse/ or persistent cache, and OpenLocal uses the same 4 MiB memory window!
func TestWave2Over32MiBNonRangeFullGetZeroDiskUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Use custom CacheThreshold = 2 MiB and chunkSize = 512 KiB; file is 5 MiB (> 2 MiB threshold, 10 chunks).
	const (
		chunkSize = 512 * 1024
		threshold = 2 << 20
		totalSize = 5 << 20
	)
	payload := makePatternBytes(totalSize)
	dl := &fakeChunkDownloader{data: payload}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}
	mgr, st, _ := openTestMediaManager(t, 64<<20, threshold, mtf, mtf)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_large_fullget",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 1. Non-Range GET -> 200 OK with exact full payload and 0 bytes in .sparse/ or persistent cache!
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf(">threshold non-Range GET = (%d, len=%d), want (200, %d)", rec.Code, rec.Body.Len(), totalSize)
	}

	sparseEntries, err := os.ReadDir(filepath.Join(mgr.MediaDir(), ".sparse"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("ReadDir .sparse: %v", err)
	}
	if len(sparseEntries) != 0 {
		t.Fatalf(">threshold non-Range GET wrote %d files to .sparse/, want 0", len(sparseEntries))
	}
	if total, _ := st.TotalCachedMediaBytes(ctx); total != 0 {
		t.Fatalf(">threshold non-Range GET wrote %d bytes to persistent cache, want 0", total)
	}
	if mgr.sparseCache.TotalDiskBytes() != 0 {
		t.Fatalf("sparse TotalDiskBytes = %d, want 0", mgr.sparseCache.TotalDiskBytes())
	}

	// 2. OpenLocal for >threshold file ALSO uses the 4 MiB memory window reader with 0 disk writes!
	rc, mimeType, err := mgr.OpenLocal(ctx, asset.FileID+".mp4")
	if err != nil {
		t.Fatalf("OpenLocal: %v", err)
	}
	gotLocal, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil || mimeType != "video/mp4" || !bytes.Equal(gotLocal, payload) {
		t.Fatalf("OpenLocal = (len=%d, mime=%q, err=%v)", len(gotLocal), mimeType, err)
	}
	sparseEntries, _ = os.ReadDir(filepath.Join(mgr.MediaDir(), ".sparse"))
	if len(sparseEntries) != 0 {
		t.Fatalf("OpenLocal >threshold wrote %d files to .sparse/, want 0", len(sparseEntries))
	}
}

// Test 8: Active-file cap rotation (Opus R2 §3 Wave 2 #1):
// exceeding MaxSparseDiskBytes creates a fresh replacement sparse file, keeps active reader
// uncorrupted until close, then deletes the old file and frees real disk space!
func TestWave2ActiveFileCapRotationPreservesReaderAndFreesDisk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 64 * 1024 // 64 KiB for fast deterministic test
		numChunks = 10        // 640 KiB (> 256 KiB cache threshold -> pure sparse)
		totalSize = numChunks * chunkSize
		capBytes  = 4 * chunkSize // cap = 256 KiB (exact fit for initial chunk 0 + P2 chunks 1..3)
	)
	payload := makePatternBytes(totalSize)
	for i := range payload {
		if payload[i] == 0 {
			payload[i] = 1 // strictly non-zero for real disk payload verification
		}
	}
	var initFour atomic.Int32
	initFourDone := make(chan struct{})
	var fourOnce sync.Once
	dl := &fakeChunkDownloader{
		data: payload,
		onChunk: func(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			out := make([]byte, expectedLen)
			copy(out, payload[offset:offset+expectedLen])
			if offset < 4*chunkSize && initFour.Add(1) == 4 {
				fourOnce.Do(func() { close(initFourDone) })
			}
			return out, nil
		},
	}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	svcCtx, cancel := context.WithCancel(ctx)
	mgr, err := NewManager(Options{
		ServiceCtx:         svcCtx,
		Store:              st,
		MediaDir:           filepath.Join(dir, "media"),
		QuotaBytes:         64 << 20,
		CacheThreshold:     256 * 1024, // 256 KiB
		PartSize:           chunkSize,
		MaxSparseDiskBytes: capBytes,
		Fetcher:            mtf,
		StreamFetcher:      mtf,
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

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_rotate",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Reader 1 reads chunks 0..1 and pauses inside its first Write (holding activeRef on backing #1!).
	w1 := &pausingRecorder{
		header:     make(http.Header),
		firstWrite: make(chan struct{}),
		unblock:    make(chan struct{}),
	}

	r1Done := make(chan struct{})
	go func() {
		defer close(r1Done)
		req1 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req1.Header.Set("Range", fmt.Sprintf("bytes=0-%d", 2*chunkSize-1))
		mgr.ServeHTTP(w1, req1)
	}()

	select {
	case <-w1.firstWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("reader 1 did not reach first write")
	}
	select {
	case <-initFourDone:
	case <-time.After(3 * time.Second):
		t.Fatal("initial 4 chunks did not finish")
	}
	mgr.WaitBackground()

	// Deterministically capture the single backing #1 pinned by Reader 1 (4 chunks == capBytes).
	sparseDir := filepath.Join(mgr.MediaDir(), ".sparse")
	entriesBefore, err := os.ReadDir(sparseDir)
	if err != nil || len(entriesBefore) != 1 {
		t.Fatalf("expected exactly 1 initial sparse file in %s, got %d (err=%v)", sparseDir, len(entriesBefore), err)
	}
	oldFileName := entriesBefore[0].Name()

	// Reader 2 reads chunks 5..8 -> exceeds 4-chunk cap and triggers rotation to a fresh replacement sparse file!
	req2 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
	req2.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", 5*chunkSize, 9*chunkSize-1))
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), payload[5*chunkSize:9*chunkSize]) {
		t.Fatalf("reader 2 after rotation = (%d, len=%d)", rec2.Code, rec2.Body.Len())
	}

	// While Reader 1 is STILL paused:
	// 1. Old backing file MUST still exist (never truncated/deleted under active reader!) AND a replacement sparse file exists.
	// 2. BOTH TotalDiskBytes AND actual non-zero bytes on disk MUST remain <= capBytes!
	entriesMid, err := os.ReadDir(sparseDir)
	if err != nil {
		t.Fatalf("ReadDir mid: %v", err)
	}
	var sawOld, sawNew bool
	for _, e := range entriesMid {
		if e.Name() == oldFileName {
			sawOld = true
		} else {
			sawNew = true
		}
	}
	if !sawOld || !sawNew {
		t.Fatalf("expected both old (%s) and replacement sparse file while reader 1 active; entries=%v", oldFileName, entriesMid)
	}
	if gotDisk := mgr.sparseCache.TotalDiskBytes(); gotDisk > capBytes {
		t.Fatalf("sparse TotalDiskBytes = %d exceeds cap %d while reader 1 is paused", gotDisk, capBytes)
	}
	if actualNonZero := countNonZeroBytesInDir(t, sparseDir); actualNonZero > capBytes {
		t.Fatalf("actual non-zero bytes on disk = %d exceeds cap %d while reader 1 is paused", actualNonZero, capBytes)
	}

	// Unblock Reader 1 -> MUST complete with 100% uncorrupted bytes!
	close(w1.unblock)
	select {
	case <-r1Done:
	case <-time.After(3 * time.Second):
		t.Fatal("reader 1 did not finish after unblock")
	}
	if w1.status != http.StatusPartialContent || !bytes.Equal(w1.buf.Bytes(), payload[:2*chunkSize]) {
		t.Fatalf("reader 1 after rotation = (%d, len=%d), bytes corrupted!", w1.status, w1.buf.Len())
	}

	// Wait for any background lookahead and verify old file is DELETED and real disk usage <= capBytes!
	mgr.WaitBackground()
	if _, statErr := os.Stat(filepath.Join(sparseDir, oldFileName)); !os.IsNotExist(statErr) {
		t.Fatalf("retired sparse file %s was NOT deleted after active reader closed!", oldFileName)
	}
	if gotDisk := mgr.sparseCache.TotalDiskBytes(); gotDisk > capBytes {
		t.Fatalf("sparse TotalDiskBytes = %d exceeds cap %d after active reader closed", gotDisk, capBytes)
	}
}

type pausingRecorder struct {
	header     http.Header
	status     int
	buf        bytes.Buffer
	firstWrite chan struct{}
	unblock    chan struct{}
	once       sync.Once
}

func (p *pausingRecorder) Header() http.Header  { return p.header }
func (p *pausingRecorder) WriteHeader(code int) { p.status = code }
func (p *pausingRecorder) Write(b []byte) (int, error) {
	p.once.Do(func() {
		close(p.firstWrite)
		<-p.unblock
	})
	return p.buf.Write(b)
}

// Test 9: Startup NewManager cleans stale files in <mediaDir>/.sparse/, SizeBytes <= 0 bypasses sparse path,
// and NB #11 non-Range ensureCached reuses already-downloaded sparse chunks!
func TestWave2StartupCleanUnknownSizeBypassAndSparseReuseNB11(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := t.TempDir()
	mediaDir := filepath.Join(dir, "media")
	sparseDir := filepath.Join(mediaDir, ".sparse")
	if err := os.MkdirAll(sparseDir, 0o700); err != nil {
		t.Fatalf("mkdir .sparse: %v", err)
	}
	staleFile := filepath.Join(sparseDir, "crash-leftover-123.sparse")
	if err := os.WriteFile(staleFile, []byte("stale crash bytes"), 0o600); err != nil {
		t.Fatalf("write stale sparse: %v", err)
	}

	st, err := store.Open(ctx, filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	const chunkSize = 512 * 1024
	unknownPayload := makePatternBytes(2 * chunkSize) // 1 MiB, registered with SizeBytes: 0!
	dl := &fakeChunkDownloader{data: unknownPayload}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}

	svcCtx, cancel := context.WithCancel(ctx)
	mgr, err := NewManager(Options{
		ServiceCtx:         svcCtx,
		Store:              st,
		MediaDir:           mediaDir,
		CleanSparseOnStart: true,
		QuotaBytes:         64 << 20,
		PartSize:           chunkSize,
		Fetcher:            mtf,
		StreamFetcher:      mtf,
	})
	if err != nil {
		cancel()
		t.Fatalf("NewManager: %v", err)
	}
	defer func() {
		cancel()
		mgr.Close()
	}()

	// 1. Stale crash file in <mediaDir>/.sparse/ MUST be cleaned on NewManager startup!
	if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
		t.Fatalf("NewManager did NOT clean stale file %s in .sparse/", staleFile)
	}

	// 2. SizeBytes <= 0 MUST bypass sparse path and use normal full-file download (ensureCached / FetchToWriterAt)!
	_, unknownAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_unknown_size",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: 0, // Unknown size!
	})
	if err != nil {
		t.Fatalf("Register unknown size: %v", err)
	}
	reqU := httptest.NewRequest(http.MethodGet, "/files/"+unknownAsset.FileID+".mp4", nil)
	reqU.Header.Set("Range", "bytes=0-1023")
	recU := httptest.NewRecorder()
	mgr.ServeHTTP(recU, reqU)
	if recU.Code != http.StatusPartialContent || !bytes.Equal(recU.Body.Bytes(), unknownPayload[:1024]) {
		t.Fatalf("unknown-size Range = (%d, len=%d), want (206, 1024)", recU.Code, recU.Body.Len())
	}
	if dl.chunkCalls.Load() != 0 || dl.writerAtCalls.Load() != 1 {
		t.Fatalf("SizeBytes<=0 MUST bypass sparse chunk path: chunkCalls=%d writerAtCalls=%d, want (0, 1)", dl.chunkCalls.Load(), dl.writerAtCalls.Load())
	}

	// 3. NB #11: Mid-tier video (6 MiB = 12 chunks) partially populated via Range -> non-Range GET
	// MUST reuse already-downloaded sparse chunks instead of calling full FetchToWriterAt!
	const reuseChunks = 12
	reusePayload := makePatternBytes(reuseChunks * chunkSize)
	var perChunkFetches [reuseChunks]atomic.Int32
	dlReuse := &fakeChunkDownloader{
		data: reusePayload,
		onChunk: func(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			idx := offset / chunkSize
			perChunkFetches[idx].Add(1)
			out := make([]byte, expectedLen)
			copy(out, reusePayload[offset:offset+expectedLen])
			return out, nil
		},
	}
	mtfReuse := &MTProtoFetcher{Downloader: dlReuse, PartSize: chunkSize}
	mgr.SetStreamFetcher(mtfReuse)
	mgr.SetFetcher(mtfReuse)

	_, reuseAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_reuse_nb11",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: int64(len(reusePayload)),
	})
	if err != nil {
		t.Fatalf("Register reuse: %v", err)
	}

	// Range probe fetches chunk 0 + speculative lastChunk (11) + chunk 1 (+ P2 2, 3).
	reqProbe := httptest.NewRequest(http.MethodGet, "/files/"+reuseAsset.FileID+".mp4", nil)
	reqProbe.Header.Set("Range", "bytes=0-1")
	recProbe := httptest.NewRecorder()
	mgr.ServeHTTP(recProbe, reqProbe)
	if recProbe.Code != http.StatusPartialContent {
		t.Fatalf("probe Range = %d, want 206", recProbe.Code)
	}
	mgr.WaitBackground()

	// Now issue non-Range full GET -> MUST complete remaining missing chunks via sparse reuse (0 writerAtCalls, each chunk fetched ONCE!).
	recFull := httptest.NewRecorder()
	mgr.ServeHTTP(recFull, httptest.NewRequest(http.MethodGet, "/files/"+reuseAsset.FileID+".mp4", nil))
	if recFull.Code != http.StatusOK || !bytes.Equal(recFull.Body.Bytes(), reusePayload) {
		t.Fatalf("NB #11 full GET = (%d, len=%d), want (200, %d)", recFull.Code, recFull.Body.Len(), len(reusePayload))
	}
	if dlReuse.writerAtCalls.Load() != 0 {
		t.Fatalf("NB #11 violation: non-Range GET duplicated full download via FetchToWriterAt (%d calls)", dlReuse.writerAtCalls.Load())
	}
	for i := 0; i < reuseChunks; i++ {
		if got := perChunkFetches[i].Load(); got != 1 {
			t.Fatalf("NB #11 violation: chunk %d fetched %d times, want exactly 1", i, got)
		}
	}
}

// Test 10: First-chunk error returns 502 (never empty 206) and wakes concurrent waiters cleanly;
// cancelling first HTTP reader does NOT cancel the in-flight chunk needed by a second waiter (NB #2)!
func TestWave2FirstChunkError502AndServiceCtxSurvivesFirstReaderCancel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		totalSize = 4 * chunkSize
	)
	payload := makePatternBytes(totalSize)

	// Part A: First-chunk error returns 502 for both concurrent readers (never empty 206).
	errEntered := make(chan struct{})
	errRelease := make(chan struct{})
	var errOnce sync.Once
	dlErr := &fakeChunkDownloader{
		onChunk: func(_ context.Context, _ store.MediaAssetRecord, _, _ int64) ([]byte, error) {
			errOnce.Do(func() { close(errEntered) })
			<-errRelease
			return nil, errors.New("upstream chunk 0 failure")
		},
	}
	mtfErr := &MTProtoFetcher{Downloader: dlErr, PartSize: chunkSize}
	mgr, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtfErr, mtfErr)
	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:w2_err502",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	rec1 := httptest.NewRecorder()
	rec2 := httptest.NewRecorder()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-1023")
		mgr.ServeHTTP(rec1, req)
	}()
	<-errEntered
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-1023")
		mgr.ServeHTTP(rec2, req)
	}()
	time.Sleep(40 * time.Millisecond)
	close(errRelease)
	wg.Wait()
	if rec1.Code != http.StatusBadGateway || rec2.Code != http.StatusBadGateway {
		t.Fatalf("first-chunk error statuses = (%d, %d), want (502, 502)", rec1.Code, rec2.Code)
	}

	// Part B (NB #2): Cancelling reader 1 does NOT kill in-flight chunk 0 needed by reader 2!
	mgr.InvalidateFile(asset.FileID)
	nb2Entered := make(chan struct{})
	nb2Release := make(chan struct{})
	var nb2Once sync.Once
	var chunk0Calls atomic.Int32
	dlNB2 := &fakeChunkDownloader{
		onChunk: func(cCtx context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			if offset == 0 {
				chunk0Calls.Add(1)
				nb2Once.Do(func() { close(nb2Entered) })
				select {
				case <-nb2Release:
				case <-cCtx.Done():
					return nil, cCtx.Err()
				}
			}
			out := make([]byte, expectedLen)
			copy(out, payload[offset:offset+expectedLen])
			return out, nil
		},
	}
	mtfNB2 := &MTProtoFetcher{Downloader: dlNB2, PartSize: chunkSize}
	mgr.SetStreamFetcher(mtfNB2)
	mgr.SetFetcher(mtfNB2)

	r1Ctx, cancelR1 := context.WithCancel(ctx)
	wCancel := httptest.NewRecorder()
	wSurvivor := httptest.NewRecorder()
	r1Exited := make(chan struct{})
	var wg2 sync.WaitGroup
	wg2.Add(1)
	go func() {
		defer close(r1Exited)
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil).WithContext(r1Ctx)
		req.Header.Set("Range", "bytes=0-1023")
		mgr.ServeHTTP(wCancel, req)
	}()
	<-nb2Entered
	go func() {
		defer wg2.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-1023")
		mgr.ServeHTTP(wSurvivor, req)
	}()

	time.Sleep(40 * time.Millisecond)
	cancelR1()
	<-r1Exited
	close(nb2Release)
	wg2.Wait()

	if wSurvivor.Code != http.StatusPartialContent || !bytes.Equal(wSurvivor.Body.Bytes(), payload[:1024]) {
		t.Fatalf("NB #2 survivor = (%d, len=%d), want (206, 1024)", wSurvivor.Code, wSurvivor.Body.Len())
	}
	if got := chunk0Calls.Load(); got != 1 {
		t.Fatalf("NB #2 violation: chunk 0 fetched %d times, want 1 (in-flight chunk must survive first reader cancel)", got)
	}
}
