package channel_test

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	channelhttp "github.com/vibeidle/morning/pkg/channel/http"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"
	"github.com/vibeidle/morning/pkg/tunnel"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

func markThreadCovered(t *testing.T, st *store.Store, sessionID string, threadID, oldest, head int64, exhausted bool) {
	t.Helper()
	ctx := context.Background()
	if err := st.EnsureThreadInitialized(ctx, sessionID, threadID, true); err != nil {
		t.Fatalf("EnsureThreadInitialized(%s, %d): %v", sessionID, threadID, err)
	}
	lower := oldest
	if exhausted || lower < 1 {
		lower = 1
	}
	if err := st.RemoveHole(ctx, sessionID, threadID, lower, store.MaxHistoryMsgID, true); err != nil {
		t.Fatalf("RemoveHole(%s, %d, %d, Max): %v", sessionID, threadID, lower, err)
	}
	_ = head
}

type fakeUserBackend struct {
	mu       sync.RWMutex
	cb       mtproto.UpdateCallbacks
	self     mtproto.UserProfile
	state    mtproto.BackendState
	dialogs  mtproto.DialogsResult
	contacts mtproto.ContactsResult
	folders  []store.FolderRecord
	topics   []store.TopicRecord
	history  []*mapper.MappedMessage
	members  map[string]mtproto.GroupMembersResult
	botCmds  map[string][]contract.BotCommand

	markedReadSession      string
	markedReadMaxID        int64
	markedTopicReadSession string
	markedTopicReadTopID   int
	markedTopicReadMaxID   int64

	// Observability & custom hooks for M2/M7/M8/M9/M10/M11/M12/M14/M15/M17 tests.
	deleteCalls                        atomic.Int32
	editCalls                          atomic.Int32
	syncDialogsCalls                   atomic.Int32
	syncContactsCalls                  atomic.Int32
	syncFoldersCalls                   atomic.Int32
	syncTopicsCalls                    atomic.Int32
	fetchGroupMembersCalls             atomic.Int32
	fetchPeerDialogCalls               atomic.Int32
	fetchForumTopicsByIDCalls          atomic.Int32
	markReadCalls                      atomic.Int32
	markTopicReadCalls                 atomic.Int32
	fetchHistoryCalls                  atomic.Int32
	fetchBotCommandsCalls              atomic.Int32
	lastHistoryInteractive             atomic.Bool
	lastContactsInteractive            atomic.Bool
	lastEditParseMode                  string
	syncContactsErr                    error
	fetchGroupMembersErr               error
	fetchGroupMembersFn                func(ctx context.Context, peer tgid.Peer) (mtproto.GroupMembersResult, error)
	fetchBotCommandsFn                 func(ctx context.Context, peer tgid.Peer) ([]contract.BotCommand, error)
	fetchPeerDialogReadStateFn         func(ctx context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error)
	fetchForumTopicsByIDFn             func(ctx context.Context, peer tgid.Peer, topicIDs []int) ([]mtproto.ForumTopicReadState, error)
	fetchHistoryFn                     func(ctx context.Context, peer tgid.Peer, subsessionID string, offsetID int, limit int) (mtproto.HistoryPage, error)
	fetchMessagesByIDsFn               func(ctx context.Context, peer tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error)
	fetchContextMessagesFn             func(ctx context.Context, peer tgid.Peer, subsessionID string, anchorMsgID int64, direction string, limit int) (mtproto.ContextMessagesResult, error)
	resolveUserAccessHashFromMessageFn func(ctx context.Context, targetUserID int64, sourcePeer tgid.Peer, sourceMsgID int64) (*store.UserRecord, error)
	trackChannelFn                     func(ctx context.Context, peer tgid.Peer) error
	sendTextFn                         func(ctx context.Context, req mtproto.SendTextRequest) (*mapper.MappedMessage, error)
	editMessageFn                      func(ctx context.Context, peer tgid.Peer, msgID int64, text, parseMode string, disableLinkPreview bool) (*mapper.MappedMessage, error)
	fetchPostCommentsFn                func(ctx context.Context, channelSessionID string, postMsgID int64, beforeID int64, afterID int64, limit int) (mtproto.PostCommentsResult, error)
	fetchPeerProfileFn                 func(ctx context.Context, peer tgid.Peer) (mtproto.PeerProfileResult, error)
	fetchGroupMembersPageFn            func(ctx context.Context, peer tgid.Peer, filter, query string, offset, limit int) (mtproto.GroupMembersPageResult, error)
	fetchCommonChatsFn                 func(ctx context.Context, userID int64, maxID int64, limit int) (mtproto.CommonChatsResult, error)
	fetchOnlineCountFn                 func(ctx context.Context, peer tgid.Peer) (int, error)
	fetchBoostsStatusFn                func(ctx context.Context, peer tgid.Peer) (mtproto.BoostsStatusResult, error)
	fetchPinnedMessagesFn              func(ctx context.Context, peer tgid.Peer, subsessionID string, isForum bool, limit int) (mtproto.PinnedMessagesResult, error)
	syncForumTopicsFn                  func(ctx context.Context, peer tgid.Peer, limit int) ([]store.TopicRecord, bool, error)
	markReadFn                         func(ctx context.Context, peer tgid.Peer, maxMsgID int64) error
	markTopicReadFn                    func(ctx context.Context, peer tgid.Peer, topMsgID int, maxID int64) error
	votePollFn                         func(ctx context.Context, sessionID string, msgID int64, optionIDs []string) (*mapper.PollPayload, error)
	setNotifySettingsFn                func(ctx context.Context, peer tgid.Peer, muted bool, muteUntil int64) error
	addContactFn                       func(ctx context.Context, userID int64, firstName, lastName, phone string) (*store.UserRecord, error)
	deleteContactsFn                   func(ctx context.Context, userIDs []int64) error
	setPeerBlockedFn                   func(ctx context.Context, peer tgid.Peer, blocked bool, restartBot bool) error
	inviteGroupUsersFn                 func(ctx context.Context, peer tgid.Peer, userIDs []int64) (mtproto.GroupInviteResult, error)
	leaveSessionFn                     func(ctx context.Context, peer tgid.Peer) error
	joinChannelFn                      func(ctx context.Context, peer tgid.Peer) (mtproto.JoinChannelResult, error)
	reportPeerFn                       func(ctx context.Context, peer tgid.Peer, reason string, message string) error
	reportMessagesFn                   func(ctx context.Context, peer tgid.Peer, msgIDs []int64, option []byte, message string) (mtproto.MessageReportResult, error)
	forwardMessagesFn                  func(ctx context.Context, fromPeer, toPeer tgid.Peer, toSubsessionID string, msgIDs []int64) (int, error)
	updatePinnedMessageFn              func(ctx context.Context, peer tgid.Peer, msgID int64, unpin, silent bool) error
	shareContactFn                     func(ctx context.Context, toPeer tgid.Peer, toSubsessionID string, phone, firstName, lastName string) error
	fetchSharedCountsFn                func(ctx context.Context, peer tgid.Peer, subsessionID string) (mtproto.SharedCountsResult, error)
	searchMessagesPageFn               func(ctx context.Context, req mtproto.MessagesSearchPageRequest) (mtproto.MessagesSearchPageResult, error)
	searchPublicPeersFn                func(ctx context.Context, query string, limit int) (mtproto.PublicPeersResult, error)
	transcribeAudioFn                  func(ctx context.Context, peer tgid.Peer, msgID int64) (contract.TranscribeResult, error)
	waitFn                             func(ctx context.Context) error
}

func (f *fakeUserBackend) SetCallbacks(cb mtproto.UpdateCallbacks) {
	f.mu.Lock()
	f.cb = cb
	f.mu.Unlock()
}
func (f *fakeUserBackend) Start(_ context.Context) error {
	f.mu.RLock()
	cb := f.cb.OnStateChanged
	st := f.state
	f.mu.RUnlock()
	if cb != nil {
		cb(st)
	}
	return nil
}
func (f *fakeUserBackend) Wait(ctx context.Context) error {
	if f.waitFn != nil {
		return f.waitFn(ctx)
	}
	<-ctx.Done()
	return nil
}
func (f *fakeUserBackend) Close() error               { return nil }
func (f *fakeUserBackend) Self() *mtproto.UserProfile { cp := f.self; return &cp }
func (f *fakeUserBackend) State() mtproto.BackendState {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.state
}
func (f *fakeUserBackend) MediaFetchers() (media.SourceFetcher, media.StreamFetcher) { return nil, nil }
func (f *fakeUserBackend) SyncDialogs(_ context.Context, _ int) (mtproto.DialogsResult, error) {
	f.syncDialogsCalls.Add(1)
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.dialogs, nil
}
func (f *fakeUserBackend) SyncContacts(ctx context.Context) (mtproto.ContactsResult, error) {
	f.syncContactsCalls.Add(1)
	f.lastContactsInteractive.Store(mtproto.IsInteractive(ctx))
	f.mu.RLock()
	err := f.syncContactsErr
	res := f.contacts
	f.mu.RUnlock()
	if err != nil {
		return mtproto.ContactsResult{}, err
	}
	return res, nil
}
func (f *fakeUserBackend) SyncFolders(_ context.Context) ([]store.FolderRecord, error) {
	f.syncFoldersCalls.Add(1)
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.folders, nil
}
func (f *fakeUserBackend) SyncForumTopics(ctx context.Context, peer tgid.Peer, limit int) ([]store.TopicRecord, bool, error) {
	f.syncTopicsCalls.Add(1)
	if f.syncForumTopicsFn != nil {
		return f.syncForumTopicsFn(ctx, peer, limit)
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.topics, true, nil
}
func (f *fakeUserBackend) FetchHistory(ctx context.Context, peer tgid.Peer, subsessionID string, offsetID int, limit int) (mtproto.HistoryPage, error) {
	f.fetchHistoryCalls.Add(1)
	f.lastHistoryInteractive.Store(mtproto.IsInteractive(ctx))
	if f.fetchHistoryFn != nil {
		return f.fetchHistoryFn(ctx, peer, subsessionID, offsetID, limit)
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return mtproto.HistoryPage{Messages: f.history, Exhausted: true, NextID: 50}, nil
}
func (f *fakeUserBackend) FetchMessagesByIDs(ctx context.Context, peer tgid.Peer, msgIDs []int64) (mtproto.FetchMessagesResult, error) {
	if f.fetchMessagesByIDsFn != nil {
		return f.fetchMessagesByIDsFn(ctx, peer, msgIDs)
	}
	return mtproto.FetchMessagesResult{Messages: map[int64]*mapper.MappedMessage{}, MissingIDs: msgIDs}, nil
}
func (f *fakeUserBackend) FetchContextMessages(ctx context.Context, peer tgid.Peer, subsessionID string, anchorMsgID int64, direction string, limit int) (mtproto.ContextMessagesResult, error) {
	if f.fetchContextMessagesFn != nil {
		return f.fetchContextMessagesFn(ctx, peer, subsessionID, anchorMsgID, direction, limit)
	}
	return mtproto.ContextMessagesResult{Exhausted: true}, nil
}
func (f *fakeUserBackend) ResolveUserAccessHashFromMessage(ctx context.Context, targetUserID int64, sourcePeer tgid.Peer, sourceMsgID int64) (*store.UserRecord, error) {
	if f.resolveUserAccessHashFromMessageFn != nil {
		return f.resolveUserAccessHashFromMessageFn(ctx, targetUserID, sourcePeer, sourceMsgID)
	}
	return nil, errors.New("no resolveUserAccessHashFromMessageFn configured")
}
func (f *fakeUserBackend) TrackChannel(ctx context.Context, peer tgid.Peer) error {
	if f.trackChannelFn != nil {
		return f.trackChannelFn(ctx, peer)
	}
	return nil
}
func (f *fakeUserBackend) FetchPostComments(ctx context.Context, channelSessionID string, postMsgID int64, beforeID int64, afterID int64, limit int) (mtproto.PostCommentsResult, error) {
	if f.fetchPostCommentsFn != nil {
		return f.fetchPostCommentsFn(ctx, channelSessionID, postMsgID, beforeID, afterID, limit)
	}
	return mtproto.PostCommentsResult{}, errors.New("no post comments configured")
}
func (f *fakeUserBackend) FetchGroupMembers(ctx context.Context, peer tgid.Peer) (mtproto.GroupMembersResult, error) {
	f.fetchGroupMembersCalls.Add(1)
	f.mu.RLock()
	fn := f.fetchGroupMembersFn
	err := f.fetchGroupMembersErr
	res := f.members[peer.SessionID()]
	f.mu.RUnlock()
	if fn != nil {
		return fn(ctx, peer)
	}
	if err != nil {
		return mtproto.GroupMembersResult{}, err
	}
	return res, nil
}
func (f *fakeUserBackend) FetchGroupMembersPage(ctx context.Context, peer tgid.Peer, filter, query string, offset, limit int) (mtproto.GroupMembersPageResult, error) {
	if f.fetchGroupMembersPageFn != nil {
		return f.fetchGroupMembersPageFn(ctx, peer, filter, query, offset, limit)
	}
	return mtproto.GroupMembersPageResult{Members: []contract.GroupMemberItem{}}, nil
}
func (f *fakeUserBackend) FetchPeerProfile(ctx context.Context, peer tgid.Peer) (mtproto.PeerProfileResult, error) {
	if f.fetchPeerProfileFn != nil {
		return f.fetchPeerProfileFn(ctx, peer)
	}
	return mtproto.PeerProfileResult{}, errors.New("no fetchPeerProfileFn configured")
}
func (f *fakeUserBackend) FetchCommonChats(ctx context.Context, userID int64, maxID int64, limit int) (mtproto.CommonChatsResult, error) {
	if f.fetchCommonChatsFn != nil {
		return f.fetchCommonChatsFn(ctx, userID, maxID, limit)
	}
	return mtproto.CommonChatsResult{Groups: []contract.CommonGroupItem{}}, nil
}
func (f *fakeUserBackend) FetchOnlineCount(ctx context.Context, peer tgid.Peer) (int, error) {
	if f.fetchOnlineCountFn != nil {
		return f.fetchOnlineCountFn(ctx, peer)
	}
	return 0, nil
}
func (f *fakeUserBackend) FetchBoostsStatus(ctx context.Context, peer tgid.Peer) (mtproto.BoostsStatusResult, error) {
	if f.fetchBoostsStatusFn != nil {
		return f.fetchBoostsStatusFn(ctx, peer)
	}
	return mtproto.BoostsStatusResult{}, nil
}
func (f *fakeUserBackend) FetchPinnedMessages(ctx context.Context, peer tgid.Peer, subsessionID string, isForum bool, limit int) (mtproto.PinnedMessagesResult, error) {
	if f.fetchPinnedMessagesFn != nil {
		return f.fetchPinnedMessagesFn(ctx, peer, subsessionID, isForum, limit)
	}
	return mtproto.PinnedMessagesResult{Items: []contract.PinnedMessageSummary{}}, nil
}
func (f *fakeUserBackend) FetchBotCommands(ctx context.Context, peer tgid.Peer) ([]contract.BotCommand, error) {
	f.fetchBotCommandsCalls.Add(1)
	if f.fetchBotCommandsFn != nil {
		return f.fetchBotCommandsFn(ctx, peer)
	}
	f.mu.RLock()
	cmds := f.botCmds[peer.SessionID()]
	f.mu.RUnlock()
	return cmds, nil
}
func (f *fakeUserBackend) SendText(ctx context.Context, req mtproto.SendTextRequest) (*mapper.MappedMessage, error) {
	if f.sendTextFn != nil {
		return f.sendTextFn(ctx, req)
	}
	chatType := contract.ChatTypePrivate
	isChannel := false
	if req.Peer.Kind == tgid.KindChannel {
		chatType = contract.ChatTypeSupergroup
		isChannel = true
	}
	rec := store.MessageRecord{
		SessionID:    req.Peer.SessionID(),
		SubsessionID: req.SubsessionID,
		MsgID:        700,
		IsChannelBox: isChannel,
		SenderID:     "987654321",
		SenderName:   "Alice",
		IsSelf:       true,
		TimestampMS:  time.Now().UnixMilli(),
		MsgType:      model.MessageTypeText,
		Visible:      true,
		Content:      req.Text,
		TextBytes:    len(req.Text),
		ReplyToMsgID: req.ReplyToMsgID,
	}
	if req.Quote != nil && req.Quote.Text != "" {
		rec.ReplyToIsQuote = true
		rec.QuoteText = req.Quote.Text
		rec.ReplyToQuoteOffset = req.Quote.Offset
	}
	return &mapper.MappedMessage{
		Peer:     req.Peer,
		ChatType: chatType,
		Conversation: store.ConversationRecord{
			SessionID:      req.Peer.SessionID(),
			ChatType:       chatType,
			TGID:           req.Peer.PlainID,
			Title:          "Bob",
			LastMsgPreview: "Alice: " + req.Text,
		},
		Message: rec,
	}, nil
}
func (f *fakeUserBackend) SendMedia(ctx context.Context, req mtproto.SendMediaRequest) (*mapper.MappedMessage, error) {
	return f.SendText(ctx, mtproto.SendTextRequest{Peer: req.Peer, Text: req.Caption})
}
func (f *fakeUserBackend) SendAlbum(ctx context.Context, req mtproto.SendAlbumRequest) ([]*mapper.MappedMessage, error) {
	m1, _ := f.SendText(ctx, mtproto.SendTextRequest{Peer: req.Peer, Text: req.Caption})
	m2, _ := f.SendText(ctx, mtproto.SendTextRequest{Peer: req.Peer, Text: ""})
	m2.Message.MsgID = 701
	return []*mapper.MappedMessage{m1, m2}, nil
}
func (f *fakeUserBackend) EditMessage(ctx context.Context, peer tgid.Peer, msgID int64, text, parseMode string, disableLinkPreview bool) (*mapper.MappedMessage, error) {
	f.editCalls.Add(1)
	f.mu.Lock()
	f.lastEditParseMode = parseMode
	fn := f.editMessageFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, peer, msgID, text, parseMode, disableLinkPreview)
	}
	plain, _, err := mtproto.ParseFormattedText(text, parseMode)
	if err != nil {
		return nil, err
	}
	m, _ := f.SendText(ctx, mtproto.SendTextRequest{Peer: peer, Text: plain})
	m.Message.MsgID = msgID
	return m, nil
}
func (f *fakeUserBackend) DeleteMessages(_ context.Context, _ tgid.Peer, _ []int64, _ bool) error {
	f.deleteCalls.Add(1)
	return nil
}
func (f *fakeUserBackend) SendReaction(_ context.Context, _ tgid.Peer, _ int64, _ string, _ int64, _ bool) error {
	return nil
}
func (f *fakeUserBackend) VotePoll(ctx context.Context, sessionID string, msgID int64, optionIDs []string) (*mapper.PollPayload, error) {
	if f.votePollFn != nil {
		return f.votePollFn(ctx, sessionID, msgID, optionIDs)
	}
	return nil, errors.New("no votePollFn configured")
}
func (f *fakeUserBackend) ClickCallback(_ context.Context, _ tgid.Peer, _ int64, data []byte) (mtproto.CallbackResult, error) {
	return mtproto.CallbackResult{Message: "ack:" + string(data), Alert: true}, nil
}
func (f *fakeUserBackend) FetchPeerDialogReadState(ctx context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
	f.fetchPeerDialogCalls.Add(1)
	if f.fetchPeerDialogReadStateFn != nil {
		return f.fetchPeerDialogReadStateFn(ctx, peer)
	}
	return mtproto.PeerDialogReadState{SessionID: peer.SessionID()}, nil
}
func (f *fakeUserBackend) FetchForumTopicsByID(ctx context.Context, peer tgid.Peer, topicIDs []int) ([]mtproto.ForumTopicReadState, error) {
	f.fetchForumTopicsByIDCalls.Add(1)
	if f.fetchForumTopicsByIDFn != nil {
		return f.fetchForumTopicsByIDFn(ctx, peer, topicIDs)
	}
	return nil, nil
}
func (f *fakeUserBackend) MarkRead(ctx context.Context, peer tgid.Peer, maxMsgID int64) error {
	f.markReadCalls.Add(1)
	f.mu.Lock()
	f.markedReadSession = peer.SessionID()
	f.markedReadMaxID = maxMsgID
	f.mu.Unlock()
	if f.markReadFn != nil {
		return f.markReadFn(ctx, peer, maxMsgID)
	}
	return nil
}
func (f *fakeUserBackend) MarkTopicRead(ctx context.Context, peer tgid.Peer, topMsgID int, maxID int64) error {
	f.markTopicReadCalls.Add(1)
	f.mu.Lock()
	f.markedTopicReadSession = peer.SessionID()
	f.markedTopicReadTopID = topMsgID
	f.markedTopicReadMaxID = maxID
	f.mu.Unlock()
	if f.markTopicReadFn != nil {
		return f.markTopicReadFn(ctx, peer, topMsgID, maxID)
	}
	return nil
}
func (f *fakeUserBackend) ResolvePeer(_ context.Context, query string) (mtproto.ResolvedPeerResult, error) {
	return mtproto.ResolvedPeerResult{
		SessionID: "10001",
		ChatType:  contract.ChatTypePrivate,
		Title:     "Bob",
		Username:  strings.TrimPrefix(query, "@"),
		ContactID: "10001",
	}, nil
}
func (f *fakeUserBackend) SetNotifySettings(ctx context.Context, peer tgid.Peer, muted bool, muteUntil int64) error {
	if f.setNotifySettingsFn != nil {
		return f.setNotifySettingsFn(ctx, peer, muted, muteUntil)
	}
	return nil
}
func (f *fakeUserBackend) AddContact(ctx context.Context, userID int64, firstName, lastName, phone string) (*store.UserRecord, error) {
	if f.addContactFn != nil {
		return f.addContactFn(ctx, userID, firstName, lastName, phone)
	}
	return nil, nil
}
func (f *fakeUserBackend) DeleteContacts(ctx context.Context, userIDs []int64) error {
	if f.deleteContactsFn != nil {
		return f.deleteContactsFn(ctx, userIDs)
	}
	return nil
}
func (f *fakeUserBackend) SetPeerBlocked(ctx context.Context, peer tgid.Peer, blocked bool, restartBot bool) error {
	if f.setPeerBlockedFn != nil {
		return f.setPeerBlockedFn(ctx, peer, blocked, restartBot)
	}
	return nil
}
func (f *fakeUserBackend) InviteGroupUsers(ctx context.Context, peer tgid.Peer, userIDs []int64) (mtproto.GroupInviteResult, error) {
	if f.inviteGroupUsersFn != nil {
		return f.inviteGroupUsersFn(ctx, peer, userIDs)
	}
	invited := make([]string, 0, len(userIDs))
	for _, uid := range userIDs {
		invited = append(invited, fmt.Sprintf("%d", uid))
	}
	return mtproto.GroupInviteResult{Invited: invited, Skipped: []mtproto.GroupInviteSkipped{}}, nil
}
func (f *fakeUserBackend) LeaveSession(ctx context.Context, peer tgid.Peer) error {
	if f.leaveSessionFn != nil {
		return f.leaveSessionFn(ctx, peer)
	}
	return nil
}
func (f *fakeUserBackend) JoinChannel(ctx context.Context, peer tgid.Peer) (mtproto.JoinChannelResult, error) {
	if f.joinChannelFn != nil {
		return f.joinChannelFn(ctx, peer)
	}
	return mtproto.JoinChannelResult{Status: "joined"}, nil
}
func (f *fakeUserBackend) ReportPeer(ctx context.Context, peer tgid.Peer, reason string, message string) error {
	if f.reportPeerFn != nil {
		return f.reportPeerFn(ctx, peer, reason, message)
	}
	return nil
}
func (f *fakeUserBackend) ReportMessages(ctx context.Context, peer tgid.Peer, msgIDs []int64, option []byte, message string) (mtproto.MessageReportResult, error) {
	if f.reportMessagesFn != nil {
		return f.reportMessagesFn(ctx, peer, msgIDs, option, message)
	}
	return mtproto.MessageReportResult{Status: "reported"}, nil
}
func (f *fakeUserBackend) ForwardMessages(ctx context.Context, fromPeer, toPeer tgid.Peer, toSubsessionID string, msgIDs []int64) (int, error) {
	if f.forwardMessagesFn != nil {
		return f.forwardMessagesFn(ctx, fromPeer, toPeer, toSubsessionID, msgIDs)
	}
	return len(msgIDs), nil
}
func (f *fakeUserBackend) UpdatePinnedMessage(ctx context.Context, peer tgid.Peer, msgID int64, unpin, silent bool) error {
	if f.updatePinnedMessageFn != nil {
		return f.updatePinnedMessageFn(ctx, peer, msgID, unpin, silent)
	}
	return nil
}
func (f *fakeUserBackend) ShareContact(ctx context.Context, toPeer tgid.Peer, toSubsessionID string, phone, firstName, lastName string) error {
	if f.shareContactFn != nil {
		return f.shareContactFn(ctx, toPeer, toSubsessionID, phone, firstName, lastName)
	}
	return nil
}
func (f *fakeUserBackend) FetchSharedCounts(ctx context.Context, peer tgid.Peer, subsessionID string) (mtproto.SharedCountsResult, error) {
	if f.fetchSharedCountsFn != nil {
		return f.fetchSharedCountsFn(ctx, peer, subsessionID)
	}
	counts := make(map[string]contract.SharedCountEntry, len(mtproto.SharedCountCategories))
	for _, k := range mtproto.SharedCountCategories {
		counts[k] = contract.SharedCountEntry{}
	}
	return mtproto.SharedCountsResult{Counts: counts}, nil
}
func (f *fakeUserBackend) SearchMessagesPage(ctx context.Context, req mtproto.MessagesSearchPageRequest) (mtproto.MessagesSearchPageResult, error) {
	if f.searchMessagesPageFn != nil {
		return f.searchMessagesPageFn(ctx, req)
	}
	return mtproto.MessagesSearchPageResult{Exact: true}, nil
}
func (f *fakeUserBackend) SearchPublicPeers(ctx context.Context, query string, limit int) (mtproto.PublicPeersResult, error) {
	if f.searchPublicPeersFn != nil {
		return f.searchPublicPeersFn(ctx, query, limit)
	}
	return mtproto.PublicPeersResult{Items: []contract.PublicPeerItem{}}, nil
}
func (f *fakeUserBackend) TranscribeAudio(ctx context.Context, peer tgid.Peer, msgID int64) (contract.TranscribeResult, error) {
	if f.transcribeAudioFn != nil {
		return f.transcribeAudioFn(ctx, peer, msgID)
	}
	return contract.TranscribeResult{Status: "done", Text: "fake transcript"}, nil
}

func callUserToolJSON(t *testing.T, h http.Handler, name string, args any) (int, []byte) {
	t.Helper()
	rawArgs, _ := json.Marshal(args)
	body, _ := json.Marshal(map[string]any{
		"callID":    id.NewTypeID("call"),
		"name":      name,
		"arguments": jsontext.Value(rawArgs),
		"stream":    false,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/call", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func callUserToolSSE(t *testing.T, h http.Handler, name string, args any) (int, string) {
	t.Helper()
	rawArgs, _ := json.Marshal(args)
	body, _ := json.Marshal(map[string]any{
		"callID":    id.NewTypeID("call"),
		"name":      name,
		"arguments": jsontext.Value(rawArgs),
		"stream":    true,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/call", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

func TestUserServiceTierT3AndWave2Tools(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	now := time.Date(2026, 12, 27, 10, 30, 0, 0, time.UTC)
	ts0 := now.Add(-2 * time.Hour).Truncate(time.Hour).Add(-time.Second).UnixMilli()
	ts1 := now.Add(-2 * time.Hour).Truncate(time.Hour).UnixMilli()
	ts2 := now.Add(-30 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self: mtproto.UserProfile{
			ID:          987654321,
			Username:    "alice",
			FirstName:   "Alice",
			PhoneMasked: "+86***1234",
			DCID:        5,
		},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true},
			},
		},
		folders: []store.FolderRecord{
			{FolderID: 2, Title: "Work", Emoticon: "💼", IncludeSessionIDs: []string{"10001", "-1001234567890"}},
		},
		topics: []store.TopicRecord{
			{SessionID: "-1001234567890", SubsessionID: "topic:50", AnchorMsgID: 50, Title: "Infra", UnreadCount: 2},
		},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob", CanPost: true, LastMsgID: 102, LastMsgTimeMS: ts2},
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng", IsForum: true, MemberCount: 2, CanPost: true, LastMsgID: 50, LastMsgTimeMS: ts1},
				{SessionID: "-1001999999999", ChatType: contract.ChatTypeChannel, TGID: 1999999999, Title: "News", MemberCount: 500, MembersPartial: true, LastMsgID: 10, LastMsgTimeMS: ts1},
			},
			Messages: []*mapper.MappedMessage{
				{
					Conversation: store.ConversationRecord{SessionID: "10001", LastMsgPreview: "Bob: older"},
					Message:      store.MessageRecord{SessionID: "10001", MsgID: 100, SenderID: "10001", SenderName: "Bob", TimestampMS: ts0, MsgType: model.MessageTypeText, Visible: true, Content: "before window", TextBytes: 13},
				},
				{
					Conversation: store.ConversationRecord{SessionID: "10001", LastMsgPreview: "Bob: hi"},
					Message:      store.MessageRecord{SessionID: "10001", MsgID: 101, SenderID: "10001", SenderName: "Bob", TimestampMS: ts1, MsgType: model.MessageTypeText, Visible: true, Content: "hello world", TextBytes: 11},
				},
				{
					Conversation: store.ConversationRecord{SessionID: "10001", LastMsgPreview: "Bob: update"},
					Message:      store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", SenderName: "Bob", TimestampMS: ts2, MsgType: model.MessageTypeText, Visible: true, Content: "second message", TextBytes: 14},
				},
			},
		},
		members: map[string]mtproto.GroupMembersResult{
			"-1001234567890": {
				TotalCount: 2,
				Complete:   true,
				Members: []store.GroupMemberRecord{
					{SessionID: "-1001234567890", UserID: "987654321", Role: "owner"},
					{SessionID: "-1001234567890", UserID: "10001", Role: "member"},
				},
			},
			"-1001999999999": {
				TotalCount: 500,
				Complete:   false,
			},
		},
		history: []*mapper.MappedMessage{
			{
				Conversation: store.ConversationRecord{SessionID: "10001"},
				Message:      store.MessageRecord{SessionID: "10001", MsgID: 50, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-5 * time.Hour).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "older history", TextBytes: 13},
			},
		},
	}

	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:987654321",
		BoundTGID:  987654321,
		MorningURL: "http://127.0.0.1:18080",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	if err := svc.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	h := svc.Service()

	// 1. sync.pull SSE stream: header, contacts, groups (with M7 complete vs partial), trailer, done.
	code, sseBody := callUserToolSSE(t, h, model.ToolSyncPull, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("sync.pull HTTP %d: %s", code, sseBody)
	}
	for _, want := range []string{"event: sync.header", "event: sync.contact", "event: sync.group", "event: sync.trailer", "event: done"} {
		if !strings.Contains(sseBody, want) {
			t.Fatalf("sync.pull missing %q in:\n%s", want, sseBody)
		}
	}
	// M7 (Wave 1b): Stage 2 FetchGroupMembers is deleted; sync.pull exports groups without eagerly scraping group rosters.
	if !strings.Contains(sseBody, `"groups":2`) || backend.fetchGroupMembersCalls.Load() != 0 {
		t.Fatalf("M7 violation: expected groups:2 and 0 FetchGroupMembers calls (got %d):\n%s", backend.fetchGroupMembersCalls.Load(), sseBody)
	}

	// 2. contact.get & group.get
	if code, body := callUserToolJSON(t, h, model.ToolContactGet, map[string]any{"contactID": "10001"}); code != http.StatusOK || !strings.Contains(string(body), `"Bob"`) {
		t.Fatalf("contact.get = (%d, %s)", code, body)
	}
	if code, body := callUserToolJSON(t, h, model.ToolGroupGet, map[string]any{"groupID": "-1001234567890"}); code != http.StatusOK || !strings.Contains(string(body), `"Eng"`) {
		t.Fatalf("group.get = (%d, %s)", code, body)
	}

	// 3. message.estimate within locally covered window [ts1, now]
	code, estBody := callUserToolJSON(t, h, model.ToolMessageEstimate, map[string]any{
		"sessionID": "10001",
		"g":         "hour",
		"start":     now.Add(-2 * time.Hour).Truncate(time.Hour).Format(time.RFC3339),
	})
	if code != http.StatusOK || !strings.Contains(string(estBody), `"messages":2`) || !strings.Contains(string(estBody), `"textBytes":25`) {
		t.Fatalf("message.estimate = (%d, %s)", code, estBody)
	}

	// 4. session.list with folderID filter
	code, listBody := callUserToolJSON(t, h, model.ToolSessionList, map[string]any{
		"filter": map[string]any{"folderID": 2},
		"limit":  10,
	})
	if code != http.StatusOK || !strings.Contains(string(listBody), `"10001"`) || strings.Contains(string(listBody), `"-1001999999999"`) {
		t.Fatalf("session.list(folderID=2) = (%d, %s)", code, listBody)
	}

	// 5. Wave 2: folder.list
	if code, body := callUserToolJSON(t, h, "folder.list", map[string]any{}); code != http.StatusOK || !strings.Contains(string(body), `"Work"`) {
		t.Fatalf("folder.list = (%d, %s)", code, body)
	}

	// 6. Wave 2: sync.conversation
	if code, body := callUserToolJSON(t, h, "sync.conversation", map[string]any{"sessionID": "10001", "maxPages": 2}); code != http.StatusOK || !strings.Contains(string(body), `"fetchedMessages":1`) || !strings.Contains(string(body), `"historyExhausted":true`) {
		t.Fatalf("sync.conversation = (%d, %s)", code, body)
	}

	// 7. Wave 2: callback.click
	if code, body := callUserToolJSON(t, h, "callback.click", map[string]any{"sessionID": "10001", "messageID": "102", "callbackData": "approve"}); code != http.StatusOK || !strings.Contains(string(body), `"ack:approve"`) {
		t.Fatalf("callback.click = (%d, %s)", code, body)
	}

	// 8. Wave 2: session.mark_read
	if code, body := callUserToolJSON(t, h, "session.mark_read", map[string]any{"sessionID": "10001", "maxMessageID": "102"}); code != http.StatusOK {
		t.Fatalf("session.mark_read = (%d, %s)", code, body)
	}
	if backend.markedReadSession != "10001" || backend.markedReadMaxID != 102 {
		t.Fatalf("mark_read did not reach backend: (%s, %d)", backend.markedReadSession, backend.markedReadMaxID)
	}

	// 9. Wave 2: peer.resolve
	if code, body := callUserToolJSON(t, h, "peer.resolve", map[string]any{"query": "@bob"}); code != http.StatusOK || !strings.Contains(string(body), `"sessionID":"10001"`) {
		t.Fatalf("peer.resolve = (%d, %s)", code, body)
	}
}

type stubUserUIProvider struct {
	fileID string
	body   string
}

func (s *stubUserUIProvider) Manifest() model.UIManifest {
	return model.UIManifest{
		BuiltinView: "conversation",
		UI: &model.CustomUI{
			Document: "media://" + s.fileID + ".html",
			SHA256:   strings.Repeat("0", 64),
			Bridge:   1,
			Header:   model.CustomUIHeaderView,
		},
	}
}

func (s *stubUserUIProvider) ServeFile(w http.ResponseWriter, _ *http.Request, fileID string) bool {
	if fileID != s.fileID {
		return false
	}
	w.Header().Set("Content-Type", "text/html")
	_, _ = w.Write([]byte(s.body))
	return true
}

func (s *stubUserUIProvider) ResolveFile(fileID string) (string, bool) {
	if fileID != s.fileID {
		return "", false
	}
	return "", true
}

func TestUserServiceR5GatingM3DeleteAndUIProviderBypassAuthExpired(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	uiFileID := id.NewTypeID("file")
	uiProv := &stubUserUIProvider{fileID: uiFileID, body: "<html>telegram-ui</html>"}

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}

	svc, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:987654321",
		BoundTGID:  987654321,
		MorningURL: "http://127.0.0.1:18080",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		UIProvider: uiProv,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	if err := svc.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	// Simulate incoming messages in both DM (is_channel_box=0) and supergroup (is_channel_box=1) with colliding msg_id=42.
	backend.mu.RLock()
	cb := backend.cb
	backend.mu.RUnlock()

	if err := cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob", LastMsgPreview: "Bob: dm42"},
		Message:      store.MessageRecord{SessionID: "10001", MsgID: 42, IsChannelBox: false, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-1 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "dm42"},
	}, false); err != nil {
		t.Fatalf("OnMessage DM: %v", err)
	}
	if err := cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng", LastMsgPreview: "Bob: ch42"},
		Message:      store.MessageRecord{SessionID: "-1001234567890", MsgID: 42, IsChannelBox: true, SenderID: "10001", SenderName: "Bob", TimestampMS: now.Add(-20 * time.Minute).UnixMilli(), MsgType: model.MessageTypeText, Visible: true, Content: "ch42"},
	}, false); err != nil {
		t.Fatalf("OnMessage Channel: %v", err)
	}

	// M3: non-channel delete of msg_id=42 deletes ONLY DM message, never channel message.
	if err := cb.OnDeleteNonChannel(ctx, []int64{42}); err != nil {
		t.Fatalf("OnDeleteNonChannel: %v", err)
	}
	if rec, ok, _ := st.GetMessage(ctx, "10001", 42); !ok || rec.Visible || !rec.IsDeleted {
		t.Fatalf("expected DM msg 42 deleted, got (%+v, %v)", rec, ok)
	}
	if rec, ok, _ := st.GetMessage(ctx, "-1001234567890", 42); !ok || !rec.Visible || rec.IsDeleted {
		t.Fatalf("expected channel msg 42 untouched, got (%+v, %v)", rec, ok)
	}

	// Transition to auth_expired -> write tool fails with 503 ActionRequired, while local read and UIProvider /files/* still succeed!
	cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateAuthExpired, StateDetail: "SESSION_REVOKED"})

	code, _ := callUserToolJSON(t, svc.Service(), model.ToolMessageSend, map[string]any{
		"sessionID": "10001",
		"contents":  []map[string]any{{"content": "blocked"}},
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("message.send under auth_expired = HTTP %d, want 503", code)
	}

	// Local read (session.list) still succeeds under auth_expired!
	if code, _ := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{"limit": 10}); code != http.StatusOK {
		t.Fatalf("session.list under auth_expired = HTTP %d, want 200", code)
	}

	// UIProvider /files/<uiFileID> short-circuits ahead of auth_expired gate!
	rec := httptest.NewRecorder()
	svc.Service().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/"+uiFileID+".html", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "<html>telegram-ui</html>" {
		t.Fatalf("UI asset GET under auth_expired = (%d, %q), want (200, html)", rec.Code, rec.Body.String())
	}
}

func newTestUserHarness(t *testing.T, backend *fakeUserBackend, nowFn func() time.Time, mutateOpts func(*tgchannel.UserServiceOptions)) (*store.Store, *tgchannel.UserService) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mgr, err := media.NewManager(media.Options{
		ServiceCtx: ctx,
		Store:      st,
		MediaDir:   filepath.Join(t.TempDir(), "media"),
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	opts := tgchannel.UserServiceOptions{
		AccountID:  "user:987654321",
		BoundTGID:  987654321,
		MorningURL: "http://127.0.0.1:18080",
		StateDir:   filepath.Join(t.TempDir(), "state"),
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		Logger:     zerolog.Nop(),
		Now:        nowFn,
	}
	if mutateOpts != nil {
		mutateOpts(&opts)
	}
	svc, err := tgchannel.NewUserService(opts)
	if err != nil {
		t.Fatalf("NewUserService: %v", err)
	}
	if err := svc.Bootstrap(ctx); err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	// LIFO: registered after st.Close() so background gap workers stop cleanly before SQLite closes.
	t.Cleanup(svc.StopBackground)
	return st, svc
}

func TestUserServiceDeleteCrossSessionRejectedM2(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", CanPost: true, LastMsgID: 102, LastMsgTimeMS: ts},
				{SessionID: "10002", ChatType: contract.ChatTypePrivate, TGID: 10002, Title: "Carol", CanPost: true, LastMsgID: 201, LastMsgTimeMS: ts},
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng", CanPost: true, LastMsgID: 301, LastMsgTimeMS: ts},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "bob msg"}},
				{Conversation: store.ConversationRecord{SessionID: "10002"}, Message: store.MessageRecord{SessionID: "10002", MsgID: 201, SenderID: "10002", TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "carol msg"}},
				{Conversation: store.ConversationRecord{SessionID: "-1001234567890"}, Message: store.MessageRecord{SessionID: "-1001234567890", MsgID: 301, IsChannelBox: true, SenderID: "10001", TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "eng msg"}},
			},
		},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Cross-session delete: msg 102 belongs to 10001, NOT 10002 -> MUST fail before calling backend.DeleteMessages!
	code, body := callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID":  "10002",
		"messageIDs": []string{"102"},
	})
	if code == http.StatusOK {
		t.Fatalf("M2 violation: cross-session DM delete returned 200: %s", body)
	}
	if backend.deleteCalls.Load() != 0 {
		t.Fatalf("M2 violation: backend.DeleteMessages was called %d times on cross-session delete", backend.deleteCalls.Load())
	}

	// Same-session DM delete succeeds.
	code, body = callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID":  "10001",
		"messageIDs": []string{"102"},
	})
	if code != http.StatusOK || backend.deleteCalls.Load() != 1 {
		t.Fatalf("same-session DM delete = (%d, %s), calls=%d", code, body, backend.deleteCalls.Load())
	}

	// Channel delete succeeds by (channel, msgID).
	code, body = callUserToolJSON(t, svc.Service(), "message.delete", map[string]any{
		"sessionID":  "-1001234567890",
		"messageIDs": []string{"301"},
	})
	if code != http.StatusOK || backend.deleteCalls.Load() != 2 {
		t.Fatalf("channel delete = (%d, %s), calls=%d", code, body, backend.deleteCalls.Load())
	}
}

func TestUserServiceMessageListAutoBackfillAndFilterBudgetM7(t *testing.T) {
	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	tsNew := curNow.Add(-10 * time.Minute).UnixMilli()
	tsOld := curNow.Add(-2 * time.Hour).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: tsNew},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: tsNew, MsgType: model.MessageTypeText, Visible: true, Content: "newest"}},
			},
		},
	}

	// Subtest 1: Reaching local boundary auto-triggers FetchHistory (marked interactive for M14!) and returns older msg 99.
	backend.fetchHistoryFn = func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
		return mtproto.HistoryPage{
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 99, SenderID: "10001", TimestampMS: tsOld, MsgType: model.MessageTypeText, Visible: true, Content: "auto backfilled"}},
			},
			Exhausted: true,
			NextID:    99,
		}, nil
	}
	_, svc := newTestUserHarness(t, backend, nowFn, nil)

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": "10001",
		"limit":     10,
	})
	if code != http.StatusOK || !strings.Contains(string(body), `"auto backfilled"`) {
		t.Fatalf("M7 message.list auto-backfill = (%d, %s)", code, body)
	}
	if backend.fetchHistoryCalls.Load() < 1 || !backend.lastHistoryInteractive.Load() {
		t.Fatalf("M7/M14: expected FetchHistory called with interactive ctx, calls=%d interactive=%v", backend.fetchHistoryCalls.Load(), backend.lastHistoryInteractive.Load())
	}

	// Subtest 2: Filtered message.list exhausting 8s budget without matching messages returns 503 common.unavailable!
	nextID := 98
	backend2 := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: tsNew},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: tsNew, MsgType: model.MessageTypeText, Visible: true, Content: "text only"}},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			clockMu.Lock()
			curNow = curNow.Add(3 * time.Second)
			clockMu.Unlock()
			idVal := int64(nextID)
			nextID--
			return mtproto.HistoryPage{
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: idVal, SenderID: "10001", TimestampMS: tsOld, MsgType: model.MessageTypeText, Visible: true, Content: "still text"}},
				},
				Exhausted: false,
				NextID:    int(idVal),
			}, nil
		},
	}
	_, svc2 := newTestUserHarness(t, backend2, nowFn, func(o *tgchannel.UserServiceOptions) {
		o.HistoryFilterBudget = 8 * time.Second
	})
	code, body = callUserToolJSON(t, svc2.Service(), model.ToolMessageList, map[string]any{
		"sessionID": "10001",
		"type":      "image",
		"limit":     5,
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("M7 filtered budget exhaustion = (%d, %s), want 503 common.unavailable", code, body)
	}
}

func TestUserServiceSyncDirectoryPreservesCoverageAndTxAtomicM8(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts1 := now.Add(-2 * time.Hour).UnixMilli()
	ts2 := now.Add(-10 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 101, LastMsgTimeMS: ts1},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 101, SenderID: "10001", TimestampMS: ts1, MsgType: model.MessageTypeText, Visible: true, Content: "m101"}},
			},
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Establish deep coverage (no holes at all: [1, MaxHistoryMsgID] punched).
	markThreadCovered(t, st, "10001", 0, 1, 101, true)

	// Re-run SyncDirectory with updated title -> MUST preserve existing holes!
	backend.mu.Lock()
	backend.dialogs.Conversations[0].Title = "Bob Updated"
	backend.mu.Unlock()
	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory: %v", err)
	}
	conv, ok, err := st.GetConversation(ctx, "10001")
	if err != nil || !ok {
		t.Fatalf("GetConversation: (%v, %v)", ok, err)
	}
	holes, err := st.ListHoles(ctx, "10001", 0)
	if err != nil || conv.Title != "Bob Updated" || len(holes) != 0 {
		t.Fatalf("M8 violation: SyncDirectory clobbered holes: conv=%+v holes=%+v err=%v", conv, holes, err)
	}

	// Now install SQLite trigger rejecting insert of msg_id=105 -> SyncDirectory MUST fail and roll back atomically!
	if _, err := st.DB().ExecContext(ctx, `CREATE TRIGGER fail_msg_105 BEFORE INSERT ON messages WHEN NEW.msg_id = 105 BEGIN SELECT RAISE(ABORT, 'injected write failure'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	backend.mu.Lock()
	backend.dialogs.Conversations[0].Title = "Bob Should Rollback"
	backend.dialogs.Messages = []*mapper.MappedMessage{
		{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 105, SenderID: "10001", TimestampMS: ts2, MsgType: model.MessageTypeText, Visible: true, Content: "boom"}},
	}
	backend.mu.Unlock()

	if err := svc.SyncDirectory(ctx); err == nil {
		t.Fatal("M8 violation: expected SyncDirectory to propagate message write error")
	}
	convAfter, _, _ := st.GetConversation(ctx, "10001")
	if convAfter.Title != "Bob Updated" {
		t.Fatalf("M8 violation: transaction did not roll back on message write failure: %+v", convAfter)
	}
}

func TestUserServiceForumTopicIndependentCoverageM9(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	tsMain := now.Add(-10 * time.Minute).UnixMilli()
	tsTopic := now.Add(-2 * time.Hour).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Forum", IsForum: true, LastMsgID: 52, LastMsgTimeMS: tsMain},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "-1001234567890"}, Message: store.MessageRecord{SessionID: "-1001234567890", MsgID: 52, IsChannelBox: true, SenderID: "10001", TimestampMS: tsMain, MsgType: model.MessageTypeText, Visible: true, Content: "general msg 52"}},
			},
		},
		topics: []store.TopicRecord{
			{SessionID: "-1001234567890", SubsessionID: "topic:40", AnchorMsgID: 40, Title: "Design"},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, subsessionID string, _ int, _ int) (mtproto.HistoryPage, error) {
			if subsessionID == "topic:40" {
				return mtproto.HistoryPage{
					Messages: []*mapper.MappedMessage{
						{Conversation: store.ConversationRecord{SessionID: "-1001234567890"}, Message: store.MessageRecord{SessionID: "-1001234567890", SubsessionID: "topic:40", MsgID: 41, IsChannelBox: true, SenderID: "10001", TimestampMS: tsTopic, MsgType: model.MessageTypeText, Visible: true, Content: "topic 40 msg 41", TextBytes: 15}},
					},
					Exhausted: true,
					NextID:    41,
				}, nil
			}
			return mtproto.HistoryPage{Exhausted: true}, nil
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)
	// Parent General thread (thread_id=1) covered from 52..Max (higher than topic msg 41!).
	markThreadCovered(t, st, "-1001234567890", 1, 52, 52, false)

	// Backfill topic:40 -> msg 41 is below parent oldest (52) but inside topic:40's own coverage!
	code, body := callUserToolJSON(t, svc.Service(), "sync.conversation", map[string]any{
		"sessionID":    "-1001234567890",
		"subsessionID": "topic:40",
		"maxPages":     2,
	})
	if code != http.StatusOK || !strings.Contains(string(body), `"fetchedMessages":1`) {
		t.Fatalf("M9 sync.conversation(topic:40) = (%d, %s)", code, body)
	}

	// message.list on topic:40 MUST return msg 41 (not clipped by parent oldest=52) and NOT leak msg 52!
	code, listBody := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID":    "-1001234567890",
		"subsessionID": "topic:40",
		"limit":        10,
	})
	if code != http.StatusOK || !strings.Contains(string(listBody), `"topic 40 msg 41"`) || strings.Contains(string(listBody), `"general msg 52"`) {
		t.Fatalf("M9 message.list(topic:40) = (%d, %s)", code, listBody)
	}

	// message.estimate on topic:40 MUST count msg 41 (1 message, 15 bytes) using topic coverage!
	code, estBody := callUserToolJSON(t, svc.Service(), model.ToolMessageEstimate, map[string]any{
		"sessionID":    "-1001234567890",
		"subsessionID": "topic:40",
		"g":            "hour",
	})
	if code != http.StatusOK || !strings.Contains(string(estBody), `"messages":1`) || !strings.Contains(string(estBody), `"textBytes":15`) {
		t.Fatalf("M9 message.estimate(topic:40) = (%d, %s)", code, estBody)
	}

	// Main timeline (subsessionID="") MUST NOT leak topic:40 msg 41!
	code, mainBody := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": "-1001234567890",
		"limit":     10,
	})
	if code != http.StatusOK || !strings.Contains(string(mainBody), `"general msg 52"`) || strings.Contains(string(mainBody), `"topic 40 msg 41"`) {
		t.Fatalf("M9 main timeline leaked topic msg = (%d, %s)", code, mainBody)
	}
}

func TestUserServiceRunLoopTriggersRestartOnWaitErrorM11(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	waitErr := errors.New("sqlite disk I/O error during updates.Manager apply")
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		waitFn: func(_ context.Context) error {
			return waitErr
		},
	}

	restartCh := make(chan error, 1)
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(o *tgchannel.UserServiceOptions) {
		o.OnRestartRequested = func(err error) {
			restartCh <- err
		}
	})

	err := svc.RunLoop(context.Background())
	if !errors.Is(err, waitErr) {
		t.Fatalf("M11 violation: RunLoop returned %v, want %v", err, waitErr)
	}
	select {
	case got := <-restartCh:
		if !errors.Is(got, waitErr) {
			t.Fatalf("M11 unexpected restart err: %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("M11 violation: OnRestartRequested was not invoked on backend.Wait error")
	}
}

func TestUserServiceDirectorySeqStableAndDeletedContactRevokedM12(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true},
				{UserID: "10002", FirstName: "Carol", Username: "carol", IsContact: true},
			},
		},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1001999999999", ChatType: contract.ChatTypeSupergroup, TGID: 1999999999, Title: "BigGroup", MemberCount: 500, MembersPartial: false, LastMsgID: 10, LastMsgTimeMS: ts},
			},
		},
		members: map[string]mtproto.GroupMembersResult{
			"-1001999999999": {TotalCount: 500, Complete: false},
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	seq1, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq 1: %v", err)
	}

	// Repeating identical SyncDirectory MUST NOT increment directory_seq even with 500-member partial group!
	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory repeat: %v", err)
	}
	seq2, err := st.DirectorySeq(ctx)
	if err != nil {
		t.Fatalf("DirectorySeq 2: %v", err)
	}
	if seq2 != seq1 {
		t.Fatalf("M12 violation: identical SyncDirectory incremented directory_seq from %d to %d", seq1, seq2)
	}

	// Remove Carol (10002) from contacts -> SyncDirectory MUST revoke is_contact=0 and omit Carol from sync.pull!
	backend.mu.Lock()
	backend.contacts.Users = []store.UserRecord{
		{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true},
	}
	backend.mu.Unlock()
	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory after remove contact: %v", err)
	}
	seq3, _ := st.DirectorySeq(ctx)
	if seq3 <= seq2 {
		t.Fatalf("M12 violation: removing contact did not bump directory_seq (%d -> %d)", seq2, seq3)
	}
	code, sse := callUserToolSSE(t, svc.Service(), model.ToolSyncPull, map[string]any{})
	if code != http.StatusOK || !strings.Contains(sse, `"10001"`) || strings.Contains(sse, `"10002"`) {
		t.Fatalf("M12 violation: deleted contact 10002 still present in sync.pull:\n%s", sse)
	}
}

func TestUserServiceRefreshAuthGateAndInteractiveHistoryM14(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		folders: []store.FolderRecord{
			{FolderID: 2, Title: "Work", IncludeSessionIDs: []string{"10001"}},
		},
		topics: []store.TopicRecord{
			{SessionID: "-1001234567890", SubsessionID: "topic:50", AnchorMsgID: 50, Title: "Infra"},
		},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: ts},
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng", IsForum: true, LastMsgID: 50, LastMsgTimeMS: ts},
			},
		},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// 1. sync.conversation MUST pass interactive ctx to FetchHistory.
	if code, body := callUserToolJSON(t, svc.Service(), "sync.conversation", map[string]any{"sessionID": "10001", "maxPages": 1}); code != http.StatusOK {
		t.Fatalf("sync.conversation = (%d, %s)", code, body)
	}
	if !backend.lastHistoryInteractive.Load() {
		t.Fatal("M14 violation: sync.conversation did not mark FetchHistory ctx as interactive")
	}

	// 2. Transition to auth_expired -> refresh=true tools MUST fail with 503 and ZERO upstream RPCs, while refresh=false reads succeed!
	backend.mu.RLock()
	cb := backend.cb
	backend.mu.RUnlock()
	cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateAuthExpired, StateDetail: "SESSION_REVOKED"})

	foldersBefore := backend.syncFoldersCalls.Load()
	topicsBefore := backend.syncTopicsCalls.Load()
	dialogsBefore := backend.syncDialogsCalls.Load()

	if code, body := callUserToolJSON(t, svc.Service(), "folder.list", map[string]any{"refresh": true}); code != http.StatusServiceUnavailable {
		t.Fatalf("M14 folder.list(refresh=true) under auth_expired = (%d, %s), want 503", code, body)
	}
	if code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": "-1001234567890", "refresh": true}); code != http.StatusServiceUnavailable {
		t.Fatalf("M14 topic.list(refresh=true) under auth_expired = (%d, %s), want 503", code, body)
	}
	if code, body := callUserToolSSE(t, svc.Service(), model.ToolSyncPull, map[string]any{"refresh": true}); code != http.StatusServiceUnavailable {
		t.Fatalf("M14 sync.pull(refresh=true) under auth_expired = (%d, %s), want 503", code, body)
	}
	if backend.syncFoldersCalls.Load() != foldersBefore || backend.syncTopicsCalls.Load() != topicsBefore || backend.syncDialogsCalls.Load() != dialogsBefore {
		t.Fatalf("M14 violation: refresh=true invoked upstream under auth_expired (folders=%d->%d topics=%d->%d dialogs=%d->%d)",
			foldersBefore, backend.syncFoldersCalls.Load(), topicsBefore, backend.syncTopicsCalls.Load(), dialogsBefore, backend.syncDialogsCalls.Load())
	}

	// Local cache reads (refresh=false) remain 200 under auth_expired!
	if code, _ := callUserToolJSON(t, svc.Service(), "folder.list", map[string]any{"refresh": false}); code != http.StatusOK {
		t.Fatalf("folder.list(refresh=false) under auth_expired = %d, want 200", code)
	}
	if code, _ := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": "-1001234567890", "refresh": false}); code != http.StatusOK {
		t.Fatalf("topic.list(refresh=false) under auth_expired = %d, want 200", code)
	}
}

func TestUserServiceMessageEstimateCompletenessGateM15(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	tsNew := now.Add(-10 * time.Minute).UnixMilli()
	tsOld := now.Add(-5 * time.Hour).UnixMilli()

	// Case 1: Uncovered range auto-backfills to completeness before returning 200.
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: tsNew},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: tsNew, MsgType: model.MessageTypeText, Visible: true, Content: "new", TextBytes: 3}},
			},
		},
		history: []*mapper.MappedMessage{
			{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 50, SenderID: "10001", TimestampMS: tsOld, MsgType: model.MessageTypeText, Visible: true, Content: "old", TextBytes: 3}},
		},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageEstimate, map[string]any{
		"sessionID": "10001",
		"g":         "hour",
	})
	if code != http.StatusOK || !strings.Contains(string(body), `"messages":2`) {
		t.Fatalf("M15 auto-backfill estimate = (%d, %s), want 200 with 2 messages", code, body)
	}

	// Case 2: Uncovered range when FetchHistory fails -> MUST return retryable 503 common.unavailable (NEVER partial 200!).
	backendFail := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: tsNew},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: tsNew, MsgType: model.MessageTypeText, Visible: true, Content: "new", TextBytes: 3}},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			return mtproto.HistoryPage{}, errors.New("upstream unavailable")
		},
	}
	_, svcFail := newTestUserHarness(t, backendFail, func() time.Time { return now }, nil)
	code, body = callUserToolJSON(t, svcFail.Service(), model.ToolMessageEstimate, map[string]any{
		"sessionID": "10001",
		"g":         "hour",
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("M15 violation: incomplete estimate returned HTTP %d (%s), want 503 common.unavailable", code, body)
	}
}

func TestUserServiceFolderContactsVsNonContactsM16(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "BobFriend", IsContact: true},
			},
		},
		folders: []store.FolderRecord{
			{FolderID: 10, Title: "FriendsOnly", FlagsJSON: `{"contacts":true}`},
			{FolderID: 11, Title: "StrangersOnly", FlagsJSON: `{"nonContacts":true}`},
			{FolderID: 12, Title: "FriendsMinusBobPlusStranger", FlagsJSON: `{"contacts":true}`, ExcludeSessionIDs: []string{"10001"}, IncludeSessionIDs: []string{"10002"}},
		},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10002", FirstName: "StrangerSam", IsContact: false},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "BobFriend", LastMsgID: 10, LastMsgTimeMS: ts},
				{SessionID: "10002", ChatType: contract.ChatTypePrivate, TGID: 10002, PeerUserID: "10002", Title: "StrangerSam", LastMsgID: 20, LastMsgTimeMS: ts},
			},
		},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Folder 10 (Contacts: true) -> ONLY 10001!
	code, body10 := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{"filter": map[string]any{"folderID": 10}, "limit": 10})
	if code != http.StatusOK || !strings.Contains(string(body10), `"10001"`) || strings.Contains(string(body10), `"10002"`) {
		t.Fatalf("M16 folder(Contacts=true) = (%d, %s)", code, body10)
	}

	// Folder 11 (NonContacts: true) -> ONLY 10002!
	code, body11 := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{"filter": map[string]any{"folderID": 11}, "limit": 10})
	if code != http.StatusOK || !strings.Contains(string(body11), `"10002"`) || strings.Contains(string(body11), `"10001"`) {
		t.Fatalf("M16 folder(NonContacts=true) = (%d, %s)", code, body11)
	}

	// Folder 12 (Contacts=true, Exclude=10001, Include=10002) -> ONLY 10002!
	code, body12 := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{"filter": map[string]any{"folderID": 12}, "limit": 10})
	if code != http.StatusOK || !strings.Contains(string(body12), `"10002"`) || strings.Contains(string(body12), `"10001"`) {
		t.Fatalf("M16 folder(Include/Exclude overrides) = (%d, %s)", code, body12)
	}
}

func TestUserServiceMessageEditParseModeM17(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: ts},
			},
		},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Valid HTML parseMode forwards to backend and parses plain text.
	code, body := callUserToolJSON(t, svc.Service(), "message.edit", map[string]any{
		"sessionID": "10001",
		"messageID": "102",
		"content":   "<b>updated</b>",
		"parseMode": "HTML",
	})
	if code != http.StatusOK || backend.lastEditParseMode != "HTML" {
		t.Fatalf("M17 message.edit(HTML) = (%d, %s, parseMode=%q)", code, body, backend.lastEditParseMode)
	}

	// Unsupported parseMode rejects with 400 BEFORE calling backend.EditMessage!
	callsBefore := backend.editCalls.Load()
	code, body = callUserToolJSON(t, svc.Service(), "message.edit", map[string]any{
		"sessionID": "10001",
		"messageID": "102",
		"content":   "hello",
		"parseMode": "RST",
	})
	if code != http.StatusBadRequest || backend.editCalls.Load() != callsBefore {
		t.Fatalf("M17 unsupported parseMode = (%d, %s, callsDelta=%d), want 400 & 0 calls", code, body, backend.editCalls.Load()-callsBefore)
	}

	// Malformed MarkdownV2 (unclosed bold) rejects with 400 BEFORE calling backend.EditMessage!
	code, body = callUserToolJSON(t, svc.Service(), "message.edit", map[string]any{
		"sessionID": "10001",
		"messageID": "102",
		"content":   "*unclosed",
		"parseMode": "MarkdownV2",
	})
	if code != http.StatusBadRequest || backend.editCalls.Load() != callsBefore {
		t.Fatalf("M17 malformed MarkdownV2 = (%d, %s, callsDelta=%d), want 400 & 0 calls", code, body, backend.editCalls.Load()-callsBefore)
	}
}

func TestUserServiceMessageListTimeRangeBackfillAndInFlightDeadlineM7(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	tsNew := now.Add(-10 * time.Minute).UnixMilli()
	tsMid := now.Add(-2 * time.Hour).UnixMilli()
	tsTarget := now.Add(-4 * time.Hour).UnixMilli()

	// 1. start/end time window crosses multiple pages in a single message.list call!
	pageNum := 0
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: tsNew},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: tsNew, MsgType: model.MessageTypeText, Visible: true, Content: "recent"}},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			pageNum++
			if pageNum == 1 {
				return mtproto.HistoryPage{
					Messages: []*mapper.MappedMessage{
						{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 90, SenderID: "10001", TimestampMS: tsMid, MsgType: model.MessageTypeText, Visible: true, Content: "outside window"}},
					},
					Exhausted: false,
					NextID:    90,
				}, nil
			}
			return mtproto.HistoryPage{
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 80, SenderID: "10001", TimestampMS: tsTarget, MsgType: model.MessageTypeText, Visible: true, Content: "inside target time window"}},
				},
				Exhausted: true,
				NextID:    80,
			}, nil
		},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": "10001",
		"start":     now.Add(-5 * time.Hour).Format(time.RFC3339),
		"end":       now.Add(-3 * time.Hour).Format(time.RFC3339),
		"limit":     10,
	})
	if code != http.StatusOK || !strings.Contains(string(body), `"inside target time window"`) || pageNum != 2 {
		t.Fatalf("M7 multi-page time-range backfill = (%d, pages=%d, %s)", code, pageNum, body)
	}

	// 2. HistoryFilterBudget deadline propagates directly to in-flight FetchHistory RPC context!
	var sawDeadline atomic.Bool
	backendSlow := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: tsNew},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: tsNew, MsgType: model.MessageTypeText, Visible: true, Content: "recent"}},
			},
		},
		fetchHistoryFn: func(hCtx context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			if _, ok := hCtx.Deadline(); ok {
				sawDeadline.Store(true)
			}
			<-hCtx.Done()
			return mtproto.HistoryPage{}, hCtx.Err()
		},
	}
	_, svcSlow := newTestUserHarness(t, backendSlow, func() time.Time { return now }, func(o *tgchannel.UserServiceOptions) {
		o.HistoryFilterBudget = 50 * time.Millisecond
	})
	code, body = callUserToolJSON(t, svcSlow.Service(), model.ToolMessageList, map[string]any{
		"sessionID": "10001",
		"start":     now.Add(-5 * time.Hour).Format(time.RFC3339),
		"end":       now.Add(-3 * time.Hour).Format(time.RFC3339),
		"limit":     10,
	})
	if code != http.StatusServiceUnavailable || !sawDeadline.Load() {
		t.Fatalf("M7 in-flight budget deadline = (%d, sawDeadline=%v, %s), want 503 & deadline=true", code, sawDeadline.Load(), body)
	}
}

func TestUserServiceSyncDirectoryUpsertTopicErrorPropagatedM8(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Forum", IsForum: true, LastMsgID: 50, LastMsgTimeMS: ts},
			},
		},
		topics: []store.TopicRecord{
			{SessionID: "-1001234567890", SubsessionID: "topic:50", AnchorMsgID: 50, Title: "Initial"},
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Inject SQLite trigger rejecting UpsertTopic for topic:99 -> on-demand topic.list MUST fail cleanly and NOT mark topics_synced_at!
	if _, err := st.DB().ExecContext(ctx, `CREATE TRIGGER fail_topic_99 BEFORE INSERT ON topics WHEN NEW.subsession_id = 'topic:99' BEGIN SELECT RAISE(ABORT, 'topic write failed'); END;`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	backend.mu.Lock()
	backend.topics = append(backend.topics, store.TopicRecord{SessionID: "-1001234567890", SubsessionID: "topic:99", AnchorMsgID: 99, Title: "BadTopic"})
	backend.mu.Unlock()

	code, body := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": "-1001234567890"})
	if code == http.StatusOK {
		t.Fatalf("M8 violation: topic.list swallowed UpsertTopic error: %s", body)
	}
	conv, _, _ := st.GetConversation(ctx, "-1001234567890")
	if conv.TopicsSyncedAt != 0 {
		t.Fatalf("M8 violation: topic.list set topics_synced_at=%d despite UpsertTopic error", conv.TopicsSyncedAt)
	}
}

func TestUserServiceTopicLiveAndSentAdvanceCoverageEditDoesNotM9(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts1 := now.Add(-10 * time.Minute).UnixMilli()
	ts2 := now.Add(-5 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Forum", IsForum: true, CanPost: true, LastMsgID: 50, LastMsgTimeMS: ts1},
			},
		},
		topics: []store.TopicRecord{
			{SessionID: "-1001234567890", SubsessionID: "topic:40", AnchorMsgID: 40, Title: "Design", HistoryExhausted: true},
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	backend.mu.RLock()
	cb := backend.cb
	backend.mu.RUnlock()

	// 1. Live non-edit OnMessage in topic:40 (msg 45) MUST advance topics.head_covered_msg_id and be readable immediately!
	if err := cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Forum", IsForum: true, LastMsgPreview: "Bob: live45"},
		Message:      store.MessageRecord{SessionID: "-1001234567890", SubsessionID: "topic:40", MsgID: 45, IsChannelBox: true, SenderID: "10001", TimestampMS: ts1, MsgType: model.MessageTypeText, Visible: true, Content: "live topic reply 45", TextBytes: 19},
	}, false); err != nil {
		t.Fatalf("OnMessage topic 45: %v", err)
	}

	code, listBody := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID":    "-1001234567890",
		"subsessionID": "topic:40",
		"limit":        10,
	})
	if code != http.StatusOK || !strings.Contains(string(listBody), `"live topic reply 45"`) {
		t.Fatalf("M9 live topic reply missing from message.list = (%d, %s)", code, listBody)
	}

	// 2. Outbound message.send in topic:40 (msg 700) MUST advance topics.head_covered_msg_id and be readable immediately!
	code, sendBody := callUserToolSSE(t, svc.Service(), model.ToolMessageSend, map[string]any{
		"sessionID":    "-1001234567890",
		"subsessionID": "topic:40",
		"contents":     []map[string]any{{"content": "outbound topic reply"}},
	})
	if code != http.StatusOK {
		t.Fatalf("M9 message.send(topic:40) = (%d, %s)", code, sendBody)
	}
	code, listBody = callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID":    "-1001234567890",
		"subsessionID": "topic:40",
		"limit":        10,
	})
	if code != http.StatusOK || !strings.Contains(string(listBody), `"outbound topic reply"`) {
		t.Fatalf("M9 sent topic reply missing from message.list = (%d, %s)", code, listBody)
	}

	// 3. Edited message (isEdit=true) for higher msg 999 MUST NOT punch holes in topic:40!
	holesBeforeEdit, _ := st.ListHoles(ctx, "-1001234567890", 40)
	if err := cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Forum", IsForum: true},
		Message:      store.MessageRecord{SessionID: "-1001234567890", SubsessionID: "topic:40", MsgID: 999, IsChannelBox: true, SenderID: "10001", TimestampMS: ts2, MsgType: model.MessageTypeText, Visible: true, Content: "edited far msg"},
	}, true); err != nil {
		t.Fatalf("OnMessage edit 999: %v", err)
	}
	holesAfterEdit, _ := st.ListHoles(ctx, "-1001234567890", 40)
	if len(holesAfterEdit) != len(holesBeforeEdit) {
		t.Fatalf("M9 violation: edited message mutated topic holes: before=%+v after=%+v", holesBeforeEdit, holesAfterEdit)
	}
}

func TestUserServiceMinUserPreservesIsContactAndRepeatSyncStableM12(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob", Phone: "+8613900001001", IsContact: true, IsMutualContact: true},
			},
		},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				// Stripped min=true stub with IsContact=false and empty Phone!
				{UserID: "10001", Min: true, FirstName: "Bob", IsContact: false, Phone: ""},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob", LastMsgID: 10, LastMsgTimeMS: ts},
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng", MemberCount: 2, LastMsgID: 20, LastMsgTimeMS: ts},
			},
		},
		members: map[string]mtproto.GroupMembersResult{
			"-1001234567890": {
				TotalCount: 2,
				Complete:   true,
				Members: []store.GroupMemberRecord{
					{SessionID: "-1001234567890", UserID: "987654321", Role: "owner"},
					{SessionID: "-1001234567890", UserID: "10001", Role: "member"},
				},
				Users: []store.UserRecord{
					// Group member user stub without IsContact or Phone!
					{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: false, Phone: ""},
				},
			},
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	usr, ok, err := st.GetUser(ctx, "10001")
	if err != nil || !ok || !usr.IsContact || usr.Phone != "+8613900001001" {
		t.Fatalf("M12 violation: Min/member stub clobbered contact: %+v (ok=%v err=%v)", usr, ok, err)
	}

	seq1, _ := st.DirectorySeq(ctx)
	// Repeated sync.pull(refresh=true) with identical snapshot MUST NOT bump directory_seq or drop IsContact!
	if code, body := callUserToolSSE(t, svc.Service(), model.ToolSyncPull, map[string]any{"refresh": true}); code != http.StatusOK {
		t.Fatalf("sync.pull(refresh=true) = (%d, %s)", code, body)
	}
	seq2, _ := st.DirectorySeq(ctx)
	if seq2 != seq1 {
		t.Fatalf("M12 violation: repeated sync.pull(refresh=true) bumped directory_seq %d -> %d", seq1, seq2)
	}

	// Direct UpsertUser with Min=true stub MUST preserve IsContact and return seqChanged=false!
	changed, err := st.UpsertUser(ctx, store.UserRecord{UserID: "10001", Min: true, FirstName: "Bob", IsContact: false, Phone: ""})
	if err != nil || changed {
		t.Fatalf("M12 direct UpsertUser(Min=true) = (changed=%v, err=%v), want (false, nil)", changed, err)
	}
	usrAfter, _, _ := st.GetUser(ctx, "10001")
	if !usrAfter.IsContact || usrAfter.Phone != "+8613900001001" {
		t.Fatalf("M12 direct UpsertUser(Min=true) lost contact fields: %+v", usrAfter)
	}
}

func TestUserServiceExplicitRefreshInteractiveFloodAndCtlSyncGateM14(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// 1. sync.pull(refresh=true) passes interactive ctx to SyncContacts and surfaces FLOOD_WAIT_45 as 503 + retryAfterSeconds!
	backend.mu.Lock()
	backend.syncContactsErr = &mtproto.FloodWaitError{RetryAfterSeconds: 45, Err: errors.New("FLOOD_WAIT_45")}
	backend.mu.Unlock()

	code, body := callUserToolSSE(t, svc.Service(), model.ToolSyncPull, map[string]any{"refresh": true})
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"retryAfterSeconds":45`) || !backend.lastContactsInteractive.Load() {
		t.Fatalf("M14 sync.pull(refresh=true) flood = (%d, interactive=%v, body=%s)", code, backend.lastContactsInteractive.Load(), body)
	}

	// 2. Under auth_expired, SyncConversation with sessionID="" (`ctl sync`) MUST fail with ActionRequired and 0 upstream RPCs!
	backend.mu.Lock()
	backend.syncContactsErr = nil
	cb := backend.cb
	backend.mu.Unlock()
	cb.OnStateChanged(mtproto.BackendState{ConnectionState: contract.ConnectionStateAuthExpired, StateDetail: "SESSION_REVOKED"})

	contactsBefore := backend.syncContactsCalls.Load()
	dialogsBefore := backend.syncDialogsCalls.Load()
	if _, err := svc.SyncConversation(ctx, "", "", 5, true); err == nil {
		t.Fatal("M14 violation: ctl sync (sessionID=='') succeeded under auth_expired")
	}
	if backend.syncContactsCalls.Load() != contactsBefore || backend.syncDialogsCalls.Load() != dialogsBefore {
		t.Fatalf("M14 violation: ctl sync invoked upstream under auth_expired (contacts %d->%d, dialogs %d->%d)",
			contactsBefore, backend.syncContactsCalls.Load(), dialogsBefore, backend.syncDialogsCalls.Load())
	}
}

func TestUserServiceSyncDirectoryTopMessageGapMarksHeadDirtyForEstimateM15(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts1 := now.Add(-2 * time.Hour).UnixMilli()
	ts2 := now.Add(-1 * time.Hour).UnixMilli()
	ts110 := now.Add(-5 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: ts2},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 101, SenderID: "10001", TimestampMS: ts1, MsgType: model.MessageTypeText, Visible: true, Content: "m101"}},
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: ts2, MsgType: model.MessageTypeText, Visible: true, Content: "m102"}},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			return mtproto.HistoryPage{}, errors.New("upstream history unavailable")
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)
	markThreadCovered(t, st, "10001", 0, 1, 102, true)

	// Subsequent SyncDirectory delivers dialog top message 110 (msgs 103..109 missing!) -> MUST insert hole [103, 109]!
	backend.mu.Lock()
	backend.dialogs.Conversations[0].LastMsgID = 110
	backend.dialogs.Conversations[0].LastMsgTimeMS = ts110
	backend.dialogs.Messages = []*mapper.MappedMessage{
		{Conversation: store.ConversationRecord{SessionID: "10001", LastMsgPreview: "Bob: m110"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 110, SenderID: "10001", TimestampMS: ts110, MsgType: model.MessageTypeText, Visible: true, Content: "m110"}},
	}
	backend.mu.Unlock()

	if err := svc.SyncDirectory(ctx); err != nil {
		t.Fatalf("SyncDirectory with gap top message: %v", err)
	}
	holes, _ := st.ListHoles(ctx, "10001", 0)
	if len(holes) == 0 || holes[0].LowerID != 103 || holes[0].UpperID != 109 {
		t.Fatalf("M15 violation: expected gap hole [103, 109], got %+v", holes)
	}

	// message.estimate MUST NOT return 200 over the hole; when fill cannot fetch missing 103..109, MUST return 503 common.unavailable!
	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageEstimate, map[string]any{
		"sessionID": "10001",
		"g":         "hour",
	})
	if code != http.StatusServiceUnavailable {
		t.Fatalf("M15 violation: estimate over dialog top-message gap returned HTTP %d (%s), want 503 common.unavailable", code, body)
	}
}

func TestUserServiceFilteredListImmediateFlood45NotMisclassifiedAsTimeoutM7(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	tsNew := now.Add(-10 * time.Minute).UnixMilli()
	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 102, LastMsgTimeMS: tsNew},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "10001"}, Message: store.MessageRecord{SessionID: "10001", MsgID: 102, SenderID: "10001", TimestampMS: tsNew, MsgType: model.MessageTypeText, Visible: true, Content: "text"}},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			return mtproto.HistoryPage{}, &mtproto.FloodWaitError{RetryAfterSeconds: 45, Err: errors.New("FLOOD_WAIT_45")}
		},
	}
	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	code, body := callUserToolJSON(t, svc.Service(), model.ToolMessageList, map[string]any{
		"sessionID": "10001",
		"type":      "image",
		"limit":     10,
	})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), `"retryAfterSeconds":45`) || strings.Contains(string(body), "timed out") {
		t.Fatalf("M7 violation: immediate FLOOD_WAIT_45 misclassified: HTTP %d body=%s", code, body)
	}
}

func TestUserServiceMinUserNeverClobbersContactNameM12(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob (Work)", LastName: "Lin", Username: "bob_work", Phone: "+8613900001001", IsContact: true},
			},
		},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng", LastMsgID: 50, LastMsgTimeMS: ts},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			return mtproto.HistoryPage{
				Users: []store.UserRecord{
					{UserID: "10001", Min: true, FirstName: "Public Bob", LastName: "Other", Username: "public_bob", IsContact: false},
				},
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: "-1001234567890"}, Message: store.MessageRecord{SessionID: "-1001234567890", MsgID: 49, IsChannelBox: true, SenderID: "10001", TimestampMS: ts - 60000, MsgType: model.MessageTypeText, Visible: true, Content: "old"}},
				},
				Exhausted: true,
				NextID:    49,
			}, nil
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)
	seqBefore, _ := st.DirectorySeq(ctx)

	// 1. History sync returns Min=true user with different public FirstName -> MUST preserve contact's "Bob (Work)" & stable directory_seq!
	if code, body := callUserToolJSON(t, svc.Service(), "sync.conversation", map[string]any{"sessionID": "-1001234567890", "maxPages": 1}); code != http.StatusOK {
		t.Fatalf("sync.conversation = (%d, %s)", code, body)
	}
	// 2. Live group message also arrives with Min=true SenderUser -> MUST preserve contact's "Bob (Work)" & stable directory_seq!
	backend.mu.RLock()
	cb := backend.cb
	backend.mu.RUnlock()
	if err := cb.OnMessage(ctx, &mapper.MappedMessage{
		Conversation: store.ConversationRecord{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng"},
		SenderUser:   &store.UserRecord{UserID: "10001", Min: true, FirstName: "Public Bob", LastName: "Other", Username: "public_bob", IsContact: false},
		Message:      store.MessageRecord{SessionID: "-1001234567890", MsgID: 51, IsChannelBox: true, SenderID: "10001", TimestampMS: ts + 1000, MsgType: model.MessageTypeText, Visible: true, Content: "live"},
	}, false); err != nil {
		t.Fatalf("OnMessage: %v", err)
	}

	usr, ok, _ := st.GetUser(ctx, "10001")
	seqAfter, _ := st.DirectorySeq(ctx)
	if !ok || usr.FirstName != "Bob (Work)" || usr.LastName != "Lin" || usr.Username != "bob_work" || !usr.IsContact || seqAfter != seqBefore {
		t.Fatalf("M12 violation: Min=true user clobbered contact name or seq: usr=%+v seq=%d->%d", usr, seqBefore, seqAfter)
	}
}

func TestUserServiceEstimateHoleFillInteractiveFloodM14(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts := now.Add(-10 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng", LastMsgID: 100, LastMsgTimeMS: ts},
			},
			Messages: []*mapper.MappedMessage{
				{Conversation: store.ConversationRecord{SessionID: "-1001234567890"}, Message: store.MessageRecord{SessionID: "-1001234567890", MsgID: 100, IsChannelBox: true, SenderID: "10001", TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "m100"}},
			},
		},
		fetchHistoryFn: func(_ context.Context, _ tgid.Peer, _ string, _ int, _ int) (mtproto.HistoryPage, error) {
			return mtproto.HistoryPage{}, &mtproto.FloodWaitError{RetryAfterSeconds: 45, Err: errors.New("FLOOD_WAIT_45")}
		},
	}
	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)
	_, _ = st.InsertHole(ctx, "-1001234567890", 0, 101, store.MaxHistoryMsgID, true)

	// message.estimate over open hole MUST invoke interactive fill and surface FLOOD_WAIT_45!
	code, estBody := callUserToolJSON(t, svc.Service(), model.ToolMessageEstimate, map[string]any{
		"sessionID": "-1001234567890",
		"g":         "hour",
	})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(estBody), `"retryAfterSeconds":45`) || !backend.lastHistoryInteractive.Load() {
		t.Fatalf("M14 message.estimate hole fill flood = (%d, interactive=%v, body=%s)", code, backend.lastHistoryInteractive.Load(), estBody)
	}
}

func TestPR6PostCommentsPollVoteAndRealtimeUpdates(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-30 * time.Minute).UnixMilli()

	t.Run("post.comments enforces M2 discussion ownership, pagination, coverage isolation, and auth/flood gates", func(t *testing.T) {
		var receivedInteractive atomic.Bool
		var floodNext atomic.Bool
		broadcastID := "-1001987654321"
		discID := "-1001987654322"

		mkComment := func(msgID int64, text string, deltaMS int64) *mapper.MappedMessage {
			return &mapper.MappedMessage{
				Conversation: store.ConversationRecord{SessionID: discID, ChatType: contract.ChatTypeSupergroup, TGID: 1987654322, Title: "Release Chat"},
				Message: store.MessageRecord{
					SessionID:    discID,
					MsgID:        msgID,
					IsChannelBox: true,
					SenderID:     "10001",
					SenderName:   "Bob",
					TimestampMS:  ts + deltaMS,
					MsgType:      model.MessageTypeText,
					Visible:      true,
					Content:      text,
					TextBytes:    len(text),
					ReplyToMsgID: 800,
				},
			}
		}

		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected},
			dialogs: mtproto.DialogsResult{
				Conversations: []store.ConversationRecord{
					{
						SessionID:     broadcastID,
						ChatType:      contract.ChatTypeChannel,
						TGID:          1987654321,
						Title:         "Release News",
						CanPost:       false,
						LastMsgID:     301,
						LastMsgTimeMS: ts,
					},
					{
						SessionID:     discID,
						ChatType:      contract.ChatTypeSupergroup,
						TGID:          1987654322,
						Title:         "Release Chat",
						CanPost:       true,
						LastMsgID:     700,
						LastMsgTimeMS: ts,
					},
				},
				Messages: []*mapper.MappedMessage{
					{
						Conversation: store.ConversationRecord{SessionID: broadcastID},
						Message: store.MessageRecord{
							SessionID:    broadcastID,
							MsgID:        301,
							IsChannelBox: true,
							TimestampMS:  ts,
							MsgType:      model.MessageTypeText,
							Visible:      true,
							Content:      "v0.6.0 released",
							TextBytes:    15,
						},
					},
					{
						Conversation: store.ConversationRecord{SessionID: discID},
						Message: store.MessageRecord{
							SessionID:    discID,
							MsgID:        700,
							IsChannelBox: true,
							TimestampMS:  ts,
							MsgType:      model.MessageTypeText,
							Visible:      true,
							Content:      "existing covered msg",
							TextBytes:    20,
						},
					},
				},
			},
			fetchPostCommentsFn: func(fCtx context.Context, channelSessionID string, postMsgID int64, beforeID int64, afterID int64, limit int) (mtproto.PostCommentsResult, error) {
				receivedInteractive.Store(mtproto.IsInteractive(fCtx))
				if floodNext.Load() {
					return mtproto.PostCommentsResult{}, &mtproto.FloodWaitError{RetryAfterSeconds: 45}
				}
				if channelSessionID != broadcastID || postMsgID != 301 {
					return mtproto.PostCommentsResult{}, errors.New("unexpected post target")
				}
				if beforeID == 0 && afterID == 0 {
					return mtproto.PostCommentsResult{
						DiscussionSessionID: discID,
						DiscussionRootMsgID: 800,
						Comments:            []*mapper.MappedMessage{mkComment(802, "comment 2", 2000), mkComment(803, "comment 3", 3000)},
						TotalCount:          3,
						HasMoreBefore:       true,
						HasMoreAfter:        false,
						NextOffsetID:        802,
						AfterOffsetID:       803,
					}, nil
				}
				if beforeID == 802 {
					return mtproto.PostCommentsResult{
						DiscussionSessionID: discID,
						DiscussionRootMsgID: 800,
						Comments:            []*mapper.MappedMessage{mkComment(801, "comment 1", 1000)},
						TotalCount:          3,
						HasMoreBefore:       false,
						HasMoreAfter:        true,
						NextOffsetID:        801,
						AfterOffsetID:       801,
					}, nil
				}
				return mtproto.PostCommentsResult{}, errors.New("unexpected offset")
			},
		}

		st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)
		markThreadCovered(t, st, discID, 0, 690, 700, false)

		// Page 1
		code, body := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{
			"sessionID": broadcastID,
			"messageID": "301",
			"limit":     2,
		})
		if code != http.StatusOK {
			t.Fatalf("post.comments page 1 = (%d, %s)", code, body)
		}
		if !receivedInteractive.Load() {
			t.Fatal("post.comments MUST mark ctx with mtproto.WithInteractive")
		}
		var page1 struct {
			Data model.MessagePage `json:"data"`
		}
		if err := json.Unmarshal(body, &page1); err != nil {
			t.Fatalf("unmarshal page1: %v", err)
		}
		if len(page1.Data.Items) != 2 || page1.Data.Items[0].ID != "802" || page1.Data.Items[1].ID != "803" {
			t.Fatalf("unexpected page1 items: %+v", page1.Data.Items)
		}
		for _, item := range page1.Data.Items {
			if item.SessionID != discID || item.SubsessionID != "" {
				t.Fatalf("M2 violation: comment attributed to (%q, %q), want (%q, \"\")", item.SessionID, item.SubsessionID, discID)
			}
		}
		if !page1.Data.Pagination.HasMoreBefore || page1.Data.Pagination.BeforeCursor == "" {
			t.Fatalf("expected has_more_before + before_cursor on page1, got %+v", page1.Data.Pagination)
		}

		// Page 2 using before cursor
		code, body2 := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{
			"sessionID": broadcastID,
			"messageID": "301",
			"before":    page1.Data.Pagination.BeforeCursor,
			"limit":     2,
		})
		if code != http.StatusOK {
			t.Fatalf("post.comments page 2 = (%d, %s)", code, body2)
		}
		var page2 struct {
			Data model.MessagePage `json:"data"`
		}
		if err := json.Unmarshal(body2, &page2); err != nil {
			t.Fatalf("unmarshal page2: %v", err)
		}
		if len(page2.Data.Items) != 1 || page2.Data.Items[0].ID != "801" || page2.Data.Items[0].SessionID != discID {
			t.Fatalf("unexpected page2 items: %+v", page2.Data.Items)
		}
		if page2.Data.Pagination.HasMoreBefore {
			t.Fatalf("expected has_more_before=false on page2, got %+v", page2.Data.Pagination)
		}

		// Hole isolation: discussion group's existing holes [1..689] MUST NOT be altered by comments 801..803!
		discHoles, _ := st.ListHoles(ctx, discID, 0)
		if len(discHoles) != 1 || discHoles[0].LowerID != 1 || discHoles[0].UpperID != 689 {
			t.Fatalf("hole isolation violated: disc holes changed to %+v, want [1..689]", discHoles)
		}
		// Comments persisted in discussion group row
		if rec801, ok, _ := st.GetMessage(ctx, discID, 801); !ok || rec801.Content != "comment 1" {
			t.Fatalf("expected comment 801 persisted under discID, got (%+v, %v)", rec801, ok)
		}
		// Post replies metadata enriched with discussionSessionID and discussionRootMessageID
		if postRec, ok, _ := st.GetMessage(ctx, broadcastID, 301); !ok || !strings.Contains(postRec.PayloadJSON, `"discussionRootMessageID":"800"`) {
			t.Fatalf("expected post replies metadata updated, got %q", postRec.PayloadJSON)
		}

		// 45s FLOOD_WAIT returns 503 + retryAfterSeconds
		floodNext.Store(true)
		code, floodBody := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{
			"sessionID": broadcastID,
			"messageID": "301",
		})
		if code != http.StatusServiceUnavailable || !strings.Contains(string(floodBody), `"retryAfterSeconds":45`) {
			t.Fatalf("expected 503 + retryAfterSeconds:45 on flood wait, got (%d, %s)", code, floodBody)
		}

		// auth_expired gate blocks post.comments with 503 action_required
		floodNext.Store(false)
		backend.mu.RLock()
		onState := backend.cb.OnStateChanged
		backend.mu.RUnlock()
		onState(mtproto.BackendState{ConnectionState: contract.ConnectionStateAuthExpired})
		code, authBody := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{
			"sessionID": broadcastID,
			"messageID": "301",
		})
		if code != http.StatusServiceUnavailable || !strings.Contains(string(authBody), "action_required") {
			t.Fatalf("expected 503 action_required under auth_expired, got (%d, %s)", code, authBody)
		}
	})

	t.Run("poll.vote validates options, supports single/multi/retract, updates local store & emits message.updated, and handles UpdateMessagePoll", func(t *testing.T) {
		pollPayloadJSON, _ := json.Marshal(contract.MessagePayloadEnvelope{
			Telegram: &contract.MessagePayload{
				Poll: &contract.MessagePoll{
					PollID:           "9001",
					Question:         "Lunch?",
					Closed:           false,
					MultipleChoice:   false,
					Quiz:             false,
					TotalVoters:      1,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "Ramen", VoterCount: 1, Chosen: false},
						{OptionID: "1", Text: "Sushi", VoterCount: 0, Chosen: false},
					},
				},
			},
		})
		quizPayloadJSON, _ := json.Marshal(contract.MessagePayloadEnvelope{
			Telegram: &contract.MessagePayload{
				Poll: &contract.MessagePoll{
					PollID:           "9002",
					Question:         "2+2?",
					Closed:           false,
					MultipleChoice:   false,
					Quiz:             true,
					TotalVoters:      0,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "4", VoterCount: 0, Chosen: false},
					},
				},
			},
		})
		closedPayloadJSON, _ := json.Marshal(contract.MessagePayloadEnvelope{
			Telegram: &contract.MessagePayload{
				Poll: &contract.MessagePoll{
					PollID:           "9003",
					Question:         "Ended",
					Closed:           true,
					TotalVoters:      2,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "Yes", VoterCount: 2, Chosen: true},
					},
				},
			},
		})

		var lastVoteInteractive atomic.Bool
		var voteFlood atomic.Bool
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected},
			dialogs: mtproto.DialogsResult{
				Conversations: []store.ConversationRecord{
					{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, Title: "Bob", LastMsgID: 105, LastMsgTimeMS: ts},
				},
				Messages: []*mapper.MappedMessage{
					{
						Conversation: store.ConversationRecord{SessionID: "10001"},
						Message: store.MessageRecord{
							SessionID: "10001", MsgID: 103, SenderID: "10001", TimestampMS: ts, MsgType: model.MessageTypeOther,
							Visible: true, Content: "[Poll] Lunch?", PayloadJSON: string(pollPayloadJSON),
						},
					},
					{
						Conversation: store.ConversationRecord{SessionID: "10001"},
						Message: store.MessageRecord{
							SessionID: "10001", MsgID: 104, SenderID: "10001", TimestampMS: ts + 1000, MsgType: model.MessageTypeOther,
							Visible: true, Content: "[Poll] 2+2?", PayloadJSON: string(quizPayloadJSON),
						},
					},
					{
						Conversation: store.ConversationRecord{SessionID: "10001"},
						Message: store.MessageRecord{
							SessionID: "10001", MsgID: 105, SenderID: "10001", TimestampMS: ts + 2000, MsgType: model.MessageTypeOther,
							Visible: true, Content: "[Poll] Ended", PayloadJSON: string(closedPayloadJSON),
						},
					},
				},
			},
			votePollFn: func(vCtx context.Context, _ string, _ int64, optionIDs []string) (*mapper.PollPayload, error) {
				lastVoteInteractive.Store(mtproto.IsInteractive(vCtx))
				if voteFlood.Load() {
					return nil, &mtproto.FloodWaitError{RetryAfterSeconds: 45}
				}
				chosen1 := len(optionIDs) == 1 && optionIDs[0] == "1"
				total := 1
				sushi := 0
				if chosen1 {
					total = 2
					sushi = 1
				}
				return &mapper.PollPayload{
					PollID:           "9001",
					Question:         "Lunch?",
					TotalVoters:      total,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "Ramen", VoterCount: 1, Chosen: false},
						{OptionID: "1", Text: "Sushi", VoterCount: sushi, Chosen: chosen1},
					},
				}, nil
			},
		}

		st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

		// 1. Cast single-choice vote for option "1"
		code, body := callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": "10001",
			"messageID": "103",
			"optionIds": []string{"1"},
		})
		if code != http.StatusOK || !strings.Contains(string(body), `"totalVoters":2`) || !strings.Contains(string(body), `"chosen":true`) {
			t.Fatalf("poll.vote cast = (%d, %s)", code, body)
		}
		if !lastVoteInteractive.Load() {
			t.Fatal("poll.vote MUST pass mtproto.WithInteractive")
		}
		rec, _, _ := st.GetMessage(ctx, "10001", 103)
		if !strings.Contains(rec.PayloadJSON, `"totalVoters":2`) {
			t.Fatalf("expected local message payload updated after vote, got %s", rec.PayloadJSON)
		}

		// 2. Retract vote on non-quiz poll (empty optionIds) succeeds
		code, body = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": "10001",
			"messageID": "103",
			"optionIds": []string{},
		})
		if code != http.StatusOK || !strings.Contains(string(body), `"totalVoters":1`) {
			t.Fatalf("poll.vote retract = (%d, %s)", code, body)
		}

		// 3. Reject multiple options on single-choice poll
		code, _ = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": "10001",
			"messageID": "103",
			"optionIds": []string{"0", "1"},
		})
		if code != http.StatusBadRequest {
			t.Fatalf("expected 400 for multi-vote on single-choice poll, got %d", code)
		}

		// 4. Reject retracting quiz vote & voting on closed poll
		code, _ = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": "10001",
			"messageID": "104",
			"optionIds": []string{},
		})
		if code != http.StatusBadRequest {
			t.Fatalf("expected 400 for retracting quiz poll, got %d", code)
		}
		code, _ = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": "10001",
			"messageID": "105",
			"optionIds": []string{"0"},
		})
		if code != http.StatusBadRequest {
			t.Fatalf("expected 400 for voting on closed poll, got %d", code)
		}

		// 5. Inbound UpdateMessagePoll by PollID-only with Min=true updates counts while preserving Chosen!
		// First re-vote option "1" so Chosen=true locally
		_, _ = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": "10001",
			"messageID": "103",
			"optionIds": []string{"1"},
		})
		backend.mu.RLock()
		cb := backend.cb
		backend.mu.RUnlock()
		if err := cb.OnPollUpdated(ctx, mtproto.PollUpdate{
			PollID:         "9001", // No SessionID/MsgID -> tests FindMessageByPollID!
			Min:            true,
			TotalVoters:    5,
			HasTotalVoters: true,
			OptionResults: []mtproto.PollOptionResult{
				{OptionID: "0", VoterCount: 3, Chosen: false},
				{OptionID: "1", VoterCount: 2, Chosen: false}, // Min=true -> MUST preserve Chosen=true!
			},
		}); err != nil {
			t.Fatalf("OnPollUpdated: %v", err)
		}
		recAfter, _, _ := st.GetMessage(ctx, "10001", 103)
		var envAfter contract.MessagePayloadEnvelope
		if err := json.Unmarshal([]byte(recAfter.PayloadJSON), &envAfter); err != nil {
			t.Fatalf("unmarshal payload after OnPollUpdated: %v", err)
		}
		if envAfter.Telegram == nil || envAfter.Telegram.Poll == nil || envAfter.Telegram.Poll.TotalVoters != 5 {
			t.Fatalf("expected totalVoters=5 after OnPollUpdated, got %+v", envAfter.Telegram)
		}
		if !envAfter.Telegram.Poll.Options[1].Chosen || envAfter.Telegram.Poll.Options[1].VoterCount != 2 {
			t.Fatalf("expected Min=true poll update to preserve Chosen=true & update count=2, got %+v", envAfter.Telegram.Poll.Options)
		}

		// 6. Inbound OnReactionsUpdated atomically persists reactions
		if err := cb.OnReactionsUpdated(ctx, "10001", 103, []contract.MessageReaction{
			{Emoji: "🔥", Count: 3, Chosen: true},
		}, false); err != nil {
			t.Fatalf("OnReactionsUpdated: %v", err)
		}
		recRx, _, _ := st.GetMessage(ctx, "10001", 103)
		if !strings.Contains(recRx.PayloadJSON, `"emoji":"🔥"`) || !strings.Contains(recRx.PayloadJSON, `"chosen":true`) {
			t.Fatalf("expected reactions persisted atomically, got %s", recRx.PayloadJSON)
		}

		// 7. 45s FLOOD_WAIT on poll.vote returns 503 + retryAfterSeconds
		voteFlood.Store(true)
		code, floodBody := callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": "10001",
			"messageID": "103",
			"optionIds": []string{"0"},
		})
		if code != http.StatusServiceUnavailable || !strings.Contains(string(floodBody), `"retryAfterSeconds":45`) {
			t.Fatalf("expected 503 + retryAfterSeconds:45 on poll.vote flood wait, got (%d, %s)", code, floodBody)
		}
	})
}

func startCaptureMorningServer(t *testing.T) (*httptest.Server, func() []model.Event) {
	t.Helper()
	var (
		mu       sync.Mutex
		recorded []model.Event
	)
	chID := id.NewTypeID("ch")
	mux := http.NewServeMux()
	mux.HandleFunc("/api/channel", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.Registration{
			ChannelID:                chID,
			HeartbeatIntervalSeconds: 30,
			HeartbeatTimeoutSeconds:  90,
		}, nil)
	})
	mux.HandleFunc("/api/channel/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		channelhttp.Write(w, r, model.HeartbeatResponse{Alive: true}, nil)
	})
	mux.HandleFunc("/api/channel/events", func(w http.ResponseWriter, r *http.Request) {
		var req model.EventsReq
		_ = json.UnmarshalRead(r.Body, &req)
		mu.Lock()
		recorded = append(recorded, req.Events...)
		mu.Unlock()
		results := make([]model.EventResult, len(req.Events))
		for i := range results {
			results[i] = model.EventResult{Notification: string(model.SyncAccepted)}
		}
		channelhttp.Write(w, r, map[string]any{"events": results}, nil)
	})
	mux.HandleFunc("/api/channel/tunnel", func(w http.ResponseWriter, r *http.Request) {
		sess, err := tunnel.Upgrade(w, r)
		if err != nil {
			return
		}
		srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = sess.Serve(srv) }()
		<-sess.Done()
		_ = srv.Close()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []model.Event {
		mu.Lock()
		defer mu.Unlock()
		out := make([]model.Event, len(recorded))
		copy(out, recorded)
		return out
	}
}

func TestPR6ReviewRegressionsM1ToM6AndMinReactions(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Add(-30 * time.Minute).UnixMilli()

	t.Run("M1+M2: post.comments returns authoritative root even when empty and paginates 150 comments bidirectionally without phantom page 4", func(t *testing.T) {
		broadcastID := "-1001987654321"
		discID := "-1001987654322"

		all := make([]*mapper.MappedMessage, 0, 150)
		for mid := int64(801); mid <= 950; mid++ {
			all = append(all, &mapper.MappedMessage{
				Conversation: store.ConversationRecord{SessionID: discID, ChatType: contract.ChatTypeSupergroup, TGID: 1987654322, Title: "Release Chat"},
				Message: store.MessageRecord{
					SessionID:    discID,
					MsgID:        mid,
					IsChannelBox: true,
					SenderID:     "10001",
					SenderName:   "Bob",
					TimestampMS:  ts + mid*1000,
					MsgType:      model.MessageTypeText,
					Visible:      true,
					Content:      fmt.Sprintf("c-%d", mid),
					TextBytes:    6,
					ReplyToMsgID: 800,
				},
			})
		}

		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected},
			dialogs: mtproto.DialogsResult{
				Conversations: []store.ConversationRecord{
					{SessionID: broadcastID, ChatType: contract.ChatTypeChannel, TGID: 1987654321, Title: "News", LastMsgID: 302, LastMsgTimeMS: ts},
					{SessionID: discID, ChatType: contract.ChatTypeSupergroup, TGID: 1987654322, Title: "Release Chat", LastMsgID: 800, LastMsgTimeMS: ts},
				},
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: broadcastID}, Message: store.MessageRecord{SessionID: broadcastID, MsgID: 301, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "post 301"}},
					{Conversation: store.ConversationRecord{SessionID: broadcastID}, Message: store.MessageRecord{SessionID: broadcastID, MsgID: 302, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "empty post 302"}},
				},
			},
			fetchPostCommentsFn: func(_ context.Context, _ string, postMsgID int64, beforeID int64, afterID int64, limit int) (mtproto.PostCommentsResult, error) {
				if postMsgID == 302 {
					return mtproto.PostCommentsResult{
						DiscussionSessionID: discID,
						DiscussionRootMsgID: 805,
						Comments:            nil,
						TotalCount:          0,
					}, nil
				}
				var sel []*mapper.MappedMessage
				var hasBefore, hasAfter bool
				if afterID > 0 {
					var newer []*mapper.MappedMessage
					for _, cm := range all {
						if cm.Message.MsgID > afterID {
							newer = append(newer, cm)
						}
					}
					if len(newer) > limit {
						hasAfter = true
						sel = newer[:limit]
					} else {
						sel = newer
					}
					hasBefore = len(sel) > 0
				} else if beforeID > 0 {
					var older []*mapper.MappedMessage
					for _, cm := range all {
						if cm.Message.MsgID < beforeID {
							older = append(older, cm)
						}
					}
					if len(older) > limit {
						hasBefore = true
						sel = older[len(older)-limit:]
					} else {
						sel = older
					}
					hasAfter = len(sel) > 0
				} else {
					hasBefore = len(all) > limit
					sel = all[len(all)-limit:]
				}
				var minID, maxID int64
				if len(sel) > 0 {
					minID = sel[0].Message.MsgID
					maxID = sel[len(sel)-1].Message.MsgID
				}
				return mtproto.PostCommentsResult{
					DiscussionSessionID: discID,
					DiscussionRootMsgID: 800,
					Comments:            sel,
					TotalCount:          len(all),
					HasMoreBefore:       hasBefore,
					HasMoreAfter:        hasAfter,
					NextOffsetID:        minID,
					AfterOffsetID:       maxID,
				}, nil
			},
		}
		_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

		type respWrap struct {
			Data struct {
				Items                   []model.Message  `json:"items"`
				Pagination              model.Pagination `json:"pagination"`
				DiscussionSessionID     string           `json:"discussionSessionID"`
				DiscussionRootMessageID string           `json:"discussionRootMessageID"`
			} `json:"data"`
		}

		// M1: 0-comment post still returns authoritative discussionSessionID & discussionRootMessageID!
		code, emptyBody := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "302", "limit": 50})
		if code != http.StatusOK {
			t.Fatalf("empty post.comments = (%d, %s)", code, emptyBody)
		}
		var emptyResp respWrap
		_ = json.Unmarshal(emptyBody, &emptyResp)
		if emptyResp.Data.DiscussionSessionID != discID || emptyResp.Data.DiscussionRootMessageID != "805" || len(emptyResp.Data.Items) != 0 {
			t.Fatalf("M1 violation on empty post: %+v", emptyResp.Data)
		}

		// M2: Page 1 (901..950) -> Page 2 (851..900) -> Page 3 (801..850, has_more_before=false!) -> Forward (851..900) -> Forward (901..950, has_more_after=false!)
		code, b1 := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "301", "limit": 50})
		if code != http.StatusOK {
			t.Fatalf("p1 = (%d, %s)", code, b1)
		}
		var p1 respWrap
		_ = json.Unmarshal(b1, &p1)
		if p1.Data.DiscussionRootMessageID != "800" || len(p1.Data.Items) != 50 || p1.Data.Items[0].ID != "901" || p1.Data.Items[49].ID != "950" || !p1.Data.Pagination.HasMoreBefore || p1.Data.Pagination.HasMoreAfter {
			t.Fatalf("M2 p1 unexpected: first=%s last=%s pag=%+v", p1.Data.Items[0].ID, p1.Data.Items[len(p1.Data.Items)-1].ID, p1.Data.Pagination)
		}

		code, b2 := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "301", "before": p1.Data.Pagination.BeforeCursor, "limit": 50})
		if code != http.StatusOK {
			t.Fatalf("p2 = (%d, %s)", code, b2)
		}
		var p2 respWrap
		_ = json.Unmarshal(b2, &p2)
		if len(p2.Data.Items) != 50 || p2.Data.Items[0].ID != "851" || p2.Data.Items[49].ID != "900" || !p2.Data.Pagination.HasMoreBefore || !p2.Data.Pagination.HasMoreAfter || p2.Data.Pagination.AfterCursor == "" {
			t.Fatalf("M2 p2 unexpected: pag=%+v", p2.Data.Pagination)
		}

		code, b3 := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "301", "before": p2.Data.Pagination.BeforeCursor, "limit": 50})
		if code != http.StatusOK {
			t.Fatalf("p3 = (%d, %s)", code, b3)
		}
		var p3 respWrap
		_ = json.Unmarshal(b3, &p3)
		if len(p3.Data.Items) != 50 || p3.Data.Items[0].ID != "801" || p3.Data.Items[49].ID != "850" || p3.Data.Pagination.HasMoreBefore || !p3.Data.Pagination.HasMoreAfter || p3.Data.Pagination.AfterCursor == "" {
			t.Fatalf("M2 p3 unexpected (must close has_more_before on exact final page): pag=%+v", p3.Data.Pagination)
		}

		// Forward from page 3 via after_cursor MUST return 851..900!
		code, bf1 := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "301", "after": p3.Data.Pagination.AfterCursor, "limit": 50})
		if code != http.StatusOK {
			t.Fatalf("fwd1 = (%d, %s)", code, bf1)
		}
		var pf1 respWrap
		_ = json.Unmarshal(bf1, &pf1)
		if len(pf1.Data.Items) != 50 || pf1.Data.Items[0].ID != "851" || pf1.Data.Items[49].ID != "900" || !pf1.Data.Pagination.HasMoreAfter || !pf1.Data.Pagination.HasMoreBefore {
			t.Fatalf("M2 forward1 unexpected: first=%s last=%s pag=%+v", pf1.Data.Items[0].ID, pf1.Data.Items[len(pf1.Data.Items)-1].ID, pf1.Data.Pagination)
		}

		// Forward from page 2 via after_cursor MUST return 901..950 with has_more_after=false!
		code, bf2 := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "301", "after": pf1.Data.Pagination.AfterCursor, "limit": 50})
		if code != http.StatusOK {
			t.Fatalf("fwd2 = (%d, %s)", code, bf2)
		}
		var pf2 respWrap
		_ = json.Unmarshal(bf2, &pf2)
		if len(pf2.Data.Items) != 50 || pf2.Data.Items[0].ID != "901" || pf2.Data.Items[49].ID != "950" || pf2.Data.Pagination.HasMoreAfter || !pf2.Data.Pagination.HasMoreBefore {
			t.Fatalf("M2 forward2 unexpected: first=%s last=%s pag=%+v", pf2.Data.Items[0].ID, pf2.Data.Items[len(pf2.Data.Items)-1].ID, pf2.Data.Pagination)
		}
	})

	t.Run("M3+MinRx+M5: UpdateMessagePoll updates ALL poll_id copies with message.updated, Min reactions preserve chosen, and RevotingDisabled rejects locally", func(t *testing.T) {
		morningSrv, getEvents := startCaptureMorningServer(t)
		broadcastID := "-1001987654321"
		discID := "-1001987654322"

		chanPollPayload, _ := json.Marshal(contract.MessagePayloadEnvelope{
			Telegram: &contract.MessagePayload{
				Views: 500,
				Poll: &contract.MessagePoll{
					PollID:           "9001",
					Question:         "Release day?",
					TotalVoters:      2,
					RevotingDisabled: true,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "Mon", VoterCount: 1, Chosen: true},
						{OptionID: "1", Text: "Tue", VoterCount: 1, Chosen: false},
					},
				},
			},
		})
		discPollPayload, _ := json.Marshal(contract.MessagePayloadEnvelope{
			Telegram: &contract.MessagePayload{
				Poll: &contract.MessagePoll{
					PollID:           "9001",
					Question:         "Release day?",
					TotalVoters:      2,
					RevotingDisabled: true,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "Mon", VoterCount: 1, Chosen: true},
						{OptionID: "1", Text: "Tue", VoterCount: 1, Chosen: false},
					},
				},
			},
		})
		unvotedLockedPayload, _ := json.Marshal(contract.MessagePayloadEnvelope{
			Telegram: &contract.MessagePayload{
				Poll: &contract.MessagePoll{
					PollID:           "9009",
					Question:         "One shot?",
					TotalVoters:      0,
					RevotingDisabled: true,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "Yes", VoterCount: 0, Chosen: false},
						{OptionID: "1", Text: "No", VoterCount: 0, Chosen: false},
					},
				},
			},
		})

		var voteCalls atomic.Int32
		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected},
			dialogs: mtproto.DialogsResult{
				Conversations: []store.ConversationRecord{
					{SessionID: broadcastID, ChatType: contract.ChatTypeChannel, TGID: 1987654321, Title: "News", LastMsgID: 302, LastMsgTimeMS: ts},
					{SessionID: discID, ChatType: contract.ChatTypeSupergroup, TGID: 1987654322, Title: "News Chat", LastMsgID: 800, LastMsgTimeMS: ts},
				},
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: broadcastID}, Message: store.MessageRecord{SessionID: broadcastID, MsgID: 301, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeOther, Visible: true, Content: "[Poll]", PayloadJSON: string(chanPollPayload)}},
					{Conversation: store.ConversationRecord{SessionID: broadcastID}, Message: store.MessageRecord{SessionID: broadcastID, MsgID: 302, IsChannelBox: true, TimestampMS: ts + 1000, MsgType: model.MessageTypeOther, Visible: true, Content: "[Poll]", PayloadJSON: string(unvotedLockedPayload)}},
					{Conversation: store.ConversationRecord{SessionID: discID}, Message: store.MessageRecord{SessionID: discID, MsgID: 800, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeOther, Visible: true, Content: "[Poll]", PayloadJSON: string(discPollPayload)}},
				},
			},
			votePollFn: func(_ context.Context, _ string, _ int64, optionIDs []string) (*mapper.PollPayload, error) {
				voteCalls.Add(1)
				return &mapper.PollPayload{
					PollID:           "9009",
					Question:         "One shot?",
					TotalVoters:      1,
					RevotingDisabled: true,
					CorrectOptionIDs: []string{},
					Options: []contract.MessagePollOption{
						{OptionID: "0", Text: "Yes", VoterCount: 1, Chosen: len(optionIDs) == 1 && optionIDs[0] == "0"},
						{OptionID: "1", Text: "No", VoterCount: 0, Chosen: false},
					},
				}, nil
			},
		}

		st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(o *tgchannel.UserServiceOptions) {
			o.MorningURL = morningSrv.URL
			o.MorningKey = "test-key"
		})
		runCtx, runCancel := context.WithCancel(ctx)
		defer runCancel()
		go func() { _ = svc.Service().Run(runCtx) }()

		// Wait until service registers so ReportEvents delivers to morningSrv.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if svc.Service().ChannelID() != "" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		backend.mu.RLock()
		cb := backend.cb
		backend.mu.RUnlock()

		// M3: PollID-only Min=true UpdateMessagePoll MUST update BOTH broadcast post 301 and discussion root 800
		// while preserving Views=500 & Chosen=true, AND emit message.updated for BOTH copies!
		if err := cb.OnPollUpdated(ctx, mtproto.PollUpdate{
			PollID:         "9001",
			Min:            true,
			TotalVoters:    7,
			HasTotalVoters: true,
			OptionResults: []mtproto.PollOptionResult{
				{OptionID: "0", VoterCount: 5, Chosen: false},
				{OptionID: "1", VoterCount: 2, Chosen: false},
			},
		}); err != nil {
			t.Fatalf("OnPollUpdated: %v", err)
		}

		recCh, _, _ := st.GetMessage(ctx, broadcastID, 301)
		recDisc, _, _ := st.GetMessage(ctx, discID, 800)
		for _, pair := range []struct {
			name string
			rec  store.MessageRecord
		}{{"channel_301", recCh}, {"disc_800", recDisc}} {
			var env contract.MessagePayloadEnvelope
			_ = json.Unmarshal([]byte(pair.rec.PayloadJSON), &env)
			if env.Telegram == nil || env.Telegram.Poll == nil || env.Telegram.Poll.TotalVoters != 7 || !env.Telegram.Poll.Options[0].Chosen {
				t.Fatalf("M3 violation on %s: got %s", pair.name, pair.rec.PayloadJSON)
			}
		}
		if !strings.Contains(recCh.PayloadJSON, `"views":500`) {
			t.Fatalf("M3 violation: channel post views lost: %s", recCh.PayloadJSON)
		}

		// Verify BOTH message.updated events were delivered to receiver!
		svc.FlushEvents(ctx)
		var sawCh301, sawDisc800 bool
		for _, ev := range getEvents() {
			if ev.Type != "message.updated" {
				continue
			}
			var m model.Message
			if json.Unmarshal(ev.Data, &m) == nil {
				if m.SessionID == broadcastID && m.ID == "301" {
					sawCh301 = true
				}
				if m.SessionID == discID && m.ID == "800" {
					sawDisc800 = true
				}
			}
		}
		if !sawCh301 || !sawDisc800 {
			t.Fatalf("M3 violation: expected message.updated for both copies (ch301=%v, disc800=%v)", sawCh301, sawDisc800)
		}

		// M5: Already-voted RevotingDisabled poll MUST reject locally with 400 and ZERO VotePoll calls!
		code, _ := callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": broadcastID,
			"messageID": "301",
			"optionIds": []string{},
		})
		if code != http.StatusBadRequest || voteCalls.Load() != 0 {
			t.Fatalf("M5 violation retract on voted revotingDisabled: code=%d voteCalls=%d", code, voteCalls.Load())
		}
		code, _ = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": broadcastID,
			"messageID": "301",
			"optionIds": []string{"1"},
		})
		if code != http.StatusBadRequest || voteCalls.Load() != 0 {
			t.Fatalf("M5 violation revote on voted revotingDisabled: code=%d voteCalls=%d", code, voteCalls.Load())
		}
		// Unvoted RevotingDisabled poll allows first vote!
		code, _ = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": broadcastID,
			"messageID": "302",
			"optionIds": []string{"0"},
		})
		if code != http.StatusOK || voteCalls.Load() != 1 {
			t.Fatalf("M5 violation first vote on unvoted revotingDisabled: code=%d voteCalls=%d", code, voteCalls.Load())
		}
		// Second attempt after first vote MUST be rejected locally!
		code, _ = callUserToolJSON(t, svc.Service(), "poll.vote", map[string]any{
			"sessionID": broadcastID,
			"messageID": "302",
			"optionIds": []string{},
		})
		if code != http.StatusBadRequest || voteCalls.Load() != 1 {
			t.Fatalf("M5 violation retract after first vote on revotingDisabled: code=%d voteCalls=%d", code, voteCalls.Load())
		}

		// Min reactions preserve local chosen=true!
		if err := cb.OnReactionsUpdated(ctx, broadcastID, 301, []contract.MessageReaction{{Emoji: "👍", Count: 2, Chosen: true}}, false); err != nil {
			t.Fatalf("OnReactionsUpdated full: %v", err)
		}
		if err := cb.OnReactionsUpdated(ctx, broadcastID, 301, []contract.MessageReaction{{Emoji: "👍", Count: 3, Chosen: false}}, true); err != nil {
			t.Fatalf("OnReactionsUpdated min: %v", err)
		}
		recRx, _, _ := st.GetMessage(ctx, broadcastID, 301)
		var envRx contract.MessagePayloadEnvelope
		_ = json.Unmarshal([]byte(recRx.PayloadJSON), &envRx)
		if len(envRx.Telegram.Reactions) != 1 || envRx.Telegram.Reactions[0].Count != 3 || !envRx.Telegram.Reactions[0].Chosen {
			t.Fatalf("Min reactions violation: expected count=3 chosen=true, got %+v", envRx.Telegram.Reactions)
		}
	})

	t.Run("M6: post.comments discovering new discussion group emits contiguous sync.delta without seq jump", func(t *testing.T) {
		morningSrv, getEvents := startCaptureMorningServer(t)
		broadcastID := "-1001987654321"
		discID := "-1001987654322"

		backend := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice"},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected},
			dialogs: mtproto.DialogsResult{
				Conversations: []store.ConversationRecord{
					{SessionID: broadcastID, ChatType: contract.ChatTypeChannel, TGID: 1987654321, Title: "News", MemberCount: 100, MembersPartial: true, LastMsgID: 301, LastMsgTimeMS: ts},
				},
				Messages: []*mapper.MappedMessage{
					{Conversation: store.ConversationRecord{SessionID: broadcastID}, Message: store.MessageRecord{SessionID: broadcastID, MsgID: 301, IsChannelBox: true, TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "post"}},
				},
			},
			fetchPostCommentsFn: func(_ context.Context, _ string, _ int64, _ int64, _ int64, _ int) (mtproto.PostCommentsResult, error) {
				conv := store.ConversationRecord{
					SessionID:      discID,
					ChatType:       contract.ChatTypeSupergroup,
					TGID:           1987654322,
					Title:          "News Chat",
					MembersPartial: true,
					CanPost:        true,
				}
				return mtproto.PostCommentsResult{
					DiscussionSessionID:    discID,
					DiscussionRootMsgID:    800,
					DiscussionConversation: &conv,
					Comments: []*mapper.MappedMessage{
						{
							Conversation: conv,
							Message:      store.MessageRecord{SessionID: discID, MsgID: 801, IsChannelBox: true, SenderID: "10001", SenderName: "Bob", TimestampMS: ts + 1000, MsgType: model.MessageTypeText, Visible: true, Content: "hi"},
						},
					},
					TotalCount: 1,
				}, nil
			},
		}

		st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, func(o *tgchannel.UserServiceOptions) {
			o.MorningURL = morningSrv.URL
			o.MorningKey = "test-key"
		})
		runCtx, runCancel := context.WithCancel(ctx)
		defer runCancel()
		go func() { _ = svc.Service().Run(runCtx) }()

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if svc.Service().ChannelID() != "" {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		seqBefore, _ := st.DirectorySeq(ctx)

		// First post.comments discovers discID (seq+1) and links broadcastID (seq+2) -> MUST emit contiguous sync.delta!
		code, body := callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "301"})
		if code != http.StatusOK {
			t.Fatalf("post.comments first = (%d, %s)", code, body)
		}
		seqAfter1, _ := st.DirectorySeq(ctx)
		if seqAfter1 != seqBefore+2 {
			t.Fatalf("expected DirectorySeq %d -> %d, got %d", seqBefore, seqBefore+2, seqAfter1)
		}

		// Second post.comments call MUST NOT bump DirectorySeq again!
		code, _ = callUserToolJSON(t, svc.Service(), "post.comments", map[string]any{"sessionID": broadcastID, "messageID": "301"})
		if code != http.StatusOK {
			t.Fatalf("post.comments second = %d", code)
		}
		seqAfter2, _ := st.DirectorySeq(ctx)
		if seqAfter2 != seqAfter1 {
			t.Fatalf("M6 violation: repeat post.comments bumped DirectorySeq %d -> %d", seqAfter1, seqAfter2)
		}

		// Subsequent contact change bumps seqAfter1 -> seqAfter1+1
		backend.mu.RLock()
		onUser := backend.cb.OnUserUpdated
		backend.mu.RUnlock()
		if err := onUser(ctx, store.UserRecord{UserID: "10009", FirstName: "Dan", IsContact: true}); err != nil {
			t.Fatalf("onUserUpdated: %v", err)
		}
		svc.FlushEvents(ctx)

		var deltaSeqs []int64
		for _, ev := range getEvents() {
			if ev.Type != "sync.delta" {
				continue
			}
			var d model.SyncDelta
			if json.Unmarshal(ev.Data, &d) == nil {
				deltaSeqs = append(deltaSeqs, d.Seq)
			}
		}
		wantSeqs := []int64{seqBefore + 1, seqBefore + 2, seqBefore + 3}
		if len(deltaSeqs) != len(wantSeqs) {
			t.Fatalf("M6 violation: expected contiguous sync.delta seqs %v, got %v", wantSeqs, deltaSeqs)
		}
		for i := range wantSeqs {
			if deltaSeqs[i] != wantSeqs[i] {
				t.Fatalf("M6 violation: sync.delta[%d].Seq = %d, want %d (all=%v)", i, deltaSeqs[i], wantSeqs[i], deltaSeqs)
			}
		}
	})
}

func TestUserSessionHistorySyncAndBotCommands(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 27, 4, 0, 0, 0, time.UTC)
	oldestMS := now.Add(-2 * time.Hour).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:     "10001",
					ChatType:      contract.ChatTypePrivate,
					TGID:          10001,
					PeerUserID:    "10001",
					Title:         "Bob Lin",
					CanPost:       true,
					LastMsgID:     101,
					LastMsgTimeMS: now.UnixMilli(),
				},
				{
					SessionID:     "10003",
					ChatType:      contract.ChatTypeBot,
					TGID:          10003,
					PeerUserID:    "10003",
					Title:         "Helper Bot",
					Username:      "helper_bot",
					CanPost:       true,
					LastMsgID:     401,
					LastMsgTimeMS: now.UnixMilli(),
				},
			},
			Messages: []*mapper.MappedMessage{
				{
					Conversation: store.ConversationRecord{SessionID: "10001"},
					Message:      store.MessageRecord{SessionID: "10001", MsgID: 100, SenderID: "10001", TimestampMS: oldestMS, MsgType: model.MessageTypeText, Visible: true, Content: "oldest"},
				},
				{
					Conversation: store.ConversationRecord{SessionID: "10003"},
					Message:      store.MessageRecord{SessionID: "10003", MsgID: 401, SenderID: "10003", TimestampMS: oldestMS, MsgType: model.MessageTypeText, Visible: true, Content: "bot"},
				},
			},
		},
		botCmds: map[string][]contract.BotCommand{
			"10003": {
				{Command: "deploy", Description: "Trigger release deployment"},
				{Command: "status", Description: "Check service health"},
			},
		},
	}

	st, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)
	markThreadCovered(t, st, "10001", 0, 100, 101, false)
	markThreadCovered(t, st, "10003", 0, 1, 401, true)

	// 1. session.list carries real HistorySync watermark & state.
	code, body := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{"limit": 10})
	if code != http.StatusOK {
		t.Fatalf("session.list = (%d, %s)", code, body)
	}
	var listWrap struct {
		Data model.SessionPage `json:"data"`
	}
	if err := json.Unmarshal(body, &listWrap); err != nil {
		t.Fatalf("unmarshal session.list: %v", err)
	}
	byID := make(map[string]contract.SessionPayload, len(listWrap.Data.Items))
	for _, s := range listWrap.Data.Items {
		var env contract.SessionPayloadEnvelope
		if err := json.Unmarshal(s.Payload, &env); err != nil || env.Telegram == nil {
			t.Fatalf("unmarshal session %s payload: %v", s.ID, err)
		}
		byID[s.ID] = *env.Telegram
	}
	if byID["10001"].HistorySync == nil || byID["10001"].HistorySync.State != contract.HistorySyncStateIdle || byID["10001"].HistorySync.OldestMessageTime != "2026-12-27T02:00:00Z" {
		t.Fatalf("unexpected 10001 historySync: %+v", byID["10001"].HistorySync)
	}
	if byID["10003"].HistorySync == nil || byID["10003"].HistorySync.State != contract.HistorySyncStateComplete {
		t.Fatalf("unexpected 10003 historySync: %+v", byID["10003"].HistorySync)
	}

	// 2. session.get on User -> Bot chat populates BotCommands and caches them in memory.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": "10003"})
	if code != http.StatusOK {
		t.Fatalf("session.get(10003) = (%d, %s)", code, body)
	}
	var botSessWrap struct {
		Data model.Session `json:"data"`
	}
	if err := json.Unmarshal(body, &botSessWrap); err != nil {
		t.Fatalf("unmarshal session.get: %v", err)
	}
	var botEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(botSessWrap.Data.Payload, &botEnv); err != nil || botEnv.Telegram == nil {
		t.Fatalf("unmarshal bot session payload: %v", err)
	}
	if len(botEnv.Telegram.BotCommands) != 2 || botEnv.Telegram.BotCommands[0].Command != "deploy" {
		t.Fatalf("expected botCommands on session.get(10003), got %+v", botEnv.Telegram.BotCommands)
	}
	if backend.fetchBotCommandsCalls.Load() != 1 {
		t.Fatalf("expected 1 FetchBotCommands call, got %d", backend.fetchBotCommandsCalls.Load())
	}

	// Second call hits in-memory cache (still 1 backend call).
	code, _ = callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": "10003"})
	if code != http.StatusOK || backend.fetchBotCommandsCalls.Load() != 1 {
		t.Fatalf("expected cached FetchBotCommands (code=%d calls=%d)", code, backend.fetchBotCommandsCalls.Load())
	}

	// 3. auth_expired and frozen skip FetchBotCommands gracefully without failing session.get.
	for _, degradedState := range []string{contract.ConnectionStateAuthExpired, contract.ConnectionStateFrozen} {
		backendDegraded := &fakeUserBackend{
			self:  mtproto.UserProfile{ID: 987654321, Username: "alice"},
			state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected},
			dialogs: mtproto.DialogsResult{
				Conversations: []store.ConversationRecord{
					{
						SessionID:  "10004",
						ChatType:   contract.ChatTypeBot,
						TGID:       10004,
						PeerUserID: "10004",
						Title:      "Ops Bot",
						CanPost:    true,
					},
				},
			},
			fetchBotCommandsFn: func(_ context.Context, _ tgid.Peer) ([]contract.BotCommand, error) {
				return nil, errors.New("should not be called while " + degradedState)
			},
		}
		_, svcDegraded := newTestUserHarness(t, backendDegraded, func() time.Time { return now }, nil)
		backendDegraded.mu.RLock()
		onState := backendDegraded.cb.OnStateChanged
		backendDegraded.mu.RUnlock()
		onState(mtproto.BackendState{ConnectionState: degradedState, StateDetail: degradedState})

		code, body = callUserToolJSON(t, svcDegraded.Service(), model.ToolSessionGet, map[string]any{"sessionID": "10004"})
		if code != http.StatusOK {
			t.Fatalf("session.get under %s must still succeed, got (%d, %s)", degradedState, code, body)
		}
		if backendDegraded.fetchBotCommandsCalls.Load() != 0 {
			t.Fatalf("expected 0 FetchBotCommands calls under %s, got %d", degradedState, backendDegraded.fetchBotCommandsCalls.Load())
		}
	}
}

func TestUserServiceSessionGetBotCommandsGroupAndSupergroup(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice"},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:  "10001",
					ChatType:   contract.ChatTypePrivate,
					TGID:       10001,
					PeerUserID: "10001",
					Title:      "Bob",
					CanPost:    true,
				},
				{
					SessionID: "-55555",
					ChatType:  contract.ChatTypeGroup,
					TGID:      55555,
					Title:     "Basic Group",
					CanPost:   true,
				},
				{
					SessionID: "-1001234567890",
					ChatType:  contract.ChatTypeSupergroup,
					TGID:      1234567890,
					Title:     "Eng Supergroup",
					CanPost:   true,
				},
				{
					SessionID: "-1001987654321",
					ChatType:  contract.ChatTypeChannel,
					TGID:      1987654321,
					Title:     "Broadcast Channel",
					CanPost:   false,
				},
			},
		},
		botCmds: map[string][]contract.BotCommand{
			"-55555": {
				{Command: "ping", Description: "Ping basic group bot", BotUsername: "group_bot"},
			},
			"-1001234567890": {
				{Command: "status", Description: "Check status", BotUsername: "helper_bot"},
				{Command: "deploy", Description: "Trigger deploy", BotUsername: "helper_bot"},
			},
		},
	}

	_, svc := newTestUserHarness(t, backend, func() time.Time { return now }, nil)

	// Private and broadcast channel MUST NOT invoke FetchBotCommands.
	for _, sid := range []string{"10001", "-1001987654321"} {
		code, body := callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": sid})
		if code != http.StatusOK {
			t.Fatalf("session.get(%s) = (%d, %s)", sid, code, body)
		}
	}
	if backend.fetchBotCommandsCalls.Load() != 0 {
		t.Fatalf("private/channel session.get called FetchBotCommands %d times, want 0", backend.fetchBotCommandsCalls.Load())
	}

	// Basic group (-55555) fetches and caches bot commands with BotUsername.
	code, body := callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": "-55555"})
	if code != http.StatusOK {
		t.Fatalf("session.get(-55555) = (%d, %s)", code, body)
	}
	var grpWrap struct {
		Data model.Session `json:"data"`
	}
	if err := json.Unmarshal(body, &grpWrap); err != nil {
		t.Fatalf("unmarshal group session: %v", err)
	}
	var grpEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(grpWrap.Data.Payload, &grpEnv); err != nil || grpEnv.Telegram == nil {
		t.Fatalf("unmarshal group payload: %v", err)
	}
	if len(grpEnv.Telegram.BotCommands) != 1 || grpEnv.Telegram.BotCommands[0].BotUsername != "group_bot" {
		t.Fatalf("unexpected group botCommands: %+v", grpEnv.Telegram.BotCommands)
	}
	if backend.fetchBotCommandsCalls.Load() != 1 {
		t.Fatalf("expected 1 FetchBotCommands call after group, got %d", backend.fetchBotCommandsCalls.Load())
	}

	// Supergroup (-1001234567890) fetches and caches bot commands with BotUsername.
	code, body = callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": "-1001234567890"})
	if code != http.StatusOK {
		t.Fatalf("session.get(-1001234567890) = (%d, %s)", code, body)
	}
	var sgWrap struct {
		Data model.Session `json:"data"`
	}
	if err := json.Unmarshal(body, &sgWrap); err != nil {
		t.Fatalf("unmarshal supergroup session: %v", err)
	}
	var sgEnv contract.SessionPayloadEnvelope
	if err := json.Unmarshal(sgWrap.Data.Payload, &sgEnv); err != nil || sgEnv.Telegram == nil {
		t.Fatalf("unmarshal supergroup payload: %v", err)
	}
	if len(sgEnv.Telegram.BotCommands) != 2 || sgEnv.Telegram.BotCommands[0].BotUsername != "helper_bot" {
		t.Fatalf("unexpected supergroup botCommands: %+v", sgEnv.Telegram.BotCommands)
	}
	if backend.fetchBotCommandsCalls.Load() != 2 {
		t.Fatalf("expected 2 FetchBotCommands calls after supergroup, got %d", backend.fetchBotCommandsCalls.Load())
	}

	// Repeat call for supergroup hits cache.
	code, _ = callUserToolJSON(t, svc.Service(), model.ToolSessionGet, map[string]any{"sessionID": "-1001234567890"})
	if code != http.StatusOK || backend.fetchBotCommandsCalls.Load() != 2 {
		t.Fatalf("expected cached supergroup FetchBotCommands (code=%d calls=%d)", code, backend.fetchBotCommandsCalls.Load())
	}
}
