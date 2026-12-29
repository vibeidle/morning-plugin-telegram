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
	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// M1: Parallel full-file download MUST reject an interior short chunk, an empty chunk,
// and accept valid out-of-order chunks with exact SHA-256!
func TestWave2M1ParallelFullFileCoverageValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = MTProtoDownloadPartSize // 512 KiB
		totalSize = 4 * chunkSize           // 2 MiB
	)
	source := bytes.Repeat([]byte{0x5a}, int(totalSize))
	wantSum := sha256.Sum256(source)
	wantHex := hex.EncodeToString(wantSum[:])

	t.Run("interior_short_chunk_rejected", func(t *testing.T) {
		t.Parallel()
		chunk3Sent := make(chan struct{})
		var c3Once sync.Once
		inv := funcInvoker(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			req := input.(*tg.UploadGetFileRequest)
			// Chunk index 3 (4th chunk, offset 1.5 MiB) completes first; chunk index 2 (3rd chunk, offset 1 MiB)
			// waits for chunk 3 to start, then returns a truncated 100 KiB response!
			switch req.Offset {
			case 3 * chunkSize:
				c3Once.Do(func() { close(chunk3Sent) })
				output.(*tg.UploadFileBox).File = &tg.UploadFile{
					Type:  &tg.StorageFileUnknown{},
					Bytes: source[req.Offset : req.Offset+chunkSize],
				}
			case 2 * chunkSize:
				<-chunk3Sent
				output.(*tg.UploadFileBox).File = &tg.UploadFile{
					Type:  &tg.StorageFileUnknown{},
					Bytes: source[req.Offset : req.Offset+100*1024], // truncated!
				}
			default:
				output.(*tg.UploadFileBox).File = &tg.UploadFile{
					Type:  &tg.StorageFileUnknown{},
					Bytes: source[req.Offset : req.Offset+chunkSize],
				}
			}
			return nil
		})
		fc := &fakeGotdDownloadClient{invokerByDC: map[int]tg.Invoker{5: inv}, defaultInvoker: inv}
		mtf := &MTProtoFetcher{Downloader: &GotdDownloader{testClient: fc}, PartSize: chunkSize}
		mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

		_, asset, err := mgr.Register(ctx, RegisterInput{
			SourceKey:    "tg:doc:m1_short",
			Kind:         model.MediaTypeVideo,
			DCID:         5,
			TGFileID:     1101,
			TGAccessHash: 1101,
			MIMEType:     "video/webm",
			Ext:          "webm",
			SizeBytes:    totalSize,
		})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}

		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil))
		if rec.Code == http.StatusOK {
			t.Fatalf("M1 violation: interior short chunk returned HTTP 200 (len=%d)!", rec.Body.Len())
		}

		row, _, _ := st.GetMediaAssetByFileID(ctx, asset.FileID)
		if row.Status != store.MediaStatusPending || row.LocalPath != "" || row.SHA256 != "" {
			t.Fatalf("M1 violation: corrupted file row = (status=%q path=%q sha=%q), want (pending, empty, empty)", row.Status, row.LocalPath, row.SHA256)
		}
		if _, statErr := os.Stat(filepath.Join(mgr.MediaDir(), asset.FileID+".webm")); !os.IsNotExist(statErr) {
			t.Fatalf("M1 violation: corrupted file exists on disk at final path")
		}
		if total, _ := st.TotalCachedMediaBytes(ctx); total != 0 {
			t.Fatalf("cached bytes = %d, want 0", total)
		}
	})

	t.Run("interior_empty_chunk_rejected", func(t *testing.T) {
		t.Parallel()
		chunk3Sent := make(chan struct{})
		var c3Once sync.Once
		inv := funcInvoker(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			req := input.(*tg.UploadGetFileRequest)
			switch req.Offset {
			case 3 * chunkSize:
				c3Once.Do(func() { close(chunk3Sent) })
				output.(*tg.UploadFileBox).File = &tg.UploadFile{
					Type:  &tg.StorageFileUnknown{},
					Bytes: source[req.Offset : req.Offset+chunkSize],
				}
			case 1 * chunkSize:
				<-chunk3Sent
				output.(*tg.UploadFileBox).File = &tg.UploadFile{
					Type:  &tg.StorageFileUnknown{},
					Bytes: nil, // empty interior chunk!
				}
			default:
				output.(*tg.UploadFileBox).File = &tg.UploadFile{
					Type:  &tg.StorageFileUnknown{},
					Bytes: source[req.Offset : req.Offset+chunkSize],
				}
			}
			return nil
		})
		fc := &fakeGotdDownloadClient{invokerByDC: map[int]tg.Invoker{5: inv}, defaultInvoker: inv}
		mtf := &MTProtoFetcher{Downloader: &GotdDownloader{testClient: fc}, PartSize: chunkSize}
		mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

		_, asset, err := mgr.Register(ctx, RegisterInput{
			SourceKey:    "tg:doc:m1_empty",
			Kind:         model.MediaTypeVideo,
			DCID:         5,
			TGFileID:     1102,
			TGAccessHash: 1102,
			MIMEType:     "video/webm",
			Ext:          "webm",
			SizeBytes:    totalSize,
		})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}

		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil))
		if rec.Code == http.StatusOK {
			t.Fatalf("M1 violation: interior empty chunk returned HTTP 200!")
		}
		row, _, _ := st.GetMediaAssetByFileID(ctx, asset.FileID)
		if row.Status != store.MediaStatusPending || row.LocalPath != "" || row.SHA256 != "" {
			t.Fatalf("M1 violation: empty-chunk file row = (status=%q path=%q sha=%q), want (pending, empty, empty)", row.Status, row.LocalPath, row.SHA256)
		}
		if total, _ := st.TotalCachedMediaBytes(ctx); total != 0 {
			t.Fatalf("cached bytes = %d, want 0", total)
		}
	})

	t.Run("valid_out_of_order_chunks_succeed_with_exact_sha256", func(t *testing.T) {
		t.Parallel()
		chunk3Done := make(chan struct{})
		var c3Once sync.Once
		inv := funcInvoker(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			req := input.(*tg.UploadGetFileRequest)
			if req.Offset == 0 {
				<-chunk3Done // force chunk 0 to arrive AFTER chunk 3!
			}
			end := min(req.Offset+int64(req.Limit), totalSize)
			output.(*tg.UploadFileBox).File = &tg.UploadFile{
				Type:  &tg.StorageFileUnknown{},
				Bytes: source[req.Offset:end],
			}
			if req.Offset == 3*chunkSize {
				c3Once.Do(func() { close(chunk3Done) })
			}
			return nil
		})
		fc := &fakeGotdDownloadClient{invokerByDC: map[int]tg.Invoker{5: inv}, defaultInvoker: inv}
		mtf := &MTProtoFetcher{Downloader: &GotdDownloader{testClient: fc}, PartSize: chunkSize}
		mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

		_, asset, err := mgr.Register(ctx, RegisterInput{
			SourceKey:    "tg:doc:m1_ooo",
			Kind:         model.MediaTypeVideo,
			DCID:         5,
			TGFileID:     1103,
			TGAccessHash: 1103,
			MIMEType:     "video/webm",
			Ext:          "webm",
			SizeBytes:    totalSize,
		})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}

		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), source) {
			t.Fatalf("out-of-order valid parallel GET = (%d, len=%d), want (200, %d)", rec.Code, rec.Body.Len(), totalSize)
		}
		row, _, _ := st.GetMediaAssetByFileID(ctx, asset.FileID)
		if row.Status != store.MediaStatusCached || row.SHA256 != wantHex {
			t.Fatalf("row = (status=%q sha=%q), want (cached, %q)", row.Status, row.SHA256, wantHex)
		}
	})
}

// M2: Hard maxDiskBytes cap MUST NEVER be exceeded even while a retired backing still has an active reader!
func TestWave2M2HardCapNeverExceededWhileReaderPinned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		capBytes  = 2 << 20  // 2 MiB = 4 chunks
		totalSize = 80 << 20 // 80 MiB (> 32 MiB)
	)

	var fourWritten atomic.Int32
	allFourDone := make(chan struct{})
	var fourOnce sync.Once
	dl := &fakeChunkDownloader{
		onChunk: func(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			out := make([]byte, expectedLen)
			for i := range out {
				out[i] = byte((offset+int64(i))%250 + 1) // strictly non-zero payload!
			}
			if offset < 4*chunkSize && fourWritten.Add(1) == 4 {
				fourOnce.Do(func() { close(allFourDone) })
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
		CacheThreshold:     CacheThresholdBytes,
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
		SourceKey: "tg:doc:m2_hardcap",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Reader 1 requests bytes=0-1 and pauses inside first Write (pinning backing #1).
	w1 := &pausingRecorder{
		header:     make(http.Header),
		firstWrite: make(chan struct{}),
		unblock:    make(chan struct{}),
	}
	r1Done := make(chan struct{})
	go func() {
		defer close(r1Done)
		req1 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req1.Header.Set("Range", "bytes=0-1")
		mgr.ServeHTTP(w1, req1)
	}()

	<-w1.firstWrite
	<-allFourDone
	// Wait until P2 chunks 1..3 finish committing to disk.
	mgr.WaitBackground()

	// Reader 2 requests tail bytes=-2 while Reader 1 is STILL paused!
	req2 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
	req2.Header.Set("Range", "bytes=-2")
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, req2)
	wantTail := []byte{
		byte((totalSize-2)%250 + 1),
		byte((totalSize-1)%250 + 1),
	}
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), wantTail) {
		t.Fatalf("tail bytes=-2 = (%d, %x), want (206, %x)", rec2.Code, rec2.Body.Bytes(), wantTail)
	}

	// WHILE Reader 1 is STILL paused: BOTH TotalDiskBytes AND actual non-zero bytes across ALL files in .sparse/
	// MUST be <= capBytes!
	if got := mgr.sparseCache.TotalDiskBytes(); got > capBytes {
		t.Fatalf("M2 violation: TotalDiskBytes=%d exceeds capBytes=%d while reader 1 is paused!", got, capBytes)
	}
	actualNonZero := countNonZeroBytesInDir(t, filepath.Join(mgr.MediaDir(), ".sparse"))
	if actualNonZero > capBytes {
		t.Fatalf("M2 violation: actual non-zero disk payload=%d exceeds capBytes=%d while reader 1 is paused!", actualNonZero, capBytes)
	}

	// Release Reader 1 -> MUST complete uncorrupted, and old retired backing MUST be deleted!
	close(w1.unblock)
	<-r1Done
	wantHead := []byte{byte(0%250 + 1), byte(1%250 + 1)}
	if w1.status != http.StatusPartialContent || !bytes.Equal(w1.buf.Bytes(), wantHead) {
		t.Fatalf("reader 1 after rotation = (%d, %x), want (206, %x)", w1.status, w1.buf.Bytes(), wantHead)
	}
	mgr.WaitBackground()
	if got := mgr.sparseCache.TotalDiskBytes(); got > capBytes {
		t.Fatalf("TotalDiskBytes after reader 1 close = %d, want <= %d", got, capBytes)
	}
	if actualAfter := countNonZeroBytesInDir(t, filepath.Join(mgr.MediaDir(), ".sparse")); actualAfter != 0 {
		t.Fatalf("expected retired backing deleted after reader 1 close, actual non-zero bytes = %d", actualAfter)
	}
}

func countNonZeroBytesInDir(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	var total int64
	buf := make([]byte, 64*1024)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		for {
			n, rErr := f.Read(buf)
			for i := 0; i < n; i++ {
				if buf[i] != 0 {
					total++
				}
			}
			if rErr != nil {
				break
			}
		}
		_ = f.Close()
	}
	return total
}

// M3: When all 8 worker slots are saturated, a concurrent seek to the tail queues cleanly
// and returns exact 206 once a worker slot frees up (NEVER 502!).
func TestWave2M3SaturatedWorkersSeekWaitsCleanlyAndReturns206(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		totalSize = 80 << 20 // 80 MiB (160 chunks)
	)

	var firstEight atomic.Int32
	allEightIn := make(chan struct{})
	var eightOnce sync.Once
	releaseEight := make(chan struct{})

	dl := &fakeChunkDownloader{
		onChunk: func(cCtx context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			if offset < 8*chunkSize {
				if firstEight.Add(1) == 8 {
					eightOnce.Do(func() { close(allEightIn) })
				}
				select {
				case <-releaseEight:
				case <-cCtx.Done():
					return nil, cCtx.Err()
				}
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
		SourceKey: "tg:doc:m3_sat",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Client 1 saturates all 8 workers with bytes=0-4194303 (chunks 0..7).
	r1Done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-4194303")
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		r1Done <- rec
	}()

	select {
	case <-allEightIn:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected 8 chunks in flight, saw %d", firstEight.Load())
	}

	// While all 8 slots are occupied, Client 2 seeks to tail bytes=-2!
	r2Done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=-2")
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		r2Done <- rec
	}()

	// Give Client 2 a moment to enqueue into pending while all 8 slots are still busy, then release.
	time.Sleep(40 * time.Millisecond)
	close(releaseEight)

	rec1 := <-r1Done
	rec2 := <-r2Done
	if rec1.Code != http.StatusPartialContent || rec1.Body.Len() != 4194304 {
		t.Fatalf("client 1 = (%d, len=%d), want (206, 4194304)", rec1.Code, rec1.Body.Len())
	}
	wantTail := []byte{byte((totalSize - 2) % 251), byte((totalSize - 1) % 251)}
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), wantTail) {
		t.Fatalf("M3 violation: saturated seek bytes=-2 = (%d, %x, body=%q), want (206, %x)", rec2.Code, rec2.Body.Bytes(), rec2.Body.String(), wantTail)
	}
}

// M4: 4 MiB memory-window reader MUST set a per-chunk deadline on EVERY FetchChunk call,
// and pre-payload io.EOF on a known non-empty >32 MiB file MUST return HTTP 502 (NEVER empty 200!).
func TestWave2M4WindowPerChunkDeadlineAndEOFReturns502(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		totalSize = 80 << 20
	)

	var noDeadlineCount atomic.Int32
	var totalCalls atomic.Int32
	dl := &fakeChunkDownloader{
		onChunk: func(cCtx context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			totalCalls.Add(1)
			if _, ok := cCtx.Deadline(); !ok {
				noDeadlineCount.Add(1)
			}
			if offset == 0 {
				return nil, fmt.Errorf("wrapped transport failure: %w", io.EOF)
			}
			return make([]byte, expectedLen), nil
		},
	}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}
	mgr, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:m4_eof",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("M4 violation: pre-payload io.EOF on 80 MiB file returned HTTP %d (len=%d), want 502", rec.Code, rec.Body.Len())
	}
	if totalCalls.Load() == 0 {
		t.Fatalf("expected at least 1 FetchChunk call")
	}
	if got := noDeadlineCount.Load(); got != 0 {
		t.Fatalf("M4 violation: %d/%d window FetchChunk calls lacked a deadline!", got, totalCalls.Load())
	}
}

// M5: NB #11 — Non-Range full GET while an active Range reader holds a ref on a <=32 MiB sparse file
// MUST reuse the sparse file and promote WITHOUT triggering a duplicate full-file download (whole == 0)!
func TestWave2M5PinnedRangeNB11ZeroDuplicateFullDownload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		numChunks = 24 // 12 MiB
		totalSize = numChunks * chunkSize
	)
	payload := makePatternBytes(totalSize)
	dl := &fakeChunkDownloader{data: payload}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:m5_pinned_nb11",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	path := "/files/" + asset.FileID + ".webm"

	// 1. Reader 1 requests bytes=0-1 and pauses inside Write (holding activeRef on backing!).
	w1 := &pausingRecorder{
		header:     make(http.Header),
		firstWrite: make(chan struct{}),
		unblock:    make(chan struct{}),
	}
	r1Done := make(chan struct{})
	go func() {
		defer close(r1Done)
		req1 := httptest.NewRequest(http.MethodGet, path, nil)
		req1.Header.Set("Range", "bytes=0-1")
		mgr.ServeHTTP(w1, req1)
	}()
	<-w1.firstWrite
	mgr.WaitBackground()

	// 2. While Reader 1 is STILL paused, issue a non-Range full GET -> MUST complete remaining chunks
	// and promote WITHOUT calling DownloadToWriterAt (whole == 0)!
	recFull := httptest.NewRecorder()
	mgr.ServeHTTP(recFull, httptest.NewRequest(http.MethodGet, path, nil))
	if recFull.Code != http.StatusOK || !bytes.Equal(recFull.Body.Bytes(), payload) {
		t.Fatalf("non-Range full GET while Range pinned = (%d, len=%d), want (200, %d)", recFull.Code, recFull.Body.Len(), totalSize)
	}
	if gotWhole := dl.writerAtCalls.Load(); gotWhole != 0 {
		t.Fatalf("M5 violation: duplicate full-file download called %d times (want 0)", gotWhole)
	}
	if gotChunks := dl.chunkCalls.Load(); gotChunks != numChunks {
		t.Fatalf("M5 violation: chunkCalls = %d, want exactly %d", gotChunks, numChunks)
	}

	// Release paused Reader 1 -> MUST complete uncorrupted and clean up .sparse/!
	close(w1.unblock)
	<-r1Done
	if w1.status != http.StatusPartialContent || !bytes.Equal(w1.buf.Bytes(), payload[:2]) {
		t.Fatalf("pinned reader 1 corrupted: status=%d bytes=%x", w1.status, w1.buf.Bytes())
	}
	mgr.WaitBackground()

	row, _, _ := st.GetMediaAssetByFileID(ctx, asset.FileID)
	if row.Status != store.MediaStatusCached || row.SizeBytes != totalSize {
		t.Fatalf("expected single promoted cached row, got status=%q size=%d", row.Status, row.SizeBytes)
	}
	if gotSparse := mgr.sparseCache.TotalDiskBytes(); gotSparse != 0 {
		t.Fatalf("sparse TotalDiskBytes after promotion & reader close = %d, want 0", gotSparse)
	}
}

// M6: Cancelling serviceCtx before releasing final reader on a completed <=32 MiB sparse file
// MUST NOT leave an untracked orphan file at finalPath; and a failed MarkMediaCached after os.Rename
// MUST remove the untracked orphan file!
func TestWave2M6ShutdownNoOrphanPromotedFile(t *testing.T) {
	t.Parallel()

	const (
		chunkSize = 512 * 1024
		totalSize = 4 * chunkSize // 2 MiB
	)
	payload := makePatternBytes(totalSize)

	t.Run("cancel_before_reader_release_aborts_promotion", func(t *testing.T) {
		t.Parallel()
		w1 := &pausingRecorder{
			header:     make(http.Header),
			firstWrite: make(chan struct{}),
			unblock:    make(chan struct{}),
		}
		var chunksDone atomic.Int32
		allFourFetched := make(chan struct{})
		var fourOnce sync.Once
		dl := &fakeChunkDownloader{
			data: payload,
			onChunk: func(cCtx context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
				if offset > 0 {
					// Hold P2 chunks 1..3 until Reader 1 is paused on first Write holding activeRef on backing!
					select {
					case <-w1.firstWrite:
					case <-cCtx.Done():
						return nil, cCtx.Err()
					}
				}
				out := make([]byte, expectedLen)
				copy(out, payload[offset:offset+expectedLen])
				if chunksDone.Add(1) == 4 {
					fourOnce.Do(func() { close(allFourFetched) })
				}
				return out, nil
			},
		}
		mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}

		dir := t.TempDir()
		dbPath := filepath.Join(dir, "telegram.db")
		st, err := store.Open(context.Background(), dbPath)
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		defer func() { _ = st.Close() }()

		svcCtx, cancel := context.WithCancel(context.Background())
		mediaDir := filepath.Join(dir, "media")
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

		_, asset, err := mgr.Register(context.Background(), RegisterInput{
			SourceKey: "tg:doc:m6_shutdown",
			Kind:      model.MediaTypeVideo,
			MIMEType:  "video/webm",
			Ext:       "webm",
			SizeBytes: totalSize,
		})
		if err != nil {
			cancel()
			t.Fatalf("Register: %v", err)
		}

		// Reader holds ref on first Write while P2 completes all 4 chunks.
		r1Done := make(chan struct{})
		go func() {
			defer close(r1Done)
			req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
			req.Header.Set("Range", "bytes=0-1")
			mgr.ServeHTTP(w1, req)
		}()
		<-w1.firstWrite
		<-allFourFetched
		mgr.WaitBackground()

		// Normal account shutdown sequence: cancel serviceCtx -> release reader -> Close()!
		cancel()
		close(w1.unblock)
		<-r1Done
		mgr.Close()

		finalPath := filepath.Join(mediaDir, asset.FileID+".webm")
		if _, statErr := os.Stat(finalPath); !os.IsNotExist(statErr) {
			t.Fatalf("M6 violation: untracked orphan file leaked at %s after shutdown!", finalPath)
		}
		row, _, _ := st.GetMediaAssetByFileID(context.Background(), asset.FileID)
		if row.Status != store.MediaStatusPending || row.LocalPath != "" {
			t.Fatalf("M6 violation: row = (status=%q path=%q), want (pending, empty)", row.Status, row.LocalPath)
		}
		if total, _ := st.TotalCachedMediaBytes(context.Background()); total != 0 {
			t.Fatalf("M6 violation: quota=%d, want 0", total)
		}
	})

	t.Run("mark_cached_failure_after_rename_removes_orphan", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		st, err := store.Open(context.Background(), filepath.Join(dir, "telegram.db"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		mediaDir := filepath.Join(dir, "media")
		mgr, err := NewManager(Options{
			ServiceCtx: context.Background(),
			Store:      st,
			MediaDir:   mediaDir,
			QuotaBytes: 64 << 20,
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("NewManager: %v", err)
		}
		defer mgr.Close()

		_, asset, err := mgr.Register(context.Background(), RegisterInput{
			SourceKey: "tg:doc:m6_dbfail",
			Kind:      model.MediaTypeVideo,
			MIMEType:  "video/webm",
			Ext:       "webm",
			SizeBytes: 16,
		})
		if err != nil {
			_ = st.Close()
			t.Fatalf("Register: %v", err)
		}

		tmpPath := filepath.Join(mediaDir, ".tmp-promote-test")
		if err := os.WriteFile(tmpPath, []byte("0123456789abcdef"), 0o600); err != nil {
			_ = st.Close()
			t.Fatalf("WriteFile: %v", err)
		}
		// Close store so MarkMediaCached fails AFTER os.Rename succeeds!
		_ = st.Close()

		if _, pErr := mgr.promoteSparseFile(context.Background(), asset, tmpPath, 16, "deadbeef", "video/webm"); pErr == nil {
			t.Fatalf("expected promoteSparseFile error on closed store")
		}
		finalPath := filepath.Join(mediaDir, asset.FileID+".webm")
		if _, statErr := os.Stat(finalPath); !os.IsNotExist(statErr) {
			t.Fatalf("M6 violation: orphan file leaked at %s after MarkMediaCached failure!", finalPath)
		}
	})
}

// M7: >32 MiB voice CAF remux MUST write ZERO files to TMPDIR during remux, OpenLocal, and HTTP Range serving!
func TestWave2M7LargeVoiceCAFZeroTempDiskUsage(t *testing.T) {
	// Not parallel because we isolate TMPDIR via t.Setenv.
	ctx := context.Background()
	isolatedTmp := t.TempDir()
	t.Setenv("TMPDIR", isolatedTmp)

	const (
		numPages           = 680
		pktsPerPage        = 50
		pktLen             = 1008
		preSkip     uint16 = 312
	)
	pkt := make([]byte, pktLen)
	pkt[0] = 0x48
	var segs [][]byte
	var lac []byte
	for i := 0; i < pktsPerPage; i++ {
		segs = append(segs, pkt[:255], pkt[255:510], pkt[510:765], pkt[765:])
		lac = append(lac, 255, 255, 255, 243)
	}
	var oggBuf bytes.Buffer
	oggBuf.Grow(35 << 20)
	head := buildOpusHeadPacket(1, preSkip)
	tags := buildOpusTagsPacket()
	oggBuf.Write(buildTestOggPage(0x02, 0, 1, 0, [][]byte{head}, []byte{byte(len(head))}))
	oggBuf.Write(buildTestOggPage(0x00, 0, 1, 1, [][]byte{tags}, []byte{byte(len(tags))}))
	for pg := 0; pg < numPages; pg++ {
		ht := byte(0x00)
		if pg == numPages-1 {
			ht = 0x04
		}
		oggBuf.Write(buildTestOggPage(ht, int64(pg+1)*pktsPerPage*960, 1, uint32(pg+2), segs, lac))
	}
	largeOgg := oggBuf.Bytes()

	var maxTmpFilesDuringRemux atomic.Int32
	dl := &fakeChunkDownloader{
		data: largeOgg,
		onChunk: func(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			if entries, rErr := os.ReadDir(isolatedTmp); rErr == nil {
				if n := int32(len(entries)); n > maxTmpFilesDuringRemux.Load() {
					maxTmpFilesDuringRemux.Store(n)
				}
			}
			end := min(offset+expectedLen, int64(len(largeOgg)))
			out := make([]byte, end-offset)
			copy(out, largeOgg[offset:end])
			return out, nil
		},
	}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: MTProtoDownloadPartSize}
	mgr, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

	_, _, err := mgr.Register(ctx, RegisterInput{
		SourceKey:    "tg:doc:m7_large_caf",
		SessionID:    "10001",
		MsgID:        7700,
		Kind:         model.MediaTypeVoice,
		TGFileID:     7700,
		TGAccessHash: 77001,
		MIMEType:     "audio/ogg",
		Ext:          "ogg",
		SizeBytes:    int64(len(largeOgg)),
	})
	if err != nil {
		t.Fatalf("Register ogg: %v", err)
	}
	_, cafAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey:    "tg:doc:m7_large_caf:caf",
		SessionID:    "10001",
		MsgID:        7700,
		Kind:         "voice_caf",
		TGFileID:     7700,
		TGAccessHash: 77001,
		MIMEType:     "audio/x-caf",
		Ext:          "caf",
		SizeBytes:    0,
	})
	if err != nil {
		t.Fatalf("Register caf: %v", err)
	}

	// 1. OpenLocal -> check TMPDIR BEFORE closing rc!
	rc, ct, err := mgr.OpenLocal(ctx, cafAsset.FileID+".caf")
	if err != nil {
		t.Fatalf("OpenLocal large caf: %v", err)
	}
	if ct != "audio/x-caf" {
		t.Fatalf("OpenLocal ct = %q, want audio/x-caf", ct)
	}
	if entries, _ := os.ReadDir(isolatedTmp); len(entries) != 0 {
		_ = rc.Close()
		t.Fatalf("M7 violation: OpenLocal created %d temp files in TMPDIR before close: %v", len(entries), entries)
	}
	hdr := make([]byte, 32)
	if _, err := io.ReadFull(rc, hdr); err != nil {
		_ = rc.Close()
		t.Fatalf("ReadFull CAF header: %v", err)
	}
	if string(hdr[:4]) != "caff" || string(hdr[8:12]) != "desc" || string(hdr[28:32]) != "opus" {
		_ = rc.Close()
		t.Fatalf("invalid CAF header: %x", hdr)
	}
	_ = rc.Close()

	// 2. HTTP Range bytes=0-31 and bytes=524288-524319 -> exact CAF bytes, 0 temp files in TMPDIR!
	for _, rSpec := range []struct {
		rng     string
		wantLen int
	}{
		{"bytes=0-31", 32},
		{"bytes=524288-524319", 32},
	} {
		req := httptest.NewRequest(http.MethodGet, "/files/"+cafAsset.FileID+".caf", nil)
		req.Header.Set("Range", rSpec.rng)
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent || rec.Body.Len() != rSpec.wantLen {
			t.Fatalf("CAF Range %s = (%d, len=%d), want (206, %d)", rSpec.rng, rec.Code, rec.Body.Len(), rSpec.wantLen)
		}
		if lm := rec.Header().Get("Last-Modified"); lm != "" {
			t.Fatalf("CAF Range %s emitted Last-Modified=%q, want empty", rSpec.rng, lm)
		}
		if entries, _ := os.ReadDir(isolatedTmp); len(entries) != 0 {
			t.Fatalf("M7 violation: HTTP Range %s left %d files in TMPDIR", rSpec.rng, len(entries))
		}
	}
	if maxTmpFilesDuringRemux.Load() != 0 {
		t.Fatalf("M7 violation: observed %d temp files in TMPDIR during remux!", maxTmpFilesDuringRemux.Load())
	}
}

// R2 M2: While an exclusive promotion is paused inside onPromote, its .sparse file MUST remain
// counted in totalSparseBytes so a 3rd file NEVER pushes live .sparse/ payload past maxDiskBytes!
func TestWave2R2M2HardCapDuringExclusivePromotion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		capBytes  = 4 << 20 // 4 MiB
		size80    = 80 << 20
		size2     = 2 << 20
		size40    = 40 << 20
	)
	var f1Four atomic.Int32
	f1FourDone := make(chan struct{})
	var f1Once sync.Once
	dl := &fakeChunkDownloader{
		onChunk: func(_ context.Context, asset store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			if asset.SourceKey == "tg:doc:r2_m2_f1" && offset < 4*chunkSize && f1Four.Add(1) == 4 {
				f1Once.Do(func() { close(f1FourDone) })
			}
			return bytes.Repeat([]byte{0x5a}, int(expectedLen)), nil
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
		CleanSparseOnStart: true,
		QuotaBytes:         64 << 20,
		CacheThreshold:     CacheThresholdBytes,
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

	_, f1, _ := mgr.Register(ctx, RegisterInput{SourceKey: "tg:doc:r2_m2_f1", Kind: model.MediaTypeVideo, MIMEType: "video/webm", Ext: "webm", SizeBytes: size80})
	_, f2, _ := mgr.Register(ctx, RegisterInput{SourceKey: "tg:doc:r2_m2_f2", Kind: model.MediaTypeVideo, MIMEType: "video/webm", Ext: "webm", SizeBytes: size2})
	_, f3, _ := mgr.Register(ctx, RegisterInput{SourceKey: "tg:doc:r2_m2_f3", Kind: model.MediaTypeVideo, MIMEType: "video/webm", Ext: "webm", SizeBytes: size40})

	// 1. File 1 (80 MiB): pause bytes=0-1 at Write, let P2 commit 2 MiB to .sparse/.
	w1 := &pausingRecorder{header: make(http.Header), firstWrite: make(chan struct{}), unblock: make(chan struct{})}
	r1Done := make(chan struct{})
	go func() {
		defer close(r1Done)
		req := httptest.NewRequest(http.MethodGet, "/files/"+f1.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-1")
		mgr.ServeHTTP(w1, req)
	}()
	<-w1.firstWrite
	<-f1FourDone
	mgr.WaitBackground()

	// 2. Wrap onPromote to pause File 2 (2 MiB) right before moving out of .sparse/!
	origPromote := mgr.sparseCache.onPromote
	promoteEntered := make(chan struct{})
	releasePromote := make(chan struct{})
	var pOnce sync.Once
	mgr.sparseCache.onPromote = func(pCtx context.Context, asset store.MediaAssetRecord, tempPath string, sizeBytes int64, shaHex, contentType string) (string, error) {
		if asset.FileID == f2.FileID {
			pOnce.Do(func() { close(promoteEntered) })
			<-releasePromote
		}
		return origPromote(pCtx, asset, tempPath, sizeBytes, shaHex, contentType)
	}

	r2Done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/files/"+f2.FileID+".webm", nil)
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", size2-1))
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		r2Done <- rec
	}()
	<-promoteEntered

	// 3. While File 1 pins 2 MiB AND File 2 is paused inside onPromote (still 2 MiB in .sparse/),
	// request File 3 (40 MiB) bytes=0-1 -> live .sparse/ payload MUST NOT exceed 4 MiB!
	req3 := httptest.NewRequest(http.MethodGet, "/files/"+f3.FileID+".webm", nil)
	req3.Header.Set("Range", "bytes=0-1")
	rec3 := httptest.NewRecorder()
	mgr.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusPartialContent || !bytes.Equal(rec3.Body.Bytes(), []byte{0x5a, 0x5a}) {
		t.Fatalf("file 3 bytes=0-1 = (%d, %x)", rec3.Code, rec3.Body.Bytes())
	}

	sparseDir := filepath.Join(mgr.MediaDir(), ".sparse")
	if got := mgr.sparseCache.TotalDiskBytes(); got > capBytes {
		t.Fatalf("R2 M2 violation: TotalDiskBytes=%d exceeds cap=%d while f2 promoting", got, capBytes)
	}
	if actual := countNonZeroBytesInDir(t, sparseDir); actual > capBytes {
		t.Fatalf("R2 M2 violation: actual .sparse non-zero payload=%d exceeds cap=%d while f2 promoting", actual, capBytes)
	}

	close(releasePromote)
	rec2 := <-r2Done
	if rec2.Code != http.StatusPartialContent || rec2.Body.Len() != size2 {
		t.Fatalf("file 2 = (%d, len=%d)", rec2.Code, rec2.Body.Len())
	}
	close(w1.unblock)
	<-r1Done
	mgr.WaitBackground()

	row2, _, _ := st.GetMediaAssetByFileID(ctx, f2.FileID)
	if row2.Status != store.MediaStatusCached {
		t.Fatalf("file 2 status = %q, want cached", row2.Status)
	}
	if !bytes.Equal(w1.buf.Bytes(), []byte{0x5a, 0x5a}) {
		t.Fatalf("file 1 reader corrupted: %x", w1.buf.Bytes())
	}
}

// R2 M8: Concurrent Clean("temp_files", 0) while a sparse file is actively promoting MUST NOT unlink
// its source .sparse file before os.Rename!
func TestWave2R2M8CleanTempFilesPreservesPromotingSparseFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		totalSize = 2 << 20
	)
	payload := bytes.Repeat([]byte{0x6b}, totalSize)
	dl := &fakeChunkDownloader{data: payload}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtf, mtf)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:r2_m8_clean_promote",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	origPromote := mgr.sparseCache.onPromote
	promoteEntered := make(chan struct{})
	releasePromote := make(chan struct{})
	var pOnce sync.Once
	mgr.sparseCache.onPromote = func(pCtx context.Context, a store.MediaAssetRecord, tempPath string, sizeBytes int64, shaHex, contentType string) (string, error) {
		if a.FileID == asset.FileID {
			pOnce.Do(func() { close(promoteEntered) })
			<-releasePromote
		}
		return origPromote(pCtx, a, tempPath, sizeBytes, shaHex, contentType)
	}

	reqDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-")
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		reqDone <- rec
	}()
	<-promoteEntered

	// Run Clean("temp_files", 0) right while sparse file is in onPromote!
	stats, err := mgr.Clean(ctx, "temp_files", 0)
	if err != nil {
		close(releasePromote)
		<-reqDone
		t.Fatalf("Clean(temp_files): %v", err)
	}
	if stats.RemovedFiles != 0 || stats.FreedBytes != 0 {
		close(releasePromote)
		<-reqDone
		t.Fatalf("R2 M8 violation: Clean(temp_files) removed promoting sparse file: %+v", stats)
	}

	close(releasePromote)
	rec := <-reqDone
	if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("Range bytes=0- = (%d, len=%d)", rec.Code, rec.Body.Len())
	}
	mgr.WaitBackground()

	row, _, _ := st.GetMediaAssetByFileID(ctx, asset.FileID)
	if row.Status != store.MediaStatusCached || row.LocalPath == "" {
		t.Fatalf("R2 M8 violation: promotion failed after Clean(temp_files): status=%q path=%q", row.Status, row.LocalPath)
	}
}

// R2 M6: Concurrent sparse promotion + full GET on the same fileID where the first writer's
// MarkMediaCached fails MUST NOT delete the second writer's renamed file!
func TestWave2R2M6ConcurrentWinnerProtectedByCommitLock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		totalSize = 2 << 20
	)
	payload := bytes.Repeat([]byte{0x7c}, totalSize)
	dlEntered := make(chan struct{})
	dlRelease := make(chan struct{})
	var dlOnce sync.Once
	dl := &fakeChunkDownloader{
		data: payload,
		onWriterAt: func(_ context.Context, _ store.MediaAssetRecord, w io.WriterAt) (int64, error) {
			dlOnce.Do(func() { close(dlEntered) })
			<-dlRelease
			n, err := w.WriteAt(payload, 0)
			return int64(n), err
		},
	}
	mtf := &MTProtoFetcher{Downloader: dl, PartSize: chunkSize}

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	// Inject a SQLite BEFORE UPDATE trigger that fails ONLY the very first cached transition (timestamp = 1001)!
	if _, err := st.DB().ExecContext(ctx, `
		CREATE TRIGGER fail_first_cache BEFORE UPDATE ON media_assets
		WHEN NEW.status = 'cached' AND NEW.last_accessed_at = 1001
		BEGIN
			SELECT RAISE(ABORT, 'injected first writer MarkMediaCached failure');
		END;
	`); err != nil {
		_ = st.Close()
		t.Fatalf("create trigger: %v", err)
	}

	var nowSeq atomic.Int64
	firstMarkHit := make(chan struct{})
	var firstOnce sync.Once
	svcCtx, cancel := context.WithCancel(ctx)
	mgr, err := NewManager(Options{
		ServiceCtx:         svcCtx,
		Store:              st,
		MediaDir:           filepath.Join(dir, "media"),
		CleanSparseOnStart: true,
		QuotaBytes:         64 << 20,
		PartSize:           chunkSize,
		Fetcher:            mtf,
		StreamFetcher:      mtf,
		Now: func() time.Time {
			// Register uses 1st call (ms=1000). Next call during writer #1 commit gets ms=1001 (trigger fails!).
			// Hold briefly after signaling firstMarkHit so writer #2 races into commitFileToCache while writer #1
			// is about to fail MarkMediaCached and clean up -> commit lock MUST serialize them!
			n := nowSeq.Add(1)
			if n == 2 {
				firstOnce.Do(func() { close(firstMarkHit) })
				time.Sleep(50 * time.Millisecond)
			}
			return time.UnixMilli(999 + n)
		},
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
		SourceKey: "tg:doc:r2_m6_winner",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	path := "/files/" + asset.FileID + ".webm"

	// 1. Start full GET first so it enters DownloadToWriterAt (no active sparse file yet) and blocks.
	fullDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		fullDone <- rec
	}()
	<-dlEntered

	// 2. Start Range bytes=0- concurrently so sparse promotion races and hits the failing first MarkMediaCached (ms=1001)!
	rangeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Range", "bytes=0-")
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		rangeDone <- rec
	}()

	<-firstMarkHit
	// Release full GET while writer #1 is failing/cleaning up -> commit lock MUST serialize them!
	close(dlRelease)

	recRange := <-rangeDone
	recFull := <-fullDone
	mgr.WaitBackground()

	if recRange.Code != http.StatusPartialContent || !bytes.Equal(recRange.Body.Bytes(), payload) {
		t.Fatalf("Range bytes=0- = (%d, len=%d)", recRange.Code, recRange.Body.Len())
	}
	if recFull.Code != http.StatusOK || !bytes.Equal(recFull.Body.Bytes(), payload) {
		t.Fatalf("R2 M6 violation: winning full GET = (%d, len=%d, body=%q), want (200, %d)", recFull.Code, recFull.Body.Len(), recFull.Body.String(), totalSize)
	}
	row, _, _ := st.GetMediaAssetByFileID(ctx, asset.FileID)
	if row.Status != store.MediaStatusCached || row.LocalPath == "" {
		t.Fatalf("R2 M6 violation: row = (status=%q path=%q), want cached", row.Status, row.LocalPath)
	}
	diskData, rErr := os.ReadFile(row.LocalPath)
	if rErr != nil || !bytes.Equal(diskData, payload) {
		t.Fatalf("R2 M6 violation: winning cached file unreadable/corrupt: err=%v len=%d", rErr, len(diskData))
	}
	if total, _ := st.TotalCachedMediaBytes(ctx); total != totalSize {
		t.Fatalf("R2 M6 violation: quota=%d, want %d", total, totalSize)
	}
}

// R2 M5: Under cap pressure (80 MiB pinned reader holds 2 MiB of a 12 MiB cap) + 12 MiB WebM
// paused on bytes=0-1 + concurrent non-Range full GET -> MUST complete with whole == 0 and .sparse/ <= 12 MiB!
func TestWave2R2M5CapPressureAndPinnedNB11ZeroWhole(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		chunkSize = 512 * 1024
		capBytes  = 12 << 20
		size80    = 80 << 20
		numChunks = 24
		size12    = numChunks * chunkSize
	)
	payload12 := makePatternBytes(size12)
	for i := range payload12 {
		if payload12[i] == 0 {
			payload12[i] = 1
		}
	}

	var f1Four atomic.Int32
	f1FourDone := make(chan struct{})
	var f1Once sync.Once
	var f2ChunkCalls atomic.Int64
	var f2WholeCalls atomic.Int64

	dl := &fakeChunkDownloader{
		onChunk: func(_ context.Context, asset store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
			if asset.SourceKey == "tg:doc:r2_m5_80m" {
				if offset < 4*chunkSize && f1Four.Add(1) == 4 {
					f1Once.Do(func() { close(f1FourDone) })
				}
				return bytes.Repeat([]byte{0x5a}, int(expectedLen)), nil
			}
			f2ChunkCalls.Add(1)
			out := make([]byte, expectedLen)
			copy(out, payload12[offset:offset+expectedLen])
			return out, nil
		},
		onWriterAt: func(_ context.Context, asset store.MediaAssetRecord, w io.WriterAt) (int64, error) {
			if asset.SourceKey == "tg:doc:r2_m5_12m" {
				f2WholeCalls.Add(1)
			}
			n, err := w.WriteAt(payload12, 0)
			return int64(n), err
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
		CleanSparseOnStart: true,
		QuotaBytes:         64 << 20,
		CacheThreshold:     CacheThresholdBytes,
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

	_, f1, _ := mgr.Register(ctx, RegisterInput{SourceKey: "tg:doc:r2_m5_80m", Kind: model.MediaTypeVideo, MIMEType: "video/webm", Ext: "webm", SizeBytes: size80})
	_, f2, _ := mgr.Register(ctx, RegisterInput{SourceKey: "tg:doc:r2_m5_12m", Kind: model.MediaTypeVideo, MIMEType: "video/webm", Ext: "webm", SizeBytes: size12})

	// 1. Pin 2 MiB in .sparse/ with File 1 (80 MiB).
	w1 := &pausingRecorder{header: make(http.Header), firstWrite: make(chan struct{}), unblock: make(chan struct{})}
	r1Done := make(chan struct{})
	go func() {
		defer close(r1Done)
		req := httptest.NewRequest(http.MethodGet, "/files/"+f1.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-1")
		mgr.ServeHTTP(w1, req)
	}()
	<-w1.firstWrite
	<-f1FourDone
	mgr.WaitBackground()

	// 2. Pin File 2 (12 MiB) on bytes=0-1.
	w2 := &pausingRecorder{header: make(http.Header), firstWrite: make(chan struct{}), unblock: make(chan struct{})}
	r2Done := make(chan struct{})
	go func() {
		defer close(r2Done)
		req := httptest.NewRequest(http.MethodGet, "/files/"+f2.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-1")
		mgr.ServeHTTP(w2, req)
	}()
	<-w2.firstWrite
	mgr.WaitBackground()

	// 3. Issue non-Range full GET on File 2 under 12 MiB cap pressure -> MUST return 200 with whole == 0
	// and live .sparse/ payload <= 12 MiB!
	recFull := httptest.NewRecorder()
	mgr.ServeHTTP(recFull, httptest.NewRequest(http.MethodGet, "/files/"+f2.FileID+".webm", nil))
	if recFull.Code != http.StatusOK || !bytes.Equal(recFull.Body.Bytes(), payload12) {
		t.Fatalf("R2 M5 full GET = (%d, len=%d), want (200, %d)", recFull.Code, recFull.Body.Len(), size12)
	}
	if got := f2WholeCalls.Load(); got != 0 {
		t.Fatalf("R2 M5 violation: duplicate whole-file download called %d times, want 0", got)
	}
	if got := f2ChunkCalls.Load(); got != numChunks {
		t.Fatalf("R2 M5 violation: chunk calls = %d, want exactly %d", got, numChunks)
	}
	sparseDir := filepath.Join(mgr.MediaDir(), ".sparse")
	if got := mgr.sparseCache.TotalDiskBytes(); got > capBytes {
		t.Fatalf("R2 M5 violation: TotalDiskBytes=%d exceeds cap=%d", got, capBytes)
	}
	if actual := countNonZeroBytesInDir(t, sparseDir); actual > capBytes {
		t.Fatalf("R2 M5 violation: actual .sparse payload=%d exceeds cap=%d", actual, capBytes)
	}

	close(w2.unblock)
	<-r2Done
	close(w1.unblock)
	<-r1Done
	mgr.WaitBackground()

	if !bytes.Equal(w2.buf.Bytes(), payload12[:2]) {
		t.Fatalf("f2 paused reader corrupted: %x", w2.buf.Bytes())
	}
	if !bytes.Equal(w1.buf.Bytes(), []byte{0x5a, 0x5a}) {
		t.Fatalf("f1 paused reader corrupted: %x", w1.buf.Bytes())
	}
	row2, _, _ := st.GetMediaAssetByFileID(ctx, f2.FileID)
	if row2.Status != store.MediaStatusCached || row2.SizeBytes != size12 {
		t.Fatalf("f2 row = (status=%q size=%d), want (cached, %d)", row2.Status, row2.SizeBytes, size12)
	}
}
