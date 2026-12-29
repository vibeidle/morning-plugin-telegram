package channel

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"
	morningchannel "github.com/vibeidle/morning/pkg/channel"
	"github.com/vibeidle/morning/pkg/channel/content"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
	"github.com/vibeidle/morning-plugin-telegram/internal/tgid"
)

const (
	maxSearchChatPages = 5
)

// flexibleInt64 unmarshals a non-negative int64 from either a JSON integer (199) or a numeric string ("199"),
// so both Go/AI callers and the React frontend (which passes string message IDs) interoperate seamlessly.
type flexibleInt64 int64

func (f *flexibleInt64) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	val, err := dec.ReadValue()
	if err != nil {
		return err
	}
	trimmed := strings.TrimSpace(string(val))
	if trimmed == "" || trimmed == "null" {
		*f = 0
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(val, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			*f = 0
			return nil
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid integer string %q", s)
		}
		*f = flexibleInt64(n)
		return nil
	}
	var n int64
	if err := json.Unmarshal(val, &n); err != nil {
		return err
	}
	*f = flexibleInt64(n)
	return nil
}

// SharedCountsResponse is returned by peer.shared_counts (SPEC v2 §4.2).
type SharedCountsResponse struct {
	Counts map[string]contract.SharedCountEntry `json:"counts"`
	Scope  string                               `json:"scope"` // "upstream" | "local_cached" | "local_since_join"
}

// SharedMediaResponse is returned by peer.shared_media (SPEC v2 §4.2).
type SharedMediaResponse struct {
	Items        []model.Message `json:"items"`
	HasMore      bool            `json:"hasMore"`
	NextOffsetID int64           `json:"nextOffsetID"`
	TotalCount   int             `json:"totalCount"`
	Scope        string          `json:"scope"` // "upstream" | "local_cached" | "local_since_join"
}

// SearchChatResponse is returned by search.chat (SPEC v2 §4.2).
type SearchChatResponse struct {
	Items        []contract.SearchHitMessage `json:"items"`
	HasMore      bool                        `json:"hasMore"`
	NextOffsetID int64                       `json:"nextOffsetID,omitempty"`
	TotalCount   *int                        `json:"totalCount,omitempty"`
	Source       string                      `json:"source"` // "upstream" | "local" | "empty"
}

// SearchPublicPeersResponse is returned by peer.search_public (SPEC v2 §4.2).
type SearchPublicPeersResponse struct {
	Items []contract.PublicPeerItem `json:"items"`
}

type sharedCountsCacheEntry struct {
	counts   map[string]contract.SharedCountEntry
	cachedAt time.Time
}

func sharedCountsCacheKey(sessionID, subsessionID string) string {
	return sessionID + "\x00" + subsessionID
}

func isValidSharedMediaKind(kind string) bool {
	switch kind {
	case "media", "photos", "videos", "files", "links", "music", "voice", "gifs", "polls":
		return true
	default:
		return false
	}
}

func isValidSearchChatKind(kind string) bool {
	return kind == "" || kind == "all" || isValidSharedMediaKind(kind)
}

type messageClassification struct {
	isPhoto    bool
	isVideo    bool
	isMedia    bool
	isFile     bool
	isLink     bool
	isMusic    bool
	isVoice    bool
	isGif      bool
	isPoll     bool
	env        contract.MessagePayloadEnvelope
	mediaItems []model.Media
}

func classifyMessageRecord(rec store.MessageRecord) messageClassification {
	var c messageClassification
	if rec.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(rec.PayloadJSON), &c.env)
	}
	if rec.MediaJSON != "" && rec.MediaJSON != "[]" {
		_ = json.Unmarshal([]byte(rec.MediaJSON), &c.mediaItems)
	}

	isGif := c.env.Telegram != nil && c.env.Telegram.IsAnimation
	isVideoNote := c.env.Telegram != nil && c.env.Telegram.IsVideoNote

	c.isPhoto = rec.MsgType == model.MessageTypeImage
	c.isGif = isGif
	c.isVideo = rec.MsgType == model.MessageTypeVideo && !isGif && !isVideoNote
	c.isMedia = c.isPhoto || c.isVideo
	c.isVoice = rec.MsgType == model.MessageTypeVoice || isVideoNote

	hasAudioMIME := false
	for _, m := range c.mediaItems {
		if strings.HasPrefix(strings.ToLower(m.MIMEType), "audio/") {
			hasAudioMIME = true
			break
		}
	}
	c.isMusic = rec.MsgType == model.MessageTypeFile && hasAudioMIME
	c.isFile = rec.MsgType == model.MessageTypeFile && !c.isMusic
	c.isPoll = c.env.Telegram != nil && c.env.Telegram.Poll != nil

	hasValidLinkPayload := false
	if c.env.Link != nil {
		if strings.TrimSpace(c.env.Link.URL) != "" {
			_, hasValidLinkPayload = mapper.NormalizeLinkURL(c.env.Link.URL, true)
		} else if strings.TrimSpace(c.env.Link.Title) != "" {
			hasValidLinkPayload = true
		}
	}
	hasURLEntity := false
	if c.env.Telegram != nil {
		for _, ent := range c.env.Telegram.Entities {
			if mapper.IsValidLinkEntity(rec.Content, ent) {
				hasURLEntity = true
				break
			}
		}
	}
	hasURLText := len(mapper.ExtractURLsFromText(rec.Content)) > 0
	c.isLink = rec.MsgType == model.MessageTypeLink || hasValidLinkPayload || hasURLEntity || hasURLText

	return c
}

// sanitizeSharedLinkRecord cleans trailing quotes/punctuation from link URLs and removes
// false-positive bare filename link entities (e.g. README.md / AGENTS.md) when returning
// items for peer.shared_media(kind="links").
func sanitizeSharedLinkRecord(rec store.MessageRecord) store.MessageRecord {
	var env contract.MessagePayloadEnvelope
	if rec.PayloadJSON != "" {
		_ = json.Unmarshal([]byte(rec.PayloadJSON), &env)
	}

	changed := false
	var firstCleanURL string

	if env.Link != nil && strings.TrimSpace(env.Link.URL) != "" {
		if norm, ok := mapper.NormalizeLinkURL(env.Link.URL, true); ok {
			if norm != env.Link.URL {
				env.Link.URL = norm
				changed = true
			}
			firstCleanURL = norm
		} else {
			env.Link = nil
			changed = true
		}
	}

	if env.Telegram != nil && len(env.Telegram.Entities) > 0 {
		cleaned := make([]contract.MessageEntity, 0, len(env.Telegram.Entities))
		for _, ent := range env.Telegram.Entities {
			if ent.Type == "url" || ent.Type == "text_link" {
				norm, ok := mapper.CleanEntityLinkURL(rec.Content, ent)
				if !ok {
					changed = true
					continue
				}
				if ent.URL != norm {
					ent.URL = norm
					changed = true
				}
				if firstCleanURL == "" {
					firstCleanURL = norm
				}
			}
			cleaned = append(cleaned, ent)
		}
		if len(cleaned) != len(env.Telegram.Entities) {
			env.Telegram.Entities = cleaned
			changed = true
		} else {
			env.Telegram.Entities = cleaned
		}
	}

	if firstCleanURL == "" {
		if urls := mapper.ExtractURLsFromText(rec.Content); len(urls) > 0 {
			firstCleanURL = urls[0]
		}
	}
	if env.Link == nil && firstCleanURL != "" {
		env.Link = &content.Link{URL: firstCleanURL}
		changed = true
	}

	if changed {
		if raw, err := json.Marshal(env); err == nil {
			rec.PayloadJSON = string(raw)
		}
	}
	return rec
}

func matchMessageKind(rec store.MessageRecord, kind string) bool {
	if kind == "" || kind == "all" {
		return true
	}
	c := classifyMessageRecord(rec)
	switch kind {
	case "media":
		return c.isMedia
	case "photos":
		return c.isPhoto
	case "videos":
		return c.isVideo
	case "files":
		return c.isFile
	case "links":
		return c.isLink
	case "music":
		return c.isMusic
	case "voice":
		return c.isVoice
	case "gifs":
		return c.isGif
	case "polls":
		return c.isPoll
	default:
		return false
	}
}

func matchLocalQuery(rec store.MessageRecord, c messageClassification, lowerQuery string) bool {
	if lowerQuery == "" {
		return true
	}
	if strings.Contains(strings.ToLower(rec.Content), lowerQuery) {
		return true
	}
	if c.env.Transcript != "" && strings.Contains(strings.ToLower(c.env.Transcript), lowerQuery) {
		return true
	}
	if c.env.Link != nil {
		if strings.Contains(strings.ToLower(c.env.Link.URL), lowerQuery) ||
			strings.Contains(strings.ToLower(c.env.Link.Title), lowerQuery) ||
			strings.Contains(strings.ToLower(c.env.Link.Description), lowerQuery) {
			return true
		}
	}
	if c.env.Telegram != nil && c.env.Telegram.Poll != nil {
		if strings.Contains(strings.ToLower(c.env.Telegram.Poll.Question), lowerQuery) {
			return true
		}
	}
	for _, m := range c.mediaItems {
		if m.Name != "" && strings.Contains(strings.ToLower(m.Name), lowerQuery) {
			return true
		}
	}
	return false
}

func computeLocalSharedCounts(ctx context.Context, st *store.Store, sessionID, subsessionID, scope string) (SharedCountsResponse, error) {
	recs, err := st.ListVisibleSessionMessages(ctx, sessionID, subsessionID)
	if err != nil {
		return SharedCountsResponse{}, errors.ErrInternal.Wrap(err, "Failed to query local messages for shared counts.")
	}
	counts := make(map[string]contract.SharedCountEntry, len(mtproto.SharedCountCategories))
	for _, key := range mtproto.SharedCountCategories {
		counts[key] = contract.SharedCountEntry{Count: 0}
	}
	for _, rec := range recs {
		c := classifyMessageRecord(rec)
		if c.isMedia {
			e := counts["media"]
			e.Count++
			counts["media"] = e
		}
		if c.isFile {
			e := counts["files"]
			e.Count++
			counts["files"] = e
		}
		if c.isLink {
			e := counts["links"]
			e.Count++
			counts["links"] = e
		}
		if c.isMusic {
			e := counts["music"]
			e.Count++
			counts["music"] = e
		}
		if c.isVoice {
			e := counts["voice"]
			e.Count++
			counts["voice"] = e
		}
		if c.isGif {
			e := counts["gifs"]
			e.Count++
			counts["gifs"] = e
		}
		if c.isPoll {
			e := counts["polls"]
			e.Count++
			counts["polls"] = e
		}
	}
	return SharedCountsResponse{
		Counts: counts,
		Scope:  scope,
	}, nil
}

func queryLocalSharedMedia(
	ctx context.Context,
	st *store.Store,
	sessionID, subsessionID, kind, query string,
	offsetID int64,
	limit int,
	scope string,
	hydrate func(sessionName string, recs []store.MessageRecord) []model.Message,
) (SharedMediaResponse, error) {
	recs, err := st.ListVisibleSessionMessages(ctx, sessionID, subsessionID)
	if err != nil {
		return SharedMediaResponse{}, errors.ErrInternal.Wrap(err, "Failed to query local messages for shared media.")
	}
	lowerQuery := strings.ToLower(strings.TrimSpace(query))
	totalCount := 0
	pageRecs := make([]store.MessageRecord, 0, limit)
	hasMore := false

	for _, rec := range recs {
		c := classifyMessageRecord(rec)
		if !matchClassifiedKind(c, kind) {
			continue
		}
		if !matchLocalQuery(rec, c, lowerQuery) {
			continue
		}
		totalCount++
		if offsetID > 0 && rec.MsgID >= offsetID {
			continue
		}
		if len(pageRecs) < limit {
			pageRecs = append(pageRecs, rec)
		} else {
			hasMore = true
		}
	}

	var nextOffsetID int64
	if len(pageRecs) > 0 {
		nextOffsetID = pageRecs[len(pageRecs)-1].MsgID
	}

	conv, _, _ := st.GetConversation(ctx, sessionID)
	if kind == "links" {
		for i := range pageRecs {
			pageRecs[i] = sanitizeSharedLinkRecord(pageRecs[i])
		}
	}
	items := hydrate(conv.Title, pageRecs)
	if items == nil {
		items = []model.Message{}
	}
	return SharedMediaResponse{
		Items:        items,
		HasMore:      hasMore,
		NextOffsetID: nextOffsetID,
		TotalCount:   totalCount,
		Scope:        scope,
	}, nil
}

func matchClassifiedKind(c messageClassification, kind string) bool {
	switch kind {
	case "", "all":
		return true
	case "media":
		return c.isMedia
	case "photos":
		return c.isPhoto
	case "videos":
		return c.isVideo
	case "files":
		return c.isFile
	case "links":
		return c.isLink
	case "music":
		return c.isMusic
	case "voice":
		return c.isVoice
	case "gifs":
		return c.isGif
	case "polls":
		return c.isPoll
	default:
		return false
	}
}

func attachTopicTitles(ctx context.Context, st *store.Store, sessionID string, msgs []model.Message) []contract.SearchHitMessage {
	hits := make([]contract.SearchHitMessage, 0, len(msgs))
	var topicTitles map[string]string
	for _, m := range msgs {
		title := ""
		if m.SubsessionID != "" && st != nil {
			if topicTitles == nil {
				topicTitles = make(map[string]string)
			}
			if cached, ok := topicTitles[m.SubsessionID]; ok {
				title = cached
			} else {
				if topic, found, err := st.GetTopic(ctx, sessionID, m.SubsessionID); err == nil && found {
					title = topic.Title
				}
				topicTitles[m.SubsessionID] = title
			}
		}
		hits = append(hits, contract.SearchHitMessage{
			Message:    m,
			TopicTitle: title,
		})
	}
	return hits
}

func queryLocalChatSearch(
	ctx context.Context,
	st *store.Store,
	sessionID, subsessionID, query, fromUserID, kind string,
	pinned, mentions bool,
	offsetID int64,
	limit int,
	hydrate func(sessionName string, recs []store.MessageRecord) []model.Message,
) (SearchChatResponse, error) {
	conv, _, err := st.GetConversation(ctx, sessionID)
	if err != nil {
		return SearchChatResponse{}, errors.ErrInternal.Wrap(err, "Failed to read conversation for local search.chat.")
	}
	recs, err := st.ListVisibleSessionMessages(ctx, sessionID, subsessionID)
	if err != nil {
		return SearchChatResponse{}, errors.ErrInternal.Wrap(err, "Failed to query local messages for search.chat.")
	}

	lowerQuery := strings.ToLower(strings.TrimSpace(query))
	totalCount := 0
	pageRecs := make([]store.MessageRecord, 0, limit)
	hasMore := false

	for _, rec := range recs {
		if pinned && (conv.PinnedMsgID <= 0 || rec.MsgID != conv.PinnedMsgID) {
			continue
		}
		if mentions && !rec.IsMentionSelf {
			continue
		}
		if fromUserID != "" && rec.SenderID != fromUserID {
			continue
		}
		c := classifyMessageRecord(rec)
		if !matchClassifiedKind(c, kind) {
			continue
		}
		if !matchLocalQuery(rec, c, lowerQuery) {
			continue
		}
		totalCount++
		if offsetID > 0 && rec.MsgID >= offsetID {
			continue
		}
		if len(pageRecs) < limit {
			pageRecs = append(pageRecs, rec)
		} else {
			hasMore = true
		}
	}

	var nextOffsetID int64
	if len(pageRecs) > 0 {
		nextOffsetID = pageRecs[len(pageRecs)-1].MsgID
	}

	hydrated := hydrate(conv.Title, pageRecs)
	hits := attachTopicTitles(ctx, st, sessionID, hydrated)
	tc := totalCount
	return SearchChatResponse{
		Items:        hits,
		HasMore:      hasMore,
		NextOffsetID: nextOffsetID,
		TotalCount:   &tc,
		Source:       "local",
	}, nil
}

// --- UserService PR #3 Extension Tool Handlers (SPEC v2 §4.2, §4.3, §4.4, §4.5) ---

func (u *UserService) handlePeerSharedCounts(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.shared_counts arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	sid := peer.SessionID()

	if !u.isUpstreamOnline() {
		resp, lErr := computeLocalSharedCounts(ctx, u.store, sid, req.SubsessionID, "local_cached")
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	cacheKey := sharedCountsCacheKey(sid, req.SubsessionID)
	now := u.now()
	u.sharedCountsMu.RLock()
	cached, hit := u.sharedCountsCache[cacheKey]
	u.sharedCountsMu.RUnlock()
	if hit && now.Sub(cached.cachedAt) < inspectorCacheTTL {
		return call.JSON(SharedCountsResponse{
			Counts: maps.Clone(cached.counts),
			Scope:  "upstream",
		})
	}

	res, fErr := u.backend.FetchSharedCounts(ctx, peer, req.SubsessionID)
	if fErr != nil {
		if !telegram.IsFrozen(fErr) && !telegram.IsAuthLost(fErr) {
			if _, isFlood := mtproto.RetryAfterSeconds(fErr); !isFlood {
				if resp, lErr := computeLocalSharedCounts(ctx, u.store, sid, req.SubsessionID, "local_cached"); lErr == nil {
					return call.JSON(resp)
				}
			}
		}
		return u.failUserCall(call, fErr, nil)
	}

	counts := make(map[string]contract.SharedCountEntry, len(mtproto.SharedCountCategories))
	for _, k := range mtproto.SharedCountCategories {
		counts[k] = contract.SharedCountEntry{Count: 0}
	}
	for k, v := range res.Counts {
		counts[k] = v
	}

	u.sharedCountsMu.Lock()
	u.sharedCountsCache[cacheKey] = sharedCountsCacheEntry{
		counts:   maps.Clone(counts),
		cachedAt: now,
	}
	u.sharedCountsMu.Unlock()

	return call.JSON(SharedCountsResponse{
		Counts: counts,
		Scope:  "upstream",
	})
}

func (u *UserService) handlePeerSharedMedia(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string        `json:"sessionID"`
		SubsessionID string        `json:"subsessionID,omitempty"`
		Kind         string        `json:"kind"`
		Query        string        `json:"query,omitempty"`
		OffsetID     flexibleInt64 `json:"offsetID,omitempty"`
		Limit        int           `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.shared_media arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	if !isValidSharedMediaKind(req.Kind) {
		return errors.ErrInvalidArgument.New("kind must be one of media, photos, videos, files, links, music, voice, gifs, polls.")
	}
	offsetID := int64(req.OffsetID)
	if offsetID < 0 {
		return errors.ErrInvalidArgument.New("offsetID must be >= 0.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 30
	}
	if limit < 1 || limit > 50 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 50.")
	}
	sid := peer.SessionID()

	localHydrate := func(sessionName string, recs []store.MessageRecord) []model.Message {
		return u.hydrateMessageList(ctx, sid, sessionName, recs, false)
	}

	if !u.isUpstreamOnline() {
		resp, lErr := queryLocalSharedMedia(ctx, u.store, sid, req.SubsessionID, req.Kind, req.Query, offsetID, limit, "local_cached", localHydrate)
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	res, fErr := u.backend.SearchMessagesPage(ctx, mtproto.MessagesSearchPageRequest{
		Peer:         peer,
		SubsessionID: req.SubsessionID,
		Query:        strings.TrimSpace(req.Query),
		FilterKind:   req.Kind,
		OffsetID:     offsetID,
		Limit:        limit,
	})
	if fErr != nil {
		if !telegram.IsFrozen(fErr) && !telegram.IsAuthLost(fErr) {
			if _, isFlood := mtproto.RetryAfterSeconds(fErr); !isFlood {
				if resp, lErr := queryLocalSharedMedia(ctx, u.store, sid, req.SubsessionID, req.Kind, req.Query, offsetID, limit, "local_cached", localHydrate); lErr == nil {
					return call.JSON(resp)
				}
			}
		}
		return u.failUserCall(call, fErr, nil)
	}

	// Upsert returned users cleanly through upsertUsersAndEmitDeltas (zero directory_seq gaps).
	if len(res.Users) > 0 {
		_ = u.upsertUsersAndEmitDeltas(ctx, res.Users)
	}

	// Filter subsession isolation (General subsessionID == "" drops topic messages), while computing
	// nextOffsetID strictly from the pre-filter minimum scanned raw message ID.
	filtered := make([]store.MessageRecord, 0, len(res.RawItems))
	rawMinID := res.RawMinID
	for _, item := range res.RawItems {
		if item.RawID > 0 && (rawMinID == 0 || item.RawID < rawMinID) {
			rawMinID = item.RawID
		}
		if item.Mapped == nil {
			continue
		}
		rec := item.Mapped.Message
		if req.SubsessionID == "" {
			if rec.SubsessionID != "" {
				continue
			}
		} else {
			if rec.SubsessionID == "" {
				rec.SubsessionID = req.SubsessionID
			} else if rec.SubsessionID != req.SubsessionID {
				continue
			}
		}
		if req.Kind == "links" {
			if !classifyMessageRecord(rec).isLink {
				continue
			}
			rec = sanitizeSharedLinkRecord(rec)
		}
		filtered = append(filtered, rec)
	}

	rawCount := res.RawCount
	if rawCount == 0 {
		rawCount = len(res.RawItems)
	}
	hasMore := false
	if !res.Exact && rawCount > 0 && rawMinID > 0 && (offsetID == 0 || rawMinID < offsetID) {
		if (offsetID == 0 && res.TotalCount > rawCount) ||
			(rawCount >= limit && (offsetID > 0 || res.TotalCount == 0 || res.TotalCount > rawCount)) {
			hasMore = true
		}
	}
	totalCount := res.TotalCount
	if totalCount < len(filtered) {
		totalCount = len(filtered)
	}

	conv, _, _ := u.store.GetConversation(ctx, sid)
	// Hydrate with isRemote=true so Step E merges local payload.transcript onto remote voice messages.
	items := u.hydrateMessageList(ctx, sid, conv.Title, filtered, true)
	if items == nil {
		items = []model.Message{}
	}

	return call.JSON(SharedMediaResponse{
		Items:        items,
		HasMore:      hasMore,
		NextOffsetID: rawMinID,
		TotalCount:   totalCount,
		Scope:        "upstream",
	})
}

func (u *UserService) handleSearchChat(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string        `json:"sessionID"`
		SubsessionID string        `json:"subsessionID,omitempty"`
		Query        string        `json:"query,omitempty"`
		FromUserID   string        `json:"fromUserID,omitempty"`
		Kind         string        `json:"kind,omitempty"`
		Pinned       bool          `json:"pinned,omitempty"`
		Mentions     bool          `json:"mentions,omitempty"`
		OffsetID     flexibleInt64 `json:"offsetID,omitempty"`
		Limit        int           `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid search.chat arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	if !isValidSearchChatKind(req.Kind) {
		return errors.ErrInvalidArgument.New("kind must be one of all, media, photos, videos, files, links, music, voice, gifs, polls.")
	}
	var fromUserID int64
	fromUserIDStr := strings.TrimSpace(req.FromUserID)
	if fromUserIDStr != "" {
		fPeer, fErr := tgid.ParseSessionID(fromUserIDStr)
		if fErr != nil || fPeer.Kind != tgid.KindUser {
			return errors.ErrInvalidArgument.New("fromUserID must be a valid Telegram user ID.")
		}
		fromUserID = fPeer.PlainID
		fromUserIDStr = fPeer.SessionID()
	}
	offsetID := int64(req.OffsetID)
	if offsetID < 0 {
		return errors.ErrInvalidArgument.New("offsetID must be >= 0.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 25
	}
	if limit < 1 || limit > 50 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 50.")
	}

	trimmedQuery := strings.TrimSpace(req.Query)
	// CRITICAL (M9): Never invoke upstream messages.Search when all filter criteria are empty.
	if trimmedQuery == "" && fromUserID == 0 && (req.Kind == "" || req.Kind == "all") && !req.Pinned && !req.Mentions {
		return call.JSON(SearchChatResponse{
			Items:   []contract.SearchHitMessage{},
			HasMore: false,
			Source:  "empty",
		})
	}

	sid := peer.SessionID()
	localHydrate := func(sessionName string, recs []store.MessageRecord) []model.Message {
		return u.hydrateMessageList(ctx, sid, sessionName, recs, false)
	}

	if !u.isUpstreamOnline() {
		resp, lErr := queryLocalChatSearch(ctx, u.store, sid, req.SubsessionID, trimmedQuery, fromUserIDStr, req.Kind, req.Pinned, req.Mentions, offsetID, limit, localHydrate)
		if lErr != nil {
			return lErr
		}
		return call.JSON(resp)
	}

	// Enforce §4.1 non-min access hash for fromUserID when querying upstream.
	if fromUserID > 0 && fromUserID != u.selfUserID() {
		resolvedUser, hashErr := u.ensureNonMinUserHash(ctx, fromUserID, "", "")
		if hashErr != nil {
			return u.failUserCall(call, hashErr, nil)
		}
		if resolvedUser != nil {
			_ = u.upsertUsersAndEmitDeltas(ctx, []store.UserRecord{*resolvedUser})
		}
	}

	// SPEC priority: pinned > mentions > kind > Empty.
	primaryFilter := ""
	switch {
	case req.Pinned:
		primaryFilter = "pinned"
	case req.Mentions:
		primaryFilter = "mentions"
	case req.Kind != "" && req.Kind != "all":
		primaryFilter = req.Kind
	}

	hasSecondaryFilter := (req.Mentions && primaryFilter != "mentions") ||
		(req.Kind != "" && req.Kind != "all" && primaryFilter != req.Kind)

	conv, _, _ := u.store.GetConversation(ctx, sid)
	matched := make([]store.MessageRecord, 0, limit)
	usersByID := make(map[string]store.UserRecord)
	curOffset := offsetID
	var (
		lastScannedRawID    int64
		hasMore             bool
		pagesFetched        int
		firstPageTotalCount int
		droppedAny          bool
		stoppedMidPage      bool
	)

	for page := 0; page < maxSearchChatPages; page++ {
		res, fErr := u.backend.SearchMessagesPage(ctx, mtproto.MessagesSearchPageRequest{
			Peer:         peer,
			SubsessionID: req.SubsessionID,
			Query:        trimmedQuery,
			FromUserID:   fromUserID,
			FilterKind:   primaryFilter,
			OffsetID:     curOffset,
			Limit:        limit,
		})
		if fErr != nil {
			if page == 0 {
				if !telegram.IsFrozen(fErr) && !telegram.IsAuthLost(fErr) {
					if _, isFlood := mtproto.RetryAfterSeconds(fErr); !isFlood {
						if resp, lErr := queryLocalChatSearch(ctx, u.store, sid, req.SubsessionID, trimmedQuery, fromUserIDStr, req.Kind, req.Pinned, req.Mentions, offsetID, limit, localHydrate); lErr == nil {
							return call.JSON(resp)
						}
					}
				}
				return u.failUserCall(call, fErr, nil)
			}
			// Subsequent page error: return matches collected so far with hasMore=true so caller can retry.
			hasMore = true
			break
		}
		pagesFetched++
		if page == 0 {
			firstPageTotalCount = res.TotalCount
		}
		for _, usr := range res.Users {
			if usr.UserID != "" {
				usersByID[usr.UserID] = usr
			}
		}

		rawCount := res.RawCount
		if rawCount == 0 {
			rawCount = len(res.RawItems)
		}
		pageMinRawID := res.RawMinID
		for _, item := range res.RawItems {
			if item.RawID > 0 && (pageMinRawID == 0 || item.RawID < pageMinRawID) {
				pageMinRawID = item.RawID
			}
		}

		for idx, item := range res.RawItems {
			if len(matched) >= limit {
				stoppedMidPage = true
				hasMore = true
				break
			}
			if item.RawID > 0 && (lastScannedRawID == 0 || item.RawID < lastScannedRawID) {
				lastScannedRawID = item.RawID
			}
			if item.Mapped == nil {
				droppedAny = true
				continue
			}
			rec := item.Mapped.Message

			// Subsession isolation (including General subsessionID == "").
			if req.SubsessionID == "" {
				if rec.SubsessionID != "" {
					droppedAny = true
					continue
				}
			} else {
				if rec.SubsessionID == "" {
					rec.SubsessionID = req.SubsessionID
				} else if rec.SubsessionID != req.SubsessionID {
					droppedAny = true
					continue
				}
			}

			// Remaining local predicates.
			if req.Mentions && primaryFilter != "mentions" && !rec.IsMentionSelf {
				droppedAny = true
				continue
			}
			if req.Kind != "" && req.Kind != "all" && primaryFilter != req.Kind && !matchMessageKind(rec, req.Kind) {
				droppedAny = true
				continue
			}
			if fromUserID > 0 && rec.SenderID != "" && rec.SenderID != fromUserIDStr {
				droppedAny = true
				continue
			}

			matched = append(matched, rec)
			if len(matched) >= limit && idx+1 < len(res.RawItems) {
				stoppedMidPage = true
				hasMore = true
				break
			}
		}

		// Ensure lastScannedRawID captures pre-filter RawMinID if the entire page was scanned.
		if !stoppedMidPage && pageMinRawID > 0 && (lastScannedRawID == 0 || pageMinRawID < lastScannedRawID) {
			lastScannedRawID = pageMinRawID
		}

		if stoppedMidPage {
			break
		}

		pageExhausted := res.Exact ||
			rawCount == 0 ||
			pageMinRawID == 0 ||
			(curOffset > 0 && pageMinRawID >= curOffset) ||
			(rawCount < limit && !(curOffset == 0 && res.TotalCount > rawCount)) ||
			(curOffset == 0 && res.TotalCount > 0 && rawCount >= res.TotalCount)

		if pageExhausted {
			hasMore = false
			break
		}
		if len(matched) >= limit {
			hasMore = true
			break
		}
		curOffset = pageMinRawID
		if page == maxSearchChatPages-1 {
			hasMore = true
		}
	}

	if len(usersByID) > 0 {
		users := make([]store.UserRecord, 0, len(usersByID))
		for _, usr := range usersByID {
			users = append(users, usr)
		}
		_ = u.upsertUsersAndEmitDeltas(ctx, users)
	}

	hydrated := u.hydrateMessageList(ctx, sid, conv.Title, matched, true)
	hits := attachTopicTitles(ctx, u.store, sid, hydrated)

	var totalCount *int
	if !hasSecondaryFilter && !droppedAny && pagesFetched == 1 && !stoppedMidPage && firstPageTotalCount >= len(hits) {
		tc := firstPageTotalCount
		totalCount = &tc
	} else if !hasMore && offsetID == 0 {
		tc := len(hits)
		totalCount = &tc
	}

	return call.JSON(SearchChatResponse{
		Items:        hits,
		HasMore:      hasMore,
		NextOffsetID: lastScannedRawID,
		TotalCount:   totalCount,
		Source:       "upstream",
	})
}

func (u *UserService) handlePeerSearchPublic(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		Query string `json:"query"`
		Limit int    `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.search_public arguments.")
	}
	q := strings.TrimSpace(req.Query)
	if len(q) < 2 {
		return errors.ErrInvalidArgument.New("peer.search_public query must be at least 2 characters.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 10
	}
	if limit < 1 || limit > 20 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 20.")
	}
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}

	res, err := u.backend.SearchPublicPeers(ctx, q, limit)
	if err != nil {
		return u.failUserCall(call, err, nil)
	}

	items := res.Items
	if items == nil {
		items = []contract.PublicPeerItem{}
	}
	// Cross-check local SQLite conversations (membership == 'joined') to set alreadyJoined accurately.
	for i := range items {
		conv, ok, _ := u.store.GetConversation(ctx, items[i].PeerID)
		items[i].AlreadyJoined = ok && conv.Membership == contract.MembershipJoined
	}

	return call.JSON(SearchPublicPeersResponse{Items: items})
}

func classifyTranscribeError(err error) error {
	if err == nil {
		return nil
	}
	upper := strings.ToUpper(err.Error())
	if tgerr.Is(err, "PREMIUM_ACCOUNT_REQUIRED") || strings.Contains(upper, "PREMIUM_ACCOUNT_REQUIRED") {
		return &structuredToolError{
			err:  errors.ErrPermissionDenied.New("Telegram Premium is required to transcribe voice messages."),
			data: map[string]any{"errorCode": "telegram.premium_required"},
		}
	}
	if tgerr.Is(err, "TRANSCRIBE_AUDIO_TRIAL_EXCEEDED") ||
		tgerr.Is(err, "TRIAL_EXHAUSTED") ||
		tgerr.Is(err, "TRANSCRIBE_TRIAL_EXCEEDED") ||
		tgerr.Is(err, "TRANSCRIPTION_QUOTA_EXCEEDED") ||
		strings.Contains(upper, "TRANSCRIBE_AUDIO_TRIAL_EXCEEDED") ||
		strings.Contains(upper, "TRIAL_EXHAUSTED") ||
		strings.Contains(upper, "TRIAL_EXCEEDED") ||
		strings.Contains(upper, "QUOTA_EXCEEDED") {
		return &structuredToolError{
			err:  errors.ErrResourceExhausted.New("Voice transcription trial quota exceeded."),
			data: map[string]any{"errorCode": "telegram.transcribe_quota_exceeded"},
		}
	}
	for _, badArg := range []string{"MSG_ID_INVALID", "MSG_VOICE_MISSING", "MSG_VOICE_TOO_LONG", "PEER_ID_INVALID"} {
		if tgerr.Is(err, badArg) || strings.Contains(upper, badArg) {
			return errors.ErrInvalidArgument.New(err.Error())
		}
	}
	return err
}

func attachTranscriptToPayloadJSON(payloadJSON, text string) (string, bool, error) {
	var env contract.MessagePayloadEnvelope
	if payloadJSON != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &env)
	}
	// Never clobber an existing completed transcript with empty text.
	if text == "" && env.Transcript != "" {
		return payloadJSON, false, nil
	}
	if env.Transcript == text && text != "" {
		return payloadJSON, true, nil
	}
	env.Transcript = text
	raw, err := json.Marshal(env)
	if err != nil {
		return "", false, err
	}
	return string(raw), true, nil
}

// persistCompletedTranscript persists a completed (Pending == false) transcript to local SQLite
// and emits message.updated per SPEC v2 §4.4 (scattered anchor persistence):
//   - Existing row: updates payload.transcript in place without resurrecting deleted rows.
//   - Missing row (out-of-coverage): fetches full original message via FetchMessagesByIDs, attaches
//     payload.transcript, inserts via InsertMessageIgnore (visible=0, zero coverage mutation), and emits
//     message.updated. If FetchMessagesByIDs fails or returns empty, writes NO partial row and emits NO event.
func (u *UserService) persistCompletedTranscript(ctx context.Context, peer tgid.Peer, msgID int64, text string) error {
	sessionID := peer.SessionID()

	updateExistingInPlace := func() (updated bool, existed bool, err error) {
		err = u.store.WithTx(ctx, func(txCtx context.Context) error {
			rec, ok, gErr := u.store.GetMessage(txCtx, sessionID, msgID)
			if gErr != nil {
				return gErr
			}
			if !ok {
				return nil
			}
			existed = true
			if rec.IsDeleted {
				return nil
			}
			nextPayload, shouldWrite, pErr := attachTranscriptToPayloadJSON(rec.PayloadJSON, text)
			if pErr != nil || !shouldWrite {
				return pErr
			}
			if _, uErr := u.store.UpdateMessagePayload(txCtx, sessionID, msgID, nextPayload); uErr != nil {
				return uErr
			}
			updated = true
			return nil
		})
		return updated, existed, err
	}

	updated, existed, err := updateExistingInPlace()
	if err != nil {
		return err
	}
	if !existed {
		// Out-of-coverage scattered anchor: fetch full original message FIRST (§4.4).
		fetched, fErr := u.backend.FetchMessagesByIDs(ctx, peer, []int64{msgID})
		if fErr != nil {
			return nil
		}
		mm := fetched.Messages[msgID]
		if mm == nil {
			return nil
		}
		if len(fetched.Users) > 0 {
			_ = u.upsertUsersAndEmitDeltas(ctx, fetched.Users)
		}
		anchorRec := mm.Message
		anchorRec.Visible = false
		nextPayload, shouldWrite, pErr := attachTranscriptToPayloadJSON(anchorRec.PayloadJSON, text)
		if pErr != nil {
			return pErr
		}
		if shouldWrite {
			anchorRec.PayloadJSON = nextPayload
		}
		inserted, insErr := u.store.InsertMessageIgnore(ctx, anchorRec)
		if insErr != nil {
			return insErr
		}
		if inserted {
			updated = true
		} else {
			// Concurrent insert won the race (possibly as visible=1): update payload in place
			// without touching visible or coverage.
			u2, _, uErr := updateExistingInPlace()
			if uErr != nil {
				return uErr
			}
			updated = u2
		}
	}

	if !updated {
		return nil
	}

	reloaded, ok, gErr := u.store.GetMessage(ctx, sessionID, msgID)
	if gErr != nil || !ok || reloaded.IsDeleted {
		return gErr
	}
	conv, _, _ := u.store.GetConversation(ctx, sessionID)
	hydrated := u.hydrateMessageList(ctx, sessionID, conv.Title, []store.MessageRecord{reloaded}, false)
	if len(hydrated) != 1 {
		return nil
	}
	msg := hydrated[0]
	u.emitMessageEventIfNotDeleted(ctx, sessionID, msgID, func() (model.Event, error) {
		return morningchannel.MessageUpdated(msg)
	})
	return nil
}

func (u *UserService) handleAudioTranscribe(ctx context.Context, call *morningchannel.Call) error {
	if err := u.requireUpstreamWritable(); err != nil {
		return err
	}
	var req struct {
		SessionID string `json:"sessionID"`
		MessageID string `json:"messageID"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid audio.transcribe arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	msgID, err := strconv.ParseInt(req.MessageID, 10, 64)
	if err != nil || msgID <= 0 {
		return errors.ErrInvalidArgument.New("Invalid messageID.")
	}

	execCtx := morningchannel.Detach(ctx)
	res, err := u.backend.TranscribeAudio(execCtx, peer, msgID)
	if err != nil {
		return u.failUserCall(call, classifyTranscribeError(err), nil)
	}

	if res.Status == "done" {
		_ = u.persistCompletedTranscript(execCtx, peer, msgID, res.Text)
	}
	return call.JSON(res)
}

// onTranscribedAudio handles asynchronous tg.UpdateTranscribedAudio events (SPEC v2 §4.5).
// Uses upd.SessionID + upd.MsgID directly and ignores upd.Pending == true so pending states never
// overwrite a completed transcript.
func (u *UserService) onTranscribedAudio(ctx context.Context, upd mtproto.TranscribeAudioUpdate) error {
	if upd.Pending || upd.SessionID == "" || upd.MsgID <= 0 {
		return nil
	}
	peer, err := tgid.ParseSessionID(upd.SessionID)
	if err != nil {
		return nil
	}
	return u.persistCompletedTranscript(ctx, peer, upd.MsgID, upd.Text)
}

// --- BotService PR #3 Extension Tool Handlers (SPEC v2 §4.2) ---

func (b *BotService) handlePeerSharedCounts(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string `json:"sessionID"`
		SubsessionID string `json:"subsessionID,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.shared_counts arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	resp, lErr := computeLocalSharedCounts(ctx, b.store, peer.SessionID(), req.SubsessionID, "local_since_join")
	if lErr != nil {
		return lErr
	}
	return call.JSON(resp)
}

func (b *BotService) handlePeerSharedMedia(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string        `json:"sessionID"`
		SubsessionID string        `json:"subsessionID,omitempty"`
		Kind         string        `json:"kind"`
		Query        string        `json:"query,omitempty"`
		OffsetID     flexibleInt64 `json:"offsetID,omitempty"`
		Limit        int           `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid peer.shared_media arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	if !isValidSharedMediaKind(req.Kind) {
		return errors.ErrInvalidArgument.New("kind must be one of media, photos, videos, files, links, music, voice, gifs, polls.")
	}
	offsetID := int64(req.OffsetID)
	if offsetID < 0 {
		return errors.ErrInvalidArgument.New("offsetID must be >= 0.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 30
	}
	if limit < 1 || limit > 50 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 50.")
	}
	sid := peer.SessionID()
	resp, lErr := queryLocalSharedMedia(ctx, b.store, sid, req.SubsessionID, req.Kind, req.Query, offsetID, limit, "local_since_join", func(sessionName string, recs []store.MessageRecord) []model.Message {
		return b.hydrateMessageList(ctx, sid, sessionName, recs)
	})
	if lErr != nil {
		return lErr
	}
	return call.JSON(resp)
}

func (b *BotService) handleSearchChat(ctx context.Context, call *morningchannel.Call) error {
	var req struct {
		SessionID    string        `json:"sessionID"`
		SubsessionID string        `json:"subsessionID,omitempty"`
		Query        string        `json:"query,omitempty"`
		FromUserID   string        `json:"fromUserID,omitempty"`
		Kind         string        `json:"kind,omitempty"`
		Pinned       bool          `json:"pinned,omitempty"`
		Mentions     bool          `json:"mentions,omitempty"`
		OffsetID     flexibleInt64 `json:"offsetID,omitempty"`
		Limit        int           `json:"limit,omitempty"`
	}
	if err := json.Unmarshal(call.Arguments, &req, json.RejectUnknownMembers(true)); err != nil {
		return errors.ErrInvalidArgument.New("Invalid search.chat arguments.")
	}
	peer, err := tgid.ParseSessionID(req.SessionID)
	if err != nil {
		return errors.ErrInvalidArgument.New("Invalid sessionID.")
	}
	if req.SubsessionID != "" {
		if _, _, tErr := tgid.ParseTopicSubsessionID(req.SubsessionID); tErr != nil {
			return errors.ErrInvalidArgument.New("Invalid subsessionID.")
		}
	}
	if !isValidSearchChatKind(req.Kind) {
		return errors.ErrInvalidArgument.New("kind must be one of all, media, photos, videos, files, links, music, voice, gifs, polls.")
	}
	fromUserIDStr := strings.TrimSpace(req.FromUserID)
	if fromUserIDStr != "" {
		fPeer, fErr := tgid.ParseSessionID(fromUserIDStr)
		if fErr != nil || fPeer.Kind != tgid.KindUser {
			return errors.ErrInvalidArgument.New("fromUserID must be a valid Telegram user ID.")
		}
		fromUserIDStr = fPeer.SessionID()
	}
	offsetID := int64(req.OffsetID)
	if offsetID < 0 {
		return errors.ErrInvalidArgument.New("offsetID must be >= 0.")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 25
	}
	if limit < 1 || limit > 50 {
		return errors.ErrInvalidArgument.New("limit must be between 1 and 50.")
	}
	trimmedQuery := strings.TrimSpace(req.Query)
	if trimmedQuery == "" && fromUserIDStr == "" && (req.Kind == "" || req.Kind == "all") && !req.Pinned && !req.Mentions {
		return call.JSON(SearchChatResponse{
			Items:   []contract.SearchHitMessage{},
			HasMore: false,
			Source:  "empty",
		})
	}
	sid := peer.SessionID()
	resp, lErr := queryLocalChatSearch(ctx, b.store, sid, req.SubsessionID, trimmedQuery, fromUserIDStr, req.Kind, req.Pinned, req.Mentions, offsetID, limit, func(sessionName string, recs []store.MessageRecord) []model.Message {
		return b.hydrateMessageList(ctx, sid, sessionName, recs)
	})
	if lErr != nil {
		return lErr
	}
	return call.JSON(resp)
}
