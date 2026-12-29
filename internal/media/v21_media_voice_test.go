package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// --- §3.1 buildInputFileLocation photo thumb test ---

func TestBuildInputFileLocationPhotoMediumThumbKindThumb(t *testing.T) {
	loc, err := buildInputFileLocation(store.MediaAssetRecord{
		FileID:        "file_photo_thumb_x",
		SourceKey:     "tg:photo:556677:x",
		Kind:          "thumb",
		TGFileID:      556677,
		TGAccessHash:  443322,
		FileReference: []byte("ref-x"),
		ThumbSize:     "x",
	})
	if err != nil {
		t.Fatalf("buildInputFileLocation(photo thumb): %v", err)
	}
	pLoc, ok := loc.(*tg.InputPhotoFileLocation)
	if !ok {
		t.Fatalf("expected *tg.InputPhotoFileLocation for Kind=thumb + tg:photo:*, got %T", loc)
	}
	if pLoc.ID != 556677 || pLoc.AccessHash != 443322 || pLoc.ThumbSize != "x" || !bytes.Equal(pLoc.FileReference, []byte("ref-x")) {
		t.Fatalf("unexpected InputPhotoFileLocation: %+v", pLoc)
	}
}

// --- §3.3 file_reference refresh persistence wrapper test ---

func TestWrapFileRefRefreshPersistsAndSwallowsStoreError(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	docMain, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_ref_doc",
		SourceKey:     "tg:doc:8811",
		Kind:          "voice",
		TGFileID:      8811,
		TGAccessHash:  101,
		FileReference: []byte("stale-ref"),
	})
	if err != nil {
		t.Fatalf("Upsert docMain: %v", err)
	}
	docCaf, err := st.UpsertMediaAsset(ctx, store.MediaAssetRecord{
		FileID:        "file_ref_caf",
		SourceKey:     "tg:doc:8811:caf",
		Kind:          "voice_caf",
		TGFileID:      8811,
		TGAccessHash:  101,
		FileReference: []byte("stale-ref"),
	})
	if err != nil {
		t.Fatalf("Upsert docCaf: %v", err)
	}

	// 1. Successful refresh updates both docMain and sibling docCaf.
	freshLoc := &tg.InputDocumentFileLocation{
		ID:            8811,
		AccessHash:    909,
		FileReference: []byte("fresh-ref-909"),
	}
	wrapped := wrapFileRefRefresh(
		func(context.Context) (tg.InputFileLocationClass, error) {
			return freshLoc, nil
		},
		docMain,
		func(rCtx context.Context, asset store.MediaAssetRecord, newRef []byte, newHash int64) error {
			return st.UpdateMediaFileReference(rCtx, asset.FileID, asset.TGFileID, newRef, newHash)
		},
	)
	gotLoc, err := wrapped(ctx)
	if err != nil || gotLoc != freshLoc {
		t.Fatalf("wrapped refresh = (%v, %v), want (%v, nil)", gotLoc, err, freshLoc)
	}
	reloadedMain, _, _ := st.GetMediaAssetByFileID(ctx, docMain.FileID)
	reloadedCaf, _, _ := st.GetMediaAssetByFileID(ctx, docCaf.FileID)
	if !bytes.Equal(reloadedMain.FileReference, []byte("fresh-ref-909")) || reloadedMain.TGAccessHash != 909 {
		t.Fatalf("docMain not updated: %+v", reloadedMain)
	}
	if !bytes.Equal(reloadedCaf.FileReference, []byte("fresh-ref-909")) || reloadedCaf.TGAccessHash != 909 {
		t.Fatalf("sibling docCaf not healed: %+v", reloadedCaf)
	}

	// 2. Store write error MUST NOT fail the active download refresh.
	wrappedErr := wrapFileRefRefresh(
		func(context.Context) (tg.InputFileLocationClass, error) {
			return &tg.InputPhotoFileLocation{ID: 55, AccessHash: 66, FileReference: []byte("new-photo-ref")}, nil
		},
		store.MediaAssetRecord{FileID: "file_p", TGFileID: 55},
		func(context.Context, store.MediaAssetRecord, []byte, int64) error {
			return errors.New("sqlite busy")
		},
	)
	if loc2, err := wrappedErr(ctx); err != nil || loc2 == nil {
		t.Fatalf("refresh failed on store error: loc=%v err=%v", loc2, err)
	}
}

// --- §3.3 Graded Disk Caching (<=1 MiB, 1-32 MiB bounded bg cache, >32 MiB stream-only) ---

func TestGradedDiskCachingTiersAndBoundedBGConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. <= 1 MiB video/GIF and voice MUST cache to disk first on Range requests.
	smallGIF := bytes.Repeat([]byte("G"), 256<<10) // 256 KiB <= 1 MiB
	smallVoice := bytes.Repeat([]byte("V"), 64<<10)
	fetcher := &stubFetcher{
		payloads: map[string][]byte{
			"small_gif":   smallGIF,
			"small_voice": smallVoice,
		},
	}
	streamer := &stubStreamFetcher{payload: smallGIF}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, fetcher, streamer)

	_, gifAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:3001",
		Kind:      model.MediaTypeVideo,
		BotFileID: "small_gif",
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: int64(len(smallGIF)),
	})
	if err != nil {
		t.Fatalf("Register small GIF: %v", err)
	}
	_, voiceAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:3002",
		Kind:      model.MediaTypeVoice,
		BotFileID: "small_voice",
		MIMEType:  "audio/ogg",
		Ext:       "ogg",
		SizeBytes: int64(len(smallVoice)),
	})
	if err != nil {
		t.Fatalf("Register voice: %v", err)
	}

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/files/"+gifAsset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-1023")
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent || rec.Body.Len() != 1024 {
			t.Fatalf("small GIF Range #%d = (%d, len=%d)", i, rec.Code, rec.Body.Len())
		}
	}
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodGet, "/files/"+voiceAsset.FileID+".ogg", nil)
		req.Header.Set("Range", "bytes=0-1023")
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent || rec.Body.Len() != 1024 {
			t.Fatalf("voice Range #%d = (%d, len=%d)", i, rec.Code, rec.Body.Len())
		}
	}
	if streamer.calls.Load() != 0 {
		t.Fatalf("<=1 MiB GIF and voice MUST NOT use StreamFetcher, got %d calls", streamer.calls.Load())
	}
	if fetcher.calls.Load() != 2 {
		t.Fatalf("expected exactly 2 Fetch calls (1 GIF + 1 voice), got %d", fetcher.calls.Load())
	}
	if total, _ := st.TotalCachedMediaBytes(ctx); total != int64(len(smallGIF)+len(smallVoice)) {
		t.Fatalf("cached bytes = %d, want %d", total, len(smallGIF)+len(smallVoice))
	}

	// 2. > 32 MiB video is stream-only (NEVER calls Fetch, 0 disk usage).
	largeSize := CacheThresholdBytes + (1 << 20) // 33 MiB
	largeStreamer := &patternStreamFetcher{totalSize: largeSize}
	largeFetcher := &stubFetcher{payloads: map[string][]byte{}}
	largeMgr, largeSt, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, largeFetcher, largeStreamer)

	_, hugeAsset, err := largeMgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:3003",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: largeSize,
	})
	if err != nil {
		t.Fatalf("Register huge video: %v", err)
	}
	reqHuge := httptest.NewRequest(http.MethodGet, "/files/"+hugeAsset.FileID+".mp4", nil)
	reqHuge.Header.Set("Range", "bytes=0-4095")
	recHuge := httptest.NewRecorder()
	largeMgr.ServeHTTP(recHuge, reqHuge)
	largeMgr.WaitBackground()
	if recHuge.Code != http.StatusPartialContent || recHuge.Body.Len() != 4096 {
		t.Fatalf(">32 MiB Range = (%d, len=%d)", recHuge.Code, recHuge.Body.Len())
	}
	if largeFetcher.calls.Load() != 0 {
		t.Fatalf(">32 MiB video MUST NOT trigger background disk cache, got %d Fetch calls", largeFetcher.calls.Load())
	}
	if total, _ := largeSt.TotalCachedMediaBytes(ctx); total != 0 {
		t.Fatalf(">32 MiB video wrote %d bytes to disk cache, want 0", total)
	}

	// 3. Mid-tier (1-32 MiB) Range requests serve via sparse cache WITHOUT triggering competing Fetcher.Fetch,
	// and promote cleanly to permanent cache once all chunks complete.
	const twoMiB = 2 << 20
	medData := bytes.Repeat([]byte("M"), twoMiB)
	bgFetcher := &stubFetcher{payloads: map[string][]byte{}}
	bgStreamer := &stubStreamFetcher{payload: medData}
	bgMgr, bgSt, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, bgFetcher, bgStreamer)

	for i := 0; i < 4; i++ {
		_, a, rErr := bgMgr.Register(ctx, RegisterInput{
			SourceKey: "tg:doc:400" + strconv.Itoa(i),
			Kind:      model.MediaTypeVideo,
			MIMEType:  "video/webm",
			Ext:       "webm",
			SizeBytes: twoMiB,
		})
		if rErr != nil {
			t.Fatalf("Register med video %d: %v", i, rErr)
		}
		req := httptest.NewRequest(http.MethodGet, "/files/"+a.FileID+".webm", nil)
		req.Header.Set("Range", "bytes=0-1023")
		rec := httptest.NewRecorder()
		bgMgr.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("med video %d Range = %d, want 206", i, rec.Code)
		}
	}

	bgMgr.WaitBackground()
	if bgFetcher.calls.Load() != 0 {
		t.Fatalf("mid-tier Range MUST NOT trigger competing Fetcher.Fetch, got %d calls", bgFetcher.calls.Load())
	}
	if total, _ := bgSt.TotalCachedMediaBytes(ctx); total != 4*twoMiB {
		t.Fatalf("expected all 4 videos promoted via sparse cache (%d bytes), got %d", 4*twoMiB, total)
	}
}

// --- Sparse Cache Reuse, Idle TTL Expiry, Clean, and Concurrent Chunk Coalescing ---

func TestSparseCacheReuseTTLCleanAndConcurrentCoalescing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const partSize = 64 * 1024 // 64 KiB chunks for fast deterministic testing
	const fileSize = 6 * partSize
	payload := make([]byte, fileSize)
	for i := range payload {
		payload[i] = byte((i*31 + 7) % 251)
	}

	var openCalls atomic.Int32
	streamer := &callbackStreamFetcher{
		fn: func(_ context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
			openCalls.Add(1)
			end := min(offset+length, int64(len(payload)))
			return io.NopCloser(bytes.NewReader(payload[offset:end])), int64(len(payload)), "video/webm", nil
		},
	}

	dir := t.TempDir()
	st, err := store.Open(ctx, filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	svcCtx, cancel := context.WithCancel(ctx)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex

	// Set CacheThreshold = 1024 so this 384 KiB file takes the pure >threshold sparse path.
	mgr, err := NewManager(Options{
		ServiceCtx:         svcCtx,
		Store:              st,
		MediaDir:           filepath.Join(dir, "media"),
		CacheThreshold:     1024,
		PartSize:           partSize,
		MaxSparseDiskBytes: 6 * partSize,
		SparseIdleTTL:      3 * time.Minute,
		Fetcher:            &stubFetcher{},
		StreamFetcher:      streamer,
		Now: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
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
		SourceKey: "tg:doc:5001",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/webm",
		Ext:       "webm",
		SizeBytes: fileSize,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	// 1. Multi-chunk Range spanning chunks 0..3 serves exact bytes.
	req1 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
	req1.Header.Set("Range", "bytes=1000-249999")
	rec1 := httptest.NewRecorder()
	mgr.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPartialContent || !bytes.Equal(rec1.Body.Bytes(), payload[1000:250000]) {
		t.Fatalf("multi-part Range = (%d, len=%d)", rec1.Code, rec1.Body.Len())
	}
	mgr.WaitBackground()
	callsAfterFirst := openCalls.Load()

	// 2. Subsequent sub-range reads inside chunks 0..3 MUST hit sparse file with ZERO upstream calls!
	for _, r := range []string{"bytes=0-100", "bytes=70000-140000", "bytes=200000-262143"} {
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
		req.Header.Set("Range", r)
		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("cached sub-range %s = %d", r, rec.Code)
		}
	}
	if openCalls.Load() != callsAfterFirst {
		t.Fatalf("expected 0 extra upstream calls on cached sparse chunks, %d -> %d", callsAfterFirst, openCalls.Load())
	}

	// 3. Advance clock past 3m idle TTL and sweep -> sparse file is reaped and next Range refetches!
	nowMu.Lock()
	now = now.Add(3*time.Minute + time.Second)
	nowMu.Unlock()
	mgr.sparseCache.sweepIdle(3 * time.Minute)
	if mgr.sparseCache.TotalDiskBytes() != 0 {
		t.Fatalf("sparse TotalDiskBytes after TTL sweep = %d, want 0", mgr.sparseCache.TotalDiskBytes())
	}

	reqExpired := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
	reqExpired.Header.Set("Range", "bytes=0-100")
	recExpired := httptest.NewRecorder()
	mgr.ServeHTTP(recExpired, reqExpired)
	if recExpired.Code != http.StatusPartialContent || !bytes.Equal(recExpired.Body.Bytes(), payload[:101]) {
		t.Fatalf("post-TTL Range = %d", recExpired.Code)
	}
	mgr.WaitBackground()
	if openCalls.Load() <= callsAfterFirst {
		t.Fatalf("expected upstream refetch after 3m TTL expiry, openCalls=%d", openCalls.Load())
	}

	// 4. Clean("media_cache", 0) removes idle sparse files.
	if _, err := mgr.Clean(ctx, "media_cache", 0); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if mgr.sparseCache.TotalDiskBytes() != 0 {
		t.Fatalf("sparse TotalDiskBytes after Clean = %d, want 0", mgr.sparseCache.TotalDiskBytes())
	}

	// 5. Concurrent single-chunk misses coalesce into 1 fetch for chunk 0!
	sfBlock := make(chan struct{})
	sfStarted := make(chan struct{})
	var sfOnce sync.Once
	var chunk0Calls atomic.Int32
	mgr.SetStreamFetcher(&callbackStreamFetcher{
		fn: func(_ context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
			if offset == 0 {
				chunk0Calls.Add(1)
				sfOnce.Do(func() { close(sfStarted) })
				<-sfBlock
			}
			end := min(offset+length, int64(len(payload)))
			return io.NopCloser(bytes.NewReader(payload[offset:end])), int64(len(payload)), "video/webm", nil
		},
	})
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".webm", nil)
			req.Header.Set("Range", "bytes=0-1023")
			rec := httptest.NewRecorder()
			mgr.ServeHTTP(rec, req)
			if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), payload[:1024]) {
				t.Errorf("concurrent single-part Range failed: code=%d len=%d", rec.Code, rec.Body.Len())
			}
		}()
	}
	<-sfStarted
	close(sfBlock)
	wg.Wait()
	if chunk0Calls.Load() != 1 {
		t.Fatalf("concurrent chunk 0 misses made %d upstream calls, want 1", chunk0Calls.Load())
	}
}

// --- §3.4 Pure-Go Ogg/Opus -> CAF/Opus Muxer Tests ---

func buildTestOggPage(headerType byte, granulePos int64, serial, seq uint32, segments [][]byte, lacing []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("OggS")
	buf.WriteByte(0) // version
	buf.WriteByte(headerType)
	var tmp8 [8]byte
	binary.LittleEndian.PutUint64(tmp8[:], uint64(granulePos))
	buf.Write(tmp8[:])
	var tmp4 [4]byte
	binary.LittleEndian.PutUint32(tmp4[:], serial)
	buf.Write(tmp4[:])
	binary.LittleEndian.PutUint32(tmp4[:], seq)
	buf.Write(tmp4[:])
	binary.LittleEndian.PutUint32(tmp4[:], 0) // CRC (synthetic test)
	buf.Write(tmp4[:])
	buf.WriteByte(byte(len(lacing)))
	buf.Write(lacing)
	for _, s := range segments {
		buf.Write(s)
	}
	return buf.Bytes()
}

func buildOpusHeadPacket(channels uint8, preSkip uint16) []byte {
	pkt := make([]byte, 19)
	copy(pkt[0:8], "OpusHead")
	pkt[8] = 1 // version
	pkt[9] = channels
	binary.LittleEndian.PutUint16(pkt[10:12], preSkip)
	binary.LittleEndian.PutUint32(pkt[12:16], 48000)
	binary.LittleEndian.PutUint16(pkt[16:18], 0)
	pkt[18] = 0
	return pkt
}

func buildOpusTagsPacket() []byte {
	var buf bytes.Buffer
	buf.WriteString("OpusTags")
	var l [4]byte
	binary.LittleEndian.PutUint32(l[:], 4)
	buf.Write(l[:])
	buf.WriteString("test")
	binary.LittleEndian.PutUint32(l[:], 0)
	buf.Write(l[:])
	return buf.Bytes()
}

func buildSyntheticOggOpus(channels uint8, preSkip uint16, packets [][]byte, finalGranule int64, splitLargeSpanning bool) []byte {
	var out bytes.Buffer
	head := buildOpusHeadPacket(channels, preSkip)
	tags := buildOpusTagsPacket()
	out.Write(buildTestOggPage(0x02, 0, 1, 0, [][]byte{head}, []byte{byte(len(head))}))
	out.Write(buildTestOggPage(0x00, 0, 1, 1, [][]byte{tags}, []byte{byte(len(tags))}))

	seq := uint32(2)
	if !splitLargeSpanning {
		var segs [][]byte
		var lac []byte
		for _, p := range packets {
			rem := p
			for len(rem) >= 255 {
				segs = append(segs, rem[:255])
				lac = append(lac, 255)
				rem = rem[255:]
			}
			segs = append(segs, rem)
			lac = append(lac, byte(len(rem)))
		}
		out.Write(buildTestOggPage(0x04, finalGranule, 1, seq, segs, lac))
		return out.Bytes()
	}

	// Emit each packet on its own page(s); any packet > 255 bytes intentionally spans across two Ogg pages!
	for i, p := range packets {
		isLast := i == len(packets)-1
		if len(p) > 255 {
			// Page A: first 255 bytes with lacing = 255 (unfinished packet), granule = -1.
			out.Write(buildTestOggPage(0x00, -1, 1, seq, [][]byte{p[:255]}, []byte{255}))
			seq++
			// Page B: continuation (headerType |= 0x01) with remaining bytes.
			rem := p[255:]
			var segs [][]byte
			var lac []byte
			for len(rem) >= 255 {
				segs = append(segs, rem[:255])
				lac = append(lac, 255)
				rem = rem[255:]
			}
			segs = append(segs, rem)
			lac = append(lac, byte(len(rem)))
			ht := byte(0x01)
			g := int64(-1)
			if isLast {
				ht |= 0x04
				g = finalGranule
			}
			out.Write(buildTestOggPage(ht, g, 1, seq, segs, lac))
			seq++
		} else {
			ht := byte(0x00)
			g := int64(-1)
			if isLast {
				ht |= 0x04
				g = finalGranule
			}
			out.Write(buildTestOggPage(ht, g, 1, seq, [][]byte{p}, []byte{byte(len(p))}))
			seq++
		}
	}
	return out.Bytes()
}

type parsedCAF struct {
	sampleRate       float64
	formatID         string
	bytesPerPacket   uint32
	framesPerPacket  uint32
	channels         uint32
	channelLayoutTag uint32
	numPackets       int64
	validFrames      int64
	primingFrames    int32
	remainderFrames  int32
	paktVarInts      []uint64
	dataPayload      []byte
}

func parseCAFForTest(t *testing.T, b []byte) parsedCAF {
	t.Helper()
	if len(b) < 8 || string(b[:4]) != "caff" {
		t.Fatalf("invalid CAF magic: %q", b[:min(4, len(b))])
	}
	if ver := binary.BigEndian.Uint16(b[4:6]); ver != 1 {
		t.Fatalf("CAF version = %d, want 1", ver)
	}
	if flags := binary.BigEndian.Uint16(b[6:8]); flags != 0 {
		t.Fatalf("CAF flags = %d, want 0", flags)
	}
	var res parsedCAF
	pos := 8
	for pos < len(b) {
		if pos+12 > len(b) {
			t.Fatalf("truncated chunk header at %d", pos)
		}
		ctype := string(b[pos : pos+4])
		csize := int(binary.BigEndian.Uint64(b[pos+4 : pos+12]))
		pos += 12
		if pos+csize > len(b) {
			t.Fatalf("truncated chunk %s body: need %d have %d", ctype, csize, len(b)-pos)
		}
		body := b[pos : pos+csize]
		pos += csize
		switch ctype {
		case "desc":
			if len(body) != 32 {
				t.Fatalf("desc len = %d, want 32", len(body))
			}
			res.sampleRate = math.Float64frombits(binary.BigEndian.Uint64(body[0:8]))
			res.formatID = string(body[8:12])
			res.bytesPerPacket = binary.BigEndian.Uint32(body[16:20])
			res.framesPerPacket = binary.BigEndian.Uint32(body[20:24])
			res.channels = binary.BigEndian.Uint32(body[24:28])
		case "chan":
			if len(body) != 12 {
				t.Fatalf("chan len = %d, want 12", len(body))
			}
			res.channelLayoutTag = binary.BigEndian.Uint32(body[0:4])
		case "pakt":
			if len(body) < 24 {
				t.Fatalf("pakt len = %d, want >= 24", len(body))
			}
			res.numPackets = int64(binary.BigEndian.Uint64(body[0:8]))
			res.validFrames = int64(binary.BigEndian.Uint64(body[8:16]))
			res.primingFrames = int32(binary.BigEndian.Uint32(body[16:20]))
			res.remainderFrames = int32(binary.BigEndian.Uint32(body[20:24]))
			vpos := 24
			for vpos < len(body) {
				var v uint64
				for {
					if vpos >= len(body) {
						t.Fatal("truncated CAF varint in pakt")
					}
					by := body[vpos]
					vpos++
					v = (v << 7) | uint64(by&0x7F)
					if (by & 0x80) == 0 {
						break
					}
				}
				res.paktVarInts = append(res.paktVarInts, v)
			}
		case "data":
			if len(body) < 4 {
				t.Fatalf("data len = %d, want >= 4", len(body))
			}
			if edit := binary.BigEndian.Uint32(body[0:4]); edit != 0 {
				t.Fatalf("data editCount = %d, want 0", edit)
			}
			res.dataPayload = append([]byte(nil), body[4:]...)
		}
	}
	return res
}

func TestOggOpusToCAF20ms60msSpanningAndPreSkipRemainder(t *testing.T) {
	// 1. 20ms Opus frames (TOC config=11? Wait: config=9 is SILK WB 20ms -> 0x48; config=31 is CELT FB 20ms -> 0xF8).
	// 3 packets * 960 = 2880 total encoded frames, preSkip = 312, granule = 2880 -> valid = 2568, remainder = 0.
	p20a := append([]byte{0x48}, bytes.Repeat([]byte{0x11}, 40)...)
	p20b := append([]byte{0x48}, bytes.Repeat([]byte{0x22}, 55)...)
	p20c := append([]byte{0x48}, bytes.Repeat([]byte{0x33}, 140)...) // > 127 bytes -> 2-byte CAF VLQ!
	ogg20 := buildSyntheticOggOpus(1, 312, [][]byte{p20a, p20b, p20c}, 2880, false)

	caf20, err := OggOpusToCAF(ogg20)
	if err != nil {
		t.Fatalf("OggOpusToCAF(20ms): %v", err)
	}
	parsed20 := parseCAFForTest(t, caf20)
	if parsed20.sampleRate != 48000 || parsed20.formatID != "opus" || parsed20.bytesPerPacket != 0 ||
		parsed20.framesPerPacket != 960 || parsed20.channels != 1 || parsed20.channelLayoutTag != cafChannelLayoutMono {
		t.Fatalf("20ms CAF desc/chan mismatch: %+v", parsed20)
	}
	if parsed20.numPackets != 3 || parsed20.primingFrames != 312 || parsed20.validFrames != 2568 || parsed20.remainderFrames != 0 {
		t.Fatalf("20ms CAF pakt counts mismatch: %+v", parsed20)
	}
	if len(parsed20.paktVarInts) != 3 || parsed20.paktVarInts[0] != 41 || parsed20.paktVarInts[1] != 56 || parsed20.paktVarInts[2] != 141 {
		t.Fatalf("20ms CAF pakt VLQ sizes = %v, want [41 56 141]", parsed20.paktVarInts)
	}
	wantData20 := bytes.Join([][]byte{p20a, p20b, p20c}, nil)
	if !bytes.Equal(parsed20.dataPayload, wantData20) {
		t.Fatalf("20ms CAF data payload mismatch")
	}

	// 2. 60ms Opus frames (TOC config=11 = SILK WB 60ms -> (11<<3)|0 = 0x58), Stereo,
	// 2 packets * 2880 = 5760 encoded frames, preSkip = 312, granule = 5000 -> valid = 4688, remainder = 760!
	p60a := append([]byte{0x58 | 0x04}, bytes.Repeat([]byte{0xAA}, 90)...)
	p60b := append([]byte{0x58 | 0x04}, bytes.Repeat([]byte{0xBB}, 95)...)
	ogg60 := buildSyntheticOggOpus(2, 312, [][]byte{p60a, p60b}, 5000, false)

	caf60, err := OggOpusToCAF(ogg60)
	if err != nil {
		t.Fatalf("OggOpusToCAF(60ms): %v", err)
	}
	parsed60 := parseCAFForTest(t, caf60)
	if parsed60.framesPerPacket != 2880 || parsed60.channels != 2 || parsed60.channelLayoutTag != cafChannelLayoutStereo {
		t.Fatalf("60ms CAF desc/chan mismatch: %+v", parsed60)
	}
	if parsed60.numPackets != 2 || parsed60.primingFrames != 312 || parsed60.validFrames != 4688 || parsed60.remainderFrames != 760 {
		t.Fatalf("60ms CAF pakt counts mismatch: %+v", parsed60)
	}

	// 3. Multi-page spanning packet (lacing = 255 continuation across 2 Ogg pages, payload = 600 bytes).
	pSpan := append([]byte{0xF8}, bytes.Repeat([]byte{0x77}, 599)...) // 600 bytes total, 20ms CELT FB
	pTail := append([]byte{0xF8}, bytes.Repeat([]byte{0x88}, 30)...)
	oggSpan := buildSyntheticOggOpus(1, 312, [][]byte{pSpan, pTail}, 1800, true)

	cafSpan, err := OggOpusToCAF(oggSpan)
	if err != nil {
		t.Fatalf("OggOpusToCAF(spanning): %v", err)
	}
	parsedSpan := parseCAFForTest(t, cafSpan)
	if parsedSpan.numPackets != 2 || parsedSpan.framesPerPacket != 960 || parsedSpan.primingFrames != 312 ||
		parsedSpan.validFrames != 1488 || parsedSpan.remainderFrames != 120 {
		t.Fatalf("spanning CAF pakt mismatch: %+v", parsedSpan)
	}
	if len(parsedSpan.paktVarInts) != 2 || parsedSpan.paktVarInts[0] != 600 || parsedSpan.paktVarInts[1] != 31 {
		t.Fatalf("spanning CAF VLQ sizes = %v, want [600 31]", parsedSpan.paktVarInts)
	}
	if !bytes.Equal(parsedSpan.dataPayload, append(append([]byte(nil), pSpan...), pTail...)) {
		t.Fatalf("spanning packet payload corrupted")
	}

	// 4. Mixed durations (20ms + 60ms) -> mFramesPerPacket == 0 and dual-varint (byteSize, frameCount) entries.
	oggMixed := buildSyntheticOggOpus(1, 312, [][]byte{p20a, p60a}, 3840, false)
	cafMixed, err := OggOpusToCAF(oggMixed)
	if err != nil {
		t.Fatalf("OggOpusToCAF(mixed): %v", err)
	}
	parsedMixed := parseCAFForTest(t, cafMixed)
	if parsedMixed.framesPerPacket != 0 || parsedMixed.numPackets != 2 {
		t.Fatalf("mixed CAF desc/pakt = %+v", parsedMixed)
	}
	wantMixedVarInts := []uint64{uint64(len(p20a)), 960, uint64(len(p60a)), 2880}
	if len(parsedMixed.paktVarInts) != len(wantMixedVarInts) {
		t.Fatalf("mixed pakt varints = %v, want %v", parsedMixed.paktVarInts, wantMixedVarInts)
	}
	for i, wv := range wantMixedVarInts {
		if parsedMixed.paktVarInts[i] != wv {
			t.Fatalf("mixed pakt varint[%d] = %d, want %d", i, parsedMixed.paktVarInts[i], wv)
		}
	}

	// 5. On macOS, verify Apple CoreAudio's own afinfo parses both 20ms and 60ms CAF containers cleanly.
	if runtime.GOOS == "darwin" {
		if _, statErr := os.Stat("/usr/bin/afinfo"); statErr == nil {
			for _, tc := range []struct {
				name string
				data []byte
			}{
				{"20ms", caf20},
				{"60ms", caf60},
				{"spanning", cafSpan},
				{"mixed", cafMixed},
			} {
				p := filepath.Join(t.TempDir(), tc.name+".caf")
				if err := os.WriteFile(p, tc.data, 0o600); err != nil {
					t.Fatalf("write %s caf: %v", tc.name, err)
				}
				out, err := exec.Command("/usr/bin/afinfo", p).CombinedOutput()
				if err != nil {
					t.Fatalf("afinfo rejected %s CAF: %v\n%s", tc.name, err, string(out))
				}
				t.Logf("afinfo(%s):\n%s", tc.name, string(out))
			}
		}
	}
}

// --- §3.4 Constraint C-5: Lazy CAF Mux + Post-Eviction Re-download uses Source Ogg Record ---

func TestVoiceCAFLazyMuxAndPostEvictionRedownloadC5(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	p1 := append([]byte{0x48}, bytes.Repeat([]byte{0x5A}, 60)...)
	p2 := append([]byte{0x48}, bytes.Repeat([]byte{0x6B}, 60)...)
	oggBytes := buildSyntheticOggOpus(1, 312, [][]byte{p1, p2}, 1920, false)
	wantCAF, err := OggOpusToCAF(oggBytes)
	if err != nil {
		t.Fatalf("OggOpusToCAF: %v", err)
	}
	if len(wantCAF) == len(oggBytes) {
		t.Fatalf("test requires distinct Ogg (%d) and CAF (%d) byte lengths", len(oggBytes), len(wantCAF))
	}

	var fetchCalls atomic.Int32
	var fetchedSourceKeys []string
	var fetchedExpectedSizes []int64
	var mu sync.Mutex

	// Strictly enforce size check like real MTProtoFetcher + Manager truncation guard!
	fetcher := &callbackFetcher{
		fn: func(_ context.Context, asset store.MediaAssetRecord) (FetchResult, error) {
			fetchCalls.Add(1)
			mu.Lock()
			fetchedSourceKeys = append(fetchedSourceKeys, asset.SourceKey)
			fetchedExpectedSizes = append(fetchedExpectedSizes, asset.SizeBytes)
			mu.Unlock()
			if asset.SourceKey != "tg:doc:9001" {
				return FetchResult{}, errors.New("C-5 violation: fetched derived CAF key directly: " + asset.SourceKey)
			}
			return FetchResult{
				Body:        io.NopCloser(bytes.NewReader(oggBytes)),
				SizeBytes:   asset.SizeBytes, // Manager checks written == fetched.SizeBytes!
				ContentType: "audio/ogg",
			}, nil
		},
	}

	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, fetcher, nil)

	// Register original Ogg voice asset + separate derived CAF asset (SizeBytes: 0).
	_, oggAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey:     "tg:doc:9001",
		SessionID:     "10001",
		MsgID:         501,
		Kind:          model.MediaTypeVoice,
		TGFileID:      9001,
		TGAccessHash:  4455,
		FileReference: []byte("ref-voice"),
		MIMEType:      "audio/ogg",
		Ext:           "ogg",
		SizeBytes:     int64(len(oggBytes)),
	})
	if err != nil {
		t.Fatalf("Register ogg: %v", err)
	}
	cafRef, cafAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey:     "tg:doc:9001:caf",
		SessionID:     "10001",
		MsgID:         501,
		Kind:          "voice_caf",
		TGFileID:      9001,
		TGAccessHash:  4455,
		FileReference: []byte("ref-voice"),
		MIMEType:      "audio/x-caf",
		Ext:           "caf",
		SizeBytes:     0,
	})
	if err != nil {
		t.Fatalf("Register caf: %v", err)
	}

	// 1. First request to CAF fileID -> fetches Ogg via tg:doc:9001, remuxes to CAF, caches CAF (updating CAF size_bytes!).
	cafPath := "/files/" + cafAsset.FileID + ".caf"
	if cafRef != "media://"+cafAsset.FileID+".caf" {
		t.Fatalf("unexpected cafRef %q", cafRef)
	}
	rec1 := httptest.NewRecorder()
	mgr.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, cafPath, nil))
	if rec1.Code != http.StatusOK || rec1.Header().Get("Content-Type") != "audio/x-caf" {
		t.Fatalf("CAF GET #1 = (%d, ct=%q, body=%q)", rec1.Code, rec1.Header().Get("Content-Type"), rec1.Body.String())
	}
	if !bytes.Equal(rec1.Body.Bytes(), wantCAF) {
		t.Fatalf("CAF GET #1 bytes mismatch (got %d, want %d)", rec1.Body.Len(), len(wantCAF))
	}

	// Verify MarkMediaCached updated CAF row's size_bytes to len(wantCAF) while Ogg row still has len(oggBytes).
	cafRow, _, _ := st.GetMediaAssetByFileID(ctx, cafAsset.FileID)
	oggRow, _, _ := st.GetMediaAssetByFileID(ctx, oggAsset.FileID)
	if cafRow.SizeBytes != int64(len(wantCAF)) || oggRow.SizeBytes != int64(len(oggBytes)) {
		t.Fatalf("row sizes mismatch: caf=%d (want %d), ogg=%d (want %d)", cafRow.SizeBytes, len(wantCAF), oggRow.SizeBytes, len(oggBytes))
	}

	// 2. Evict BOTH Ogg and CAF from disk cache!
	if _, err := mgr.Clean(ctx, "media_cache", 0); err != nil {
		t.Fatalf("Clean(media_cache): %v", err)
	}
	evictedCaf, _, _ := st.GetMediaAssetByFileID(ctx, cafAsset.FileID)
	if evictedCaf.Status != store.MediaStatusEvicted || evictedCaf.SizeBytes != int64(len(wantCAF)) {
		t.Fatalf("expected evicted CAF row retaining CAF size_bytes=%d, got status=%q size=%d", len(wantCAF), evictedCaf.Status, evictedCaf.SizeBytes)
	}

	// 3. Request CAF AGAIN after eviction -> MUST fetch via tg:doc:9001 with original Ogg size_bytes (NOT CAF size_bytes)!
	req2 := httptest.NewRequest(http.MethodGet, cafPath, nil)
	req2.Header.Set("Range", "bytes=0-31")
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), wantCAF[:32]) {
		t.Fatalf("post-eviction CAF Range GET #2 = (%d, len=%d, body=%q)", rec2.Code, rec2.Body.Len(), rec2.Body.String())
	}

	if fetchCalls.Load() != 2 {
		t.Fatalf("expected 2 Ogg fetches (initial + post-eviction), got %d", fetchCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	for i, sz := range fetchedExpectedSizes {
		if fetchedSourceKeys[i] != "tg:doc:9001" || sz != int64(len(oggBytes)) {
			t.Fatalf("fetch #%d used (key=%q, size=%d), want (tg:doc:9001, %d)", i, fetchedSourceKeys[i], sz, len(oggBytes))
		}
	}
}

// --- test helpers ---

type callbackFetcher struct {
	fn func(ctx context.Context, asset store.MediaAssetRecord) (FetchResult, error)
}

func (c *callbackFetcher) Fetch(ctx context.Context, asset store.MediaAssetRecord) (FetchResult, error) {
	return c.fn(ctx, asset)
}

type callbackStreamFetcher struct {
	fn func(ctx context.Context, asset store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error)
}

func (c *callbackStreamFetcher) OpenStream(ctx context.Context, asset store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
	return c.fn(ctx, asset, offset, length)
}

type patternStreamFetcher struct {
	totalSize int64
	calls     atomic.Int32
}

func (p *patternStreamFetcher) OpenStream(_ context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
	p.calls.Add(1)
	if length < 0 || offset+length > p.totalSize {
		length = p.totalSize - offset
	}
	buf := make([]byte, length)
	for i := range buf {
		buf[i] = byte((offset + int64(i)) % 251)
	}
	return io.NopCloser(bytes.NewReader(buf)), p.totalSize, "video/mp4", nil
}

// --- M3: >32 MiB Ogg voice note CAF streaming remux (with real MTProtoFetcher) ---

type chunkedBytesDownloader struct {
	data     []byte
	partSize int64
	calls    atomic.Int32
}

func (d *chunkedBytesDownloader) DownloadChunk(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
	d.calls.Add(1)
	if offset < 0 || offset >= int64(len(d.data)) {
		return nil, io.EOF
	}
	end := int64(len(d.data))
	if expectedLen > 0 && offset+expectedLen < end {
		end = offset + expectedLen
	}
	out := make([]byte, end-offset)
	copy(out, d.data[offset:end])
	return out, nil
}

func (d *chunkedBytesDownloader) DownloadToWriterAt(_ context.Context, _ store.MediaAssetRecord, w io.WriterAt) (int64, error) {
	d.calls.Add(1)
	n, err := w.WriteAt(d.data, 0)
	return int64(n), err
}

func TestLargeVoiceOver32MiBCAFRangeAndPostCleanM3(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// 1. Verify OggOpusStreamToCAFFile is byte-identical to OggOpusToCAF on a spanning stream.
	pSpan := append([]byte{0xF8}, bytes.Repeat([]byte{0x77}, 599)...)
	pTail := append([]byte{0xF8}, bytes.Repeat([]byte{0x88}, 30)...)
	smallOgg := buildSyntheticOggOpus(1, 312, [][]byte{pSpan, pTail}, 1800, true)
	wantSmallCAF, err := OggOpusToCAF(smallOgg)
	if err != nil {
		t.Fatalf("OggOpusToCAF: %v", err)
	}
	tmpCheck, err := os.CreateTemp(t.TempDir(), "check-*.caf")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	gotSize, inBytes, err := OggOpusStreamToCAFFile(bytes.NewReader(smallOgg), t.TempDir(), tmpCheck)
	if err != nil {
		_ = tmpCheck.Close()
		t.Fatalf("OggOpusStreamToCAFFile: %v", err)
	}
	gotSmallCAF, _ := io.ReadAll(tmpCheck)
	_ = tmpCheck.Close()
	if gotSize != int64(len(wantSmallCAF)) || inBytes != int64(len(smallOgg)) || !bytes.Equal(gotSmallCAF, wantSmallCAF) {
		t.Fatalf("stream remux mismatch: gotSize=%d wantSize=%d inBytes=%d wantIn=%d", gotSize, len(wantSmallCAF), inBytes, len(smallOgg))
	}

	// 2. Exact Codex M3 repro: 680 audio pages × 50 padded 20ms silent Opus packets (1,008 bytes each),
	// pre-skip 312 -> ~34.4 MiB (> 32 MiB CacheThresholdBytes), served via real MTProtoFetcher!
	const (
		numPages           = 680
		pktsPerPage        = 50
		pktLen             = 1008 // 3*255 + 243 -> 4 lacing bytes per packet (50*4 = 200 <= 255 segs/page)
		preSkip     uint16 = 312
	)
	// Valid padded 20ms Opus packet (TOC 0x48 = SILK WB 20ms mono, 1 frame).
	pkt := make([]byte, pktLen)
	pkt[0] = 0x48
	pkt[1] = 0x00

	// Build a single audio page template (lacing = 50 * [255, 255, 255, 243] = 200 segments).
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
		granule := int64(pg+1) * pktsPerPage * 960
		oggBuf.Write(buildTestOggPage(ht, granule, 1, uint32(pg+2), segs, lac))
	}
	largeOgg := oggBuf.Bytes()
	if int64(len(largeOgg)) <= CacheThresholdBytes {
		t.Fatalf("synthetic large Ogg = %d bytes, want > %d", len(largeOgg), CacheThresholdBytes)
	}

	dl := &chunkedBytesDownloader{data: largeOgg, partSize: MTProtoDownloadPartSize}
	mtFetcher := &MTProtoFetcher{Downloader: dl, PartSize: MTProtoDownloadPartSize}
	mgr, st, nowPtr := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtFetcher, mtFetcher)

	_, oggAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey:     "tg:doc:9300",
		SessionID:     "10001",
		MsgID:         9300,
		Kind:          model.MediaTypeVoice,
		TGFileID:      9300,
		TGAccessHash:  93001,
		FileReference: []byte("ref-large-voice"),
		MIMEType:      "audio/ogg",
		Ext:           "ogg",
		SizeBytes:     int64(len(largeOgg)),
	})
	if err != nil {
		t.Fatalf("Register large ogg: %v", err)
	}
	_, cafAsset, err := mgr.Register(ctx, RegisterInput{
		SourceKey:     "tg:doc:9300:caf",
		SessionID:     "10001",
		MsgID:         9300,
		Kind:          "voice_caf",
		TGFileID:      9300,
		TGAccessHash:  93001,
		FileReference: []byte("ref-large-voice"),
		MIMEType:      "audio/x-caf",
		Ext:           "caf",
		SizeBytes:     0,
	})
	if err != nil {
		t.Fatalf("Register large caf: %v", err)
	}

	// (a) Original >32 MiB Ogg Range: bytes=0-31 -> 206 with OggS bytes.
	reqOgg := httptest.NewRequest(http.MethodGet, "/files/"+oggAsset.FileID+".ogg", nil)
	reqOgg.Header.Set("Range", "bytes=0-31")
	recOgg := httptest.NewRecorder()
	mgr.ServeHTTP(recOgg, reqOgg)
	if recOgg.Code != http.StatusPartialContent || !bytes.Equal(recOgg.Body.Bytes(), largeOgg[:32]) {
		t.Fatalf("large Ogg Range = (%d, len=%d), want 206 matching OggS header", recOgg.Code, recOgg.Body.Len())
	}

	// (b) Separate CAF fileID Range: bytes=0-31 -> 206 with exact CAF header ("caff", v1, desc, 48kHz opus)!
	reqCaf1 := httptest.NewRequest(http.MethodGet, "/files/"+cafAsset.FileID+".caf", nil)
	reqCaf1.Header.Set("Range", "bytes=0-31")
	recCaf1 := httptest.NewRecorder()
	mgr.ServeHTTP(recCaf1, reqCaf1)
	if recCaf1.Code != http.StatusPartialContent || recCaf1.Header().Get("Content-Type") != "audio/x-caf" {
		t.Fatalf("large CAF Range #1 = (%d, ct=%q, body=%q)", recCaf1.Code, recCaf1.Header().Get("Content-Type"), recCaf1.Body.String())
	}
	hdr32 := recCaf1.Body.Bytes()
	if len(hdr32) != 32 || string(hdr32[:4]) != "caff" || string(hdr32[8:12]) != "desc" || string(hdr32[28:32]) != "opus" {
		t.Fatalf("large CAF Range #1 header bytes invalid: %x", hdr32)
	}
	if cr := recCaf1.Header().Get("Content-Range"); !bytes.HasPrefix([]byte(cr), []byte("bytes 0-31/")) {
		t.Fatalf("large CAF Range #1 Content-Range = %q, want bytes 0-31/<cafSize>", cr)
	}

	// Verify R7 (>32 MiB) zero persistent disk cache invariant!
	if total, _ := st.TotalCachedMediaBytes(ctx); total != 0 {
		t.Fatalf("large >32 MiB voice_caf consumed persistent disk cache quota: %d bytes, want 0", total)
	}

	// (c) R2 M1: Advance clock by 2 seconds between bytes=0-524287 and bytes=524288- continuation.
	// Both responses MUST omit Last-Modified (empty) and report identical CAF total length so
	// Morning host's rangeCache C-1 continuation validation passes across second boundaries!
	reqCont1 := httptest.NewRequest(http.MethodGet, "/files/"+cafAsset.FileID+".caf", nil)
	reqCont1.Header.Set("Range", "bytes=0-524287")
	recCont1 := httptest.NewRecorder()
	mgr.ServeHTTP(recCont1, reqCont1)
	if recCont1.Code != http.StatusPartialContent || recCont1.Body.Len() != 524288 {
		t.Fatalf("R2 M1 bytes=0-524287 = (%d, len=%d)", recCont1.Code, recCont1.Body.Len())
	}
	if lm := recCont1.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("R2 M1 violation: bytes=0-524287 emitted Last-Modified=%q, want empty", lm)
	}
	*nowPtr = nowPtr.Add(2 * time.Second)
	reqCont2 := httptest.NewRequest(http.MethodGet, "/files/"+cafAsset.FileID+".caf", nil)
	reqCont2.Header.Set("Range", "bytes=524288-524319")
	recCont2 := httptest.NewRecorder()
	mgr.ServeHTTP(recCont2, reqCont2)
	if recCont2.Code != http.StatusPartialContent || recCont2.Body.Len() != 32 {
		t.Fatalf("R2 M1 bytes=524288-524319 = (%d, len=%d)", recCont2.Code, recCont2.Body.Len())
	}
	if lm := recCont2.Header().Get("Last-Modified"); lm != "" {
		t.Fatalf("R2 M1 violation: bytes=524288-524319 emitted Last-Modified=%q, want empty", lm)
	}
	cr1 := recCont1.Header().Get("Content-Range")
	cr2 := recCont2.Header().Get("Content-Range")
	_, total1, ok1 := bytes.Cut([]byte(cr1), []byte("/"))
	_, total2, ok2 := bytes.Cut([]byte(cr2), []byte("/"))
	if !ok1 || !ok2 || !bytes.Equal(total1, total2) {
		t.Fatalf("R2 M1 Content-Range total mismatch across second boundary: cr1=%q cr2=%q", cr1, cr2)
	}

	// (d) After Clean("media_cache", 0), a second Range request MUST still return 206 with exact CAF bytes!
	if _, err := mgr.Clean(ctx, "media_cache", 0); err != nil {
		t.Fatalf("Clean: %v", err)
	}
	reqCaf2 := httptest.NewRequest(http.MethodGet, "/files/"+cafAsset.FileID+".caf", nil)
	reqCaf2.Header.Set("Range", "bytes=0-31")
	recCaf2 := httptest.NewRecorder()
	mgr.ServeHTTP(recCaf2, reqCaf2)
	if recCaf2.Code != http.StatusPartialContent || !bytes.Equal(recCaf2.Body.Bytes(), hdr32) {
		t.Fatalf("post-Clean large CAF Range #2 = (%d, len=%d), mismatch with #1", recCaf2.Code, recCaf2.Body.Len())
	}
	if total, _ := st.TotalCachedMediaBytes(ctx); total != 0 {
		t.Fatalf("post-Clean large CAF wrote %d bytes to disk cache, want 0", total)
	}
}

// --- M4: Concurrent multi-part contiguous Range misses share in-flight parts ---

func TestConcurrentMultiPartContiguousRangeSharesInflightM4(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		totalSize = 40 << 20 // 40 MiB (> 32 MiB)
		rangeLen  = 1 << 20  // 1 MiB = 2 × 512 KiB parts (bytes=0-1048575)
	)
	expectedSlice := make([]byte, rangeLen)
	for i := range expectedSlice {
		expectedSlice[i] = byte((i*17 + 3) % 251)
	}

	// 1. Two concurrent GET Range: bytes=0-1048575 share in-flight chunks 0 and 1 (fetched once each!).
	var chunk0Calls, chunk1Calls atomic.Int32
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var enterOnce sync.Once

	streamer := &callbackStreamFetcher{
		fn: func(sCtx context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
			switch offset {
			case 0:
				chunk0Calls.Add(1)
				enterOnce.Do(func() { close(firstEntered) })
				select {
				case <-releaseFirst:
				case <-sCtx.Done():
					return nil, 0, "", sCtx.Err()
				}
			case MTProtoDownloadPartSize:
				chunk1Calls.Add(1)
			}
			buf := make([]byte, length)
			for i := int64(0); i < length; i++ {
				buf[i] = byte(((offset+i)*17 + 3) % 251)
			}
			return io.NopCloser(bytes.NewReader(buf)), totalSize, "video/mp4", nil
		},
	}

	mgr, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, &stubFetcher{}, streamer)
	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:9400",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register 40MiB video: %v", err)
	}

	var (
		rec1 = httptest.NewRecorder()
		rec2 = httptest.NewRecorder()
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-1048575")
		mgr.ServeHTTP(rec1, req)
	}()

	<-firstEntered
	// Launch second concurrent identical multi-part Range request while first is blocked on chunk 0.
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-1048575")
		mgr.ServeHTTP(rec2, req)
	}()

	time.Sleep(40 * time.Millisecond)
	close(releaseFirst)
	wg.Wait()
	mgr.WaitBackground()

	if rec1.Code != http.StatusPartialContent || !bytes.Equal(rec1.Body.Bytes(), expectedSlice) {
		t.Fatalf("req1 = (%d, len=%d), want 206 matching 1 MiB", rec1.Code, rec1.Body.Len())
	}
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), expectedSlice) {
		t.Fatalf("req2 = (%d, len=%d), want 206 matching 1 MiB", rec2.Code, rec2.Body.Len())
	}
	if got0, got1 := chunk0Calls.Load(), chunk1Calls.Load(); got0 != 1 || got1 != 1 {
		t.Fatalf("M4 violation: concurrent bytes=0-1048575 fetched chunk0=%d chunk1=%d, want (1, 1)", got0, got1)
	}

	// 2. Waiter ctx cancel + upstream error wake-up without deadlock.
	mgr.InvalidateFile(asset.FileID)
	errEntered := make(chan struct{})
	errRelease := make(chan struct{})
	var errOnce sync.Once
	mgr.SetStreamFetcher(&callbackStreamFetcher{
		fn: func(_ context.Context, _ store.MediaAssetRecord, _, _ int64) (io.ReadCloser, int64, string, error) {
			errOnce.Do(func() { close(errEntered) })
			<-errRelease
			return nil, 0, "", errors.New("upstream boom")
		},
	})

	recErr1 := httptest.NewRecorder()
	recErr2 := httptest.NewRecorder()
	recCanceled := httptest.NewRecorder()
	waiterCtx, cancelWaiter := context.WithCancel(ctx)
	waiterDone := make(chan struct{})

	var wg2 sync.WaitGroup
	wg2.Add(2)
	go func() {
		defer wg2.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-1048575")
		mgr.ServeHTTP(recErr1, req)
	}()
	<-errEntered
	go func() {
		defer wg2.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-1048575")
		mgr.ServeHTTP(recErr2, req)
	}()
	go func() {
		defer close(waiterDone)
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil).WithContext(waiterCtx)
		req.Header.Set("Range", "bytes=0-1048575")
		mgr.ServeHTTP(recCanceled, req)
	}()

	time.Sleep(40 * time.Millisecond)
	cancelWaiter()
	select {
	case <-waiterDone:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled waiter deadlocked on inflight part")
	}

	close(errRelease)
	wg2.Wait()
	if recErr1.Code != http.StatusBadGateway || recErr2.Code != http.StatusBadGateway {
		t.Fatalf("error propagation = (rec1=%d, rec2=%d), want (502, 502)", recErr1.Code, recErr2.Code)
	}

	// 3. First reader cancel survival (NB #2): with per-chunk service-level context, cancelling reader 1
	// does NOT abort the in-flight chunk needed by reader 2; reader 2 gets 206 in 1 chunk-0 fetch!
	mgr.InvalidateFile(asset.FileID)
	takeoverEntered := make(chan struct{})
	takeoverRelease := make(chan struct{})
	var takeoverOnce sync.Once
	var takeoverChunk0Calls atomic.Int32
	mgr.SetStreamFetcher(&callbackStreamFetcher{
		fn: func(sCtx context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
			if offset == 0 {
				takeoverChunk0Calls.Add(1)
				takeoverOnce.Do(func() { close(takeoverEntered) })
				select {
				case <-takeoverRelease:
				case <-sCtx.Done():
					return nil, 0, "", sCtx.Err()
				}
			}
			buf := make([]byte, length)
			for i := int64(0); i < length; i++ {
				buf[i] = byte(((offset+i)*17 + 3) % 251)
			}
			return io.NopCloser(bytes.NewReader(buf)), totalSize, "video/mp4", nil
		},
	})

	claimerCtx, cancelClaimer := context.WithCancel(ctx)
	recClaimer := httptest.NewRecorder()
	recTakeover := httptest.NewRecorder()
	claimerDone := make(chan struct{})
	var wg3 sync.WaitGroup
	wg3.Add(1)
	go func() {
		defer close(claimerDone)
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil).WithContext(claimerCtx)
		req.Header.Set("Range", "bytes=0-1048575")
		mgr.ServeHTTP(recClaimer, req)
	}()
	<-takeoverEntered
	go func() {
		defer wg3.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-1048575")
		mgr.ServeHTTP(recTakeover, req)
	}()
	time.Sleep(40 * time.Millisecond)
	cancelClaimer()
	<-claimerDone
	close(takeoverRelease)
	wg3.Wait()
	mgr.WaitBackground()

	if recTakeover.Code != http.StatusPartialContent || !bytes.Equal(recTakeover.Body.Bytes(), expectedSlice) {
		t.Fatalf("claimer-cancel survivor = (%d, len=%d), want 206 matching 1 MiB", recTakeover.Code, recTakeover.Body.Len())
	}
	if got := takeoverChunk0Calls.Load(); got != 1 {
		t.Fatalf("NB #2 survivor chunk 0 calls = %d, want 1", got)
	}
}

// --- R2 M2: Real MTProtoFetcher error before first byte returns 502 (NOT empty 206) ---

type failingMTProtoDownloader struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	err     error
}

func (f *failingMTProtoDownloader) DownloadChunk(_ context.Context, _ store.MediaAssetRecord, _ int64, _ int64) ([]byte, error) {
	if f.entered != nil {
		f.once.Do(func() { close(f.entered) })
	}
	if f.release != nil {
		<-f.release
	}
	return nil, f.err
}

func (f *failingMTProtoDownloader) DownloadToWriterAt(_ context.Context, _ store.MediaAssetRecord, _ io.WriterAt) (int64, error) {
	if f.entered != nil {
		f.once.Do(func() { close(f.entered) })
	}
	if f.release != nil {
		<-f.release
	}
	return 0, f.err
}

func TestMTProtoFetcherFirstByteErrorReturns502AndWakesWaitersR2M2(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const totalSize = 40 << 20
	dl := &failingMTProtoDownloader{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		err:     errors.New("mtproto stream failed before first byte"),
	}
	mtFetcher := &MTProtoFetcher{Downloader: dl, PartSize: MTProtoDownloadPartSize}
	mgr, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, mtFetcher, mtFetcher)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:9500",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register 40MiB video: %v", err)
	}

	// 1. Two concurrent Range: bytes=0-524287 requests against real MTProtoFetcher failing before first byte.
	// BOTH MUST receive HTTP 502 (NOT empty 206!) with zero deadlock!
	rec1 := httptest.NewRecorder()
	rec2 := httptest.NewRecorder()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-524287")
		mgr.ServeHTTP(rec1, req)
	}()
	<-dl.entered
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil)
		req.Header.Set("Range", "bytes=0-524287")
		mgr.ServeHTTP(rec2, req)
	}()

	time.Sleep(40 * time.Millisecond)
	close(dl.release)
	wg.Wait()

	if rec1.Code != http.StatusBadGateway {
		t.Fatalf("R2 M2 violation: claimer status = %d (body=%d B), want 502", rec1.Code, rec1.Body.Len())
	}
	if rec2.Code != http.StatusBadGateway {
		t.Fatalf("R2 M2 violation: waiter status = %d (body=%d B), want 502", rec2.Code, rec2.Body.Len())
	}

	// 2. Non-Range GET failing before first byte also returns 502 (NOT empty 200).
	recFull := httptest.NewRecorder()
	mgr.ServeHTTP(recFull, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil))
	if recFull.Code != http.StatusBadGateway {
		t.Fatalf("R2 M2 non-Range status = %d, want 502", recFull.Code)
	}
}

// --- R2 M3: Slow open-ended Range must NEVER block independent distant seek ---

type blockingWriteResponseWriter struct {
	header      http.Header
	status      int
	firstWrite  chan struct{}
	unblock     chan struct{}
	firstOnce   sync.Once
	failOnWrite bool
}

func (b *blockingWriteResponseWriter) Header() http.Header {
	if b.header == nil {
		b.header = make(http.Header)
	}
	return b.header
}

func (b *blockingWriteResponseWriter) WriteHeader(code int) {
	b.status = code
}

func (b *blockingWriteResponseWriter) Write(p []byte) (int, error) {
	b.firstOnce.Do(func() {
		close(b.firstWrite)
		<-b.unblock
	})
	if b.failOnWrite {
		return 0, errors.New("downstream closed")
	}
	return len(p), nil
}

func TestSlowOpenEndedRangeDoesNotBlockDistantSeekR2M3(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		totalSize    = 40 << 20 // 40 MiB = 80 × 512 KiB parts (0..79)
		lastPartOff  = 41418752 // 79 * 524288
		lastPartEnd  = 41943039 // 40 MiB - 1
		lastPartSize = 524288
	)

	streamer := &patternStreamFetcher{totalSize: totalSize}
	mgr, _, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, &stubFetcher{}, streamer)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:9600",
		Kind:      model.MediaTypeVideo,
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: totalSize,
	})
	if err != nil {
		t.Fatalf("Register 40MiB video: %v", err)
	}

	// 1. Client #1 starts open-ended Range: bytes=524288- (parts 1..79) and blocks inside its first downstream Write.
	bw := &blockingWriteResponseWriter{
		firstWrite:  make(chan struct{}),
		unblock:     make(chan struct{}),
		failOnWrite: true,
	}
	c1Ctx, cancelC1 := context.WithCancel(ctx)
	c1Done := make(chan struct{})
	go func() {
		defer close(c1Done)
		req1 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil).WithContext(c1Ctx)
		req1.Header.Set("Range", "bytes=524288-")
		mgr.ServeHTTP(bw, req1)
	}()

	select {
	case <-bw.firstWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("client #1 did not reach first downstream Write")
	}

	// 2. While Client #1 is STILL blocked, Client #2 independently seeks to the final part (part 79).
	// MUST complete immediately with 206 and full 524,288 bytes!
	c2Ctx, cancelC2 := context.WithTimeout(ctx, 2*time.Second)
	defer cancelC2()
	rec2 := httptest.NewRecorder()
	c2Done := make(chan struct{})
	go func() {
		defer close(c2Done)
		req2 := httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".mp4", nil).WithContext(c2Ctx)
		req2.Header.Set("Range", "bytes=41418752-41943039")
		mgr.ServeHTTP(rec2, req2)
	}()

	select {
	case <-c2Done:
	case <-time.After(2 * time.Second):
		cancelC1()
		close(bw.unblock)
		<-c1Done
		t.Fatal("R2 M3 violation: distant seek to part 79 deadlocked/timed out while client #1 blocked on part 1")
	}

	if rec2.Code != http.StatusPartialContent || rec2.Body.Len() != lastPartSize {
		t.Fatalf("distant seek = (%d, len=%d), want (206, %d)", rec2.Code, rec2.Body.Len(), lastPartSize)
	}
	if cr := rec2.Header().Get("Content-Range"); cr != "bytes 41418752-41943039/41943040" {
		t.Fatalf("distant seek Content-Range = %q", cr)
	}
	for i := 0; i < lastPartSize; i++ {
		wantByte := byte((lastPartOff + int64(i)) % 251)
		if rec2.Body.Bytes()[i] != wantByte {
			t.Fatalf("distant seek byte[%d] = %d, want %d", i, rec2.Body.Bytes()[i], wantByte)
		}
	}

	// Release Client #1 and verify clean exit.
	cancelC1()
	close(bw.unblock)
	select {
	case <-c1Done:
	case <-time.After(2 * time.Second):
		t.Fatal("client #1 failed to exit cleanly after unblock")
	}
}

// --- Final Gate S1: Mid-tier (1-32 MiB) video cold stream -> cached disk continuation omits Last-Modified consistently ---

func TestMidTierVideoColdStreamToCachedDiskConsistentHeadersS1(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const fourMiB = 4 << 20
	videoBytes := make([]byte, fourMiB)
	for i := range videoBytes {
		videoBytes[i] = byte((i*13 + 5) % 251)
	}

	streamer := &stubStreamFetcher{payload: videoBytes}
	blockCh := make(chan struct{})
	startedCh := make(chan struct{})
	fetcher := &stubFetcher{
		blockCh:   blockCh,
		startedCh: startedCh,
		payloads: map[string][]byte{
			"vid_4mib_s1": videoBytes,
		},
	}
	mgr, st, _ := openTestMediaManager(t, 64<<20, CacheThresholdBytes, fetcher, streamer)

	_, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey: "tg:doc:9701",
		Kind:      model.MediaTypeVideo,
		BotFileID: "vid_4mib_s1",
		MIMEType:  "video/mp4",
		Ext:       "mp4",
		SizeBytes: fourMiB,
	})
	if err != nil {
		t.Fatalf("Register 4MiB video: %v", err)
	}
	path := "/files/" + asset.FileID + ".mp4"

	// 1. Cold Range bytes=0-524287 served immediately via sparse cache (no competing Fetch).
	req1 := httptest.NewRequest(http.MethodGet, path, nil)
	req1.Header.Set("Range", "bytes=0-524287")
	rec1 := httptest.NewRecorder()
	mgr.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPartialContent || !bytes.Equal(rec1.Body.Bytes(), videoBytes[:524288]) {
		t.Fatalf("cold sparse Range #1 = (%d, len=%d), want (206, 524288)", rec1.Code, rec1.Body.Len())
	}
	if lm1 := rec1.Header().Get("Last-Modified"); lm1 != "" {
		t.Fatalf("cold sparse Range #1 Last-Modified = %q, want empty", lm1)
	}

	// 2. Complete remaining chunks via Range so sparse cache atomically promotes to permanent disk cache!
	reqPromote := httptest.NewRequest(http.MethodGet, path, nil)
	reqPromote.Header.Set("Range", "bytes=524288-4194303")
	recPromote := httptest.NewRecorder()
	mgr.ServeHTTP(recPromote, reqPromote)
	if recPromote.Code != http.StatusPartialContent || !bytes.Equal(recPromote.Body.Bytes(), videoBytes[524288:]) {
		t.Fatalf("promote Range = (%d, len=%d)", recPromote.Code, recPromote.Body.Len())
	}
	mgr.WaitBackground()
	close(blockCh)

	if total, _ := st.TotalCachedMediaBytes(ctx); total != fourMiB {
		t.Fatalf("cached bytes = %d, want %d", total, fourMiB)
	}
	callsAfterPromote := streamer.calls.Load()

	// 3. Continuation Range bytes=524288-1048575 hits promoted cached disk via tryServeCachedFile.
	// Last-Modified MUST remain empty and Content-Range total MUST match #1 (S1)!
	req2 := httptest.NewRequest(http.MethodGet, path, nil)
	req2.Header.Set("Range", "bytes=524288-1048575")
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), videoBytes[524288:1048576]) {
		t.Fatalf("cached disk Range #2 = (%d, len=%d), want (206, 524288)", rec2.Code, rec2.Body.Len())
	}
	if lm2 := rec2.Header().Get("Last-Modified"); lm2 != "" {
		t.Fatalf("S1 violation: cached disk Range #2 emitted Last-Modified=%q (mismatch with cold sparse empty Last-Modified)", lm2)
	}
	if cr1, cr2 := rec1.Header().Get("Content-Range"), rec2.Header().Get("Content-Range"); cr1 != "bytes 0-524287/4194304" || cr2 != "bytes 524288-1048575/4194304" {
		t.Fatalf("Content-Range mismatch: cr1=%q cr2=%q", cr1, cr2)
	}
	if streamer.calls.Load() != callsAfterPromote {
		t.Fatalf("expected 0 extra OpenStream calls once cached on disk, got %d -> %d", callsAfterPromote, streamer.calls.Load())
	}
}
