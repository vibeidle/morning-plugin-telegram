package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/downloader"
	"github.com/gotd/td/telegram/downloader/fileref"
	"github.com/gotd/td/tg"
	"golang.org/x/sync/singleflight"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

const (
	// MTProtoDownloadPartSize is the default MTProto download chunk alignment (512 KiB).
	MTProtoDownloadPartSize int64 = 512 * 1024

	// MaxMTProtoDownloadBytes is Telegram's standard User MTProto file size cap (2 GiB).
	MaxMTProtoDownloadBytes int64 = 2 << 30

	// defaultParallelDownloadThreads is the worker count for parallel full-file downloads (M11 #3).
	defaultParallelDownloadThreads = 8

	// maxLocationHolders bounds the per-file location cache in GotdDownloader.
	maxLocationHolders = 2048

	// fileRefRefreshTimeout bounds single-flight FILE_REFERENCE_EXPIRED refresh RPCs.
	fileRefRefreshTimeout = 15 * time.Second
)

// ChunkFetcher fetches individual aligned chunks of a media asset.
// Implementations MUST verify exact chunk length when asset.SizeBytes > 0 (M11 #1).
type ChunkFetcher interface {
	ChunkSize() int64
	FetchChunk(ctx context.Context, asset store.MediaAssetRecord, chunkIdx int64) ([]byte, string, error)
}

// ParallelFetcher is an optional extension of SourceFetcher that downloads an entire file
// in parallel directly into an io.WriterAt (M11 #3).
type ParallelFetcher interface {
	FetchToWriterAt(ctx context.Context, asset store.MediaAssetRecord, w io.WriterAt) (written int64, contentType string, err error)
}

// MTProtoChunkDownloader fetches aligned chunks and full files from Telegram MTProto.
type MTProtoChunkDownloader interface {
	DownloadChunk(ctx context.Context, asset store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error)
	DownloadToWriterAt(ctx context.Context, asset store.MediaAssetRecord, w io.WriterAt) (int64, error)
}

// MTProtoFetcher implements SourceFetcher, ParallelFetcher, ChunkFetcher, and StreamFetcher
// over an MTProtoChunkDownloader.
type MTProtoFetcher struct {
	Downloader MTProtoChunkDownloader
	PartSize   int64 // defaults to MTProtoDownloadPartSize (512 KiB)
}

var (
	_ SourceFetcher   = (*MTProtoFetcher)(nil)
	_ ParallelFetcher = (*MTProtoFetcher)(nil)
	_ ChunkFetcher    = (*MTProtoFetcher)(nil)
	_ StreamFetcher   = (*MTProtoFetcher)(nil)
)

func (f *MTProtoFetcher) partSize() int64 {
	if f != nil && f.PartSize > 0 {
		return f.PartSize
	}
	return MTProtoDownloadPartSize
}

// ChunkSize reports the aligned MTProto chunk size used by this fetcher (default 512 KiB).
func (f *MTProtoFetcher) ChunkSize() int64 {
	return f.partSize()
}

// StreamPartSize reports the aligned MTProto chunk size used by this fetcher (default 512 KiB).
func (f *MTProtoFetcher) StreamPartSize() int64 {
	return f.partSize()
}

// ReleaseFile drops any cached file_reference location holder associated with fileID.
func (f *MTProtoFetcher) ReleaseFile(fileID string) {
	if f == nil || f.Downloader == nil || fileID == "" {
		return
	}
	if r, ok := f.Downloader.(interface{ ReleaseFile(string) }); ok {
		r.ReleaseFile(fileID)
	}
}

// FetchChunk downloads a single aligned chunk [chunkIdx*chunkSize, min((chunkIdx+1)*chunkSize, asset.SizeBytes))
// and strictly validates exact length (M11 #1).
func (f *MTProtoFetcher) FetchChunk(ctx context.Context, asset store.MediaAssetRecord, chunkIdx int64) ([]byte, string, error) {
	if f == nil || f.Downloader == nil {
		return nil, "", fmt.Errorf("media: mtproto downloader is nil")
	}
	if chunkIdx < 0 {
		return nil, "", fmt.Errorf("media: negative chunk index %d", chunkIdx)
	}
	if asset.SizeBytes > MaxMTProtoDownloadBytes {
		return nil, "", &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("media %s (%d bytes) exceeds 2 GiB MTProto limit", asset.FileID, asset.SizeBytes),
		}
	}

	ps := f.partSize()
	offset := chunkIdx * ps
	var expectedLen int64
	if asset.SizeBytes > 0 {
		if offset >= asset.SizeBytes {
			return nil, "", io.EOF
		}
		expectedLen = min(ps, asset.SizeBytes-offset)
	}

	data, err := f.Downloader.DownloadChunk(ctx, asset, offset, expectedLen)
	if err != nil {
		return nil, "", err
	}
	if expectedLen > 0 && int64(len(data)) != expectedLen {
		return nil, "", fmt.Errorf("media: short chunk %d for %s: got %d want %d", chunkIdx, asset.FileID, len(data), expectedLen)
	}
	return data, effectiveMIME(asset.MIMEType, asset.Ext), nil
}

// FetchToWriterAt downloads an entire asset in parallel directly into w (M11 #3).
func (f *MTProtoFetcher) FetchToWriterAt(ctx context.Context, asset store.MediaAssetRecord, w io.WriterAt) (int64, string, error) {
	if f == nil || f.Downloader == nil {
		return 0, "", fmt.Errorf("media: mtproto downloader is nil")
	}
	if asset.SizeBytes > MaxMTProtoDownloadBytes {
		return 0, "", &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("media %s (%d bytes) exceeds 2 GiB MTProto limit", asset.FileID, asset.SizeBytes),
		}
	}
	written, err := f.Downloader.DownloadToWriterAt(ctx, asset, w)
	if err != nil {
		return 0, "", err
	}
	if asset.SizeBytes > 0 && written != asset.SizeBytes {
		return 0, "", fmt.Errorf("media: %w for %s: got %d want %d", errIncompleteCoverage, asset.FileID, written, asset.SizeBytes)
	}
	return written, effectiveMIME(asset.MIMEType, asset.Ext), nil
}

// Fetch returns an io.ReadCloser backed by the 4 MiB (8-chunk) sliding-window reader (or parallel WriterAt buffer when size is unknown).
func (f *MTProtoFetcher) Fetch(ctx context.Context, asset store.MediaAssetRecord) (FetchResult, error) {
	if f == nil || f.Downloader == nil {
		return FetchResult{}, fmt.Errorf("media: mtproto downloader is nil")
	}
	if asset.SizeBytes > MaxMTProtoDownloadBytes {
		return FetchResult{}, &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("media %s (%d bytes) exceeds 2 GiB MTProto limit", asset.FileID, asset.SizeBytes),
		}
	}
	ct := effectiveMIME(asset.MIMEType, asset.Ext)
	if asset.SizeBytes > 0 {
		return FetchResult{
			Body:        newWindowStreamReader(ctx, f, asset, 0, asset.SizeBytes),
			SizeBytes:   asset.SizeBytes,
			ContentType: ct,
		}, nil
	}
	// Unknown size fallback: download via DownloadToWriterAt into an in-memory buffer.
	mw := &memWriterAt{maxBytes: MaxMTProtoDownloadBytes}
	n, err := f.Downloader.DownloadToWriterAt(ctx, asset, mw)
	if err != nil {
		return FetchResult{}, err
	}
	return FetchResult{
		Body:        io.NopCloser(bytes.NewReader(mw.bytes()[:n])),
		SizeBytes:   n,
		ContentType: ct,
	}, nil
}

// OpenStream opens a 4 MiB (8-chunk) in-memory sliding-window io.ReadCloser starting at offset
// without writing anything to disk (Opus R2 §3 Wave 2 #3).
func (f *MTProtoFetcher) OpenStream(ctx context.Context, asset store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
	if f == nil || f.Downloader == nil {
		return nil, 0, "", fmt.Errorf("media: mtproto downloader is nil")
	}
	if asset.SizeBytes > MaxMTProtoDownloadBytes {
		return nil, 0, "", &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("media %s (%d bytes) exceeds 2 GiB MTProto limit", asset.FileID, asset.SizeBytes),
		}
	}
	if offset < 0 {
		offset = 0
	}
	rc := newWindowStreamReader(ctx, f, asset, offset, length)
	return rc, asset.SizeBytes, effectiveMIME(asset.MIMEType, asset.Ext), nil
}

// gotdDownloadClient abstracts the subset of *telegram.Client used by GotdDownloader
// so FileDC routing, DownloadScheduler, and single-flight file_reference refresh can be tested deterministically.
type gotdDownloadClient interface {
	FileDC(ctx context.Context, dc int) (tg.Invoker, error)
	DownloadVia(invoker tg.Invoker, location tg.InputFileLocationClass) *downloader.Builder
	Download(location tg.InputFileLocationClass) *downloader.Builder
	DownloadScheduler(dc int) *downloader.Scheduler
	API() *tg.Client
}

type fileLocationHolder struct {
	mu        sync.RWMutex
	loc       tg.InputFileLocationClass
	gen       uint64
	lastUsed  time.Time
	refreshSF singleflight.Group
}

func (h *fileLocationHolder) get() (tg.InputFileLocationClass, uint64) {
	h.mu.RLock()
	loc, gen := h.loc, h.gen
	h.mu.RUnlock()
	return loc, gen
}

type refreshResult struct {
	loc tg.InputFileLocationClass
	gen uint64
}

// GotdDownloader adapts a live gotd/td *telegram.Client (with AllowCDN: true & DownloadScheduler)
// into MTProtoChunkDownloader with direct FileDC routing and per-file single-flight file_reference refresh.
type GotdDownloader struct {
	Client                   *telegram.Client
	ResolvePeer              func(ctx context.Context, sessionID string) (tg.InputPeerClass, error)
	ResolveAvatarPeer        func(ctx context.Context, asset store.MediaAssetRecord) (tg.InputPeerClass, error)
	OnFileReferenceRefreshed func(ctx context.Context, asset store.MediaAssetRecord, newRef []byte, newAccessHash int64) error

	// Test seams (unexported; nil in production).
	testClient  gotdDownloadClient
	testRefresh func(ctx context.Context, asset store.MediaAssetRecord, loc tg.InputFileLocationClass) (tg.InputFileLocationClass, error)

	locMu   sync.Mutex
	locHold map[string]*fileLocationHolder
}

var _ MTProtoChunkDownloader = (*GotdDownloader)(nil)

func (g *GotdDownloader) downloadClient() gotdDownloadClient {
	if g == nil {
		return nil
	}
	if g.testClient != nil {
		return g.testClient
	}
	if g.Client != nil {
		return g.Client
	}
	return nil
}

func locationHolderKey(asset store.MediaAssetRecord) string {
	if asset.FileID != "" {
		return asset.FileID
	}
	if asset.SourceKey != "" {
		return asset.SourceKey
	}
	return fmt.Sprintf("tg:%s:%d:%s", asset.Kind, asset.TGFileID, asset.ThumbSize)
}

func (g *GotdDownloader) getOrCreateHolder(ctx context.Context, asset store.MediaAssetRecord) (*fileLocationHolder, error) {
	key := locationHolderKey(asset)
	now := time.Now()

	g.locMu.Lock()
	if g.locHold != nil {
		if h, ok := g.locHold[key]; ok {
			h.mu.Lock()
			h.lastUsed = now
			h.mu.Unlock()
			g.locMu.Unlock()
			return h, nil
		}
	}
	g.locMu.Unlock()

	loc, err := g.resolveDownloadLocation(ctx, asset)
	if err != nil {
		return nil, err
	}

	g.locMu.Lock()
	defer g.locMu.Unlock()
	if g.locHold == nil {
		g.locHold = make(map[string]*fileLocationHolder)
	}
	if h, ok := g.locHold[key]; ok {
		return h, nil
	}
	if len(g.locHold) >= maxLocationHolders {
		var oldestKey string
		var oldestTime time.Time
		for k, h := range g.locHold {
			h.mu.RLock()
			lu := h.lastUsed
			h.mu.RUnlock()
			if oldestKey == "" || lu.Before(oldestTime) {
				oldestKey = k
				oldestTime = lu
			}
		}
		if oldestKey != "" {
			delete(g.locHold, oldestKey)
		}
	}
	h := &fileLocationHolder{
		loc:      loc,
		lastUsed: now,
	}
	g.locHold[key] = h
	return h, nil
}

// ReleaseFile drops the per-file location holder for fileID.
func (g *GotdDownloader) ReleaseFile(fileID string) {
	if g == nil || fileID == "" {
		return
	}
	g.locMu.Lock()
	delete(g.locHold, fileID)
	g.locMu.Unlock()
}

func (g *GotdDownloader) buildRefreshFunc(holder *fileLocationHolder, asset store.MediaAssetRecord, initialGen uint64) downloader.RefreshFunc {
	if g.testRefresh == nil && (asset.Kind == "avatar" || g.ResolvePeer == nil || asset.SessionID == "" || asset.MsgID <= 0) {
		return nil
	}
	var genMu sync.Mutex
	usedGen := initialGen
	return func(rCtx context.Context) (tg.InputFileLocationClass, error) {
		genMu.Lock()
		uGen := usedGen
		genMu.Unlock()

		newLoc, newGen, err := g.refreshHolder(rCtx, holder, asset, uGen)
		if err != nil {
			return nil, err
		}
		genMu.Lock()
		if newGen > usedGen {
			usedGen = newGen
		}
		genMu.Unlock()
		return newLoc, nil
	}
}

func (g *GotdDownloader) refreshHolder(
	ctx context.Context,
	holder *fileLocationHolder,
	asset store.MediaAssetRecord,
	usedGen uint64,
) (tg.InputFileLocationClass, uint64, error) {
	// Fast path: another concurrent chunk already refreshed the location!
	holder.mu.RLock()
	if holder.gen > usedGen {
		loc, gen := holder.loc, holder.gen
		holder.mu.RUnlock()
		return loc, gen, nil
	}
	holder.mu.RUnlock()

	val, err, _ := holder.refreshSF.Do("ref", func() (any, error) {
		holder.mu.RLock()
		if holder.gen > usedGen {
			loc, gen := holder.loc, holder.gen
			holder.mu.RUnlock()
			return refreshResult{loc: loc, gen: gen}, nil
		}
		curLoc := holder.loc
		holder.mu.RUnlock()

		// Decouple singleflight refresh from a single caller's cancellation while keeping a hard timeout.
		rfCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), fileRefRefreshTimeout)
		defer cancel()

		var (
			newLoc tg.InputFileLocationClass
			rErr   error
		)
		if g.testRefresh != nil {
			newLoc, rErr = g.testRefresh(rfCtx, asset, curLoc)
		} else {
			cl := g.downloadClient()
			if cl == nil {
				return nil, fmt.Errorf("media: gotd telegram client is nil")
			}
			peer, pErr := g.ResolvePeer(rfCtx, asset.SessionID)
			if pErr != nil || peer == nil {
				if pErr == nil {
					pErr = fmt.Errorf("media: peer %q resolved nil", asset.SessionID)
				}
				return nil, pErr
			}
			baseRefresh := fileref.Message(cl.API(), peer, int(asset.MsgID), curLoc)
			newLoc, rErr = baseRefresh(rfCtx)
		}
		if rErr != nil || newLoc == nil {
			if rErr == nil {
				rErr = fmt.Errorf("media: refresh returned nil location")
			}
			return nil, rErr
		}

		holder.mu.Lock()
		holder.loc = newLoc
		holder.gen++
		holder.lastUsed = time.Now()
		newGen := holder.gen
		holder.mu.Unlock()

		persistRefreshedLocation(rfCtx, asset, newLoc, g.OnFileReferenceRefreshed)
		return refreshResult{loc: newLoc, gen: newGen}, nil
	})
	if err != nil {
		return nil, 0, err
	}
	res := val.(refreshResult)
	return res.loc, res.gen, nil
}

func persistRefreshedLocation(
	ctx context.Context,
	asset store.MediaAssetRecord,
	newLoc tg.InputFileLocationClass,
	onRefreshed func(ctx context.Context, asset store.MediaAssetRecord, newRef []byte, newAccessHash int64) error,
) {
	if onRefreshed == nil || newLoc == nil {
		return
	}
	var (
		newRef        []byte
		newAccessHash int64
	)
	switch v := newLoc.(type) {
	case *tg.InputDocumentFileLocation:
		newRef = v.FileReference
		newAccessHash = v.AccessHash
	case *tg.InputPhotoFileLocation:
		newRef = v.FileReference
		newAccessHash = v.AccessHash
	}
	if len(newRef) > 0 || newAccessHash != 0 {
		// Best-effort persistence: callback logs failures and must never abort the active download.
		_ = onRefreshed(ctx, asset, newRef, newAccessHash)
	}
}

func (g *GotdDownloader) newBuilder(
	ctx context.Context,
	asset store.MediaAssetRecord,
	loc tg.InputFileLocationClass,
	refresh downloader.RefreshFunc,
) (*downloader.Builder, error) {
	cl := g.downloadClient()
	if cl == nil {
		return nil, fmt.Errorf("media: gotd telegram client is nil")
	}
	var builder *downloader.Builder
	if asset.DCID > 0 {
		if inv, err := cl.FileDC(ctx, asset.DCID); err == nil && inv != nil {
			builder = cl.DownloadVia(inv, loc)
			if sch := cl.DownloadScheduler(asset.DCID); sch != nil {
				builder = builder.WithScheduler(sch)
			}
		}
	}
	if builder == nil {
		builder = cl.Download(loc)
	}
	if refresh != nil {
		builder = builder.WithRefresh(refresh)
	}
	return builder, nil
}

// DownloadChunk downloads a single aligned chunk [offset, offset+expectedLen) via direct FileDC routing
// and strictly validates exact length (M11 #1, #2, #3).
func (g *GotdDownloader) DownloadChunk(ctx context.Context, asset store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
	holder, err := g.getOrCreateHolder(ctx, asset)
	if err != nil {
		return nil, err
	}
	loc, gen := holder.get()
	refresh := g.buildRefreshFunc(holder, asset, gen)

	builder, err := g.newBuilder(ctx, asset, loc, refresh)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		builder = builder.WithOffset(offset)
	}
	switch {
	case expectedLen > 0:
		builder = builder.WithSize(offset + expectedLen)
	case asset.SizeBytes > 0:
		builder = builder.WithSize(asset.SizeBytes)
	}

	var buf bytes.Buffer
	if expectedLen > 0 && expectedLen <= 4<<20 {
		buf.Grow(int(expectedLen))
	}
	if _, err := builder.Stream(ctx, &buf); err != nil {
		return nil, err
	}
	data := buf.Bytes()
	if expectedLen > 0 && int64(len(data)) != expectedLen {
		return nil, fmt.Errorf("media: short chunk at offset %d for %s: got %d want %d", offset, asset.FileID, len(data), expectedLen)
	}
	return data, nil
}

// DownloadToWriterAt downloads the entire asset in parallel (up to 8 threads) to w (M11 #3).
func (g *GotdDownloader) DownloadToWriterAt(ctx context.Context, asset store.MediaAssetRecord, w io.WriterAt) (int64, error) {
	holder, err := g.getOrCreateHolder(ctx, asset)
	if err != nil {
		return 0, err
	}
	loc, gen := holder.get()
	refresh := g.buildRefreshFunc(holder, asset, gen)

	builder, err := g.newBuilder(ctx, asset, loc, refresh)
	if err != nil {
		return 0, err
	}
	threads := 1
	if asset.SizeBytes > MTProtoDownloadPartSize {
		threads = defaultParallelDownloadThreads
	}
	builder = builder.WithThreads(threads)
	if asset.SizeBytes > 0 {
		builder = builder.WithSize(asset.SizeBytes)
	}

	tracker := &trackingWriterAt{dst: w}
	if _, err := builder.Parallel(ctx, tracker); err != nil {
		return 0, err
	}
	return tracker.completeCoverage(asset.SizeBytes)
}

func (g *GotdDownloader) resolveDownloadLocation(ctx context.Context, asset store.MediaAssetRecord) (tg.InputFileLocationClass, error) {
	if asset.Kind == "avatar" {
		if asset.SessionID == "" || asset.TGFileID == 0 {
			return nil, &botapi.APIError{
				Kind:        botapi.ErrKindNotFound,
				Description: fmt.Sprintf("avatar %s missing peer or photo location", asset.FileID),
			}
		}
		var (
			peer    tg.InputPeerClass
			peerErr error
		)
		switch {
		case g.ResolveAvatarPeer != nil:
			peer, peerErr = g.ResolveAvatarPeer(ctx, asset)
		case g.ResolvePeer != nil:
			peer, peerErr = g.ResolvePeer(ctx, asset.SessionID)
		default:
			return nil, &botapi.APIError{
				Kind:        botapi.ErrKindNotFound,
				Description: fmt.Sprintf("avatar %s missing peer resolver", asset.FileID),
			}
		}
		if peerErr != nil || peer == nil {
			return nil, &botapi.APIError{
				Kind:        botapi.ErrKindNotFound,
				Description: fmt.Sprintf("avatar %s peer resolve failed", asset.FileID),
				Err:         peerErr,
			}
		}
		return &tg.InputPeerPhotoFileLocation{
			Big:     false,
			Peer:    peer,
			PhotoID: asset.TGFileID,
		}, nil
	}
	return buildInputFileLocation(asset)
}

func wrapFileRefRefresh(
	base downloader.RefreshFunc,
	asset store.MediaAssetRecord,
	onRefreshed func(ctx context.Context, asset store.MediaAssetRecord, newRef []byte, newAccessHash int64) error,
) downloader.RefreshFunc {
	if base == nil || onRefreshed == nil {
		return base
	}
	return func(ctx context.Context) (tg.InputFileLocationClass, error) {
		newLoc, err := base(ctx)
		if err != nil || newLoc == nil {
			return newLoc, err
		}
		persistRefreshedLocation(ctx, asset, newLoc, onRefreshed)
		return newLoc, nil
	}
}

func buildInputFileLocation(asset store.MediaAssetRecord) (tg.InputFileLocationClass, error) {
	if asset.TGFileID == 0 {
		return nil, &botapi.APIError{
			Kind:        botapi.ErrKindNotFound,
			Description: fmt.Sprintf("media %s has no MTProto file location", asset.FileID),
		}
	}
	if strings.HasPrefix(asset.SourceKey, "tg:photo:") || (asset.Kind == "image" && !strings.HasPrefix(asset.SourceKey, "tg:doc:")) {
		return &tg.InputPhotoFileLocation{
			ID:            asset.TGFileID,
			AccessHash:    asset.TGAccessHash,
			FileReference: asset.FileReference,
			ThumbSize:     asset.ThumbSize,
		}, nil
	}
	return &tg.InputDocumentFileLocation{
		ID:            asset.TGFileID,
		AccessHash:    asset.TGAccessHash,
		FileReference: asset.FileReference,
		ThumbSize:     asset.ThumbSize,
	}, nil
}

type byteInterval struct {
	start int64
	end   int64 // exclusive
}

type trackingWriterAt struct {
	mu        sync.Mutex
	dst       io.WriterAt
	maxEnd    int64
	intervals []byteInterval // sorted, disjoint, merged [start, end)
}

func (t *trackingWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("media: negative WriteAt offset %d", off)
	}
	n, err := t.dst.WriteAt(p, off)
	if n > 0 {
		t.record(off, off+int64(n))
	}
	return n, err
}

func (t *trackingWriterAt) record(start, end int64) {
	if end <= start {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if end > t.maxEnd {
		t.maxEnd = end
	}
	// Insert [start, end) and merge all overlapping or adjacent intervals.
	merged := make([]byteInterval, 0, len(t.intervals)+1)
	inserted := false
	cur := byteInterval{start: start, end: end}
	for _, iv := range t.intervals {
		if iv.end < cur.start {
			merged = append(merged, iv)
		} else if cur.end < iv.start {
			if !inserted {
				merged = append(merged, cur)
				inserted = true
			}
			merged = append(merged, iv)
		} else {
			if iv.start < cur.start {
				cur.start = iv.start
			}
			if iv.end > cur.end {
				cur.end = iv.end
			}
		}
	}
	if !inserted {
		merged = append(merged, cur)
	}
	t.intervals = merged
}

// errIncompleteCoverage marks transient parallel write coverage gaps or truncations
// that MUST reject caching while leaving the DB row in pending status (M1).
var errIncompleteCoverage = errors.New("incomplete parallel write coverage")

// completeCoverage verifies that written byte ranges form a single contiguous interval [0, expected)
// with zero interior holes or truncated chunks (M1).
func (t *trackingWriterAt) completeCoverage(expected int64) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if expected > 0 {
		if len(t.intervals) != 1 || t.intervals[0].start != 0 || t.intervals[0].end != expected {
			return 0, fmt.Errorf("media: %w (got %v, want [0,%d))", errIncompleteCoverage, t.intervals, expected)
		}
		return expected, nil
	}
	if len(t.intervals) == 0 {
		return 0, nil
	}
	if len(t.intervals) != 1 || t.intervals[0].start != 0 || t.intervals[0].end != t.maxEnd {
		return 0, fmt.Errorf("media: %w (got %v, maxEnd=%d)", errIncompleteCoverage, t.intervals, t.maxEnd)
	}
	return t.maxEnd, nil
}

type memWriterAt struct {
	mu       sync.Mutex
	buf      []byte
	maxBytes int64
}

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("media: negative WriteAt offset %d", off)
	}
	end := off + int64(len(p))
	if m.maxBytes > 0 && end > m.maxBytes {
		return 0, &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("downloaded payload exceeds %d byte cap", m.maxBytes),
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if int(end) > len(m.buf) {
		grown := make([]byte, end)
		copy(grown, m.buf)
		m.buf = grown
	}
	copy(m.buf[off:end], p)
	return len(p), nil
}

func (m *memWriterAt) bytes() []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.buf
}
