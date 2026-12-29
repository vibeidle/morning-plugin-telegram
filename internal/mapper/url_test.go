package mapper_test

import (
	"context"
	json "encoding/json/v2"
	"slices"
	"testing"

	"github.com/gotd/td/tg"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/contract"
	"github.com/vibeidle/morning-plugin-telegram/internal/mapper"
)

func TestCleanURLAndNormalizeLinkURL(t *testing.T) {
	t.Run("strips trailing quotes and punctuation while preserving balanced parentheses", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{`https://example.com"`, `https://example.com`},
			{`"https://example.com"`, `https://example.com`},
			{`'https://example.com/a',`, `https://example.com/a`},
			{"`https://example.com/code`", `https://example.com/code`},
			{`https://example.com/path.,;:!?>`, `https://example.com/path`},
			{`(https://example.com/foo)`, `https://example.com/foo`},
			{`https://en.wikipedia.org/wiki/Go_(programming_language)`, `https://en.wikipedia.org/wiki/Go_(programming_language)`},
			{`(https://en.wikipedia.org/wiki/Go_(programming_language))`, `https://en.wikipedia.org/wiki/Go_(programming_language)`},
			{`https://en.wikipedia.org/wiki/Go_(programming_language)).`, `https://en.wikipedia.org/wiki/Go_(programming_language)`},
			{`[https://example.com/a[1]]`, `https://example.com/a[1]`},
			{`https://example.com/foo").`, `https://example.com/foo`},
			{`https://example.com/docs”，`, `https://example.com/docs`},
		}
		for _, tc := range cases {
			if got := mapper.CleanURL(tc.in); got != tc.want {
				t.Errorf("CleanURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
			gotNorm, ok := mapper.NormalizeLinkURL(tc.in, false)
			if !ok || gotNorm != tc.want {
				t.Errorf("NormalizeLinkURL(%q) = (%q, %v), want (%q, true)", tc.in, gotNorm, ok, tc.want)
			}
		}
	})

	t.Run("excludes bare source and document filenames without scheme", func(t *testing.T) {
		excluded := []string{
			"README.md",
			"AGENTS.md",
			"docs/README.md",
			"notes.txt",
			"package.json",
			"config.yaml",
			"docker-compose.yml",
			"Cargo.toml",
			"main.go",
			"index.ts",
			"App.tsx",
			"server.js",
			"View.jsx",
			"plugin.test.mjs",
			"eslint.config.cjs",
			"style.css",
			"index.html",
			"script.py",
			"lib.rs",
			"deploy.sh",
			"app.log",
			"schema.sql",
			"data.db",
			"archive.zip",
			"pack.tar",
			"backup.tar.gz",
			"pic.png",
			"photo.jpg",
			"img.jpeg",
			"hero.webp",
			"anim.gif",
			"spec.pdf",
			"memo.doc",
			"report.docx",
			"table.csv",
			"pom.xml",
			".env",
			"prod.env",
			"Cargo.lock",
			"user@example.com",
			"v1.2",
			"0.0.1",
		}
		for _, raw := range excluded {
			if got, ok := mapper.NormalizeLinkURL(raw, false); ok {
				t.Errorf("NormalizeLinkURL(%q, false) = (%q, true), want rejected", raw, got)
			}
		}
	})

	t.Run("preserves explicit http/https URLs and valid bare domains", func(t *testing.T) {
		valid := []struct {
			in   string
			want string
		}{
			{`example.com"`, `https://example.com`},
			{`example.com/docs`, `https://example.com/docs`},
			{`t.me/morning_bot`, `https://t.me/morning_bot`},
			{`docs.github.com/en/README.md`, `https://docs.github.com/en/README.md`},
			{`https://github.com/org/repo/blob/main/README.md`, `https://github.com/org/repo/blob/main/README.md`},
			{`https://example.md/about`, `https://example.md/about`},
			{`https://foo.sh/install`, `https://foo.sh/install`},
			{`http://localhost:8080/health`, `http://localhost:8080/health`},
		}
		for _, tc := range valid {
			got, ok := mapper.NormalizeLinkURL(tc.in, false)
			if !ok || got != tc.want {
				t.Errorf("NormalizeLinkURL(%q) = (%q, %v), want (%q, true)", tc.in, got, ok, tc.want)
			}
		}
	})
}

func TestExtractURLsFromText(t *testing.T) {
	if got := mapper.ExtractURLsFromText("请查看 README.md、AGENTS.md、config.json 和 main.go，邮箱 user@example.com"); len(got) != 0 {
		t.Fatalf("ExtractURLsFromText(filenames only) = %v, want empty", got)
	}

	got := mapper.ExtractURLsFromText(`参考 "https://example.com"，文档 README.md，以及 (https://en.wikipedia.org/wiki/Go_(programming_language)) 和 example.org"`)
	want := []string{
		"https://example.com",
		"https://en.wikipedia.org/wiki/Go_(programming_language)",
		"https://example.org",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ExtractURLsFromText = %v, want %v", got, want)
	}
}

func TestMapTGMessageAndBotMessageURLEntities(t *testing.T) {
	ctx := context.Background()
	ents := tg.Entities{
		Users:    map[int64]*tg.User{10001: {ID: 10001, FirstName: "Bob"}},
		Channels: map[int64]*tg.Channel{1234567890: {ID: 1234567890, Title: "Eng"}},
	}

	// MTProto message with bogus MessageEntityURL on README.md + dirty quote on example.com" + valid explicit TextURL + valid https README.md.
	text := `看 README.md 和 example.com" 以及 文档 和 https://github.com/org/repo/blob/main/README.md`
	// Offsets in UTF-16:
	// "看 " = 2
	// "README.md" = 9 (offset 2, len 9)
	// " 和 " = 3 (offset 11..13)
	// `example.com"` = 12 (offset 14, len 12)
	// " 以及 " = 4 (offset 26..29)
	// "文档" = 2 (offset 30, len 2)
	// " 和 " = 3 (offset 32..34)
	// "https://github.com/org/repo/blob/main/README.md" = 47 (offset 35, len 47)
	msg := &tg.Message{
		ID:      77,
		PeerID:  &tg.PeerChannel{ChannelID: 1234567890},
		FromID:  &tg.PeerUser{UserID: 10001},
		Date:    1700000100,
		Message: text,
		Entities: []tg.MessageEntityClass{
			&tg.MessageEntityURL{Offset: 2, Length: 9},
			&tg.MessageEntityURL{Offset: 14, Length: 12},
			&tg.MessageEntityTextURL{Offset: 30, Length: 2, URL: "https://morning.dev/guide"},
			&tg.MessageEntityURL{Offset: 35, Length: 47},
		},
	}

	mapped, err := mapper.MapTGMessage(ctx, msg, ents, 987654321, "alice", nil)
	if err != nil {
		t.Fatalf("MapTGMessage: %v", err)
	}
	var env contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(mapped.Message.PayloadJSON), &env); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if env.Telegram == nil {
		t.Fatal("missing telegram payload")
	}
	var gotURLs []string
	for _, e := range env.Telegram.Entities {
		gotURLs = append(gotURLs, e.URL)
	}
	wantURLs := []string{
		"https://example.com",
		"https://morning.dev/guide",
		"https://github.com/org/repo/blob/main/README.md",
	}
	if !slices.Equal(gotURLs, wantURLs) {
		t.Fatalf("MTProto mapped entity URLs = %v, want %v", gotURLs, wantURLs)
	}
	// Verify entity length for `example.com"` trimmed the trailing quote (12 -> 11).
	if env.Telegram.Entities[0].Length != 11 {
		t.Fatalf("cleaned entity length = %d, want 11", env.Telegram.Entities[0].Length)
	}

	// Bot API message with bogus "url" on AGENTS.md and trailing quote on https://example.com".
	botMsg := &botapi.Message{
		MessageID: 88,
		Date:      1700000200,
		Chat:      botapi.Chat{ID: -1001234567890, Type: "supergroup", Title: "Eng"},
		From:      &botapi.User{ID: 10001, FirstName: "Bob"},
		Text:      `AGENTS.md and https://example.com"`,
		Entities: []botapi.MessageEntity{
			{Type: "url", Offset: 0, Length: 9},
			{Type: "url", Offset: 14, Length: 20},
		},
	}
	botMapped, err := mapper.MapBotMessage(ctx, botMsg, nil, nil)
	if err != nil {
		t.Fatalf("MapBotMessage: %v", err)
	}
	var botEnv contract.MessagePayloadEnvelope
	if err := json.Unmarshal([]byte(botMapped.Message.PayloadJSON), &botEnv); err != nil {
		t.Fatalf("unmarshal bot payload: %v", err)
	}
	if botEnv.Link == nil || botEnv.Link.URL != "https://example.com" {
		t.Fatalf("bot env.Link = %+v, want https://example.com", botEnv.Link)
	}
	if len(botEnv.Telegram.Entities) != 1 || botEnv.Telegram.Entities[0].URL != "https://example.com" {
		t.Fatalf("bot entities = %+v, want single cleaned https://example.com", botEnv.Telegram.Entities)
	}
}
