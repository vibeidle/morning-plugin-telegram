//go:build testdouble

package mtproto

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// SyntheticUserBackend is a pure in-memory UserBackend compiled ONLY under `//go:build testdouble` (P5).
// It provides deterministic contacts, groups (with complete member rosters for M7), forum topics,
// folders, messages, media streams, and supports C7 (triggering a real contact update after the 2nd sync.pull).
type SyntheticUserBackend struct {
	mu       sync.RWMutex
	cb       UpdateCallbacks
	self     UserProfile
	state    BackendState
	nextID   atomic.Int64
	stopCh   chan struct{}
	stopOnce sync.Once
	mediaReg mapper.MediaRegistrar
	st       *store.Store

	bobRevision  int
	history      map[string][]*mapper.MappedMessage
	postComments map[string][]*mapper.MappedMessage
	polls        map[string]*mapper.PollPayload
	reactions    map[string][]contract.MessageReaction
}

var _ UserBackend = (*SyntheticUserBackend)(nil)

// NewSyntheticUserBackend creates a deterministic local testdouble UserBackend.
func NewSyntheticUserBackend(boundTGID int64, mediaReg mapper.MediaRegistrar) *SyntheticUserBackend {
	if boundTGID <= 0 {
		boundTGID = 987654321
	}
	b := &SyntheticUserBackend{
		self: UserProfile{
			ID:          boundTGID,
			Username:    "alice_chen",
			FirstName:   "Alice",
			LastName:    "Chen",
			Phone:       "+8613800131234",
			PhoneMasked: "+86***1234",
			Premium:     true,
			DCID:        5,
		},
		state: BackendState{
			ConnectionState: contract.ConnectionStateConnected,
			DCID:            5,
		},
		stopCh:       make(chan struct{}),
		mediaReg:     mediaReg,
		history:      make(map[string][]*mapper.MappedMessage),
		postComments: make(map[string][]*mapper.MappedMessage),
		polls:        make(map[string]*mapper.PollPayload),
		reactions:    make(map[string][]contract.MessageReaction),
	}
	b.nextID.Store(850)
	return b
}

func (b *SyntheticUserBackend) SetCallbacks(cb UpdateCallbacks) {
	b.mu.Lock()
	b.cb = cb
	b.mu.Unlock()
}

func (b *SyntheticUserBackend) Start(_ context.Context) error {
	b.mu.RLock()
	cb := b.cb.OnStateChanged
	st := b.state
	b.mu.RUnlock()
	if cb != nil {
		cb(st)
	}
	return nil
}

func (b *SyntheticUserBackend) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-b.stopCh:
		return nil
	}
}

func (b *SyntheticUserBackend) Close() error {
	b.stopOnce.Do(func() { close(b.stopCh) })
	return nil
}

func (b *SyntheticUserBackend) Self() *UserProfile {
	b.mu.RLock()
	defer b.mu.RUnlock()
	cp := b.self
	return &cp
}

func (b *SyntheticUserBackend) State() BackendState {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.state
}

type syntheticMediaDownloader struct{}

func (syntheticMediaDownloader) DownloadChunk(_ context.Context, _ store.MediaAssetRecord, offset, expectedLen int64) ([]byte, error) {
	data := bytes.Repeat([]byte("TG_SYNTH_MEDIA_"), 128)
	if offset < 0 || offset >= int64(len(data)) {
		return nil, io.EOF
	}
	end := int64(len(data))
	if expectedLen > 0 && offset+expectedLen < end {
		end = offset + expectedLen
	}
	out := make([]byte, end-offset)
	copy(out, data[offset:end])
	return out, nil
}

func (syntheticMediaDownloader) DownloadToWriterAt(_ context.Context, _ store.MediaAssetRecord, w io.WriterAt) (int64, error) {
	data := bytes.Repeat([]byte("TG_SYNTH_MEDIA_"), 128)
	n, err := w.WriteAt(data, 0)
	return int64(n), err
}

func (b *SyntheticUserBackend) MediaFetchers() (media.SourceFetcher, media.StreamFetcher) {
	f := &media.MTProtoFetcher{Downloader: syntheticMediaDownloader{}}
	return f, f
}

func (b *SyntheticUserBackend) SyncDialogs(ctx context.Context, _ int) (DialogsResult, error) {
	now := time.Now().UTC().Truncate(time.Second)
	tsOld := now.Add(-30 * time.Minute)
	tsRecent := now.Add(-20 * time.Minute) // > 10m so bootstrap never emits R5 message.created

	ents := tg.Entities{
		Users: map[int64]*tg.User{
			10001: {ID: 10001, FirstName: "Bob", LastName: "Lin", Username: "bob_lin", Phone: "+8613900001001", Contact: true, MutualContact: true},
			10002: {ID: 10002, FirstName: "Carol", LastName: "Wu", Username: "carol_wu", Phone: "+8613900001002", Contact: true},
			10003: {ID: 10003, FirstName: "Helper", Username: "helper_bot", Bot: true},
		},
		Channels: map[int64]*tg.Channel{
			1234567890: {ID: 1234567890, Title: "Engineering Forum", Username: "eng_forum", Forum: true, ParticipantsCount: 3},
			1987654321: {ID: 1987654321, Title: "Release Announcements", Username: "release_news", Broadcast: true, ParticipantsCount: 120},
			1987654322: {ID: 1987654322, Title: "Release Announcements Chat", Username: "release_chat", ParticipantsCount: 3},
		},
	}

	convs := []store.ConversationRecord{
		{
			SessionID:           "10001",
			ChatType:            contract.ChatTypePrivate,
			TGID:                10001,
			PeerUserID:          "10001",
			Title:               "Bob Lin",
			Username:            "bob_lin",
			CanPost:             true,
			Pinned:              true,
			PinnedOrder:         1,
			LastMsgID:           103,
			LastMsgTimeMS:       tsRecent.UnixMilli(),
			LastMsgPreview:      "Bob Lin: [Poll] Preferred release window?",
			OldestMessageTimeMS: tsOld.UnixMilli(),
			HistoryExhausted:    false,
		},
		{
			SessionID:           "10002",
			ChatType:            contract.ChatTypePrivate,
			TGID:                10002,
			PeerUserID:          "10002",
			Title:               "Carol Wu",
			Username:            "carol_wu",
			CanPost:             true,
			LastMsgID:           201,
			LastMsgTimeMS:       tsOld.UnixMilli(),
			LastMsgPreview:      "Carol Wu: Design spec looks good",
			OldestMessageTimeMS: tsOld.UnixMilli(),
			HistoryExhausted:    true,
		},
		{
			SessionID:           "10003",
			ChatType:            contract.ChatTypeBot,
			TGID:                10003,
			PeerUserID:          "10003",
			Title:               "Helper",
			Username:            "helper_bot",
			CanPost:             true,
			LastMsgID:           401,
			LastMsgTimeMS:       tsOld.UnixMilli(),
			LastMsgPreview:      "Helper: Ready for /deploy, /status, or /help",
			OldestMessageTimeMS: tsOld.UnixMilli(),
			HistoryExhausted:    true,
		},
		{
			SessionID:           "-1001234567890",
			ChatType:            contract.ChatTypeSupergroup,
			TGID:                1234567890,
			Title:               "Engineering Forum",
			Username:            "eng_forum",
			Description:         "Core engineering discussions",
			OwnerID:             strconv.FormatInt(b.self.ID, 10),
			MemberCount:         3,
			MembersPartial:      false,
			CanPost:             true,
			CanPinMessages:      true,
			IsForum:             true,
			LastMsgID:           51,
			LastMsgTimeMS:       tsRecent.UnixMilli(),
			LastMsgPreview:      "Bob Lin: Topic reply ready",
			OldestMessageTimeMS: tsOld.UnixMilli(),
			HistoryExhausted:    true,
		},
		{
			SessionID:                 "-1001987654321",
			ChatType:                  contract.ChatTypeChannel,
			TGID:                      1987654321,
			Title:                     "Release Announcements",
			Username:                  "release_news",
			Description:               "Official release notes",
			MemberCount:               120,
			MembersPartial:            true,
			CanPost:                   false,
			LinkedDiscussionSessionID: "-1001987654322",
			LastMsgID:                 301,
			LastMsgTimeMS:             tsOld.UnixMilli(),
			LastMsgPreview:            "Release Announcements: v0.4.0 shipped",
			OldestMessageTimeMS:       tsOld.UnixMilli(),
			HistoryExhausted:          true,
		},
		{
			SessionID:           "-1001987654322",
			ChatType:            contract.ChatTypeSupergroup,
			TGID:                1987654322,
			Title:               "Release Announcements Chat",
			Username:            "release_chat",
			Description:         "Discussion group for Release Announcements",
			OwnerID:             strconv.FormatInt(b.self.ID, 10),
			MemberCount:         3,
			MembersPartial:      false,
			CanPost:             true,
			LastMsgID:           800,
			LastMsgTimeMS:       tsOld.UnixMilli(),
			LastMsgPreview:      "Release Announcements: v0.4.0 shipped",
			OldestMessageTimeMS: tsOld.UnixMilli(),
			HistoryExhausted:    true,
		},
	}

	users := []store.UserRecord{
		mapper.MapTGUser(ents.Users[10001]),
		mapper.MapTGUser(ents.Users[10002]),
		mapper.MapTGUser(ents.Users[10003]),
	}

	broadcastPost := &tg.Message{
		ID:      301,
		PeerID:  &tg.PeerChannel{ChannelID: 1987654321},
		Date:    int(tsOld.Unix()),
		Message: "v0.4.0 shipped",
	}
	broadcastPost.SetReplies(tg.MessageReplies{
		Comments:  true,
		Replies:   3,
		ChannelID: 1987654322,
	})

	pollMsg := &tg.Message{
		ID:     103,
		PeerID: &tg.PeerUser{UserID: 10001},
		FromID: &tg.PeerUser{UserID: 10001},
		Date:   int(tsRecent.Unix()),
	}
	pollMsg.SetMedia(&tg.MessageMediaPoll{
		Poll: tg.Poll{
			ID:       9001,
			Question: tg.TextWithEntities{Text: "Preferred release window?"},
			Answers: []tg.PollAnswerClass{
				&tg.PollAnswer{Option: []byte("0"), Text: tg.TextWithEntities{Text: "Morning UTC"}},
				&tg.PollAnswer{Option: []byte("1"), Text: tg.TextWithEntities{Text: "Afternoon UTC"}},
			},
		},
		Results: tg.PollResults{
			TotalVoters: 1,
			Results: []tg.PollAnswerVoters{
				{Option: []byte("0"), Voters: 1, Chosen: false},
			},
		},
	})

	discRoot := &tg.Message{
		ID:      800,
		PeerID:  &tg.PeerChannel{ChannelID: 1987654322},
		Date:    int(tsOld.Unix()),
		Message: "v0.4.0 shipped",
	}

	rawMsgs := []*tg.Message{
		{ID: 101, PeerID: &tg.PeerUser{UserID: 10001}, FromID: &tg.PeerUser{UserID: 10001}, Date: int(tsOld.Unix()), Message: "Morning Alice"},
		{ID: 102, PeerID: &tg.PeerUser{UserID: 10001}, FromID: &tg.PeerUser{UserID: 10001}, Date: int(tsRecent.Unix()), Message: "Ship PR #4 today"},
		pollMsg,
		{ID: 201, PeerID: &tg.PeerUser{UserID: 10002}, FromID: &tg.PeerUser{UserID: 10002}, Date: int(tsOld.Unix()), Message: "Design spec looks good"},
		{ID: 401, PeerID: &tg.PeerUser{UserID: 10003}, FromID: &tg.PeerUser{UserID: 10003}, Date: int(tsOld.Unix()), Message: "Ready for /deploy, /status, or /help"},
		{ID: 50, PeerID: &tg.PeerChannel{ChannelID: 1234567890}, FromID: &tg.PeerUser{UserID: 10001}, Date: int(tsOld.Unix()), Message: "General welcome"},
		broadcastPost,
		discRoot,
	}
	topicReply := &tg.Message{
		ID:      51,
		PeerID:  &tg.PeerChannel{ChannelID: 1234567890},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    int(tsRecent.Unix()),
		Message: "Topic reply ready",
	}
	topicReply.SetReplyTo(&tg.MessageReplyHeader{ForumTopic: true, ReplyToMsgID: 50, ReplyToTopID: 0})
	rawMsgs = append(rawMsgs, topicReply)

	mappedMsgs := make([]*mapper.MappedMessage, 0, len(rawMsgs))
	for _, rm := range rawMsgs {
		if mm, err := mapper.MapTGMessage(ctx, rm, ents, b.self.ID, b.self.Username, b.mediaReg); err == nil {
			if mm.Message.SessionID == "-1001987654321" && mm.Message.MsgID == 301 {
				var env contract.MessagePayloadEnvelope
				if json.Unmarshal([]byte(mm.Message.PayloadJSON), &env) == nil && env.Telegram != nil && env.Telegram.Replies != nil {
					env.Telegram.Replies.DiscussionRootMessageID = "800"
					if raw, mErr := json.Marshal(env); mErr == nil {
						mm.Message.PayloadJSON = string(raw)
					}
				}
			}
			mappedMsgs = append(mappedMsgs, mm)
		}
	}

	// Pre-populate synthetic comments in linked discussion group -1001987654322 (M2).
	commentRaw := []*tg.Message{
		{ID: 801, PeerID: &tg.PeerChannel{ChannelID: 1987654322}, FromID: &tg.PeerUser{UserID: 10001}, Date: int(tsOld.Add(1 * time.Minute).Unix()), Message: "Congrats on v0.4.0!"},
		{ID: 802, PeerID: &tg.PeerChannel{ChannelID: 1987654322}, FromID: &tg.PeerUser{UserID: 10002}, Date: int(tsOld.Add(2 * time.Minute).Unix()), Message: "Upgraded smoothly."},
		{ID: 803, PeerID: &tg.PeerChannel{ChannelID: 1987654322}, FromID: &tg.PeerUser{UserID: 10001}, Date: int(tsOld.Add(3 * time.Minute).Unix()), Message: "Zero regressions observed."},
	}
	for _, cm := range commentRaw {
		cm.SetReplyTo(&tg.MessageReplyHeader{ReplyToMsgID: 800})
	}
	var mappedComments []*mapper.MappedMessage
	for _, cm := range commentRaw {
		if mm, err := mapper.MapTGMessage(ctx, cm, ents, b.self.ID, b.self.Username, b.mediaReg); err == nil {
			mappedComments = append(mappedComments, mm)
		}
	}

	// Pre-populate one older history page for session 10001 so sync.conversation has real older data.
	olderMsg := &tg.Message{
		ID:      99,
		PeerID:  &tg.PeerUser{UserID: 10001},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    int(now.Add(-2 * time.Hour).Unix()),
		Message: "Earlier archived message",
	}
	if mm, err := mapper.MapTGMessage(ctx, olderMsg, ents, b.self.ID, b.self.Username, b.mediaReg); err == nil {
		b.mu.Lock()
		b.history["10001"] = []*mapper.MappedMessage{mm}
		b.postComments["-1001987654321:301"] = mappedComments
		b.polls["10001:103"] = &mapper.PollPayload{
			PollID:           "9001",
			Question:         "Preferred release window?",
			Closed:           false,
			MultipleChoice:   false,
			Quiz:             false,
			TotalVoters:      1,
			CorrectOptionIDs: []string{},
			Options: []contract.MessagePollOption{
				{OptionID: "0", Text: "Morning UTC", VoterCount: 1, Chosen: false},
				{OptionID: "1", Text: "Afternoon UTC", VoterCount: 0, Chosen: false},
			},
		}
		b.mu.Unlock()
	}

	return DialogsResult{
		Conversations: convs,
		Users:         users,
		Messages:      mappedMsgs,
	}, nil
}

func (b *SyntheticUserBackend) SyncContacts(_ context.Context) (ContactsResult, error) {
	return ContactsResult{
		Users: []store.UserRecord{
			{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", Phone: "+8613900001001", IsContact: true, IsMutualContact: true},
			{UserID: "10002", FirstName: "Carol", LastName: "Wu", Username: "carol_wu", Phone: "+8613900001002", IsContact: true},
		},
	}, nil
}

func (b *SyntheticUserBackend) SyncFolders(_ context.Context) ([]store.FolderRecord, error) {
	return []store.FolderRecord{
		{
			FolderID:          2,
			Title:             "Work",
			Emoticon:          "💼",
			PinnedSessionIDs:  []string{"10001"},
			IncludeSessionIDs: []string{"10001", "-1001234567890"},
			ExcludeSessionIDs: []string{},
			SortOrder:         1,
		},
	}, nil
}

func (b *SyntheticUserBackend) SyncForumTopics(_ context.Context, peer tgid.Peer, _ int) ([]store.TopicRecord, bool, error) {
	if peer.SessionID() != "-1001234567890" {
		return nil, true, nil
	}
	return []store.TopicRecord{
		{
			SessionID:        "-1001234567890",
			SubsessionID:     "topic:50",
			AnchorMsgID:      50,
			Title:            "MTProto Engine",
			IconColor:        0x6FB9F0,
			UnreadCount:      1,
			ReplyCount:       1,
			LastReplyMsgID:   51,
			LastReplyTimeMS:  time.Now().Add(-20 * time.Minute).UnixMilli(),
			LastReplyPreview: "Bob Lin: Topic reply ready",
			CreatedAtMS:      time.Now().Add(-30 * time.Minute).UnixMilli(),
		},
	}, true, nil
}

func (b *SyntheticUserBackend) FetchHistory(_ context.Context, peer tgid.Peer, subsessionID string, offsetID int, _ int) (HistoryPage, error) {
	b.mu.RLock()
	msgs := b.history[peer.SessionID()]
	b.mu.RUnlock()
	matchSub := subsessionID
	if matchSub == store.GeneralTopicSubsessionID {
		matchSub = ""
	}
	var filtered []*mapper.MappedMessage
	minID := 0
	var rawMin, rawMax int64
	for _, m := range msgs {
		if subsessionID != "" && m.Message.SubsessionID != matchSub {
			continue
		}
		if offsetID == 0 || int(m.Message.MsgID) < offsetID {
			filtered = append(filtered, m)
			id := m.Message.MsgID
			if minID == 0 || int(id) < minID {
				minID = int(id)
			}
			if rawMin == 0 || id < rawMin {
				rawMin = id
			}
			if id > rawMax {
				rawMax = id
			}
		}
	}
	return HistoryPage{
		Messages:   filtered,
		Exhausted:  true,
		NextID:     minID,
		RawMinID:   rawMin,
		RawMaxID:   rawMax,
		RawCount:   len(filtered),
		IsNonSlice: true,
	}, nil
}

func (b *SyntheticUserBackend) FetchPostComments(_ context.Context, channelSessionID string, postMsgID int64, beforeID int64, afterID int64, limit int) (PostCommentsResult, error) {
	if beforeID > 0 && afterID > 0 {
		return PostCommentsResult{}, fmt.Errorf("beforeID and afterID are mutually exclusive")
	}
	key := fmt.Sprintf("%s:%d", channelSessionID, postMsgID)
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	b.mu.RLock()
	all := append([]*mapper.MappedMessage(nil), b.postComments[key]...)
	b.mu.RUnlock()
	if len(all) == 0 {
		return PostCommentsResult{}, fmt.Errorf("no discussion comments for %s:%d", channelSessionID, postMsgID)
	}
	// Ensure ascending chronological order by MsgID.
	slices.SortFunc(all, func(a, b *mapper.MappedMessage) int {
		if a.Message.MsgID < b.Message.MsgID {
			return -1
		}
		if a.Message.MsgID > b.Message.MsgID {
			return 1
		}
		return 0
	})

	var (
		selected      []*mapper.MappedMessage
		hasMoreBefore bool
		hasMoreAfter  bool
	)
	if afterID > 0 {
		var newer []*mapper.MappedMessage
		hasOlder := false
		for _, cm := range all {
			if cm.Message.MsgID > afterID {
				newer = append(newer, cm)
			} else {
				hasOlder = true
			}
		}
		if len(newer) > limit {
			hasMoreAfter = true
			selected = newer[:limit]
		} else {
			selected = newer
		}
		hasMoreBefore = hasOlder && len(selected) > 0
	} else if beforeID > 0 {
		var older []*mapper.MappedMessage
		hasNewer := false
		for _, cm := range all {
			if cm.Message.MsgID < beforeID {
				older = append(older, cm)
			} else {
				hasNewer = true
			}
		}
		if len(older) > limit {
			hasMoreBefore = true
			selected = older[len(older)-limit:]
		} else {
			selected = older
		}
		hasMoreAfter = hasNewer && len(selected) > 0
	} else {
		if len(all) > limit {
			hasMoreBefore = true
			selected = all[len(all)-limit:]
		} else {
			selected = all
		}
		hasMoreAfter = false
	}

	var minID, maxID int64
	if len(selected) > 0 {
		minID = selected[0].Message.MsgID
		maxID = selected[len(selected)-1].Message.MsgID
	}
	conv := store.ConversationRecord{
		SessionID:      "-1001987654322",
		ChatType:       contract.ChatTypeSupergroup,
		TGID:           1987654322,
		Title:          "Release Announcements Chat",
		Username:       "release_chat",
		MembersPartial: true,
		CanPost:        true,
	}
	return PostCommentsResult{
		DiscussionSessionID:    "-1001987654322",
		DiscussionRootMsgID:    800,
		DiscussionConversation: &conv,
		Comments:               selected,
		TotalCount:             len(all),
		HasMoreBefore:          hasMoreBefore,
		HasMoreAfter:           hasMoreAfter,
		NextOffsetID:           minID,
		AfterOffsetID:          maxID,
	}, nil
}

func (b *SyntheticUserBackend) FetchGroupMembers(_ context.Context, peer tgid.Peer) (GroupMembersResult, error) {
	if peer.SessionID() == "-1001234567890" || peer.SessionID() == "-1001987654322" {
		selfStr := strconv.FormatInt(b.self.ID, 10)
		return GroupMembersResult{
			Members: []store.GroupMemberRecord{
				{SessionID: peer.SessionID(), UserID: selfStr, Role: "owner"},
				{SessionID: peer.SessionID(), UserID: "10001", Role: "admin"},
				{SessionID: peer.SessionID(), UserID: "10002", Role: "member"},
			},
			Users: []store.UserRecord{
				{UserID: selfStr, FirstName: b.self.FirstName, LastName: b.self.LastName, Username: b.self.Username},
				{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", IsContact: true},
				{UserID: "10002", FirstName: "Carol", LastName: "Wu", Username: "carol_wu", IsContact: true},
			},
			TotalCount: 3,
			Complete:   true,
		}, nil
	}
	// Broadcast channel: partial members (M7) -> returns incomplete so Members omitted in sync.pull.
	return GroupMembersResult{
		TotalCount: 120,
		Complete:   false,
	}, nil
}

func (b *SyntheticUserBackend) FetchBotCommands(_ context.Context, peer tgid.Peer) ([]contract.BotCommand, error) {
	if peer.Kind == tgid.KindUser && peer.PlainID == 10003 {
		return []contract.BotCommand{
			{Command: "deploy", Description: "Trigger release deployment"},
			{Command: "status", Description: "Check service health and version"},
			{Command: "help", Description: "Show available commands"},
		}, nil
	}
	if peer.Kind == tgid.KindChannel && peer.PlainID == 1234567890 {
		return []contract.BotCommand{
			{Command: "status", Description: "Check service health and version", BotUsername: "helper_bot"},
			{Command: "deploy", Description: "Trigger release deployment", BotUsername: "helper_bot"},
		}, nil
	}
	return nil, nil
}

func (b *SyntheticUserBackend) SendText(ctx context.Context, req SendTextRequest) (*mapper.MappedMessage, error) {
	id := b.nextID.Add(1)
	m := &tg.Message{
		Out:     true,
		ID:      int(id),
		PeerID:  peerToTGPeer(req.Peer),
		FromID:  &tg.PeerUser{UserID: b.self.ID},
		Date:    int(time.Now().Unix()),
		Message: req.Text,
	}
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			b.self.ID: {ID: b.self.ID, FirstName: b.self.FirstName, LastName: b.self.LastName, Username: b.self.Username},
		},
	}
	mapped, err := mapper.MapTGMessage(ctx, m, ents, b.self.ID, b.self.Username, b.mediaReg)
	if err != nil {
		return nil, err
	}
	mapped.Message.SubsessionID = req.SubsessionID
	mapped.Message.ReplyToMsgID = req.ReplyToMsgID
	if req.Quote != nil && req.Quote.Text != "" {
		mapped.Message.ReplyToIsQuote = true
		mapped.Message.QuoteText = req.Quote.Text
		mapped.Message.ReplyToQuoteOffset = req.Quote.Offset
		if rawEnts, mErr := json.Marshal(req.Quote.Entities); mErr == nil && len(req.Quote.Entities) > 0 {
			mapped.Message.ReplyToQuoteEntitiesJSON = string(rawEnts)
		}
	}
	mapped.Message.IsSelf = true
	if req.Peer.SessionID() == "-1001987654322" && req.ReplyToMsgID >= 800 {
		b.mu.Lock()
		b.postComments["-1001987654321:301"] = append(b.postComments["-1001987654321:301"], mapped)
		b.mu.Unlock()
	}
	return mapped, nil
}

func (b *SyntheticUserBackend) SendMedia(ctx context.Context, req SendMediaRequest) (*mapper.MappedMessage, error) {
	_, _ = io.Copy(io.Discard, req.Item.Reader)
	text := req.Caption
	if text == "" {
		text = "[" + req.Item.Kind + "]"
	}
	return b.SendText(ctx, SendTextRequest{
		Peer:         req.Peer,
		SubsessionID: req.SubsessionID,
		ReplyToMsgID: req.ReplyToMsgID,
		Quote:        req.Quote,
		Text:         text,
	})
}

func (b *SyntheticUserBackend) SendAlbum(ctx context.Context, req SendAlbumRequest) ([]*mapper.MappedMessage, error) {
	out := make([]*mapper.MappedMessage, 0, len(req.Items))
	for i, item := range req.Items {
		capText := ""
		if i == 0 {
			capText = req.Caption
		}
		m, err := b.SendMedia(ctx, SendMediaRequest{
			Peer:         req.Peer,
			SubsessionID: req.SubsessionID,
			ReplyToMsgID: req.ReplyToMsgID,
			Quote:        req.Quote,
			Caption:      capText,
			Item:         item,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func (b *SyntheticUserBackend) EditMessage(ctx context.Context, peer tgid.Peer, msgID int64, text, parseMode string, _ bool) (*mapper.MappedMessage, error) {
	plain, msgEnts, err := ParseFormattedText(text, parseMode)
	if err != nil {
		return nil, err
	}
	m := &tg.Message{
		Out:      true,
		ID:       int(msgID),
		PeerID:   peerToTGPeer(peer),
		FromID:   &tg.PeerUser{UserID: b.self.ID},
		Date:     int(time.Now().Unix()),
		EditDate: int(time.Now().Unix()),
		Message:  plain,
		Entities: msgEnts,
	}
	ents := tg.Entities{
		Users: map[int64]*tg.User{
			b.self.ID: {ID: b.self.ID, FirstName: b.self.FirstName, LastName: b.self.LastName},
		},
	}
	mapped, err := mapper.MapTGMessage(ctx, m, ents, b.self.ID, b.self.Username, b.mediaReg)
	if err != nil {
		return nil, err
	}
	mapped.Message.IsSelf = true
	return mapped, nil
}

func (b *SyntheticUserBackend) DeleteMessages(_ context.Context, _ tgid.Peer, _ []int64, _ bool) error {
	return nil
}

func (b *SyntheticUserBackend) SendReaction(ctx context.Context, peer tgid.Peer, msgID int64, emoji string, customEmojiID int64, remove bool) error {
	key := fmt.Sprintf("%s:%d", peer.SessionID(), msgID)
	customStr := ""
	if customEmojiID > 0 {
		customStr = strconv.FormatInt(customEmojiID, 10)
	}
	b.mu.Lock()
	cur := append([]contract.MessageReaction(nil), b.reactions[key]...)
	if remove {
		next := make([]contract.MessageReaction, 0, len(cur))
		for _, r := range cur {
			match := (emoji != "" && r.Emoji == emoji) || (customStr != "" && r.CustomEmojiID == customStr) || (emoji == "" && customStr == "" && r.Chosen)
			if match && r.Chosen {
				r.Chosen = false
				if r.Count > 0 {
					r.Count--
				}
			}
			if r.Count > 0 {
				next = append(next, r)
			}
		}
		cur = next
	} else {
		found := false
		for i := range cur {
			match := (emoji != "" && cur[i].Emoji == emoji) || (customStr != "" && cur[i].CustomEmojiID == customStr)
			if match {
				if !cur[i].Chosen {
					cur[i].Chosen = true
					cur[i].Count++
				}
				found = true
			}
		}
		if !found && (emoji != "" || customStr != "") {
			cur = append(cur, contract.MessageReaction{
				Emoji:         emoji,
				CustomEmojiID: customStr,
				Count:         1,
				Chosen:        true,
			})
		}
	}
	b.reactions[key] = cur
	cb := b.cb.OnReactionsUpdated
	b.mu.Unlock()
	if cb != nil {
		return cb(ctx, peer.SessionID(), msgID, cur, false)
	}
	return nil
}

func (b *SyntheticUserBackend) VotePoll(ctx context.Context, sessionID string, msgID int64, optionIDs []string) (*mapper.PollPayload, error) {
	key := fmt.Sprintf("%s:%d", sessionID, msgID)
	b.mu.Lock()
	p, ok := b.polls[key]
	if !ok {
		b.mu.Unlock()
		return nil, fmt.Errorf("poll not found at %s", key)
	}
	if p.Closed {
		b.mu.Unlock()
		return nil, fmt.Errorf("MESSAGE_POLL_CLOSED")
	}
	if len(optionIDs) == 0 && p.Quiz {
		b.mu.Unlock()
		return nil, fmt.Errorf("REVOTE_NOT_ALLOWED")
	}
	if len(optionIDs) > 1 && !p.MultipleChoice {
		b.mu.Unlock()
		return nil, fmt.Errorf("OPTION_INVALID")
	}

	hadChosen := false
	for i := range p.Options {
		if p.Options[i].Chosen {
			hadChosen = true
		}
	}
	if hadChosen && (p.RevotingDisabled || p.Quiz) {
		b.mu.Unlock()
		return nil, fmt.Errorf("REVOTE_NOT_ALLOWED")
	}
	for i := range p.Options {
		if p.Options[i].Chosen {
			p.Options[i].Chosen = false
			if p.Options[i].VoterCount > 0 {
				p.Options[i].VoterCount--
			}
		}
	}
	if hadChosen && p.TotalVoters > 0 {
		p.TotalVoters--
	}

	chosenCount := 0
	for _, oid := range optionIDs {
		idx := slices.IndexFunc(p.Options, func(o contract.MessagePollOption) bool { return o.OptionID == oid })
		if idx < 0 {
			b.mu.Unlock()
			return nil, fmt.Errorf("OPTION_INVALID")
		}
		if !p.Options[idx].Chosen {
			p.Options[idx].Chosen = true
			p.Options[idx].VoterCount++
			chosenCount++
		}
	}
	if chosenCount > 0 {
		p.TotalVoters++
	}

	cp := *p
	cp.Options = append([]contract.MessagePollOption(nil), p.Options...)
	cp.CorrectOptionIDs = append([]string(nil), p.CorrectOptionIDs...)
	cb := b.cb.OnPollUpdated
	b.mu.Unlock()

	if cb != nil {
		res := make([]PollOptionResult, 0, len(cp.Options))
		for _, o := range cp.Options {
			res = append(res, PollOptionResult{
				OptionID:   o.OptionID,
				VoterCount: o.VoterCount,
				Chosen:     o.Chosen,
			})
		}
		_ = cb(ctx, PollUpdate{
			SessionID:      sessionID,
			MsgID:          msgID,
			PollID:         cp.PollID,
			Poll:           &cp,
			TotalVoters:    cp.TotalVoters,
			HasTotalVoters: true,
			OptionResults:  res,
		})
	}
	return &cp, nil
}

func (b *SyntheticUserBackend) ClickCallback(_ context.Context, _ tgid.Peer, _ int64, data []byte) (CallbackResult, error) {
	return CallbackResult{
		Message: "clicked:" + string(data),
		Alert:   false,
	}, nil
}

func (b *SyntheticUserBackend) MarkRead(_ context.Context, _ tgid.Peer, _ int64) error {
	return nil
}

func (b *SyntheticUserBackend) MarkTopicRead(_ context.Context, _ tgid.Peer, _ int, _ int64) error {
	return nil
}

func (b *SyntheticUserBackend) FetchPeerDialogReadState(ctx context.Context, peer tgid.Peer) (PeerDialogReadState, error) {
	sid := peer.SessionID()
	if b.st != nil {
		if conv, ok, err := b.st.GetConversation(ctx, sid); err == nil && ok {
			return PeerDialogReadState{
				SessionID:           sid,
				ReadInboxMaxID:      conv.ReadInboxMaxID,
				ReadOutboxMaxID:     conv.ReadOutboxMaxID,
				UnreadCount:         conv.UnreadCount,
				UnreadMentionsCount: conv.UnreadMentionsCount,
				TopMessage:          conv.LastMsgID,
				TopTimeMS:           conv.LastMsgTimeMS,
				TopPreview:          conv.LastMsgPreview,
			}, nil
		}
	}
	return PeerDialogReadState{SessionID: sid}, nil
}

func (b *SyntheticUserBackend) FetchForumTopicsByID(ctx context.Context, peer tgid.Peer, topicIDs []int) ([]ForumTopicReadState, error) {
	sid := peer.SessionID()
	out := make([]ForumTopicReadState, 0, len(topicIDs))
	for _, tid := range topicIDs {
		subID := fmt.Sprintf("topic:%d", tid)
		st := ForumTopicReadState{
			SessionID:    sid,
			TopicID:      tid,
			SubsessionID: subID,
		}
		if b.st != nil {
			if topic, ok, err := b.st.GetTopic(ctx, sid, subID); err == nil && ok {
				st.TopMessage = topic.LastReplyMsgID
				st.TopTimeMS = topic.LastReplyTimeMS
				st.TopPreview = topic.LastReplyPreview
				st.ReadInboxMaxID = topic.ReadInboxMaxID
				st.UnreadCount = topic.UnreadCount
				st.Topic = topic
			}
		}
		out = append(out, st)
	}
	return out, nil
}

func (b *SyntheticUserBackend) ResolvePeer(_ context.Context, query string) (ResolvedPeerResult, error) {
	q := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	switch q {
	case "bob_lin", "+8613900001001", "10001":
		u := store.UserRecord{UserID: "10001", FirstName: "Bob", LastName: "Lin", Username: "bob_lin", Phone: "+8613900001001", IsContact: true}
		return ResolvedPeerResult{
			SessionID: "10001",
			ChatType:  contract.ChatTypePrivate,
			Title:     "Bob Lin",
			Username:  "bob_lin",
			ContactID: "10001",
			User:      &u,
		}, nil
	case "eng_forum", "-1001234567890":
		return ResolvedPeerResult{
			SessionID: "-1001234567890",
			ChatType:  contract.ChatTypeSupergroup,
			Title:     "Engineering Forum",
			Username:  "eng_forum",
			GroupID:   "-1001234567890",
		}, nil
	default:
		return ResolvedPeerResult{}, fmt.Errorf("peer %q not found", query)
	}
}

func (b *SyntheticUserBackend) FetchMessagesByIDs(_ context.Context, peer tgid.Peer, msgIDs []int64) (FetchMessagesResult, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := FetchMessagesResult{
		Messages: make(map[int64]*mapper.MappedMessage),
	}
	sid := peer.SessionID()
	byID := make(map[int64]*mapper.MappedMessage)
	for _, mm := range b.history[sid] {
		if mm != nil {
			byID[mm.Message.MsgID] = mm
		}
	}
	for _, id := range msgIDs {
		if mm, ok := byID[id]; ok {
			out.Messages[id] = mm
		} else {
			out.MissingIDs = append(out.MissingIDs, id)
		}
	}
	return out, nil
}

func (b *SyntheticUserBackend) FetchContextMessages(_ context.Context, peer tgid.Peer, subsessionID string, anchorMsgID int64, direction string, limit int) (ContextMessagesResult, error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if limit <= 0 {
		limit = 40
	}
	all := b.history[peer.SessionID()]
	var out ContextMessagesResult
	out.Exhausted = true
	matchSub := subsessionID
	if matchSub == store.GeneralTopicSubsessionID {
		matchSub = ""
	}
	for _, mm := range all {
		if mm == nil {
			continue
		}
		if subsessionID != "" && mm.Message.SubsessionID != matchSub {
			continue
		}
		id := mm.Message.MsgID
		match := false
		switch direction {
		case "older":
			match = id < anchorMsgID
		case "newer":
			match = id > anchorMsgID
		default:
			match = true
		}
		if !match {
			continue
		}
		out.Messages = append(out.Messages, mm)
		out.RawCount++
		if out.RawMinID == 0 || id < out.RawMinID {
			out.RawMinID = id
		}
		if id > out.RawMaxID {
			out.RawMaxID = id
		}
	}
	if len(out.Messages) > limit {
		out.Messages = out.Messages[:limit]
		out.Exhausted = false
	}
	return out, nil
}

// AttachStore binds the per-account SQLite store so synthetic users have valid non-min access hashes
// for E2E peer.profile / session.open flows.
func (b *SyntheticUserBackend) AttachStore(st *store.Store) {
	b.mu.Lock()
	b.st = st
	b.mu.Unlock()
	if st == nil {
		return
	}
	now := time.Now().UnixMilli()
	ctx := context.Background()
	for _, seed := range []store.PeerAccessRecord{
		{PeerKind: "user", TGID: 10001, AccessHash: 1000107, MinOnly: false, UsernameNorm: "bob_lin", UpdatedAt: now},
		{PeerKind: "user", TGID: 10002, AccessHash: 1000207, MinOnly: false, UsernameNorm: "carol_wu", UpdatedAt: now},
		{PeerKind: "user", TGID: 10003, AccessHash: 1000307, MinOnly: false, UsernameNorm: "helper_bot", UpdatedAt: now},
	} {
		_ = st.UpsertPeerAccessHash(ctx, seed)
	}
}

func (b *SyntheticUserBackend) ResolveUserAccessHashFromMessage(ctx context.Context, targetUserID int64, _ tgid.Peer, _ int64) (*store.UserRecord, error) {
	b.mu.RLock()
	st := b.st
	b.mu.RUnlock()
	if st != nil && targetUserID > 0 {
		_ = st.UpsertPeerAccessHash(ctx, store.PeerAccessRecord{
			PeerKind:   "user",
			TGID:       targetUserID,
			AccessHash: targetUserID*100 + 7,
			MinOnly:    false,
			UpdatedAt:  time.Now().UnixMilli(),
		})
	}
	return &store.UserRecord{
		UserID:    strconv.FormatInt(targetUserID, 10),
		FirstName: "Resolved User",
		UpdatedAt: time.Now().UnixMilli(),
	}, nil
}

func (b *SyntheticUserBackend) TrackChannel(_ context.Context, _ tgid.Peer) error {
	return nil
}

func (b *SyntheticUserBackend) FetchPeerProfile(_ context.Context, peer tgid.Peer) (PeerProfileResult, error) {
	now := time.Now().UTC()
	switch peer.Kind {
	case tgid.KindUser:
		if peer.PlainID == b.self.ID {
			u := store.UserRecord{
				UserID:          strconv.FormatInt(b.self.ID, 10),
				FirstName:       b.self.FirstName,
				LastName:        b.self.LastName,
				Username:        b.self.Username,
				Usernames:       []string{b.self.Username},
				Phone:           b.self.Phone,
				Bio:             "Morning engineer",
				ProfileSyncedAt: now.UnixMilli(),
			}
			p := contract.UserPresence{Kind: "online", ExpiresAt: now.Add(5 * time.Minute).Format(time.RFC3339)}
			return PeerProfileResult{User: &u, UserPresence: &p, IsSelf: true}, nil
		}
		if peer.PlainID == 10003 {
			u := store.UserRecord{
				UserID:          "10003",
				IsBot:           true,
				FirstName:       "Helper",
				Username:        "helper_bot",
				Usernames:       []string{"helper_bot"},
				Bio:             "Release automation helper",
				BotChatHistory:  false,
				BotNoChats:      false,
				ProfileSyncedAt: now.UnixMilli(),
			}
			p := contract.UserPresence{Kind: "bot"}
			return PeerProfileResult{
				User:         &u,
				UserPresence: &p,
				BotInfo: &contract.BotProfileInfo{
					Description:   "Release automation helper",
					PrivacyMode:   "commands_only",
					CanJoinGroups: true,
					Commands: []contract.BotCommand{
						{Command: "deploy", Description: "Trigger release deployment"},
						{Command: "status", Description: "Check service health and version"},
						{Command: "help", Description: "Show available commands"},
					},
				},
			}, nil
		}
		u := store.UserRecord{
			UserID:          strconv.FormatInt(peer.PlainID, 10),
			FirstName:       "Bob",
			LastName:        "Lin",
			Username:        "bob_lin",
			Usernames:       []string{"bob_lin", "bob_eng"},
			Phone:           "+8613900001001",
			Bio:             "Systems engineer",
			IsContact:       true,
			IsMutualContact: true,
			ProfileSyncedAt: now.UnixMilli(),
		}
		p := contract.UserPresence{Kind: "online", ExpiresAt: now.Add(5 * time.Minute).Format(time.RFC3339)}
		return PeerProfileResult{
			User:             &u,
			UserPresence:     &p,
			CommonChatsCount: 2,
		}, nil
	case tgid.KindChannel:
		sid := peer.SessionID()
		conv := store.ConversationRecord{
			SessionID:       sid,
			ChatType:        contract.ChatTypeSupergroup,
			TGID:            peer.PlainID,
			Title:           "Engineering Forum",
			Username:        "eng_forum",
			Usernames:       []string{"eng_forum"},
			Description:     "Core engineering discussions",
			MemberCount:     3,
			OnlineCount:     2,
			CanPost:         true,
			IsForum:         sid == "-1001234567890",
			BoostLevel:      1,
			ProfileSyncedAt: now.UnixMilli(),
		}
		if sid == "-1001987654321" {
			conv.ChatType = contract.ChatTypeChannel
			conv.Title = "Release Announcements"
			conv.Username = "release_news"
			conv.Usernames = []string{"release_news"}
			conv.Description = "Official release notes"
			conv.MemberCount = 120
			conv.CanPost = false
			conv.LinkedDiscussionSessionID = "-1001987654322"
		}
		return PeerProfileResult{
			Conversation:              &conv,
			ConversationMembership:    contract.MembershipJoined,
			CanViewMembers:            conv.ChatType == contract.ChatTypeSupergroup,
			CanInviteUsers:            conv.ChatType == contract.ChatTypeSupergroup,
			CanPost:                   conv.CanPost,
			CanPinMessages:            conv.ChatType == contract.ChatTypeSupergroup,
			OnlineCount:               conv.OnlineCount,
			BoostLevel:                conv.BoostLevel,
			LinkedDiscussionSessionID: conv.LinkedDiscussionSessionID,
		}, nil
	default:
		return PeerProfileResult{}, fmt.Errorf("synthetic profile not found for %s", peer.SessionID())
	}
}

func (b *SyntheticUserBackend) FetchGroupMembersPage(_ context.Context, peer tgid.Peer, filter, query string, offset, limit int) (GroupMembersPageResult, error) {
	if peer.SessionID() == "-1001987654321" {
		return GroupMembersPageResult{Members: []contract.GroupMemberItem{}, TotalCount: 120, Hidden: true}, nil
	}
	selfStr := strconv.FormatInt(b.self.ID, 10)
	all := []contract.GroupMemberItem{
		{UserID: selfStr, Name: "Alice Chen", Username: b.self.Username, Role: "owner", IsSelf: true},
		{UserID: "10001", Name: "Bob Lin", Username: "bob_lin", Role: "admin", CustomTitle: "Tech Lead"},
		{UserID: "10002", Name: "Carol Wu", Username: "carol_wu", Role: "member"},
		{UserID: "10003", Name: "Helper", Username: "helper_bot", Role: "member", IsBot: true},
	}
	qLower := strings.ToLower(strings.TrimSpace(query))
	filtered := make([]contract.GroupMemberItem, 0, len(all))
	for _, m := range all {
		switch filter {
		case "admins":
			if m.Role != "owner" && m.Role != "admin" {
				continue
			}
		case "bots":
			if !m.IsBot {
				continue
			}
		case "search":
			if qLower != "" && !matchesMemberQuery(m, qLower) {
				continue
			}
		}
		filtered = append(filtered, m)
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	if offset >= len(filtered) {
		return GroupMembersPageResult{Members: []contract.GroupMemberItem{}, TotalCount: len(filtered), NextOffset: offset}, nil
	}
	end := min(offset+limit, len(filtered))
	return GroupMembersPageResult{
		Members:    filtered[offset:end],
		TotalCount: len(filtered),
		HasMore:    end < len(filtered),
		NextOffset: end,
	}, nil
}

func (b *SyntheticUserBackend) FetchCommonChats(_ context.Context, _ int64, maxID int64, limit int) (CommonChatsResult, error) {
	all := []contract.CommonGroupItem{
		{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, Title: "Engineering Forum", Username: "eng_forum", MemberCount: 3},
		{SessionID: "-1001987654322", ChatType: contract.ChatTypeSupergroup, Title: "Release Announcements Chat", Username: "release_chat", MemberCount: 3},
	}
	if maxID > 0 {
		return CommonChatsResult{Groups: []contract.CommonGroupItem{}, HasMore: false}, nil
	}
	if limit > 0 && limit < len(all) {
		return CommonChatsResult{Groups: all[:limit], HasMore: true, NextMaxID: 1234567890}, nil
	}
	return CommonChatsResult{Groups: all, HasMore: false, NextMaxID: 1987654322}, nil
}

func (b *SyntheticUserBackend) FetchOnlineCount(_ context.Context, _ tgid.Peer) (int, error) {
	return 2, nil
}

func (b *SyntheticUserBackend) FetchBoostsStatus(_ context.Context, peer tgid.Peer) (BoostsStatusResult, error) {
	if peer.Kind != tgid.KindChannel {
		return BoostsStatusResult{}, fmt.Errorf("boosts only supported on channels/supergroups")
	}
	return BoostsStatusResult{
		Level:              1,
		CurrentLevelBoosts: 1,
		Boosts:             3,
		NextLevelBoosts:    5,
		MyBoostCount:       1,
		BoostURL:           "https://t.me/boost/eng_forum",
	}, nil
}

func (b *SyntheticUserBackend) FetchPinnedMessages(_ context.Context, peer tgid.Peer, subsessionID string, _ bool, limit int) (PinnedMessagesResult, error) {
	items := []contract.PinnedMessageSummary{}
	if peer.SessionID() == "-1001234567890" {
		items = append(items, contract.PinnedMessageSummary{
			MessageID:      "50",
			SubsessionID:   subsessionID,
			SenderName:     "Bob Lin",
			SenderUsername: "bob_lin",
			Snippet:        "General welcome",
		})
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return PinnedMessagesResult{Items: items, TotalCount: len(items)}, nil
}

func (b *SyntheticUserBackend) SetNotifySettings(_ context.Context, _ tgid.Peer, _ bool, _ int64) error {
	return nil
}

func (b *SyntheticUserBackend) AddContact(_ context.Context, userID int64, firstName, lastName, phone string) (*store.UserRecord, error) {
	return &store.UserRecord{
		UserID:    strconv.FormatInt(userID, 10),
		FirstName: firstName,
		LastName:  lastName,
		Phone:     phone,
		IsContact: true,
		UpdatedAt: time.Now().UnixMilli(),
	}, nil
}

func (b *SyntheticUserBackend) DeleteContacts(_ context.Context, _ []int64) error {
	return nil
}

func (b *SyntheticUserBackend) SetPeerBlocked(_ context.Context, _ tgid.Peer, _ bool, _ bool) error {
	return nil
}

func (b *SyntheticUserBackend) InviteGroupUsers(_ context.Context, _ tgid.Peer, userIDs []int64) (GroupInviteResult, error) {
	invited := make([]string, 0, len(userIDs))
	for _, uid := range userIDs {
		invited = append(invited, strconv.FormatInt(uid, 10))
	}
	return GroupInviteResult{Invited: invited, Skipped: []GroupInviteSkipped{}}, nil
}

func (b *SyntheticUserBackend) LeaveSession(_ context.Context, _ tgid.Peer) error {
	return nil
}

func (b *SyntheticUserBackend) JoinChannel(_ context.Context, peer tgid.Peer) (JoinChannelResult, error) {
	return JoinChannelResult{
		Status: "joined",
		Conv: &store.ConversationRecord{
			SessionID: peer.SessionID(),
			ChatType:  contract.ChatTypeSupergroup,
			TGID:      peer.PlainID,
			Title:     "Joined Channel",
			CanPost:   true,
			UpdatedAt: time.Now().UnixMilli(),
		},
	}, nil
}

func (b *SyntheticUserBackend) ReportPeer(_ context.Context, _ tgid.Peer, _ string, _ string) error {
	return nil
}

func (b *SyntheticUserBackend) ReportMessages(_ context.Context, _ tgid.Peer, _ []int64, option []byte, _ string) (MessageReportResult, error) {
	if len(option) == 0 {
		return MessageReportResult{
			Status: "choose_option",
			Title:  "Report message",
			Options: []MessageReportOption{
				{Text: "Spam", Option: "c3BhbQ=="},
			},
		}, nil
	}
	return MessageReportResult{Status: "reported"}, nil
}

func (b *SyntheticUserBackend) ForwardMessages(_ context.Context, _, _ tgid.Peer, _ string, msgIDs []int64) (int, error) {
	return len(msgIDs), nil
}

func (b *SyntheticUserBackend) UpdatePinnedMessage(_ context.Context, _ tgid.Peer, _ int64, _, _ bool) error {
	return nil
}

func (b *SyntheticUserBackend) ShareContact(_ context.Context, _ tgid.Peer, _ string, phone, _, _ string) error {
	if strings.TrimSpace(phone) == "" {
		return fmt.Errorf("phone number required")
	}
	return nil
}

func (b *SyntheticUserBackend) FetchSharedCounts(_ context.Context, peer tgid.Peer, _ string) (SharedCountsResult, error) {
	counts := make(map[string]contract.SharedCountEntry, len(SharedCountCategories))
	for _, k := range SharedCountCategories {
		counts[k] = contract.SharedCountEntry{Count: 0}
	}
	if peer.SessionID() == "10001" {
		counts["polls"] = contract.SharedCountEntry{Count: 1}
	}
	return SharedCountsResult{Counts: counts}, nil
}

func (b *SyntheticUserBackend) SearchMessagesPage(_ context.Context, req MessagesSearchPageRequest) (MessagesSearchPageResult, error) {
	b.mu.RLock()
	hist := b.history[req.Peer.SessionID()]
	b.mu.RUnlock()

	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}
	qLower := strings.ToLower(strings.TrimSpace(req.Query))
	rawItems := make([]RawSearchMessage, 0, len(hist))
	var rawMinID int64
	for _, mm := range hist {
		if mm == nil {
			continue
		}
		if req.OffsetID > 0 && mm.Message.MsgID >= req.OffsetID {
			continue
		}
		if qLower != "" && !strings.Contains(strings.ToLower(mm.Message.Content), qLower) {
			continue
		}
		if req.FromUserID > 0 && mm.Message.SenderID != strconv.FormatInt(req.FromUserID, 10) {
			continue
		}
		if rawMinID == 0 || mm.Message.MsgID < rawMinID {
			rawMinID = mm.Message.MsgID
		}
		rawItems = append(rawItems, RawSearchMessage{
			RawID:  mm.Message.MsgID,
			Mapped: mm,
		})
		if len(rawItems) >= limit {
			break
		}
	}
	return MessagesSearchPageResult{
		RawItems:   rawItems,
		TotalCount: len(rawItems),
		RawMinID:   rawMinID,
		RawCount:   len(rawItems),
		Exact:      true,
	}, nil
}

func (b *SyntheticUserBackend) SearchPublicPeers(_ context.Context, query string, limit int) (PublicPeersResult, error) {
	q := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "@"))
	if limit <= 0 {
		limit = 10
	}
	candidates := []contract.PublicPeerItem{
		{
			PeerID:      "-1001987654321",
			PeerKind:    contract.ChatTypeChannel,
			Title:       "Release Announcements",
			Username:    "release_news",
			Usernames:   []string{"release_news"},
			MemberCount: 120,
		},
		{
			PeerID:      "-1002000009999",
			PeerKind:    contract.ChatTypeChannel,
			Title:       "Public Go News",
			Username:    "golang_public",
			Usernames:   []string{"golang_public"},
			MemberCount: 4200,
		},
	}
	items := make([]contract.PublicPeerItem, 0, len(candidates))
	for _, c := range candidates {
		if strings.Contains(strings.ToLower(c.Username), q) || strings.Contains(strings.ToLower(c.Title), q) {
			items = append(items, c)
			if len(items) >= limit {
				break
			}
		}
	}
	return PublicPeersResult{Items: items}, nil
}

func (b *SyntheticUserBackend) TranscribeAudio(_ context.Context, _ tgid.Peer, msgID int64) (contract.TranscribeResult, error) {
	return contract.TranscribeResult{
		Status: "done",
		Text:   fmt.Sprintf("Synthetic transcript for message %d", msgID),
	}, nil
}

// TriggerContactChange emits a genuine contact mutation through UserService's production
// OnUserUpdated path to satisfy SPEC §4.2 C7 (sync.delta observation after 2nd sync.pull).
func (b *SyntheticUserBackend) TriggerContactChange(ctx context.Context) error {
	b.mu.Lock()
	b.bobRevision++
	rev := b.bobRevision
	cb := b.cb.OnUserUpdated
	b.mu.Unlock()
	if cb == nil {
		return nil
	}
	return cb(ctx, store.UserRecord{
		UserID:          "10001",
		FirstName:       "Bob",
		LastName:        "Lin",
		Username:        "bob_lin",
		Phone:           "+8613900001001",
		Bio:             fmt.Sprintf("Updated status rev %d", rev),
		IsContact:       true,
		IsMutualContact: true,
		UpdatedAt:       time.Now().UnixMilli(),
	})
}
