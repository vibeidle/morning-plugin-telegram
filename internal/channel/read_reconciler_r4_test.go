package channel

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

type m6R4StubBackend struct {
	stubJoinBackend
	fetchDialogFn func(ctx context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error)
}

func (b *m6R4StubBackend) FetchPeerDialogReadState(ctx context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
	if b.fetchDialogFn != nil {
		return b.fetchDialogFn(ctx, peer)
	}
	return mtproto.PeerDialogReadState{}, nil
}

// TestWave1bReviewM6R4StaleAfterFuncCallbackNeverDoubleRuns verifies R4 M6 Interleaving 1:
// When a time.AfterFunc callback already fired before awaitOrRunScheduledDialog stole the timer
// and completed reconciliation, the stale callback acquiring r.mu AFTER completion MUST be a no-op
// (strictly 0 extra RPCs, never clobbering any newer timer)!
func TestWave1bReviewM6R4StaleAfterFuncCallbackNeverDoubleRuns(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	forumID := "-100996401"

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}

	var parentFetches atomic.Int32
	var unexpectedExtra atomic.Bool
	backend := &m6R4StubBackend{
		fetchDialogFn: func(_ context.Context, _ tgid.Peer) (mtproto.PeerDialogReadState, error) {
			n := parentFetches.Add(1)
			if n == 1 {
				return mtproto.PeerDialogReadState{
					SessionID: forumID, TopMessage: 99, ReadInboxMaxID: 95, UnreadCount: 4,
				}, nil
			}
			unexpectedExtra.Store(true)
			return mtproto.PeerDialogReadState{}, errors.New("unexpected duplicate parent RPC from stale AfterFunc callback")
		},
	}

	svc, err := NewUserService(UserServiceOptions{
		AccountID:  "acct-m6-r4",
		MorningURL: "http://127.0.0.1:18080",
		MorningKey: "test-key",
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	defer svc.StopBackground()

	_, _ = st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID: forumID, ChatType: contract.ChatTypeSupergroup, TGID: 996401, Title: "Forum M6 R4",
		IsForum: true, Membership: contract.MembershipJoined, LastMsgID: 100, ReadInboxMaxID: 95, UnreadCount: 10,
	})
	svc.readReconciler.RecordDialogObservation(forumID, observedTopState{serverTop: 99, localTop: 100})

	// Schedule a long dialog timer and capture its timerGen token (simulating an AfterFunc callback
	// that fired right before awaitOrRunScheduledDialog stole the timer!).
	svc.readReconciler.scheduleDialogAfter(forumID, 10*time.Second, false)
	svc.readReconciler.mu.Lock()
	staleGen := svc.readReconciler.dialogTimerGen[forumID]
	svc.readReconciler.mu.Unlock()

	// Topic task steals and executes the scheduled dialog reconcile -> completes with unread=4 (1 bg RPC).
	svc.readReconciler.awaitOrRunScheduledDialog(ctx, forumID)
	conv, _, _ := st.GetConversation(ctx, forumID)
	if conv.UnreadCount != 4 || parentFetches.Load() != 1 {
		t.Fatalf("after stolen dialog run: unread=%d fetches=%d, want (4, 1)", conv.UnreadCount, parentFetches.Load())
	}

	// Schedule a brand-new unrelated timer (gen2) AND now let the stale callback (staleGen) acquire r.mu!
	svc.readReconciler.scheduleDialogAfter(forumID, 10*time.Second, false)
	svc.readReconciler.runDialog(forumID, staleGen)

	if unexpectedExtra.Load() || parentFetches.Load() != 1 {
		t.Fatalf("M6 R4 violation: stale AfterFunc callback ran extra RPC! fetches=%d unexpected=%v",
			parentFetches.Load(), unexpectedExtra.Load())
	}
	// Newer timer MUST still be intact (not clobbered by stale callback)!
	svc.readReconciler.mu.Lock()
	newerTimerStillPresent := svc.readReconciler.dialogTimers[forumID] != nil
	svc.readReconciler.mu.Unlock()
	if !newerTimerStillPresent {
		t.Fatal("M6 R4 violation: stale AfterFunc callback clobbered newer dialog timer!")
	}
}
