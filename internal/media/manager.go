package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"
	"github.com/vibeidle/morning/pkg/mediaref"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

const (
	// CacheThresholdBytes is the maximum file size cached locally on disk (32 MiB, SPEC §5.3).
	CacheThresholdBytes int64 = 32 << 20

	// SmallMediaDiskCacheThresholdBytes is the upper size bound for short audio/video/GIF
	// that always caches to disk before serving Range 206 (1 MiB, SPEC v2.1 §3.3 MF-14).
	SmallMediaDiskCacheThresholdBytes int64 = 1 << 20

	// MaxVoiceCAFRemuxBytes bounds streaming Ogg->CAF remuxing for >32 MiB voice notes (M3).
	MaxVoiceCAFRemuxBytes int64 = 256 << 20

	// DefaultRequestWaitTimeout bounds how long a single HTTP request waits for a singleflight download
	// without cancelling the service-scoped background download.
	DefaultRequestWaitTimeout = 45 * time.Second

	// DefaultFetcherReadyTimeout bounds how long an uncached media request waits during daemon
	// startup for SetFetcher to wire the upstream fetcher before returning 503 (SPEC v2.1 §2.5 S-2).
	DefaultFetcherReadyTimeout = 3 * time.Second

	// LRU watermark percentages: trigger eviction when >95% full, evict down to <=80%.
	lruHighWatermarkPct = 95
	lruLowWatermarkPct  = 80
)

// FetchResult is returned by SourceFetcher for cacheable downloads (<= 32 MiB).
type FetchResult struct {
	Body        io.ReadCloser
	SizeBytes   int64
	ContentType string
}

// SourceFetcher retrieves upstream media bytes for caching.
type SourceFetcher interface {
	Fetch(ctx context.Context, asset store.MediaAssetRecord) (FetchResult, error)
}

// StreamFetcher streams large (> 32 MiB) media without writing to permanent cache (R7).
// Offset is the 0-based byte offset to start streaming from; length < 0 means until EOF.
type StreamFetcher interface {
	OpenStream(ctx context.Context, asset store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error)
}

// RegisterInput describes metadata for registering an upstream media asset.
type RegisterInput struct {
	SourceKey     string
	SessionID     string
	MsgID         int64
	Kind          string // image | video | voice | file | sticker | avatar | thumb
	DCID          int
	TGFileID      int64
	TGAccessHash  int64
	FileReference []byte
	ThumbSize     string
	BotFileID     string
	MIMEType      string
	Ext           string
	FileName      string
	SizeBytes     int64
	Width         int
	Height        int
	DurationMS    int64
	InlineBytes   []byte // optional inline payload (e.g. PhotoCachedSize / expanded PhotoStrippedSize) cached directly to disk
}

// CleanStats reports freed storage from Clean().
type CleanStats struct {
	FreedBytes   int64 `json:"freedBytes"`
	RemovedFiles int   `json:"removedFiles"`
}

// Options configures Manager.
type Options struct {
	ServiceCtx          context.Context
	Store               *store.Store
	MediaDir            string
	CleanSparseOnStart  bool // M8: ONLY set true by exclusive account runtimes holding account.lock
	QuotaBytes          int64
	CacheThreshold      int64
	PartSize            int64
	MaxSparseDiskBytes  int64
	SparseIdleTTL       time.Duration
	ChunkFetchTimeout   time.Duration
	RequestWaitTimeout  time.Duration
	FetcherReadyTimeout time.Duration
	Fetcher             SourceFetcher
	StreamFetcher       StreamFetcher
	ChunkFetcher        ChunkFetcher
	UpstreamGate        func() error // optional gate checked before any upstream Telegram fetch (M10)
	Now                 func() time.Time
}

type fileCommitLock struct {
	mu   sync.Mutex
	refs int
}

// Manager coordinates media:// asset registration, file.resolve, HEAD/Range /files/* serving,
// singleflight <=32MiB caching, single bounded sparse-file Range caching, >32MiB 4 MiB memory-window
// streaming, and per-account LRU eviction.
type Manager struct {
	serviceCtx          context.Context
	store               *store.Store
	mediaDir            string
	quotaBytes          int64
	cacheThreshold      int64
	partSize            int64
	requestWaitTimeout  time.Duration
	fetcherReadyTimeout time.Duration
	fetcher             SourceFetcher
	streamFetcher       StreamFetcher
	chunkFetcher        ChunkFetcher
	fetcherReadyCh      chan struct{}
	upstreamGate        func() error
	now                 func() time.Time

	sf            singleflight.Group
	sparseCache   *sparseCache
	fetcherMu     sync.RWMutex
	evictMu       sync.Mutex
	commitMu      sync.Mutex
	commitLocks   map[string]*fileCommitLock
	inFlightMu    sync.Mutex
	inFlightTemps map[string]struct{}
}

// NewManager creates a media Manager and cleans any stale <mediaDir>/.sparse/ files from prior crashes.
func NewManager(opts Options) (*Manager, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("media: store is required")
	}
	if opts.MediaDir == "" {
		return nil, fmt.Errorf("media: media dir is required")
	}
	if err := os.MkdirAll(opts.MediaDir, config.DirPerm); err != nil {
		return nil, fmt.Errorf("media: create media dir: %w", err)
	}
	if err := os.Chmod(opts.MediaDir, config.DirPerm); err != nil {
		return nil, fmt.Errorf("media: chmod media dir: %w", err)
	}
	if opts.ServiceCtx == nil {
		opts.ServiceCtx = context.Background()
	}
	if opts.QuotaBytes < 0 {
		opts.QuotaBytes = 0
	}
	if opts.CacheThreshold <= 0 {
		opts.CacheThreshold = CacheThresholdBytes
	}
	if opts.RequestWaitTimeout <= 0 {
		opts.RequestWaitTimeout = DefaultRequestWaitTimeout
	}
	if opts.FetcherReadyTimeout <= 0 {
		opts.FetcherReadyTimeout = DefaultFetcherReadyTimeout
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}

	readyCh := make(chan struct{})
	if opts.Fetcher != nil {
		close(readyCh)
	}

	m := &Manager{
		serviceCtx:          opts.ServiceCtx,
		store:               opts.Store,
		mediaDir:            opts.MediaDir,
		quotaBytes:          opts.QuotaBytes,
		cacheThreshold:      opts.CacheThreshold,
		partSize:            opts.PartSize,
		requestWaitTimeout:  opts.RequestWaitTimeout,
		fetcherReadyTimeout: opts.FetcherReadyTimeout,
		fetcher:             opts.Fetcher,
		streamFetcher:       opts.StreamFetcher,
		chunkFetcher:        opts.ChunkFetcher,
		fetcherReadyCh:      readyCh,
		upstreamGate:        opts.UpstreamGate,
		now:                 opts.Now,
		inFlightTemps:       make(map[string]struct{}),
	}

	sc, err := newSparseCache(sparseCacheOptions{
		ServiceCtx:   opts.ServiceCtx,
		MediaDir:     opts.MediaDir,
		CleanOnStart: opts.CleanSparseOnStart,
		ChunkSize:    opts.PartSize,
		MaxDiskBytes: opts.MaxSparseDiskBytes,
		IdleTTL:      opts.SparseIdleTTL,
		ChunkTimeout: opts.ChunkFetchTimeout,
		Now:          opts.Now,
		OnPromote:    m.promoteSparseFile,
		OnRelease:    m.releaseFetcherFile,
	})
	if err != nil {
		return nil, err
	}
	m.sparseCache = sc
	return m, nil
}

// CleanStaleSparseDir wipes stale crash-leftover files in <mediaDir>/.sparse/.
// Call ONLY from an exclusive runtime holding account.lock (M8).
func (m *Manager) CleanStaleSparseDir() error {
	if m == nil {
		return nil
	}
	return m.sparseCache.CleanStaleDir()
}

func (m *Manager) releaseFetcherFile(fileID string) {
	if sf := m.getStreamFetcher(); sf != nil {
		if r, ok := sf.(interface{ ReleaseFile(string) }); ok {
			r.ReleaseFile(fileID)
		}
	}
	if f := m.getFetcher(); f != nil {
		if r, ok := f.(interface{ ReleaseFile(string) }); ok {
			r.ReleaseFile(fileID)
		}
	}
}

// lockFileCommit serializes rename + MarkMediaCached + failure cleanup per fileID so two concurrent
// writers (e.g. sparse promotion and full downloadAndCache) can never delete each other's committed file (M6).
func (m *Manager) lockFileCommit(fileID string) func() {
	m.commitMu.Lock()
	if m.commitLocks == nil {
		m.commitLocks = make(map[string]*fileCommitLock)
	}
	l, ok := m.commitLocks[fileID]
	if !ok {
		l = &fileCommitLock{}
		m.commitLocks[fileID] = l
	}
	l.refs++
	m.commitMu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		m.commitMu.Lock()
		l.refs--
		if l.refs == 0 && m.commitLocks[fileID] == l {
			delete(m.commitLocks, fileID)
		}
		m.commitMu.Unlock()
	}
}

func (m *Manager) commitFileToCache(
	ctx context.Context,
	asset store.MediaAssetRecord,
	srcPath string,
	sizeBytes int64,
	shaHex, mimeType, ext string,
) (string, error) {
	unlock := m.lockFileCommit(asset.FileID)
	defer unlock()

	if err := ctx.Err(); err != nil {
		_ = os.Remove(srcPath)
		return "", err
	}

	// If a concurrent winner already committed this fileID on disk & SQLite, discard our temp file and reuse it!
	if cur, ok, gErr := m.store.GetMediaAssetByFileID(ctx, asset.FileID); gErr == nil && ok &&
		cur.Status == store.MediaStatusCached && cur.LocalPath != "" {
		if _, statErr := os.Stat(cur.LocalPath); statErr == nil {
			_ = os.Remove(srcPath)
			return cur.LocalPath, nil
		}
	}

	finalName := asset.FileID
	if ext != "" {
		finalName += "." + ext
	}
	finalPath := filepath.Join(m.mediaDir, finalName)
	if err := os.Rename(srcPath, finalPath); err != nil {
		_ = os.Remove(srcPath)
		return "", fmt.Errorf("media: rename cached file: %w", err)
	}

	nowMS := m.now().UnixMilli()
	if err := m.store.MarkMediaCached(ctx, asset.FileID, finalPath, sizeBytes, shaHex, mimeType, ext, nowMS); err != nil {
		// Holding the per-fileID commit lock guarantees no concurrent writer renamed over finalPath.
		_ = os.Remove(finalPath)
		return "", err
	}
	return finalPath, nil
}

func (m *Manager) promoteSparseFile(
	ctx context.Context,
	asset store.MediaAssetRecord,
	tempPath string,
	sizeBytes int64,
	shaHex, contentType string,
) (string, error) {
	mimeType := strings.TrimSpace(asset.MIMEType)
	if mimeType == "" {
		mimeType = strings.TrimSpace(contentType)
	}
	ext := normalizeExt(asset.Ext, asset.FileName, mimeType, asset.Kind)
	finalPath, err := m.commitFileToCache(ctx, asset, tempPath, sizeBytes, shaHex, mimeType, ext)
	if err != nil {
		return "", err
	}
	m.evictIfNeeded(ctx, asset.FileID)
	return finalPath, nil
}

// InvalidateFile retires and cleans any active sparse cache file for fileID.
func (m *Manager) InvalidateFile(fileID string) {
	if m == nil {
		return
	}
	m.sparseCache.InvalidateFile(fileID)
}

// WaitBackground blocks until all currently running sparse chunk fetches and promotions complete.
func (m *Manager) WaitBackground() {
	if m == nil {
		return
	}
	m.sparseCache.WaitBackground()
}

// Close shuts down the sparse cache, cancels background workers, and cleans <mediaDir>/.sparse/.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.sparseCache.Close()
}

// SetUpstreamGate installs or replaces the upstream gate callback checked before remote fetches (M10).
func (m *Manager) SetUpstreamGate(gate func() error) {
	m.fetcherMu.Lock()
	m.upstreamGate = gate
	m.fetcherMu.Unlock()
}

func (m *Manager) checkUpstreamGate() error {
	m.fetcherMu.RLock()
	gate := m.upstreamGate
	m.fetcherMu.RUnlock()
	if gate == nil {
		return nil
	}
	return gate()
}

// QuotaBytes returns the configured per-account media cache quota.
func (m *Manager) QuotaBytes() int64 {
	return m.quotaBytes
}

// MediaDir returns the local media cache directory path.
func (m *Manager) MediaDir() string {
	return m.mediaDir
}

// SetFetcher replaces the upstream SourceFetcher (e.g. after proxy reload).
func (m *Manager) SetFetcher(fetcher SourceFetcher) {
	m.fetcherMu.Lock()
	wasNil := m.fetcher == nil
	m.fetcher = fetcher
	if fetcher != nil && wasNil {
		close(m.fetcherReadyCh)
	} else if fetcher == nil && !wasNil {
		m.fetcherReadyCh = make(chan struct{})
	}
	m.fetcherMu.Unlock()
}

// SetStreamFetcher replaces the upstream StreamFetcher (and ChunkFetcher if implemented).
func (m *Manager) SetStreamFetcher(fetcher StreamFetcher) {
	m.fetcherMu.Lock()
	m.streamFetcher = fetcher
	m.fetcherMu.Unlock()
}

// waitForFetcherReady blocks up to fetcherReadyTimeout while fetcher is nil during daemon
// startup, returning true once SetFetcher wires the fetcher or false on timeout (SPEC v2.1 §2.5 S-2).
func (m *Manager) waitForFetcherReady(ctx context.Context) (ready bool, err error) {
	m.fetcherMu.RLock()
	if m.fetcher != nil {
		m.fetcherMu.RUnlock()
		return true, nil
	}
	ch := m.fetcherReadyCh
	timeout := m.fetcherReadyTimeout
	m.fetcherMu.RUnlock()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-ch:
		return m.getFetcher() != nil, nil
	case <-ctx.Done():
		return false, ctx.Err()
	case <-m.serviceCtx.Done():
		return false, m.serviceCtx.Err()
	case <-timer.C:
		return m.getFetcher() != nil, nil
	}
}

func (m *Manager) getFetcher() SourceFetcher {
	m.fetcherMu.RLock()
	defer m.fetcherMu.RUnlock()
	return m.fetcher
}

func (m *Manager) getStreamFetcher() StreamFetcher {
	m.fetcherMu.RLock()
	defer m.fetcherMu.RUnlock()
	return m.streamFetcher
}

func (m *Manager) effectiveChunkFetcher() ChunkFetcher {
	m.fetcherMu.RLock()
	cf := m.chunkFetcher
	sf := m.streamFetcher
	m.fetcherMu.RUnlock()

	if cf != nil {
		return cf
	}
	if sf == nil {
		return nil
	}
	if asCF, ok := sf.(ChunkFetcher); ok {
		return asCF
	}
	return &streamFetcherChunkAdapter{
		sf:        sf,
		chunkSize: m.partSize,
	}
}

// Register creates or reuses a media asset keyed by SourceKey and returns its canonical media:// reference.
func (m *Manager) Register(ctx context.Context, in RegisterInput) (mediaRef string, asset store.MediaAssetRecord, err error) {
	if in.SourceKey == "" {
		return "", store.MediaAssetRecord{}, fmt.Errorf("media: empty source key")
	}
	ext := normalizeExt(in.Ext, in.FileName, in.MIMEType, in.Kind)
	mimeType := strings.TrimSpace(in.MIMEType)
	if mimeType == "" && ext != "" {
		mimeType = mime.TypeByExtension("." + ext)
	}
	nowMS := m.now().UnixMilli()
	rec := store.MediaAssetRecord{
		FileID:         id.NewTypeID("file"),
		SourceKey:      in.SourceKey,
		SessionID:      in.SessionID,
		MsgID:          in.MsgID,
		Kind:           in.Kind,
		DCID:           in.DCID,
		TGFileID:       in.TGFileID,
		TGAccessHash:   in.TGAccessHash,
		FileReference:  in.FileReference,
		ThumbSize:      in.ThumbSize,
		BotFileID:      in.BotFileID,
		MIMEType:       mimeType,
		Ext:            ext,
		FileName:       in.FileName,
		SizeBytes:      in.SizeBytes,
		Width:          in.Width,
		Height:         in.Height,
		DurationMS:     in.DurationMS,
		Status:         store.MediaStatusPending,
		LastAccessedAt: nowMS,
		CreatedAt:      nowMS,
	}
	saved, err := m.store.UpsertMediaAsset(ctx, rec)
	if err != nil {
		return "", store.MediaAssetRecord{}, err
	}
	if len(in.InlineBytes) > 0 {
		needWrite := saved.Status != store.MediaStatusCached || saved.LocalPath == ""
		if !needWrite {
			if _, statErr := os.Stat(saved.LocalPath); statErr != nil {
				needWrite = true
			}
		}
		if needWrite {
			if cached, cacheErr := m.writeInlineBytes(ctx, saved, in.InlineBytes); cacheErr == nil {
				saved = cached
			}
		}
	}
	ref := FormatMediaRef(saved.FileID, saved.Ext)
	return ref, saved, nil
}

func (m *Manager) writeInlineBytes(ctx context.Context, asset store.MediaAssetRecord, data []byte) (store.MediaAssetRecord, error) {
	if len(data) == 0 {
		return asset, nil
	}
	mimeType := strings.TrimSpace(asset.MIMEType)
	if detected := sniffImageMIME(data); detected != "" {
		mimeType = detected
	}
	ext := normalizeExt(asset.Ext, asset.FileName, mimeType, asset.Kind)
	finalName := asset.FileID
	if ext != "" {
		finalName += "." + ext
	}
	finalPath := filepath.Join(m.mediaDir, finalName)

	m.inFlightMu.Lock()
	tmp, err := os.CreateTemp(m.mediaDir, "."+asset.FileID+".tmp-*")
	if err != nil {
		m.inFlightMu.Unlock()
		return asset, fmt.Errorf("media: create inline temp file: %w", err)
	}
	tmpPath := tmp.Name()
	m.inFlightTemps[filepath.Clean(tmpPath)] = struct{}{}
	m.inFlightMu.Unlock()
	defer m.untrackInFlightTemp(tmpPath)
	cleanupTmp := func() { _ = os.Remove(tmpPath) }

	if err := tmp.Chmod(config.FilePerm); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return asset, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return asset, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return asset, err
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return asset, err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		cleanupTmp()
		return asset, err
	}

	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	nowMS := m.now().UnixMilli()
	if err := m.store.MarkMediaCached(ctx, asset.FileID, finalPath, int64(len(data)), shaHex, mimeType, ext, nowMS); err != nil {
		return asset, err
	}
	m.evictIfNeeded(ctx, asset.FileID)
	asset.LocalPath = finalPath
	asset.SizeBytes = int64(len(data))
	asset.SHA256 = shaHex
	asset.MIMEType = mimeType
	asset.Ext = ext
	asset.Status = store.MediaStatusCached
	return asset, nil
}

func sniffImageMIME(data []byte) string {
	if len(data) == 0 {
		return ""
	}
	sample := data
	if len(sample) > 512 {
		sample = sample[:512]
	}
	ct := http.DetectContentType(sample)
	switch ct {
	case "image/jpeg", "image/webp", "image/png", "image/gif":
		return ct
	default:
		return ""
	}
}

// FormatMediaRef builds media://<fileID>.<ext> (or media://<fileID> when ext is empty).
func FormatMediaRef(fileID, ext string) string {
	if ext != "" {
		return "media://" + fileID + "." + ext
	}
	return "media://" + fileID
}

// Resolve answers morning's file.resolve tool for known media:// references.
// Known files return an empty URL so morning proxies GET/HEAD /files/*.
func (m *Manager) Resolve(ctx context.Context, refs []string) model.FileResolveResponse {
	items := make([]model.FileResolveItem, 0, len(refs))
	for _, raw := range refs {
		parsed, err := mediaref.Parse(raw)
		if err != nil {
			items = append(items, model.FileResolveItem{
				Ref:   raw,
				Error: model.FileErrorInvalid,
			})
			continue
		}
		_, found, err := m.store.GetMediaAssetByFileID(ctx, parsed.FileID)
		if err != nil || !found {
			items = append(items, model.FileResolveItem{
				Ref:   raw,
				Error: model.FileErrorNotFound,
			})
			continue
		}
		items = append(items, model.FileResolveItem{
			Ref: raw,
		})
	}
	return model.FileResolveResponse{Items: items}
}

// OpenLocal reads a cached or fetchable media file by filePath (<fileID>[.ext][/name]) for SDK OpenFile.
// Returns morningchannel.ErrFileNotFound (matching morning/pkg/errors.ErrNotFound) when the file is not
// registered locally so the SDK automatically falls back to morning's POST /files for host-uploaded media (M3).
func (m *Manager) OpenLocal(ctx context.Context, filePath string) (io.ReadCloser, string, error) {
	fileID, err := parseFileIDFromPath(filePath)
	if err != nil {
		return nil, "", morningchannel.ErrFileNotFound
	}
	asset, found, err := m.store.GetMediaAssetByFileID(ctx, fileID)
	if err != nil {
		return nil, "", err
	}
	if !found {
		return nil, "", morningchannel.ErrFileNotFound
	}
	if asset.Status == store.MediaStatusCached && asset.LocalPath != "" {
		f, openErr := os.Open(asset.LocalPath)
		if openErr == nil {
			_ = m.store.TouchMediaAsset(ctx, asset.FileID, m.now().UnixMilli())
			return f, effectiveMIME(asset.MIMEType, asset.Ext), nil
		}
		_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusEvicted)
	}
	if gateErr := m.checkUpstreamGate(); gateErr != nil {
		return nil, "", gateErr
	}
	if ready, waitErr := m.waitForFetcherReady(ctx); waitErr != nil {
		return nil, "", waitErr
	} else if !ready {
		return nil, "", fmt.Errorf("media: upstream fetcher not ready")
	}
	if gateErr := m.checkUpstreamGate(); gateErr != nil {
		return nil, "", gateErr
	}
	if asset.Kind == "voice_caf" {
		srcAsset, srcErr := m.resolveVoiceCAFSource(ctx, asset)
		if srcErr != nil {
			return nil, "", srcErr
		}
		if srcAsset.SizeBytes > m.cacheThreshold {
			return m.openLargeVoiceCAF(ctx, asset, srcAsset)
		}
	}
	// > 32 MiB non-voice_caf: stream via 4 MiB (8-chunk) in-memory sliding-window reader (0 disk writes, Opus R2 §3 Wave 2 #3).
	if asset.Kind != "voice_caf" && asset.SizeBytes > m.cacheThreshold {
		cf := m.effectiveChunkFetcher()
		if cf == nil {
			return nil, "", fmt.Errorf("media: large media streaming is unavailable for this engine")
		}
		return newWindowStreamReaderWithTimeout(ctx, cf, asset, 0, asset.SizeBytes, m.sparseCache.chunkTimeout), effectiveMIME(asset.MIMEType, asset.Ext), nil
	}
	localPath, mimeType, err := m.ensureCached(ctx, asset)
	if err != nil {
		return nil, "", err
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, "", err
	}
	return f, mimeType, nil
}

// ServeHTTP serves GET/HEAD /files/<fileID>[.ext][/name].
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawPath := strings.TrimPrefix(r.URL.Path, "/files/")
	fileID, err := parseFileIDFromPath(rawPath)
	if err != nil {
		http.Error(w, "invalid file reference", http.StatusBadRequest)
		return
	}
	asset, found, err := m.store.GetMediaAssetByFileID(r.Context(), fileID)
	if err != nil {
		http.Error(w, "media lookup failed", http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	// HEAD MUST NEVER trigger upstream download (SPEC §5.3).
	if r.Method == http.MethodHead {
		m.serveHead(w, asset)
		return
	}

	if asset.Status == store.MediaStatusTooLarge {
		http.Error(w, "media exceeds Bot API download limit", http.StatusRequestEntityTooLarge)
		return
	}

	// Fast path: already cached on disk (always allowed even when auth_expired/offline, M10).
	if asset.Status == store.MediaStatusCached && asset.LocalPath != "" {
		if m.tryServeCachedFile(w, r, asset) {
			return
		}
		// Local file disappeared; mark evicted, invalidate sparse entry, and re-fetch transparently.
		m.sparseCache.InvalidateFile(asset.FileID)
		_ = m.store.MarkMediaStatus(r.Context(), asset.FileID, store.MediaStatusEvicted)
		asset.Status = store.MediaStatusEvicted
		asset.LocalPath = ""
	}

	// Gate upstream fetches when account requires manual action (auth_expired/frozen/etc., M10).
	if gateErr := m.checkUpstreamGate(); gateErr != nil {
		http.Error(w, gateErr.Error(), http.StatusServiceUnavailable)
		return
	}

	// Wait briefly during daemon BootstrapAsync for SetFetcher to wire upstream fetchers (SPEC v2.1 §2.5 S-2).
	if ready, waitErr := m.waitForFetcherReady(r.Context()); waitErr != nil {
		if errors.Is(waitErr, context.Canceled) {
			return
		}
		http.Error(w, "upstream media fetcher unavailable", http.StatusServiceUnavailable)
		return
	} else if !ready {
		http.Error(w, "upstream media fetcher not ready", http.StatusServiceUnavailable)
		return
	}
	// Re-check upstream gate after waiting in case startup transitioned to auth_expired/frozen.
	if gateErr := m.checkUpstreamGate(); gateErr != nil {
		http.Error(w, gateErr.Error(), http.StatusServiceUnavailable)
		return
	}

	// Derived CAF voice assets backed by >32 MiB Ogg sources bypass persistent <=32 MiB disk
	// caching and stream-remux ephemerally so R7 (>32 MiB zero cache quota) is preserved (M3).
	if asset.Kind == "voice_caf" {
		srcAsset, srcErr := m.resolveVoiceCAFSource(r.Context(), asset)
		if srcErr != nil {
			if botapi.KindOf(srcErr) == botapi.ErrKindNotFound {
				http.Error(w, "upstream media not found", http.StatusNotFound)
			} else {
				http.Error(w, "media lookup failed", http.StatusInternalServerError)
			}
			return
		}
		if srcAsset.SizeBytes > m.cacheThreshold {
			m.serveLargeVoiceCAF(w, r, asset, srcAsset)
			return
		}
	}

	// Unknown size guard (Opus R2 §3 Wave 2 #2): files with SizeBytes <= 0 NEVER enter the sparse path.
	if asset.Kind != "voice_caf" && asset.SizeBytes > 0 {
		rangeHdr := strings.TrimSpace(r.Header.Get("Range"))

		// > 32 MiB (R7):
		// - Non-Range full GET streams via 4 MiB memory window with 0 bytes written to disk (M12 #2).
		// - Range GET serves via bounded <mediaDir>/.sparse/ buffer with 0 persistent quota (M12 #1/#3).
		if asset.SizeBytes > m.cacheThreshold {
			if rangeHdr == "" {
				m.serveWindowFullGet(w, r, asset)
				return
			}
			m.serveSparseRange(w, r, asset, false)
			return
		}

		// Mid-tier streamable media (1 MiB < SizeBytes <= 32 MiB) receiving a Range request:
		// serve directly via single sparse file cache (NO competing triggerBackgroundCache) and
		// atomically promote to permanent cache once all chunks complete!
		if rangeHdr != "" &&
			m.effectiveChunkFetcher() != nil &&
			asset.SizeBytes > SmallMediaDiskCacheThresholdBytes &&
			!isAlwaysDiskFirstKind(asset.Kind) &&
			isStreamableMediaMIME(effectiveMIME(asset.MIMEType, asset.Ext)) {
			m.serveSparseRange(w, r, asset, true)
			return
		}
	}

	// Fast disk-first path: voice, sticker, voice_caf, small media <= 1 MiB, non-Range <= 32 MiB, or unknown size.
	localPath, mimeType, err := m.ensureCached(r.Context(), asset)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return
		case errors.Is(err, context.DeadlineExceeded):
			http.Error(w, "media fetch timed out", http.StatusGatewayTimeout)
			return
		case botapi.KindOf(err) == botapi.ErrKindTooLarge:
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		case botapi.KindOf(err) == botapi.ErrKindNotFound:
			http.Error(w, "upstream media not found", http.StatusNotFound)
			return
		default:
			http.Error(w, "media fetch failed", http.StatusBadGateway)
			return
		}
	}

	asset.LocalPath = localPath
	asset.MIMEType = mimeType
	asset.Status = store.MediaStatusCached
	if !m.tryServeCachedFile(w, r, asset) {
		http.Error(w, "cached file unavailable", http.StatusInternalServerError)
	}
}

func (m *Manager) serveHead(w http.ResponseWriter, asset store.MediaAssetRecord) {
	mimeType := effectiveMIME(asset.MIMEType, asset.Ext)
	size := asset.SizeBytes
	if asset.Status == store.MediaStatusCached && asset.LocalPath != "" {
		if info, err := os.Stat(asset.LocalPath); err == nil {
			size = info.Size()
		}
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Accept-Ranges", "bytes")
	if size > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
}

func (m *Manager) tryServeCachedFile(w http.ResponseWriter, r *http.Request, asset store.MediaAssetRecord) bool {
	f, err := os.Open(asset.LocalPath)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return false
	}

	_ = m.store.TouchMediaAsset(r.Context(), asset.FileID, m.now().UnixMilli())
	mimeType := effectiveMIME(asset.MIMEType, asset.Ext)
	w.Header().Set("Content-Type", mimeType)
	name := asset.FileName
	if name == "" {
		name = asset.FileID
		if asset.Ext != "" {
			name += "." + asset.Ext
		}
	}
	modTime := info.ModTime()
	if isStreamableMediaMIME(mimeType) || asset.Kind == "voice_caf" {
		// Omit Last-Modified on ALL streamable media (video/*, audio/*, image/gif, voice_caf)
		// so transitions between sparse Range and promoted cached disk stay 100% compatible
		// with Morning host's rangeCache C-1 continuation validation.
		modTime = time.Time{}
	}
	http.ServeContent(w, r, name, modTime, f)
	return true
}

// serveWindowFullGet streams a >32 MiB non-Range GET via the 4 MiB (8-chunk) in-memory sliding window
// with zero bytes written to <mediaDir>/.sparse/ or persistent cache (M12 #2).
func (m *Manager) serveWindowFullGet(w http.ResponseWriter, r *http.Request, asset store.MediaAssetRecord) {
	cf := m.effectiveChunkFetcher()
	if cf == nil {
		http.Error(w, "large media streaming is unavailable for this engine", http.StatusRequestEntityTooLarge)
		return
	}

	rc := newWindowStreamReaderWithTimeout(r.Context(), cf, asset, 0, asset.SizeBytes, m.sparseCache.chunkTimeout)
	defer func() { _ = rc.Close() }()

	ct := effectiveMIME(asset.MIMEType, asset.Ext)
	// M4: Defer committing 200 OK until first payload bytes arrive. On a known non-empty file
	// (asset.SizeBytes > 0), even a wrapped/bare io.EOF before any bytes MUST return 502 (NEVER empty 200!).
	var firstBuf [32 * 1024]byte
	n, firstErr := rc.Read(firstBuf[:])
	if n == 0 && firstErr != nil && (!errors.Is(firstErr, io.EOF) || asset.SizeBytes > 0) {
		if r.Context().Err() == nil {
			writeUpstreamStreamError(w, firstErr)
		}
		return
	}

	w.Header().Set("Content-Type", ct)
	w.Header().Set("Accept-Ranges", "bytes")
	if asset.SizeBytes > 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(asset.SizeBytes, 10))
	}
	w.WriteHeader(http.StatusOK)
	if n > 0 {
		if _, wErr := w.Write(firstBuf[:n]); wErr != nil {
			return
		}
	}
	if firstErr == nil {
		_, _ = io.Copy(w, rc)
	}
}

// serveSparseRange serves an HTTP Range request using the single bounded sparse-file cache (<mediaDir>/.sparse/)
// with P0 bounded 8-chunk sliding window, P1 MP4/MOV/M4V moov prefetch, and P2 sequential lookahead.
func (m *Manager) serveSparseRange(w http.ResponseWriter, r *http.Request, asset store.MediaAssetRecord, promotable bool) {
	cf := m.effectiveChunkFetcher()
	if cf == nil {
		http.Error(w, "large media streaming is unavailable for this engine", http.StatusRequestEntityTooLarge)
		return
	}

	rangeHdr := strings.TrimSpace(r.Header.Get("Range"))
	start, end, ok := parseSingleByteRange(rangeHdr, asset.SizeBytes)
	if !ok {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", asset.SizeBytes))
		http.Error(w, "invalid range", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	sf, promotedNow, err := m.sparseCache.getOrCreateFile(r.Context(), asset, cf, promotable)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		http.Error(w, "sparse cache init failed", http.StatusInternalServerError)
		return
	}
	if promotedNow {
		if latest, found, gErr := m.store.GetMediaAssetByFileID(r.Context(), asset.FileID); gErr == nil && found && latest.Status == store.MediaStatusCached && latest.LocalPath != "" {
			if m.tryServeCachedFile(w, r, latest) {
				return
			}
		}
		sf, _, err = m.sparseCache.getOrCreateFile(r.Context(), asset, cf, promotable)
		if err != nil {
			http.Error(w, "sparse cache init failed", http.StatusInternalServerError)
			return
		}
	}

	sf.mu.Lock()
	sf.activeReaders++
	sf.mu.Unlock()

	var curBacking *sparseBacking
	defer func() {
		m.sparseCache.finishReader(sf, curBacking)
	}()

	totalSize := asset.SizeBytes
	length := end - start + 1
	ps := sf.chunkSize
	firstChunk := start / ps
	lastReqChunk := end / ps
	ct := effectiveMIME(asset.MIMEType, asset.Ext)

	headersSent := false
	sendHeaders := func() {
		if headersSent {
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, totalSize))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		// Intentionally omit Last-Modified and NEVER emit Cache-Control: no-store.
		w.WriteHeader(http.StatusPartialContent)
		headersSent = true
	}

	for curChunk := firstChunk; curChunk <= lastReqChunk; curChunk++ {
		var chunkData []byte
		for {
			// 1. Fast path: if we already hold a ref to curBacking and it contains curChunk, read directly!
			if curBacking != nil {
				data, hit, rErr := curBacking.readChunk(curChunk)
				if rErr != nil {
					if !headersSent && r.Context().Err() == nil {
						http.Error(w, "sparse cache read failed", http.StatusInternalServerError)
					}
					return
				}
				if hit {
					chunkData = data
					break
				}
			}

			// 2. Check sf's current backing (acquiring a ref if different from curBacking).
			var nextBacking *sparseBacking
			sf.mu.Lock()
			if sf.backing != nil && sf.backing != curBacking && sf.backing.hasChunk(curChunk) {
				nextBacking = sf.backing
				nextBacking.mu.Lock()
				nextBacking.activeRefs++
				nextBacking.mu.Unlock()
			}
			sf.mu.Unlock()

			if nextBacking != nil {
				if curBacking != nil {
					m.sparseCache.releaseBacking(curBacking)
				}
				curBacking = nextBacking
				data, hit, rErr := curBacking.readChunk(curChunk)
				if rErr != nil {
					if !headersSent && r.Context().Err() == nil {
						http.Error(w, "sparse cache read failed", http.StatusInternalServerError)
					}
					return
				}
				if hit {
					chunkData = data
					break
				}
			}

			// 3. Before scheduling/waiting for a missing chunk, release curBacking if it doesn't have curChunk
			// so single-stream rotation frees retired disk blocks immediately!
			if curBacking != nil {
				m.sparseCache.releaseBacking(curBacking)
				curBacking = nil
			}

			// Schedule bounded P0 window (+ P1 moov on chunk 0 + P2 lookahead) and wait for curChunk.
			waiter, readyNow := sf.scheduleForRange(curChunk, lastReqChunk)
			if readyNow {
				continue
			}
			if waiter == nil {
				// File was promoted or closed concurrently; check if now cached on disk.
				if !headersSent {
					if latest, found, gErr := m.store.GetMediaAssetByFileID(r.Context(), asset.FileID); gErr == nil && found && latest.Status == store.MediaStatusCached && latest.LocalPath != "" {
						if m.tryServeCachedFile(w, r, latest) {
							return
						}
					}
					http.Error(w, "upstream ranged stream interrupted", http.StatusBadGateway)
				}
				return
			}

			select {
			case <-waiter.done:
			case <-r.Context().Done():
				return
			case <-m.serviceCtx.Done():
				if !headersSent {
					http.Error(w, "upstream ranged stream interrupted", http.StatusServiceUnavailable)
				}
				return
			}

			if waiter.err != nil {
				if !headersSent && r.Context().Err() == nil {
					writeUpstreamStreamError(w, waiter.err)
				}
				return
			}
			// M2: If disk cap was pinned by active readers, worker delivered chunk directly in memory!
			if len(waiter.data) > 0 {
				chunkData = waiter.data
				break
			}
			// Chunk committed to sf.backing -> loop to acquire ref and read!
		}

		chunkByteStart := curChunk * ps
		sliceStart := max(start, chunkByteStart) - chunkByteStart
		sliceEnd := min(end+1, chunkByteStart+int64(len(chunkData))) - chunkByteStart
		if sliceEnd > sliceStart {
			sendHeaders()
			if _, wErr := w.Write(chunkData[sliceStart:sliceEnd]); wErr != nil {
				return
			}
		}
	}
}

func writeUpstreamStreamError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		http.Error(w, "upstream stream timed out", http.StatusGatewayTimeout)
	case botapi.KindOf(err) == botapi.ErrKindTooLarge:
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case botapi.KindOf(err) == botapi.ErrKindNotFound:
		http.Error(w, "upstream media not found", http.StatusNotFound)
	default:
		http.Error(w, "upstream ranged stream failed", http.StatusBadGateway)
	}
}

type cacheResult struct {
	localPath string
	mimeType  string
}

func (m *Manager) ensureCached(reqCtx context.Context, asset store.MediaAssetRecord) (string, string, error) {
	ch := m.sf.DoChan(asset.FileID, func() (any, error) {
		return m.downloadAndCache(asset)
	})

	timer := time.NewTimer(m.requestWaitTimeout)
	defer timer.Stop()

	select {
	case res := <-ch:
		if res.Err != nil {
			return "", "", res.Err
		}
		cr := res.Val.(cacheResult)
		return cr.localPath, cr.mimeType, nil
	case <-reqCtx.Done():
		return "", "", reqCtx.Err()
	case <-timer.C:
		return "", "", context.DeadlineExceeded
	}
}

type boundedWriterAt struct {
	dst   io.WriterAt
	limit int64
}

func (b *boundedWriterAt) WriteAt(p []byte, off int64) (int, error) {
	if b.limit > 0 && off+int64(len(p)) > b.limit {
		return 0, &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("downloaded file exceeds local cache threshold %d", b.limit),
		}
	}
	return b.dst.WriteAt(p, off)
}

func (m *Manager) downloadAndCache(asset store.MediaAssetRecord) (cacheResult, error) {
	ctx := m.serviceCtx

	// Re-check DB/disk inside singleflight in case a previous call just completed.
	if latest, ok, err := m.store.GetMediaAssetByFileID(ctx, asset.FileID); err == nil && ok {
		asset = latest
		if latest.Status == store.MediaStatusCached && latest.LocalPath != "" {
			if _, statErr := os.Stat(latest.LocalPath); statErr == nil {
				return cacheResult{
					localPath: latest.LocalPath,
					mimeType:  effectiveMIME(latest.MIMEType, latest.Ext),
				}, nil
			}
		}
	}

	// Derived CAF voice assets (SPEC v2.1 §3.4 / C-5) MUST always fetch via their original Ogg
	// source record (tg:doc:<id> / bot:<uid>) so post-eviction re-fetches never use CAF size_bytes.
	if asset.Kind == "voice_caf" {
		return m.buildAndCacheVoiceCAF(ctx, asset)
	}

	// NB #11: If an active sparse file already exists for this <=32 MiB asset, finish its missing
	// chunks and promote atomically instead of starting a duplicate full-file download!
	if asset.SizeBytes > 0 && asset.SizeBytes <= m.cacheThreshold && m.sparseCache.HasActiveFile(asset.FileID) {
		if cf := m.effectiveChunkFetcher(); cf != nil {
			if promotedPath, mimeType, handled, err := m.sparseCache.completeAndPromote(ctx, asset, cf); handled {
				if err != nil {
					if botapi.KindOf(err) == botapi.ErrKindTooLarge {
						_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusTooLarge)
					} else {
						_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusFailed)
					}
					return cacheResult{}, err
				}
				return cacheResult{
					localPath: promotedPath,
					mimeType:  mimeType,
				}, nil
			}
		}
	}

	fetcher := m.getFetcher()
	if fetcher == nil {
		return cacheResult{}, fmt.Errorf("media: no upstream fetcher configured")
	}

	m.inFlightMu.Lock()
	tmp, err := os.CreateTemp(m.mediaDir, "."+asset.FileID+".tmp-*")
	if err != nil {
		m.inFlightMu.Unlock()
		return cacheResult{}, fmt.Errorf("media: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	m.inFlightTemps[filepath.Clean(tmpPath)] = struct{}{}
	m.inFlightMu.Unlock()
	defer m.untrackInFlightTemp(tmpPath)
	cleanupTmp := func() { _ = os.Remove(tmpPath) }

	if err := tmp.Chmod(config.FilePerm); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return cacheResult{}, fmt.Errorf("media: chmod temp file: %w", err)
	}

	var (
		written   int64
		fetchedCT string
		shaHex    string
	)

	if pf, ok := fetcher.(ParallelFetcher); ok {
		// Parallel full-file download via WriterAt (M11 #3 & M1): enforce exact contiguous [0, expected) coverage!
		bw := &boundedWriterAt{dst: tmp, limit: m.cacheThreshold}
		tracker := &trackingWriterAt{dst: bw}
		n, ct, dlErr := pf.FetchToWriterAt(ctx, asset, tracker)
		if dlErr == nil {
			covered, covErr := tracker.completeCoverage(asset.SizeBytes)
			if covErr != nil {
				dlErr = covErr
			} else if n == 0 && covered > 0 {
				n = covered
			} else if asset.SizeBytes > 0 && covered != asset.SizeBytes {
				dlErr = fmt.Errorf("media: incomplete parallel write for %s (covered %d, expected %d)", asset.FileID, covered, asset.SizeBytes)
			}
		}
		if dlErr != nil {
			_ = tmp.Close()
			cleanupTmp()
			if botapi.KindOf(dlErr) == botapi.ErrKindTooLarge {
				_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusTooLarge)
			} else if !errors.Is(dlErr, errIncompleteCoverage) {
				// M1: Leave status as pending on transient incomplete/truncated parallel coverage errors!
				_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusFailed)
			}
			return cacheResult{}, dlErr
		}
		if asset.SizeBytes > 0 && n != asset.SizeBytes {
			_ = tmp.Close()
			cleanupTmp()
			return cacheResult{}, fmt.Errorf("media: %w for %s (got %d bytes, expected %d)", errIncompleteCoverage, asset.FileID, n, asset.SizeBytes)
		}
		if n > m.cacheThreshold {
			_ = tmp.Close()
			cleanupTmp()
			_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusTooLarge)
			return cacheResult{}, &botapi.APIError{
				Kind:        botapi.ErrKindTooLarge,
				Description: fmt.Sprintf("downloaded file %d bytes exceeds local cache threshold %d", n, m.cacheThreshold),
			}
		}
		if _, sErr := tmp.Seek(0, io.SeekStart); sErr != nil {
			_ = tmp.Close()
			cleanupTmp()
			return cacheResult{}, sErr
		}
		hasher := sha256.New()
		if _, hErr := io.Copy(hasher, io.LimitReader(tmp, n)); hErr != nil {
			_ = tmp.Close()
			cleanupTmp()
			return cacheResult{}, hErr
		}
		syncErr := tmp.Sync()
		closeErr := tmp.Close()
		if syncErr != nil {
			cleanupTmp()
			return cacheResult{}, syncErr
		}
		if closeErr != nil {
			cleanupTmp()
			return cacheResult{}, closeErr
		}
		written = n
		fetchedCT = ct
		shaHex = hex.EncodeToString(hasher.Sum(nil))
	} else {
		fetched, err := fetcher.Fetch(ctx, asset)
		if err != nil {
			_ = tmp.Close()
			cleanupTmp()
			if botapi.KindOf(err) == botapi.ErrKindTooLarge {
				_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusTooLarge)
			} else {
				_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusFailed)
			}
			return cacheResult{}, err
		}
		defer func() { _ = fetched.Body.Close() }()

		hasher := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(fetched.Body, m.cacheThreshold+1))
		syncErr := tmp.Sync()
		closeErr := tmp.Close()
		if copyErr != nil {
			cleanupTmp()
			if botapi.KindOf(copyErr) == botapi.ErrKindTooLarge {
				_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusTooLarge)
			}
			return cacheResult{}, copyErr
		}
		if fetched.SizeBytes > 0 && n != fetched.SizeBytes {
			cleanupTmp()
			_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusFailed)
			return cacheResult{}, fmt.Errorf("media: truncated download for %s (got %d bytes, expected %d)", asset.FileID, n, fetched.SizeBytes)
		}
		if n > m.cacheThreshold {
			cleanupTmp()
			_ = m.store.MarkMediaStatus(ctx, asset.FileID, store.MediaStatusTooLarge)
			return cacheResult{}, &botapi.APIError{
				Kind:        botapi.ErrKindTooLarge,
				Description: fmt.Sprintf("downloaded file %d bytes exceeds local cache threshold %d", n, m.cacheThreshold),
			}
		}
		if syncErr != nil {
			cleanupTmp()
			return cacheResult{}, syncErr
		}
		if closeErr != nil {
			cleanupTmp()
			return cacheResult{}, closeErr
		}
		written = n
		fetchedCT = fetched.ContentType
		shaHex = hex.EncodeToString(hasher.Sum(nil))
	}

	mimeType := strings.TrimSpace(asset.MIMEType)
	if mimeType == "" {
		mimeType = strings.TrimSpace(fetchedCT)
	}
	if asset.Kind == "thumb" {
		if f, oErr := os.Open(tmpPath); oErr == nil {
			var hdr [512]byte
			n, _ := f.Read(hdr[:])
			_ = f.Close()
			if detected := sniffImageMIME(hdr[:n]); detected != "" {
				mimeType = detected
			}
		}
	}
	ext := normalizeExt(asset.Ext, asset.FileName, mimeType, asset.Kind)
	finalPath, err := m.commitFileToCache(ctx, asset, tmpPath, written, shaHex, mimeType, ext)
	if err != nil {
		return cacheResult{}, err
	}

	m.evictIfNeeded(ctx, asset.FileID)

	return cacheResult{
		localPath: finalPath,
		mimeType:  effectiveMIME(mimeType, ext),
	}, nil
}

func (m *Manager) resolveVoiceCAFSource(ctx context.Context, cafAsset store.MediaAssetRecord) (store.MediaAssetRecord, error) {
	srcKey, ok := strings.CutSuffix(cafAsset.SourceKey, ":caf")
	if !ok || srcKey == "" {
		return store.MediaAssetRecord{}, &botapi.APIError{
			Kind:        botapi.ErrKindNotFound,
			Description: fmt.Sprintf("voice_caf %s has invalid source key %q", cafAsset.FileID, cafAsset.SourceKey),
		}
	}
	srcAsset, found, err := m.store.GetMediaAssetBySourceKey(ctx, srcKey)
	if err != nil {
		return store.MediaAssetRecord{}, err
	}
	if !found || srcAsset.FileID == cafAsset.FileID {
		return store.MediaAssetRecord{}, &botapi.APIError{
			Kind:        botapi.ErrKindNotFound,
			Description: fmt.Sprintf("voice_caf %s source ogg asset %q not found", cafAsset.FileID, srcKey),
		}
	}
	return srcAsset, nil
}

// streamRemuxLargeVoiceCAFInMemory streams a >32 MiB Ogg/Opus voice asset via the 4 MiB sliding-window
// ChunkFetcher reader (or Fetch fallback) and remuxes to CoreAudio CAF entirely in memory with ZERO
// temporary files written to disk or TMPDIR (R7 / M7 / Opus R2 §3 Wave 2 #3).
func (m *Manager) streamRemuxLargeVoiceCAFInMemory(
	ctx context.Context,
	cafAsset store.MediaAssetRecord,
	srcAsset store.MediaAssetRecord,
) ([]byte, error) {
	if srcAsset.SizeBytes > MaxVoiceCAFRemuxBytes {
		return nil, &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("voice_caf %s source ogg (%d bytes) exceeds %d byte streaming remux cap", cafAsset.FileID, srcAsset.SizeBytes, MaxVoiceCAFRemuxBytes),
		}
	}

	var (
		srcRC io.ReadCloser
		err   error
	)
	if cf := m.effectiveChunkFetcher(); cf != nil {
		length := srcAsset.SizeBytes
		if length <= 0 {
			length = -1
		}
		srcRC = newWindowStreamReaderWithTimeout(ctx, cf, srcAsset, 0, length, m.sparseCache.chunkTimeout)
	} else if fetcher := m.getFetcher(); fetcher != nil {
		var fetched FetchResult
		fetched, err = fetcher.Fetch(ctx, srcAsset)
		if err == nil {
			srcRC = fetched.Body
		}
	} else {
		return nil, fmt.Errorf("media: no upstream fetcher configured for large voice_caf")
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = srcRC.Close() }()

	cafBytes, inputBytes, muxErr := OggOpusStreamToCAF(io.LimitReader(srcRC, MaxVoiceCAFRemuxBytes+1))
	if inputBytes > MaxVoiceCAFRemuxBytes {
		return nil, &botapi.APIError{
			Kind:        botapi.ErrKindTooLarge,
			Description: fmt.Sprintf("voice_caf %s source ogg exceeded %d byte streaming remux cap", cafAsset.FileID, MaxVoiceCAFRemuxBytes),
		}
	}
	if muxErr != nil {
		return nil, fmt.Errorf("media: stream-remux large ogg to caf for %s: %w", cafAsset.FileID, muxErr)
	}
	if srcAsset.SizeBytes > 0 && inputBytes != srcAsset.SizeBytes {
		return nil, fmt.Errorf("media: truncated large ogg stream for %s (got %d bytes, expected %d)", cafAsset.FileID, inputBytes, srcAsset.SizeBytes)
	}
	return cafBytes, nil
}

func (m *Manager) serveLargeVoiceCAF(w http.ResponseWriter, r *http.Request, cafAsset, srcAsset store.MediaAssetRecord) {
	cafBytes, err := m.streamRemuxLargeVoiceCAFInMemory(r.Context(), cafAsset, srcAsset)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			return
		case errors.Is(err, context.DeadlineExceeded):
			http.Error(w, "large voice caf remux timed out", http.StatusGatewayTimeout)
			return
		case botapi.KindOf(err) == botapi.ErrKindTooLarge:
			http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
			return
		case botapi.KindOf(err) == botapi.ErrKindNotFound:
			http.Error(w, "upstream media not found", http.StatusNotFound)
			return
		default:
			http.Error(w, "large voice caf stream failed", http.StatusBadGateway)
			return
		}
	}

	w.Header().Set("Content-Type", "audio/x-caf")
	name := cafAsset.FileID + ".caf"
	// Pass zero modtime so http.ServeContent omits Last-Modified (R2 M1).
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(cafBytes))
}

func (m *Manager) openLargeVoiceCAF(ctx context.Context, cafAsset, srcAsset store.MediaAssetRecord) (io.ReadCloser, string, error) {
	cafBytes, err := m.streamRemuxLargeVoiceCAFInMemory(ctx, cafAsset, srcAsset)
	if err != nil {
		return nil, "", err
	}
	return io.NopCloser(bytes.NewReader(cafBytes)), "audio/x-caf", nil
}

func (m *Manager) buildAndCacheVoiceCAF(ctx context.Context, cafAsset store.MediaAssetRecord) (cacheResult, error) {
	srcAsset, err := m.resolveVoiceCAFSource(ctx, cafAsset)
	if err != nil {
		return cacheResult{}, err
	}

	var oggBytes []byte
	if srcAsset.Status == store.MediaStatusCached && srcAsset.LocalPath != "" {
		if data, readErr := os.ReadFile(srcAsset.LocalPath); readErr == nil && len(data) > 0 {
			oggBytes = data
			_ = m.store.TouchMediaAsset(ctx, srcAsset.FileID, m.now().UnixMilli())
		} else {
			m.sparseCache.InvalidateFile(srcAsset.FileID)
			_ = m.store.MarkMediaStatus(ctx, srcAsset.FileID, store.MediaStatusEvicted)
			srcAsset.Status = store.MediaStatusEvicted
			srcAsset.LocalPath = ""
		}
	}

	if len(oggBytes) == 0 {
		srcPath, _, fetchErr := m.ensureCached(ctx, srcAsset)
		if fetchErr != nil {
			if botapi.KindOf(fetchErr) == botapi.ErrKindTooLarge {
				_ = m.store.MarkMediaStatus(ctx, cafAsset.FileID, store.MediaStatusTooLarge)
			} else {
				_ = m.store.MarkMediaStatus(ctx, cafAsset.FileID, store.MediaStatusFailed)
			}
			return cacheResult{}, fetchErr
		}
		data, readErr := os.ReadFile(srcPath)
		if readErr != nil {
			return cacheResult{}, fmt.Errorf("media: read cached source ogg %s: %w", srcAsset.FileID, readErr)
		}
		oggBytes = data
	}

	cafBytes, muxErr := OggOpusToCAF(oggBytes)
	if muxErr != nil {
		_ = m.store.MarkMediaStatus(ctx, cafAsset.FileID, store.MediaStatusFailed)
		return cacheResult{}, fmt.Errorf("media: remux ogg to caf for %s: %w", cafAsset.FileID, muxErr)
	}

	mimeType := "audio/x-caf"
	ext := "caf"
	finalPath := filepath.Join(m.mediaDir, cafAsset.FileID+"."+ext)

	m.inFlightMu.Lock()
	tmp, err := os.CreateTemp(m.mediaDir, "."+cafAsset.FileID+".tmp-*")
	if err != nil {
		m.inFlightMu.Unlock()
		return cacheResult{}, fmt.Errorf("media: create caf temp file: %w", err)
	}
	tmpPath := tmp.Name()
	m.inFlightTemps[filepath.Clean(tmpPath)] = struct{}{}
	m.inFlightMu.Unlock()
	defer m.untrackInFlightTemp(tmpPath)
	cleanupTmp := func() { _ = os.Remove(tmpPath) }

	if err := tmp.Chmod(config.FilePerm); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return cacheResult{}, err
	}
	if _, err := tmp.Write(cafBytes); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return cacheResult{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanupTmp()
		return cacheResult{}, err
	}
	if err := tmp.Close(); err != nil {
		cleanupTmp()
		return cacheResult{}, err
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		cleanupTmp()
		return cacheResult{}, fmt.Errorf("media: rename cached caf file: %w", err)
	}

	sum := sha256.Sum256(cafBytes)
	shaHex := hex.EncodeToString(sum[:])
	nowMS := m.now().UnixMilli()
	if err := m.store.MarkMediaCached(ctx, cafAsset.FileID, finalPath, int64(len(cafBytes)), shaHex, mimeType, ext, nowMS); err != nil {
		return cacheResult{}, err
	}

	m.evictIfNeeded(ctx, cafAsset.FileID)

	return cacheResult{
		localPath: finalPath,
		mimeType:  mimeType,
	}, nil
}

func (m *Manager) evictIfNeeded(ctx context.Context, protectFileID string) {
	if m.quotaBytes <= 0 {
		return
	}
	m.evictMu.Lock()
	defer m.evictMu.Unlock()

	total, err := m.store.TotalCachedMediaBytes(ctx)
	if err != nil {
		return
	}
	highWatermark := m.quotaBytes * lruHighWatermarkPct / 100
	if total <= highWatermark {
		return
	}
	lowWatermark := m.quotaBytes * lruLowWatermarkPct / 100

	candidates, err := m.store.ListLRUCachedMedia(ctx)
	if err != nil {
		return
	}
	for _, item := range candidates {
		if total <= lowWatermark {
			break
		}
		if item.FileID == protectFileID {
			continue
		}
		if item.LocalPath != "" {
			_ = os.Remove(item.LocalPath)
		}
		m.sparseCache.InvalidateFile(item.FileID)
		if err := m.store.MarkMediaStatus(ctx, item.FileID, store.MediaStatusEvicted); err == nil {
			total -= item.SizeBytes
			if total < 0 {
				total = 0
			}
		}
	}
}

// Clean removes either cached media files ("media_cache") or leftover temp/sparse files ("temp_files").
func (m *Manager) Clean(ctx context.Context, target string, olderThanDays int) (CleanStats, error) {
	m.evictMu.Lock()
	defer m.evictMu.Unlock()

	var stats CleanStats
	switch target {
	case "temp_files":
		entries, err := os.ReadDir(m.mediaDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return stats, nil
			}
			return stats, err
		}
		cutoff := time.Time{}
		if olderThanDays > 0 {
			cutoff = m.now().Add(-time.Duration(olderThanDays) * 24 * time.Hour)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.Contains(entry.Name(), ".tmp-") {
				continue
			}
			fullPath := filepath.Join(m.mediaDir, entry.Name())
			if m.isInFlightTemp(fullPath) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			if !cutoff.IsZero() && info.ModTime().After(cutoff) {
				continue
			}
			if err := os.Remove(fullPath); err == nil {
				stats.FreedBytes += info.Size()
				stats.RemovedFiles++
			}
		}
		sparseFreed, sparseRemoved := m.sparseCache.CleanIdle(olderThanDays, true)
		stats.FreedBytes += sparseFreed
		stats.RemovedFiles += sparseRemoved
		return stats, nil

	case "media_cache":
		var cutoffMS int64
		if olderThanDays > 0 {
			cutoffMS = m.now().Add(-time.Duration(olderThanDays) * 24 * time.Hour).UnixMilli()
		}
		items, err := m.store.ListCachedMediaOlderThan(ctx, cutoffMS)
		if err != nil {
			return stats, err
		}
		for _, item := range items {
			size := item.SizeBytes
			if item.LocalPath != "" {
				if info, statErr := os.Stat(item.LocalPath); statErr == nil {
					size = info.Size()
				}
				_ = os.Remove(item.LocalPath)
			}
			m.sparseCache.InvalidateFile(item.FileID)
			if err := m.store.MarkMediaStatus(ctx, item.FileID, store.MediaStatusEvicted); err == nil {
				stats.FreedBytes += size
				stats.RemovedFiles++
			}
		}
		if olderThanDays <= 0 {
			_, _ = m.sparseCache.CleanIdle(0, false)
		}
		return stats, nil

	default:
		return stats, fmt.Errorf("unsupported clean target %q (use media_cache or temp_files)", target)
	}
}

func (m *Manager) untrackInFlightTemp(path string) {
	m.inFlightMu.Lock()
	delete(m.inFlightTemps, filepath.Clean(path))
	m.inFlightMu.Unlock()
}

func (m *Manager) isInFlightTemp(path string) bool {
	m.inFlightMu.Lock()
	_, ok := m.inFlightTemps[filepath.Clean(path)]
	m.inFlightMu.Unlock()
	return ok
}

func parseFileIDFromPath(rawPath string) (string, error) {
	rawPath = strings.TrimLeft(rawPath, "/")
	if rawPath == "" {
		return "", fmt.Errorf("empty path")
	}
	parsed, err := mediaref.Parse("media://" + rawPath)
	if err != nil {
		return "", err
	}
	return parsed.FileID, nil
}

func parseSingleByteRange(header string, size int64) (start, end int64, ok bool) {
	if size <= 0 {
		return 0, 0, false
	}
	spec, found := strings.CutPrefix(header, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	startStr, endStr, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, 0, false
	}
	startStr = strings.TrimSpace(startStr)
	endStr = strings.TrimSpace(endStr)

	if startStr == "" {
		// Suffix range: bytes=-N
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix >= size {
			return 0, size - 1, true
		}
		return size - suffix, size - 1, true
	}

	s, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || s < 0 || s >= size {
		return 0, 0, false
	}
	if endStr == "" {
		return s, size - 1, true
	}
	e, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || e < s {
		return 0, 0, false
	}
	if e >= size {
		e = size - 1
	}
	return s, e, true
}

func effectiveMIME(mimeType, ext string) string {
	if strings.TrimSpace(mimeType) != "" {
		return mimeType
	}
	if ext != "" {
		if t := mime.TypeByExtension("." + ext); t != "" {
			return t
		}
	}
	return "application/octet-stream"
}

func isStreamableMediaMIME(mimeType string) bool {
	normalized := strings.ToLower(strings.TrimSpace(mimeType))
	return strings.HasPrefix(normalized, "video/") ||
		strings.HasPrefix(normalized, "audio/") ||
		normalized == "image/gif" ||
		strings.HasPrefix(normalized, "image/gif;")
}

func isAlwaysDiskFirstKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case model.MediaTypeVoice, model.MediaTypeSticker, "voice_caf":
		return true
	default:
		return false
	}
}

func normalizeExt(ext, fileName, mimeType, kind string) string {
	candidate := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(ext)), ".")
	if candidate == "" && fileName != "" {
		candidate = strings.TrimPrefix(strings.ToLower(filepath.Ext(fileName)), ".")
	}
	if candidate == "" && mimeType != "" {
		if exts, err := mime.ExtensionsByType(mimeType); err == nil && len(exts) > 0 {
			candidate = strings.TrimPrefix(strings.ToLower(exts[0]), ".")
		}
	}
	if candidate == "" {
		switch kind {
		case model.MediaTypeImage, "avatar", "thumb":
			candidate = "jpg"
		case model.MediaTypeVideo:
			candidate = "mp4"
		case model.MediaTypeVoice:
			candidate = "ogg"
		case "voice_caf":
			candidate = "caf"
		case model.MediaTypeSticker:
			candidate = "webp"
		default:
			candidate = "bin"
		}
	}
	// Strip unsafe characters so mediaref.Parse always validates it cleanly.
	var b strings.Builder
	for _, r := range candidate {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "bin"
	}
	if len(out) > 16 {
		out = out[:16]
	}
	return out
}
