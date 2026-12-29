package mtproto

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

// SharedCountCategories lists the 7 canonical shared media counter keys (SPEC v2 §4.2).
var SharedCountCategories = []string{
	"media",
	"files",
	"links",
	"music",
	"voice",
	"gifs",
	"polls",
}

// BuildMessagesFilter maps a SPEC v2 filter kind string into its native Layer 237 tg.MessagesFilterClass.
func BuildMessagesFilter(kind string) tg.MessagesFilterClass {
	switch kind {
	case "media":
		return &tg.InputMessagesFilterPhotoVideo{}
	case "photos":
		return &tg.InputMessagesFilterPhotos{}
	case "videos":
		return &tg.InputMessagesFilterVideo{}
	case "files":
		return &tg.InputMessagesFilterDocument{}
	case "links":
		return &tg.InputMessagesFilterURL{}
	case "music":
		return &tg.InputMessagesFilterMusic{}
	case "voice":
		return &tg.InputMessagesFilterRoundVoice{}
	case "gifs":
		return &tg.InputMessagesFilterGif{}
	case "polls":
		return &tg.InputMessagesFilterPoll{}
	case "pinned":
		return &tg.InputMessagesFilterPinned{}
	case "mentions":
		return &tg.InputMessagesFilterMyMentions{}
	default:
		return &tg.InputMessagesFilterEmpty{}
	}
}

func sharedCountKeyForFilter(f tg.MessagesFilterClass) string {
	switch f.(type) {
	case *tg.InputMessagesFilterPhotoVideo:
		return "media"
	case *tg.InputMessagesFilterDocument:
		return "files"
	case *tg.InputMessagesFilterURL:
		return "links"
	case *tg.InputMessagesFilterMusic:
		return "music"
	case *tg.InputMessagesFilterRoundVoice:
		return "voice"
	case *tg.InputMessagesFilterGif:
		return "gifs"
	case *tg.InputMessagesFilterPoll:
		return "polls"
	default:
		return ""
	}
}

// FetchSharedCounts executes ONE messages.getSearchCounters RPC passing all 7 native Layer 237 filters
// (PhotoVideo, Document, URL, Music, RoundVoice, Gif, Poll) and optional TopMsgID for forum topics (SPEC v2 §4.2).
func (e *Engine) FetchSharedCounts(ctx context.Context, peer tgid.Peer, subsessionID string) (SharedCountsResult, error) {
	api, _, err := e.api()
	if err != nil {
		return SharedCountsResult{}, err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return SharedCountsResult{}, err
	}

	req := &tg.MessagesGetSearchCountersRequest{
		Peer: inPeer,
		Filters: []tg.MessagesFilterClass{
			&tg.InputMessagesFilterPhotoVideo{},
			&tg.InputMessagesFilterDocument{},
			&tg.InputMessagesFilterURL{},
			&tg.InputMessagesFilterMusic{},
			&tg.InputMessagesFilterRoundVoice{},
			&tg.InputMessagesFilterGif{},
			&tg.InputMessagesFilterPoll{},
		},
	}
	if subsessionID != "" {
		if tid, _, pErr := tgid.ParseTopicSubsessionID(subsessionID); pErr == nil && tid > 1 {
			req.SetTopMsgID(tid)
		}
	}

	counters, err := api.MessagesGetSearchCounters(WithInteractive(ctx), req)
	if err != nil {
		return SharedCountsResult{}, err
	}

	counts := make(map[string]contract.SharedCountEntry, len(SharedCountCategories))
	for _, key := range SharedCountCategories {
		counts[key] = contract.SharedCountEntry{Count: 0}
	}
	for _, c := range counters {
		key := sharedCountKeyForFilter(c.Filter)
		if key == "" {
			continue
		}
		counts[key] = contract.SharedCountEntry{
			Count:   c.Count,
			Inexact: c.Inexact,
		}
	}
	return SharedCountsResult{Counts: counts}, nil
}

// SearchMessagesPage executes ONE messages.search RPC page without mutating main timeline coverage (SPEC v2 §4.2).
// RawMinID and RawCount capture the pre-filter page scan boundaries so callers can paginate cleanly even
// when every item on a page is filtered out locally (e.g. General isolation or multi-filter search).
func (e *Engine) SearchMessagesPage(ctx context.Context, req MessagesSearchPageRequest) (MessagesSearchPageResult, error) {
	api, _, err := e.api()
	if err != nil {
		return MessagesSearchPageResult{}, err
	}
	inPeer, err := e.resolveInputPeer(ctx, req.Peer)
	if err != nil {
		return MessagesSearchPageResult{}, err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}

	tgReq := &tg.MessagesSearchRequest{
		Peer:     inPeer,
		Q:        req.Query,
		Filter:   BuildMessagesFilter(req.FilterKind),
		OffsetID: int(req.OffsetID),
		Limit:    limit,
	}
	if req.SubsessionID != "" {
		if tid, _, pErr := tgid.ParseTopicSubsessionID(req.SubsessionID); pErr == nil && tid > 1 {
			tgReq.SetTopMsgID(tid)
		}
	}
	if req.FromUserID > 0 {
		var fromPeer tg.InputPeerClass
		if self := e.Self(); self != nil && self.ID == req.FromUserID {
			fromPeer = &tg.InputPeerSelf{}
		} else {
			fp, fpErr := e.resolveInputPeer(ctx, tgid.Peer{Kind: tgid.KindUser, PlainID: req.FromUserID})
			if fpErr != nil {
				return MessagesSearchPageResult{}, fpErr
			}
			fromPeer = fp
		}
		tgReq.SetFromID(fromPeer)
	}

	res, err := api.MessagesSearch(WithInteractive(ctx), tgReq)
	if err != nil {
		return MessagesSearchPageResult{}, err
	}

	var (
		rawMsgs  []tg.MessageClass
		rawUsers []tg.UserClass
		rawChats []tg.ChatClass
		totalCnt int
		isExact  bool
	)
	switch v := res.(type) {
	case *tg.MessagesMessages:
		rawMsgs, rawUsers, rawChats, totalCnt, isExact = v.Messages, v.Users, v.Chats, len(v.Messages), true
	case *tg.MessagesMessagesSlice:
		rawMsgs, rawUsers, rawChats, totalCnt = v.Messages, v.Users, v.Chats, v.Count
	case *tg.MessagesChannelMessages:
		rawMsgs, rawUsers, rawChats, totalCnt = v.Messages, v.Users, v.Chats, v.Count
	}

	ents := entitiesFromUsersAndChats(rawUsers, rawChats)
	e.cacheEntities(ctx, ents)

	users := make([]store.UserRecord, 0, len(ents.Users))
	for _, usr := range ents.Users {
		rec := mapper.MapTGUser(usr)
		if ref := e.registerUserAvatar(ctx, usr); ref != "" {
			rec.AvatarFileID = ref
		}
		users = append(users, rec)
	}

	self := e.Self()
	var selfID int64
	var selfUsername string
	if self != nil {
		selfID = self.ID
		selfUsername = self.Username
	}

	rawItems := make([]RawSearchMessage, 0, len(rawMsgs))
	var rawMinID int64
	for _, m := range rawMsgs {
		var rawID int64
		var pinned bool
		switch mv := m.(type) {
		case *tg.Message:
			rawID = int64(mv.ID)
			pinned = mv.Pinned
		case *tg.MessageService:
			rawID = int64(mv.ID)
		case *tg.MessageEmpty:
			rawID = int64(mv.ID)
		}
		if rawID > 0 && (rawMinID == 0 || rawID < rawMinID) {
			rawMinID = rawID
		}
		mm, mErr := mapper.MapTGMessage(ctx, m, ents, selfID, selfUsername, e.opts.Media)
		if mErr != nil {
			mm = nil
		}
		rawItems = append(rawItems, RawSearchMessage{
			RawID:  rawID,
			Mapped: mm,
			Pinned: pinned,
		})
	}

	return MessagesSearchPageResult{
		RawItems:   rawItems,
		Users:      users,
		TotalCount: totalCnt,
		RawMinID:   rawMinID,
		RawCount:   len(rawMsgs),
		Exact:      isExact,
	}, nil
}

// SearchPublicPeers searches Telegram's global username directory via contacts.search (SPEC v2 §4.2).
// Caches access hashes and registers avatars WITHOUT inserting non-joined groups into conversations
// and WITHOUT touching users or bumping directory_seq.
func (e *Engine) SearchPublicPeers(ctx context.Context, query string, limit int) (PublicPeersResult, error) {
	api, _, err := e.api()
	if err != nil {
		return PublicPeersResult{}, err
	}
	if limit <= 0 {
		limit = 10
	}
	res, err := api.ContactsSearch(WithInteractive(ctx), &tg.ContactsSearchRequest{
		Q:     strings.TrimSpace(query),
		Limit: limit,
	})
	if err != nil {
		return PublicPeersResult{}, err
	}

	ents := entitiesFromUsersAndChats(res.Users, res.Chats)
	e.cacheEntities(ctx, ents)

	allPeers := make([]tg.PeerClass, 0, len(res.MyResults)+len(res.Results))
	allPeers = append(allPeers, res.MyResults...)
	allPeers = append(allPeers, res.Results...)

	seen := make(map[string]struct{}, len(allPeers))
	items := make([]contract.PublicPeerItem, 0, len(allPeers))
	for _, p := range allPeers {
		switch pv := p.(type) {
		case *tg.PeerUser:
			uidStr := strconv.FormatInt(pv.UserID, 10)
			if _, dup := seen[uidStr]; dup {
				continue
			}
			usr := ents.Users[pv.UserID]
			if usr == nil {
				continue
			}
			seen[uidStr] = struct{}{}
			canonical, all := mapper.ExtractUsernames(usr.Username, usr.Usernames)
			peerKind := "user"
			if usr.Bot {
				peerKind = "bot"
			}
			rec := mapper.MapTGUser(usr)
			title := mapper.UserDisplayName(rec)
			avatarURL := e.registerUserAvatar(ctx, usr)
			items = append(items, contract.PublicPeerItem{
				PeerID:    uidStr,
				PeerKind:  peerKind,
				Title:     title,
				Username:  canonical,
				Usernames: all,
				AvatarURL: avatarURL,
			})

		case *tg.PeerChannel:
			peer, pErr := tgid.FromChannel(pv.ChannelID)
			if pErr != nil {
				continue
			}
			sid := peer.SessionID()
			if _, dup := seen[sid]; dup {
				continue
			}
			ch := ents.Channels[pv.ChannelID]
			if ch == nil {
				continue
			}
			seen[sid] = struct{}{}
			canonical, all := mapper.ExtractUsernames(ch.Username, ch.Usernames)
			peerKind := contract.ChatTypeSupergroup
			if ch.Broadcast && !ch.Megagroup {
				peerKind = contract.ChatTypeChannel
			}
			avatarURL := e.registerChatAvatar(ctx, sid, ch.Photo)
			items = append(items, contract.PublicPeerItem{
				PeerID:      sid,
				PeerKind:    peerKind,
				Title:       ch.Title,
				Username:    canonical,
				Usernames:   all,
				AvatarURL:   avatarURL,
				MemberCount: ch.ParticipantsCount,
			})

		case *tg.PeerChat:
			peer, pErr := tgid.FromChat(pv.ChatID)
			if pErr != nil {
				continue
			}
			sid := peer.SessionID()
			if _, dup := seen[sid]; dup {
				continue
			}
			chat := ents.Chats[pv.ChatID]
			if chat == nil {
				continue
			}
			seen[sid] = struct{}{}
			avatarURL := e.registerChatAvatar(ctx, sid, chat.Photo)
			items = append(items, contract.PublicPeerItem{
				PeerID:      sid,
				PeerKind:    contract.ChatTypeGroup,
				Title:       chat.Title,
				AvatarURL:   avatarURL,
				MemberCount: chat.ParticipantsCount,
			})
		}
		if len(items) >= limit {
			break
		}
	}

	return PublicPeersResult{Items: items}, nil
}

// TranscribeAudio transcribes a Telegram voice message via messages.transcribeAudio (SPEC v2 §4.3).
func (e *Engine) TranscribeAudio(ctx context.Context, peer tgid.Peer, msgID int64) (contract.TranscribeResult, error) {
	if msgID <= 0 {
		return contract.TranscribeResult{}, fmt.Errorf("mtproto: invalid msgID %d", msgID)
	}
	api, _, err := e.api()
	if err != nil {
		return contract.TranscribeResult{}, err
	}
	inPeer, err := e.resolveInputPeer(ctx, peer)
	if err != nil {
		return contract.TranscribeResult{}, err
	}
	res, err := api.MessagesTranscribeAudio(WithInteractive(ctx), &tg.MessagesTranscribeAudioRequest{
		Peer:  inPeer,
		MsgID: int(msgID),
	})
	if err != nil {
		return contract.TranscribeResult{}, err
	}

	out := contract.TranscribeResult{
		Status: "done",
		Text:   res.Text,
	}
	if res.Pending {
		out.Status = "pending"
	}
	if rem, ok := res.GetTrialRemainsNum(); ok {
		v := rem
		out.TrialRemaining = &v
	}
	if until, ok := res.GetTrialRemainsUntilDate(); ok && until > 0 {
		out.TrialResetAt = time.Unix(int64(until), 0).UTC().Format(time.RFC3339)
	}
	return out, nil
}
