package tgid

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/constant"
	"github.com/gotd/td/tg"
)

// Kind distinguishes Telegram peer namespaces.
type Kind uint8

const (
	KindUnknown Kind = iota
	KindUser
	KindChat
	KindChannel
)

// String returns the canonical peer kind name.
func (k Kind) String() string {
	switch k {
	case KindUser:
		return "user"
	case KindChat:
		return "chat"
	case KindChannel:
		return "channel"
	default:
		return "unknown"
	}
}

// Peer represents a validated Telegram peer using arithmetic TDLibPeerID encoding.
type Peer struct {
	Kind      Kind
	PlainID   int64
	TDLibID   constant.TDLibPeerID
	Monoforum bool
}

// SessionID returns the canonical morning sessionID string.
func (p Peer) SessionID() string {
	return strconv.FormatInt(int64(p.TDLibID), 10)
}

// IsChannelBox reports whether messages for this peer live in a per-channel message ID box
// (supergroups, broadcast channels, and monoforums).
func (p Peer) IsChannelBox() bool {
	return p.Kind == KindChannel
}

// ContactID returns the morning contactID for user peers, or empty for chats/channels.
func (p Peer) ContactID() string {
	if p.Kind == KindUser {
		return p.SessionID()
	}
	return ""
}

// GroupID returns the morning groupID for basic chats and channels, or empty for users.
func (p Peer) GroupID() string {
	if p.Kind == KindChat || p.Kind == KindChannel {
		return p.SessionID()
	}
	return ""
}

// FromUser constructs a Peer from a plain Telegram user ID.
func FromUser(plainID int64) (Peer, error) {
	if plainID <= 0 || plainID > constant.MaxTDLibUserID {
		return Peer{}, fmt.Errorf("tgid: invalid user id %d", plainID)
	}
	var td constant.TDLibPeerID
	td.User(plainID)
	if !td.IsUser() || td.ToPlain() != plainID {
		return Peer{}, fmt.Errorf("tgid: user id %d failed arithmetic validation", plainID)
	}
	return Peer{
		Kind:    KindUser,
		PlainID: plainID,
		TDLibID: td,
	}, nil
}

// FromChat constructs a Peer from a plain Telegram basic group chat ID.
func FromChat(plainID int64) (Peer, error) {
	if plainID <= 0 || plainID > constant.MaxTDLibChatID {
		return Peer{}, fmt.Errorf("tgid: invalid chat id %d", plainID)
	}
	var td constant.TDLibPeerID
	td.Chat(plainID)
	if !td.IsChat() || td.ToPlain() != plainID {
		return Peer{}, fmt.Errorf("tgid: chat id %d failed arithmetic validation", plainID)
	}
	return Peer{
		Kind:    KindChat,
		PlainID: plainID,
		TDLibID: td,
	}, nil
}

// FromChannel constructs a Peer from a plain Telegram supergroup, broadcast channel,
// or monoforum channel ID using arithmetic constant.TDLibPeerID conversion.
func FromChannel(plainID int64) (Peer, error) {
	validRegular := plainID > 0 && plainID <= constant.MaxTDLibChannelID
	validMonoforum := plainID >= constant.MinMTProtoMonoforumID && plainID <= constant.MaxMTProtoMonoforumID
	if !validRegular && !validMonoforum {
		return Peer{}, fmt.Errorf("tgid: invalid channel id %d", plainID)
	}
	var td constant.TDLibPeerID
	td.Channel(plainID)
	if !td.IsChannel() || td.ToPlain() != plainID {
		return Peer{}, fmt.Errorf("tgid: channel id %d failed arithmetic validation", plainID)
	}
	return Peer{
		Kind:      KindChannel,
		PlainID:   plainID,
		TDLibID:   td,
		Monoforum: td.IsMonoforum(),
	}, nil
}

// FromTDLib validates and decodes a constant.TDLibPeerID into a Peer.
func FromTDLib(td constant.TDLibPeerID) (Peer, error) {
	switch {
	case td.IsUser():
		return Peer{
			Kind:    KindUser,
			PlainID: td.ToPlain(),
			TDLibID: td,
		}, nil
	case td.IsChat():
		return Peer{
			Kind:    KindChat,
			PlainID: td.ToPlain(),
			TDLibID: td,
		}, nil
	case td.IsChannel():
		return Peer{
			Kind:      KindChannel,
			PlainID:   td.ToPlain(),
			TDLibID:   td,
			Monoforum: td.IsMonoforum(),
		}, nil
	default:
		return Peer{}, fmt.Errorf("tgid: invalid tdlib peer id %d", td)
	}
}

// ParseSessionID parses a canonical decimal sessionID string into a Peer.
func ParseSessionID(sessionID string) (Peer, error) {
	if sessionID == "" {
		return Peer{}, fmt.Errorf("tgid: empty session id")
	}
	raw, err := strconv.ParseInt(sessionID, 10, 64)
	if err != nil {
		return Peer{}, fmt.Errorf("tgid: parse session id %q: %w", sessionID, err)
	}
	// Reject non-canonical forms such as "+123" or "-0123".
	if strconv.FormatInt(raw, 10) != sessionID {
		return Peer{}, fmt.Errorf("tgid: non-canonical session id %q", sessionID)
	}
	return FromTDLib(constant.TDLibPeerID(raw))
}

// FromTGPeer converts a gotd/td tg.PeerClass into a Peer.
func FromTGPeer(peer tg.PeerClass) (Peer, error) {
	switch p := peer.(type) {
	case *tg.PeerUser:
		return FromUser(p.UserID)
	case *tg.PeerChat:
		return FromChat(p.ChatID)
	case *tg.PeerChannel:
		return FromChannel(p.ChannelID)
	default:
		return Peer{}, fmt.Errorf("tgid: unsupported peer type %T", peer)
	}
}

// FormatTopicSubsessionID formats a supergroup forum topic subsessionID.
// General topic (topMsgID == 1) maps to "" (main timeline).
func FormatTopicSubsessionID(topMsgID int) (string, error) {
	if topMsgID <= 0 {
		return "", fmt.Errorf("tgid: invalid topic message id %d", topMsgID)
	}
	if topMsgID == 1 {
		return "", nil
	}
	return "topic:" + strconv.Itoa(topMsgID), nil
}

// ParseTopicSubsessionID parses a forum subsessionID.
// Empty string represents the main timeline / General topic (isTopic=false).
func ParseTopicSubsessionID(subsessionID string) (topMsgID int, isTopic bool, err error) {
	if subsessionID == "" {
		return 0, false, nil
	}
	rest, ok := strings.CutPrefix(subsessionID, "topic:")
	if !ok || rest == "" {
		return 0, false, fmt.Errorf("tgid: invalid topic subsession id %q", subsessionID)
	}
	id, err := strconv.Atoi(rest)
	if err != nil || id <= 1 || strconv.Itoa(id) != rest {
		return 0, false, fmt.Errorf("tgid: invalid topic subsession id %q", subsessionID)
	}
	return id, true, nil
}
