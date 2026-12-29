package tgid

import (
	"testing"

	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
)

func TestChannelArithmeticIDs(t *testing.T) {
	cases := []struct {
		name          string
		plainID       int64
		wantSessionID string
		wantTDLibID   constant.TDLibPeerID
		wantMonoforum bool
	}{
		{
			name:          "7-digit short channel id (arithmetic, NOT -100 prefix concat)",
			plainID:       1234567,
			wantSessionID: "-1000001234567",
			wantTDLibID:   constant.TDLibPeerID(-1000001234567),
			wantMonoforum: false,
		},
		{
			name:          "10-digit regular supergroup/channel id",
			plainID:       1234567890,
			wantSessionID: "-1001234567890",
			wantTDLibID:   constant.TDLibPeerID(-1001234567890),
			wantMonoforum: false,
		},
		{
			name:          "10-digit high regular channel id",
			plainID:       2147483647,
			wantSessionID: "-1002147483647",
			wantTDLibID:   constant.TDLibPeerID(-1002147483647),
			wantMonoforum: false,
		},
		{
			name:          "13-digit monoforum min id",
			plainID:       1002147483649,
			wantSessionID: "-2002147483649",
			wantTDLibID:   constant.TDLibPeerID(-2002147483649),
			wantMonoforum: true,
		},
		{
			name:          "13-digit monoforum mid id",
			plainID:       2500000000000,
			wantSessionID: "-3500000000000",
			wantTDLibID:   constant.TDLibPeerID(-3500000000000),
			wantMonoforum: true,
		},
		{
			name:          "13-digit monoforum max id",
			plainID:       constant.MaxMTProtoMonoforumID,
			wantSessionID: "-4000000000000",
			wantTDLibID:   constant.TDLibPeerID(-4000000000000),
			wantMonoforum: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer, err := FromChannel(tc.plainID)
			if err != nil {
				t.Fatalf("FromChannel(%d): %v", tc.plainID, err)
			}
			if peer.Kind != KindChannel {
				t.Errorf("Kind = %v, want channel", peer.Kind)
			}
			if peer.PlainID != tc.plainID {
				t.Errorf("PlainID = %d, want %d", peer.PlainID, tc.plainID)
			}
			if peer.TDLibID != tc.wantTDLibID {
				t.Errorf("TDLibID = %d, want %d", peer.TDLibID, tc.wantTDLibID)
			}
			if peer.SessionID() != tc.wantSessionID {
				t.Errorf("SessionID() = %q, want %q", peer.SessionID(), tc.wantSessionID)
			}
			if peer.Monoforum != tc.wantMonoforum {
				t.Errorf("Monoforum = %v, want %v", peer.Monoforum, tc.wantMonoforum)
			}
			if !peer.IsChannelBox() {
				t.Errorf("IsChannelBox() = false, want true")
			}
			if peer.GroupID() != tc.wantSessionID || peer.ContactID() != "" {
				t.Errorf("GroupID/ContactID mismatch: group=%q contact=%q", peer.GroupID(), peer.ContactID())
			}

			// Round-trip through ParseSessionID and FromTGPeer.
			parsed, err := ParseSessionID(tc.wantSessionID)
			if err != nil {
				t.Fatalf("ParseSessionID(%q): %v", tc.wantSessionID, err)
			}
			if parsed != peer {
				t.Errorf("ParseSessionID round-trip = %+v, want %+v", parsed, peer)
			}
			fromTG, err := FromTGPeer(&tg.PeerChannel{ChannelID: tc.plainID})
			if err != nil {
				t.Fatalf("FromTGPeer: %v", err)
			}
			if fromTG != peer {
				t.Errorf("FromTGPeer = %+v, want %+v", fromTG, peer)
			}
		})
	}
}

func TestUserAndChatIDs(t *testing.T) {
	userPeer, err := FromUser(987654321)
	if err != nil {
		t.Fatalf("FromUser: %v", err)
	}
	if userPeer.Kind != KindUser || userPeer.SessionID() != "987654321" || userPeer.IsChannelBox() {
		t.Fatalf("unexpected user peer: %+v", userPeer)
	}
	if userPeer.ContactID() != "987654321" || userPeer.GroupID() != "" {
		t.Fatalf("unexpected user contact/group ids: %+v", userPeer)
	}
	if p, err := FromTGPeer(&tg.PeerUser{UserID: 987654321}); err != nil || p != userPeer {
		t.Fatalf("FromTGPeer user mismatch: %+v, %v", p, err)
	}

	chatPeer, err := FromChat(420001)
	if err != nil {
		t.Fatalf("FromChat: %v", err)
	}
	if chatPeer.Kind != KindChat || chatPeer.SessionID() != "-420001" || chatPeer.IsChannelBox() {
		t.Fatalf("unexpected chat peer: %+v", chatPeer)
	}
	if chatPeer.GroupID() != "-420001" || chatPeer.ContactID() != "" {
		t.Fatalf("unexpected chat contact/group ids: %+v", chatPeer)
	}
	if p, err := FromTGPeer(&tg.PeerChat{ChatID: 420001}); err != nil || p != chatPeer {
		t.Fatalf("FromTGPeer chat mismatch: %+v, %v", p, err)
	}
}

func TestInvalidPeerIDs(t *testing.T) {
	if _, err := FromUser(0); err == nil {
		t.Error("expected error for user 0")
	}
	if _, err := FromUser(-1); err == nil {
		t.Error("expected error for negative user")
	}
	if _, err := FromUser(constant.MaxTDLibUserID + 1); err == nil {
		t.Error("expected error for user overflow")
	}
	if _, err := FromChat(0); err == nil {
		t.Error("expected error for chat 0")
	}
	if _, err := FromChat(constant.MaxTDLibChatID + 1); err == nil {
		t.Error("expected error for chat overflow")
	}
	for _, invalidCh := range []int64{
		0,
		-100,
		constant.MaxTDLibChannelID + 1,
		constant.MinMTProtoMonoforumID - 1,
		constant.MaxMTProtoMonoforumID + 1,
	} {
		if _, err := FromChannel(invalidCh); err == nil {
			t.Errorf("expected error for invalid channel plainID %d", invalidCh)
		}
	}

	for _, raw := range []string{
		"",
		"0",
		"-1000000000000",
		"-2000000000000",
		"-4000000000001",
		"+12345",
		"012345",
		"-0123",
		" 12345",
		"-100abc",
	} {
		if _, err := ParseSessionID(raw); err == nil {
			t.Errorf("expected error for invalid sessionID %q", raw)
		}
	}
}

func TestTopicSubsessionID(t *testing.T) {
	gen, err := FormatTopicSubsessionID(1)
	if err != nil || gen != "" {
		t.Fatalf("General topic = (%q, %v), want (\"\", nil)", gen, err)
	}
	sub, err := FormatTopicSubsessionID(42)
	if err != nil || sub != "topic:42" {
		t.Fatalf("Topic 42 = (%q, %v), want (\"topic:42\", nil)", sub, err)
	}
	if _, err := FormatTopicSubsessionID(0); err == nil {
		t.Error("expected error for topic 0")
	}

	id, isTopic, err := ParseTopicSubsessionID("")
	if err != nil || isTopic || id != 0 {
		t.Fatalf("Parse empty = (%d, %v, %v), want (0, false, nil)", id, isTopic, err)
	}
	id, isTopic, err = ParseTopicSubsessionID("topic:42")
	if err != nil || !isTopic || id != 42 {
		t.Fatalf("Parse topic:42 = (%d, %v, %v), want (42, true, nil)", id, isTopic, err)
	}
	for _, bad := range []string{"topic:1", "topic:0", "topic:-5", "topic:042", "comments:55", "topic:"} {
		if _, _, err := ParseTopicSubsessionID(bad); err == nil {
			t.Errorf("expected error for invalid subsessionID %q", bad)
		}
	}
}
