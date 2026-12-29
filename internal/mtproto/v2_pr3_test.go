package mtproto

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func TestEngineFetchSharedCountsSingleRPCSevenFiltersAndTopMsgID(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "counts.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 5001, AccessHash: 9991})

	var (
		rpcCount     int
		capturedReqs []*tg.MessagesGetSearchCountersRequest
	)
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesGetSearchCountersRequest)
		if !ok {
			return errors.New("unexpected rpc")
		}
		rpcCount++
		capturedReqs = append(capturedReqs, req)
		resp := &tg.MessagesSearchCounterVector{
			Elems: []tg.MessagesSearchCounter{
				{Filter: &tg.InputMessagesFilterPhotoVideo{}, Count: 42, Inexact: true},
				{Filter: &tg.InputMessagesFilterDocument{}, Count: 7},
				{Filter: &tg.InputMessagesFilterURL{}, Count: 15},
				{Filter: &tg.InputMessagesFilterMusic{}, Count: 3},
				{Filter: &tg.InputMessagesFilterRoundVoice{}, Count: 9, Inexact: true},
				{Filter: &tg.InputMessagesFilterGif{}, Count: 4},
				{Filter: &tg.InputMessagesFilterPoll{}, Count: 2},
			},
		}
		return encodeIntoDecoder(resp, output)
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	chPeer, _ := tgid.FromChannel(5001)

	// 1. General (no subsessionID): ONE single RPC with all 7 native Layer 237 filters and no TopMsgID.
	res, err := eng.FetchSharedCounts(ctx, chPeer, "")
	if err != nil {
		t.Fatalf("FetchSharedCounts: %v", err)
	}
	if rpcCount != 1 {
		t.Fatalf("rpcCount = %d, want 1", rpcCount)
	}
	req0 := capturedReqs[0]
	if _, hasTop := req0.GetTopMsgID(); hasTop {
		t.Fatalf("expected no TopMsgID for empty subsessionID, got %d", req0.TopMsgID)
	}
	if len(req0.Filters) != 7 {
		t.Fatalf("filters len = %d, want 7", len(req0.Filters))
	}
	if _, ok := req0.Filters[6].(*tg.InputMessagesFilterPoll); !ok {
		t.Fatalf("expected 7th filter to be *tg.InputMessagesFilterPoll, got %T", req0.Filters[6])
	}
	if res.Counts["media"] != (contract.SharedCountEntry{Count: 42, Inexact: true}) {
		t.Fatalf("media count = %+v, want {Count:42 Inexact:true}", res.Counts["media"])
	}
	if res.Counts["voice"] != (contract.SharedCountEntry{Count: 9, Inexact: true}) {
		t.Fatalf("voice count = %+v, want {Count:9 Inexact:true}", res.Counts["voice"])
	}
	if res.Counts["polls"] != (contract.SharedCountEntry{Count: 2, Inexact: false}) {
		t.Fatalf("polls count = %+v, want {Count:2 Inexact:false}", res.Counts["polls"])
	}
	if res.Counts["files"].Count != 7 || res.Counts["links"].Count != 15 || res.Counts["music"].Count != 3 || res.Counts["gifs"].Count != 4 {
		t.Fatalf("unexpected counts map: %+v", res.Counts)
	}

	// 2. Forum topic subsessionID: sets TopMsgID=42 on the request.
	if _, err := eng.FetchSharedCounts(ctx, chPeer, "topic:42"); err != nil {
		t.Fatalf("FetchSharedCounts(topic:42): %v", err)
	}
	if topID, hasTop := capturedReqs[1].GetTopMsgID(); !hasTop || topID != 42 {
		t.Fatalf("topic TopMsgID = (%d, %v), want (42, true)", topID, hasTop)
	}
}

func TestEngineSearchMessagesPageFilterMappingAndRawBoundaries(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "search.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 5002, AccessHash: 9992})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 11111})

	// Verify BuildMessagesFilter maps every kind to the exact Layer 237 filter type.
	cases := []struct {
		kind string
		want tg.MessagesFilterClass
	}{
		{"media", &tg.InputMessagesFilterPhotoVideo{}},
		{"photos", &tg.InputMessagesFilterPhotos{}},
		{"videos", &tg.InputMessagesFilterVideo{}},
		{"files", &tg.InputMessagesFilterDocument{}},
		{"links", &tg.InputMessagesFilterURL{}},
		{"music", &tg.InputMessagesFilterMusic{}},
		{"voice", &tg.InputMessagesFilterRoundVoice{}},
		{"gifs", &tg.InputMessagesFilterGif{}},
		{"polls", &tg.InputMessagesFilterPoll{}},
		{"pinned", &tg.InputMessagesFilterPinned{}},
		{"mentions", &tg.InputMessagesFilterMyMentions{}},
		{"all", &tg.InputMessagesFilterEmpty{}},
		{"", &tg.InputMessagesFilterEmpty{}},
	}
	for _, tc := range cases {
		got := BuildMessagesFilter(tc.kind)
		if got.TypeID() != tc.want.TypeID() {
			t.Fatalf("BuildMessagesFilter(%q) = %T, want %T", tc.kind, got, tc.want)
		}
	}

	var captured *tg.MessagesSearchRequest
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesSearchRequest)
		if !ok {
			return errors.New("unexpected rpc")
		}
		captured = req
		m1 := &tg.Message{
			ID:      300,
			Pinned:  true,
			PeerID:  &tg.PeerChannel{ChannelID: 5002},
			FromID:  &tg.PeerUser{UserID: 10001},
			Date:    int(time.Now().Unix()),
			Message: "pinned match",
		}
		m2 := &tg.MessageEmpty{ID: 250}
		resp := &tg.MessagesChannelMessages{
			Count:    12,
			Messages: []tg.MessageClass{m1, m2},
			Users: []tg.UserClass{
				&tg.User{ID: 10001, AccessHash: 11111, FirstName: "Bob", Username: "bob_dev"},
			},
			Chats: []tg.ChatClass{
				&tg.Channel{ID: 5002, AccessHash: 9992, Title: "Dev Forum", Forum: true, Photo: &tg.ChatPhotoEmpty{}},
			},
		}
		var box tg.MessagesMessagesBox
		box.Messages = resp
		return encodeIntoDecoder(&box, output)
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	chPeer, _ := tgid.FromChannel(5002)
	res, err := eng.SearchMessagesPage(ctx, MessagesSearchPageRequest{
		Peer:         chPeer,
		SubsessionID: "topic:42",
		Query:        "match",
		FromUserID:   10001,
		FilterKind:   "pinned",
		OffsetID:     400,
		Limit:        25,
	})
	if err != nil {
		t.Fatalf("SearchMessagesPage: %v", err)
	}
	if captured == nil {
		t.Fatal("expected MessagesSearchRequest to be invoked")
	}
	if _, ok := captured.Filter.(*tg.InputMessagesFilterPinned); !ok {
		t.Fatalf("Filter = %T, want *tg.InputMessagesFilterPinned", captured.Filter)
	}
	if topID, ok := captured.GetTopMsgID(); !ok || topID != 42 {
		t.Fatalf("TopMsgID = (%d, %v), want (42, true)", topID, ok)
	}
	fromPeer, hasFrom := captured.GetFromID()
	if !hasFrom {
		t.Fatal("expected FromID to be set")
	}
	if pu, ok := fromPeer.(*tg.InputPeerUser); !ok || pu.UserID != 10001 || pu.AccessHash != 11111 {
		t.Fatalf("FromID = %#v, want InputPeerUser{10001, 11111}", fromPeer)
	}
	if captured.Q != "match" || captured.OffsetID != 400 || captured.Limit != 25 {
		t.Fatalf("unexpected request fields: Q=%q OffsetID=%d Limit=%d", captured.Q, captured.OffsetID, captured.Limit)
	}
	if res.RawCount != 2 || res.RawMinID != 250 || res.TotalCount != 12 || res.Exact {
		t.Fatalf("unexpected page boundaries: RawCount=%d RawMinID=%d TotalCount=%d Exact=%v", res.RawCount, res.RawMinID, res.TotalCount, res.Exact)
	}
	if len(res.RawItems) != 2 || !res.RawItems[0].Pinned || res.RawItems[0].Mapped == nil || res.RawItems[1].RawID != 250 {
		t.Fatalf("unexpected RawItems: %+v", res.RawItems)
	}
	if len(res.Users) != 1 || res.Users[0].Username != "bob_dev" {
		t.Fatalf("unexpected Users: %+v", res.Users)
	}
}

func TestEngineSearchPublicPeersNoDirectoryMutation(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "public.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	seqBefore, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq: %v", err)
	}

	var captured *tg.ContactsSearchRequest
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.ContactsSearchRequest)
		if !ok {
			return errors.New("unexpected rpc")
		}
		captured = req
		resp := &tg.ContactsFound{
			MyResults: []tg.PeerClass{
				&tg.PeerUser{UserID: 20001},
			},
			Results: []tg.PeerClass{
				&tg.PeerUser{UserID: 20001}, // duplicate across MyResults + Results -> must dedup
				&tg.PeerChannel{ChannelID: 70001},
				&tg.PeerChannel{ChannelID: 70002},
				&tg.PeerUser{UserID: 20002},
			},
			Users: []tg.UserClass{
				&tg.User{
					ID:         20001,
					AccessHash: 33301,
					FirstName:  "Alice",
					Username:   "alice_main",
					Usernames: []tg.Username{
						{Username: "alice_frag", Active: true},
						{Username: "alice_inactive", Active: false},
					},
				},
				&tg.User{
					ID:         20002,
					AccessHash: 33302,
					Bot:        true,
					FirstName:  "ReleaseBot",
					Username:   "release_bot",
				},
			},
			Chats: []tg.ChatClass{
				&tg.Channel{
					ID:                70001,
					AccessHash:        44401,
					Broadcast:         true,
					Left:              true,
					Title:             "Public News",
					Username:          "pub_news",
					ParticipantsCount: 5400,
					Photo:             &tg.ChatPhotoEmpty{},
				},
				&tg.Channel{
					ID:                70002,
					AccessHash:        44402,
					Megagroup:         true,
					Left:              true,
					Title:             "Public Group",
					Username:          "pub_group",
					ParticipantsCount: 320,
					Photo:             &tg.ChatPhotoEmpty{},
				},
			},
		}
		return encodeIntoDecoder(resp, output)
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	res, err := eng.SearchPublicPeers(ctx, "pub", 10)
	if err != nil {
		t.Fatalf("SearchPublicPeers: %v", err)
	}
	if captured == nil || captured.Q != "pub" || captured.Limit != 10 {
		t.Fatalf("unexpected ContactsSearchRequest: %+v", captured)
	}
	if len(res.Items) != 4 {
		t.Fatalf("items len = %d, want 4: %+v", len(res.Items), res.Items)
	}
	if res.Items[0].PeerID != "20001" || res.Items[0].PeerKind != "user" || len(res.Items[0].Usernames) != 2 {
		t.Fatalf("item[0] = %+v", res.Items[0])
	}
	if res.Items[1].PeerID != "-1000000070001" || res.Items[1].PeerKind != contract.ChatTypeChannel || res.Items[1].MemberCount != 5400 {
		t.Fatalf("item[1] = %+v", res.Items[1])
	}
	if res.Items[2].PeerID != "-1000000070002" || res.Items[2].PeerKind != contract.ChatTypeSupergroup || res.Items[2].MemberCount != 320 {
		t.Fatalf("item[2] = %+v", res.Items[2])
	}
	if res.Items[3].PeerID != "20002" || res.Items[3].PeerKind != "bot" {
		t.Fatalf("item[3] = %+v", res.Items[3])
	}

	// Verify access hashes ARE cached in peer_access_hashes.
	if h, ok, _ := st.LookupPeerAccessHash(ctx, "channel", 70001); !ok || h != 44401 {
		t.Fatalf("channel 70001 hash = (%d, %v), want (44401, true)", h, ok)
	}
	if h, ok, _ := st.LookupPeerAccessHash(ctx, "user", 20001); !ok || h != 33301 {
		t.Fatalf("user 20001 hash = (%d, %v), want (33301, true)", h, ok)
	}

	// CRITICAL: ZERO conversations inserted and ZERO directory_seq bump!
	if _, exists, _ := st.GetConversation(ctx, "-1000000070001"); exists {
		t.Fatal("non-joined public channel must NOT be inserted into conversations")
	}
	if _, exists, _ := st.GetUser(ctx, "20001"); exists {
		t.Fatal("SearchPublicPeers must NOT insert users into directory users table")
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("directory_seq changed from %d to %d, want unchanged", seqBefore, seqAfter)
	}
}

func TestEngineTranscribeAudioAndDispatcherUpdateTranscribedAudio(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "transcribe.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 55555})

	resetUnix := int(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	var callNum int
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.MessagesTranscribeAudioRequest)
		if !ok {
			return errors.New("unexpected rpc")
		}
		if req.MsgID != 777 {
			return errors.New("unexpected msgID")
		}
		callNum++
		if callNum == 1 {
			resp := &tg.MessagesTranscribedAudio{
				Pending:         false,
				TranscriptionID: 9001,
				Text:            "Hello from voice note",
			}
			resp.SetTrialRemainsNum(0)
			resp.SetTrialRemainsUntilDate(resetUnix)
			return encodeIntoDecoder(resp, output)
		}
		resp := &tg.MessagesTranscribedAudio{
			Pending:         true,
			TranscriptionID: 9002,
			Text:            "Hel...",
		}
		return encodeIntoDecoder(resp, output)
	}}, st, &UserProfile{ID: 42, Username: "alice"}, zerolog.Nop())

	userPeer := tgid.Peer{Kind: tgid.KindUser, PlainID: 10001}
	doneRes, err := eng.TranscribeAudio(ctx, userPeer, 777)
	if err != nil {
		t.Fatalf("TranscribeAudio(done): %v", err)
	}
	if doneRes.Status != "done" || doneRes.Text != "Hello from voice note" {
		t.Fatalf("doneRes = %+v", doneRes)
	}
	if doneRes.TrialRemaining == nil || *doneRes.TrialRemaining != 0 {
		t.Fatalf("TrialRemaining = %v, want *0", doneRes.TrialRemaining)
	}
	if doneRes.TrialResetAt != "2027-01-01T00:00:00Z" {
		t.Fatalf("TrialResetAt = %q, want 2027-01-01T00:00:00Z", doneRes.TrialResetAt)
	}

	pendingRes, err := eng.TranscribeAudio(ctx, userPeer, 777)
	if err != nil {
		t.Fatalf("TranscribeAudio(pending): %v", err)
	}
	if pendingRes.Status != "pending" || pendingRes.Text != "Hel..." || pendingRes.TrialRemaining != nil {
		t.Fatalf("pendingRes = %+v", pendingRes)
	}

	// Verify RegisterDispatcher wires OnTranscribedAudio directly using upd.Peer + upd.MsgID.
	var received []TranscribeAudioUpdate
	eng.SetCallbacks(UpdateCallbacks{
		OnTranscribedAudio: func(_ context.Context, upd TranscribeAudioUpdate) error {
			received = append(received, upd)
			return nil
		},
	})
	disp := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(disp)

	if err := disp.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateTranscribedAudio{
				Pending:         true,
				Peer:            &tg.PeerUser{UserID: 10001},
				MsgID:           777,
				TranscriptionID: 9002,
				Text:            "partial",
			},
			&tg.UpdateTranscribedAudio{
				Pending:         false,
				Peer:            &tg.PeerChannel{ChannelID: 8888},
				MsgID:           999,
				TranscriptionID: 9003,
				Text:            "channel final text",
			},
		},
	}); err != nil {
		t.Fatalf("disp.Handle: %v", err)
	}
	if len(received) != 2 {
		t.Fatalf("received len = %d, want 2", len(received))
	}
	if !received[0].Pending || received[0].SessionID != "10001" || received[0].MsgID != 777 || received[0].Text != "partial" {
		t.Fatalf("received[0] = %+v", received[0])
	}
	if received[1].Pending || received[1].SessionID != "-1000000008888" || received[1].MsgID != 999 || received[1].Text != "channel final text" {
		t.Fatalf("received[1] = %+v", received[1])
	}
}
