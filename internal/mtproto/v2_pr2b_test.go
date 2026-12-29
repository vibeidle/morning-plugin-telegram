package mtproto

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

type recordingUpdateSink struct {
	mu      sync.Mutex
	updates []tg.UpdatesClass
}

func (s *recordingUpdateSink) Handle(_ context.Context, u tg.UpdatesClass) error {
	s.mu.Lock()
	s.updates = append(s.updates, u)
	s.mu.Unlock()
	return nil
}

func (s *recordingUpdateSink) HandleAffected(_ context.Context, _ int64, _, _ int) error {
	return nil
}

func (s *recordingUpdateSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.updates)
}

func encodeIntoDecoder(src bin.Encoder, dst bin.Decoder) error {
	var buf bin.Buffer
	if err := src.Encode(&buf); err != nil {
		return err
	}
	return dst.Decode(&buf)
}

// TestBuildNotifySettingsUnmuteWireEncodingM5 explicitly tests SPEC v2 §4.3 M5:
// unmuting MUST call settings.SetMuteUntil(0) so TL Flags bit 2 is set on the wire and MuteUntil=0 is encoded.
func TestBuildNotifySettingsUnmuteWireEncodingM5(t *testing.T) {
	// 1. Bare struct with MuteUntil: 0 does NOT set Flags bit 2 (why M5 exists).
	bare := tg.InputPeerNotifySettings{MuteUntil: 0}
	if bare.Flags.Has(2) {
		t.Fatal("expected bare InputPeerNotifySettings{MuteUntil:0} NOT to have Flags bit 2 set")
	}

	// 2. BuildNotifySettings(false, 0) MUST set Flags bit 2 and encode MuteUntil=0 on the wire.
	unmute := BuildNotifySettings(false, 0)
	if !unmute.Flags.Has(2) {
		t.Fatal("M5 violation: BuildNotifySettings(false, 0) MUST set Flags bit 2")
	}
	if mu, ok := unmute.GetMuteUntil(); !ok || mu != 0 {
		t.Fatalf("GetMuteUntil() = (%d, %v), want (0, true)", mu, ok)
	}

	var buf bin.Buffer
	if err := unmute.Encode(&buf); err != nil {
		t.Fatalf("unmute.Encode: %v", err)
	}
	raw := append([]byte(nil), buf.Buf...)
	// Wire layout: [4-byte TypeID][4-byte Flags][4-byte MuteUntil=0] = 12 bytes.
	if len(raw) != 12 {
		t.Fatalf("encoded unmute settings len = %d bytes, want 12 (TypeID + Flags + MuteUntil)", len(raw))
	}
	flagsWord := binary.LittleEndian.Uint32(raw[4:8])
	if flagsWord&(1<<2) == 0 {
		t.Fatalf("encoded Flags word = 0x%x, missing bit 2 (MuteUntil)", flagsWord)
	}
	muteUntilWord := binary.LittleEndian.Uint32(raw[8:12])
	if muteUntilWord != 0 {
		t.Fatalf("encoded MuteUntil word = %d, want 0", muteUntilWord)
	}

	var decoded tg.InputPeerNotifySettings
	if err := decoded.Decode(&bin.Buffer{Buf: raw}); err != nil {
		t.Fatalf("decoded.Decode: %v", err)
	}
	if !decoded.Flags.Has(2) {
		t.Fatal("decoded unmute settings missing Flags bit 2")
	}
	if mu, ok := decoded.GetMuteUntil(); !ok || mu != 0 {
		t.Fatalf("decoded GetMuteUntil() = (%d, %v), want (0, true)", mu, ok)
	}

	// 3. Mute with muteUntil <= 0 defaults to MuteForeverSeconds (2147483647).
	forever := BuildNotifySettings(true, 0)
	if mu, ok := forever.GetMuteUntil(); !ok || int64(mu) != MuteForeverSeconds {
		t.Fatalf("forever GetMuteUntil() = (%d, %v), want (%d, true)", mu, ok, MuteForeverSeconds)
	}

	// 4. End-to-end Engine.SetNotifySettings encodes Flags bit 2 in the RPC request.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "notify.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 777})

	var capturedReq *tg.AccountUpdateNotifySettingsRequest
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.AccountUpdateNotifySettingsRequest)
		if !ok {
			return errors.New("unexpected rpc")
		}
		capturedReq = req
		// Encode the entire request to wire bytes to verify TL serialization.
		var reqBuf bin.Buffer
		if err := req.Encode(&reqBuf); err != nil {
			return err
		}
		var roundTrip tg.AccountUpdateNotifySettingsRequest
		if err := roundTrip.Decode(&reqBuf); err != nil {
			return err
		}
		if !roundTrip.Settings.Flags.Has(2) {
			return errors.New("wire request lost Flags bit 2")
		}
		return encodeIntoDecoder(&tg.BoolBox{Bool: &tg.BoolTrue{}}, output)
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	peer, _ := tgid.FromUser(10001)
	if err := eng.SetNotifySettings(ctx, peer, false, 0); err != nil {
		t.Fatalf("SetNotifySettings(unmute): %v", err)
	}
	if capturedReq == nil {
		t.Fatal("expected AccountUpdateNotifySettingsRequest to be invoked")
	}
	if _, ok := capturedReq.Peer.(*tg.InputNotifyPeer); !ok {
		t.Fatalf("Peer = %T, want *tg.InputNotifyPeer", capturedReq.Peer)
	}
	if mu, ok := capturedReq.Settings.GetMuteUntil(); !ok || mu != 0 {
		t.Fatalf("captured Settings.GetMuteUntil() = (%d, %v), want (0, true)", mu, ok)
	}
}

func TestEngineContactsBlockAndStartBot(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "contacts-block.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 1111})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10003, AccessHash: 3333})

	var (
		addCalled      bool
		deleteCalled   bool
		blockCalled    bool
		unblockCalled  bool
		startBotCalled bool
		startBotReq    *tg.MessagesStartBotRequest
	)
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ContactsAddContactRequest:
			addCalled = true
			if req.FirstName != "Bob" || req.LastName != "Lin" {
				t.Errorf("AddContact names = (%q, %q)", req.FirstName, req.LastName)
			}
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{
				Users: []tg.UserClass{
					&tg.User{ID: 10001, AccessHash: 1111, FirstName: "Bob", LastName: "Lin", Username: "bob_lin", Contact: true, MutualContact: true},
				},
			}}, output)
		case *tg.ContactsDeleteContactsRequest:
			deleteCalled = true
			if len(req.ID) != 1 {
				t.Errorf("DeleteContacts len = %d", len(req.ID))
			}
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{}}, output)
		case *tg.ContactsBlockRequest:
			blockCalled = true
			return encodeIntoDecoder(&tg.BoolBox{Bool: &tg.BoolTrue{}}, output)
		case *tg.ContactsUnblockRequest:
			unblockCalled = true
			return encodeIntoDecoder(&tg.BoolBox{Bool: &tg.BoolTrue{}}, output)
		case *tg.MessagesStartBotRequest:
			startBotCalled = true
			startBotReq = req
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{}}, output)
		default:
			return errors.New("unexpected rpc")
		}
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	sink := &recordingUpdateSink{}
	eng.BindUpdateSink(sink)

	added, err := eng.AddContact(ctx, 10001, "Bob", "Lin", "+15550101")
	if err != nil {
		t.Fatalf("AddContact: %v", err)
	}
	if !addCalled || added == nil || added.Username != "bob_lin" || !added.IsMutualContact {
		t.Fatalf("AddContact result = %+v (called=%v)", added, addCalled)
	}

	if err := eng.DeleteContacts(ctx, []int64{10001}); err != nil {
		t.Fatalf("DeleteContacts: %v", err)
	}
	if !deleteCalled {
		t.Fatal("expected ContactsDeleteContactsRequest")
	}

	botPeer, _ := tgid.FromUser(10003)
	if err := eng.SetPeerBlocked(ctx, botPeer, true, false); err != nil {
		t.Fatalf("SetPeerBlocked(true): %v", err)
	}
	if !blockCalled || startBotCalled {
		t.Fatalf("blockCalled=%v startBotCalled=%v", blockCalled, startBotCalled)
	}

	if err := eng.SetPeerBlocked(ctx, botPeer, false, true); err != nil {
		t.Fatalf("SetPeerBlocked(false, restartBot=true): %v", err)
	}
	if !unblockCalled || !startBotCalled || startBotReq == nil || startBotReq.RandomID == 0 || startBotReq.StartParam != "" {
		t.Fatalf("unblock=%v startBot=%v req=%+v", unblockCalled, startBotCalled, startBotReq)
	}
	if sink.count() != 3 {
		t.Fatalf("expected 3 forwarded updates (add, delete, startBot), got %d", sink.count())
	}
}

func TestEngineInviteGroupUsersSupergroupAndBasicGroup(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "invite.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 500, AccessHash: 9500})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 111})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10002, AccessHash: 222})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10003, AccessHash: 333})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10004, AccessHash: 444})

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsInviteToChannelRequest:
			return encodeIntoDecoder(&tg.MessagesInvitedUsers{
				Updates: &tg.Updates{Seq: 7},
				MissingInvitees: []tg.MissingInvitee{
					{UserID: 10002},
					{UserID: 10003, PremiumWouldAllowInvite: true},
					{UserID: 10004, PremiumRequiredForPm: true},
				},
			}, output)
		case *tg.MessagesAddChatUserRequest:
			if req.FwdLimit != 0 {
				t.Errorf("Review M3 violation: MessagesAddChatUserRequest.FwdLimit = %d, want 0", req.FwdLimit)
			}
			iu, _ := req.UserID.(*tg.InputUser)
			switch iu.UserID {
			case 10001:
				return encodeIntoDecoder(&tg.MessagesInvitedUsers{Updates: &tg.Updates{Seq: 8}}, output)
			case 10002:
				return tgerr.New(403, "USER_PRIVACY_RESTRICTED")
			case 10003:
				return tgerr.New(400, "USER_ALREADY_PARTICIPANT")
			default:
				return errors.New("unexpected user")
			}
		default:
			return errors.New("unexpected rpc")
		}
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	sink := &recordingUpdateSink{}
	eng.BindUpdateSink(sink)

	// 1. Supergroup invite with MissingInvitees + manual Updates forwarding to lateHook.
	chPeer, _ := tgid.FromChannel(500)
	res, err := eng.InviteGroupUsers(ctx, chPeer, []int64{10001, 10002, 10003, 10004})
	if err != nil {
		t.Fatalf("InviteGroupUsers(channel): %v", err)
	}
	if len(res.Invited) != 1 || res.Invited[0] != "10001" {
		t.Fatalf("Invited = %+v, want [10001]", res.Invited)
	}
	if len(res.Skipped) != 3 ||
		res.Skipped[0] != (GroupInviteSkipped{UserID: "10002", Reason: "privacy_restricted"}) ||
		res.Skipped[1] != (GroupInviteSkipped{UserID: "10003", Reason: "premium_required"}) ||
		res.Skipped[2] != (GroupInviteSkipped{UserID: "10004", Reason: "premium_required_for_pm"}) {
		t.Fatalf("Skipped = %+v", res.Skipped)
	}
	if sink.count() != 1 {
		t.Fatalf("expected res.Updates manually forwarded to lateHook, got %d", sink.count())
	}

	// 2. Basic group invite: privacy & already-participant errors converted to Skipped without failing!
	chatPeer, _ := tgid.FromChat(888)
	chatRes, err := eng.InviteGroupUsers(ctx, chatPeer, []int64{10001, 10002, 10003})
	if err != nil {
		t.Fatalf("InviteGroupUsers(chat): %v", err)
	}
	if len(chatRes.Invited) != 1 || chatRes.Invited[0] != "10001" {
		t.Fatalf("chat Invited = %+v", chatRes.Invited)
	}
	if len(chatRes.Skipped) != 2 ||
		chatRes.Skipped[0] != (GroupInviteSkipped{UserID: "10002", Reason: "privacy_restricted"}) ||
		chatRes.Skipped[1] != (GroupInviteSkipped{UserID: "10003", Reason: "already_participant"}) {
		t.Fatalf("chat Skipped = %+v", chatRes.Skipped)
	}
	if sink.count() != 2 {
		t.Fatalf("expected basic group res.Updates forwarded to lateHook, got %d", sink.count())
	}
}

func TestEngineLeaveSessionAndJoinChannelLayer237(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "leave-join.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 601, AccessHash: 9601})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 602, AccessHash: 9602})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 603, AccessHash: 9603})

	var leftChannel, leftChatSelf bool
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsLeaveChannelRequest:
			leftChannel = true
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{}}, output)
		case *tg.MessagesDeleteChatUserRequest:
			if _, ok := req.UserID.(*tg.InputUserSelf); ok && req.ChatID == 777 {
				leftChatSelf = true
			}
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{}}, output)
		case *tg.ChannelsJoinChannelRequest:
			ic := req.Channel.(*tg.InputChannel)
			switch ic.ChannelID {
			case 601:
				return encodeIntoDecoder(&tg.MessagesChatInviteJoinResultBox{
					ChatInviteJoinResult: &tg.MessagesChatInviteJoinResultOk{
						Updates: &tg.Updates{
							Chats: []tg.ChatClass{
								&tg.Channel{ID: 601, AccessHash: 9601, Title: "Public News", Username: "public_news", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}},
							},
						},
					},
				}, output)
			case 602:
				return encodeIntoDecoder(&tg.MessagesChatInviteJoinResultBox{
					ChatInviteJoinResult: &tg.MessagesChatInviteJoinResultWebView{
						BotID:   999001,
						QueryID: 12345,
						Users: []tg.UserClass{
							&tg.User{ID: 999001, Bot: true, Username: "verify_bot", FirstName: "Verify"},
						},
					},
				}, output)
			case 603:
				return tgerr.New(400, "INVITE_REQUEST_SENT")
			default:
				return errors.New("unexpected channel")
			}
		default:
			return errors.New("unexpected rpc")
		}
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	sink := &recordingUpdateSink{}
	eng.BindUpdateSink(sink)

	ch601, _ := tgid.FromChannel(601)
	if err := eng.LeaveSession(ctx, ch601); err != nil || !leftChannel {
		t.Fatalf("LeaveSession(channel): err=%v leftChannel=%v", err, leftChannel)
	}
	chat777, _ := tgid.FromChat(777)
	if err := eng.LeaveSession(ctx, chat777); err != nil || !leftChatSelf {
		t.Fatalf("LeaveSession(chat): err=%v leftChatSelf=%v", err, leftChatSelf)
	}

	// Normal join -> forwards embedded Updates to lateHook & extracts Conv.
	prevSink := sink.count()
	resOk, err := eng.JoinChannel(ctx, ch601)
	if err != nil || resOk.Status != "joined" || resOk.Conv == nil || resOk.Conv.Title != "Public News" {
		t.Fatalf("JoinChannel(601) = %+v, err=%v", resOk, err)
	}
	if sink.count() != prevSink+1 {
		t.Fatalf("expected JoinChannel(Ok) to manually forward Updates to lateHook")
	}

	// WebView verification -> status="verification_required", botID + botUsername.
	ch602, _ := tgid.FromChannel(602)
	resWV, err := eng.JoinChannel(ctx, ch602)
	if err != nil || resWV.Status != "verification_required" || resWV.BotID != "999001" || resWV.BotUsername != "verify_bot" {
		t.Fatalf("JoinChannel(602) = %+v, err=%v", resWV, err)
	}

	// INVITE_REQUEST_SENT -> status="request_sent", nil error.
	ch603, _ := tgid.FromChannel(603)
	resReq, err := eng.JoinChannel(ctx, ch603)
	if err != nil || resReq.Status != "request_sent" {
		t.Fatalf("JoinChannel(603) = %+v, err=%v", resReq, err)
	}
}

func TestEngineReportForwardPinAndShareContact(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "actions-misc.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 700, AccessHash: 9700})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "user", TGID: 10001, AccessHash: 111})

	var (
		seenReasons []string
		fwdTopMsgID int
		pinReq      *tg.MessagesUpdatePinnedMessageRequest
		contactReq  *tg.MessagesSendMediaRequest
	)
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.AccountReportPeerRequest:
			seenReasons = append(seenReasons, req.Reason.TypeName())
			return encodeIntoDecoder(&tg.BoolBox{Bool: &tg.BoolTrue{}}, output)
		case *tg.MessagesReportRequest:
			switch string(req.Option) {
			case "":
				return encodeIntoDecoder(&tg.ReportResultBox{
					ReportResult: &tg.ReportResultChooseOption{
						Title: "Why are you reporting?",
						Options: []tg.MessageReportOption{
							{Text: "Spam", Option: []byte("opt_spam")},
						},
					},
				}, output)
			case "opt_spam":
				return encodeIntoDecoder(&tg.ReportResultBox{
					ReportResult: &tg.ReportResultAddComment{
						Optional: true,
						Option:   []byte("opt_comment"),
					},
				}, output)
			case "opt_comment":
				return encodeIntoDecoder(&tg.ReportResultBox{
					ReportResult: &tg.ReportResultReported{},
				}, output)
			default:
				return errors.New("unexpected option")
			}
		case *tg.MessagesForwardMessagesRequest:
			if tid, ok := req.GetTopMsgID(); ok {
				fwdTopMsgID = tid
			}
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{
				Updates: []tg.UpdateClass{
					&tg.UpdateMessageID{ID: 901, RandomID: req.RandomID[0]},
					&tg.UpdateMessageID{ID: 902, RandomID: req.RandomID[1]},
				},
			}}, output)
		case *tg.MessagesUpdatePinnedMessageRequest:
			pinReq = req
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{}}, output)
		case *tg.MessagesSendMediaRequest:
			contactReq = req
			return encodeIntoDecoder(&tg.UpdatesBox{Updates: &tg.Updates{}}, output)
		default:
			return errors.New("unexpected rpc")
		}
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	sink := &recordingUpdateSink{}
	eng.BindUpdateSink(sink)

	uPeer, _ := tgid.FromUser(10001)
	chPeer, _ := tgid.FromChannel(700)

	// 1. ReportPeer all 7 reasons.
	for _, r := range []string{"spam", "violence", "pornography", "child_abuse", "copyright", "fake", "other"} {
		if err := eng.ReportPeer(ctx, uPeer, r, "details"); err != nil {
			t.Fatalf("ReportPeer(%s): %v", r, err)
		}
	}
	if len(seenReasons) != 7 {
		t.Fatalf("seenReasons len = %d", len(seenReasons))
	}

	// 2. ReportMessages 3-step flow.
	step1, err := eng.ReportMessages(ctx, chPeer, []int64{10, 11}, []byte{}, "")
	if err != nil || step1.Status != "choose_option" || len(step1.Options) != 1 || step1.Options[0].Option != base64.StdEncoding.EncodeToString([]byte("opt_spam")) {
		t.Fatalf("step1 = %+v, err=%v", step1, err)
	}
	step2, err := eng.ReportMessages(ctx, chPeer, []int64{10, 11}, []byte("opt_spam"), "")
	if err != nil || step2.Status != "add_comment" || !step2.CommentOptional || step2.Option != base64.StdEncoding.EncodeToString([]byte("opt_comment")) {
		t.Fatalf("step2 = %+v, err=%v", step2, err)
	}
	step3, err := eng.ReportMessages(ctx, chPeer, []int64{10, 11}, []byte("opt_comment"), "spam link")
	if err != nil || step3.Status != "reported" {
		t.Fatalf("step3 = %+v, err=%v", step3, err)
	}

	// 3. ForwardMessages with topic subsession.
	cnt, err := eng.ForwardMessages(ctx, uPeer, chPeer, "topic:42", []int64{5001, 5002})
	if err != nil || cnt != 2 || fwdTopMsgID != 42 {
		t.Fatalf("ForwardMessages = (%d, %v), fwdTopMsgID=%d", cnt, err, fwdTopMsgID)
	}

	// 4. UpdatePinnedMessage.
	if err := eng.UpdatePinnedMessage(ctx, chPeer, 99, true, true); err != nil {
		t.Fatalf("UpdatePinnedMessage: %v", err)
	}
	if pinReq == nil || !pinReq.Unpin || !pinReq.Silent || pinReq.ID != 99 {
		t.Fatalf("pinReq = %+v", pinReq)
	}

	// 5. ShareContact with topic subsession + empty phone rejection.
	if err := eng.ShareContact(ctx, chPeer, "topic:42", "", "Bob", "Lin"); err == nil {
		t.Fatal("expected error for empty phone in ShareContact")
	}
	if err := eng.ShareContact(ctx, chPeer, "topic:42", "+15550101", "Bob", "Lin"); err != nil {
		t.Fatalf("ShareContact: %v", err)
	}
	imc, ok := contactReq.Media.(*tg.InputMediaContact)
	if !ok || imc.PhoneNumber != "+15550101" || imc.FirstName != "Bob" || imc.LastName != "Lin" {
		t.Fatalf("contactReq.Media = %#v", contactReq.Media)
	}
	if rt, hasRT := contactReq.GetReplyTo(); !hasRT {
		t.Fatal("expected ReplyTo topic header on ShareContact to forum topic")
	} else if rtm, ok := rt.(*tg.InputReplyToMessage); !ok || rtm.ReplyToMsgID != 42 {
		t.Fatalf("ShareContact ReplyTo = %#v", rt)
	}
	if sink.count() != 3 {
		t.Fatalf("expected 3 forwarded updates (forward, pin, shareContact), got %d", sink.count())
	}
}

func TestEngineRegisterDispatcherPR2bRealTimeUpdates(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "rt-pr2b.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 801, AccessHash: 9801})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 802, AccessHash: 9802})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 803, AccessHash: 9803})

	var (
		getChannelsCalls int
		getChatsCalls    int
	)
	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		switch req := input.(type) {
		case *tg.ChannelsGetChannelsRequest:
			getChannelsCalls++
			ic := req.ID[0].(*tg.InputChannel)
			switch ic.ChannelID {
			case 801:
				return encodeIntoDecoder(&tg.MessagesChatsBox{
					Chats: &tg.MessagesChats{
						Chats: []tg.ChatClass{
							&tg.ChannelForbidden{ID: 801, Title: "Kicked Channel"},
						},
					},
				}, output)
			case 802:
				return tgerr.New(400, "CHANNEL_PRIVATE")
			case 803:
				return encodeIntoDecoder(&tg.MessagesChatsBox{
					Chats: &tg.MessagesChats{
						Chats: []tg.ChatClass{
							&tg.Channel{ID: 803, AccessHash: 9803, Title: "Rejoined Channel", Username: "rejoined", Left: false, Photo: &tg.ChatPhotoEmpty{}},
						},
					},
				}, output)
			default:
				return errors.New("unexpected channel")
			}
		case *tg.MessagesGetChatsRequest:
			getChatsCalls++
			switch req.ID[0] {
			case 901:
				return encodeIntoDecoder(&tg.MessagesChatsBox{
					Chats: &tg.MessagesChats{
						Chats: []tg.ChatClass{&tg.ChatForbidden{ID: 901, Title: "Forbidden Basic Group"}},
					},
				}, output)
			case 902:
				return encodeIntoDecoder(&tg.MessagesChatsBox{
					Chats: &tg.MessagesChats{
						Chats: []tg.ChatClass{&tg.Chat{ID: 902, Title: "Rejoined Basic Group", Left: false, Photo: &tg.ChatPhotoEmpty{}}},
					},
				}, output)
			default:
				return errors.New("unexpected chat")
			}
		default:
			return errors.New("unexpected rpc")
		}
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	type membershipEv struct {
		sid  string
		left bool
		conv *store.ConversationRecord
	}
	type notifyEv struct {
		sid       string
		muted     bool
		muteUntil int64
	}
	type blockEv struct {
		peerID  string
		blocked bool
	}

	var (
		mu            sync.Mutex
		membershipEvs []membershipEv
		notifyEvs     []notifyEv
		blockEvs      []blockEv
	)
	eng.SetCallbacks(UpdateCallbacks{
		OnChannelMembership: func(_ context.Context, sid string, left bool, conv *store.ConversationRecord) error {
			mu.Lock()
			membershipEvs = append(membershipEvs, membershipEv{sid: sid, left: left, conv: conv})
			mu.Unlock()
			return nil
		},
		OnNotifySettings: func(_ context.Context, sid string, muted bool, muteUntil int64) error {
			mu.Lock()
			notifyEvs = append(notifyEvs, notifyEv{sid: sid, muted: muted, muteUntil: muteUntil})
			mu.Unlock()
			return nil
		},
		OnPeerBlocked: func(_ context.Context, peerID string, blocked bool) error {
			mu.Lock()
			blockEvs = append(blockEvs, blockEv{peerID: peerID, blocked: blocked})
			mu.Unlock()
			return nil
		},
	})

	disp := tg.NewUpdateDispatcher()
	eng.RegisterDispatcher(disp)

	// 1. OnChannel with missing entity -> fallback channels.GetChannels (ChannelForbidden, CHANNEL_PRIVATE, active Channel).
	// 2. OnChat with missing entity -> fallback messages.GetChats (ChatForbidden, active Chat).
	// 3. OnNotifySettings: NotifyPeer handled; NotifyForumTopic & global NotifyUsers MUST be skipped!
	// 4. OnPeerBlocked: main blocklist handled; BlockedMyStoriesFrom=true MUST be skipped!
	var unmuteNS tg.PeerNotifySettings
	unmuteNS.SetMuteUntil(0)
	var foreverNS tg.PeerNotifySettings
	foreverNS.SetMuteUntil(int(MuteForeverSeconds))

	if err := disp.Handle(ctx, &tg.Updates{
		Updates: []tg.UpdateClass{
			&tg.UpdateChannel{ChannelID: 801},
			&tg.UpdateChannel{ChannelID: 802},
			&tg.UpdateChannel{ChannelID: 803},
			&tg.UpdateChat{ChatID: 901},
			&tg.UpdateChat{ChatID: 902},
			&tg.UpdateNotifySettings{
				Peer:           &tg.NotifyPeer{Peer: &tg.PeerUser{UserID: 10001}},
				NotifySettings: foreverNS,
			},
			&tg.UpdateNotifySettings{
				Peer:           &tg.NotifyPeer{Peer: &tg.PeerUser{UserID: 10001}},
				NotifySettings: unmuteNS,
			},
			&tg.UpdateNotifySettings{
				Peer:           &tg.NotifyForumTopic{Peer: &tg.PeerChannel{ChannelID: 803}, TopMsgID: 50},
				NotifySettings: foreverNS,
			},
			&tg.UpdateNotifySettings{
				Peer:           &tg.NotifyUsers{},
				NotifySettings: foreverNS,
			},
			&tg.UpdatePeerBlocked{
				PeerID:  &tg.PeerUser{UserID: 10001},
				Blocked: true,
			},
			&tg.UpdatePeerBlocked{
				PeerID:               &tg.PeerUser{UserID: 10002},
				Blocked:              true,
				BlockedMyStoriesFrom: true,
			},
		},
	}); err != nil {
		t.Fatalf("disp.Handle: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if getChannelsCalls != 3 || getChatsCalls != 2 {
		t.Fatalf("fallback calls: getChannels=%d (want 3), getChats=%d (want 2)", getChannelsCalls, getChatsCalls)
	}
	if len(membershipEvs) != 5 {
		t.Fatalf("membershipEvs len = %d, want 5: %+v", len(membershipEvs), membershipEvs)
	}
	if membershipEvs[0].sid != "-1000000000801" || !membershipEvs[0].left {
		t.Fatalf("ev[0] (ChannelForbidden) = %+v", membershipEvs[0])
	}
	if membershipEvs[1].sid != "-1000000000802" || !membershipEvs[1].left {
		t.Fatalf("ev[1] (CHANNEL_PRIVATE) = %+v", membershipEvs[1])
	}
	if membershipEvs[2].sid != "-1000000000803" || membershipEvs[2].left || membershipEvs[2].conv == nil || membershipEvs[2].conv.Title != "Rejoined Channel" {
		t.Fatalf("ev[2] (active channel) = %+v", membershipEvs[2])
	}
	if membershipEvs[3].sid != "-901" || !membershipEvs[3].left {
		t.Fatalf("ev[3] (ChatForbidden) = %+v", membershipEvs[3])
	}
	if membershipEvs[4].sid != "-902" || membershipEvs[4].left || membershipEvs[4].conv == nil || membershipEvs[4].conv.Title != "Rejoined Basic Group" || membershipEvs[4].conv.ChatType != contract.ChatTypeGroup {
		t.Fatalf("ev[4] (active basic group) = %+v", membershipEvs[4])
	}

	if len(notifyEvs) != 2 {
		t.Fatalf("notifyEvs len = %d, want 2 (NotifyForumTopic & NotifyUsers must be skipped): %+v", len(notifyEvs), notifyEvs)
	}
	if !notifyEvs[0].muted || notifyEvs[0].muteUntil != MuteForeverSeconds {
		t.Fatalf("notifyEvs[0] = %+v", notifyEvs[0])
	}
	if notifyEvs[1].muted || notifyEvs[1].muteUntil != 0 {
		t.Fatalf("notifyEvs[1] = %+v", notifyEvs[1])
	}

	if len(blockEvs) != 1 || blockEvs[0].peerID != "10001" || !blockEvs[0].blocked {
		t.Fatalf("blockEvs = %+v, want only 10001 (story blocklist must be skipped)", blockEvs)
	}
}

// TestReviewM8CanPinMessagesPermissionMapping verifies Review M8 across DM, basic group,
// supergroup (non-admin banned vs allowed vs admin), broadcast channel, and FetchPeerProfile.
func TestReviewM8CanPinMessagesPermissionMapping(t *testing.T) {
	pinnedOrder := 0

	// 1. Non-admin supergroup with DefaultBannedRights.PinMessages = true -> CanPost=true, CanPinMessages=false!
	restrictedSG := &tg.Channel{
		ID:                  501,
		Title:               "Restricted Supergroup",
		Megagroup:           true,
		DefaultBannedRights: tg.ChatBannedRights{PinMessages: true},
		Photo:               &tg.ChatPhotoEmpty{},
	}
	sgPeer, _ := tgid.FromChannel(501)
	sgConv := buildConversationFromDialog(&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 501}}, sgPeer, tg.Entities{
		Channels: map[int64]*tg.Channel{501: restrictedSG},
	}, &pinnedOrder)
	if !sgConv.CanPost || sgConv.CanPinMessages {
		t.Fatalf("restricted supergroup: CanPost=%v CanPinMessages=%v, want (true, false)", sgConv.CanPost, sgConv.CanPinMessages)
	}
	sgSess := mapper.ConversationToModelSession(sgConv)
	if !strings.Contains(string(sgSess.Payload), `"canPinMessages":false`) {
		t.Fatalf("restricted supergroup session payload missing explicit canPinMessages:false: %s", string(sgSess.Payload))
	}

	// 2. Supergroup admin with AdminRights.PinMessages = true (overrides DefaultBannedRights) -> CanPinMessages=true!
	adminSG := &tg.Channel{
		ID:                  502,
		Title:               "Admin Supergroup",
		Megagroup:           true,
		DefaultBannedRights: tg.ChatBannedRights{PinMessages: true},
		AdminRights:         tg.ChatAdminRights{PinMessages: true},
		Photo:               &tg.ChatPhotoEmpty{},
	}
	adminPeer, _ := tgid.FromChannel(502)
	adminConv := buildConversationFromDialog(&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 502}}, adminPeer, tg.Entities{
		Channels: map[int64]*tg.Channel{502: adminSG},
	}, &pinnedOrder)
	if !adminConv.CanPinMessages {
		t.Fatalf("admin supergroup: CanPinMessages=false, want true")
	}

	// 3. Supergroup where members are allowed to pin (neither default nor individual ban) -> CanPinMessages=true!
	openSG := &tg.Channel{ID: 503, Title: "Open Supergroup", Megagroup: true, Photo: &tg.ChatPhotoEmpty{}}
	openPeer, _ := tgid.FromChannel(503)
	openConv := buildConversationFromDialog(&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 503}}, openPeer, tg.Entities{
		Channels: map[int64]*tg.Channel{503: openSG},
	}, &pinnedOrder)
	if !openConv.CanPinMessages {
		t.Fatalf("open supergroup: CanPinMessages=false, want true")
	}

	// 4. Broadcast channel: regular subscriber -> false; admin with EditMessages or PostMessages -> true.
	subChan := &tg.Channel{ID: 504, Title: "News", Broadcast: true, Megagroup: false, Photo: &tg.ChatPhotoEmpty{}}
	if channelCanPinMessages(subChan) {
		t.Fatal("broadcast channel subscriber should have CanPinMessages=false")
	}
	editAdminChan := &tg.Channel{ID: 505, Broadcast: true, AdminRights: tg.ChatAdminRights{EditMessages: true}}
	if !channelCanPinMessages(editAdminChan) {
		t.Fatal("broadcast channel admin with EditMessages should have CanPinMessages=true")
	}
	postAdminChan := &tg.Channel{ID: 506, Broadcast: true, AdminRights: tg.ChatAdminRights{PostMessages: true}}
	if !channelCanPinMessages(postAdminChan) {
		t.Fatal("broadcast channel admin with PostMessages should have CanPinMessages=true")
	}

	// 5. Basic group: DefaultBannedRights.PinMessages=true -> false; Creator -> true.
	if chatCanPinMessages(&tg.Chat{ID: 801, DefaultBannedRights: tg.ChatBannedRights{PinMessages: true}}) {
		t.Fatal("restricted basic group member should have CanPinMessages=false")
	}
	if !chatCanPinMessages(&tg.Chat{ID: 802, Creator: true, DefaultBannedRights: tg.ChatBannedRights{PinMessages: true}}) {
		t.Fatal("basic group creator should have CanPinMessages=true")
	}

	// 6. Private DM -> ALWAYS CanPinMessages=true (both dialog & ConversationToModelSession).
	dmPeer, _ := tgid.FromUser(10001)
	dmConv := buildConversationFromDialog(&tg.Dialog{Peer: &tg.PeerUser{UserID: 10001}}, dmPeer, tg.Entities{
		Users: map[int64]*tg.User{10001: {ID: 10001, FirstName: "Bob"}},
	}, &pinnedOrder)
	if !dmConv.CanPinMessages {
		t.Fatal("private DM should have CanPinMessages=true")
	}
	dmSess := mapper.ConversationToModelSession(dmConv)
	if !strings.Contains(string(dmSess.Payload), `"canPinMessages":true`) {
		t.Fatalf("DM session payload missing canPinMessages:true: %s", string(dmSess.Payload))
	}

	// 7. FetchPeerProfile exposes CanPinMessages accurately for restricted supergroup vs admin supergroup.
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "m8-profile.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 501, AccessHash: 9501})
	_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{PeerKind: "channel", TGID: 502, AccessHash: 9502})

	eng := NewEngineWithInvoker(v2MockInvoker{fn: func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
		req, ok := input.(*tg.ChannelsGetFullChannelRequest)
		if !ok {
			return errors.New("unexpected rpc")
		}
		ic := req.Channel.(*tg.InputChannel)
		ch := restrictedSG
		if ic.ChannelID == 502 {
			ch = adminSG
		}
		return encodeIntoDecoder(&tg.MessagesChatFull{
			FullChat: &tg.ChannelFull{ID: ch.ID, ChatPhoto: &tg.PhotoEmpty{}},
			Chats:    []tg.ChatClass{ch},
		}, output)
	}}, st, &UserProfile{ID: 42}, zerolog.Nop())

	resRestricted, err := eng.FetchPeerProfile(ctx, sgPeer)
	if err != nil || !resRestricted.CanPost || resRestricted.CanPinMessages || resRestricted.Conversation.CanPinMessages {
		t.Fatalf("FetchPeerProfile(restricted SG) = (%+v, %v)", resRestricted, err)
	}
	resAdmin, err := eng.FetchPeerProfile(ctx, adminPeer)
	if err != nil || !resAdmin.CanPinMessages || !resAdmin.Conversation.CanPinMessages {
		t.Fatalf("FetchPeerProfile(admin SG) = (%+v, %v)", resAdmin, err)
	}
}
