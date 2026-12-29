package mtproto

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/gotd/td/telegram/message/entity"
	"github.com/gotd/td/telegram/message/html"
	"github.com/gotd/td/tg"
)

var (
	// ErrUnsupportedParseMode indicates an unrecognized parseMode argument (M17).
	ErrUnsupportedParseMode = errors.New("unsupported parseMode")
	// ErrInvalidMarkup indicates malformed HTML or Markdown/MarkdownV2 syntax (M17).
	ErrInvalidMarkup = errors.New("invalid formatted message markup")
)

// ParseFormattedText converts text according to parseMode ("", "HTML", "Markdown", "MarkdownV2")
// into plain text plus Telegram UTF-16 message entities (M17).
// Unknown parseMode values fail fast with ErrUnsupportedParseMode, and malformed MarkdownV2
// (unclosed delimiters or invalid escapes) fails fast with ErrInvalidMarkup before any upstream RPC.
func ParseFormattedText(text, parseMode string) (string, []tg.MessageEntityClass, error) {
	mode := strings.TrimSpace(parseMode)
	if mode == "" {
		return text, nil, nil
	}

	switch strings.ToLower(mode) {
	case "html":
		var eb entity.Builder
		if err := html.HTML(strings.NewReader(text), &eb, html.Options{}); err != nil {
			return "", nil, fmt.Errorf("%w: parse HTML message: %v", ErrInvalidMarkup, err)
		}
		plain, ents := eb.Complete()
		return plain, ents, nil

	case "markdownv2":
		return parseMarkdownV2(text)

	case "markdown":
		return parseMarkdownLegacy(text)

	default:
		return "", nil, fmt.Errorf("%w: %q (supported: HTML, Markdown, MarkdownV2)", ErrUnsupportedParseMode, parseMode)
	}
}

func utf16Len(s string) int {
	return len(utf16.Encode([]rune(s)))
}

func utf16RuneLen(r rune) int {
	if r >= 0x10000 {
		return 2
	}
	return 1
}

// isMarkdownV2Escapable reports whether b is a valid escaped character in Telegram MarkdownV2.
// Spec: '_', '*', '[', ']', '(', ')', '~', '`', '>', '#', '+', '-', '=', '|', '{', '}', '.', '!', '\\'.
func isMarkdownV2Escapable(b byte) bool {
	switch b {
	case '_', '*', '[', ']', '(', ')', '~', '`', '>', '#', '+', '-', '=', '|', '{', '}', '.', '!', '\\':
		return true
	default:
		return false
	}
}

type mdV2StyleKind int

const (
	mdStyleBold mdV2StyleKind = iota + 1
	mdStyleItalic
	mdStyleUnderline
	mdStyleStrike
	mdStyleSpoiler
	mdStyleLink
)

type mdV2Frame struct {
	kind     mdV2StyleKind
	startOff int
}

type mdV2EntityEntry struct {
	offset int
	length int
	order  int
	entity tg.MessageEntityClass
}

// parseMarkdownV2 implements a stack-based Telegram MarkdownV2 scanner supporting backslash escapes
// inside and outside entities, nested formatting (e.g. *outer _inner_*), inline/fenced code blocks,
// and inline links [label](url). Unclosed delimiters or invalid escapes return ErrInvalidMarkup (M17).
func parseMarkdownV2(src string) (string, []tg.MessageEntityClass, error) {
	var (
		out      strings.Builder
		stack    []mdV2Frame
		entries  []mdV2EntityEntry
		offset   int
		entOrder int
	)

	appendRune := func(r rune) {
		out.WriteRune(r)
		offset += utf16RuneLen(r)
	}
	appendByte := func(b byte) {
		out.WriteByte(b)
		offset++
	}
	appendPlain := func(s string) {
		out.WriteString(s)
		offset += utf16Len(s)
	}

	hasOnStack := func(k mdV2StyleKind) bool {
		for idx := len(stack) - 1; idx >= 0; idx-- {
			if stack[idx].kind == k {
				return true
			}
		}
		return false
	}

	makeEntity := func(k mdV2StyleKind, start, length int, linkURL string) tg.MessageEntityClass {
		switch k {
		case mdStyleBold:
			return &tg.MessageEntityBold{Offset: start, Length: length}
		case mdStyleItalic:
			return &tg.MessageEntityItalic{Offset: start, Length: length}
		case mdStyleUnderline:
			return &tg.MessageEntityUnderline{Offset: start, Length: length}
		case mdStyleStrike:
			return &tg.MessageEntityStrike{Offset: start, Length: length}
		case mdStyleSpoiler:
			return &tg.MessageEntitySpoiler{Offset: start, Length: length}
		case mdStyleLink:
			return &tg.MessageEntityTextURL{Offset: start, Length: length, URL: linkURL}
		default:
			return nil
		}
	}

	toggleStyle := func(k mdV2StyleKind, token string) error {
		if len(stack) > 0 && stack[len(stack)-1].kind == k {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			length := offset - top.startOff
			if length > 0 {
				entOrder++
				entries = append(entries, mdV2EntityEntry{
					offset: top.startOff,
					length: length,
					order:  entOrder,
					entity: makeEntity(k, top.startOff, length, ""),
				})
			}
			return nil
		}
		if hasOnStack(k) {
			return fmt.Errorf("%w: improperly nested MarkdownV2 delimiter %q", ErrInvalidMarkup, token)
		}
		stack = append(stack, mdV2Frame{kind: k, startOff: offset})
		return nil
	}

	i := 0
	for i < len(src) {
		// 1. Backslash escape
		if src[i] == '\\' {
			if i+1 >= len(src) {
				return "", nil, fmt.Errorf("%w: trailing backslash escape in MarkdownV2", ErrInvalidMarkup)
			}
			next := src[i+1]
			if !isMarkdownV2Escapable(next) {
				return "", nil, fmt.Errorf("%w: invalid MarkdownV2 escape \\%c", ErrInvalidMarkup, next)
			}
			appendByte(next)
			i += 2
			continue
		}

		// 2. Fenced code block ```[lang]\n...\n``` (no nested styles inside; only ` and \ escapable)
		if strings.HasPrefix(src[i:], "```") {
			i += 3
			var raw strings.Builder
			closed := false
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) && (src[i+1] == '`' || src[i+1] == '\\') {
					raw.WriteByte(src[i+1])
					i += 2
					continue
				}
				if strings.HasPrefix(src[i:], "```") {
					i += 3
					closed = true
					break
				}
				r, sz := utf8.DecodeRuneInString(src[i:])
				raw.WriteRune(r)
				i += sz
			}
			if !closed {
				return "", nil, fmt.Errorf("%w: unclosed fenced code block ``` in MarkdownV2", ErrInvalidMarkup)
			}
			block := raw.String()
			lang := ""
			if nl := strings.IndexByte(block, '\n'); nl >= 0 {
				lang = strings.TrimSpace(block[:nl])
				block = block[nl+1:]
			}
			startOff := offset
			appendPlain(block)
			if length := offset - startOff; length > 0 {
				entOrder++
				entries = append(entries, mdV2EntityEntry{
					offset: startOff,
					length: length,
					order:  entOrder,
					entity: &tg.MessageEntityPre{Offset: startOff, Length: length, Language: lang},
				})
			}
			continue
		}

		// 3. Inline code `...` (no nested styles inside; only ` and \ escapable)
		if src[i] == '`' {
			i++
			var codeBuf strings.Builder
			closed := false
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) && (src[i+1] == '`' || src[i+1] == '\\') {
					codeBuf.WriteByte(src[i+1])
					i += 2
					continue
				}
				if src[i] == '`' {
					i++
					closed = true
					break
				}
				r, sz := utf8.DecodeRuneInString(src[i:])
				codeBuf.WriteRune(r)
				i += sz
			}
			if !closed {
				return "", nil, fmt.Errorf("%w: unclosed inline code ` in MarkdownV2", ErrInvalidMarkup)
			}
			startOff := offset
			appendPlain(codeBuf.String())
			if length := offset - startOff; length > 0 {
				entOrder++
				entries = append(entries, mdV2EntityEntry{
					offset: startOff,
					length: length,
					order:  entOrder,
					entity: &tg.MessageEntityCode{Offset: startOff, Length: length},
				})
			}
			continue
		}

		// 4. Inline link open `[`
		if src[i] == '[' {
			if hasOnStack(mdStyleLink) {
				return "", nil, fmt.Errorf("%w: nested link [ in MarkdownV2", ErrInvalidMarkup)
			}
			stack = append(stack, mdV2Frame{kind: mdStyleLink, startOff: offset})
			i++
			continue
		}

		// 5. Inline link close `](url)`
		if src[i] == ']' {
			if len(stack) == 0 || stack[len(stack)-1].kind != mdStyleLink {
				return "", nil, fmt.Errorf("%w: unmatched ] in MarkdownV2", ErrInvalidMarkup)
			}
			if i+1 >= len(src) || src[i+1] != '(' {
				return "", nil, fmt.Errorf("%w: expected (url) after ] in MarkdownV2", ErrInvalidMarkup)
			}
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			i += 2 // skip "]("
			var urlBuf strings.Builder
			closed := false
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) && (src[i+1] == ')' || src[i+1] == '\\') {
					urlBuf.WriteByte(src[i+1])
					i += 2
					continue
				}
				if src[i] == ')' {
					i++
					closed = true
					break
				}
				r, sz := utf8.DecodeRuneInString(src[i:])
				urlBuf.WriteRune(r)
				i += sz
			}
			if !closed {
				return "", nil, fmt.Errorf("%w: unclosed link URL in MarkdownV2", ErrInvalidMarkup)
			}
			if length := offset - top.startOff; length > 0 {
				entOrder++
				entries = append(entries, mdV2EntityEntry{
					offset: top.startOff,
					length: length,
					order:  entOrder,
					entity: makeEntity(mdStyleLink, top.startOff, length, urlBuf.String()),
				})
			}
			continue
		}

		// 6. Two-byte delimiters: || (spoiler) and __ (underline, disambiguated against italic _)
		if strings.HasPrefix(src[i:], "||") {
			if err := toggleStyle(mdStyleSpoiler, "||"); err != nil {
				return "", nil, err
			}
			i += 2
			continue
		}
		if strings.HasPrefix(src[i:], "__") {
			// Disambiguation: if Italic is currently on top of stack (e.g. __underline _italic___),
			// closing Italic first with one '_' leaves '__' to close Underline!
			if len(stack) > 0 && stack[len(stack)-1].kind == mdStyleItalic && (len(stack) < 2 || stack[len(stack)-2].kind == mdStyleUnderline) && strings.HasPrefix(src[i:], "___") {
				if err := toggleStyle(mdStyleItalic, "_"); err != nil {
					return "", nil, err
				}
				i++
				continue
			}
			if err := toggleStyle(mdStyleUnderline, "__"); err != nil {
				return "", nil, err
			}
			i += 2
			continue
		}

		// 7. Single-byte style delimiters: *, _, ~
		switch src[i] {
		case '*':
			if err := toggleStyle(mdStyleBold, "*"); err != nil {
				return "", nil, err
			}
			i++
			continue
		case '_':
			if err := toggleStyle(mdStyleItalic, "_"); err != nil {
				return "", nil, err
			}
			i++
			continue
		case '~':
			if err := toggleStyle(mdStyleStrike, "~"); err != nil {
				return "", nil, err
			}
			i++
			continue
		}

		r, sz := utf8.DecodeRuneInString(src[i:])
		appendRune(r)
		i += sz
	}

	if len(stack) > 0 {
		return "", nil, fmt.Errorf("%w: unclosed MarkdownV2 formatting entity", ErrInvalidMarkup)
	}

	// Sort deterministically: outer/earlier offset first, longer enclosing span before inner span.
	slices.SortFunc(entries, func(a, b mdV2EntityEntry) int {
		if c := cmp.Compare(a.offset, b.offset); c != 0 {
			return c
		}
		if c := cmp.Compare(b.length, a.length); c != 0 {
			return c
		}
		return cmp.Compare(a.order, b.order)
	})
	ents := make([]tg.MessageEntityClass, 0, len(entries))
	for _, e := range entries {
		ents = append(ents, e.entity)
	}
	return out.String(), ents, nil
}

// parseMarkdownLegacy parses Telegram legacy Markdown (*bold*, _italic_, `code`, ```pre```, [label](url)).
// Unclosed style delimiters return ErrInvalidMarkup.
func parseMarkdownLegacy(src string) (string, []tg.MessageEntityClass, error) {
	var (
		out    strings.Builder
		ents   []tg.MessageEntityClass
		offset int
	)
	appendPlain := func(s string) {
		out.WriteString(s)
		offset += utf16Len(s)
	}

	i := 0
	for i < len(src) {
		if strings.HasPrefix(src[i:], "```") {
			end := strings.Index(src[i+3:], "```")
			if end < 0 {
				return "", nil, fmt.Errorf("%w: unclosed fenced code block in Markdown", ErrInvalidMarkup)
			}
			block := src[i+3 : i+3+end]
			lang := ""
			if nl := strings.IndexByte(block, '\n'); nl >= 0 {
				lang = strings.TrimSpace(block[:nl])
				block = block[nl+1:]
			}
			startOff := offset
			appendPlain(block)
			if length := offset - startOff; length > 0 {
				ents = append(ents, &tg.MessageEntityPre{Offset: startOff, Length: length, Language: lang})
			}
			i += end + 6
			continue
		}
		if src[i] == '`' {
			end := strings.IndexByte(src[i+1:], '`')
			if end < 0 {
				return "", nil, fmt.Errorf("%w: unclosed inline code in Markdown", ErrInvalidMarkup)
			}
			startOff := offset
			appendPlain(src[i+1 : i+1+end])
			if length := offset - startOff; length > 0 {
				ents = append(ents, &tg.MessageEntityCode{Offset: startOff, Length: length})
			}
			i += end + 2
			continue
		}
		if src[i] == '[' {
			closeBracket := strings.IndexByte(src[i+1:], ']')
			if closeBracket >= 0 {
				afterBracket := i + 1 + closeBracket + 1
				if afterBracket < len(src) && src[afterBracket] == '(' {
					closeParen := strings.IndexByte(src[afterBracket+1:], ')')
					if closeParen < 0 {
						return "", nil, fmt.Errorf("%w: unclosed link URL in Markdown", ErrInvalidMarkup)
					}
					startOff := offset
					appendPlain(src[i+1 : i+1+closeBracket])
					if length := offset - startOff; length > 0 {
						ents = append(ents, &tg.MessageEntityTextURL{
							Offset: startOff,
							Length: length,
							URL:    src[afterBracket+1 : afterBracket+1+closeParen],
						})
					}
					i = afterBracket + 1 + closeParen + 1
					continue
				}
			}
		}
		if src[i] == '*' {
			end := strings.IndexByte(src[i+1:], '*')
			if end < 0 {
				return "", nil, fmt.Errorf("%w: unclosed * in Markdown", ErrInvalidMarkup)
			}
			startOff := offset
			appendPlain(src[i+1 : i+1+end])
			if length := offset - startOff; length > 0 {
				ents = append(ents, &tg.MessageEntityBold{Offset: startOff, Length: length})
			}
			i += end + 2
			continue
		}
		if src[i] == '_' {
			end := strings.IndexByte(src[i+1:], '_')
			if end < 0 {
				return "", nil, fmt.Errorf("%w: unclosed _ in Markdown", ErrInvalidMarkup)
			}
			startOff := offset
			appendPlain(src[i+1 : i+1+end])
			if length := offset - startOff; length > 0 {
				ents = append(ents, &tg.MessageEntityItalic{Offset: startOff, Length: length})
			}
			i += end + 2
			continue
		}
		r, sz := utf8.DecodeRuneInString(src[i:])
		out.WriteRune(r)
		offset += utf16RuneLen(r)
		i += sz
	}
	return out.String(), ents, nil
}
