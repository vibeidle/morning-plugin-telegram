package media

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestBuildInputFileLocationDocThumbVsPhoto(t *testing.T) {
	// 1. Document thumbnail (kind="thumb", source_key="tg:doc:...:thumb:m") MUST produce InputDocumentFileLocation with ThumbSize.
	docThumbLoc, err := buildInputFileLocation(store.MediaAssetRecord{
		FileID:        "file_docthumb",
		SourceKey:     "tg:doc:778899:thumb:m",
		Kind:          "thumb",
		TGFileID:      778899,
		TGAccessHash:  123456789,
		FileReference: []byte{1, 2, 3},
		ThumbSize:     "m",
	})
	if err != nil {
		t.Fatalf("buildInputFileLocation(doc thumb): %v", err)
	}
	docLoc, ok := docThumbLoc.(*tg.InputDocumentFileLocation)
	if !ok {
		t.Fatalf("expected *tg.InputDocumentFileLocation for doc thumb, got %T", docThumbLoc)
	}
	if docLoc.ID != 778899 || docLoc.AccessHash != 123456789 || docLoc.ThumbSize != "m" {
		t.Fatalf("unexpected InputDocumentFileLocation: %+v", docLoc)
	}

	// 2. Even if Kind=="image" with SourceKey starting with "tg:doc:", MUST still produce InputDocumentFileLocation.
	docThumbImgKind, err := buildInputFileLocation(store.MediaAssetRecord{
		FileID:       "file_docthumb2",
		SourceKey:    "tg:doc:778899:thumb:s",
		Kind:         "image",
		TGFileID:     778899,
		TGAccessHash: 123456789,
		ThumbSize:    "s",
	})
	if err != nil {
		t.Fatalf("buildInputFileLocation(doc thumb image kind): %v", err)
	}
	if _, ok := docThumbImgKind.(*tg.InputDocumentFileLocation); !ok {
		t.Fatalf("expected *tg.InputDocumentFileLocation for tg:doc: source key, got %T", docThumbImgKind)
	}

	// 3. Regular photo (Kind="image", SourceKey="tg:photo:...") MUST still produce InputPhotoFileLocation.
	photoLoc, err := buildInputFileLocation(store.MediaAssetRecord{
		FileID:       "file_photo",
		SourceKey:    "tg:photo:5566:x",
		Kind:         "image",
		TGFileID:     5566,
		TGAccessHash: 987654,
		ThumbSize:    "x",
	})
	if err != nil {
		t.Fatalf("buildInputFileLocation(photo): %v", err)
	}
	pLoc, ok := photoLoc.(*tg.InputPhotoFileLocation)
	if !ok || pLoc.ThumbSize != "x" {
		t.Fatalf("expected *tg.InputPhotoFileLocation with ThumbSize=x, got %T (%+v)", photoLoc, photoLoc)
	}
}

func TestManagerRegisterInlineBytesThumbServes200OK(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	mgr, err := NewManager(Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
		// No Fetcher configured: inline bytes MUST be served directly from local cache!
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	jpegBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xFF, 0xD9}
	ref, asset, err := mgr.Register(ctx, RegisterInput{
		SourceKey:   "tg:doc:9988:thumb:i",
		SessionID:   "-100123",
		MsgID:       42,
		Kind:        "thumb",
		TGFileID:    9988,
		ThumbSize:   "i",
		MIMEType:    "image/jpeg",
		Ext:         "jpg",
		InlineBytes: jpegBytes,
	})
	if err != nil {
		t.Fatalf("Register inline thumb: %v", err)
	}
	if asset.Status != store.MediaStatusCached || asset.LocalPath == "" {
		t.Fatalf("expected inline thumb to be cached immediately, got status=%q path=%q", asset.Status, asset.LocalPath)
	}

	path := "/files/" + strings.TrimPrefix(ref, "media://")
	rec := httptest.NewRecorder()
	mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200 (body=%q)", path, rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/jpeg") {
		t.Fatalf("Content-Type = %q, want image/jpeg", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), jpegBytes) {
		t.Fatalf("response bytes mismatch")
	}
}

func TestGotdDownloaderResolveAvatarLocationPrefersAvatarResolver(t *testing.T) {
	var usedAvatarResolver bool
	var usedGenericResolver bool

	dl := &GotdDownloader{
		ResolvePeer: func(_ context.Context, _ string) (tg.InputPeerClass, error) {
			usedGenericResolver = true
			return nil, errors.New("strict resolver rejects min_only")
		},
		ResolveAvatarPeer: func(_ context.Context, asset store.MediaAssetRecord) (tg.InputPeerClass, error) {
			usedAvatarResolver = true
			return &tg.InputPeerUser{UserID: 990001001, AccessHash: 777000111222333}, nil
		},
	}

	loc, err := dl.resolveDownloadLocation(context.Background(), store.MediaAssetRecord{
		FileID:    "file_avatar",
		SessionID: "990001001",
		Kind:      "avatar",
		TGFileID:  999888777,
	})
	if err != nil {
		t.Fatalf("resolveDownloadLocation(avatar): %v", err)
	}
	if !usedAvatarResolver || usedGenericResolver {
		t.Fatalf("expected ResolveAvatarPeer only, got avatar=%v generic=%v", usedAvatarResolver, usedGenericResolver)
	}
	photoLoc, ok := loc.(*tg.InputPeerPhotoFileLocation)
	if !ok {
		t.Fatalf("expected *tg.InputPeerPhotoFileLocation, got %T", loc)
	}
	uPeer, ok := photoLoc.Peer.(*tg.InputPeerUser)
	if !ok || uPeer.UserID != 990001001 || uPeer.AccessHash != 777000111222333 {
		t.Fatalf("unexpected avatar peer: %+v", photoLoc.Peer)
	}

	// When ResolveAvatarPeer returns error, resolveDownloadLocation returns ErrKindNotFound (never AccessHash=0).
	dlFail := &GotdDownloader{
		ResolveAvatarPeer: func(_ context.Context, _ store.MediaAssetRecord) (tg.InputPeerClass, error) {
			return nil, errors.New("missing hash")
		},
	}
	_, err = dlFail.resolveDownloadLocation(context.Background(), store.MediaAssetRecord{
		FileID:    "file_avatar2",
		SessionID: "990001001",
		Kind:      "avatar",
		TGFileID:  999888777,
	})
	if botapi.KindOf(err) != botapi.ErrKindNotFound {
		t.Fatalf("expected ErrKindNotFound on avatar peer error, got %v", err)
	}
}

type stubSourceFetcher struct {
	data        []byte
	contentType string
}

func (f *stubSourceFetcher) Fetch(_ context.Context, _ store.MediaAssetRecord) (FetchResult, error) {
	return FetchResult{
		Body:        io.NopCloser(bytes.NewReader(f.data)),
		SizeBytes:   int64(len(f.data)),
		ContentType: f.contentType,
	}, nil
}

func TestRepeatedStickerThumbRegisterPreservesSniffedJPEGHeader(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	var jpgBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	if err := jpeg.Encode(&jpgBuf, img, nil); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	jpegBytes := jpgBuf.Bytes()

	mgr, err := NewManager(Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
		Fetcher:    &stubSourceFetcher{data: jpegBytes, contentType: "application/octet-stream"},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	in := RegisterInput{
		SourceKey:    "tg:doc:1122:thumb:s",
		SessionID:    "-100123",
		MsgID:        1,
		Kind:         "thumb",
		DCID:         5,
		TGFileID:     1122,
		TGAccessHash: 999,
		ThumbSize:    "s",
		MIMEType:     "image/webp",
		Ext:          "webp",
	}

	// 1. First registration + GET downloads JPEG and sniffs Content-Type: image/jpeg.
	ref1, _, err := mgr.Register(ctx, in)
	if err != nil {
		t.Fatalf("Register #1: %v", err)
	}
	path1 := "/files/" + strings.TrimPrefix(ref1, "media://")
	rec1 := httptest.NewRecorder()
	mgr.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, path1, nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET #1 = %d, want 200", rec1.Code)
	}
	if ct := rec1.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/jpeg") {
		t.Fatalf("GET #1 Content-Type = %q, want image/jpeg", ct)
	}

	// 2. Second message re-registers same sticker thumb with default image/webp.
	in.MsgID = 2
	ref2, _, err := mgr.Register(ctx, in)
	if err != nil {
		t.Fatalf("Register #2: %v", err)
	}
	path2 := "/files/" + strings.TrimPrefix(ref2, "media://")
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, path2, nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("GET #2 = %d, want 200", rec2.Code)
	}
	if ct := rec2.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/jpeg") {
		t.Fatalf("GET #2 Content-Type = %q, want image/jpeg (clobbered by duplicate Register)", ct)
	}
	if !bytes.Equal(rec2.Body.Bytes(), jpegBytes) {
		t.Fatalf("GET #2 body mismatch")
	}
}
