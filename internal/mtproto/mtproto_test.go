package mtproto_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

type fakeUpdateSink struct {
	handleCalls   atomic.Int32
	affectedCalls atomic.Int32
	returnErr     error
}

func (f *fakeUpdateSink) Handle(_ context.Context, _ tg.UpdatesClass) error {
	f.handleCalls.Add(1)
	return f.returnErr
}

func (f *fakeUpdateSink) HandleAffected(_ context.Context, _ int64, _, _ int) error {
	f.affectedCalls.Add(1)
	return f.returnErr
}

func TestLateUpdateHookBindAndC3NeverFailsRPC(t *testing.T) {
	ctx := context.Background()
	restartCh := make(chan error, 4)
	late := mtproto.NewLateUpdateHook(zerolog.Nop(), func(err error) {
		restartCh <- err
	})

	if late.Bound() {
		t.Fatal("expected LateUpdateHook to start unbound")
	}
	// Unbound hook must safely no-op.
	if err := late.Handle(ctx, &tg.Updates{}); err != nil {
		t.Fatalf("unbound Handle returned err: %v", err)
	}

	sink := &fakeUpdateSink{returnErr: errors.New("sqlite disk full")}
	late.Bind(sink)
	if !late.Bound() {
		t.Fatal("expected LateUpdateHook to be bound")
	}

	// Build full 5-layer middleware chain before binding/invoking.
	mws := mtproto.BuildMiddlewares(mtproto.MiddlewareOptions{
		Logger:   zerolog.Nop(),
		LateHook: late,
	})
	if len(mws) != 5 {
		t.Fatalf("expected 5 middlewares (Logging, RateLimit, FloodWait, UpdateHook, AffectedHook), got %d", len(mws))
	}

	// Wrap an invoker that succeeds with UpdatesBox -> C3 guarantees RPC still returns nil even when update apply fails!
	baseInvoker := telegram.InvokeFunc(func(_ context.Context, _ bin.Encoder, output bin.Decoder) error {
		switch out := output.(type) {
		case *tg.UpdatesBox:
			out.Updates = &tg.Updates{}
		case *tg.MessagesAffectedMessages:
			out.Pts = 10
			out.PtsCount = 1
		}
		return nil
	})
	var chain tg.Invoker = baseInvoker
	for i := len(mws) - 1; i >= 0; i-- {
		chain = mws[i].Handle(chain)
	}

	if err := chain.Invoke(ctx, &tg.MessagesSendMessageRequest{}, &tg.UpdatesBox{}); err != nil {
		t.Fatalf("C3 violated: RPC returned error on update apply failure: %v", err)
	}
	if sink.handleCalls.Load() != 1 {
		t.Fatalf("expected UpdateHook Handle to be called once, got %d", sink.handleCalls.Load())
	}
	select {
	case err := <-restartCh:
		if err == nil || !strings.Contains(err.Error(), "sqlite disk full") {
			t.Fatalf("unexpected restart error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected async restart callback after update apply error")
	}

	if err := chain.Invoke(ctx, &tg.MessagesDeleteMessagesRequest{}, &tg.MessagesAffectedMessages{}); err != nil {
		t.Fatalf("C3 violated on AffectedHook: RPC returned error: %v", err)
	}
	if sink.affectedCalls.Load() != 1 {
		t.Fatalf("expected AffectedHook HandleAffected to be called once, got %d", sink.affectedCalls.Load())
	}
}

func TestMiddlewareFrozenFirstAuthLostAndFloodWaitN2(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1700000000, 0).UTC()

	var (
		frozenCount    atomic.Int32
		authLostCount  atomic.Int32
		longFloodUntil atomic.Pointer[time.Time]
		sleepCalls     atomic.Int32
	)
	mws := mtproto.BuildMiddlewares(mtproto.MiddlewareOptions{
		Logger:              zerolog.Nop(),
		InteractiveFloodMax: 30 * time.Second,
		BackgroundFloodMax:  300 * time.Second,
		Now:                 func() time.Time { return now },
		Sleep: func(_ context.Context, _ time.Duration) error {
			sleepCalls.Add(1)
			return nil
		},
		OnFrozen:   func(_ error) { frozenCount.Add(1) },
		OnAuthLost: func(_ error) { authLostCount.Add(1) },
		OnLongFloodWait: func(until time.Time, _ error) {
			u := until
			longFloodUntil.Store(&u)
		},
	})
	wrap := func(fn telegram.InvokeFunc) tg.Invoker {
		var inv tg.Invoker = fn
		for i := len(mws) - 1; i >= 0; i-- {
			inv = mws[i].Handle(inv)
		}
		return inv
	}

	// 1. FROZEN_METHOD_INVALID (420) MUST trigger onFrozen and NEVER retry!
	var frozenAttempts atomic.Int32
	invFrozen := wrap(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		frozenAttempts.Add(1)
		return &tgerr.Error{Code: 420, Type: tg.ErrFrozenMethodInvalid}
	})
	err := invFrozen.Invoke(mtproto.WithInteractive(ctx), &tg.MessagesSendMessageRequest{}, nil)
	if !telegram.IsFrozen(err) || frozenAttempts.Load() != 1 || frozenCount.Load() != 1 {
		t.Fatalf("frozen handling failed: err=%v attempts=%d frozenCount=%d", err, frozenAttempts.Load(), frozenCount.Load())
	}

	// 2. AUTH_KEY_UNREGISTERED -> onAuthLost, zero retries.
	var authAttempts atomic.Int32
	invAuth := wrap(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		authAttempts.Add(1)
		return &tgerr.Error{Code: 401, Type: "AUTH_KEY_UNREGISTERED"}
	})
	err = invAuth.Invoke(ctx, &tg.UpdatesGetStateRequest{}, nil)
	if !telegram.IsAuthLost(err) || authAttempts.Load() != 1 || authLostCount.Load() != 1 {
		t.Fatalf("auth_lost handling failed: err=%v attempts=%d authLostCount=%d", err, authAttempts.Load(), authLostCount.Load())
	}

	// 3. Interactive FLOOD_WAIT <= 30s waits once and succeeds.
	var floodAttempts atomic.Int32
	invShortFlood := wrap(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		if floodAttempts.Add(1) == 1 {
			return &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 5}
		}
		return nil
	})
	if err := invShortFlood.Invoke(mtproto.WithInteractive(ctx), &tg.MessagesSendMessageRequest{}, nil); err != nil {
		t.Fatalf("interactive short flood wait should retry once and succeed, got %v", err)
	}
	if floodAttempts.Load() != 2 {
		t.Fatalf("expected 2 attempts, got %d", floodAttempts.Load())
	}

	// 4. Interactive FLOOD_WAIT > 30s returns *FloodWaitError immediately without sleeping.
	sleepsBefore := sleepCalls.Load()
	invLongInteractive := wrap(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		return &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 45}
	})
	err = invLongInteractive.Invoke(mtproto.WithInteractive(ctx), &tg.MessagesSendMessageRequest{}, nil)
	ra, ok := mtproto.RetryAfterSeconds(err)
	if !ok || ra != 45 || sleepCalls.Load() != sleepsBefore {
		t.Fatalf("interactive >30s flood = (err=%v, ra=%d, sleepsDelta=%d)", err, ra, sleepCalls.Load()-sleepsBefore)
	}

	// 5. Background FLOOD_WAIT > 300s triggers onLongFloodWait and sets floodWaitUntil.
	invLongBg := wrap(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		return &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 600}
	})
	err = invLongBg.Invoke(ctx, &tg.MessagesGetHistoryRequest{}, nil)
	if _, ok := mtproto.RetryAfterSeconds(err); !ok {
		t.Fatalf("background >300s expected FloodWaitError, got %v", err)
	}
	if until := longFloodUntil.Load(); until == nil || !until.Equal(now.Add(600*time.Second)) {
		t.Fatalf("expected longFloodUntil=%v, got %v", now.Add(600*time.Second), until)
	}
}

func TestProxyResolversHTTPConnectAndMTProxy(t *testing.T) {
	// 1. Valid secret parsing (16-byte simple & dd secured & ee fake-TLS).
	simpleHex := hex.EncodeToString(make([]byte, 16))
	if _, err := mtproto.ParseMTProxySecret(simpleHex); err != nil {
		t.Fatalf("ParseMTProxySecret(16B hex): %v", err)
	}
	if _, err := mtproto.ParseMTProxySecret("dd" + simpleHex); err != nil {
		t.Fatalf("ParseMTProxySecret(dd hex): %v", err)
	}
	if _, err := mtproto.ParseMTProxySecret("not-a-valid-secret"); err == nil {
		t.Fatal("expected invalid mtproxy secret to fail")
	}

	// 2. TestMTProxy probes a local loopback TCP listener (zero external network).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.Copy(io.Discard, conn)
	}()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	latency, err := mtproto.TestMTProxy(context.Background(), config.ProxyConfig{
		Mode:   contract.ProxyModeMTProxy,
		Host:   host,
		Port:   port,
		Secret: "dd" + simpleHex,
	})
	if err != nil || latency < 0 {
		t.Fatalf("TestMTProxy against local listener failed: latency=%d err=%v", latency, err)
	}

	// 3. HTTP CONNECT proxy resolver succeeds against local CONNECT server.
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	defer func() { _ = proxyLn.Close() }()
	sawConnect := make(chan string, 1)
	go func() {
		conn, err := proxyLn.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		sawConnect <- req.Method + " " + req.Host + " " + req.Header.Get("Proxy-Authorization")
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		_, _ = io.Copy(io.Discard, conn)
	}()

	pHost, pPortStr, _ := net.SplitHostPort(proxyLn.Addr().String())
	pPort, _ := strconv.Atoi(pPortStr)
	res, err := mtproto.BuildResolver(config.ProxyConfig{
		Mode:     contract.ProxyModeHTTP,
		Host:     pHost,
		Port:     pPort,
		Username: "alice",
		Password: "secret",
	})
	if err != nil {
		t.Fatalf("BuildResolver(http): %v", err)
	}
	tConn, err := res.Primary(context.Background(), 2, mtprotoLocalDCList(host, port))
	if err != nil {
		t.Fatalf("HTTP CONNECT Primary dial failed: %v", err)
	}
	_ = tConn.Close()
	select {
	case line := <-sawConnect:
		if !strings.HasPrefix(line, "CONNECT ") || !strings.Contains(line, "Basic ") {
			t.Fatalf("unexpected CONNECT line: %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe HTTP CONNECT request")
	}
}

func TestBuildResolverSystemProxyHTTPConnect(t *testing.T) {
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen proxy: %v", err)
	}
	defer func() { _ = proxyLn.Close() }()

	sawConnect := make(chan string, 1)
	go func() {
		conn, err := proxyLn.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		req, err := http.ReadRequest(bufio.NewReader(conn))
		if err != nil {
			return
		}
		sawConnect <- req.Method + " " + req.Host
		_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		_, _ = io.Copy(io.Discard, conn)
	}()

	t.Setenv("HTTPS_PROXY", "http://"+proxyLn.Addr().String())
	t.Setenv("https_proxy", "http://"+proxyLn.Addr().String())
	t.Setenv("HTTP_PROXY", "http://"+proxyLn.Addr().String())
	t.Setenv("http_proxy", "http://"+proxyLn.Addr().String())
	t.Setenv("ALL_PROXY", "")
	t.Setenv("all_proxy", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	config.ResetSystemProxyCache()
	defer config.ResetSystemProxyCache()

	res, err := mtproto.BuildResolver(config.ProxyConfig{Mode: contract.ProxyModeSystem})
	if err != nil {
		t.Fatalf("BuildResolver(system): %v", err)
	}
	// Non-loopback synthetic DC IP routes through the local HTTP CONNECT proxy (never dials out).
	conn, err := res.Primary(context.Background(), 2, mtprotoLocalDCList("198.51.100.10", 443))
	if err != nil {
		t.Fatalf("system proxy Primary dial failed: %v", err)
	}
	_ = conn.Close()
	select {
	case line := <-sawConnect:
		if line != "CONNECT 198.51.100.10:443" {
			t.Fatalf("unexpected CONNECT target: %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("did not observe HTTP CONNECT request in system proxy mode")
	}
}

func TestDefaultDCListHonorsTestDCSwitch(t *testing.T) {
	t.Setenv("TELEGRAM_MTPROTO_TEST_DC", "")
	prod := mtproto.DefaultDCList()
	if len(prod.Options) == 0 || prod.Options[0].IPAddress != dcs.Prod().Options[0].IPAddress {
		t.Fatalf("DefaultDCList prod = %+v, want dcs.Prod()", prod.Options)
	}

	t.Setenv("TELEGRAM_MTPROTO_TEST_DC", "1")
	testList := mtproto.DefaultDCList()
	if len(testList.Options) == 0 || testList.Options[0].IPAddress != dcs.Test().Options[0].IPAddress {
		t.Fatalf("DefaultDCList test = %+v, want dcs.Test()", testList.Options)
	}
}

func mtprotoLocalDCList(host string, port int) dcs.List {
	return dcs.List{
		Options: []tg.DCOption{
			{
				ID:        2,
				IPAddress: host,
				Port:      port,
			},
		},
	}
}

func TestMTProxySecretErrorNeverLeaksBytesM1(t *testing.T) {
	// Hex-encoded 10-byte invalid length secret whose decoded bytes spell "review-key".
	secretHex := hex.EncodeToString([]byte("review-key"))
	if _, err := mtproto.ParseMTProxySecret(secretHex); err == nil {
		t.Fatal("expected ParseMTProxySecret to fail for 10-byte secret")
	} else {
		msg := err.Error()
		if strings.Contains(msg, "review-key") || strings.Contains(strings.ToLower(msg), strings.ToLower(secretHex)) {
			t.Fatalf("M1 violation: ParseMTProxySecret leaked secret bytes in error: %q", msg)
		}
	}

	if _, err := mtproto.BuildResolver(config.ProxyConfig{
		Mode:   contract.ProxyModeMTProxy,
		Host:   "127.0.0.1",
		Port:   443,
		Secret: secretHex,
	}); err == nil {
		t.Fatal("expected BuildResolver(mtproxy) to fail for invalid secret")
	} else {
		msg := err.Error()
		if strings.Contains(msg, "review-key") || strings.Contains(strings.ToLower(msg), strings.ToLower(secretHex)) {
			t.Fatalf("M1 violation: BuildResolver leaked secret bytes in error: %q", msg)
		}
	}
}

func TestMiddlewareBackgroundFloodWaitCooldownM14(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	curNow := time.Unix(1700000000, 0).UTC()
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}
	advance := func(d time.Duration) {
		mu.Lock()
		curNow = curNow.Add(d)
		mu.Unlock()
	}

	mws := mtproto.BuildMiddlewares(mtproto.MiddlewareOptions{
		Logger:              zerolog.Nop(),
		InteractiveFloodMax: 30 * time.Second,
		BackgroundFloodMax:  300 * time.Second,
		Now:                 nowFn,
		Sleep:               func(_ context.Context, _ time.Duration) error { return nil },
	})
	var calls atomic.Int32
	base := telegram.InvokeFunc(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		if calls.Add(1) == 1 {
			return &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 600}
		}
		return nil
	})
	var inv tg.Invoker = base
	for i := len(mws) - 1; i >= 0; i-- {
		inv = mws[i].Handle(inv)
	}

	// 1st background call hits FLOOD_WAIT_600 -> sets cooldown until now+600s.
	err := inv.Invoke(ctx, &tg.MessagesGetHistoryRequest{}, nil)
	if ra, ok := mtproto.RetryAfterSeconds(err); !ok || ra != 600 {
		t.Fatalf("1st bg call = (err=%v, ra=%d), want FloodWait 600", err, ra)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 downstream call, got %d", calls.Load())
	}

	// 2nd background call during cooldown MUST be rejected locally with ZERO downstream RPCs!
	advance(100 * time.Second)
	err = inv.Invoke(ctx, &tg.MessagesGetHistoryRequest{}, nil)
	if ra, ok := mtproto.RetryAfterSeconds(err); !ok || ra < 499 || ra > 501 {
		t.Fatalf("2nd bg call during cooldown = (err=%v, ra=%d), want ~500s FloodWait", err, ra)
	}
	if calls.Load() != 1 {
		t.Fatalf("M14 violation: background call reached upstream during floodWaitUntil cooldown (calls=%d)", calls.Load())
	}

	// Once cooldown elapses, background calls automatically resume and reach downstream!
	advance(501 * time.Second)
	if err := inv.Invoke(ctx, &tg.MessagesGetHistoryRequest{}, nil); err != nil {
		t.Fatalf("3rd bg call after cooldown failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 downstream calls after cooldown expiry, got %d", calls.Load())
	}
}

func TestSendAlbumCallsUploadMediaFirstM6(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 11111}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	img1Bytes := []byte("fake-jpeg-bytes-1")
	img2Bytes := []byte("fake-jpeg-bytes-2")

	var (
		mu              sync.Mutex
		uploadMediaCnt  int
		multiMediaCnt   int
		multiMediaItems []tg.InputSingleMedia
	)
	inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.UploadSaveFilePartRequest, *tg.UploadSaveBigFilePartRequest:
			if out, ok := output.(*tg.BoolBox); ok {
				out.Bool = &tg.BoolTrue{}
			}
			return nil
		case *tg.MessagesUploadMediaRequest:
			mu.Lock()
			uploadMediaCnt++
			photoID := int64(5000 + uploadMediaCnt)
			mu.Unlock()
			if out, ok := output.(*tg.MessageMediaBox); ok {
				out.MessageMedia = &tg.MessageMediaPhoto{
					Photo: &tg.Photo{
						ID:            photoID,
						AccessHash:    photoID * 10,
						FileReference: []byte{1, 2, 3},
					},
				}
			}
			return nil
		case *tg.MessagesSendMultiMediaRequest:
			mu.Lock()
			multiMediaCnt++
			multiMediaItems = append(multiMediaItems, req.MultiMedia...)
			mu.Unlock()
			if out, ok := output.(*tg.UpdatesBox); ok {
				out.Updates = &tg.Updates{
					Updates: []tg.UpdateClass{
						&tg.UpdateNewMessage{Message: &tg.Message{ID: 701, PeerID: &tg.PeerUser{UserID: 10001}, Date: 1700000001, Message: "album cap"}},
						&tg.UpdateNewMessage{Message: &tg.Message{ID: 702, PeerID: &tg.PeerUser{UserID: 10001}, Date: 1700000001}},
					},
				}
			}
			return nil
		default:
			return fmt.Errorf("unexpected RPC %T", input)
		}
	})

	eng := mtproto.NewEngineWithInvoker(inv, st, &mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"}, zerolog.Nop())
	sent, err := eng.SendAlbum(ctx, mtproto.SendAlbumRequest{
		Peer:    tgid.Peer{Kind: tgid.KindUser, PlainID: 10001},
		Caption: "album cap",
		Items: []mtproto.SendMediaItem{
			{Kind: "image", FileName: "a.jpg", MIMEType: "image/jpeg", Size: int64(len(img1Bytes)), Reader: bytes.NewReader(img1Bytes)},
			{Kind: "image", FileName: "b.jpg", MIMEType: "image/jpeg", Size: int64(len(img2Bytes)), Reader: bytes.NewReader(img2Bytes)},
		},
	})
	if err != nil {
		t.Fatalf("SendAlbum failed: %v", err)
	}
	if len(sent) != 2 {
		t.Fatalf("SendAlbum returned %d messages, want 2", len(sent))
	}
	if uploadMediaCnt != 2 || multiMediaCnt != 1 || len(multiMediaItems) != 2 {
		t.Fatalf("M6 violation: uploadMediaCnt=%d multiMediaCnt=%d items=%d", uploadMediaCnt, multiMediaCnt, len(multiMediaItems))
	}
	for i, item := range multiMediaItems {
		if _, ok := item.Media.(*tg.InputMediaPhoto); !ok {
			t.Fatalf("M6 violation: multiMedia[%d].Media is %T, want *tg.InputMediaPhoto (never InputMediaUploadedPhoto)", i, item.Media)
		}
	}
}

func TestSyncDialogsShortSliceAndBeyond20PagesM13(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, totalDialogs int) {
		t.Helper()
		st, err := store.Open(ctx, ":memory:")
		if err != nil {
			t.Fatalf("Open store: %v", err)
		}
		defer func() { _ = st.Close() }()

		var pageIdx int
		inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			if _, ok := input.(*tg.MessagesGetDialogsRequest); !ok {
				return fmt.Errorf("unexpected RPC %T", input)
			}
			pageIdx++
			if pageIdx > totalDialogs {
				if out, ok := output.(*tg.MessagesDialogsBox); ok {
					out.Dialogs = &tg.MessagesDialogsSlice{Count: totalDialogs}
				}
				return nil
			}
			uid := int64(20000 + pageIdx)
			msgID := 1000 + (totalDialogs - pageIdx)
			msgDate := 1700000000 - pageIdx*60
			if out, ok := output.(*tg.MessagesDialogsBox); ok {
				out.Dialogs = &tg.MessagesDialogsSlice{
					Count: totalDialogs,
					Dialogs: []tg.DialogClass{
						&tg.Dialog{Peer: &tg.PeerUser{UserID: uid}, TopMessage: msgID},
					},
					Messages: []tg.MessageClass{
						&tg.Message{ID: msgID, PeerID: &tg.PeerUser{UserID: uid}, FromID: &tg.PeerUser{UserID: uid}, Date: msgDate, Message: "hi"},
					},
					Users: []tg.UserClass{
						&tg.User{ID: uid, FirstName: fmt.Sprintf("User%d", pageIdx), AccessHash: uid * 7},
					},
				}
			}
			return nil
		})

		eng := mtproto.NewEngineWithInvoker(inv, st, &mtproto.UserProfile{ID: 987654321, Username: "alice"}, zerolog.Nop())
		res, err := eng.SyncDialogs(ctx, 100)
		if err != nil {
			t.Fatalf("SyncDialogs(total=%d): %v", totalDialogs, err)
		}
		if len(res.Conversations) != totalDialogs {
			t.Fatalf("M13 violation: SyncDialogs(total=%d) returned %d conversations, want %d", totalDialogs, len(res.Conversations), totalDialogs)
		}
	}

	t.Run("ShortSliceCount2", func(t *testing.T) { runCase(t, 2) })
	t.Run("Beyond20Pages22Dialogs", func(t *testing.T) { runCase(t, 22) })
}

func TestEditMessageParseModeEntitiesM17(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 11111}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var (
		mu       sync.Mutex
		lastEdit *tg.MessagesEditMessageRequest
		rpcCount int
	)
	inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesEditMessageRequest)
		if !ok {
			return fmt.Errorf("unexpected RPC %T", input)
		}
		mu.Lock()
		rpcCount++
		cp := *req
		lastEdit = &cp
		mu.Unlock()
		if out, ok := output.(*tg.UpdatesBox); ok {
			out.Updates = &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateEditMessage{
						Message: &tg.Message{
							ID:       req.ID,
							PeerID:   &tg.PeerUser{UserID: 10001},
							Date:     1700000000,
							EditDate: 1700000010,
							Message:  req.Message,
							Entities: req.Entities,
						},
					},
				},
			}
		}
		return nil
	})

	eng := mtproto.NewEngineWithInvoker(inv, st, &mtproto.UserProfile{ID: 987654321, Username: "alice"}, zerolog.Nop())
	peer := tgid.Peer{Kind: tgid.KindUser, PlainID: 10001}

	// 1. HTML parseMode strips tags and emits bold + italic Telegram entities.
	if _, err := eng.EditMessage(ctx, peer, 102, "<b>bold</b> &amp; <i>ital</i>", "HTML", false); err != nil {
		t.Fatalf("EditMessage(HTML): %v", err)
	}
	if lastEdit == nil || lastEdit.Message != "bold & ital" {
		t.Fatalf("M17: expected plain 'bold & ital', got %+v", lastEdit)
	}
	if len(lastEdit.Entities) != 2 {
		t.Fatalf("M17: expected 2 entities for HTML, got %d (%+v)", len(lastEdit.Entities), lastEdit.Entities)
	}
	if b, ok := lastEdit.Entities[0].(*tg.MessageEntityBold); !ok || b.Offset != 0 || b.Length != 4 {
		t.Fatalf("M17: entity[0] = %#v, want Bold(0,4)", lastEdit.Entities[0])
	}
	if it, ok := lastEdit.Entities[1].(*tg.MessageEntityItalic); !ok || it.Offset != 7 || it.Length != 4 {
		t.Fatalf("M17: entity[1] = %#v, want Italic(7,4)", lastEdit.Entities[1])
	}

	// 2. MarkdownV2 parseMode emits entities.
	if _, err := eng.EditMessage(ctx, peer, 102, "*hi* `code`", "MarkdownV2", false); err != nil {
		t.Fatalf("EditMessage(MarkdownV2): %v", err)
	}
	if lastEdit.Message != "hi code" || len(lastEdit.Entities) != 2 {
		t.Fatalf("M17: MarkdownV2 produced text=%q entities=%#v", lastEdit.Message, lastEdit.Entities)
	}

	// 3. Unsupported parseMode fails fast with ErrUnsupportedParseMode and ZERO upstream RPCs.
	before := rpcCount
	if _, err := eng.EditMessage(ctx, peer, 102, "hello", "RST", false); !errors.Is(err, mtproto.ErrUnsupportedParseMode) {
		t.Fatalf("M17: expected ErrUnsupportedParseMode, got %v", err)
	}
	if rpcCount != before {
		t.Fatalf("M17: unsupported parseMode must not invoke RPC (delta=%d)", rpcCount-before)
	}
}

func TestMiddlewareBgShortFloodThenLongFloodEntersCooldownM14(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	curNow := time.Unix(1700000000, 0).UTC()
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	}

	var longUntil atomic.Pointer[time.Time]
	mws := mtproto.BuildMiddlewares(mtproto.MiddlewareOptions{
		Logger:              zerolog.Nop(),
		InteractiveFloodMax: 30 * time.Second,
		BackgroundFloodMax:  300 * time.Second,
		Now:                 nowFn,
		Sleep:               func(_ context.Context, _ time.Duration) error { return nil },
		OnLongFloodWait: func(until time.Time, _ error) {
			u := until
			longUntil.Store(&u)
		},
	})

	var calls atomic.Int32
	base := telegram.InvokeFunc(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		switch calls.Add(1) {
		case 1:
			return &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 10}
		case 2:
			return &tgerr.Error{Code: 420, Type: "FLOOD_WAIT", Argument: 600}
		default:
			return nil
		}
	})
	var inv tg.Invoker = base
	for i := len(mws) - 1; i >= 0; i-- {
		inv = mws[i].Handle(inv)
	}

	// 1st background call gets FLOOD_WAIT_10 -> retries -> gets FLOOD_WAIT_600 -> MUST enter cooldown!
	err := inv.Invoke(ctx, &tg.MessagesGetHistoryRequest{}, nil)
	if ra, ok := mtproto.RetryAfterSeconds(err); !ok || ra != 600 {
		t.Fatalf("M14 retry->long flood = (err=%v, ra=%d), want FloodWait 600", err, ra)
	}
	if longUntil.Load() == nil || !longUntil.Load().Equal(curNow.Add(600*time.Second)) {
		t.Fatalf("M14 violation: OnLongFloodWait not triggered after short->long retry, got %v", longUntil.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 downstream calls (initial + 1 retry), got %d", calls.Load())
	}

	// Subsequent background call during cooldown MUST be blocked locally with 0 downstream invocations!
	err = inv.Invoke(ctx, &tg.MessagesGetHistoryRequest{}, nil)
	if _, ok := mtproto.RetryAfterSeconds(err); !ok || calls.Load() != 2 {
		t.Fatalf("M14 violation: background call bypassed cooldown after short->long retry (err=%v calls=%d)", err, calls.Load())
	}
}

func TestParseFormattedTextMarkdownV2EscapesNestingAndErrorsM17(t *testing.T) {
	// 1. Escaped delimiter inside bold: *a\*b* -> plain "a*b", Bold [0, 3)
	plain, ents, err := mtproto.ParseFormattedText(`*a\*b*`, "MarkdownV2")
	if err != nil || plain != "a*b" || len(ents) != 1 {
		t.Fatalf("M17 escaped bold = (%q, %#v, %v)", plain, ents, err)
	}
	if b, ok := ents[0].(*tg.MessageEntityBold); !ok || b.Offset != 0 || b.Length != 3 {
		t.Fatalf("M17 escaped bold entity = %#v, want Bold(0,3)", ents[0])
	}

	// 2. Nested bold + italic: *outer _inner_* -> plain "outer inner", Bold [0, 11) + Italic [6, 11)
	plain, ents, err = mtproto.ParseFormattedText(`*outer _inner_*`, "MarkdownV2")
	if err != nil || plain != "outer inner" || len(ents) != 2 {
		t.Fatalf("M17 nested bold+italic = (%q, %#v, %v)", plain, ents, err)
	}
	if b, ok := ents[0].(*tg.MessageEntityBold); !ok || b.Offset != 0 || b.Length != 11 {
		t.Fatalf("M17 outer entity = %#v, want Bold(0,11)", ents[0])
	}
	if it, ok := ents[1].(*tg.MessageEntityItalic); !ok || it.Offset != 6 || it.Length != 5 {
		t.Fatalf("M17 inner entity = %#v, want Italic(6,5)", ents[1])
	}

	// 3. Underline + italic disambiguation: __under _ital___ -> plain "under ital", Underline(0,10) + Italic(6,4)
	plain, ents, err = mtproto.ParseFormattedText(`__under _ital___`, "MarkdownV2")
	if err != nil || plain != "under ital" || len(ents) != 2 {
		t.Fatalf("M17 underline+italic = (%q, %#v, %v)", plain, ents, err)
	}
	if u, ok := ents[0].(*tg.MessageEntityUnderline); !ok || u.Offset != 0 || u.Length != 10 {
		t.Fatalf("M17 underline entity = %#v, want Underline(0,10)", ents[0])
	}
	if it, ok := ents[1].(*tg.MessageEntityItalic); !ok || it.Offset != 6 || it.Length != 4 {
		t.Fatalf("M17 italic entity = %#v, want Italic(6,4)", ents[1])
	}

	// 4. Nested formatting inside link with escaped ')' in URL
	plain, ents, err = mtproto.ParseFormattedText(`[click *here*](https://example.com/a\)b)`, "MarkdownV2")
	if err != nil || plain != "click here" || len(ents) != 2 {
		t.Fatalf("M17 link+bold = (%q, %#v, %v)", plain, ents, err)
	}
	if lk, ok := ents[0].(*tg.MessageEntityTextURL); !ok || lk.Offset != 0 || lk.Length != 10 || lk.URL != "https://example.com/a)b" {
		t.Fatalf("M17 link entity = %#v", ents[0])
	}
	if b, ok := ents[1].(*tg.MessageEntityBold); !ok || b.Offset != 6 || b.Length != 4 {
		t.Fatalf("M17 link inner bold = %#v", ents[1])
	}

	// 5. Malformed MarkdownV2 (unclosed delimiter, mismatched nesting, invalid escape, trailing backslash) MUST return ErrInvalidMarkup!
	for _, bad := range []string{`*unclosed`, `*outer _inner*`, `\a`, `trailing\`, "`unclosed", `[lbl](http://x`} {
		if _, _, err := mtproto.ParseFormattedText(bad, "MarkdownV2"); !errors.Is(err, mtproto.ErrInvalidMarkup) {
			t.Fatalf("M17 bad MarkdownV2 %q expected ErrInvalidMarkup, got %v", bad, err)
		}
	}
}

func TestEngineFetchPostCommentsVotePollAndRealtimeDispatchPR6(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/pr6.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 1987654321, AccessHash: 111}); err != nil {
		t.Fatalf("upsert channel hash: %v", err)
	}
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 222}); err != nil {
		t.Fatalf("upsert user hash: %v", err)
	}

	// Build realistic 150-comment thread (801..950) following exact Telegram messages.getReplies offset/add_offset semantics (M2).
	allComments := make([]*tg.Message, 0, 150)
	for id := 950; id >= 801; id-- {
		allComments = append(allComments, &tg.Message{
			ID:      id,
			PeerID:  &tg.PeerChannel{ChannelID: 1987654322},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    1700000000 + id,
			Message: fmt.Sprintf("comment-%d", id),
		})
	}

	var discCalls, repliesCalls, voteCalls atomic.Int32
	inv := telegram.InvokeFunc(func(callCtx context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.MessagesGetDiscussionMessageRequest:
			discCalls.Add(1)
			if !mtproto.IsInteractive(callCtx) {
				return errors.New("expected interactive ctx on getDiscussionMessage")
			}
			if out, ok := output.(*tg.MessagesDiscussionMessage); ok {
				out.Messages = []tg.MessageClass{
					&tg.Message{
						ID:      800,
						PeerID:  &tg.PeerChannel{ChannelID: 1987654322},
						Date:    1700000000,
						Message: "v0.6.0 shipped",
					},
				}
				out.Chats = []tg.ChatClass{
					&tg.Channel{ID: 1987654322, AccessHash: 333, Title: "Release Chat"},
				}
			}
		case *tg.MessagesGetRepliesRequest:
			repliesCalls.Add(1)
			if !mtproto.IsInteractive(callCtx) {
				return errors.New("expected interactive ctx on getReplies")
			}
			if out, ok := output.(*tg.MessagesMessagesBox); ok {
				// Telegram descending slice: index of first message with ID < OffsetID (or 0 if OffsetID==0).
				anchor := 0
				if req.OffsetID > 0 {
					anchor = len(allComments)
					for i, cm := range allComments {
						if cm.ID < req.OffsetID {
							anchor = i
							break
						}
					}
					if req.AddOffset < 0 {
						// For negative AddOffset, anchor sits at the OffsetID element itself (or just after newer items).
						anchor = len(allComments)
						for i, cm := range allComments {
							if cm.ID <= req.OffsetID {
								anchor = i
								break
							}
						}
					}
				}
				start := anchor + req.AddOffset
				if start < 0 {
					start = 0
				}
				end := start + req.Limit
				if end > len(allComments) {
					end = len(allComments)
				}
				var slice []tg.MessageClass
				if start < end {
					for _, cm := range allComments[start:end] {
						if req.MinID > 0 && cm.ID <= req.MinID {
							continue
						}
						if req.MaxID > 0 && cm.ID >= req.MaxID {
							continue
						}
						slice = append(slice, cm)
					}
				}
				out.Messages = &tg.MessagesChannelMessages{
					Count:    len(allComments),
					Messages: slice,
					Users:    []tg.UserClass{&tg.User{ID: 10001, FirstName: "Bob"}},
					Chats:    []tg.ChatClass{&tg.Channel{ID: 1987654322, AccessHash: 333, Title: "Release Chat"}},
				}
			}
		case *tg.MessagesSendVoteRequest:
			voteCalls.Add(1)
			if !mtproto.IsInteractive(callCtx) {
				return errors.New("expected interactive ctx on sendVote")
			}
			if out, ok := output.(*tg.UpdatesBox); ok {
				res := tg.PollResults{
					TotalVoters: 2,
					Results: []tg.PollAnswerVoters{
						{Option: []byte("0"), Voters: 1, Chosen: false},
						{Option: []byte("1"), Voters: 1, Chosen: len(req.Options) == 1 && string(req.Options[0]) == "1"},
					},
				}
				res.SetTotalVoters(2)
				upd := &tg.UpdateMessagePoll{
					PollID:  9001,
					Results: res,
				}
				upd.SetPoll(tg.Poll{
					ID:               9001,
					RevotingDisabled: true,
					Question:         tg.TextWithEntities{Text: "Lunch?"},
					Answers: []tg.PollAnswerClass{
						&tg.PollAnswer{Option: []byte("0"), Text: tg.TextWithEntities{Text: "Ramen"}},
						&tg.PollAnswer{Option: []byte("1"), Text: tg.TextWithEntities{Text: "Sushi"}},
					},
				})
				out.Updates = &tg.Updates{
					Updates: []tg.UpdateClass{upd},
				}
			}
		}
		return nil
	})

	eng := mtproto.NewEngineWithInvoker(inv, st, &mtproto.UserProfile{ID: 987654321, Username: "alice"}, zerolog.Nop())

	// 1. M2: FetchPostComments exact 150-item bidirectional pagination (50/page: 901..950, 851..900, 801..850)
	res1, err := eng.FetchPostComments(ctx, "-1001987654321", 301, 0, 0, 50)
	if err != nil {
		t.Fatalf("FetchPostComments page 1: %v", err)
	}
	if discCalls.Load() != 1 || repliesCalls.Load() != 1 {
		t.Fatalf("expected 1 getDiscussionMessage + 1 getReplies, got (%d, %d)", discCalls.Load(), repliesCalls.Load())
	}
	if res1.DiscussionSessionID != "-1001987654322" || res1.DiscussionRootMsgID != 800 {
		t.Fatalf("unexpected discussion target: %+v", res1)
	}
	if len(res1.Comments) != 50 || res1.Comments[0].Message.MsgID != 901 || res1.Comments[49].Message.MsgID != 950 || !res1.HasMoreBefore || res1.HasMoreAfter {
		t.Fatalf("unexpected page1: len=%d range=[%d..%d] before=%v after=%v", len(res1.Comments), res1.Comments[0].Message.MsgID, res1.Comments[len(res1.Comments)-1].Message.MsgID, res1.HasMoreBefore, res1.HasMoreAfter)
	}
	for _, cm := range res1.Comments {
		if cm.Message.SessionID != "-1001987654322" || cm.Message.SubsessionID != "" {
			t.Fatalf("M2 violation: comment session=%q sub=%q", cm.Message.SessionID, cm.Message.SubsessionID)
		}
	}

	res2, err := eng.FetchPostComments(ctx, "-1001987654321", 301, res1.NextOffsetID, 0, 50)
	if err != nil {
		t.Fatalf("FetchPostComments page 2: %v", err)
	}
	if len(res2.Comments) != 50 || res2.Comments[0].Message.MsgID != 851 || res2.Comments[49].Message.MsgID != 900 || !res2.HasMoreBefore || !res2.HasMoreAfter {
		t.Fatalf("unexpected page2: len=%d range=[%d..%d] before=%v after=%v", len(res2.Comments), res2.Comments[0].Message.MsgID, res2.Comments[len(res2.Comments)-1].Message.MsgID, res2.HasMoreBefore, res2.HasMoreAfter)
	}

	// Exact full final page (801..850) MUST report HasMoreBefore=false (no phantom 4th page!) and HasMoreAfter=true.
	res3, err := eng.FetchPostComments(ctx, "-1001987654321", 301, res2.NextOffsetID, 0, 50)
	if err != nil {
		t.Fatalf("FetchPostComments page 3: %v", err)
	}
	if len(res3.Comments) != 50 || res3.Comments[0].Message.MsgID != 801 || res3.Comments[49].Message.MsgID != 850 || res3.HasMoreBefore || !res3.HasMoreAfter {
		t.Fatalf("M2 violation on exact final page 3: len=%d range=[%d..%d] before=%v after=%v", len(res3.Comments), res3.Comments[0].Message.MsgID, res3.Comments[len(res3.Comments)-1].Message.MsgID, res3.HasMoreBefore, res3.HasMoreAfter)
	}

	// Forward pagination from page 3 (afterID=850) MUST return 851..900 (NOT jump to 901..950)!
	resFwd1, err := eng.FetchPostComments(ctx, "-1001987654321", 301, 0, res3.AfterOffsetID, 50)
	if err != nil {
		t.Fatalf("FetchPostComments forward 1: %v", err)
	}
	if len(resFwd1.Comments) != 50 || resFwd1.Comments[0].Message.MsgID != 851 || resFwd1.Comments[49].Message.MsgID != 900 || !resFwd1.HasMoreBefore || !resFwd1.HasMoreAfter {
		t.Fatalf("M2 violation on forward page 1: len=%d range=[%d..%d] before=%v after=%v", len(resFwd1.Comments), resFwd1.Comments[0].Message.MsgID, resFwd1.Comments[len(resFwd1.Comments)-1].Message.MsgID, resFwd1.HasMoreBefore, resFwd1.HasMoreAfter)
	}

	// Forward pagination from page 2 (afterID=900) MUST return 901..950 with HasMoreAfter=false!
	resFwd2, err := eng.FetchPostComments(ctx, "-1001987654321", 301, 0, resFwd1.AfterOffsetID, 50)
	if err != nil {
		t.Fatalf("FetchPostComments forward 2: %v", err)
	}
	if len(resFwd2.Comments) != 50 || resFwd2.Comments[0].Message.MsgID != 901 || resFwd2.Comments[49].Message.MsgID != 950 || !resFwd2.HasMoreBefore || resFwd2.HasMoreAfter {
		t.Fatalf("M2 violation on forward page 2: len=%d range=[%d..%d] before=%v after=%v", len(resFwd2.Comments), resFwd2.Comments[0].Message.MsgID, resFwd2.Comments[len(resFwd2.Comments)-1].Message.MsgID, resFwd2.HasMoreBefore, resFwd2.HasMoreAfter)
	}

	// Forward from 801 MUST return 802..851 (NOT 901..950)!
	resFwd801, err := eng.FetchPostComments(ctx, "-1001987654321", 301, 0, 801, 50)
	if err != nil {
		t.Fatalf("FetchPostComments forward from 801: %v", err)
	}
	if len(resFwd801.Comments) != 50 || resFwd801.Comments[0].Message.MsgID != 802 || resFwd801.Comments[49].Message.MsgID != 851 || !resFwd801.HasMoreAfter {
		t.Fatalf("M2 violation on forward from 801: len=%d range=[%d..%d] after=%v", len(resFwd801.Comments), resFwd801.Comments[0].Message.MsgID, resFwd801.Comments[len(resFwd801.Comments)-1].Message.MsgID, resFwd801.HasMoreAfter)
	}

	// 2. VotePoll sends MessagesSendVoteRequest and maps updated poll payload (including RevotingDisabled, M5)
	poll, err := eng.VotePoll(ctx, "10001", 103, []string{"1"})
	if err != nil {
		t.Fatalf("VotePoll: %v", err)
	}
	if voteCalls.Load() != 1 || poll.TotalVoters != 2 || !poll.Options[1].Chosen || !poll.RevotingDisabled {
		t.Fatalf("unexpected VotePoll result: %+v", poll)
	}

	// 3. RegisterDispatcher dispatches UpdateMessagePoll and UpdateMessageReactions (including Min flag)
	var gotPollUpd mtproto.PollUpdate
	var gotRx []contract.MessageReaction
	var gotRxSess string
	var gotRxMsgID int64
	var gotRxMin bool
	eng.SetCallbacks(mtproto.UpdateCallbacks{
		OnPollUpdated: func(_ context.Context, upd mtproto.PollUpdate) error {
			gotPollUpd = upd
			return nil
		},
		OnReactionsUpdated: func(_ context.Context, sessionID string, msgID int64, reactions []contract.MessageReaction, min bool) error {
			gotRxSess = sessionID
			gotRxMsgID = msgID
			gotRx = reactions
			gotRxMin = min
			return nil
		},
	})
	disp := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(disp)

	pollUpd := &tg.UpdateMessagePoll{
		PollID: 9001,
		Results: tg.PollResults{
			Min:         true,
			TotalVoters: 4,
			Results:     []tg.PollAnswerVoters{{Option: []byte("0"), Voters: 3}, {Option: []byte("1"), Voters: 1}},
		},
	}
	pollUpd.SetPeer(&tg.PeerUser{UserID: 10001})
	pollUpd.SetMsgID(103)

	rc := tg.ReactionCount{Reaction: &tg.ReactionEmoji{Emoticon: "👍"}, Count: 3}
	rxUpd := &tg.UpdateMessageReactions{
		Peer:      &tg.PeerUser{UserID: 10001},
		MsgID:     103,
		Reactions: tg.MessageReactions{Min: true, Results: []tg.ReactionCount{rc}},
	}

	if err := disp.Handle(ctx, &tg.Updates{Updates: []tg.UpdateClass{pollUpd, rxUpd}}); err != nil {
		t.Fatalf("disp.Handle: %v", err)
	}
	if gotPollUpd.PollID != "9001" || gotPollUpd.SessionID != "10001" || gotPollUpd.MsgID != 103 || !gotPollUpd.Min || gotPollUpd.TotalVoters != 4 {
		t.Fatalf("unexpected OnPollUpdated dispatch: %+v", gotPollUpd)
	}
	if gotRxSess != "10001" || gotRxMsgID != 103 || len(gotRx) != 1 || gotRx[0].Emoji != "👍" || !gotRxMin {
		t.Fatalf("unexpected OnReactionsUpdated dispatch: sess=%q id=%d min=%v rx=%+v", gotRxSess, gotRxMsgID, gotRxMin, gotRx)
	}
}

func TestEngineFetchBotCommands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "botcmds.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "user",
		TGID:       10003,
		AccessHash: 555666,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var gotUserID, gotAccessHash int64
	inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.UsersGetFullUserRequest)
		if !ok {
			return fmt.Errorf("unexpected request %T", input)
		}
		inUser, ok := req.ID.(*tg.InputUser)
		if !ok {
			return fmt.Errorf("expected *tg.InputUser, got %T", req.ID)
		}
		gotUserID = inUser.UserID
		gotAccessHash = inUser.AccessHash

		botInfo := tg.BotInfo{}
		botInfo.SetCommands([]tg.BotCommand{
			{Command: "/deploy", Description: "Trigger deploy"},
			{Command: "status", Description: "Service status"},
		})
		full := tg.UserFull{ID: 10003}
		full.SetBotInfo(botInfo)
		resp := &tg.UsersUserFull{FullUser: full}
		var b bin.Buffer
		if err := resp.Encode(&b); err != nil {
			return err
		}
		return output.Decode(&b)
	})

	eng := mtproto.NewEngineWithInvoker(inv, st, &mtproto.UserProfile{ID: 987654321, Username: "alice"}, zerolog.Nop())
	peer, err := tgid.ParseSessionID("10003")
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	cmds, err := eng.FetchBotCommands(ctx, peer)
	if err != nil {
		t.Fatalf("FetchBotCommands: %v", err)
	}
	if gotUserID != 10003 || gotAccessHash != 555666 {
		t.Fatalf("UsersGetFullUser input = (%d, %d), want (10003, 555666)", gotUserID, gotAccessHash)
	}
	if len(cmds) != 2 || cmds[0].Command != "deploy" || cmds[0].Description != "Trigger deploy" || cmds[1].Command != "status" {
		t.Fatalf("unexpected bot commands: %+v", cmds)
	}
}

func TestEngineFetchBotCommandsGroupChat(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "groupcmds.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var gotChatID int64
	inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesGetFullChatRequest)
		if !ok {
			return fmt.Errorf("unexpected request %T", input)
		}
		gotChatID = req.ChatID

		bi1 := tg.BotInfo{}
		bi1.SetUserID(20001)
		bi1.SetCommands([]tg.BotCommand{
			{Command: "/status", Description: "Helper status"},
			{Command: "deploy", Description: "Trigger deploy"},
			{Command: "status", Description: "Duplicate status on same bot"},
		})
		bi2 := tg.BotInfo{}
		bi2.SetUserID(20002)
		bi2.SetCommands([]tg.BotCommand{
			{Command: "status", Description: "Ops status"},
			{Command: "ping", Description: "Ping ops"},
		})
		cf := &tg.ChatFull{
			ID:           12345,
			Participants: &tg.ChatParticipantsForbidden{ChatID: 12345},
		}
		cf.SetBotInfo([]tg.BotInfo{bi1, bi2})
		resp := &tg.MessagesChatFull{
			FullChat: cf,
			Users: []tg.UserClass{
				&tg.User{ID: 20001, Bot: true, FirstName: "Helper", Username: "@HelperBot"},
				&tg.User{ID: 20002, Bot: true, FirstName: "Ops", Username: "ops_bot"},
			},
		}
		var b bin.Buffer
		if err := resp.Encode(&b); err != nil {
			return err
		}
		return output.Decode(&b)
	})

	eng := mtproto.NewEngineWithInvoker(inv, st, &mtproto.UserProfile{ID: 987654321, Username: "alice"}, zerolog.Nop())
	peer, err := tgid.ParseSessionID("-12345")
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	cmds, err := eng.FetchBotCommands(ctx, peer)
	if err != nil {
		t.Fatalf("FetchBotCommands(chat): %v", err)
	}
	if gotChatID != 12345 {
		t.Fatalf("MessagesGetFullChat chatID = %d, want 12345", gotChatID)
	}
	if len(cmds) != 4 {
		t.Fatalf("len(cmds) = %d, want 4: %+v", len(cmds), cmds)
	}
	want := []contract.BotCommand{
		{Command: "status", Description: "Helper status", BotUsername: "HelperBot"},
		{Command: "deploy", Description: "Trigger deploy", BotUsername: "HelperBot"},
		{Command: "status", Description: "Ops status", BotUsername: "ops_bot"},
		{Command: "ping", Description: "Ping ops", BotUsername: "ops_bot"},
	}
	for i := range want {
		if cmds[i] != want[i] {
			t.Fatalf("cmds[%d] = %+v, want %+v", i, cmds[i], want[i])
		}
	}
}

func TestEngineFetchBotCommandsSupergroupChannel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "sgcmds.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
		PeerKind:   "channel",
		TGID:       1999888777,
		AccessHash: 777666,
	}); err != nil {
		t.Fatalf("UpsertPeerAccessHash: %v", err)
	}

	var gotChanID, gotAccessHash int64
	inv := telegram.InvokeFunc(func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.ChannelsGetFullChannelRequest)
		if !ok {
			return fmt.Errorf("unexpected request %T", input)
		}
		inCh, ok := req.Channel.(*tg.InputChannel)
		if !ok {
			return fmt.Errorf("expected *tg.InputChannel, got %T", req.Channel)
		}
		gotChanID = inCh.ChannelID
		gotAccessHash = inCh.AccessHash

		bi := tg.BotInfo{}
		bi.SetUserID(20003)
		bi.SetCommands([]tg.BotCommand{
			{Command: "/deploy", Description: "Deploy service"},
			{Command: "deploy", Description: "Duplicate deploy"},
			{Command: "rollback", Description: "Rollback release"},
		})
		cf := &tg.ChannelFull{
			ID:        1999888777,
			ChatPhoto: &tg.PhotoEmpty{},
			BotInfo:   []tg.BotInfo{bi},
		}
		resp := &tg.MessagesChatFull{
			FullChat: cf,
			Users: []tg.UserClass{
				&tg.User{ID: 20003, Bot: true, FirstName: "Deploy", Username: "deploy_bot"},
			},
		}
		var b bin.Buffer
		if err := resp.Encode(&b); err != nil {
			return err
		}
		return output.Decode(&b)
	})

	eng := mtproto.NewEngineWithInvoker(inv, st, &mtproto.UserProfile{ID: 987654321, Username: "alice"}, zerolog.Nop())
	peer, err := tgid.ParseSessionID("-1001999888777")
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	if peer.Kind != tgid.KindChannel {
		t.Fatalf("expected KindChannel, got %v", peer.Kind)
	}
	cmds, err := eng.FetchBotCommands(ctx, peer)
	if err != nil {
		t.Fatalf("FetchBotCommands(channel): %v", err)
	}
	if gotChanID != 1999888777 || gotAccessHash != 777666 {
		t.Fatalf("ChannelsGetFullChannel input = (%d, %d), want (1999888777, 777666)", gotChanID, gotAccessHash)
	}
	if len(cmds) != 2 || cmds[0] != (contract.BotCommand{Command: "deploy", Description: "Deploy service", BotUsername: "deploy_bot"}) ||
		cmds[1] != (contract.BotCommand{Command: "rollback", Description: "Rollback release", BotUsername: "deploy_bot"}) {
		t.Fatalf("unexpected supergroup bot commands: %+v", cmds)
	}

	// Missing accessHash MUST return nil, nil cleanly without invoking RPC.
	missingPeer, err := tgid.ParseSessionID("-1001777666555")
	if err != nil {
		t.Fatalf("ParseSessionID missing: %v", err)
	}
	if missingPeer.Kind != tgid.KindChannel {
		t.Fatalf("expected KindChannel for missingPeer, got %v", missingPeer.Kind)
	}
	invCalled := false
	engMissing := mtproto.NewEngineWithInvoker(telegram.InvokeFunc(func(_ context.Context, _ bin.Encoder, _ bin.Decoder) error {
		invCalled = true
		return fmt.Errorf("should not invoke RPC when access hash is missing")
	}), st, &mtproto.UserProfile{ID: 987654321, Username: "alice"}, zerolog.Nop())
	missingCmds, err := engMissing.FetchBotCommands(ctx, missingPeer)
	if err != nil || len(missingCmds) != 0 || invCalled {
		t.Fatalf("missing hash FetchBotCommands = (%+v, %v, invoked=%v), want (nil, nil, false)", missingCmds, err, invCalled)
	}
}
