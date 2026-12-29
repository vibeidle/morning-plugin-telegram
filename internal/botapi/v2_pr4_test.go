package botapi

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestPR4BotAPIGetChatFullInfoMemberCountAdminsForwardPinUnpin(t *testing.T) {
	t.Parallel()
	const token = "777888999:SYNTH_PR4_WIRE_TOKEN"

	var (
		gotGetChatBody     map[string]any
		gotMemberCountBody map[string]any
		gotAdminsBody      map[string]any
		gotForwardBodies   []map[string]any
		gotPinBodies       []map[string]any
		gotUnpinBodies     []map[string]any
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]any
		_ = json.UnmarshalRead(r.Body, &body)

		switch r.URL.Path {
		case "/bot" + token + "/getChat":
			gotGetChatBody = body
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"id": -1001234567890,
					"type": "supergroup",
					"title": "Ops Forum",
					"username": "ops_forum",
					"active_usernames": ["ops_forum", "ops_mirror"],
					"first_name": "",
					"last_name": "",
					"is_forum": true,
					"bio": "ignored_on_group",
					"description": "Operations supergroup",
					"invite_link": "https://t.me/+syntheticInvite123",
					"linked_chat_id": -1009998887777,
					"slow_mode_delay": 30,
					"permissions": {
						"can_send_messages": true,
						"can_pin_messages": true,
						"can_invite_users": true,
						"can_manage_topics": false
					},
					"pinned_message": {
						"message_id": 88,
						"message_thread_id": 50,
						"is_topic_message": true,
						"date": 1735300000,
						"chat": {"id": -1001234567890, "type": "supergroup", "title": "Ops Forum", "is_forum": true},
						"from": {"id": 10001, "is_bot": false, "first_name": "Alice", "username": "alice_ops"},
						"text": "Deployment runbook pinned"
					}
				}
			}`))
		case "/bot" + token + "/getChatMemberCount":
			gotMemberCountBody = body
			_, _ = w.Write([]byte(`{"ok":true,"result":142}`))
		case "/bot" + token + "/getChatAdministrators":
			gotAdminsBody = body
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": [
					{
						"status": "creator",
						"user": {"id": 10001, "is_bot": false, "first_name": "Alice", "username": "alice_ops"},
						"custom_title": "Founder",
						"is_anonymous": false
					},
					{
						"status": "administrator",
						"user": {"id": 777888999, "is_bot": true, "first_name": "OpsBot", "username": "ops_bot"},
						"custom_title": "Bot Admin",
						"is_anonymous": false,
						"can_manage_chat": true,
						"can_post_messages": true,
						"can_edit_messages": true,
						"can_invite_users": true,
						"can_pin_messages": true
					}
				]
			}`))
		case "/bot" + token + "/forwardMessage":
			gotForwardBodies = append(gotForwardBodies, body)
			_, _ = w.Write([]byte(`{
				"ok": true,
				"result": {
					"message_id": 901,
					"message_thread_id": 50,
					"is_topic_message": true,
					"date": 1735300100,
					"chat": {"id": -1001234567890, "type": "supergroup", "title": "Ops Forum", "is_forum": true},
					"from": {"id": 777888999, "is_bot": true, "first_name": "OpsBot", "username": "ops_bot"},
					"forward_origin": {
						"type": "user",
						"date": 1735299000,
						"sender_user": {"id": 10002, "is_bot": false, "first_name": "Bob", "username": "bob_src"}
					},
					"text": "forwarded payload"
				}
			}`))
		case "/bot" + token + "/pinChatMessage":
			gotPinBodies = append(gotPinBodies, body)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case "/bot" + token + "/unpinChatMessage":
			gotUnpinBodies = append(gotUnpinBodies, body)
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(token, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	ctx := context.Background()

	// 1. GetChat full fields
	info, err := c.GetChat(ctx, -1001234567890)
	if err != nil {
		t.Fatalf("GetChat: %v", err)
	}
	if int64(gotGetChatBody["chat_id"].(float64)) != -1001234567890 {
		t.Fatalf("getChat request chat_id = %v", gotGetChatBody["chat_id"])
	}
	if info.ID != -1001234567890 || info.Type != "supergroup" || info.Title != "Ops Forum" ||
		info.Username != "ops_forum" || !slices.Equal(info.ActiveUsernames, []string{"ops_forum", "ops_mirror"}) ||
		!info.IsForum || info.Description != "Operations supergroup" ||
		info.InviteLink != "https://t.me/+syntheticInvite123" ||
		info.LinkedChatID != -1009998887777 || info.SlowModeDelay != 30 {
		t.Fatalf("ChatFullInfo fields mismatch: %+v", info)
	}
	if info.Permissions == nil || !info.Permissions.CanSendMessages || !info.Permissions.CanPinMessages || !info.Permissions.CanInviteUsers || info.Permissions.CanManageTopics {
		t.Fatalf("ChatFullInfo.Permissions = %+v", info.Permissions)
	}
	if info.PinnedMessage == nil || info.PinnedMessage.MessageID != 88 || info.PinnedMessage.MessageThreadID != 50 ||
		!info.PinnedMessage.IsTopicMessage || info.PinnedMessage.Text != "Deployment runbook pinned" {
		t.Fatalf("ChatFullInfo.PinnedMessage = %+v", info.PinnedMessage)
	}

	// 2. GetChatMemberCount
	count, err := c.GetChatMemberCount(ctx, -1001234567890)
	if err != nil || count != 142 || int64(gotMemberCountBody["chat_id"].(float64)) != -1001234567890 {
		t.Fatalf("GetChatMemberCount = (%d, %v), body=%v", count, err, gotMemberCountBody)
	}

	// 3. GetChatAdministrators
	admins, err := c.GetChatAdministrators(ctx, -1001234567890)
	if err != nil || len(admins) != 2 || int64(gotAdminsBody["chat_id"].(float64)) != -1001234567890 {
		t.Fatalf("GetChatAdministrators = (%+v, %v), body=%v", admins, err, gotAdminsBody)
	}
	if admins[0].Status != "creator" || admins[0].CustomTitle != "Founder" || admins[0].User.Username != "alice_ops" {
		t.Fatalf("admins[0] = %+v", admins[0])
	}
	if admins[1].Status != "administrator" || !admins[1].User.IsBot || !admins[1].CanPinMessages ||
		!admins[1].CanManageChat || !admins[1].CanPostMessages || !admins[1].CanEditMessages || !admins[1].CanInviteUsers {
		t.Fatalf("admins[1] = %+v", admins[1])
	}

	// 4. ForwardMessage (with & without message_thread_id / disable_notification)
	msg1, err := c.ForwardMessage(ctx, ForwardMessageRequest{
		ChatID:     -1001234567890,
		FromChatID: 42,
		MessageID:  77,
	})
	if err != nil || msg1.MessageID != 901 || msg1.ForwardOrigin == nil || msg1.ForwardOrigin.SenderUser == nil || msg1.ForwardOrigin.SenderUser.Username != "bob_src" {
		t.Fatalf("ForwardMessage plain = (%+v, %v)", msg1, err)
	}
	msg2, err := c.ForwardMessage(ctx, ForwardMessageRequest{
		ChatID:              -1001234567890,
		MessageThreadID:     50,
		FromChatID:          42,
		MessageID:           78,
		DisableNotification: true,
	})
	if err != nil || msg2.MessageThreadID != 50 {
		t.Fatalf("ForwardMessage topic = (%+v, %v)", msg2, err)
	}
	if len(gotForwardBodies) != 2 {
		t.Fatalf("expected 2 forwardMessage calls, got %d", len(gotForwardBodies))
	}
	if _, hasThread := gotForwardBodies[0]["message_thread_id"]; hasThread {
		t.Fatalf("plain forwardMessage should omit message_thread_id: %v", gotForwardBodies[0])
	}
	if int64(gotForwardBodies[1]["message_thread_id"].(float64)) != 50 || gotForwardBodies[1]["disable_notification"] != true {
		t.Fatalf("topic forwardMessage body mismatch: %v", gotForwardBodies[1])
	}

	// 5. PinChatMessage (normal + silent)
	if err := c.PinChatMessage(ctx, -1001234567890, 88, false); err != nil {
		t.Fatalf("PinChatMessage normal: %v", err)
	}
	if err := c.PinChatMessage(ctx, -1001234567890, 89, true); err != nil {
		t.Fatalf("PinChatMessage silent: %v", err)
	}
	if len(gotPinBodies) != 2 {
		t.Fatalf("expected 2 pinChatMessage calls, got %d", len(gotPinBodies))
	}
	if _, hasSilent := gotPinBodies[0]["disable_notification"]; hasSilent {
		t.Fatalf("non-silent pinChatMessage should omit disable_notification: %v", gotPinBodies[0])
	}
	if gotPinBodies[1]["disable_notification"] != true || int64(gotPinBodies[1]["message_id"].(float64)) != 89 {
		t.Fatalf("silent pinChatMessage body mismatch: %v", gotPinBodies[1])
	}

	// 6. UnpinChatMessage (explicit msgID + omitted msgID)
	if err := c.UnpinChatMessage(ctx, -1001234567890, 88); err != nil {
		t.Fatalf("UnpinChatMessage with id: %v", err)
	}
	if err := c.UnpinChatMessage(ctx, -1001234567890, 0); err != nil {
		t.Fatalf("UnpinChatMessage latest: %v", err)
	}
	if len(gotUnpinBodies) != 2 {
		t.Fatalf("expected 2 unpinChatMessage calls, got %d", len(gotUnpinBodies))
	}
	if int64(gotUnpinBodies[0]["message_id"].(float64)) != 88 {
		t.Fatalf("unpinChatMessage[0] body = %v", gotUnpinBodies[0])
	}
	if _, hasID := gotUnpinBodies[1]["message_id"]; hasID {
		t.Fatalf("unpinChatMessage(0) should omit message_id: %v", gotUnpinBodies[1])
	}
}

func TestPR4BotAPIErrors429And403And400ZeroTokenLeak(t *testing.T) {
	t.Parallel()
	const token = "777888999:SECRET_PR4_NEVER_LEAK_TOKEN"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/getChatAdministrators"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot is not a member for /bot` + token + `/getChatAdministrators"}`))
		case strings.HasSuffix(r.URL.Path, "/forwardMessage"):
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests for bot` + token + `","parameters":{"retry_after":17}}`))
		case strings.HasSuffix(r.URL.Path, "/pinChatMessage"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: not enough rights to pin message (` + token + `)"}`))
		case strings.HasSuffix(r.URL.Path, "/unpinChatMessage"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: message to unpin not found"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(token, WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()
	ctx := context.Background()

	_, err = c.GetChatAdministrators(ctx, -1001234567890)
	if err == nil || KindOf(err) != ErrKindForbidden {
		t.Fatalf("GetChatAdministrators 403 = (%v, kind=%q), want forbidden", err, KindOf(err))
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked in 403 error: %s", err.Error())
	}

	_, err = c.ForwardMessage(ctx, ForwardMessageRequest{ChatID: 42, FromChatID: 42, MessageID: 1})
	if err == nil || KindOf(err) != ErrKindFloodWait || RetryAfterOf(err) != 17 {
		t.Fatalf("ForwardMessage 429 = (%v, kind=%q, ra=%d), want (flood_wait, 17)", err, KindOf(err), RetryAfterOf(err))
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked in 429 error: %s", err.Error())
	}

	err = c.PinChatMessage(ctx, -1001234567890, 10, false)
	if err == nil || KindOf(err) != ErrKindBadRequest {
		t.Fatalf("PinChatMessage 400 = (%v, kind=%q), want bad_request", err, KindOf(err))
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("token leaked in 400 error: %s", err.Error())
	}

	err = c.UnpinChatMessage(ctx, -1001234567890, 10)
	if err == nil || KindOf(err) != ErrKindBadRequest {
		t.Fatalf("UnpinChatMessage 400 = (%v, kind=%q), want bad_request", err, KindOf(err))
	}
}
