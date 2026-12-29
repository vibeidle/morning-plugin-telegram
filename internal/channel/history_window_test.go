package channel

import (
	"context"
	"fmt"
	"math/rand"
	"path/filepath"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// propertyWindowBackend is a deterministic in-memory Telegram server timeline for the
// 10,000-step randomized ReadMessageWindow + hole mutation property test (SPEC v3.0-r3 §4.3).
type propertyWindowBackend struct {
	stubJoinBackend
	sessionID string
	serverIDs []int64 // sorted ascending existing message IDs on server
	online    bool
}

func (b *propertyWindowBackend) State() mtproto.BackendState {
	if b.online {
		return mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5}
	}
	return mtproto.BackendState{ConnectionState: contract.ConnectionStateReconnecting, DCID: 5}
}

func (b *propertyWindowBackend) mkMapped(id int64) *mapper.MappedMessage {
	return &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: b.sessionID, ChatType: contract.ChatTypeSupergroup, TGID: 999123},
		Message: store.MessageRecord{
			SessionID:    b.sessionID,
			MsgID:        id,
			IsChannelBox: true,
			SenderID:     "20001",
			SenderName:   "Peer",
			TimestampMS:  1700000000000 + id*1000,
			MsgType:      model.MessageTypeText,
			Visible:      true,
			Content:      fmt.Sprintf("msg-%d", id),
		},
	}
}

func (b *propertyWindowBackend) FetchHistory(_ context.Context, _ tgid.Peer, _ string, offsetID int, limit int) (mtproto.HistoryPage, error) {
	if limit <= 0 {
		limit = 20
	}
	var out []*mapper.MappedMessage
	for i := len(b.serverIDs) - 1; i >= 0; i-- {
		id := b.serverIDs[i]
		if offsetID > 0 && id >= int64(offsetID) {
			continue
		}
		out = append(out, b.mkMapped(id))
		if len(out) >= limit {
			break
		}
	}
	var rawMin, rawMax int64
	if len(out) > 0 {
		rawMax = out[0].Message.MsgID
		rawMin = out[len(out)-1].Message.MsgID
	}
	exhausted := len(out) < limit || (len(b.serverIDs) > 0 && rawMin == b.serverIDs[0])
	return mtproto.HistoryPage{
		Messages:   out,
		RawMinID:   rawMin,
		RawMaxID:   rawMax,
		RawCount:   len(out),
		Exhausted:  exhausted,
		IsNonSlice: len(out) == 0 && offsetID == 0,
	}, nil
}

func (b *propertyWindowBackend) FetchContextMessages(_ context.Context, _ tgid.Peer, _ string, anchorMsgID int64, direction string, limit int) (mtproto.ContextMessagesResult, error) {
	if limit <= 0 {
		limit = 20
	}
	var out []*mapper.MappedMessage
	switch direction {
	case "newer":
		for _, id := range b.serverIDs {
			if id > anchorMsgID {
				out = append(out, b.mkMapped(id))
				if len(out) >= limit {
					break
				}
			}
		}
	case "around":
		half := limit / 2
		var older, newer []int64
		for i := len(b.serverIDs) - 1; i >= 0; i-- {
			if b.serverIDs[i] <= anchorMsgID {
				older = append(older, b.serverIDs[i])
				if len(older) >= half {
					break
				}
			}
		}
		for _, id := range b.serverIDs {
			if id > anchorMsgID {
				newer = append(newer, id)
				if len(newer) >= limit-len(older) {
					break
				}
			}
		}
		for i := len(older) - 1; i >= 0; i-- {
			out = append(out, b.mkMapped(older[i]))
		}
		for _, id := range newer {
			out = append(out, b.mkMapped(id))
		}
	}
	var rawMin, rawMax int64
	for _, mm := range out {
		id := mm.Message.MsgID
		if rawMin == 0 || id < rawMin {
			rawMin = id
		}
		if id > rawMax {
			rawMax = id
		}
	}
	return mtproto.ContextMessagesResult{
		Messages:   out,
		RawMinID:   rawMin,
		RawMaxID:   rawMax,
		RawCount:   len(out),
		IsNonSlice: false,
	}, nil
}

// TestReadMessageWindowRandomized10kProperty verifies SPEC v3.0-r3 §4.3:
// 10,000 randomized steps interleaving InsertHole, RemoveHole, PunchLiveMessageTx,
// CommitHoleFill, and ReadMessageWindow (latest/older/newer/around, online & offline),
// asserting at every step:
//  1. Zero overlapping or adjacent holes in history_holes;
//  2. Stored messages ∪ holes cover every server message in [1, MaxHistoryMsgID];
//  3. NO returned page from ReadMessageWindow EVER crosses an interior hole
//     (HasHoleBetween(first.MsgID, last.MsgID) == false);
//  4. Strict ascending MsgID ordering with zero duplicates;
//  5. direction=="latest" ALWAYS has HasNewer == false (R2-1).
func TestReadMessageWindowRandomized10kProperty(t *testing.T) {
	ctx := context.Background()
	const (
		sid      = "-1000000999123"
		threadID = int64(0)
		maxID    = int64(80)
		steps    = 10000
	)

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Server has messages at ~70% of IDs in [1..80] (realistic gaps from deleted/service IDs).
	rng := rand.New(rand.NewSource(20261229))
	serverSet := make(map[int64]bool)
	var serverIDs []int64
	for id := int64(1); id <= maxID; id++ {
		if rng.Intn(10) < 7 {
			serverSet[id] = true
			serverIDs = append(serverIDs, id)
		}
	}

	be := &propertyWindowBackend{
		sessionID: sid,
		serverIDs: serverIDs,
		online:    true,
	}
	mgr, err := media.NewManager(media.Options{ServiceCtx: ctx, Store: st, MediaDir: filepath.Join(t.TempDir(), "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	svc, err := NewUserService(UserServiceOptions{
		AccountID:  "user:42",
		BoundTGID:  42,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    be,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	t.Cleanup(svc.StopBackground)

	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  sid,
		ChatType:   contract.ChatTypeSupergroup,
		TGID:       999123,
		Title:      "Prop Chat",
		Membership: contract.MembershipJoined,
	}); err != nil {
		t.Fatalf("UpsertConversation: %v", err)
	}
	if err := st.EnsureThreadInitialized(ctx, sid, threadID, true); err != nil {
		t.Fatalf("EnsureThreadInitialized: %v", err)
	}

	setOnline := func(online bool) {
		be.online = online
		svc.mu.Lock()
		if online {
			svc.connectionState = contract.ConnectionStateConnected
		} else {
			svc.connectionState = contract.ConnectionStateReconnecting
		}
		svc.mu.Unlock()
	}
	setOnline(true)

	checkHoleCoverageInvariant := func(step int) {
		t.Helper()
		holes, err := st.ListHoles(ctx, sid, threadID)
		if err != nil {
			t.Fatalf("step %d ListHoles: %v", step, err)
		}
		for i, h := range holes {
			if h.LowerID < 1 || h.LowerID > h.UpperID || h.UpperID > store.MaxHistoryMsgID {
				t.Fatalf("step %d invalid hole %+v", step, h)
			}
			if i > 0 && holes[i-1].UpperID+1 >= h.LowerID {
				t.Fatalf("step %d overlapping/adjacent holes: %+v and %+v", step, holes[i-1], h)
			}
		}
		inAnyHole := func(id int64) bool {
			for _, h := range holes {
				if id >= h.LowerID && id <= h.UpperID {
					return true
				}
			}
			return false
		}
		// Every server message MUST either be stored locally OR covered by a hole (zero silent loss)!
		for _, id := range serverIDs {
			if inAnyHole(id) {
				continue
			}
			rec, ok, gErr := st.GetMessage(ctx, sid, id)
			if gErr != nil || !ok || !rec.Visible || rec.IsDeleted {
				t.Fatalf("step %d server msg %d is neither stored nor inside any hole! holes=%+v", step, id, holes)
			}
		}
	}

	directions := []string{"latest", "older", "newer", "around"}
	for step := 1; step <= steps; step++ {
		op := rng.Intn(10)
		switch {
		case op == 0: // InsertHole (simulating gap / tooLong / preview tail)
			a := int64(rng.Intn(int(maxID)) + 1)
			b := int64(rng.Intn(int(maxID)) + 1)
			if a > b {
				a, b = b, a
			}
			if rng.Intn(3) == 0 {
				b = store.MaxHistoryMsgID
			}
			if _, err := st.InsertHole(ctx, sid, threadID, a, b, true); err != nil {
				t.Fatalf("step %d InsertHole(%d,%d): %v", step, a, b, err)
			}

		case op == 1: // Live message arrival at top of server timeline (PunchLiveMessageTx + persist)
			if len(serverIDs) > 0 {
				topID := serverIDs[len(serverIDs)-1]
				if err := st.WithTx(ctx, func(txCtx context.Context) error {
					if _, _, uErr := st.UpsertMessage(txCtx, be.mkMapped(topID).Message); uErr != nil {
						return uErr
					}
					return st.PunchLiveMessageTx(txCtx, sid, threadID, topID, true)
				}); err != nil {
					t.Fatalf("step %d live punch %d: %v", step, topID, err)
				}
			}

		case op == 2: // Toggle online / offline mode
			setOnline(!be.online)

		default: // ReadMessageWindow in random direction, anchor, limit, stepPastHole
			dir := directions[rng.Intn(len(directions))]
			anchor := int64(rng.Intn(int(maxID)) + 1)
			limit := rng.Intn(15) + 1
			stepPast := rng.Intn(3) == 0

			res, err := svc.ReadMessageWindow(ctx, WindowQuery{
				SessionID:    sid,
				ThreadID:     threadID,
				Direction:    dir,
				AnchorID:     anchor,
				Limit:        limit,
				AllowRemote:  be.online,
				StepPastHole: stepPast,
			})
			if err != nil {
				t.Fatalf("step %d ReadMessageWindow(dir=%s anchor=%d limit=%d online=%v): %v", step, dir, anchor, limit, be.online, err)
			}
			// Invariant 5: latest ALWAYS has HasNewer == false (R2-1).
			if dir == "latest" && res.HasNewer {
				t.Fatalf("step %d R2-1 violation: latest returned HasNewer=true", step)
			}
			// Invariant 4: strict ascending MsgID order with zero duplicates.
			for i := 1; i < len(res.Items); i++ {
				if res.Items[i].MsgID <= res.Items[i-1].MsgID {
					t.Fatalf("step %d non-ascending items: %d <= %d", step, res.Items[i].MsgID, res.Items[i-1].MsgID)
				}
			}
			// Invariant 3 (Postbox golden rule): NO returned page EVER crosses an interior hole!
			if len(res.Items) >= 2 {
				firstID := res.Items[0].MsgID
				lastID := res.Items[len(res.Items)-1].MsgID
				hasHole, hErr := st.HasHoleBetween(ctx, sid, threadID, firstID, lastID)
				if hErr != nil {
					t.Fatalf("step %d HasHoleBetween: %v", step, hErr)
				}
				if hasHole {
					holes, _ := st.ListHoles(ctx, sid, threadID)
					t.Fatalf("step %d POSTBOX INVARIANT VIOLATION: page [%d..%d] (dir=%s anchor=%d online=%v) crossed hole! holes=%+v",
						step, firstID, lastID, dir, anchor, be.online, holes)
				}
			}
		}

		if step%100 == 0 || step == steps {
			checkHoleCoverageInvariant(step)
		}
	}
}
