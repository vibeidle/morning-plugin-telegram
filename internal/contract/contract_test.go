package contract_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"unicode/utf16"

	"github.com/vibeidle/morning/pkg/channel/content"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/id"
	"github.com/vibeidle/morning/pkg/mediaref"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "contract", name)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

func assertJSONRoundTrip[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		t.Fatalf("compact fixture json failed: %v", err)
	}
	var decoded T
	if err := contract.DecodeStrict(compact.Bytes(), &decoded); err != nil {
		t.Fatalf("strict decode failed: %v", err)
	}
	reencoded, err := json.Marshal(&decoded)
	if err != nil {
		t.Fatalf("re-marshal failed: %v", err)
	}
	var roundTripped T
	if err := contract.DecodeStrict(reencoded, &roundTripped); err != nil {
		t.Fatalf("round-trip decode failed: %v", err)
	}
	if !reflect.DeepEqual(decoded, roundTripped) {
		t.Fatalf("round-trip mismatch:\n got: %#v\nwant: %#v", roundTripped, decoded)
	}
	return decoded
}

func sliceUTF16(s string, offset, length int) string {
	units := utf16.Encode([]rune(s))
	if offset < 0 || length < 0 || offset+length > len(units) {
		return ""
	}
	return string(utf16.Decode(units[offset : offset+length]))
}

func TestChannelFixtures(t *testing.T) {
	t.Run("channel_bot", func(t *testing.T) {
		raw := loadFixture(t, "channel_bot.json")
		info := assertJSONRoundTrip[model.Info](t, raw)
		if info.ChannelType != "telegram" || info.AccountID != "bot:7123456" {
			t.Fatalf("unexpected channel info: %+v", info)
		}
		env := assertJSONRoundTrip[contract.ChannelPayloadEnvelope](t, []byte(info.Payload))
		if env.Telegram == nil {
			t.Fatalf("missing payload.telegram")
		}
		if env.Telegram.AccountType != contract.AccountTypeBot {
			t.Fatalf("accountType = %q, want bot", env.Telegram.AccountType)
		}
		if env.Telegram.DCID != 5 || len(env.Telegram.BotCommands) != 2 {
			t.Fatalf("unexpected bot channel payload: %+v", env.Telegram)
		}
		if env.Telegram.ConnectionState != contract.ConnectionStateConnected {
			t.Fatalf("connectionState = %q, want connected", env.Telegram.ConnectionState)
		}
	})

	t.Run("channel_user", func(t *testing.T) {
		raw := loadFixture(t, "channel_user.json")
		info := assertJSONRoundTrip[model.Info](t, raw)
		if info.ChannelType != "telegram" || info.AccountID != "user:987654321" {
			t.Fatalf("unexpected channel info: %+v", info)
		}
		env := assertJSONRoundTrip[contract.ChannelPayloadEnvelope](t, []byte(info.Payload))
		if env.Telegram == nil {
			t.Fatalf("missing payload.telegram")
		}
		if env.Telegram.AccountType != contract.AccountTypeUser {
			t.Fatalf("accountType = %q, want user", env.Telegram.AccountType)
		}
		if env.Telegram.DCID != 5 || env.Telegram.ConnectionState != contract.ConnectionStateFloodWait {
			t.Fatalf("unexpected user channel payload: %+v", env.Telegram)
		}
		if env.Telegram.FloodWaitUntil == "" {
			t.Fatalf("expected floodWaitUntil to be populated")
		}
	})
}

func TestSessionFixtures(t *testing.T) {
	cases := []struct {
		file       string
		chatType   string
		checkExtra func(t *testing.T, s model.Session, p *contract.SessionPayload)
	}{
		{
			file:     "session_dm.json",
			chatType: contract.ChatTypePrivate,
			checkExtra: func(t *testing.T, s model.Session, p *contract.SessionPayload) {
				if s.ContactID != s.ID || s.GroupID != "" {
					t.Fatalf("DM session IDs invalid: %+v", s)
				}
				if p.HistorySync == nil || p.HistorySync.State != contract.HistorySyncStateComplete {
					t.Fatalf("unexpected historySync: %+v", p.HistorySync)
				}
			},
		},
		{
			file:     "session_bot.json",
			chatType: contract.ChatTypeBot,
			checkExtra: func(t *testing.T, s model.Session, p *contract.SessionPayload) {
				if len(p.BotCommands) < 2 {
					t.Fatalf("expected botCommands in session_bot, got %+v", p.BotCommands)
				}
				if p.HistorySync == nil {
					t.Fatalf("missing historySync in session_bot")
				}
			},
		},
		{
			file:     "session_forum.json",
			chatType: contract.ChatTypeSupergroup,
			checkExtra: func(t *testing.T, s model.Session, p *contract.SessionPayload) {
				if s.GroupID != s.ID || !p.IsForum {
					t.Fatalf("forum session mismatch: %+v / %+v", s, p)
				}
				if p.HistorySync == nil || p.HistorySync.State != contract.HistorySyncStateRunning {
					t.Fatalf("unexpected forum historySync: %+v", p.HistorySync)
				}
			},
		},
		{
			file:     "session_broadcast.json",
			chatType: contract.ChatTypeChannel,
			checkExtra: func(t *testing.T, s model.Session, p *contract.SessionPayload) {
				if p.LinkedDiscussionSessionID == "" {
					t.Fatalf("expected linkedDiscussionSessionID in session_broadcast")
				}
				if p.CanPost {
					t.Fatalf("expected broadcast canPost=false")
				}
				if p.HistorySync == nil || p.HistorySync.State != contract.HistorySyncStatePausedFloodWait {
					t.Fatalf("unexpected broadcast historySync: %+v", p.HistorySync)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			raw := loadFixture(t, tc.file)
			sess := assertJSONRoundTrip[model.Session](t, raw)
			env := assertJSONRoundTrip[contract.SessionPayloadEnvelope](t, []byte(sess.Payload))
			if env.Telegram == nil {
				t.Fatalf("missing payload.telegram")
			}
			if env.Telegram.ChatType != tc.chatType {
				t.Fatalf("chatType = %q, want %q", env.Telegram.ChatType, tc.chatType)
			}
			tc.checkExtra(t, sess, env.Telegram)
		})
	}
}

func TestMessageRichFixture(t *testing.T) {
	raw := loadFixture(t, "message_rich.json")
	msg := assertJSONRoundTrip[model.Message](t, raw)
	env := assertJSONRoundTrip[contract.MessagePayloadEnvelope](t, []byte(msg.Payload))

	// Also verify morning standard content.Payload parses cleanly alongside payload.telegram.
	var stdPayload content.Payload
	if err := json.Unmarshal([]byte(msg.Payload), &stdPayload); err != nil {
		t.Fatalf("unmarshal morning content.Payload: %v", err)
	}
	if stdPayload.Quote == nil || stdPayload.Link == nil {
		t.Fatalf("expected quote and link in standard payload: %+v", stdPayload)
	}

	tg := env.Telegram
	if tg == nil {
		t.Fatalf("missing payload.telegram")
	}
	if tg.GroupedID == "" || !tg.HasMediaSpoiler || len(tg.Waveform) == 0 {
		t.Fatalf("missing rich message fields: %+v", tg)
	}
	if len(tg.InlineKeyboard) == 0 || len(tg.Reactions) == 0 || tg.Poll == nil || tg.Replies == nil || tg.Forward == nil {
		t.Fatalf("missing interactive/meta fields in message_rich: %+v", tg)
	}

	// Verify UTF-16 entity offsets match msg.Content code units accurately.
	wantSlices := []string{"Hello", "@alice", "Morning docs", "/status"}
	if len(tg.Entities) != len(wantSlices) {
		t.Fatalf("entities count = %d, want %d", len(tg.Entities), len(wantSlices))
	}
	for i, ent := range tg.Entities {
		got := sliceUTF16(msg.Content, ent.Offset, ent.Length)
		if got != wantSlices[i] {
			t.Errorf("entity[%d] (%s) UTF-16 slice(%d,%d) = %q, want %q", i, ent.Type, ent.Offset, ent.Length, got, wantSlices[i])
		}
	}
}

func TestCtlStatusFixture(t *testing.T) {
	raw := loadFixture(t, "ctl_status.json")
	st := assertJSONRoundTrip[contract.StatusResponse](t, raw)
	if !st.OK || !st.DaemonReachable || len(st.Accounts) != 2 {
		t.Fatalf("unexpected ctl_status: %+v", st)
	}
	for _, acc := range st.Accounts {
		if acc.DCID == 0 || acc.ChannelID == "" {
			t.Errorf("account %s missing dcID or channelID: %+v", acc.ID, acc)
		}
		if acc.MediaQuotaBytes != contract.DefaultMediaQuotaBytes {
			t.Errorf("account %s mediaQuotaBytes = %d, want %d", acc.ID, acc.MediaQuotaBytes, contract.DefaultMediaQuotaBytes)
		}
		if acc.SessionCount == 0 || acc.MessageCount == 0 || acc.MediaCacheBytes == 0 {
			t.Errorf("account %s missing metrics: %+v", acc.ID, acc)
		}
	}
}

func TestCtlAuthFixtures(t *testing.T) {
	t.Run("ctl_auth_qr", func(t *testing.T) {
		raw := loadFixture(t, "ctl_auth_qr.json")
		flows := assertJSONRoundTrip[map[string]contract.AuthFlowResponse](t, raw)

		for _, key := range []string{"pending_scan", "need_password", "password_invalid", "authorized", "failed"} {
			if _, ok := flows[key]; !ok {
				t.Fatalf("missing QR scenario %q", key)
			}
		}
		if flows["pending_scan"].State != contract.AuthStatePendingScan || flows["pending_scan"].QRURI == "" {
			t.Fatalf("invalid pending_scan: %+v", flows["pending_scan"])
		}
		if flows["password_invalid"].State != contract.AuthStateNeedPassword || flows["password_invalid"].Code != "password_invalid" {
			t.Fatalf("invalid password_invalid: %+v", flows["password_invalid"])
		}
		if flows["authorized"].Account == nil || flows["authorized"].State != contract.AuthStateAuthorized {
			t.Fatalf("invalid authorized: %+v", flows["authorized"])
		}
		if flows["failed"].State != contract.AuthStateFailed || flows["failed"].Code == "" {
			t.Fatalf("invalid failed: %+v", flows["failed"])
		}
	})

	t.Run("ctl_auth_phone", func(t *testing.T) {
		raw := loadFixture(t, "ctl_auth_phone.json")
		flows := assertJSONRoundTrip[map[string]contract.AuthFlowResponse](t, raw)

		for _, key := range []string{"need_code_app", "need_code_email", "code_invalid", "need_password", "password_invalid", "authorized", "failed"} {
			if _, ok := flows[key]; !ok {
				t.Fatalf("missing phone scenario %q", key)
			}
		}
		if flows["need_code_email"].State != contract.AuthStateNeedCode || flows["need_code_email"].CodeType != contract.CodeTypeEmail {
			t.Fatalf("invalid need_code_email: %+v", flows["need_code_email"])
		}
		if flows["code_invalid"].State != contract.AuthStateNeedCode || flows["code_invalid"].Code != "code_invalid" {
			t.Fatalf("invalid code_invalid: %+v", flows["code_invalid"])
		}
		if flows["password_invalid"].State != contract.AuthStateNeedPassword || flows["password_invalid"].Code != "password_invalid" {
			t.Fatalf("invalid password_invalid: %+v", flows["password_invalid"])
		}
		if flows["authorized"].Account == nil || flows["authorized"].State != contract.AuthStateAuthorized {
			t.Fatalf("invalid authorized: %+v", flows["authorized"])
		}
		if flows["failed"].State != contract.AuthStateFailed || flows["failed"].Code == "" {
			t.Fatalf("invalid failed: %+v", flows["failed"])
		}
	})
}

func TestCtlProxyFixtureNoPlaintextSecrets(t *testing.T) {
	raw := loadFixture(t, "ctl_proxy.json")
	resp := assertJSONRoundTrip[contract.ProxyResponse](t, raw)
	if !resp.OK || !resp.Proxy.HasPassword || resp.Proxy.HasSecret {
		t.Fatalf("unexpected proxy fixture: %+v", resp)
	}

	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("unmarshal generic: %v", err)
	}
	proxyMap, ok := generic["proxy"].(map[string]any)
	if !ok {
		t.Fatalf("proxy object missing")
	}
	if _, leaked := proxyMap["password"]; leaked {
		t.Fatalf("ctl_proxy.json must not contain plaintext password field")
	}
	if _, leaked := proxyMap["secret"]; leaked {
		t.Fatalf("ctl_proxy.json must not contain plaintext secret field")
	}
	if _, ok := proxyMap["hasPassword"]; !ok {
		t.Fatalf("ctl_proxy.json must include hasPassword field")
	}
	if _, ok := proxyMap["hasSecret"]; !ok {
		t.Fatalf("ctl_proxy.json must include hasSecret field")
	}
}

func assertValidMediaRef(t *testing.T, label, ref string) {
	t.Helper()
	parsed, err := mediaref.Parse(ref)
	if err != nil {
		t.Fatalf("%s: invalid media ref %q: %v", label, ref, err)
	}
	if !id.ValidTypeID(parsed.FileID, "file") {
		t.Fatalf("%s: media ref file ID %q is not a valid UUIDv7 TypeID", label, parsed.FileID)
	}
}

func assertValidChannelID(t *testing.T, label, chID string) {
	t.Helper()
	if !id.ValidCrockford(chID, "ch", 6, 26) {
		t.Fatalf("%s: channelID %q failed id.ValidCrockford(v, \"ch\", 6, 26)", label, chID)
	}
	if !id.ValidTypeID(chID, "ch") {
		t.Fatalf("%s: channelID %q is not a valid UUIDv7 TypeID", label, chID)
	}
}

func TestCrossFixtureConsistencyAndMorningIDs(t *testing.T) {
	// 1. Validate all channel avatars.
	chBot := assertJSONRoundTrip[model.Info](t, loadFixture(t, "channel_bot.json"))
	chUser := assertJSONRoundTrip[model.Info](t, loadFixture(t, "channel_user.json"))
	assertValidMediaRef(t, "channel_bot.avatarURL", chBot.AvatarURL)
	assertValidMediaRef(t, "channel_user.avatarURL", chUser.AvatarURL)

	// 2. Load and validate all session fixtures & their avatars.
	type sessEntry struct {
		file    string
		session model.Session
		payload *contract.SessionPayload
	}
	sessionsByID := make(map[string]sessEntry)
	for _, file := range []string{"session_dm.json", "session_bot.json", "session_forum.json", "session_broadcast.json"} {
		sess := assertJSONRoundTrip[model.Session](t, loadFixture(t, file))
		assertValidMediaRef(t, file+".avatarURL", sess.AvatarURL)
		env := assertJSONRoundTrip[contract.SessionPayloadEnvelope](t, []byte(sess.Payload))
		if env.Telegram == nil {
			t.Fatalf("%s: missing payload.telegram", file)
		}
		sessionsByID[sess.ID] = sessEntry{file: file, session: sess, payload: env.Telegram}
	}

	// Cross-file shared resource consistency: bot avatar matches between channel_bot and session_bot.
	if got := sessionsByID["7123456"].session.AvatarURL; got != chBot.AvatarURL {
		t.Fatalf("bot avatarURL mismatch across fixtures: session_bot=%q vs channel_bot=%q", got, chBot.AvatarURL)
	}

	// 3. Validate message_rich.json media refs AND cross-fixture session/subsession consistency (M3 & M4).
	msg := assertJSONRoundTrip[model.Message](t, loadFixture(t, "message_rich.json"))
	msgEnv := assertJSONRoundTrip[contract.MessagePayloadEnvelope](t, []byte(msg.Payload))
	for i, m := range msg.Media {
		assertValidMediaRef(t, "message_rich.media["+string(rune('0'+i))+"]", m.URL)
	}
	for _, r := range msgEnv.Telegram.Reactions {
		if r.CustomEmojiRef != "" {
			assertValidMediaRef(t, "message_rich.reactions.customEmojiRef", r.CustomEmojiRef)
		}
	}

	parentSess, ok := sessionsByID[msg.SessionID]
	if !ok {
		t.Fatalf("message_rich.sessionID %q does not match any session fixture", msg.SessionID)
	}
	if msg.SessionName != parentSess.session.Name {
		t.Fatalf("message_rich.sessionName = %q, want %q (%s)", msg.SessionName, parentSess.session.Name, parentSess.file)
	}
	if (parentSess.payload.ChatType == contract.ChatTypeChannel || !parentSess.payload.IsForum) && msg.SubsessionID != "" {
		t.Fatalf("M3 violation: non-forum/broadcast message (%s, chatType=%q, isForum=%v) must have empty subsessionID, got %q",
			parentSess.file, parentSess.payload.ChatType, parentSess.payload.IsForum, msg.SubsessionID)
	}
	if msgEnv.Telegram.Replies == nil || msgEnv.Telegram.Replies.DiscussionSessionID == "" {
		t.Fatalf("broadcast message_rich should retain replies.discussionSessionID")
	}
	if msgEnv.Telegram.Replies.DiscussionSessionID != parentSess.payload.LinkedDiscussionSessionID {
		t.Fatalf("replies.discussionSessionID = %q, want linkedDiscussionSessionID %q",
			msgEnv.Telegram.Replies.DiscussionSessionID, parentSess.payload.LinkedDiscussionSessionID)
	}
	if _, ok := sessionsByID[msgEnv.Telegram.Replies.DiscussionSessionID]; !ok {
		t.Fatalf("replies.discussionSessionID %q does not match any session fixture", msgEnv.Telegram.Replies.DiscussionSessionID)
	}

	// 4. Validate all channelID values across ctl fixtures & cross-file consistency (M4).
	status := assertJSONRoundTrip[contract.StatusResponse](t, loadFixture(t, "ctl_status.json"))
	channelByAccount := make(map[string]string)
	for _, acc := range status.Accounts {
		assertValidChannelID(t, "ctl_status."+acc.ID, acc.ChannelID)
		channelByAccount[acc.ID] = acc.ChannelID
	}

	qrFlows := assertJSONRoundTrip[map[string]contract.AuthFlowResponse](t, loadFixture(t, "ctl_auth_qr.json"))
	qrAcc := qrFlows["authorized"].Account
	assertValidChannelID(t, "ctl_auth_qr.authorized", qrAcc.ChannelID)
	if qrAcc.ChannelID != channelByAccount[qrAcc.ID] {
		t.Fatalf("ctl_auth_qr channelID %q != ctl_status %q for %s", qrAcc.ChannelID, channelByAccount[qrAcc.ID], qrAcc.ID)
	}

	phoneFlows := assertJSONRoundTrip[map[string]contract.AuthFlowResponse](t, loadFixture(t, "ctl_auth_phone.json"))
	phoneAcc := phoneFlows["authorized"].Account
	assertValidChannelID(t, "ctl_auth_phone.authorized", phoneAcc.ChannelID)
	if phoneAcc.ChannelID != channelByAccount[phoneAcc.ID] {
		t.Fatalf("ctl_auth_phone channelID %q != ctl_status %q for %s", phoneAcc.ChannelID, channelByAccount[phoneAcc.ID], phoneAcc.ID)
	}
}

func TestMessagePayloadMediaPreviewsAndVoiceCafRefRoundTrip(t *testing.T) {
	in := contract.MessagePayloadEnvelope{
		Telegram: &contract.MessagePayload{
			MediaPreviews: []contract.MediaPreview{
				{
					Thumb:    "media://file_01k00000000000000000000001.jpg",
					Stripped: "AQoKAA==",
				},
				{},
				{
					Stripped: "AQgIAA==",
				},
			},
			VoiceCafRef: "media://file_01k00000000000000000000002.caf",
		},
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	got := assertJSONRoundTrip[contract.MessagePayloadEnvelope](t, raw)
	if got.Telegram == nil {
		t.Fatal("telegram payload is nil after round trip")
	}
	if len(got.Telegram.MediaPreviews) != 3 {
		t.Fatalf("len(MediaPreviews) = %d, want 3", len(got.Telegram.MediaPreviews))
	}
	if got.Telegram.MediaPreviews[0].Thumb != in.Telegram.MediaPreviews[0].Thumb ||
		got.Telegram.MediaPreviews[0].Stripped != in.Telegram.MediaPreviews[0].Stripped {
		t.Fatalf("MediaPreviews[0] mismatch: %+v", got.Telegram.MediaPreviews[0])
	}
	if got.Telegram.MediaPreviews[1].Thumb != "" || got.Telegram.MediaPreviews[1].Stripped != "" {
		t.Fatalf("MediaPreviews[1] expected empty slot, got %+v", got.Telegram.MediaPreviews[1])
	}
	if got.Telegram.VoiceCafRef != in.Telegram.VoiceCafRef {
		t.Fatalf("VoiceCafRef = %q, want %q", got.Telegram.VoiceCafRef, in.Telegram.VoiceCafRef)
	}

	// Empty previews and voiceCafRef MUST be omitted in JSON.
	emptyRaw, err := json.Marshal(contract.MessagePayloadEnvelope{Telegram: &contract.MessagePayload{}})
	if err != nil {
		t.Fatalf("marshal empty payload: %v", err)
	}
	if bytes.Contains(emptyRaw, []byte("mediaPreviews")) || bytes.Contains(emptyRaw, []byte("voiceCafRef")) {
		t.Fatalf("expected mediaPreviews and voiceCafRef omitted when empty, got %s", string(emptyRaw))
	}
}

func TestBotCommandBotUsernameAndMessageEntityUserIDRoundTrip(t *testing.T) {
	cmdIn := contract.BotCommand{
		Command:     "deploy",
		Description: "Trigger release deployment",
		BotUsername: "helper_bot",
	}
	cmdRaw, err := json.Marshal(cmdIn)
	if err != nil {
		t.Fatalf("marshal BotCommand: %v", err)
	}
	if !bytes.Contains(cmdRaw, []byte(`"botUsername":"helper_bot"`)) {
		t.Fatalf("expected botUsername in JSON, got %s", string(cmdRaw))
	}
	cmdGot := assertJSONRoundTrip[contract.BotCommand](t, cmdRaw)
	if cmdGot != cmdIn {
		t.Fatalf("BotCommand round trip = %+v, want %+v", cmdGot, cmdIn)
	}

	emptyCmdRaw, err := json.Marshal(contract.BotCommand{Command: "help", Description: "Help"})
	if err != nil {
		t.Fatalf("marshal BotCommand without username: %v", err)
	}
	if bytes.Contains(emptyCmdRaw, []byte("botUsername")) {
		t.Fatalf("expected empty botUsername omitted, got %s", string(emptyCmdRaw))
	}

	entIn := contract.MessageEntity{
		Type:   "mention",
		Offset: 3,
		Length: 3,
		UserID: "20002",
	}
	entRaw, err := json.Marshal(entIn)
	if err != nil {
		t.Fatalf("marshal MessageEntity: %v", err)
	}
	if !bytes.Contains(entRaw, []byte(`"userID":"20002"`)) {
		t.Fatalf("expected userID in JSON, got %s", string(entRaw))
	}
	entGot := assertJSONRoundTrip[contract.MessageEntity](t, entRaw)
	if entGot != entIn {
		t.Fatalf("MessageEntity round trip = %+v, want %+v", entGot, entIn)
	}

	emptyEntRaw, err := json.Marshal(contract.MessageEntity{Type: "mention", Offset: 0, Length: 4})
	if err != nil {
		t.Fatalf("marshal MessageEntity without userID: %v", err)
	}
	if bytes.Contains(emptyEntRaw, []byte("userID")) {
		t.Fatalf("expected empty userID omitted, got %s", string(emptyEntRaw))
	}
}
