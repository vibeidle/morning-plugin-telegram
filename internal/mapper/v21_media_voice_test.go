package mapper_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

func TestV21PhotoThreeTierThumbnailsAndProgressiveSizes(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
	}

	rawStripped := []byte{0x01, 24, 18, 0x11, 0x22, 0x33, 0x44, 0x55}
	wantStrippedB64 := base64.StdEncoding.EncodeToString(rawStripped)

	// 1. Full photo "y" + progressive medium "x" + small "m" + stripped "i".
	// Expect:
	// - model.Media[0].Thumbnail == "" (NEVER polluted for images!)
	// - payload.telegram.mediaPreviews[0].Stripped == raw base64 (NOT expanded JPEG!)
	// - payload.telegram.mediaPreviews[0].Thumb == medium thumb "x" registered as Kind:"thumb", SourceKey:"tg:photo:7001:x", SizeBytes:max(Sizes)=42000.
	reg := &recordingRegistrar{}
	photoMsg := &tg.Message{
		ID:      201,
		PeerID:  &tg.PeerUser{UserID: 10001},
		Date:    1700001000,
		Message: "sunset",
	}
	photoMsg.SetMedia(&tg.MessageMediaPhoto{
		Photo: &tg.Photo{
			ID:            7001,
			AccessHash:    88001,
			FileReference: []byte("ref-7001"),
			DCID:          5,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: rawStripped},
				&tg.PhotoSize{Type: "m", W: 320, H: 240, Size: 11000},
				&tg.PhotoSizeProgressive{Type: "x", W: 800, H: 600, Sizes: []int{9000, 21000, 42000}},
				&tg.PhotoSize{Type: "y", W: 1280, H: 960, Size: 165000},
			},
		},
	})
	mapped, err := mapper.MapTGMessage(ctx, photoMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(photo): %v", err)
	}
	var items []model.Media
	if err := json.Unmarshal([]byte(mapped.Message.MediaJSON), &items); err != nil || len(items) != 1 {
		t.Fatalf("media json = %s, err = %v", mapped.Message.MediaJSON, err)
	}
	if items[0].Thumbnail != "" {
		t.Fatalf("image MUST NOT set model.Media.Thumbnail, got %q", items[0].Thumbnail)
	}
	if items[0].Size != 165000 || items[0].Width != 1280 {
		t.Fatalf("unexpected full image item: %+v", items[0])
	}

	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if env.Telegram == nil || len(env.Telegram.MediaPreviews) != 1 {
		t.Fatalf("expected 1 MediaPreview, got %+v", env.Telegram)
	}
	p0 := env.Telegram.MediaPreviews[0]
	if p0.Stripped != wantStrippedB64 {
		t.Fatalf("Stripped = %q, want raw base64 %q", p0.Stripped, wantStrippedB64)
	}
	if !strings.HasPrefix(p0.Thumb, "media://") {
		t.Fatalf("expected medium thumb media:// ref, got %q", p0.Thumb)
	}

	var foundMedThumb bool
	for _, in := range reg.inputs {
		if in.SourceKey == "tg:photo:7001:x" && in.Kind == "thumb" && in.ThumbSize == "x" && in.SizeBytes == 42000 && in.TGFileID == 7001 {
			foundMedThumb = true
		}
	}
	if !foundMedThumb {
		t.Fatalf("expected medium thumb registration tg:photo:7001:x (Kind=thumb, SizeBytes=42000), got %+v", reg.inputs)
	}

	// 2. Photo whose largest is "x" and smaller is "m" -> Tier 2 falls back to "m" ("x" excluded since same as full).
	reg2 := &recordingRegistrar{}
	photoMsg2 := &tg.Message{
		ID:     202,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700001001,
	}
	photoMsg2.SetMedia(&tg.MessageMediaPhoto{
		Photo: &tg.Photo{
			ID:         7002,
			AccessHash: 88002,
			DCID:       5,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoSize{Type: "m", W: 320, H: 200, Size: 8200},
				&tg.PhotoSizeProgressive{Type: "x", W: 800, H: 500, Sizes: []int{12000, 55000}},
			},
		},
	})
	mapped2, err := mapper.MapTGMessage(ctx, photoMsg2, ents, 999, "me", reg2)
	if err != nil {
		t.Fatalf("MapTGMessage(photo2): %v", err)
	}
	var env2 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(mapped2.Message.PayloadJSON), &env2)
	if env2.Telegram == nil || len(env2.Telegram.MediaPreviews) != 1 || env2.Telegram.MediaPreviews[0].Thumb == "" {
		t.Fatalf("expected fallback m thumb preview, got %+v", env2.Telegram)
	}
	var foundM bool
	for _, in := range reg2.inputs {
		if in.SourceKey == "tg:photo:7002:m" && in.Kind == "thumb" && in.ThumbSize == "m" && in.SizeBytes == 8200 {
			foundM = true
		}
	}
	if !foundM {
		t.Fatalf("expected m thumb registration, got %+v", reg2.inputs)
	}

	// 3. Photo with PhotoCachedSize fallback -> inline bytes registered cleanly.
	reg3 := &recordingRegistrar{}
	cachedJPEG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0xFF, 0xD9}
	photoMsg3 := &tg.Message{
		ID:     203,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700001002,
	}
	photoMsg3.SetMedia(&tg.MessageMediaPhoto{
		Photo: &tg.Photo{
			ID:         7003,
			AccessHash: 88003,
			DCID:       5,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoCachedSize{Type: "s", W: 100, H: 80, Bytes: cachedJPEG},
				&tg.PhotoSize{Type: "x", W: 800, H: 640, Size: 50000},
			},
		},
	})
	mapped3, err := mapper.MapTGMessage(ctx, photoMsg3, ents, 999, "me", reg3)
	if err != nil {
		t.Fatalf("MapTGMessage(photo3): %v", err)
	}
	var env3 contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(mapped3.Message.PayloadJSON), &env3)
	if env3.Telegram == nil || len(env3.Telegram.MediaPreviews) != 1 || env3.Telegram.MediaPreviews[0].Thumb == "" {
		t.Fatalf("expected PhotoCachedSize thumb preview, got %+v", env3.Telegram)
	}
	var foundCached bool
	for _, in := range reg3.inputs {
		if in.SourceKey == "tg:photo:7003:s" && in.Kind == "thumb" && len(in.InlineBytes) == len(cachedJPEG) {
			foundCached = true
		}
	}
	if !foundCached {
		t.Fatalf("expected cached thumb with InlineBytes, got %+v", reg3.inputs)
	}

	// 4. Photo with only a single size (no stripped, no smaller thumb) -> MediaPreviews omitted (nil).
	reg4 := &recordingRegistrar{}
	photoMsg4 := &tg.Message{
		ID:     204,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700001003,
	}
	photoMsg4.SetMedia(&tg.MessageMediaPhoto{
		Photo: &tg.Photo{
			ID:         7004,
			AccessHash: 88004,
			DCID:       5,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoSize{Type: "x", W: 800, H: 600, Size: 40000},
			},
		},
	})
	mapped4, err := mapper.MapTGMessage(ctx, photoMsg4, ents, 999, "me", reg4)
	if err != nil {
		t.Fatalf("MapTGMessage(photo4): %v", err)
	}
	if strings.Contains(mapped4.Message.PayloadJSON, "mediaPreviews") {
		t.Fatalf("expected mediaPreviews omitted when empty, got %s", mapped4.Message.PayloadJSON)
	}
}

func TestV21VideoCoverImageDocAndWebPageThumbnails(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
	}

	// 1. Layer 195+ VideoCover takes priority over doc.Thumbs and populates media.Thumbnail + MediaPreviews[0].Stripped.
	reg := &recordingRegistrar{}
	coverStripped := []byte{0x01, 32, 18, 0xAA, 0xBB}
	videoMsg := &tg.Message{
		ID:     301,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700002000,
	}
	videoMsg.SetMedia(&tg.MessageMediaDocument{
		Video: true,
		Document: &tg.Document{
			ID:         8001,
			AccessHash: 91001,
			DCID:       5,
			MimeType:   "video/mp4",
			Size:       2_000_000,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeVideo{Duration: 25, W: 1920, H: 1080},
			},
			Thumbs: []tg.PhotoSizeClass{
				&tg.PhotoSize{Type: "m", W: 320, H: 180, Size: 5000},
			},
		},
		VideoCover: &tg.Photo{
			ID:            8099,
			AccessHash:    91099,
			FileReference: []byte("cover-ref"),
			DCID:          5,
			Sizes: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: coverStripped},
				&tg.PhotoSize{Type: "x", W: 800, H: 450, Size: 24000},
			},
		},
	})
	mapped, err := mapper.MapTGMessage(ctx, videoMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(videoCover): %v", err)
	}
	var items []model.Media
	_ = json.Unmarshal([]byte(mapped.Message.MediaJSON), &items)
	if len(items) != 1 || !strings.Contains(items[0].Thumbnail, "tg:photo:8099:x") {
		t.Fatalf("expected VideoCover thumb tg:photo:8099:x in media.Thumbnail, got %+v", items)
	}
	var env contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env)
	if env.Telegram == nil || len(env.Telegram.MediaPreviews) != 1 ||
		env.Telegram.MediaPreviews[0].Stripped != base64.StdEncoding.EncodeToString(coverStripped) {
		t.Fatalf("expected cover stripped preview, got %+v", env.Telegram)
	}

	// 2. Image original-file document (kind == "file", mime == "image/png") -> MediaPreviews populated, media.Thumbnail stays "".
	regImgDoc := &recordingRegistrar{}
	docStripped := []byte{0x01, 20, 20, 0xCC, 0xDD}
	imgDocMsg := &tg.Message{
		ID:     302,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700002001,
	}
	imgDocMsg.SetMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:         8002,
			AccessHash: 91002,
			DCID:       5,
			MimeType:   "image/png",
			Size:       4_500_000,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeFilename{FileName: "diagram.png"},
				&tg.DocumentAttributeImageSize{W: 2400, H: 1600},
			},
			Thumbs: []tg.PhotoSizeClass{
				&tg.PhotoStrippedSize{Type: "i", Bytes: docStripped},
				&tg.PhotoSize{Type: "m", W: 320, H: 213, Size: 9500},
			},
		},
	})
	mappedImgDoc, err := mapper.MapTGMessage(ctx, imgDocMsg, ents, 999, "me", regImgDoc)
	if err != nil {
		t.Fatalf("MapTGMessage(imgDoc): %v", err)
	}
	items = nil
	_ = json.Unmarshal([]byte(mappedImgDoc.Message.MediaJSON), &items)
	if len(items) != 1 || items[0].Type != "file" || items[0].Thumbnail != "" {
		t.Fatalf("image document MUST NOT set media.Thumbnail, got %+v", items)
	}
	var envImgDoc contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(mappedImgDoc.Message.PayloadJSON), &envImgDoc)
	if envImgDoc.Telegram == nil || len(envImgDoc.Telegram.MediaPreviews) != 1 ||
		!strings.Contains(envImgDoc.Telegram.MediaPreviews[0].Thumb, "tg:doc:8002:thumb:m") ||
		envImgDoc.Telegram.MediaPreviews[0].Stripped != base64.StdEncoding.EncodeToString(docStripped) {
		t.Fatalf("unexpected image document MediaPreviews: %+v", envImgDoc.Telegram)
	}

	// 3. MessageMediaWebPage with wp.Photo -> env.Link.Thumbnail populated.
	regWP := &recordingRegistrar{}
	wpMsg := &tg.Message{
		ID:      303,
		PeerID:  &tg.PeerUser{UserID: 10001},
		Date:    1700002002,
		Message: "Check https://example.org/post",
	}
	wpMsg.SetMedia(&tg.MessageMediaWebPage{
		Webpage: &tg.WebPage{
			ID:          9901,
			URL:         "https://example.org/post",
			SiteName:    "Example",
			Title:       "Example Post",
			Description: "Summary text",
			Photo: &tg.Photo{
				ID:            8055,
				AccessHash:    91055,
				FileReference: []byte("wp-ref"),
				DCID:          5,
				Sizes: []tg.PhotoSizeClass{
					&tg.PhotoSize{Type: "m", W: 320, H: 180, Size: 7000},
					&tg.PhotoSize{Type: "x", W: 800, H: 450, Size: 22000},
				},
			},
		},
	})
	mappedWP, err := mapper.MapTGMessage(ctx, wpMsg, ents, 999, "me", regWP)
	if err != nil {
		t.Fatalf("MapTGMessage(webpage): %v", err)
	}
	var envWP contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(mappedWP.Message.PayloadJSON), &envWP)
	if envWP.Link == nil || !strings.Contains(envWP.Link.Thumbnail, "tg:photo:8055:x") {
		t.Fatalf("expected env.Link.Thumbnail with tg:photo:8055:x, got %+v", envWP.Link)
	}
}

func TestV21VoiceRegistersSeparateCafFileID(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
	}

	// 1. MTProto voice message -> registers both tg:doc:9001 (ogg) and tg:doc:9001:caf (voice_caf, SizeBytes: 0).
	reg := &recordingRegistrar{}
	voiceMsg := &tg.Message{
		ID:     401,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700003000,
	}
	voiceMsg.SetMedia(&tg.MessageMediaDocument{
		Voice: true,
		Document: &tg.Document{
			ID:            9001,
			AccessHash:    77001,
			FileReference: []byte("voice-ref"),
			DCID:          5,
			MimeType:      "audio/ogg",
			Size:          12345,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAudio{Voice: true, Duration: 7, Waveform: []byte{1, 2, 3}},
			},
		},
	})
	mapped, err := mapper.MapTGMessage(ctx, voiceMsg, ents, 999, "me", reg)
	if err != nil {
		t.Fatalf("MapTGMessage(voice): %v", err)
	}
	var env contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env)
	if env.Telegram == nil || !strings.HasPrefix(env.Telegram.VoiceCafRef, "media://") || !strings.HasSuffix(env.Telegram.VoiceCafRef, ".caf") {
		t.Fatalf("expected media://....caf VoiceCafRef, got %+v", env.Telegram)
	}

	var foundOgg, foundCaf bool
	for _, in := range reg.inputs {
		if in.SourceKey == "tg:doc:9001" && in.Kind == "voice" && in.SizeBytes == 12345 {
			foundOgg = true
		}
		if in.SourceKey == "tg:doc:9001:caf" && in.Kind == "voice_caf" && in.MIMEType == "audio/x-caf" && in.Ext == "caf" && in.SizeBytes == 0 && in.TGFileID == 9001 {
			foundCaf = true
		}
	}
	if !foundOgg || !foundCaf {
		t.Fatalf("expected both Ogg and CAF registrations (foundOgg=%v, foundCaf=%v), inputs=%+v", foundOgg, foundCaf, reg.inputs)
	}

	// 2. Bot API voice message -> also registers separate bot:<uid>:caf asset.
	regBot := &recordingRegistrar{}
	botMsg := botapi.Message{
		MessageID: 402,
		Date:      1700003001,
		Chat:      botapi.Chat{ID: 10001, Type: "private", FirstName: "Alice"},
		From:      &botapi.User{ID: 10001, FirstName: "Alice"},
		Voice: &botapi.Voice{
			FileID:       "AwACAgIAAxkBAAIB",
			FileUniqueID: "AgADVoiceUniq1",
			Duration:     5,
			MIMEType:     "audio/ogg",
			FileSize:     8888,
		},
	}
	botMapped, err := mapper.MapBotMessage(ctx, &botMsg, &botapi.User{ID: 999, Username: "mybot"}, regBot)
	if err != nil {
		t.Fatalf("MapBotMessage(voice): %v", err)
	}
	var botEnv contract.MessagePayloadEnvelope
	_ = json.Unmarshal([]byte(botMapped.Message.PayloadJSON), &botEnv)
	if botEnv.Telegram == nil || !strings.HasSuffix(botEnv.Telegram.VoiceCafRef, ".caf") {
		t.Fatalf("expected bot VoiceCafRef, got %+v", botEnv.Telegram)
	}
	var foundBotCaf bool
	for _, in := range regBot.inputs {
		if in.SourceKey == "bot:AgADVoiceUniq1:caf" && in.Kind == "voice_caf" && in.SizeBytes == 0 {
			foundBotCaf = true
		}
	}
	if !foundBotCaf {
		t.Fatalf("expected bot CAF registration, inputs=%+v", regBot.inputs)
	}
}

type blockingGIFFetcher struct {
	payload   []byte
	blockCh   chan struct{}
	startedCh chan struct{}
	startOnce sync.Once
	fetchCnt  atomic.Int32
	streamCnt atomic.Int32
}

func (f *blockingGIFFetcher) Fetch(ctx context.Context, _ store.MediaAssetRecord) (media.FetchResult, error) {
	f.fetchCnt.Add(1)
	f.startOnce.Do(func() { close(f.startedCh) })
	select {
	case <-f.blockCh:
	case <-ctx.Done():
		return media.FetchResult{}, ctx.Err()
	}
	return media.FetchResult{
		Body:        io.NopCloser(bytes.NewReader(f.payload)),
		SizeBytes:   int64(len(f.payload)),
		ContentType: "image/gif",
	}, nil
}

func (f *blockingGIFFetcher) OpenStream(_ context.Context, _ store.MediaAssetRecord, offset, length int64) (io.ReadCloser, int64, string, error) {
	f.streamCnt.Add(1)
	end := int64(len(f.payload))
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(f.payload[offset:end])), int64(len(f.payload)), "image/gif", nil
}

func TestV21AnimatedImageGIFRangeStreamsImmediatelyAndCachesInBackgroundM5(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	svcCtx, cancel := context.WithCancel(ctx)
	const twoMiB = 2 << 20
	gifBytes := bytes.Repeat([]byte("GIF89a01"), twoMiB/8)

	bf := &blockingGIFFetcher{
		payload:   gifBytes,
		blockCh:   make(chan struct{}),
		startedCh: make(chan struct{}),
	}
	mgr, err := media.NewManager(media.Options{
		ServiceCtx:    svcCtx,
		Store:         st,
		MediaDir:      filepath.Join(t.TempDir(), "media"),
		QuotaBytes:    64 << 20,
		Fetcher:       bf,
		StreamFetcher: bf,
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

	ents := tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Alice"}},
	}
	gifMsg := &tg.Message{
		ID:     505,
		PeerID: &tg.PeerUser{UserID: 10001},
		Date:   1700005000,
	}
	gifMsg.SetMedia(&tg.MessageMediaDocument{
		Document: &tg.Document{
			ID:         9505,
			AccessHash: 77505,
			DCID:       5,
			MimeType:   "image/gif",
			Size:       twoMiB,
			Attributes: []tg.DocumentAttributeClass{
				&tg.DocumentAttributeAnimated{},
				&tg.DocumentAttributeFilename{FileName: "party.gif"},
			},
		},
	})

	mapped, err := mapper.MapTGMessage(ctx, gifMsg, ents, 999, "me", mgr)
	if err != nil {
		t.Fatalf("MapTGMessage(image/gif): %v", err)
	}
	var items []model.Media
	if err := json.Unmarshal([]byte(mapped.Message.MediaJSON), &items); err != nil || len(items) != 1 {
		t.Fatalf("media json = %s, err = %v", mapped.Message.MediaJSON, err)
	}
	if items[0].Type != "video" || items[0].MIMEType != "image/gif" {
		t.Fatalf("expected Kind=video MIMEType=image/gif, got %+v", items[0])
	}

	path := "/files/" + strings.TrimPrefix(items[0].URL, "media://")

	// 1. With full-file Fetch BLOCKED, Range: bytes=0-1023 MUST stream 206 immediately via sparse cache
	// without triggering competing Fetcher.Fetch!
	req1 := httptest.NewRequest(http.MethodGet, path, nil)
	req1.Header.Set("Range", "bytes=0-1023")
	rec1 := httptest.NewRecorder()
	mgr.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusPartialContent || rec1.Body.Len() != 1024 || !bytes.Equal(rec1.Body.Bytes(), gifBytes[:1024]) {
		t.Fatalf("M5 violation: image/gif Range #1 = (%d, len=%d), want 206 with 1024 bytes", rec1.Code, rec1.Body.Len())
	}
	if bf.fetchCnt.Load() != 0 {
		t.Fatalf("image/gif Range MUST NOT call blocked full-file Fetch, got %d calls", bf.fetchCnt.Load())
	}

	// 2. Wait for P2 sequential lookahead (chunks 1..3) to complete all 4 chunks of the 2 MiB GIF
	// and atomically promote to permanent disk cache, then verify subsequent Range hits local disk!
	mgr.WaitBackground()
	close(bf.blockCh)

	if total, _ := st.TotalCachedMediaBytes(ctx); total != twoMiB {
		t.Fatalf("cached bytes after sparse gif promotion = %d, want %d", total, twoMiB)
	}
	callsAfterPromote := bf.streamCnt.Load()

	req2 := httptest.NewRequest(http.MethodGet, path, nil)
	req2.Header.Set("Range", "bytes=1048576-1049599")
	rec2 := httptest.NewRecorder()
	mgr.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusPartialContent || !bytes.Equal(rec2.Body.Bytes(), gifBytes[1048576:1049600]) {
		t.Fatalf("post-cache image/gif Range #2 = (%d, len=%d), want 206", rec2.Code, rec2.Body.Len())
	}
	if bf.streamCnt.Load() != callsAfterPromote {
		t.Fatalf("post-cache Range should hit disk without extra OpenStream calls, got %d -> %d", callsAfterPromote, bf.streamCnt.Load())
	}
}
