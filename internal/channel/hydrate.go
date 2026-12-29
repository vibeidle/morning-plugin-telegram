package channel

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/vibeidle/morning/pkg/channel/content"
	"github.com/vibeidle/morning/pkg/channel/model"
	"github.com/vibeidle/morning/pkg/errors"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
	"github.com/vibeidle/morning-plugin-telegram/internal/mtproto"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

const (
	replyRemoteBatchLimit = 20
	replyRemoteTimeout    = 3 * time.Second
	replyNegCacheTTL      = 5 * time.Minute
	previewBackfillDedup  = 10 * time.Second
)

// MessageContextResponse is returned by the message.context extension tool (SPEC v2 §4.2).
type MessageContextResponse struct {
	Items           []model.Message `json:"items"`
	TargetFound     bool            `json:"targetFound"`
	TargetDeleted   bool            `json:"targetDeleted"`
	HasOlder        bool            `json:"hasOlder"`
	HasNewer        bool            `json:"hasNewer"`
	OldestID        string          `json:"oldestID,omitempty"`
	NewestID        string          `json:"newestID,omitempty"`
	OfflineBoundary bool            `json:"offlineBoundary,omitempty"`
	Source          string          `json:"source"` // "local" | "remote_context"
}

// structuredToolError wraps a morning *errors.Error together with structured response data
// (e.g. data.errorCode: "telegram.peer_hash_unavailable") so call.Fail delivers both.
type structuredToolError struct {
	err  error
	data map[string]any
}

func (e *structuredToolError) Error() string { return e.err.Error() }
func (e *structuredToolError) Unwrap() error { return e.err }

// validateSendQuote validates options.quote per SPEC v2 §3.3 (1..1024 runes, offset >= 0, replyToMessageID required).
func validateSendQuote(quote *contract.SendQuoteOption, contents []model.SendContent) error {
	if quote == nil {
		return nil
	}
	runeCount := len([]rune(quote.Text))
	if runeCount < 1 || runeCount > 1024 {
		return errors.ErrInvalidArgument.New("options.quote.text must be between 1 and 1024 characters.")
	}
	if quote.Offset < 0 {
		return errors.ErrInvalidArgument.New("options.quote.offset must be >= 0.")
	}
	for i, c := range contents {
		if strings.TrimSpace(c.ReplyToMessageID) == "" {
			return errors.ErrInvalidArgument.Newf("Content block %d requires replyToMessageID when options.quote is provided.", i)
		}
	}
	return nil
}

func contractEntitiesToBot(ents []contract.MessageEntity) []botapi.MessageEntity {
	if len(ents) == 0 {
		return nil
	}
	out := make([]botapi.MessageEntity, 0, len(ents))
	for _, e := range ents {
		out = append(out, botapi.MessageEntity{
			Type:          e.Type,
			Offset:        e.Offset,
			Length:        e.Length,
			URL:           e.URL,
			Language:      e.Language,
			CustomEmojiID: e.CustomEmojiRef,
		})
	}
	return out
}

func isNumericName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return true
	}
	for i, r := range s {
		if i == 0 && r == '-' {
			continue
		}
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func truncateSnippet(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "…"
}

func firstFileNameFromMediaJSON(mediaJSON string) string {
	if mediaJSON == "" || mediaJSON == "[]" {
		return ""
	}
	var items []model.Media
	if err := json.Unmarshal([]byte(mediaJSON), &items); err != nil || len(items) == 0 {
		return ""
	}
	for _, m := range items {
		if m.Type == model.MediaTypeFile || m.Type == model.MediaTypeVideo || m.Type == "audio" {
			if name := strings.TrimSpace(m.Name); name != "" {
				return name
			}
		}
	}
	return ""
}

func firstThumbRefFromMediaJSON(mediaJSON string) string {
	if mediaJSON == "" || mediaJSON == "[]" {
		return ""
	}
	var items []model.Media
	if err := json.Unmarshal([]byte(mediaJSON), &items); err != nil || len(items) == 0 {
		return ""
	}
	for _, m := range items {
		if strings.HasPrefix(m.Thumbnail, "media://") {
			return m.Thumbnail
		}
		if (m.Type == model.MediaTypeImage || m.Type == model.MediaTypeSticker) && strings.HasPrefix(m.URL, "media://") {
			return m.URL
		}
	}
	return ""
}

func parseQuoteEntitiesJSON(raw string) []contract.MessageEntity {
	if raw == "" || raw == "[]" {
		return nil
	}
	var ents []contract.MessageEntity
	if err := json.Unmarshal([]byte(raw), &ents); err != nil || len(ents) == 0 {
		return nil
	}
	return ents
}

type hydrateOptions struct {
	Store       *store.Store
	SessionID   string
	SessionName string
	SelfID      string
	SelfAvatar  string
	SelfUser    string
	IsRemote    bool
	// FetchMissingTargets is optional (User online only); synchronously fetches missing same-session reply targets.
	FetchMissingTargets func(ctx context.Context, targetIDs []int64) (mtproto.FetchMessagesResult, error)
	// OnMissingTargets is optional; when set (and FetchMissingTargets is nil), receives bounded missing
	// same-session reply targets and their referencing rows so callers can schedule non-blocking background backfill.
	OnMissingTargets func(missingTargetIDs []int64, referencers []store.MessageRecord)
	// SaveRemoteUsers persists users discovered during Step C while emitting contiguous sync.delta (M5).
	SaveRemoteUsers func(ctx context.Context, users []store.UserRecord) error
	IsNegCached     func(sessionID string, msgID int64) bool
	MarkNegCached   func(sessionID string, msgID int64)
}

func buildReplyRefFromTarget(refRec store.MessageRecord, target store.MessageRecord, users map[string]store.UserRecord, convs map[string]store.ConversationRecord, selfID string) contract.ReplyRef {
	quoteEnts := parseQuoteEntitiesJSON(refRec.ReplyToQuoteEntitiesJSON)
	if target.IsDeleted {
		var snap contract.ReplyRef
		if refRec.ReplyToSnapshotJSON != "" {
			if decoded, ok := mapper.UnmarshalReplySnapshotJSON(refRec.ReplyToSnapshotJSON); ok {
				snap = decoded
			}
		}
		snap.MessageID = strconv.FormatInt(target.MsgID, 10)
		snap.Deleted = true
		if refRec.ReplyToIsQuote {
			snap.IsQuote = true
			if snap.Snippet == "" {
				snap.Snippet = refRec.QuoteText
			}
			if snap.QuoteOffset == 0 {
				snap.QuoteOffset = refRec.ReplyToQuoteOffset
			}
			if len(snap.QuoteEntities) == 0 {
				snap.QuoteEntities = quoteEnts
			}
		}
		return snap
	}

	senderName := target.SenderName
	senderUsername := ""
	if usr, ok := users[target.SenderID]; ok {
		senderUsername = usr.Username
		if isNumericName(senderName) || senderName == target.SenderID {
			if dn := mapper.UserDisplayName(usr); dn != "" && !isNumericName(dn) {
				senderName = dn
			}
		}
	} else if conv, ok := convs[target.SenderID]; ok {
		senderUsername = conv.Username
		if isNumericName(senderName) || senderName == target.SenderID {
			if conv.Title != "" && !isNumericName(conv.Title) {
				senderName = conv.Title
			}
		}
	}
	if senderUsername == "" && target.PayloadJSON != "" {
		var tEnv contract.MessagePayloadEnvelope
		if json.Unmarshal([]byte(target.PayloadJSON), &tEnv) == nil && tEnv.Telegram != nil {
			senderUsername = tEnv.Telegram.SenderUsername
		}
	}

	mediaType := ""
	if target.MsgType != "" && target.MsgType != model.MessageTypeText && target.MsgType != model.MessageTypeOther {
		mediaType = target.MsgType
	}
	var fileName string
	if mediaType == model.MessageTypeFile || mediaType == model.MessageTypeVideo || mediaType == "audio" || mediaType == model.MessageTypeMixed {
		fileName = firstFileNameFromMediaJSON(target.MediaJSON)
	}
	thumbRef := firstThumbRefFromMediaJSON(target.MediaJSON)

	snippet := ""
	if refRec.ReplyToIsQuote && refRec.QuoteText != "" {
		snippet = refRec.QuoteText
	} else if strings.TrimSpace(target.Content) != "" {
		snippet = truncateSnippet(target.Content, 160)
	} else if fileName != "" {
		snippet = fileName
	}

	replyToSelf := target.IsSelf || (selfID != "" && target.SenderID == selfID)

	return contract.ReplyRef{
		MessageID:      strconv.FormatInt(target.MsgID, 10),
		SenderID:       target.SenderID,
		SenderName:     senderName,
		SenderUsername: senderUsername,
		MediaType:      mediaType,
		FileName:       fileName,
		ThumbRef:       thumbRef,
		Snippet:        snippet,
		IsQuote:        refRec.ReplyToIsQuote,
		QuoteEntities:  quoteEnts,
		QuoteOffset:    refRec.ReplyToQuoteOffset,
		ReplyToSelf:    replyToSelf,
		Deleted:        false,
	}
}

// hydrateMessageRecords implements Steps A, B, C, and E from SPEC v2 §3.2 on a page of MessageRecords.
func hydrateMessageRecords(ctx context.Context, opts hydrateOptions, records []store.MessageRecord) []model.Message {
	if len(records) == 0 {
		return []model.Message{}
	}

	// Pre-parse envelopes and collect IDs for Step A (users & channel/group senders), Step B (same-session targets), and Step E (remote transcript merge).
	envs := make([]contract.MessagePayloadEnvelope, len(records))
	userIDs := make([]string, 0, len(records)*2)
	convIDs := make([]string, 0)
	collectEntityID := func(id string) {
		if id == "" {
			return
		}
		if strings.HasPrefix(id, "-") {
			convIDs = append(convIDs, id)
		} else {
			userIDs = append(userIDs, id)
		}
	}
	sameSessionTargetIDs := make([]int64, 0)
	remoteMsgIDs := make([]int64, 0)

	for i, rec := range records {
		if rec.PayloadJSON != "" {
			_ = json.Unmarshal([]byte(rec.PayloadJSON), &envs[i])
		}
		if envs[i].Telegram == nil {
			envs[i].Telegram = &contract.MessagePayload{}
		}
		collectEntityID(rec.SenderID)
		if envs[i].Telegram.Forward != nil && envs[i].Telegram.Forward.FromID != "" {
			collectEntityID(envs[i].Telegram.Forward.FromID)
		}
		if rec.ReplyToMsgID > 0 && rec.ReplyToPeerID == "" {
			sameSessionTargetIDs = append(sameSessionTargetIDs, rec.ReplyToMsgID)
		}
		if rec.ReplyToSnapshotJSON != "" {
			if snap, ok := mapper.UnmarshalReplySnapshotJSON(rec.ReplyToSnapshotJSON); ok && snap.SenderID != "" {
				collectEntityID(snap.SenderID)
			}
		}
		if opts.IsRemote && rec.MsgID > 0 {
			remoteMsgIDs = append(remoteMsgIDs, rec.MsgID)
		}
	}

	// Step B: Batch fetch local same-session reply targets.
	localTargets := map[int64]store.MessageRecord{}
	if opts.Store != nil && opts.SessionID != "" && len(sameSessionTargetIDs) > 0 {
		if fetched, err := opts.Store.GetMessagesByIDs(ctx, opts.SessionID, sameSessionTargetIDs); err == nil {
			localTargets = fetched
			for _, tRec := range fetched {
				collectEntityID(tRec.SenderID)
			}
		}
	}

	// Step C: Batch remote fetch for missing same-session targets with empty reply_to_snapshot_json (User online only).
	remoteTargets := map[int64]store.MessageRecord{}
	remoteDeletedIDs := map[int64]bool{}
	if (opts.FetchMissingTargets != nil || opts.OnMissingTargets != nil) && opts.SessionID != "" && len(sameSessionTargetIDs) > 0 {
		missingSeen := make(map[int64]struct{})
		missingIDs := make([]int64, 0)
		var missingRefs []store.MessageRecord
		for _, rec := range records {
			if rec.ReplyToMsgID <= 0 || rec.ReplyToPeerID != "" {
				continue
			}
			if _, ok := localTargets[rec.ReplyToMsgID]; ok {
				continue
			}
			if rec.ReplyToSnapshotJSON != "" {
				continue
			}
			if opts.IsNegCached != nil && opts.IsNegCached(opts.SessionID, rec.ReplyToMsgID) {
				continue
			}
			if _, dup := missingSeen[rec.ReplyToMsgID]; !dup {
				if len(missingIDs) >= replyRemoteBatchLimit {
					continue
				}
				missingSeen[rec.ReplyToMsgID] = struct{}{}
				missingIDs = append(missingIDs, rec.ReplyToMsgID)
			}
			if opts.FetchMissingTargets == nil {
				missingRefs = append(missingRefs, rec)
			}
		}
		if len(missingIDs) > 0 {
			if opts.FetchMissingTargets != nil {
				fetchCtx, cancel := context.WithTimeout(ctx, replyRemoteTimeout)
				res, fErr := opts.FetchMissingTargets(fetchCtx, missingIDs)
				cancel()
				if fErr == nil {
					if len(res.Users) > 0 {
						if opts.SaveRemoteUsers != nil {
							_ = opts.SaveRemoteUsers(ctx, res.Users)
						} else if opts.Store != nil {
							for _, usr := range res.Users {
								if usr.UserID != "" {
									_, _ = opts.Store.UpsertUser(ctx, usr)
								}
							}
						}
					}
					for id, mm := range res.Messages {
						if mm == nil {
							continue
						}
						remoteTargets[id] = mm.Message
						collectEntityID(mm.Message.SenderID)
					}
					for _, mid := range res.MissingIDs {
						remoteDeletedIDs[mid] = true
						if opts.MarkNegCached != nil {
							opts.MarkNegCached(opts.SessionID, mid)
						}
					}
				}
			} else if opts.OnMissingTargets != nil {
				opts.OnMissingTargets(missingIDs, missingRefs)
			}
		}
	}

	// Step A: Single batched lookup covering users and negative channel/group senders (B4).
	users := map[string]store.UserRecord{}
	if opts.Store != nil && len(userIDs) > 0 {
		if fetched, err := opts.Store.GetUsersByIDs(ctx, userIDs); err == nil {
			users = fetched
		}
	}
	convs := map[string]store.ConversationRecord{}
	if opts.Store != nil && len(convIDs) > 0 {
		if fetched, err := opts.Store.GetConversationsByIDs(ctx, convIDs); err == nil {
			convs = fetched
		}
	}

	// Step E (part 1): For remote messages, load local rows to preserve existing payload.transcript.
	localRemoteRows := map[int64]store.MessageRecord{}
	if opts.IsRemote && opts.Store != nil && opts.SessionID != "" && len(remoteMsgIDs) > 0 {
		if fetched, err := opts.Store.GetMessagesByIDs(ctx, opts.SessionID, remoteMsgIDs); err == nil {
			localRemoteRows = fetched
		}
	}

	// Assemble hydrated model.Messages and persist any newly fetched Step C snapshots.
	out := make([]model.Message, 0, len(records))
	for i, rec := range records {
		env := envs[i]
		tgP := env.Telegram

		// Step A: Fill senderAvatarURL, senderUsername, fix numeric sender_name, and fill forward.fromUsername.
		// Channel/group speaking identities (negative SenderID) MUST hydrate from conversations,
		// never mixing in the personal account's avatar/username even when Out/IsSelf is true.
		if rec.IsSelf && !strings.HasPrefix(rec.SenderID, "-") {
			if tgP.SenderAvatarURL == "" && opts.SelfAvatar != "" {
				tgP.SenderAvatarURL = opts.SelfAvatar
			}
			if tgP.SenderUsername == "" && opts.SelfUser != "" {
				tgP.SenderUsername = opts.SelfUser
			}
		}
		if usr, ok := users[rec.SenderID]; ok {
			if tgP.SenderAvatarURL == "" && usr.AvatarFileID != "" {
				tgP.SenderAvatarURL = usr.AvatarFileID
			}
			if tgP.SenderUsername == "" && usr.Username != "" {
				tgP.SenderUsername = usr.Username
			}
			if isNumericName(rec.SenderName) || rec.SenderName == rec.SenderID {
				if dn := mapper.UserDisplayName(usr); dn != "" && !isNumericName(dn) {
					rec.SenderName = dn
				}
			}
		} else if conv, ok := convs[rec.SenderID]; ok {
			if tgP.SenderAvatarURL == "" && conv.AvatarFileID != "" {
				tgP.SenderAvatarURL = conv.AvatarFileID
			}
			if tgP.SenderUsername == "" && conv.Username != "" {
				tgP.SenderUsername = conv.Username
			}
			if isNumericName(rec.SenderName) || rec.SenderName == rec.SenderID {
				if conv.Title != "" && !isNumericName(conv.Title) {
					rec.SenderName = conv.Title
				}
			}
		}
		if tgP.Forward != nil {
			if tgP.Forward.FromID != "" {
				if fUsr, ok := users[tgP.Forward.FromID]; ok {
					if tgP.Forward.FromUsername == "" && fUsr.Username != "" {
						tgP.Forward.FromUsername = fUsr.Username
					}
					if isNumericName(tgP.Forward.FromName) || tgP.Forward.FromName == tgP.Forward.FromID {
						if dn := mapper.UserDisplayName(fUsr); dn != "" && !isNumericName(dn) {
							tgP.Forward.FromName = dn
						}
					}
				} else if fConv, ok := convs[tgP.Forward.FromID]; ok {
					if tgP.Forward.FromUsername == "" && fConv.Username != "" {
						tgP.Forward.FromUsername = fConv.Username
					}
					if isNumericName(tgP.Forward.FromName) || tgP.Forward.FromName == tgP.Forward.FromID {
						if fConv.Title != "" && !isNumericName(fConv.Title) {
							tgP.Forward.FromName = fConv.Title
						}
					}
				}
			}
			if stdFwd := mapper.BuildStandardForward(tgP.Forward); stdFwd != nil {
				env.Forward = stdFwd
			}
		}

		// Step B & C: Resolve ReplyRef.
		if rec.ReplyToMsgID > 0 || rec.ReplyToPeerID != "" {
			if rec.ReplyToPeerID == "" && rec.ReplyToMsgID > 0 {
				if target, ok := localTargets[rec.ReplyToMsgID]; ok {
					ref := buildReplyRefFromTarget(rec, target, users, convs, opts.SelfID)
					tgP.Reply = &ref
				} else if target, ok := remoteTargets[rec.ReplyToMsgID]; ok {
					ref := buildReplyRefFromTarget(rec, target, users, convs, opts.SelfID)
					tgP.Reply = &ref
					if opts.Store != nil && !opts.IsRemote {
						if snapRaw, err := mapper.MarshalReplySnapshotJSON(ref); err == nil {
							if updated, curSnap, uErr := opts.Store.UpdateMessageReplySnapshotIfPending(ctx, opts.SessionID, rec.MsgID, rec.ReplyToMsgID, snapRaw); uErr == nil && !updated && curSnap != "" {
								// M4: Lost race to concurrent deletion/update; honor authoritative DB snapshot.
								if latestRef, ok := mapper.UnmarshalReplySnapshotJSON(curSnap); ok {
									enrichReplyRefEntity(&latestRef, users, convs)
									tgP.Reply = &latestRef
								}
							}
						}
					}
				} else if remoteDeletedIDs[rec.ReplyToMsgID] {
					ref := contract.ReplyRef{
						MessageID:     strconv.FormatInt(rec.ReplyToMsgID, 10),
						Deleted:       true,
						IsQuote:       rec.ReplyToIsQuote,
						Snippet:       rec.QuoteText,
						QuoteOffset:   rec.ReplyToQuoteOffset,
						QuoteEntities: parseQuoteEntitiesJSON(rec.ReplyToQuoteEntitiesJSON),
					}
					tgP.Reply = &ref
					if opts.Store != nil && !opts.IsRemote {
						if snapRaw, err := mapper.MarshalReplySnapshotJSON(ref); err == nil {
							if updated, curSnap, uErr := opts.Store.UpdateMessageReplySnapshotIfPending(ctx, opts.SessionID, rec.MsgID, rec.ReplyToMsgID, snapRaw); uErr == nil && !updated && curSnap != "" {
								if latestRef, ok := mapper.UnmarshalReplySnapshotJSON(curSnap); ok {
									enrichReplyRefEntity(&latestRef, users, convs)
									tgP.Reply = &latestRef
								}
							}
						}
					}
				} else if rec.ReplyToSnapshotJSON != "" {
					if snap, ok := mapper.UnmarshalReplySnapshotJSON(rec.ReplyToSnapshotJSON); ok {
						enrichReplyRefEntity(&snap, users, convs)
						tgP.Reply = &snap
					}
				} else if rec.ReplyToIsQuote || rec.QuoteText != "" {
					tgP.Reply = &contract.ReplyRef{
						MessageID:     strconv.FormatInt(rec.ReplyToMsgID, 10),
						Snippet:       rec.QuoteText,
						IsQuote:       rec.ReplyToIsQuote,
						QuoteOffset:   rec.ReplyToQuoteOffset,
						QuoteEntities: parseQuoteEntitiesJSON(rec.ReplyToQuoteEntitiesJSON),
					}
				}
			} else if rec.ReplyToPeerID != "" {
				var snap contract.ReplyRef
				if rec.ReplyToSnapshotJSON != "" {
					if decoded, ok := mapper.UnmarshalReplySnapshotJSON(rec.ReplyToSnapshotJSON); ok {
						snap = decoded
					}
				} else if tgP.Reply != nil {
					snap = *tgP.Reply
					mapper.SanitizeLegacyMediaReplySnippet(&snap)
				}
				snap.SessionID = rec.ReplyToPeerID
				if snap.MessageID == "" && rec.ReplyToMsgID > 0 {
					snap.MessageID = strconv.FormatInt(rec.ReplyToMsgID, 10)
				}
				if rec.ReplyToIsQuote {
					snap.IsQuote = true
					if snap.Snippet == "" {
						snap.Snippet = rec.QuoteText
					}
					if snap.QuoteOffset == 0 {
						snap.QuoteOffset = rec.ReplyToQuoteOffset
					}
					if len(snap.QuoteEntities) == 0 {
						snap.QuoteEntities = parseQuoteEntitiesJSON(rec.ReplyToQuoteEntitiesJSON)
					}
				}
				enrichReplyRefEntity(&snap, users, convs)
				tgP.Reply = &snap
			}
		}

		// Step E: Merge local transcript onto remote messages + populate standard payload.quote.
		if opts.IsRemote && env.Transcript == "" {
			if localRec, ok := localRemoteRows[rec.MsgID]; ok && localRec.PayloadJSON != "" {
				var localEnv contract.MessagePayloadEnvelope
				if json.Unmarshal([]byte(localRec.PayloadJSON), &localEnv) == nil && localEnv.Transcript != "" {
					env.Transcript = localEnv.Transcript
				}
			}
		}
		if tgP.Reply != nil {
			if env.Quote == nil {
				env.Quote = &content.Quote{}
			}
			if !tgP.Reply.IsQuote && tgP.Reply.MediaType != "" && tgP.Reply.Snippet == "" && env.Quote.Content == "["+tgP.Reply.MediaType+"]" {
				env.Quote.Content = ""
			}
			if env.Quote.MessageID == "" {
				env.Quote.MessageID = tgP.Reply.MessageID
			}
			if env.Quote.SenderID == "" {
				env.Quote.SenderID = tgP.Reply.SenderID
			}
			if env.Quote.SenderName == "" {
				env.Quote.SenderName = tgP.Reply.SenderName
			}
			if env.Quote.Content == "" {
				env.Quote.Content = tgP.Reply.Snippet
			}
			if env.Quote.Type == "" && tgP.Reply.MediaType != "" {
				env.Quote.Type = tgP.Reply.MediaType
			}
		}

		if raw, err := json.Marshal(env); err == nil {
			rec.PayloadJSON = string(raw)
		}
		// Prevent RecordToModelMessageWithAvatar from re-decoding snapshot over our hydrated payload.
		rec.ReplyToSnapshotJSON = ""
		m := mapper.RecordToModelMessage(rec, opts.SessionName)
		// Guarantee M6 cross-session isolation.
		if rec.ReplyToPeerID != "" {
			m.ReplyTo = ""
		}
		if len(m.Payload) == 0 && rec.PayloadJSON != "" {
			m.Payload = jsontext.Value(rec.PayloadJSON)
		}
		out = append(out, m)
	}
	return out
}

func enrichReplyRefEntity(ref *contract.ReplyRef, users map[string]store.UserRecord, convs map[string]store.ConversationRecord) {
	if ref == nil || ref.SenderID == "" {
		return
	}
	if usr, ok := users[ref.SenderID]; ok {
		if ref.SenderUsername == "" && usr.Username != "" {
			ref.SenderUsername = usr.Username
		}
		if isNumericName(ref.SenderName) || ref.SenderName == ref.SenderID {
			if dn := mapper.UserDisplayName(usr); dn != "" && !isNumericName(dn) {
				ref.SenderName = dn
			}
		}
		return
	}
	if conv, ok := convs[ref.SenderID]; ok {
		if ref.SenderUsername == "" && conv.Username != "" {
			ref.SenderUsername = conv.Username
		}
		if isNumericName(ref.SenderName) || ref.SenderName == ref.SenderID {
			if conv.Title != "" && !isNumericName(conv.Title) {
				ref.SenderName = conv.Title
			}
		}
	}
}

func sortMessageRecordsAsc(records []store.MessageRecord) {
	slices.SortFunc(records, func(a, b store.MessageRecord) int {
		if c := cmp.Compare(a.TimestampMS, b.TimestampMS); c != 0 {
			return c
		}
		return cmp.Compare(a.MsgID, b.MsgID)
	})
}
