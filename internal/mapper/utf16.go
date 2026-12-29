package mapper

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/vibeidle/morning/pkg/channel/model"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

// SliceUTF16 extracts the substring described by UTF-16 code unit offset and length.
// Out-of-range offsets are safely clamped without panicking.
func SliceUTF16(text string, offset, length int) string {
	if text == "" || length <= 0 || offset < 0 {
		return ""
	}
	units := utf16.Encode([]rune(text))
	if offset >= len(units) {
		return ""
	}
	end := offset + length
	if end > len(units) {
		end = len(units)
	}
	return string(utf16.Decode(units[offset:end]))
}

// ConvertEntities converts Bot API UTF-16 entities into contract.MessageEntity slice,
// extracts morning model.Mention entries, and reports whether selfUser was explicitly mentioned.
func ConvertEntities(text string, entities []botapi.MessageEntity, selfUser *botapi.User) ([]contract.MessageEntity, []model.Mention, bool) {
	if len(entities) == 0 {
		return nil, []model.Mention{}, false
	}

	outEntities := make([]contract.MessageEntity, 0, len(entities))
	mentions := make([]model.Mention, 0)
	isMentionSelf := false

	var selfID int64
	var selfUsername string
	if selfUser != nil {
		selfID = selfUser.ID
		selfUsername = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(selfUser.Username), "@"))
	}

	for _, e := range entities {
		ce := contract.MessageEntity{
			Type:     e.Type,
			Offset:   e.Offset,
			Length:   e.Length,
			URL:      e.URL,
			Language: e.Language,
		}
		switch e.Type {
		case "text_mention":
			ce.Type = "mention"
			if e.User != nil && e.User.ID > 0 {
				ce.UserID = strconv.FormatInt(e.User.ID, 10)
			}
		case "text_link":
			if clean := CleanURL(e.URL); clean != "" {
				ce.URL = clean
			}
		case "url":
			rawURL := SliceUTF16(text, e.Offset, e.Length)
			normURL, ok := NormalizeLinkURL(rawURL, false)
			if !ok {
				continue
			}
			ce.URL = normURL
			if trimmedRaw := CleanURL(rawURL); trimmedRaw != "" && strings.HasPrefix(rawURL, trimmedRaw) {
				ce.Length = len(utf16.Encode([]rune(trimmedRaw)))
			}
		}
		outEntities = append(outEntities, ce)

		switch e.Type {
		case "mention":
			token := SliceUTF16(text, e.Offset, e.Length)
			uname := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(token), "@"))
			m := model.Mention{
				Name: token,
			}
			if selfUsername != "" && uname == selfUsername {
				m.IsSelf = true
				m.ContactID = strconv.FormatInt(selfID, 10)
				isMentionSelf = true
			}
			mentions = append(mentions, m)

		case "text_mention":
			token := SliceUTF16(text, e.Offset, e.Length)
			m := model.Mention{
				Name: token,
			}
			if e.User != nil {
				m.ContactID = strconv.FormatInt(e.User.ID, 10)
				if m.Name == "" {
					m.Name = e.User.DisplayName()
				}
				if selfID > 0 && e.User.ID == selfID {
					m.IsSelf = true
					isMentionSelf = true
				}
			}
			mentions = append(mentions, m)
		}
	}

	return outEntities, mentions, isMentionSelf
}
