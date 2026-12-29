package channel_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/vibeidle/morning/pkg/channel/model"

	tgchannel "github.com/vibeidle/morning-plugin-telegram/internal/channel"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/media"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// TestUserServiceSingleSyncDirectoryNoStage2AndOnDemandTopics verifies Wave 1b M7:
// BootstrapAsync / SyncDirectory runs a single consolidated pass with 0 FetchGroupMembers
// and 0 SyncForumTopics calls, transitions immediately to directorySyncState="ready",
// preserves avatars, and fetches forum topics strictly on demand on topic.list.
func TestUserServiceSingleSyncDirectoryNoStage2AndOnDemandTopics(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		contacts: mtproto.ContactsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true, AvatarFileID: "media://file_bob_avatar.jpg", UpdatedAt: ts},
			},
		},
		folders: []store.FolderRecord{
			{FolderID: 2, Title: "Work", IncludeSessionIDs: []string{"10001", "-1001234567890"}},
		},
		dialogs: mtproto.DialogsResult{
			Users: []store.UserRecord{
				{UserID: "10001", FirstName: "Bob", Username: "bob", IsContact: true, AvatarFileID: "media://file_bob_avatar.jpg", UpdatedAt: ts},
			},
			Conversations: []store.ConversationRecord{
				{SessionID: "10001", ChatType: contract.ChatTypePrivate, TGID: 10001, PeerUserID: "10001", Title: "Bob", AvatarFileID: "media://file_bob_avatar.jpg", CanPost: true, LastMsgID: 10, LastMsgTimeMS: ts},
				{SessionID: "-1001234567890", ChatType: contract.ChatTypeSupergroup, TGID: 1234567890, Title: "Eng Forum", AvatarFileID: "media://file_eng_avatar.jpg", IsForum: true, CanPost: true, LastMsgID: 20, LastMsgTimeMS: ts},
			},
			Messages: []*mapper.MappedMessage{
				{
					Conversation: store.ConversationRecord{SessionID: "10001", LastMsgPreview: "Bob: hi"},
					Message:      store.MessageRecord{SessionID: "10001", MsgID: 10, SenderID: "10001", SenderName: "Bob", TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "hi"},
				},
			},
		},
		topics: []store.TopicRecord{
			{SessionID: "-1001234567890", SubsessionID: "topic:42", AnchorMsgID: 42, Title: "Releases", IconColor: 0x6fb9f0},
		},
	}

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
	t.Cleanup(svc.StopBackground)

	if err := svc.BootstrapAsync(ctx); err != nil {
		t.Fatalf("BootstrapAsync: %v", err)
	}

	// M7: 0 FetchGroupMembers & 0 SyncForumTopics during bootstrap/SyncDirectory!
	if got := backend.fetchGroupMembersCalls.Load(); got != 0 {
		t.Fatalf("M7 violation: BootstrapAsync called FetchGroupMembers %d times, want 0", got)
	}
	if got := backend.syncTopicsCalls.Load(); got != 0 {
		t.Fatalf("M7 violation: BootstrapAsync called SyncForumTopics %d times, want 0", got)
	}

	// 1. Sessions and avatars are immediately visible and directorySyncState is already "ready".
	code, listBody := callUserToolJSON(t, svc.Service(), model.ToolSessionList, map[string]any{"limit": 10})
	if code != http.StatusOK || !strings.Contains(string(listBody), `"media://file_bob_avatar.jpg"`) || !strings.Contains(string(listBody), `"media://file_eng_avatar.jpg"`) {
		t.Fatalf("session.list missing dialogs/avatars: (%d, %s)", code, listBody)
	}
	code, infoBody := callUserToolJSON(t, svc.Service(), model.ToolChannelInfo, map[string]any{})
	if code != http.StatusOK || !strings.Contains(string(infoBody), `"directorySyncState":"ready"`) {
		t.Fatalf("expected directorySyncState=ready right after single SyncDirectory, got (%d, %s)", code, infoBody)
	}

	// 2. Clicking a Forum triggers on-demand SyncForumTopics once, then steady-state topic.list is read-only.
	code, topicBody := callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": "-1001234567890"})
	if code != http.StatusOK || !strings.Contains(string(topicBody), `"Releases"`) {
		t.Fatalf("on-demand topic.list = (%d, %s)", code, topicBody)
	}
	if got := backend.syncTopicsCalls.Load(); got != 1 {
		t.Fatalf("expected 1 on-demand SyncForumTopics call, got %d", got)
	}
	// Second topic.list hits steady-state DB with 0 additional SyncForumTopics calls!
	code, _ = callUserToolJSON(t, svc.Service(), "topic.list", map[string]any{"sessionID": "-1001234567890"})
	if code != http.StatusOK || backend.syncTopicsCalls.Load() != 1 {
		t.Fatalf("steady-state topic.list unexpectedly re-synced: code=%d calls=%d", code, backend.syncTopicsCalls.Load())
	}

	// 3. UpsertConversationMetadata with empty AvatarFileID preserves existing avatar.
	if _, err := st.UpsertConversationMetadata(ctx, store.ConversationRecord{
		SessionID: "-1001234567890",
		ChatType:  contract.ChatTypeSupergroup,
		TGID:      1234567890,
		Title:     "Eng Forum Renamed",
		IsForum:   true,
	}); err != nil {
		t.Fatalf("UpsertConversationMetadata: %v", err)
	}
	conv, ok, err := st.GetConversation(ctx, "-1001234567890")
	if err != nil || !ok || conv.AvatarFileID != "media://file_eng_avatar.jpg" {
		t.Fatalf("conversation avatar after empty metadata upsert = (%q, ok=%v, err=%v)", conv.AvatarFileID, ok, err)
	}
}

func TestSyncDirectoryRestartSeqStabilityAndReactionSwitch(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-5 * time.Minute).UnixMilli()

	backend := &fakeUserBackend{
		self:  mtproto.UserProfile{ID: 987654321, Username: "alice", FirstName: "Alice", DCID: 5},
		state: mtproto.BackendState{ConnectionState: contract.ConnectionStateConnected, DCID: 5},
		dialogs: mtproto.DialogsResult{
			Conversations: []store.ConversationRecord{
				{
					SessionID:     "-100999888777",
					ChatType:      contract.ChatTypeSupergroup,
					TGID:          999888777,
					Title:         "Big Group",
					CanPost:       true,
					UnreadCount:   5,
					MemberCount:   500,
					LastMsgID:     20,
					LastMsgTimeMS: ts,
				},
			},
			Messages: []*mapper.MappedMessage{
				{
					Conversation: store.ConversationRecord{SessionID: "-100999888777", LastMsgPreview: "hi"},
					Message:      store.MessageRecord{SessionID: "-100999888777", MsgID: 20, SenderID: "10001", SenderName: "Bob", TimestampMS: ts, MsgType: model.MessageTypeText, Visible: true, Content: "hi"},
				},
			},
		},
		fetchPeerDialogReadStateFn: func(_ context.Context, peer tgid.Peer) (mtproto.PeerDialogReadState, error) {
			return mtproto.PeerDialogReadState{
				SessionID:      peer.SessionID(),
				ReadInboxMaxID: 20,
				UnreadCount:    0,
				TopMessage:     20,
			}, nil
		},
	}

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
	t.Cleanup(svc.StopBackground)

	if err := svc.BootstrapAsync(ctx); err != nil {
		t.Fatalf("BootstrapAsync: %v", err)
	}

	// Mark read -> server reconcile returns unread=0.
	code, body := callUserToolJSON(t, svc.Service(), "session.mark_read", map[string]any{
		"sessionID":    "-100999888777",
		"maxMessageID": "20",
	})
	if code != http.StatusOK {
		t.Fatalf("session.mark_read = (%d, %s)", code, body)
	}
	conv, ok, err := st.GetConversation(ctx, "-100999888777")
	if err != nil || !ok || conv.UnreadCount != 0 {
		t.Fatalf("after mark_read = (%+v, %v, %v), want UnreadCount=0", conv, ok, err)
	}

	// Simulate daemon restart with dialog omitting MemberCount (0): must preserve MemberCount=500 AND stable directory_seq!
	svc.StopBackground()
	seqBefore, _ := st.DirectorySeq(ctx)
	backend.mu.Lock()
	backend.dialogs.Conversations[0].MemberCount = 0
	backend.dialogs.Conversations[0].UnreadCount = 0
	backend.dialogs.Conversations[0].ReadInboxMaxID = 20
	backend.mu.Unlock()

	svc2, err := tgchannel.NewUserService(tgchannel.UserServiceOptions{
		AccountID:  "user:987654321",
		BoundTGID:  987654321,
		MorningURL: "http://127.0.0.1:18080",
		StateDir:   filepath.Join(t.TempDir(), "state2"),
		Store:      st,
		Media:      mgr,
		Backend:    backend,
		Logger:     zerolog.Nop(),
		Now:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewUserService(restart): %v", err)
	}
	t.Cleanup(svc2.StopBackground)

	if err := svc2.BootstrapAsync(ctx); err != nil {
		t.Fatalf("second BootstrapAsync: %v", err)
	}
	convAfter, ok, err := st.GetConversation(ctx, "-100999888777")
	if err != nil || !ok || convAfter.MemberCount != 500 {
		t.Fatalf("restart clobbered member_count = (%d, %v, %v), want 500", convAfter.MemberCount, ok, err)
	}
	seqAfter, _ := st.DirectorySeq(ctx)
	if seqAfter != seqBefore {
		t.Fatalf("restart on identical dialog bumped directory_seq: before=%d after=%d", seqBefore, seqAfter)
	}

	// Switching User reaction replaces previous chosen emoji rather than keeping both.
	code, body = callUserToolJSON(t, svc2.Service(), "message.react", map[string]any{
		"sessionID": "-100999888777",
		"messageID": "20",
		"emoji":     "👍",
	})
	if code != http.StatusOK {
		t.Fatalf("first message.react = (%d, %s)", code, body)
	}
	code, body = callUserToolJSON(t, svc2.Service(), "message.react", map[string]any{
		"sessionID": "-100999888777",
		"messageID": "20",
		"emoji":     "🔥",
	})
	if code != http.StatusOK {
		t.Fatalf("second message.react = (%d, %s)", code, body)
	}
	msgRec, ok, err := st.GetMessage(ctx, "-100999888777", 20)
	if err != nil || !ok {
		t.Fatalf("GetMessage = (%v, %v)", ok, err)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(msgRec.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if env.Telegram == nil || len(env.Telegram.Reactions) != 1 || env.Telegram.Reactions[0].Emoji != "🔥" || !env.Telegram.Reactions[0].Chosen {
		t.Fatalf("expected single chosen reaction 🔥 after switch, got %+v", env.Telegram)
	}
}
