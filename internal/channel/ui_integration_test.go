package channel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/mediaref"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/telegramui"
)

// TestAuthExpiredBotServesEmbeddedUIManifestAndAssetsWhileGatingMedia verifies PR #5 M1:
//  1. A synthetic Bot account whose token is rejected (401 -> auth_expired) still exposes
//     the real embedded custom Telegram UI via `ui://manifest` with valid document/assets/bundleSHA256.
//  2. `file.resolve`, `GET /files/*`, and `HEAD /files/*` for entry HTML, JS, and CSS bypass
//     the auth_expired gate and return byte-exact SHA-256 verified content (while POST returns 405).
//  3. Uncached Telegram media on the SAME auth_expired account remains gated (503) with ZERO upstream getFile calls.
func TestAuthExpiredBotServesEmbeddedUIManifestAndAssetsWhileGatingMedia(t *testing.T) {
	t.Parallel()
	const token = "7123456:REVOKED_SYNTH_TOKEN"

	var getFileCalls atomic.Int32
	fakeTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/getMe"):
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			getFileCalls.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Unauthorized"}`))
		}
	}))
	defer fakeTG.Close()

	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(dir, "telegram.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	botClient, err := botapi.NewClient(token, botapi.WithBaseURL(fakeTG.URL))
	if err != nil {
		t.Fatalf("botapi.NewClient: %v", err)
	}
	defer botClient.Close()

	mediaMgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(dir, "media"),
		QuotaBytes: contract.DefaultMediaQuotaBytes,
		Fetcher:    &media.BotAPIFetcher{Client: botClient},
	})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}

	bs, err := NewBotService(BotServiceOptions{
		AccountID:  "bot:7123456",
		BoundTGID:  7123456,
		Label:      "Offline Bot",
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(dir, "state"),
		Store:      st,
		Media:      mediaMgr,
		BotClient:  botClient,
		UIProvider: telegramui.NewProvider(),
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewBotService: %v", err)
	}

	// Trigger real 401 Bootstrap -> connectionState transitions to auth_expired.
	if bootErr := bs.Bootstrap(ctx); bootErr == nil {
		t.Fatalf("expected Bootstrap error on 401 token, got nil")
	}
	state, _, _, _, _ := bs.StateSnapshot()
	if state != contract.ConnectionStateAuthExpired {
		t.Fatalf("connectionState = %q, want %q", state, contract.ConnectionStateAuthExpired)
	}

	// 1. List resources & read ui://manifest via morning pkg/channel HTTP resource surface.
	listRec := httptest.NewRecorder()
	bs.Service().ServeHTTP(listRec, httptest.NewRequest(http.MethodGet, "/resources", nil))
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), model.UIManifestResourceURI) {
		t.Fatalf("GET /resources = (%d, %s), want ui://manifest", listRec.Code, listRec.Body.String())
	}

	readReq := httptest.NewRequest(http.MethodPost, "/resources/read", strings.NewReader(`{"uri":"ui://manifest"}`))
	readReq.Header.Set("Content-Type", "application/json")
	readRec := httptest.NewRecorder()
	bs.Service().ServeHTTP(readRec, readReq)
	if readRec.Code != http.StatusOK {
		t.Fatalf("POST /resources/read ui://manifest = (%d, %s)", readRec.Code, readRec.Body.String())
	}
	var readEnv struct {
		Data struct {
			Contents []struct {
				URI      string `json:"uri"`
				MIMEType string `json:"mimeType"`
				Text     string `json:"text"`
			} `json:"contents"`
		} `json:"data"`
	}
	if err := json.Unmarshal(readRec.Body.Bytes(), &readEnv); err != nil {
		t.Fatalf("decode /resources/read envelope: %v", err)
	}
	if len(readEnv.Data.Contents) != 1 || readEnv.Data.Contents[0].URI != model.UIManifestResourceURI {
		t.Fatalf("unexpected /resources/read contents: %+v", readEnv.Data.Contents)
	}

	var manifest model.UIManifest
	if err := json.Unmarshal([]byte(readEnv.Data.Contents[0].Text), &manifest); err != nil {
		t.Fatalf("decode ui://manifest JSON: %v", err)
	}
	if manifest.BuiltinView != "conversation" || manifest.UI == nil || !manifest.UI.Bundle || manifest.UI.Bridge != 1 || manifest.UI.Header != model.CustomUIHeaderView {
		t.Fatalf("unexpected ui://manifest metadata: %+v", manifest)
	}
	if manifest.UI.Capabilities != nil {
		t.Fatalf("manifest.UI.Capabilities = %+v, want nil", manifest.UI.Capabilities)
	}

	// 2. Verify file.resolve, GET, HEAD, and POST(405) for entry HTML and all bundled JS/CSS assets while auth_expired.
	allRefs := []string{manifest.UI.Document}
	for _, decl := range manifest.UI.Assets {
		allRefs = append(allRefs, decl.Ref)
	}
	resolveCode, resolveResp := callToolJSON(t, bs.Service(), model.ToolFileResolve, model.FileResolveRequest{Refs: allRefs})
	if resolveCode != http.StatusOK {
		t.Fatalf("file.resolve while auth_expired = (%d, %+v)", resolveCode, resolveResp)
	}
	var resolved model.FileResolveResponse
	if err := json.Unmarshal(resolveResp.Data, &resolved); err != nil {
		t.Fatalf("decode FileResolveResponse: %v", err)
	}
	if len(resolved.Items) != len(allRefs) {
		t.Fatalf("file.resolve item count = %d, want %d", len(resolved.Items), len(allRefs))
	}
	for _, item := range resolved.Items {
		if item.Error != "" || item.URL != "" {
			t.Fatalf("UI asset file.resolve item = %+v, want empty URL and no error", item)
		}
	}

	fetchedFiles := make(map[string][]byte, 1+len(manifest.UI.Assets))
	checkAssetHTTP := func(relPath, ref, wantSHA string) {
		t.Helper()
		parsed, err := mediaref.Parse(ref)
		if err != nil {
			t.Fatalf("mediaref.Parse(%q): %v", ref, err)
		}
		filePath := "/files/" + parsed.FilePath()

		// HEAD
		headRec := httptest.NewRecorder()
		bs.Service().ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, filePath, nil))
		if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 || headRec.Header().Get("Content-Length") == "" {
			t.Fatalf("HEAD %s = (code=%d, bodyLen=%d, contentLen=%q)", filePath, headRec.Code, headRec.Body.Len(), headRec.Header().Get("Content-Length"))
		}

		// GET
		getRec := httptest.NewRecorder()
		bs.Service().ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, filePath, nil))
		if getRec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", filePath, getRec.Code)
		}
		sum := sha256.Sum256(getRec.Body.Bytes())
		gotSHA := hex.EncodeToString(sum[:])
		if gotSHA != wantSHA {
			t.Fatalf("GET %s SHA-256 = %s, want %s", filePath, gotSHA, wantSHA)
		}
		fetchedFiles[relPath] = getRec.Body.Bytes()

		// POST -> 405 Method Not Allowed (rejected by morning SDK / telegramui)
		postRec := httptest.NewRecorder()
		bs.Service().ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, filePath, nil))
		if postRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST %s = %d, want 405", filePath, postRec.Code)
		}
	}

	checkAssetHTTP(telegramui.EntryPath, manifest.UI.Document, manifest.UI.SHA256)
	var hasJS, hasCSS bool
	for relPath, decl := range manifest.UI.Assets {
		if strings.HasSuffix(relPath, ".js") {
			hasJS = true
		}
		if strings.HasSuffix(relPath, ".css") {
			hasCSS = true
		}
		checkAssetHTTP(relPath, decl.Ref, decl.SHA256)
	}
	if !hasJS || !hasCSS {
		t.Fatalf("manifest.UI.Assets missing JS or CSS (hasJS=%v hasCSS=%v)", hasJS, hasCSS)
	}

	// Verify bundleSHA256 matches Morning Snapshot.Digest() across the HTTP-served bytes.
	gotBundleDigest := telegramui.ComputeSnapshotDigest(telegramui.EntryPath, fetchedFiles)
	if gotBundleDigest != manifest.UI.BundleSHA256 {
		t.Fatalf("HTTP-served bundleSHA256 = %s, want %s", gotBundleDigest, manifest.UI.BundleSHA256)
	}

	// 3. Regular uncached Telegram media on the SAME auth_expired account MUST remain gated (503) with 0 getFile calls.
	mediaRef, mediaAsset, err := mediaMgr.Register(ctx, media.RegisterInput{
		SourceKey: "tg:bot:uncached:991",
		SessionID: "42",
		MsgID:     991,
		Kind:      model.MediaTypeImage,
		BotFileID: "AgACAgIAAxkBAAIB_uncached",
		MIMEType:  "image/jpeg",
		Ext:       "jpg",
		SizeBytes: 1024,
	})
	if err != nil {
		t.Fatalf("mediaMgr.Register: %v", err)
	}
	_ = mediaRef
	mediaRec := httptest.NewRecorder()
	bs.Service().ServeHTTP(mediaRec, httptest.NewRequest(http.MethodGet, "/files/"+mediaAsset.FileID+".jpg", nil))
	if mediaRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET uncached media while auth_expired = %d (%s), want 503", mediaRec.Code, mediaRec.Body.String())
	}
	if getFileCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream getFile calls while auth_expired, got %d", getFileCalls.Load())
	}
	// Verify time-sensitive write gate remains intact too.
	bs.setState(contract.ConnectionStateAuthExpired, "token revoked", time.Time{})
	writeCode, writeResp := callToolJSON(t, bs.Service(), model.ToolMessageSend, model.SendRequest{
		SessionID: "42",
		Contents:  []model.SendContent{{Type: model.MessageTypeText, Content: "blocked"}},
	})
	if writeCode != http.StatusServiceUnavailable || writeResp.Code != "channel.action_required" {
		t.Fatalf("message.send while auth_expired = (%d, %q), want (503, channel.action_required)", writeCode, writeResp.Code)
	}
}
