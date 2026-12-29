package mapper

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
)

// excludedBareFileExtensions lists common source/document/media file suffixes that
// must NOT be treated as bare domain URLs when no explicit http:// or https:// scheme is present.
var excludedBareFileExtensions = map[string]struct{}{
	".md":   {},
	".txt":  {},
	".json": {},
	".yaml": {},
	".yml":  {},
	".toml": {},
	".go":   {},
	".ts":   {},
	".tsx":  {},
	".js":   {},
	".jsx":  {},
	".mjs":  {},
	".cjs":  {},
	".css":  {},
	".html": {},
	".py":   {},
	".rs":   {},
	".sh":   {},
	".log":  {},
	".sql":  {},
	".db":   {},
	".zip":  {},
	".tar":  {},
	".gz":   {},
	".png":  {},
	".jpg":  {},
	".jpeg": {},
	".webp": {},
	".gif":  {},
	".pdf":  {},
	".doc":  {},
	".docx": {},
	".csv":  {},
	".xml":  {},
	".env":  {},
	".lock": {},
	".mp3":  {},
	".mp4":  {},
	".wav":  {},
	".ogg":  {},
	".svg":  {},
	".xlsx": {},
	".pptx": {},
	".ini":  {},
	".conf": {},
	".bak":  {},
	".tmp":  {},
	".cpp":  {},
	".java": {},
	".rb":   {},
	".php":  {},
	".vue":  {},
	".scss": {},
}

var (
	// Matches explicit http(s):// URLs or candidate bare domains in plain text.
	textURLCandidateRe = regexp.MustCompile(`(?i)(?:https?://[^\s<>"'` + "`" + `]+|(?:^|[\s("'` + "`" + `<\[{（【「《：，。、])(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,24}(?::\d{1,5})?(?:/[^\s<>"'` + "`" + `]*)?)`)
)

// CleanURL strips leading/trailing whitespace, enclosing quotes, and trailing punctuation
// attached to a URL while preserving balanced parentheses/brackets/braces (e.g. Wikipedia URLs).
func CleanURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Strip leading wrapper quotes/brackets.
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		switch r {
		case '"', '\'', '`', '<', '(', '[', '{', '“', '‘', '（', '【', '「', '《':
			s = s[size:]
		default:
			goto trimRight
		}
	}

trimRight:
	for len(s) > 0 {
		r, size := utf8.DecodeLastRuneInString(s)
		switch r {
		case '"', '\'', '`', ',', '.', ';', ':', '>', '!', '?',
			'”', '’', '。', '，', '；', '：', '！', '？', '》', '」', '】', '）':
			s = s[:len(s)-size]
		case ')':
			if strings.Count(s, ")") > strings.Count(s, "(") {
				s = s[:len(s)-size]
			} else {
				return s
			}
		case ']':
			if strings.Count(s, "]") > strings.Count(s, "[") {
				s = s[:len(s)-size]
			} else {
				return s
			}
		case '}':
			if strings.Count(s, "}") > strings.Count(s, "{") {
				s = s[:len(s)-size]
			} else {
				return s
			}
		default:
			return s
		}
	}
	return s
}

func hasHTTPPrefix(s string) bool {
	low := strings.ToLower(s)
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

// NormalizeLinkURL cleans a candidate URL and validates whether it represents a genuine link.
//   - Explicit http:// / https:// URLs are cleaned and validated for a non-empty host (never blocked by file-extension heuristics).
//   - Explicit text_link entities (explicitTextLink=true) with other schemes (e.g. tg://, mailto:) are preserved.
//   - Bare domain candidates without an http(s):// scheme reject emails, non-domain tokens, and common
//     source/document/media file extensions (e.g. README.md, AGENTS.md, config.json), returning "https://"+clean on success.
func NormalizeLinkURL(raw string, explicitTextLink bool) (string, bool) {
	cleaned := CleanURL(raw)
	if cleaned == "" {
		return "", false
	}

	if hasHTTPPrefix(cleaned) {
		u, err := url.Parse(cleaned)
		if err != nil || u.Host == "" || strings.ContainsAny(u.Host, " \t\r\n\"'<>`") {
			return "", false
		}
		return cleaned, true
	}

	// Preserve non-HTTP explicit text_link schemes such as tg:// or mailto:.
	if explicitTextLink {
		if idx := strings.Index(cleaned, ":"); idx > 0 {
			scheme := cleaned[:idx]
			validScheme := true
			for i, r := range scheme {
				if i == 0 && !unicode.IsLetter(r) {
					validScheme = false
					break
				}
				if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '+' && r != '-' && r != '.' {
					validScheme = false
					break
				}
			}
			if validScheme && (strings.HasPrefix(cleaned[idx:], "://") || strings.EqualFold(scheme, "mailto")) {
				return cleaned, true
			}
		}
	}

	// Bare domain validation (no scheme).
	hostPart := cleaned
	if sep := strings.IndexAny(hostPart, "/?#"); sep >= 0 {
		hostPart = hostPart[:sep]
	}
	// Reject email addresses (user@example.com) or credentials in bare tokens.
	if strings.Contains(hostPart, "@") {
		return "", false
	}
	// Strip optional :port.
	if colon := strings.LastIndex(hostPart, ":"); colon >= 0 {
		port := hostPart[colon+1:]
		if port == "" {
			return "", false
		}
		for _, r := range port {
			if r < '0' || r > '9' {
				return "", false
			}
		}
		hostPart = hostPart[:colon]
	}

	hostPart = strings.TrimSpace(hostPart)
	if hostPart == "" || strings.HasPrefix(hostPart, ".") || strings.HasSuffix(hostPart, ".") || strings.Contains(hostPart, "..") {
		return "", false
	}
	dotIdx := strings.LastIndex(hostPart, ".")
	if dotIdx <= 0 || dotIdx >= len(hostPart)-1 {
		return "", false
	}

	// Validate hostname characters.
	for _, r := range hostPart {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '.') {
			return "", false
		}
	}

	tld := strings.ToLower(hostPart[dotIdx:]) // includes leading "."
	if len(tld) < 3 {                         // at least ".xx"
		return "", false
	}
	for _, r := range tld[1:] {
		if r < 'a' || r > 'z' {
			return "", false
		}
	}
	if _, excluded := excludedBareFileExtensions[tld]; excluded {
		return "", false
	}

	// Ensure every label in hostPart is valid (non-empty, doesn't start/end with '-').
	for _, label := range strings.Split(hostPart, ".") {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", false
		}
	}

	return "https://" + cleaned, true
}

// IsValidLinkEntity reports whether a stored contract.MessageEntity represents a genuine link
// (filtering out false-positive bare filenames such as README.md / AGENTS.md).
func IsValidLinkEntity(content string, ent contract.MessageEntity) bool {
	if ent.Type != "url" && ent.Type != "text_link" {
		return false
	}
	raw := strings.TrimSpace(ent.URL)
	if raw == "" && content != "" && ent.Length > 0 {
		raw = SliceUTF16(content, ent.Offset, ent.Length)
	}
	if raw == "" {
		return false
	}
	// Note: Telegram MessageEntityURL was historically stored with Type="text_link" and bare URL (e.g. "README.md"),
	// so we require bare tokens without a scheme to pass bare-domain validation.
	_, ok := NormalizeLinkURL(raw, true)
	return ok
}

// CleanEntityLinkURL extracts and normalizes the URL from a link entity, returning ("", false)
// if the entity is a false-positive bare filename or invalid URL.
func CleanEntityLinkURL(content string, ent contract.MessageEntity) (string, bool) {
	if ent.Type != "url" && ent.Type != "text_link" {
		return "", false
	}
	raw := strings.TrimSpace(ent.URL)
	if raw == "" && content != "" && ent.Length > 0 {
		raw = SliceUTF16(content, ent.Offset, ent.Length)
	}
	if raw == "" {
		return "", false
	}
	return NormalizeLinkURL(raw, true)
}

// ExtractURLsFromText finds and normalizes all genuine URLs in plain text,
// stripping trailing quotes/punctuation (preserving balanced parentheses) and excluding
// common bare source/document filenames such as README.md and AGENTS.md.
func ExtractURLsFromText(text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	matches := textURLCandidateRe.FindAllStringIndex(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, span := range matches {
		candidate := text[span[0]:span[1]]
		// If the candidate started with a leading boundary delimiter (space/quote/bracket),
		// verify the character immediately preceding the token isn't part of a path or email (e.g. "/README.md" or "a@example.com").
		trimmed := strings.TrimLeft(candidate, " \t\r\n\"'`<([{（【「《：，。、")
		if trimmed == "" {
			continue
		}
		tokStart := span[1] - len(trimmed)
		if !hasHTTPPrefix(trimmed) && tokStart > 0 {
			prevRune, _ := utf8.DecodeLastRuneInString(text[:tokStart])
			if prevRune == '/' || prevRune == '@' || prevRune == '.' || prevRune == '_' || prevRune == '-' ||
				unicode.IsLetter(prevRune) || unicode.IsDigit(prevRune) {
				continue
			}
		}
		norm, ok := NormalizeLinkURL(trimmed, false)
		if !ok {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}
