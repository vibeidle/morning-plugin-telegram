package media_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

type delayedStubFetcher struct {
	data        []byte
	contentType string
}

func (f *delayedStubFetcher) Fetch(_ context.Context, _ store.MediaAssetRecord) (media.FetchResult, error) {
	return media.FetchResult{
		Body:        io.NopCloser(bytes.NewReader(f.data)),
		SizeBytes:   int64(len(f.data)),
		ContentType: f.contentType,
	}, nil
}

func TestStartupMediaFetcherWaitS2(t *testing.T) {
	ctx := context.Background()

	t.Run("waits_for_SetFetcher_then_serves_200", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s2-wait.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		mgr, err := media.NewManager(media.Options{
			ServiceCtx:          ctx,
			Store:               st,
			MediaDir:            filepath.Join(t.TempDir(), "media"),
			FetcherReadyTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		_, asset, err := mgr.Register(ctx, media.RegisterInput{
			SourceKey: "tg:photo:s2_wait:x",
			Kind:      "image",
			MIMEType:  "image/jpeg",
			Ext:       "jpg",
			SizeBytes: 12,
		})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}

		// HEAD while fetcher == nil returns immediately without waiting.
		headRec := httptest.NewRecorder()
		mgr.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/files/"+asset.FileID+".jpg", nil))
		if headRec.Code != http.StatusOK {
			t.Fatalf("HEAD while fetcher nil = %d, want 200", headRec.Code)
		}

		// Start GET while fetcher == nil, then wire fetcher and await completion with generous timeout.
		wantBody := []byte("HELLO_S2_IMG")
		rec := httptest.NewRecorder()
		started := make(chan struct{})
		done := make(chan struct{})
		go func() {
			close(started)
			mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".jpg", nil))
			close(done)
		}()

		<-started
		time.Sleep(30 * time.Millisecond)
		mgr.SetFetcher(&delayedStubFetcher{data: wantBody, contentType: "image/jpeg"})

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("GET did not complete after SetFetcher")
		}
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), wantBody) {
			t.Fatalf("GET after SetFetcher = (%d, %q), want (200, %q)", rec.Code, rec.Body.String(), string(wantBody))
		}
	})

	t.Run("timeout_returns_503", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s2-timeout.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		mgr, err := media.NewManager(media.Options{
			ServiceCtx:          ctx,
			Store:               st,
			MediaDir:            filepath.Join(t.TempDir(), "media"),
			FetcherReadyTimeout: 60 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		_, asset, err := mgr.Register(ctx, media.RegisterInput{
			SourceKey: "tg:photo:s2_timeout:x",
			Kind:      "image",
			MIMEType:  "image/jpeg",
			Ext:       "jpg",
			SizeBytes: 12,
		})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}

		rec := httptest.NewRecorder()
		mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".jpg", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("GET on fetcher wait timeout = %d, want 503", rec.Code)
		}
	})

	t.Run("respects_request_context_cancellation", func(t *testing.T) {
		st, err := store.Open(ctx, filepath.Join(t.TempDir(), "s2-cancel.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		mgr, err := media.NewManager(media.Options{
			ServiceCtx:          ctx,
			Store:               st,
			MediaDir:            filepath.Join(t.TempDir(), "media"),
			FetcherReadyTimeout: 30 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		_, asset, err := mgr.Register(ctx, media.RegisterInput{
			SourceKey: "tg:photo:s2_cancel:x",
			Kind:      "image",
			MIMEType:  "image/jpeg",
			Ext:       "jpg",
			SizeBytes: 12,
		})
		if err != nil {
			t.Fatalf("Register: %v", err)
		}

		reqCtx, cancel := context.WithCancel(ctx)
		rec := httptest.NewRecorder()
		started := make(chan struct{})
		done := make(chan struct{})
		go func() {
			close(started)
			mgr.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+asset.FileID+".jpg", nil).WithContext(reqCtx))
			close(done)
		}()

		<-started
		time.Sleep(30 * time.Millisecond)
		cancel()

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("ServeHTTP did not exit promptly after request context cancel (timeout is 30s)")
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("canceled ServeHTTP unexpectedly wrote response body (%d, %q)", rec.Code, rec.Body.String())
		}
	})
}
