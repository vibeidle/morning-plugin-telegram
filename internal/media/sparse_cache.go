package media

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

const (
	// DefaultSparseChunkSize is the aligned chunk size for sparse media caching (512 KiB).
	DefaultSparseChunkSize int64 = MTProtoDownloadPartSize

	// DefaultMaxSparseDiskBytes caps total bytes written across ALL live .sparse files (512 MiB, M12 #3).
	DefaultMaxSparseDiskBytes int64 = 512 << 20

	// DefaultSparseIdleTTL controls idle cleanup of unreferenced .sparse files.
	DefaultSparseIdleTTL = 3 * time.Minute

	// DefaultChunkFetchTimeout bounds each service-level chunk fetch (< host 60s timeout, NB #2).
	DefaultChunkFetchTimeout = 25 * time.Second

	// sparseMaxWorkersPerFile is the per-file concurrent chunk download limit (8 chunks).
	sparseMaxWorkersPerFile = 8

	// sparseP0WindowChunks bounds how many chunks ahead of the client's current written chunk P0 schedules (M12 #1).
	sparseP0WindowChunks int64 = 8

	// sparseP2LookaheadChunks bounds sequential lookahead chunks after current playback offset (P2).
	sparseP2LookaheadChunks int64 = 3

	// windowStreamChunks is the in-memory sliding window size for non-Range >32 MiB full GET / OpenLocal / large CAF remux (8 × 512 KiB = 4 MiB).
	windowStreamChunks = 8

	sparseDirName = ".sparse"
)

// streamFetcherChunkAdapter adapts a legacy StreamFetcher (OpenStream) into ChunkFetcher.
type streamFetcherChunkAdapter struct {
	sf        StreamFetcher
	chunkSize int64
}

func (a *streamFetcherChunkAdapter) ChunkSize() int64 {
	if a.chunkSize > 0 {
		return a.chunkSize
	}
	if psf, ok := a.sf.(interface{ StreamPartSize() int64 }); ok {
		if ps := psf.StreamPartSize(); ps > 0 {
			return ps
		}
	}
	return DefaultSparseChunkSize
}

func (a *streamFetcherChunkAdapter) FetchChunk(ctx context.Context, asset store.MediaAssetRecord, chunkIdx int64) ([]byte, string, error) {
	ps := a.ChunkSize()
	offset := chunkIdx * ps
	if asset.SizeBytes > 0 && offset >= asset.SizeBytes {
		return nil, "", io.EOF
	}
	expected := ps
	if asset.SizeBytes > 0 && offset+expected > asset.SizeBytes {
		expected = asset.SizeBytes - offset
	}
	rc, _, ct, err := a.sf.OpenStream(ctx, asset, offset, expected)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, expected))
	if err != nil {
		return nil, "", err
	}
	if asset.SizeBytes > 0 && int64(len(data)) != expected {
		return nil, "", fmt.Errorf("media: short chunk %d for %s: got %d want %d", chunkIdx, asset.FileID, len(data), expected)
	}
	return data, ct, nil
}

// windowStreamReader implements a bounded 4 MiB (8-chunk) in-memory sliding-window io.ReadCloser
// backed by ChunkFetcher. It writes zero bytes to disk and serves >32 MiB non-Range full GETs,
// OpenLocal, and >32 MiB voice_caf streaming remuxes (M12 #2 & Opus R2 §3 Wave 2 #3).
type windowStreamReader struct {
	ctx          context.Context
	cancel       context.CancelFunc
	stopWatch    func() bool
	cf           ChunkFetcher
	asset        store.MediaAssetRecord
	chunkSize    int64
	chunkTimeout time.Duration
	startOff     int64
	endExcl      int64 // <= 0 when total size unknown and length < 0
	knownEnd     bool
	firstChunk   int64
	lastChunk    int64 // inclusive when knownEnd

	mu        sync.Mutex
	cond      *sync.Cond
	ready     map[int64][]byte
	inflight  map[int64]struct{}
	nextSched int64
	curChunk  int64
	curBuf    []byte
	curPos    int
	firstSkip int64
	bytesLeft int64 // >= 0 when length bounded
	hasLenCap bool
	eof       bool
	err       error
	closed    bool
	wg        sync.WaitGroup
}

func newWindowStreamReader(ctx context.Context, cf ChunkFetcher, asset store.MediaAssetRecord, offset, length int64) io.ReadCloser {
	return newWindowStreamReaderWithTimeout(ctx, cf, asset, offset, length, DefaultChunkFetchTimeout)
}

func newWindowStreamReaderWithTimeout(ctx context.Context, cf ChunkFetcher, asset store.MediaAssetRecord, offset, length int64, chunkTimeout time.Duration) io.ReadCloser {
	if offset < 0 {
		offset = 0
	}
	ps := cf.ChunkSize()
	if ps <= 0 {
		ps = DefaultSparseChunkSize
	}
	if chunkTimeout <= 0 {
		chunkTimeout = DefaultChunkFetchTimeout
	}

	rCtx, cancel := context.WithCancel(ctx)
	r := &windowStreamReader{
		ctx:          rCtx,
		cancel:       cancel,
		cf:           cf,
		asset:        asset,
		chunkSize:    ps,
		chunkTimeout: chunkTimeout,
		startOff:     offset,
		ready:        make(map[int64][]byte, windowStreamChunks),
		inflight:     make(map[int64]struct{}, windowStreamChunks),
	}
	r.cond = sync.NewCond(&r.mu)
	r.stopWatch = context.AfterFunc(rCtx, func() {
		r.mu.Lock()
		r.cond.Broadcast()
		r.mu.Unlock()
	})

	if length >= 0 {
		r.hasLenCap = true
		r.bytesLeft = length
	}
	if asset.SizeBytes > 0 {
		end := asset.SizeBytes
		if length >= 0 && offset+length < end {
			end = offset + length
		}
		r.endExcl = end
		r.knownEnd = true
		if offset >= end {
			r.eof = true
			return r
		}
		r.firstChunk = offset / ps
		r.lastChunk = (end - 1) / ps
		r.firstSkip = offset - r.firstChunk*ps
		r.curChunk = r.firstChunk
		r.nextSched = r.firstChunk
		r.mu.Lock()
		r.fillWindowLocked()
		r.mu.Unlock()
	} else {
		// Unknown size: sequential single-chunk window to avoid requesting past EOF.
		r.firstChunk = offset / ps
		r.firstSkip = offset - r.firstChunk*ps
		r.curChunk = r.firstChunk
		r.nextSched = r.firstChunk
		r.mu.Lock()
		r.fillWindowLocked()
		r.mu.Unlock()
	}
	return r
}

func (r *windowStreamReader) fillWindowLocked() {
	if r.closed || r.eof || r.err != nil {
		return
	}
	maxAhead := int64(windowStreamChunks)
	if !r.knownEnd {
		maxAhead = 1
	}
	windowLimit := r.curChunk + maxAhead - 1
	if r.knownEnd && windowLimit > r.lastChunk {
		windowLimit = r.lastChunk
	}
	for r.nextSched <= windowLimit && len(r.inflight) < int(maxAhead) {
		idx := r.nextSched
		r.nextSched++
		r.inflight[idx] = struct{}{}
		r.wg.Add(1)
		go r.fetchOne(idx)
	}
}

func (r *windowStreamReader) fetchOne(idx int64) {
	defer r.wg.Done()
	// M4: Enforce per-chunk timeout on every window FetchChunk call (< host 60s timeout).
	fetchCtx, cancel := context.WithTimeout(r.ctx, r.chunkTimeout)
	data, _, err := r.cf.FetchChunk(fetchCtx, r.asset, idx)
	cancel()

	r.mu.Lock()
	delete(r.inflight, idx)
	if r.closed {
		r.mu.Unlock()
		return
	}
	if err != nil {
		if errors.Is(err, io.EOF) && !r.knownEnd {
			r.eof = true
		} else if r.err == nil {
			r.err = err
		}
		r.cond.Broadcast()
		r.mu.Unlock()
		return
	}
	if len(data) == 0 {
		if !r.knownEnd {
			r.eof = true
		} else if r.err == nil {
			r.err = io.ErrUnexpectedEOF
		}
		r.cond.Broadcast()
		r.mu.Unlock()
		return
	}
	r.ready[idx] = data
	r.cond.Broadcast()
	r.mu.Unlock()
}

func (r *windowStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	for {
		if r.closed {
			return 0, io.ErrClosedPipe
		}
		if r.hasLenCap && r.bytesLeft == 0 {
			return 0, io.EOF
		}
		if r.curPos < len(r.curBuf) {
			avail := r.curBuf[r.curPos:]
			if r.hasLenCap && int64(len(avail)) > r.bytesLeft {
				avail = avail[:r.bytesLeft]
			}
			n := copy(p, avail)
			r.curPos += n
			if r.hasLenCap {
				r.bytesLeft -= int64(n)
			}
			if r.curPos >= len(r.curBuf) {
				r.curBuf = nil
				r.curPos = 0
				r.curChunk++
				r.fillWindowLocked()
			}
			return n, nil
		}

		if r.knownEnd && r.curChunk > r.lastChunk {
			return 0, io.EOF
		}
		if data, ok := r.ready[r.curChunk]; ok {
			delete(r.ready, r.curChunk)
			start := int64(0)
			if r.curChunk == r.firstChunk && r.firstSkip > 0 {
				start = min(r.firstSkip, int64(len(data)))
			}
			end := int64(len(data))
			if r.knownEnd {
				chunkByteStart := r.curChunk * r.chunkSize
				if chunkByteStart+end > r.endExcl {
					end = max(start, r.endExcl-chunkByteStart)
				}
			}
			r.curBuf = data[start:end]
			r.curPos = 0
			if !r.knownEnd && int64(len(data)) < r.chunkSize {
				r.eof = true
			}
			if len(r.curBuf) == 0 {
				r.curBuf = nil
				r.curChunk++
				if r.eof {
					return 0, io.EOF
				}
				r.fillWindowLocked()
			}
			continue
		}

		if r.err != nil {
			return 0, r.err
		}
		if r.eof {
			return 0, io.EOF
		}
		if r.ctx.Err() != nil {
			return 0, r.ctx.Err()
		}

		r.fillWindowLocked()
		r.cond.Wait()
	}
}

func (r *windowStreamReader) Close() error {
	if r.stopWatch != nil {
		r.stopWatch()
	}
	r.mu.Lock()
	if !r.closed {
		r.closed = true
		r.ready = nil
		r.curBuf = nil
		r.cancel()
		r.cond.Broadcast()
	}
	r.mu.Unlock()
	r.wg.Wait()
	return nil
}

// --- Single Bounded Sparse-File Cache (<mediaDir>/.sparse/) ---

type chunkPriority int

const (
	prioP0 chunkPriority = 0 // Active Range [curChunk .. min(reqEndChunk, curChunk+7)]
	prioP1 chunkPriority = 1 // MP4/MOV/M4V speculative head/tail moov prefetch (lastChunk + chunk 1)
	prioP2 chunkPriority = 2 // Sequential lookahead [curChunk+1 .. min(lastChunk, curChunk+3)]
)

type chunkTask struct {
	chunkIdx int64
	prio     chunkPriority
	seq      uint64
	waiter   *chunkWaiter // M3: waiters attach immediately even while queued in pending!
}

type chunkWaiter struct {
	done chan struct{}
	data []byte // M2: populated directly for in-memory overflow delivery when disk cap is pinned by active readers
	err  error
}

// sparseBacking owns one physical .sparse file on disk with its own chunk bitmap,
// exact disk byte accounting, and active refcount for lock-safe rotation & Windows-safe removal/rename.
type sparseBacking struct {
	mu           sync.Mutex
	owner        *sparseFile
	path         string
	f            *os.File
	chunkSize    int64
	totalSize    int64
	numChunks    int64
	bitmap       []uint64
	writtenCount int64
	writtenBytes int64
	activeRefs   int
	retired      bool
	promoting    bool // M2+M8: stays in allBackings & totalSparseBytes until onPromote moves/removes path
	promoted     bool
	closed       bool
}

func newSparseBacking(sparseDir, fileID string, owner *sparseFile, chunkSize, totalSize, numChunks int64) (*sparseBacking, error) {
	if err := os.MkdirAll(sparseDir, config.DirPerm); err != nil {
		return nil, fmt.Errorf("media: ensure sparse dir: %w", err)
	}
	f, err := os.CreateTemp(sparseDir, fileID+"-*.sparse")
	if err != nil {
		return nil, fmt.Errorf("media: create sparse file: %w", err)
	}
	path := f.Name()
	if err := f.Chmod(config.FilePerm); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, fmt.Errorf("media: chmod sparse file: %w", err)
	}
	words := (numChunks + 63) / 64
	if words < 1 {
		words = 1
	}
	return &sparseBacking{
		owner:     owner,
		path:      path,
		f:         f,
		chunkSize: chunkSize,
		totalSize: totalSize,
		numChunks: numChunks,
		bitmap:    make([]uint64, words),
	}, nil
}

func (b *sparseBacking) hasBitLocked(idx int64) bool {
	if idx < 0 || idx >= b.numChunks {
		return false
	}
	return (b.bitmap[idx/64] & (uint64(1) << uint(idx%64))) != 0
}

func (b *sparseBacking) setBitLocked(idx int64) {
	b.bitmap[idx/64] |= uint64(1) << uint(idx%64)
}

func (b *sparseBacking) hasChunk(idx int64) bool {
	b.mu.Lock()
	ok := !b.closed && b.hasBitLocked(idx)
	b.mu.Unlock()
	return ok
}

func (b *sparseBacking) expectedChunkLen(idx int64) int64 {
	off := idx * b.chunkSize
	if off >= b.totalSize {
		return 0
	}
	return min(b.chunkSize, b.totalSize-off)
}

func (b *sparseBacking) readChunk(idx int64) ([]byte, bool, error) {
	b.mu.Lock()
	if b.closed || !b.hasBitLocked(idx) {
		b.mu.Unlock()
		return nil, false, nil
	}
	f := b.f
	b.mu.Unlock()

	length := b.expectedChunkLen(idx)
	buf := make([]byte, length)
	n, err := f.ReadAt(buf, idx*b.chunkSize)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	if int64(n) != length {
		return nil, false, fmt.Errorf("media: short read from sparse backing chunk %d: got %d want %d", idx, n, length)
	}
	return buf, true, nil
}

type sparseFile struct {
	cache      *sparseCache
	fileID     string
	asset      store.MediaAssetRecord
	mimeType   string
	chunkSize  int64
	totalSize  int64
	numChunks  int64
	promotable bool
	fetcher    ChunkFetcher

	lruElem *list.Element // guarded by cache.mu

	mu             sync.Mutex
	backing        *sparseBacking
	activeReaders  int
	lastAccess     time.Time
	moovPrefetched bool
	promotePending bool
	promoting      bool
	promoteDone    chan struct{}
	promotedPath   string
	promoteErr     error
	closed         bool
	seq            uint64
	pending        map[int64]*chunkTask
	inflight       map[int64]*chunkWaiter
}

type promoteCallback func(ctx context.Context, asset store.MediaAssetRecord, tempPath string, sizeBytes int64, shaHex, contentType string) (string, error)

type sparseCache struct {
	ctx           context.Context
	cancel        context.CancelFunc
	sparseDir     string
	ownsSparseDir bool // M8: true ONLY for exclusive runtime startups holding account.lock
	chunkSize     int64
	maxDiskBytes  int64
	idleTTL       time.Duration
	chunkTimeout  time.Duration
	now           func() time.Time
	onPromote     promoteCallback
	onRelease     func(fileID string)

	mu               sync.Mutex
	files            map[string]*sparseFile
	lru              *list.List // front = MRU, back = LRU (*sparseFile)
	allBackings      map[*sparseBacking]struct{}
	totalSparseBytes int64
	closed           bool

	wg       sync.WaitGroup
	reapDone chan struct{}
}

type sparseCacheOptions struct {
	ServiceCtx   context.Context
	MediaDir     string
	CleanOnStart bool // M8: only clean <mediaDir>/.sparse/ when caller holds exclusive account.lock
	ChunkSize    int64
	MaxDiskBytes int64
	IdleTTL      time.Duration
	ChunkTimeout time.Duration
	Now          func() time.Time
	OnPromote    promoteCallback
	OnRelease    func(fileID string)
}

func newSparseCache(opts sparseCacheOptions) (*sparseCache, error) {
	sparseDir := filepath.Join(opts.MediaDir, sparseDirName)
	if opts.CleanOnStart {
		// Exclusive runtime startup crash cleanup: wipe leftover files in <mediaDir>/.sparse/.
		if err := os.RemoveAll(sparseDir); err != nil {
			return nil, fmt.Errorf("media: clean sparse dir on startup: %w", err)
		}
		if err := os.MkdirAll(sparseDir, config.DirPerm); err != nil {
			return nil, fmt.Errorf("media: create sparse dir: %w", err)
		}
		if err := os.Chmod(sparseDir, config.DirPerm); err != nil {
			return nil, fmt.Errorf("media: chmod sparse dir: %w", err)
		}
	}

	chunkSize := opts.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultSparseChunkSize
	}
	maxDisk := opts.MaxDiskBytes
	if maxDisk <= 0 {
		maxDisk = DefaultMaxSparseDiskBytes
	}
	idleTTL := opts.IdleTTL
	if idleTTL <= 0 {
		idleTTL = DefaultSparseIdleTTL
	}
	chunkTimeout := opts.ChunkTimeout
	if chunkTimeout <= 0 {
		chunkTimeout = DefaultChunkFetchTimeout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	parentCtx := opts.ServiceCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithCancel(parentCtx)

	sc := &sparseCache{
		ctx:           ctx,
		cancel:        cancel,
		sparseDir:     sparseDir,
		ownsSparseDir: opts.CleanOnStart,
		chunkSize:     chunkSize,
		maxDiskBytes:  maxDisk,
		idleTTL:       idleTTL,
		chunkTimeout:  chunkTimeout,
		now:           nowFn,
		onPromote:     opts.OnPromote,
		onRelease:     opts.OnRelease,
		files:         make(map[string]*sparseFile),
		lru:           list.New(),
		allBackings:   make(map[*sparseBacking]struct{}),
		reapDone:      make(chan struct{}),
	}
	go sc.reapLoop()
	return sc, nil
}

// CleanStaleDir wipes stale crash-leftover files in <mediaDir>/.sparse/ (ONLY call while holding exclusive account.lock).
func (c *sparseCache) CleanStaleDir() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	c.ownsSparseDir = true
	c.mu.Unlock()
	if err := os.RemoveAll(c.sparseDir); err != nil {
		return err
	}
	if err := os.MkdirAll(c.sparseDir, config.DirPerm); err != nil {
		return err
	}
	return os.Chmod(c.sparseDir, config.DirPerm)
}

func (c *sparseCache) reapLoop() {
	defer close(c.reapDone)
	interval := c.idleTTL / 3
	if interval <= 0 || interval > 30*time.Second {
		interval = 30 * time.Second
	}
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			c.sweepIdle(c.idleTTL)
		}
	}
}

func (c *sparseCache) sweepIdle(ttl time.Duration) {
	now := c.now()
	var toClose []*sparseBacking

	c.mu.Lock()
	for elem := c.lru.Back(); elem != nil; {
		prev := elem.Prev()
		sf := elem.Value.(*sparseFile)
		sf.mu.Lock()
		idle := sf.activeReaders == 0 && len(sf.inflight) == 0 && !sf.promoting && now.Sub(sf.lastAccess) >= ttl
		if idle {
			sf.closed = true
			b := sf.backing
			sf.backing = nil
			sf.mu.Unlock()

			c.lru.Remove(elem)
			delete(c.files, sf.fileID)
			if b != nil {
				if finalized := c.retireBackingLocked(b); finalized != nil {
					toClose = append(toClose, finalized)
				}
			}
			if c.onRelease != nil {
				c.onRelease(sf.fileID)
			}
		} else {
			sf.mu.Unlock()
		}
		elem = prev
	}
	c.mu.Unlock()

	for _, b := range toClose {
		finalizeBackingFile(b)
	}
}

// TotalDiskBytes reports exact live bytes accounted across all existing .sparse files on disk.
func (c *sparseCache) TotalDiskBytes() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.totalSparseBytes
}

// WaitBackground waits for all currently running sparse chunk workers and promotions to finish.
func (c *sparseCache) WaitBackground() {
	if c == nil {
		return
	}
	c.wg.Wait()
}

// Close stops all background workers, closes open sparse file handles owned by this instance,
// and cleans <mediaDir>/.sparse/ only when this instance owns the sparse directory (M8).
func (c *sparseCache) Close() {
	if c == nil {
		return
	}
	c.cancel()
	<-c.reapDone
	c.wg.Wait()

	var toClose []*sparseBacking
	c.mu.Lock()
	c.closed = true
	ownsDir := c.ownsSparseDir
	for _, sf := range c.files {
		sf.mu.Lock()
		sf.closed = true
		for idx, w := range sf.inflight {
			w.err = context.Canceled
			close(w.done)
			delete(sf.inflight, idx)
		}
		for idx, t := range sf.pending {
			if t.waiter != nil {
				t.waiter.err = context.Canceled
				close(t.waiter.done)
			}
			delete(sf.pending, idx)
		}
		sf.backing = nil
		sf.mu.Unlock()
	}
	clear(c.files)
	c.lru.Init()
	for b := range c.allBackings {
		b.mu.Lock()
		if !b.closed && !b.promoting {
			b.retired = true
			b.closed = true
			toClose = append(toClose, b)
		}
		b.mu.Unlock()
	}
	for b := range c.allBackings {
		b.mu.Lock()
		isProm := b.promoting
		b.mu.Unlock()
		if !isProm {
			delete(c.allBackings, b)
		}
	}
	if len(c.allBackings) == 0 {
		c.totalSparseBytes = 0
	}
	c.mu.Unlock()

	for _, b := range toClose {
		finalizeBackingFile(b)
	}
	if ownsDir {
		_ = os.RemoveAll(c.sparseDir)
	}
}

// InvalidateFile retires and cleans any sparse entry for fileID.
func (c *sparseCache) InvalidateFile(fileID string) {
	if c == nil || fileID == "" {
		return
	}
	var toClose []*sparseBacking
	c.mu.Lock()
	if sf, ok := c.files[fileID]; ok {
		sf.mu.Lock()
		sf.closed = true
		b := sf.backing
		sf.backing = nil
		for idx, t := range sf.pending {
			if t.waiter != nil {
				t.waiter.err = context.Canceled
				close(t.waiter.done)
			}
			delete(sf.pending, idx)
		}
		sf.mu.Unlock()

		if sf.lruElem != nil {
			c.lru.Remove(sf.lruElem)
			sf.lruElem = nil
		}
		delete(c.files, fileID)
		if b != nil {
			if finalized := c.retireBackingLocked(b); finalized != nil {
				toClose = append(toClose, finalized)
			}
		}
	}
	c.mu.Unlock()

	for _, b := range toClose {
		finalizeBackingFile(b)
	}
	if c.onRelease != nil {
		c.onRelease(fileID)
	}
}

// CleanIdle removes idle sparse files (older than olderThanDays if > 0) and reports freed stats.
// When scanOrphans is true (ONLY for target=="temp_files" when account.lock is held), it also
// cleans untracked stale .sparse files on disk honoring olderThanDays (M8).
func (c *sparseCache) CleanIdle(olderThanDays int, scanOrphans bool) (freedBytes int64, removedFiles int) {
	if c == nil {
		return 0, 0
	}
	var cutoff time.Time
	if olderThanDays > 0 {
		cutoff = c.now().Add(-time.Duration(olderThanDays) * 24 * time.Hour)
	}

	var toClose []*sparseBacking
	activePaths := make(map[string]struct{})
	c.mu.Lock()
	for elem := c.lru.Back(); elem != nil; {
		prev := elem.Prev()
		sf := elem.Value.(*sparseFile)
		sf.mu.Lock()
		canRemove := sf.activeReaders == 0 && len(sf.inflight) == 0 && !sf.promoting && (cutoff.IsZero() || !sf.lastAccess.After(cutoff))
		if canRemove {
			sf.closed = true
			b := sf.backing
			sf.backing = nil
			sf.mu.Unlock()

			c.lru.Remove(elem)
			delete(c.files, sf.fileID)
			if b != nil {
				b.mu.Lock()
				sz := b.writtenBytes
				b.mu.Unlock()
				if finalized := c.retireBackingLocked(b); finalized != nil {
					freedBytes += sz
					removedFiles++
					toClose = append(toClose, finalized)
				}
			}
		} else {
			sf.mu.Unlock()
		}
		elem = prev
	}
	if scanOrphans {
		for b := range c.allBackings {
			b.mu.Lock()
			// M8: Keep both open AND actively promoting backings protected from orphan cleanup!
			if (!b.closed || b.promoting) && b.path != "" {
				activePaths[filepath.Clean(b.path)] = struct{}{}
			}
			b.mu.Unlock()
		}
	}
	c.mu.Unlock()

	for _, b := range toClose {
		finalizeBackingFile(b)
	}

	if scanOrphans {
		entries, err := os.ReadDir(c.sparseDir)
		if err == nil {
			for _, e := range entries {
				if e.IsDir() {
					continue
				}
				fullPath := filepath.Clean(filepath.Join(c.sparseDir, e.Name()))
				if _, active := activePaths[fullPath]; active {
					continue
				}
				info, iErr := e.Info()
				if iErr != nil {
					continue
				}
				if !cutoff.IsZero() && info.ModTime().After(cutoff) {
					continue
				}
				if rErr := os.Remove(fullPath); rErr == nil {
					freedBytes += info.Size()
					removedFiles++
				}
			}
		}
	}
	return freedBytes, removedFiles
}

// HasActiveFile reports whether an active non-closed sparse file exists for fileID.
func (c *sparseCache) HasActiveFile(fileID string) bool {
	if c == nil || fileID == "" {
		return false
	}
	c.mu.Lock()
	_, ok := c.files[fileID]
	c.mu.Unlock()
	return ok
}

// retireBackingLocked marks b retired; if activeRefs == 0 it immediately detaches and returns b for Close+Remove outside locks.
// Caller MUST hold c.mu.
func (c *sparseCache) retireBackingLocked(b *sparseBacking) *sparseBacking {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.retired = true
	if b.activeRefs == 0 && !b.closed {
		b.closed = true
		c.totalSparseBytes -= b.writtenBytes
		if c.totalSparseBytes < 0 {
			c.totalSparseBytes = 0
		}
		delete(c.allBackings, b)
		return b
	}
	return nil
}

func finalizeBackingFile(b *sparseBacking) {
	if b == nil {
		return
	}
	if b.f != nil {
		_ = b.f.Close()
	}
	if !b.promoted && b.path != "" {
		_ = os.Remove(b.path)
	}
}

// releaseBacking decrements b.activeRefs and, if refs reach 0, either removes a retired backing
// or executes atomic promotion for a completed <=32 MiB backing (unless shutting down, M6).
func (c *sparseCache) releaseBacking(b *sparseBacking) {
	if b == nil {
		return
	}
	var (
		toClose     *sparseBacking
		promoteSF   *sparseFile
		promoteBack *sparseBacking
	)

	c.mu.Lock()
	sf := b.owner
	if sf != nil {
		sf.mu.Lock()
	}
	b.mu.Lock()
	b.activeRefs--
	if b.activeRefs < 0 {
		b.activeRefs = 0
	}
	if b.activeRefs == 0 && !b.closed {
		if b.retired || c.ctx.Err() != nil {
			// M6: If serviceCtx is already cancelled (shutdown), retire & remove .sparse without promoting!
			b.retired = true
			b.closed = true
			c.totalSparseBytes -= b.writtenBytes
			if c.totalSparseBytes < 0 {
				c.totalSparseBytes = 0
			}
			delete(c.allBackings, b)
			toClose = b
		} else if sf != nil && sf.activeReaders == 0 && sf.promotable && sf.promotePending && !sf.promoting && !sf.closed && b.writtenCount == b.numChunks {
			sf.promoting = true
			sf.promoteDone = make(chan struct{})
			// M2+M8: Keep b in allBackings & totalSparseBytes until executePromotion finishes moving/removing b.path!
			b.retired = true
			b.promoting = true
			b.promoted = true
			promoteSF = sf
			promoteBack = b
		}
	}
	b.mu.Unlock()
	if sf != nil {
		sf.mu.Unlock()
	}
	c.mu.Unlock()

	if toClose != nil {
		finalizeBackingFile(toClose)
		return
	}
	if promoteSF != nil && promoteBack != nil {
		c.executePromotion(promoteSF, promoteBack, true)
	}
}

// finishReader atomically decrements sf.activeReaders, releases curBacking (if held),
// and triggers synchronous promotion if sf is a completed <=32 MiB file with no remaining readers/refs.
func (c *sparseCache) finishReader(sf *sparseFile, held *sparseBacking) {
	if sf == nil {
		if held != nil {
			c.releaseBacking(held)
		}
		return
	}
	var (
		toClose     []*sparseBacking
		promoteSF   *sparseFile
		promoteBack *sparseBacking
	)

	c.mu.Lock()
	sf.mu.Lock()
	sf.activeReaders--
	if sf.activeReaders < 0 {
		sf.activeReaders = 0
	}
	sf.lastAccess = c.now()

	if held != nil {
		held.mu.Lock()
		held.activeRefs--
		if held.activeRefs < 0 {
			held.activeRefs = 0
		}
		if held.activeRefs == 0 && !held.closed && (held.retired || c.ctx.Err() != nil) {
			held.retired = true
			held.closed = true
			c.totalSparseBytes -= held.writtenBytes
			if c.totalSparseBytes < 0 {
				c.totalSparseBytes = 0
			}
			delete(c.allBackings, held)
			toClose = append(toClose, held)
		}
		held.mu.Unlock()
	}

	curB := sf.backing
	if sf.activeReaders == 0 && curB != nil {
		curB.mu.Lock()
		if curB.activeRefs == 0 && !curB.closed {
			if c.ctx.Err() != nil {
				curB.retired = true
				curB.closed = true
				c.totalSparseBytes -= curB.writtenBytes
				if c.totalSparseBytes < 0 {
					c.totalSparseBytes = 0
				}
				delete(c.allBackings, curB)
				toClose = append(toClose, curB)
			} else if !curB.retired && sf.promotable && sf.promotePending && !sf.promoting && !sf.closed && curB.writtenCount == curB.numChunks {
				sf.promoting = true
				sf.promoteDone = make(chan struct{})
				// M2+M8: Keep curB in allBackings & totalSparseBytes until executePromotion finishes moving/removing curB.path!
				curB.retired = true
				curB.promoting = true
				curB.promoted = true
				promoteSF = sf
				promoteBack = curB
			}
		}
		curB.mu.Unlock()
	}
	sf.mu.Unlock()
	c.mu.Unlock()

	for _, b := range toClose {
		finalizeBackingFile(b)
	}
	if promoteSF != nil && promoteBack != nil {
		c.executePromotion(promoteSF, promoteBack, true)
	}
}

// promoteCompletedBacking promotes a completed <=32 MiB sparse backing even if an active Range
// reader still holds an open ref to b (M5 / NB #11).
// When exclusive==true (activeRefs==0), b.f is closed and renamed directly; when exclusive==false
// (activeRefs>0), b.path is zero-copy hardlinked (with copy fallback) into a sibling staging path
// so the paused reader continues reading b.f uncorrupted while non-Range GET gets the cached file!
func (c *sparseCache) promoteCompletedBacking(sf *sparseFile, b *sparseBacking) (string, error) {
	c.mu.Lock()
	sf.mu.Lock()
	if sf.promoting && sf.promoteDone != nil {
		doneCh := sf.promoteDone
		sf.mu.Unlock()
		c.mu.Unlock()
		<-doneCh
		sf.mu.Lock()
		p, pErr := sf.promotedPath, sf.promoteErr
		sf.mu.Unlock()
		return p, pErr
	}
	if sf.closed {
		p, pErr := sf.promotedPath, sf.promoteErr
		sf.mu.Unlock()
		c.mu.Unlock()
		return p, pErr
	}
	if c.ctx.Err() != nil {
		sf.mu.Unlock()
		c.mu.Unlock()
		return "", c.ctx.Err()
	}

	b.mu.Lock()
	if b.closed || b.writtenCount != b.numChunks {
		b.mu.Unlock()
		sf.mu.Unlock()
		c.mu.Unlock()
		return "", nil
	}
	sf.promoting = true
	sf.promoteDone = make(chan struct{})
	exclusive := b.activeRefs == 0
	if exclusive {
		// M2+M8: Keep b in allBackings & totalSparseBytes until executePromotion finishes moving/removing b.path!
		b.retired = true
		b.promoting = true
		b.promoted = true
	} else {
		// Pin b during SHA-256 + hardlink/copy; mark retired (promoted=false) so b.path unlinks
		// as soon as the paused Range reader releases its ref!
		b.activeRefs++
		b.retired = true
	}
	b.mu.Unlock()
	sf.mu.Unlock()
	c.mu.Unlock()

	c.executePromotion(sf, b, exclusive)

	sf.mu.Lock()
	p, pErr := sf.promotedPath, sf.promoteErr
	sf.mu.Unlock()
	return p, pErr
}

func (c *sparseCache) executePromotion(sf *sparseFile, b *sparseBacking, exclusive bool) {
	var (
		promotedPath string
		promoteErr   error
	)
	defer func() {
		c.mu.Lock()
		if exclusive {
			// M2+M8: Release sparse disk accounting & allBackings entry ONLY AFTER b.path has left .sparse/!
			b.mu.Lock()
			b.promoting = false
			if !b.closed {
				b.closed = true
				c.totalSparseBytes -= b.writtenBytes
				if c.totalSparseBytes < 0 {
					c.totalSparseBytes = 0
				}
				delete(c.allBackings, b)
			}
			b.mu.Unlock()
		}
		sf.mu.Lock()
		sf.promotedPath = promotedPath
		sf.promoteErr = promoteErr
		sf.closed = true
		sf.backing = nil
		doneCh := sf.promoteDone
		sf.mu.Unlock()
		if cur, ok := c.files[sf.fileID]; ok && cur == sf {
			if sf.lruElem != nil {
				c.lru.Remove(sf.lruElem)
				sf.lruElem = nil
			}
			delete(c.files, sf.fileID)
		}
		c.mu.Unlock()
		if doneCh != nil {
			close(doneCh)
		}
		if c.onRelease != nil {
			c.onRelease(sf.fileID)
		}
	}()

	if c.ctx.Err() != nil {
		if exclusive {
			_ = b.f.Close()
			_ = os.Remove(b.path)
		} else {
			c.releaseBacking(b)
		}
		promoteErr = c.ctx.Err()
		return
	}

	// Read via SectionReader (uses ReadAt) so concurrent paused readers on b.f are never disturbed!
	hasher := sha256.New()
	if _, err := io.Copy(hasher, io.NewSectionReader(b.f, 0, sf.totalSize)); err != nil {
		if exclusive {
			_ = b.f.Close()
			_ = os.Remove(b.path)
		} else {
			c.releaseBacking(b)
		}
		promoteErr = err
		return
	}
	if err := b.f.Sync(); err != nil {
		if exclusive {
			_ = b.f.Close()
			_ = os.Remove(b.path)
		} else {
			c.releaseBacking(b)
		}
		promoteErr = err
		return
	}

	var srcPath string
	if exclusive {
		if err := b.f.Close(); err != nil {
			_ = os.Remove(b.path)
			promoteErr = err
			return
		}
		srcPath = b.path
	} else {
		// Zero-copy hardlink into mediaDir staging path (with copy fallback on filesystems without hardlinks).
		mediaDir := filepath.Dir(c.sparseDir)
		promPath := filepath.Join(mediaDir, "."+sf.fileID+".prom-"+strconv.FormatInt(c.now().UnixNano(), 10))
		if linkErr := os.Link(b.path, promPath); linkErr != nil {
			tmpF, tErr := os.CreateTemp(mediaDir, "."+sf.fileID+".prom-*")
			if tErr != nil {
				c.releaseBacking(b)
				promoteErr = tErr
				return
			}
			promPath = tmpF.Name()
			_ = tmpF.Chmod(config.FilePerm)
			_, cpErr := io.Copy(tmpF, io.NewSectionReader(b.f, 0, sf.totalSize))
			syncErr := tmpF.Sync()
			closeErr := tmpF.Close()
			if cpErr != nil || syncErr != nil || closeErr != nil {
				_ = os.Remove(promPath)
				c.releaseBacking(b)
				promoteErr = errors.Join(cpErr, syncErr, closeErr)
				return
			}
		}
		c.releaseBacking(b)
		srcPath = promPath
	}

	shaHex := hex.EncodeToString(hasher.Sum(nil))
	if c.onPromote != nil {
		p, err := c.onPromote(c.ctx, sf.asset, srcPath, sf.totalSize, shaHex, sf.mimeType)
		if err != nil {
			_ = os.Remove(srcPath)
			promoteErr = err
			return
		}
		promotedPath = p
	} else {
		_ = os.Remove(srcPath)
	}
}

func (c *sparseCache) getOrCreateFile(
	ctx context.Context,
	asset store.MediaAssetRecord,
	cf ChunkFetcher,
	promotable bool,
) (sf *sparseFile, promotedNow bool, err error) {
	ps := c.chunkSize
	if cf != nil && cf.ChunkSize() > 0 && c.chunkSize == DefaultSparseChunkSize {
		ps = cf.ChunkSize()
	}
	numChunks := (asset.SizeBytes + ps - 1) / ps
	if numChunks <= 0 {
		return nil, false, fmt.Errorf("media: invalid sparse size %d", asset.SizeBytes)
	}

	for {
		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			return nil, false, context.Canceled
		}
		if existing, ok := c.files[asset.FileID]; ok {
			existing.mu.Lock()
			if existing.promoting && existing.promoteDone != nil {
				doneCh := existing.promoteDone
				existing.mu.Unlock()
				c.mu.Unlock()
				select {
				case <-doneCh:
					return nil, true, nil
				case <-ctx.Done():
					return nil, false, ctx.Err()
				}
			}
			if !existing.closed && existing.backing != nil {
				existing.fetcher = cf
				existing.lastAccess = c.now()
				if existing.lruElem != nil {
					c.lru.MoveToFront(existing.lruElem)
				}
				existing.mu.Unlock()
				c.mu.Unlock()
				return existing, false, nil
			}
			existing.mu.Unlock()
			if existing.lruElem != nil {
				c.lru.Remove(existing.lruElem)
				existing.lruElem = nil
			}
			delete(c.files, asset.FileID)
		}

		sf = &sparseFile{
			cache:      c,
			fileID:     asset.FileID,
			asset:      asset,
			mimeType:   effectiveMIME(asset.MIMEType, asset.Ext),
			chunkSize:  ps,
			totalSize:  asset.SizeBytes,
			numChunks:  numChunks,
			promotable: promotable,
			fetcher:    cf,
			lastAccess: c.now(),
			pending:    make(map[int64]*chunkTask),
			inflight:   make(map[int64]*chunkWaiter),
		}
		backing, bErr := newSparseBacking(c.sparseDir, asset.FileID, sf, ps, asset.SizeBytes, numChunks)
		if bErr != nil {
			c.mu.Unlock()
			return nil, false, bErr
		}
		sf.backing = backing
		c.allBackings[backing] = struct{}{}
		sf.lruElem = c.lru.PushFront(sf)
		c.files[asset.FileID] = sf
		c.mu.Unlock()
		return sf, false, nil
	}
}

// completeAndPromote finishes downloading any missing chunks of an active <=32 MiB sparse file
// and promotes it to permanent cache without re-downloading already-present chunks (NB #11).
func (c *sparseCache) completeAndPromote(ctx context.Context, asset store.MediaAssetRecord, cf ChunkFetcher) (string, string, bool, error) {
	c.mu.Lock()
	sf, ok := c.files[asset.FileID]
	if !ok {
		c.mu.Unlock()
		return "", "", false, nil
	}
	sf.mu.Lock()
	if sf.closed && !sf.promoting {
		sf.mu.Unlock()
		c.mu.Unlock()
		return "", "", false, nil
	}
	if sf.promoting && sf.promoteDone != nil {
		doneCh := sf.promoteDone
		mimeType := sf.mimeType
		sf.mu.Unlock()
		c.mu.Unlock()
		select {
		case <-doneCh:
			sf.mu.Lock()
			p, pErr := sf.promotedPath, sf.promoteErr
			sf.mu.Unlock()
			if pErr != nil {
				return "", "", true, pErr
			}
			return p, mimeType, true, nil
		case <-ctx.Done():
			return "", "", true, ctx.Err()
		}
	}
	sf.fetcher = cf
	sf.activeReaders++
	sf.lastAccess = c.now()
	b := sf.backing
	if b != nil {
		b.mu.Lock()
		b.activeRefs++
		b.mu.Unlock()
	}
	mimeType := sf.mimeType
	numChunks := sf.numChunks
	sf.mu.Unlock()
	c.mu.Unlock()

	if b == nil {
		sf.decActiveReaders()
		return "", "", false, nil
	}

	// Schedule and wait for every missing chunk in parallel (up to 8 workers).
	// M5: Under .sparse/ cap pressure, some chunks may overflow to in-memory w.data or a rotated backing;
	// keep saved waiters so zero chunks are re-fetched and lazily stage into mediaDir (NOT .sparse/)
	// to commit directly with whole == 0 duplicate downloads!
	pendingWaiters := make(map[int64]*chunkWaiter)
	var (
		stageFile *os.File
		stagePath string
	)
	cleanupStage := func() {
		if stageFile != nil {
			_ = stageFile.Close()
			stageFile = nil
		}
		if stagePath != "" {
			_ = os.Remove(stagePath)
			stagePath = ""
		}
	}
	ensureStage := func(upToChunk int64) error {
		if stageFile != nil {
			return nil
		}
		mediaDir := filepath.Dir(c.sparseDir)
		tmpF, tErr := os.CreateTemp(mediaDir, "."+asset.FileID+".prom-*")
		if tErr != nil {
			return fmt.Errorf("media: create sparse staging file: %w", tErr)
		}
		if chErr := tmpF.Chmod(config.FilePerm); chErr != nil {
			_ = tmpF.Close()
			_ = os.Remove(tmpF.Name())
			return chErr
		}
		// Copy already-verified chunks [0..upToChunk) from pinned backing b into stageFile!
		for prev := int64(0); prev < upToChunk; prev++ {
			data, hit, rErr := b.readChunk(prev)
			if rErr != nil || !hit {
				_ = tmpF.Close()
				_ = os.Remove(tmpF.Name())
				if rErr != nil {
					return rErr
				}
				return fmt.Errorf("media: missing expected chunk %d in pinned backing", prev)
			}
			if _, wErr := tmpF.WriteAt(data, prev*sf.chunkSize); wErr != nil {
				_ = tmpF.Close()
				_ = os.Remove(tmpF.Name())
				return wErr
			}
		}
		stageFile = tmpF
		stagePath = tmpF.Name()
		return nil
	}

	readFromActiveOrPinned := func(idx int64) ([]byte, bool, error) {
		if data, hit, rErr := b.readChunk(idx); rErr != nil || hit {
			return data, hit, rErr
		}
		var curB *sparseBacking
		sf.mu.Lock()
		if sf.backing != nil && sf.backing != b && sf.backing.hasChunk(idx) {
			curB = sf.backing
			curB.mu.Lock()
			curB.activeRefs++
			curB.mu.Unlock()
		}
		sf.mu.Unlock()
		if curB == nil {
			return nil, false, nil
		}
		data, hit, rErr := curB.readChunk(idx)
		c.releaseBacking(curB)
		return data, hit, rErr
	}

	var waitErr error
	for chunkIdx := int64(0); chunkIdx < numChunks; chunkIdx++ {
		// Fast path: chunk already in pinned backing b (and not yet in staged mode).
		if stageFile == nil && b.hasChunk(chunkIdx) {
			continue
		}
		if stageFile != nil {
			if data, hit, rErr := readFromActiveOrPinned(chunkIdx); rErr != nil {
				waitErr = rErr
				break
			} else if hit {
				if _, wErr := stageFile.WriteAt(data, chunkIdx*sf.chunkSize); wErr != nil {
					waitErr = wErr
					break
				}
				continue
			}
		}

		// Check if we already captured a waiter for chunkIdx from a prior lookahead burst.
		w := pendingWaiters[chunkIdx]
		delete(pendingWaiters, chunkIdx)
		if w == nil {
			sf.mu.Lock()
			queued := 0
			for look := chunkIdx; look < numChunks && queued < sparseMaxWorkersPerFile; look++ {
				if b.hasChunk(look) || sf.hasChunkLocked(look) {
					continue
				}
				if _, saved := pendingWaiters[look]; saved {
					queued++
					continue
				}
				sf.enqueueLocked(look, prioP0)
				if iw := sf.inflight[look]; iw != nil {
					pendingWaiters[look] = iw
				} else if pt := sf.pending[look]; pt != nil && pt.waiter != nil {
					pendingWaiters[look] = pt.waiter
				}
				queued++
			}
			sf.dispatchLocked()
			// Re-grab chunkIdx's waiter (may now be in inflight or pending).
			w = pendingWaiters[chunkIdx]
			delete(pendingWaiters, chunkIdx)
			if w == nil {
				w = sf.inflight[chunkIdx]
				if w == nil {
					if t := sf.pending[chunkIdx]; t != nil {
						w = t.waiter
					}
				}
			}
			hasNow := b.hasChunk(chunkIdx) || sf.hasChunkLocked(chunkIdx)
			sf.mu.Unlock()

			if hasNow && w == nil {
				if stageFile != nil {
					data, hit, rErr := readFromActiveOrPinned(chunkIdx)
					if rErr != nil {
						waitErr = rErr
						break
					}
					if hit {
						if _, wErr := stageFile.WriteAt(data, chunkIdx*sf.chunkSize); wErr != nil {
							waitErr = wErr
							break
						}
					}
				}
				continue
			}
			if w == nil {
				continue
			}
		}

		select {
		case <-w.done:
			if w.err != nil {
				waitErr = w.err
			}
		case <-ctx.Done():
			waitErr = ctx.Err()
		}
		if waitErr != nil {
			break
		}

		// If chunk landed in pinned b and we haven't switched to staging mode, stay zero-copy!
		if stageFile == nil && b.hasChunk(chunkIdx) {
			continue
		}

		// Chunk overflowed to memory (w.data) or rotated to a new backing -> switch to mediaDir stageFile!
		var chunkBytes []byte
		if len(w.data) > 0 {
			chunkBytes = w.data
		} else {
			data, hit, rErr := readFromActiveOrPinned(chunkIdx)
			if rErr != nil {
				waitErr = rErr
				break
			}
			if !hit {
				// Rarely rotated between commit and read -> fetch chunk once directly into stageFile.
				fetched, _, fErr := cf.FetchChunk(ctx, asset, chunkIdx)
				if fErr != nil {
					waitErr = fErr
					break
				}
				chunkBytes = fetched
			} else {
				chunkBytes = data
			}
		}

		if err := ensureStage(chunkIdx); err != nil {
			waitErr = err
			break
		}
		if _, wErr := stageFile.WriteAt(chunkBytes, chunkIdx*sf.chunkSize); wErr != nil {
			waitErr = wErr
			break
		}
	}

	if waitErr != nil {
		cleanupStage()
		c.finishReader(sf, b)
		return "", "", true, waitErr
	}

	// Case B (cap-pressure staging path): hash & commit stageFile directly with whole == 0!
	if stageFile != nil {
		c.finishReader(sf, b)
		hasher := sha256.New()
		if _, err := stageFile.Seek(0, io.SeekStart); err != nil {
			cleanupStage()
			return "", "", true, err
		}
		if _, err := io.Copy(hasher, io.LimitReader(stageFile, sf.totalSize)); err != nil {
			cleanupStage()
			return "", "", true, err
		}
		if err := stageFile.Sync(); err != nil {
			cleanupStage()
			return "", "", true, err
		}
		if err := stageFile.Close(); err != nil {
			stageFile = nil
			cleanupStage()
			return "", "", true, err
		}
		stageFile = nil
		shaHex := hex.EncodeToString(hasher.Sum(nil))
		p, pErr := c.onPromote(c.ctx, sf.asset, stagePath, sf.totalSize, shaHex, mimeType)
		if pErr != nil {
			_ = os.Remove(stagePath)
			return "", "", true, pErr
		}
		// Retire sf from c.files cleanly (any paused readers keep their own backing ref until close).
		c.InvalidateFile(sf.fileID)
		return p, mimeType, true, nil
	}

	// Case A (normal zero-copy path): all chunks are in b -> release our ref and promote b!
	c.finishReader(sf, b)

	// M5 / NB #11: If another paused Range reader still holds a ref on b, promote immediately
	// using zero-copy hardlink (or copy fallback) so downloadAndCache NEVER duplicate-downloads!
	p, pErr := c.promoteCompletedBacking(sf, b)
	if pErr != nil {
		return "", "", true, pErr
	}
	if p == "" {
		return "", "", false, nil
	}
	return p, mimeType, true, nil
}

func (sf *sparseFile) decActiveReaders() {
	sf.mu.Lock()
	sf.activeReaders--
	if sf.activeReaders < 0 {
		sf.activeReaders = 0
	}
	sf.lastAccess = sf.cache.now()
	sf.mu.Unlock()
}

func (sf *sparseFile) hasChunkLocked(idx int64) bool {
	if sf.backing == nil {
		return false
	}
	return sf.backing.hasChunk(idx)
}

func (sf *sparseFile) enqueueLocked(idx int64, prio chunkPriority) {
	if sf.closed || sf.promoting || idx < 0 || idx >= sf.numChunks {
		return
	}
	if sf.hasChunkLocked(idx) {
		return
	}
	if _, running := sf.inflight[idx]; running {
		return
	}
	if existing, queued := sf.pending[idx]; queued {
		if prio < existing.prio {
			existing.prio = prio
		}
		return
	}
	sf.seq++
	sf.pending[idx] = &chunkTask{
		chunkIdx: idx,
		prio:     prio,
		seq:      sf.seq,
		waiter:   &chunkWaiter{done: make(chan struct{})},
	}
}

func (sf *sparseFile) scheduleForRange(curChunk, reqEndChunk int64) (*chunkWaiter, bool) {
	sf.mu.Lock()
	defer sf.mu.Unlock()

	sf.lastAccess = sf.cache.now()

	// P1: Speculative Head/Tail moov prefetch on first access to chunk 0 of MP4/MOV/M4V (> 1 MiB).
	triggerMoov := curChunk == 0 &&
		!sf.moovPrefetched &&
		sf.numChunks > 1 &&
		sf.totalSize > SmallMediaDiskCacheThresholdBytes &&
		isMoovSpeculativeMIME(sf.mimeType)

	if triggerMoov {
		sf.moovPrefetched = true
		sf.enqueueLocked(0, prioP0)
		// Schedule EOF moov (lastChunk) + chunk 1 in parallel alongside chunk 0!
		sf.enqueueLocked(sf.numChunks-1, prioP1)
		if sf.numChunks > 2 {
			sf.enqueueLocked(1, prioP1)
		}
	}

	// P0: Strictly bounded 8-chunk sliding window [curChunk .. min(reqEndChunk, curChunk + 7)].
	p0End := min(reqEndChunk, curChunk+sparseP0WindowChunks-1)
	if triggerMoov && p0End > curChunk+sparseP0WindowChunks-2 {
		// Leave 1 immediate slot in the first 8-chunk burst for lastChunk (EOF moov).
		p0End = curChunk + sparseP0WindowChunks - 2
	}
	for idx := curChunk; idx <= p0End; idx++ {
		sf.enqueueLocked(idx, prioP0)
	}

	// P2: Sequential lookahead up to 3 chunks ahead of current playback offset (yields to P0/P1).
	p2End := min(sf.numChunks-1, curChunk+sparseP2LookaheadChunks)
	for idx := curChunk + 1; idx <= p2End; idx++ {
		sf.enqueueLocked(idx, prioP2)
	}

	sf.dispatchLocked()

	if sf.hasChunkLocked(curChunk) {
		return nil, true
	}
	if w := sf.inflight[curChunk]; w != nil {
		return w, false
	}
	// M3: When all 8 workers are saturated, return the queued pending task's waiter!
	if t := sf.pending[curChunk]; t != nil {
		return t.waiter, false
	}
	return nil, false
}

// dispatchLocked pops highest-priority pending tasks up to sparseMaxWorkersPerFile.
// Caller MUST hold sf.mu.
func (sf *sparseFile) dispatchLocked() {
	if sf.closed || sf.promoting || sf.fetcher == nil {
		return
	}
	for len(sf.inflight) < sparseMaxWorkersPerFile && len(sf.pending) > 0 {
		var best *chunkTask
		for _, t := range sf.pending {
			if best == nil || taskHigherPriority(t, best) {
				best = t
			}
		}
		if best == nil {
			break
		}
		delete(sf.pending, best.chunkIdx)
		if sf.hasChunkLocked(best.chunkIdx) {
			if best.waiter != nil {
				close(best.waiter.done)
			}
			continue
		}
		if _, running := sf.inflight[best.chunkIdx]; running {
			if best.waiter != nil {
				close(best.waiter.done)
			}
			continue
		}
		waiter := best.waiter
		if waiter == nil {
			waiter = &chunkWaiter{done: make(chan struct{})}
		}
		sf.inflight[best.chunkIdx] = waiter
		fetcher := sf.fetcher
		chunkIdx := best.chunkIdx

		sf.cache.wg.Add(1)
		go sf.runChunkWorker(chunkIdx, waiter, fetcher)
	}
}

func taskHigherPriority(a, b *chunkTask) bool {
	if a.prio != b.prio {
		return a.prio < b.prio
	}
	if a.prio == prioP0 {
		if a.chunkIdx != b.chunkIdx {
			return a.chunkIdx < b.chunkIdx
		}
	}
	return a.seq < b.seq
}

func (sf *sparseFile) runChunkWorker(chunkIdx int64, waiter *chunkWaiter, fetcher ChunkFetcher) {
	defer sf.cache.wg.Done()

	// Per-chunk service-level context with 25s timeout (< host 60s timeout) so cancelling
	// one HTTP reader NEVER kills an in-flight chunk needed by concurrent waiters (NB #2).
	fetchCtx, cancel := context.WithTimeout(sf.cache.ctx, sf.cache.chunkTimeout)
	data, _, err := fetcher.FetchChunk(fetchCtx, sf.asset, chunkIdx)
	cancel()

	if err == nil {
		expected := min(sf.chunkSize, sf.totalSize-chunkIdx*sf.chunkSize)
		if int64(len(data)) != expected {
			err = fmt.Errorf("media: short chunk %d for %s: got %d want %d", chunkIdx, sf.fileID, len(data), expected)
		}
	}
	var storedOnDisk bool
	if err == nil {
		storedOnDisk, err = sf.commitChunk(chunkIdx, data)
	}

	sf.mu.Lock()
	waiter.err = err
	if err == nil && !storedOnDisk {
		// M2: Disk cap pinned by active readers -> deliver chunk directly via memory without exceeding maxDiskBytes!
		waiter.data = data
	}
	if cur, ok := sf.inflight[chunkIdx]; ok && cur == waiter {
		delete(sf.inflight, chunkIdx)
	}
	close(waiter.done)
	sf.dispatchLocked()
	sf.mu.Unlock()
}

// commitChunk enforces MaxSparseDiskBytes strictly across ALL live + retired-with-readers .sparse files (M2).
// If disk budget cannot be freed without disrupting active readers, returns (false, nil) so the worker
// serves the chunk in memory without exceeding maxDiskBytes on disk.
func (sf *sparseFile) commitChunk(chunkIdx int64, data []byte) (bool, error) {
	c := sf.cache
	needBytes := int64(len(data))

	var toClose []*sparseBacking
	c.mu.Lock()
	sf.mu.Lock()
	if sf.closed || sf.promoting || sf.backing == nil {
		sf.mu.Unlock()
		c.mu.Unlock()
		return false, nil
	}
	if sf.backing.hasChunk(chunkIdx) {
		sf.mu.Unlock()
		c.mu.Unlock()
		return true, nil
	}

	// Enforce global MaxSparseDiskBytes across ALL live + retired-with-readers .sparse files.
	if c.maxDiskBytes > 0 && c.totalSparseBytes+needBytes > c.maxDiskBytes {
		closedList, err := c.enforceDiskCapLocked(sf, needBytes)
		toClose = append(toClose, closedList...)
		if err != nil {
			sf.mu.Unlock()
			c.mu.Unlock()
			for _, b := range toClose {
				finalizeBackingFile(b)
			}
			return false, err
		}
		// M2 HARD CAP: If active readers still pin >= maxDiskBytes on disk, do NOT write past maxDiskBytes!
		// Serve this overflow chunk via memory until pinned readers close and free real disk space.
		if c.totalSparseBytes+needBytes > c.maxDiskBytes {
			sf.mu.Unlock()
			c.mu.Unlock()
			for _, cb := range toClose {
				finalizeBackingFile(cb)
			}
			return false, nil
		}
	}

	b := sf.backing
	if b == nil {
		sf.mu.Unlock()
		c.mu.Unlock()
		for _, cb := range toClose {
			finalizeBackingFile(cb)
		}
		return false, context.Canceled
	}
	b.mu.Lock()
	if b.closed || b.hasBitLocked(chunkIdx) {
		b.mu.Unlock()
		sf.mu.Unlock()
		c.mu.Unlock()
		for _, cb := range toClose {
			finalizeBackingFile(cb)
		}
		return true, nil
	}
	b.activeRefs++
	b.writtenBytes += needBytes
	c.totalSparseBytes += needBytes
	f := b.f
	b.mu.Unlock()
	sf.mu.Unlock()
	c.mu.Unlock()

	for _, cb := range toClose {
		finalizeBackingFile(cb)
	}

	// Write chunk bytes outside locks.
	n, wErr := f.WriteAt(data, chunkIdx*b.chunkSize)
	if wErr == nil && int64(n) != needBytes {
		wErr = fmt.Errorf("media: short WriteAt chunk %d: wrote %d want %d", chunkIdx, n, needBytes)
	}

	if wErr != nil {
		c.mu.Lock()
		b.mu.Lock()
		b.writtenBytes -= needBytes
		c.totalSparseBytes -= needBytes
		if c.totalSparseBytes < 0 {
			c.totalSparseBytes = 0
		}
		b.mu.Unlock()
		c.mu.Unlock()
		c.releaseBacking(b)
		return false, wErr
	}

	// Mark chunk present and check if <=32 MiB file is now 100% complete.
	c.mu.Lock()
	sf.mu.Lock()
	b.mu.Lock()
	if !b.closed && !b.hasBitLocked(chunkIdx) {
		b.setBitLocked(chunkIdx)
		b.writtenCount++
		if sf.promotable && !b.retired && b.writtenCount == b.numChunks {
			sf.promotePending = true
		}
	}
	b.mu.Unlock()
	sf.mu.Unlock()
	c.mu.Unlock()

	// Release writer's ref; if activeRefs drops to 0 and promotePending is true, this promotes synchronously!
	c.releaseBacking(b)
	return true, nil
}

// enforceDiskCapLocked frees idle sparse files first, then rotates active backings (creating a fresh
// replacement .sparse file while keeping old backings untouched until their activeReaders release them).
// Caller MUST hold c.mu AND currentSF.mu.
func (c *sparseCache) enforceDiskCapLocked(currentSF *sparseFile, needBytes int64) ([]*sparseBacking, error) {
	var toClose []*sparseBacking

	// 1. Evict idle (activeReaders == 0, no inflight workers) other sparse files in LRU order.
	for elem := c.lru.Back(); elem != nil && c.totalSparseBytes+needBytes > c.maxDiskBytes; {
		prev := elem.Prev()
		other := elem.Value.(*sparseFile)
		if other == currentSF {
			elem = prev
			continue
		}
		other.mu.Lock()
		idle := other.activeReaders == 0 && len(other.inflight) == 0 && !other.promoting
		if idle {
			other.closed = true
			ob := other.backing
			other.backing = nil
			other.mu.Unlock()

			c.lru.Remove(elem)
			delete(c.files, other.fileID)
			if ob != nil {
				if finalized := c.retireBackingLocked(ob); finalized != nil {
					toClose = append(toClose, finalized)
				}
			}
		} else {
			other.mu.Unlock()
		}
		elem = prev
	}

	if c.totalSparseBytes+needBytes <= c.maxDiskBytes {
		return toClose, nil
	}

	// 2. Rotate other active sparse files whose current backing has writtenBytes > 0 (Opus R2 §3 Wave 2 #1).
	for elem := c.lru.Back(); elem != nil && c.totalSparseBytes+needBytes > c.maxDiskBytes; {
		prev := elem.Prev()
		other := elem.Value.(*sparseFile)
		if other == currentSF {
			elem = prev
			continue
		}
		other.mu.Lock()
		if !other.closed && !other.promoting && other.backing != nil {
			other.backing.mu.Lock()
			hasBytes := other.backing.writtenBytes > 0
			other.backing.mu.Unlock()
			if hasBytes {
				newB, err := newSparseBacking(c.sparseDir, other.fileID, other, other.chunkSize, other.totalSize, other.numChunks)
				if err == nil {
					oldB := other.backing
					other.backing = newB
					c.allBackings[newB] = struct{}{}
					if finalized := c.retireBackingLocked(oldB); finalized != nil {
						toClose = append(toClose, finalized)
					}
				}
			}
		}
		other.mu.Unlock()
		elem = prev
	}

	if c.totalSparseBytes+needBytes <= c.maxDiskBytes {
		return toClose, nil
	}

	// 3. Rotate currentSF's own backing if it has writtenBytes > 0!
	// Never truncate oldB while readers may still be reading from it: oldB stays intact until
	// activeRefs drops to 0, then gets closed and unlinked to free real disk blocks.
	if currentSF.backing != nil {
		currentSF.backing.mu.Lock()
		hasBytes := currentSF.backing.writtenBytes > 0
		currentSF.backing.mu.Unlock()
		if hasBytes {
			newB, err := newSparseBacking(c.sparseDir, currentSF.fileID, currentSF, currentSF.chunkSize, currentSF.totalSize, currentSF.numChunks)
			if err != nil {
				return toClose, err
			}
			oldB := currentSF.backing
			currentSF.backing = newB
			c.allBackings[newB] = struct{}{}
			if finalized := c.retireBackingLocked(oldB); finalized != nil {
				toClose = append(toClose, finalized)
			}
		}
	}

	return toClose, nil
}

func isMoovSpeculativeMIME(mimeType string) bool {
	normalized := strings.ToLower(strings.TrimSpace(mimeType))
	if semi := strings.IndexByte(normalized, ';'); semi >= 0 {
		normalized = strings.TrimSpace(normalized[:semi])
	}
	switch normalized {
	case "video/mp4", "video/quicktime", "video/x-m4v":
		return true
	default:
		return false
	}
}
