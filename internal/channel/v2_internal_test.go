package channel

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

type stubJoinBackend struct {
	mtproto.UserBackend
	tracked atomic.Int32
	fetched atomic.Int32
}

func (b *stubJoinBackend) SetCallbacks(mtproto.UpdateCallbacks) {}
func (b *stubJoinBackend) Start(context.Context) error          { return nil }
func (b *stubJoinBackend) Wait(ctx context.Context) error       { <-ctx.Done(); return nil }
func (b *stubJoinBackend) Close() error                         { return nil }
func (b *stubJoinBackend) Self() *mtproto.UserProfile {
	return &mtproto.UserProfile{ID: 42, FirstName: "Alice"}
}
func (b *stubJoinBackend) State() mtproto.BackendState {
	return mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5}
}
func (b *stubJoinBackend) MediaFetchers() (media.SourceFetcher, media.StreamFetcher) { return nil, nil }
func (b *stubJoinBackend) TrackChannel(_ context.Context, _ tgid.Peer) error {
	b.tracked.Add(1)
	return nil
}
func (b *stubJoinBackend) FetchHistory(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
	b.fetched.Add(1)
	return mtproto.HistoryPage{Exhausted: true}, nil
}
func (b *stubJoinBackend) SyncDialogs(context.Context, int) (mtproto.DialogsResult, error) {
	return mtproto.DialogsResult{}, nil
}
func (b *stubJoinBackend) SyncContacts(context.Context) (mtproto.ContactsResult, error) {
	return mtproto.ContactsResult{}, nil
}
func (b *stubJoinBackend) SyncFolders(context.Context) ([]store.FolderRecord, error) { return nil, nil }
func (b *stubJoinBackend) SyncForumTopics(context.Context, tgid.Peer, int) ([]store.TopicRecord, bool, error) {
	return nil, true, nil
}
func (b *stubJoinBackend) FetchGroupMembers(context.Context, tgid.Peer) (mtproto.GroupMembersResult, error) {
	return mtproto.GroupMembersResult{}, nil
}
func (b *stubJoinBackend) FetchGroupMembersPage(context.Context, tgid.Peer, string, string, int, int) (mtproto.GroupMembersPageResult, error) {
	return mtproto.GroupMembersPageResult{}, nil
}
func (b *stubJoinBackend) FetchPeerProfile(context.Context, tgid.Peer) (mtproto.PeerProfileResult, error) {
	return mtproto.PeerProfileResult{}, nil
}
func (b *stubJoinBackend) FetchCommonChats(context.Context, int64, int64, int) (mtproto.CommonChatsResult, error) {
	return mtproto.CommonChatsResult{}, nil
}
func (b *stubJoinBackend) FetchOnlineCount(context.Context, tgid.Peer) (int, error) {
	return 0, nil
}
func (b *stubJoinBackend) FetchBoostsStatus(context.Context, tgid.Peer) (mtproto.BoostsStatusResult, error) {
	return mtproto.BoostsStatusResult{}, nil
}
func (b *stubJoinBackend) FetchPinnedMessages(context.Context, tgid.Peer, string, bool, int) (mtproto.PinnedMessagesResult, error) {
	return mtproto.PinnedMessagesResult{}, nil
}
func (b *stubJoinBackend) FetchBotCommands(context.Context, tgid.Peer) ([]contract.BotCommand, error) {
	return nil, nil
}
func (b *stubJoinBackend) FetchMessagesByIDs(context.Context, tgid.Peer, []int64) (mtproto.FetchMessagesResult, error) {
	return mtproto.FetchMessagesResult{}, nil
}
func (b *stubJoinBackend) FetchContextMessages(context.Context, tgid.Peer, string, int64, string, int) (mtproto.ContextMessagesResult, error) {
	return mtproto.ContextMessagesResult{}, nil
}
func (b *stubJoinBackend) FetchPostComments(context.Context, string, int64, int64, int64, int) (mtproto.PostCommentsResult, error) {
	return mtproto.PostCommentsResult{}, nil
}
func (b *stubJoinBackend) ResolveUserAccessHashFromMessage(context.Context, int64, tgid.Peer, int64) (*store.UserRecord, error) {
	return nil, nil
}
func (b *stubJoinBackend) SendText(context.Context, mtproto.SendTextRequest) (*mapper.MappedMessage, error) {
	return nil, nil
}
func (b *stubJoinBackend) SendMedia(context.Context, mtproto.SendMediaRequest) (*mapper.MappedMessage, error) {
	return nil, nil
}
func (b *stubJoinBackend) SendAlbum(context.Context, mtproto.SendAlbumRequest) ([]*mapper.MappedMessage, error) {
	return nil, nil
}
func (b *stubJoinBackend) EditMessage(context.Context, tgid.Peer, int64, string, string, bool) (*mapper.MappedMessage, error) {
	return nil, nil
}
func (b *stubJoinBackend) DeleteMessages(context.Context, tgid.Peer, []int64, bool) error { return nil }
func (b *stubJoinBackend) SendReaction(context.Context, tgid.Peer, int64, string, int64, bool) error {
	return nil
}
func (b *stubJoinBackend) VotePoll(context.Context, string, int64, []string) (*mapper.PollPayload, error) {
	return nil, nil
}
func (b *stubJoinBackend) ClickCallback(context.Context, tgid.Peer, int64, []byte) (mtproto.CallbackResult, error) {
	return mtproto.CallbackResult{}, nil
}
func (b *stubJoinBackend) MarkRead(context.Context, tgid.Peer, int64) error { return nil }
func (b *stubJoinBackend) MarkTopicRead(context.Context, tgid.Peer, int, int64) error {
	return nil
}
func (b *stubJoinBackend) ResolvePeer(context.Context, string) (mtproto.ResolvedPeerResult, error) {
	return mtproto.ResolvedPeerResult{}, nil
}
func (b *stubJoinBackend) SetNotifySettings(context.Context, tgid.Peer, bool, int64) error {
	return nil
}
func (b *stubJoinBackend) AddContact(context.Context, int64, string, string, string) (*store.UserRecord, error) {
	return nil, nil
}
func (b *stubJoinBackend) DeleteContacts(context.Context, []int64) error               { return nil }
func (b *stubJoinBackend) SetPeerBlocked(context.Context, tgid.Peer, bool, bool) error { return nil }
func (b *stubJoinBackend) InviteGroupUsers(context.Context, tgid.Peer, []int64) (mtproto.GroupInviteResult, error) {
	return mtproto.GroupInviteResult{}, nil
}
func (b *stubJoinBackend) LeaveSession(context.Context, tgid.Peer) error { return nil }
func (b *stubJoinBackend) JoinChannel(context.Context, tgid.Peer) (mtproto.JoinChannelResult, error) {
	return mtproto.JoinChannelResult{}, nil
}
func (b *stubJoinBackend) ReportPeer(context.Context, tgid.Peer, string, string) error { return nil }
func (b *stubJoinBackend) ReportMessages(context.Context, tgid.Peer, []int64, []byte, string) (mtproto.MessageReportResult, error) {
	return mtproto.MessageReportResult{}, nil
}
func (b *stubJoinBackend) ForwardMessages(context.Context, tgid.Peer, tgid.Peer, string, []int64) (int, error) {
	return 0, nil
}
func (b *stubJoinBackend) UpdatePinnedMessage(context.Context, tgid.Peer, int64, bool, bool) error {
	return nil
}
func (b *stubJoinBackend) ShareContact(context.Context, tgid.Peer, string, string, string, string) error {
	return nil
}
func (b *stubJoinBackend) FetchSharedCounts(context.Context, tgid.Peer, string) (mtproto.SharedCountsResult, error) {
	return mtproto.SharedCountsResult{}, nil
}
func (b *stubJoinBackend) SearchMessagesPage(context.Context, mtproto.MessagesSearchPageRequest) (mtproto.MessagesSearchPageResult, error) {
	return mtproto.MessagesSearchPageResult{}, nil
}
func (b *stubJoinBackend) SearchPublicPeers(context.Context, string, int) (mtproto.PublicPeersResult, error) {
	return mtproto.PublicPeersResult{}, nil
}
func (b *stubJoinBackend) FetchPeerDialogReadState(context.Context, tgid.Peer) (mtproto.PeerDialogReadState, error) {
	return mtproto.PeerDialogReadState{}, nil
}
func (b *stubJoinBackend) FetchForumTopicsByID(context.Context, tgid.Peer, []int) ([]mtproto.ForumTopicReadState, error) {
	return nil, nil
}
func (b *stubJoinBackend) TranscribeAudio(context.Context, tgid.Peer, int64) (contract.TranscribeResult, error) {
	return contract.TranscribeResult{}, nil
}

func TestTransitionToJoinedSetsHeadDirtyTracksChannelAndBumpsSeq(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	mgr, err := media.NewManager(media.Options{ServiceCtx: ctx, Store: st, MediaDir: filepath.Join(t.TempDir(), "media")})
	if err != nil {
		t.Fatalf("media.NewManager: %v", err)
	}
	be := &stubJoinBackend{}
	svc, err := NewUserService(UserServiceOptions{
		AccountID:  "user:42",
		BoundTGID:  42,
		MorningURL: "http://127.0.0.1:1",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    be,
		Logger:     zerolog.Nop(),
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	t.Cleanup(svc.StopBackground)
	svc.mu.Lock()
	svc.connectionState = contract.ConnectionStateConnected
	svc.mu.Unlock()

	// Seed a preview channel with existing local history up to msg 50 (R2-4(b)).
	if _, err := st.UpsertConversation(ctx, store.ConversationRecord{
		SessionID:  "-1000000000777",
		ChatType:   contract.ChatTypeChannel,
		TGID:       777,
		Title:      "Public Feed",
		Membership: contract.MembershipPreview,
		LastMsgID:  50,
	}); err != nil {
		t.Fatalf("seed preview: %v", err)
	}
	if _, _, err := st.UpsertMessage(ctx, store.MessageRecord{
		SessionID: "-1000000000777", MsgID: 50, IsChannelBox: true, TimestampMS: 5000, MsgType: "text", Visible: true, Content: "preview msg",
	}); err != nil {
		t.Fatalf("seed preview msg: %v", err)
	}
	_ = st.EnsureThreadInitialized(ctx, "-1000000000777", 0, true)
	_ = st.RemoveHole(ctx, "-1000000000777", 0, 10, store.MaxHistoryMsgID, true)
	seqBefore, _ := st.DirectorySeq(ctx)

	joined, err := svc.transitionToJoined(ctx, "-1000000000777")
	if err != nil {
		t.Fatalf("transitionToJoined: %v", err)
	}
	if joined.Membership != contract.MembershipJoined {
		t.Fatalf("membership = %q, want joined", joined.Membership)
	}
	// R2-4(b): transition non-joined -> joined inserts tail hole [51, MaxHistoryMsgID]!
	holes, err := st.ListHoles(ctx, "-1000000000777", 0)
	if err != nil {
		t.Fatalf("ListHoles: %v", err)
	}
	foundTail := false
	for _, h := range holes {
		if h.LowerID == 51 && h.UpperID == store.MaxHistoryMsgID {
			foundTail = true
		}
	}
	if !foundTail {
		t.Fatalf("R2-4(b) expected tail hole [51, MaxHistoryMsgID], got %+v", holes)
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore+1 {
		t.Fatalf("directory_seq = %d -> %d, want +1", seqBefore, seqAfter)
	}
	if be.tracked.Load() != 1 {
		t.Fatalf("expected TrackChannel called once, got %d", be.tracked.Load())
	}
}

func TestReviewM11MergeDirectoryUserBlocksMinUsernames(t *testing.T) {
	base := store.UserRecord{
		UserID:    "30001",
		IsContact: true,
		FirstName: "Current",
		Username:  "current",
		Usernames: nil,
	}
	minStub := store.UserRecord{
		UserID:    "30001",
		Min:       true,
		FirstName: "Current",
		Username:  "stub",
		Usernames: []string{"stub"},
	}
	merged := mergeDirectoryUser(base, minStub, false)
	if len(merged.Usernames) != 0 || merged.Username != "current" {
		t.Fatalf("M11 violation in mergeDirectoryUser(existing, min): username=%q usernames=%v", merged.Username, merged.Usernames)
	}
	mergedNew := mergeDirectoryUser(store.UserRecord{}, minStub, false)
	if len(mergedNew.Usernames) != 0 {
		t.Fatalf("M11 violation in mergeDirectoryUser(empty, min): usernames=%v, want empty", mergedNew.Usernames)
	}
	full := store.UserRecord{
		UserID:    "30001",
		Min:       false,
		Username:  "current",
		Usernames: []string{"current", "frag_verified"},
	}
	mergedFull := mergeDirectoryUser(merged, full, false)
	if len(mergedFull.Usernames) != 2 || mergedFull.Usernames[1] != "frag_verified" {
		t.Fatalf("mergeDirectoryUser(full) = %+v", mergedFull)
	}
}
