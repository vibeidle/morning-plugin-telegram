package botapi

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/vibeidle/morning-plugin-telegram/internal/config"
)

const (
	// DefaultBaseURL is the official Telegram Bot API origin.
	DefaultBaseURL = "https://api.telegram.org"

	// Official Bot API HTTPS size caps (SPEC §3.1 & §5.3).
	MaxDownloadBytes    int64 = 20 << 20 // 20 MiB
	MaxPhotoUploadBytes int64 = 10 << 20 // 10 MiB
	MaxMediaUploadBytes int64 = 50 << 20 // 50 MiB

	// Album constraints (SPEC §4.2 R6).
	MinMediaGroupItems = 2
	MaxMediaGroupItems = 10
)

// ClientOption configures a Bot API Client.
type ClientOption func(*clientOptions)

type clientOptions struct {
	baseURL       string
	proxy         config.ProxyConfig
	timeout       time.Duration
	enforceLimits *bool
}

// WithBaseURL overrides the Bot API origin (used by tests and testdouble builds).
func WithBaseURL(baseURL string) ClientOption {
	return func(o *clientOptions) {
		o.baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
}

// WithProxy sets the global proxy configuration for HTTP requests.
func WithProxy(proxyCfg config.ProxyConfig) ClientOption {
	return func(o *clientOptions) {
		o.proxy = proxyCfg
	}
}

// WithTimeout sets the default HTTP client timeout for non-long-polling calls.
func WithTimeout(timeout time.Duration) ClientOption {
	return func(o *clientOptions) {
		o.timeout = timeout
	}
}

// WithOfficialLimits overrides whether official Bot API size caps (20MiB/10MiB/50MiB) are enforced.
// By default limits are enforced for official api.telegram.org and also whenever not explicitly disabled.
func WithOfficialLimits(enforce bool) ClientOption {
	return func(o *clientOptions) {
		o.enforceLimits = &enforce
	}
}

// Client talks to the Telegram Bot API over HTTPS using stdlib net/http + encoding/json/v2.
// All HTTP traffic passes through a single Do() exit that scrubs the bot token from every error.
type Client struct {
	token         string
	baseURL       string
	enforceLimits bool
	transport     *http.Transport
	httpClient    *http.Client
	pollClient    *http.Client
}

// NewClient creates a Bot API client for token.
func NewClient(token string, opts ...ClientOption) (*Client, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, &APIError{
			Kind:        ErrKindInvalidArgument,
			Description: "bot token is required",
		}
	}
	cfg := clientOptions{
		baseURL: DefaultBaseURL,
		timeout: 30 * time.Second,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.baseURL == "" {
		cfg.baseURL = DefaultBaseURL
	}
	u, err := url.Parse(cfg.baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &APIError{
			Kind:        ErrKindInvalidArgument,
			Description: "invalid Bot API base URL",
		}
	}

	tr, err := BuildTransport(cfg.proxy)
	if err != nil {
		return nil, err
	}

	enforce := true
	if cfg.enforceLimits != nil {
		enforce = *cfg.enforceLimits
	}

	return &Client{
		token:         token,
		baseURL:       cfg.baseURL,
		enforceLimits: enforce,
		transport:     tr,
		httpClient: &http.Client{
			Transport:     tr,
			Timeout:       cfg.timeout,
			CheckRedirect: SameHostCheckRedirect,
		},
		pollClient: &http.Client{
			Transport:     tr,
			CheckRedirect: SameHostCheckRedirect,
		},
	}, nil
}

// Close releases idle HTTP connections held by the client transport.
func (c *Client) Close() {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// BaseURL returns the configured Bot API origin (never includes the bot token).
func (c *Client) BaseURL() string {
	return c.baseURL
}

// SanitizeWebhookURL redacts secrets/paths from a webhook URL using this client's bot token.
func (c *Client) SanitizeWebhookURL(rawURL string) string {
	if c == nil {
		return SanitizeWebhookURL(rawURL, "")
	}
	return SanitizeWebhookURL(rawURL, c.token)
}

// Do is the single HTTP execution exit for all Bot API requests.
// It strictly sanitizes *url.Error and all other errors so the bot token can never leak.
func (c *Client) Do(req *http.Request, longPoll bool) (*http.Response, error) {
	client := c.httpClient
	if longPoll {
		client = c.pollClient
	}
	resp, err := client.Do(req)
	if err != nil {
		clean := SanitizeError(err, c.token)
		if KindOf(clean) != "" {
			return nil, clean
		}
		return nil, &APIError{
			Kind:        ErrKindUpstream,
			Description: clean.Error(),
			Err:         clean,
		}
	}
	return resp, nil
}

func (c *Client) methodURL(method string) string {
	return c.baseURL + "/bot" + c.token + "/" + method
}

func (c *Client) fileURL(filePath string) string {
	return c.baseURL + "/file/bot" + c.token + "/" + strings.TrimLeft(filePath, "/")
}

func (c *Client) callJSON(ctx context.Context, method string, payload any, out any, longPoll bool) error {
	var body io.Reader
	var contentType string
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return &APIError{
				Kind:        ErrKindInvalidArgument,
				Method:      method,
				Description: "encode request JSON failed",
				Err:         SanitizeError(err, c.token),
			}
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.methodURL(method), body)
	if err != nil {
		return &APIError{
			Kind:        ErrKindInvalidArgument,
			Method:      method,
			Description: "build HTTP request failed",
			Err:         SanitizeError(err, c.token),
		}
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := c.Do(req, longPoll)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) {
			if ae.Method == "" {
				ae.Method = method
			}
			return ae
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	return c.decodeAPIResponse(method, resp, out)
}

func (c *Client) decodeAPIResponse(method string, resp *http.Response, out any) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return &APIError{
			Kind:        ErrKindUpstream,
			Method:      method,
			HTTPStatus:  resp.StatusCode,
			Description: "read response body failed",
			Err:         SanitizeError(err, c.token),
		}
	}

	var env APIResponse
	unmarshalErr := json.Unmarshal(raw, &env)
	if unmarshalErr != nil {
		return c.classifyHTTPError(method, resp.StatusCode, 0, RedactToken(strings.TrimSpace(string(raw)), c.token), nil)
	}

	if !env.OK || resp.StatusCode >= 400 {
		code := env.ErrorCode
		if code == 0 {
			code = resp.StatusCode
		}
		return c.classifyHTTPError(method, resp.StatusCode, code, RedactToken(env.Description, c.token), env.Parameters)
	}

	if out != nil && len(env.Result) > 0 {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return &APIError{
				Kind:        ErrKindUpstream,
				Method:      method,
				HTTPStatus:  resp.StatusCode,
				Description: "decode Telegram result JSON failed",
				Err:         SanitizeError(err, c.token),
			}
		}
	}
	return nil
}

func (c *Client) classifyHTTPError(method string, httpStatus, apiCode int, desc string, params *ResponseParameters) error {
	desc = RedactToken(desc, c.token)
	ae := &APIError{
		Method:      method,
		HTTPStatus:  httpStatus,
		ErrorCode:   apiCode,
		Description: desc,
	}
	if params != nil && params.RetryAfter > 0 {
		ae.RetryAfter = params.RetryAfter
	}

	switch {
	case httpStatus == http.StatusUnauthorized || apiCode == http.StatusUnauthorized:
		ae.Kind = ErrKindAuthExpired
	case (httpStatus == http.StatusNotFound || apiCode == http.StatusNotFound) && method == "getMe":
		ae.Kind = ErrKindAuthExpired
	case httpStatus == http.StatusConflict || apiCode == http.StatusConflict:
		ae.Kind = ErrKindWebhookConflict
	case httpStatus == http.StatusTooManyRequests || apiCode == http.StatusTooManyRequests:
		ae.Kind = ErrKindFloodWait
		if ae.RetryAfter <= 0 {
			ae.RetryAfter = 5
		}
	case httpStatus == http.StatusForbidden || apiCode == http.StatusForbidden:
		ae.Kind = ErrKindForbidden
	case httpStatus == http.StatusNotFound || apiCode == http.StatusNotFound:
		ae.Kind = ErrKindNotFound
	case httpStatus == http.StatusBadRequest || apiCode == http.StatusBadRequest:
		ae.Kind = ErrKindBadRequest
	default:
		ae.Kind = ErrKindUpstream
	}
	return ae
}

// GetMe returns basic information about the bot.
func (c *Client) GetMe(ctx context.Context) (*User, error) {
	var u User
	if err := c.callJSON(ctx, "getMe", nil, &u, false); err != nil {
		return nil, err
	}
	return &u, nil
}

// GetMyCommands returns the current list of bot commands.
func (c *Client) GetMyCommands(ctx context.Context) ([]BotCommand, error) {
	var cmds []BotCommand
	if err := c.callJSON(ctx, "getMyCommands", map[string]any{}, &cmds, false); err != nil {
		return nil, err
	}
	return cmds, nil
}

// GetUpdates long-polls incoming updates, always supplying SPEC P8 allowed_updates when omitted.
func (c *Client) GetUpdates(ctx context.Context, req GetUpdatesRequest) ([]Update, error) {
	if len(req.AllowedUpdates) == 0 {
		req.AllowedUpdates = append([]string(nil), DefaultAllowedUpdates...)
	}
	if req.Limit <= 0 {
		req.Limit = 100
	}
	// Bound long-poll HTTP calls with headroom so dead TCP connections cannot hang indefinitely.
	pollCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		wait := time.Duration(req.Timeout+30) * time.Second
		if wait < 35*time.Second {
			wait = 35 * time.Second
		}
		pollCtx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	var updates []Update
	if err := c.callJSON(pollCtx, "getUpdates", req, &updates, true); err != nil {
		return nil, err
	}
	return updates, nil
}

// GetWebhookInfo retrieves current webhook status.
func (c *Client) GetWebhookInfo(ctx context.Context) (*WebhookInfo, error) {
	var info WebhookInfo
	if err := c.callJSON(ctx, "getWebhookInfo", nil, &info, false); err != nil {
		return nil, err
	}
	return &info, nil
}

// DeleteWebhook removes webhook integration so getUpdates long polling can run.
func (c *Client) DeleteWebhook(ctx context.Context, dropPendingUpdates bool) error {
	var ok bool
	return c.callJSON(ctx, "deleteWebhook", map[string]any{
		"drop_pending_updates": dropPendingUpdates,
	}, &ok, false)
}

// GetFile retrieves basic file info and file_path for downloading.
func (c *Client) GetFile(ctx context.Context, fileID string) (*File, error) {
	if strings.TrimSpace(fileID) == "" {
		return nil, &APIError{
			Kind:        ErrKindInvalidArgument,
			Method:      "getFile",
			Description: "file_id is required",
		}
	}
	var f File
	if err := c.callJSON(ctx, "getFile", map[string]any{"file_id": fileID}, &f, false); err != nil {
		return nil, err
	}
	if c.enforceLimits && f.FileSize > MaxDownloadBytes {
		return &f, &APIError{
			Kind:        ErrKindTooLarge,
			Method:      "getFile",
			Description: fmt.Sprintf("file size %d exceeds Bot API HTTPS 20 MiB download limit", f.FileSize),
		}
	}
	return &f, nil
}

// DownloadFile downloads a file by file_path returned from GetFile, enforcing the 20 MiB Bot API cap.
func (c *Client) DownloadFile(ctx context.Context, filePath string) (io.ReadCloser, int64, string, error) {
	if strings.TrimSpace(filePath) == "" {
		return nil, 0, "", &APIError{
			Kind:        ErrKindInvalidArgument,
			Method:      "downloadFile",
			Description: "file_path is required",
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.fileURL(filePath), nil)
	if err != nil {
		return nil, 0, "", &APIError{
			Kind:        ErrKindInvalidArgument,
			Method:      "downloadFile",
			Description: "build download request failed",
			Err:         SanitizeError(err, c.token),
		}
	}
	resp, err := c.Do(req, true)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Method == "" {
			ae.Method = "downloadFile"
		}
		return nil, 0, "", err
	}
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, 0, "", c.classifyHTTPError("downloadFile", resp.StatusCode, resp.StatusCode, string(body), nil)
	}
	if c.enforceLimits && resp.ContentLength > MaxDownloadBytes {
		_ = resp.Body.Close()
		return nil, 0, "", &APIError{
			Kind:        ErrKindTooLarge,
			Method:      "downloadFile",
			HTTPStatus:  resp.StatusCode,
			Description: fmt.Sprintf("file content-length %d exceeds Bot API HTTPS 20 MiB download limit", resp.ContentLength),
		}
	}
	contentType := resp.Header.Get("Content-Type")
	if c.enforceLimits {
		return &cappedReadCloser{
			rc:    resp.Body,
			limit: MaxDownloadBytes,
		}, resp.ContentLength, contentType, nil
	}
	return resp.Body, resp.ContentLength, contentType, nil
}

type cappedReadCloser struct {
	rc    io.ReadCloser
	read  int64
	limit int64
}

func (c *cappedReadCloser) Read(p []byte) (int, error) {
	n, err := c.rc.Read(p)
	c.read += int64(n)
	if c.read > c.limit {
		return 0, &APIError{
			Kind:        ErrKindTooLarge,
			Method:      "downloadFile",
			Description: fmt.Sprintf("downloaded stream exceeded Bot API HTTPS %d-byte limit", c.limit),
		}
	}
	return n, err
}

func (c *cappedReadCloser) Close() error {
	return c.rc.Close()
}

// SendMessage sends a text message.
func (c *Client) SendMessage(ctx context.Context, req SendMessageRequest) (*Message, error) {
	var msg Message
	if err := c.callJSON(ctx, "sendMessage", req, &msg, false); err != nil {
		return nil, err
	}
	return &msg, nil
}

// SendPhoto sends a photo (<= 10 MiB on official Bot API).
func (c *Client) SendPhoto(ctx context.Context, req SendMediaRequest) (*Message, error) {
	return c.sendSingleMedia(ctx, "sendPhoto", "photo", MaxPhotoUploadBytes, req)
}

// SendVideo sends a video (<= 50 MiB on official Bot API).
func (c *Client) SendVideo(ctx context.Context, req SendMediaRequest) (*Message, error) {
	return c.sendSingleMedia(ctx, "sendVideo", "video", MaxMediaUploadBytes, req)
}

// SendVoice sends a voice message (<= 50 MiB on official Bot API).
func (c *Client) SendVoice(ctx context.Context, req SendMediaRequest) (*Message, error) {
	return c.sendSingleMedia(ctx, "sendVoice", "voice", MaxMediaUploadBytes, req)
}

// SendAudio sends an audio file (<= 50 MiB on official Bot API).
func (c *Client) SendAudio(ctx context.Context, req SendMediaRequest) (*Message, error) {
	return c.sendSingleMedia(ctx, "sendAudio", "audio", MaxMediaUploadBytes, req)
}

// SendDocument sends a general file (<= 50 MiB on official Bot API).
func (c *Client) SendDocument(ctx context.Context, req SendMediaRequest) (*Message, error) {
	return c.sendSingleMedia(ctx, "sendDocument", "document", MaxMediaUploadBytes, req)
}

func (c *Client) sendSingleMedia(ctx context.Context, method, field string, maxBytes int64, req SendMediaRequest) (*Message, error) {
	if req.File.Reader == nil && strings.TrimSpace(req.File.FileRef) == "" {
		return nil, &APIError{
			Kind:        ErrKindInvalidArgument,
			Method:      method,
			Description: "media file content or file reference is required",
		}
	}
	if c.enforceLimits && req.File.Size > maxBytes {
		return nil, &APIError{
			Kind:        ErrKindTooLarge,
			Method:      method,
			Description: fmt.Sprintf("media size %d exceeds %s limit of %d bytes", req.File.Size, method, maxBytes),
		}
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("chat_id", strconv.FormatInt(req.ChatID, 10))
	if req.MessageThreadID > 0 {
		_ = mw.WriteField("message_thread_id", strconv.FormatInt(req.MessageThreadID, 10))
	}
	if req.Caption != "" {
		_ = mw.WriteField("caption", req.Caption)
	}
	if req.ParseMode != "" {
		_ = mw.WriteField("parse_mode", req.ParseMode)
	}
	if req.ReplyParameters != nil {
		rawReply, err := json.Marshal(req.ReplyParameters)
		if err != nil {
			return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "marshal reply_parameters failed", Err: err}
		}
		_ = mw.WriteField("reply_parameters", string(rawReply))
	}

	if req.File.Reader != nil {
		data, err := readUploadCapped(req.File.Reader, maxBytes, c.enforceLimits, method)
		if err != nil {
			return nil, err
		}
		fileName := req.File.FileName
		if fileName == "" {
			fileName = field
		}
		part, err := mw.CreateFormFile(field, fileName)
		if err != nil {
			return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "create multipart file field failed", Err: err}
		}
		if _, err := part.Write(data); err != nil {
			return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "write multipart file field failed", Err: err}
		}
	} else {
		_ = mw.WriteField(field, req.File.FileRef)
	}

	if err := mw.Close(); err != nil {
		return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "finalize multipart payload failed", Err: err}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.methodURL(method), bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "build request failed", Err: SanitizeError(err, c.token)}
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.Do(httpReq, false)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Method == "" {
			ae.Method = method
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	var msg Message
	if err := c.decodeAPIResponse(method, resp, &msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// SendMediaGroup sends an album of 2..10 photos/videos/audio/documents (R6: >10 returns invalid_argument, never slices).
func (c *Client) SendMediaGroup(ctx context.Context, req SendMediaGroupRequest) ([]Message, error) {
	const method = "sendMediaGroup"
	if len(req.Media) < MinMediaGroupItems || len(req.Media) > MaxMediaGroupItems {
		return nil, &APIError{
			Kind:        ErrKindInvalidArgument,
			Method:      method,
			Description: fmt.Sprintf("sendMediaGroup requires %d..%d items, got %d", MinMediaGroupItems, MaxMediaGroupItems, len(req.Media)),
		}
	}

	type inputMedia struct {
		Type      string `json:"type"`
		Media     string `json:"media"`
		Caption   string `json:"caption,omitempty"`
		ParseMode string `json:"parse_mode,omitempty"`
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("chat_id", strconv.FormatInt(req.ChatID, 10))
	if req.MessageThreadID > 0 {
		_ = mw.WriteField("message_thread_id", strconv.FormatInt(req.MessageThreadID, 10))
	}
	if req.ReplyParameters != nil {
		rawReply, err := json.Marshal(req.ReplyParameters)
		if err != nil {
			return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "marshal reply_parameters failed", Err: err}
		}
		_ = mw.WriteField("reply_parameters", string(rawReply))
	}

	mediaItems := make([]inputMedia, 0, len(req.Media))
	for i, item := range req.Media {
		maxBytes := MaxMediaUploadBytes
		if item.Type == "photo" {
			maxBytes = MaxPhotoUploadBytes
		}
		if c.enforceLimits && item.File.Size > maxBytes {
			return nil, &APIError{
				Kind:        ErrKindTooLarge,
				Method:      method,
				Description: fmt.Sprintf("album item %d size %d exceeds limit %d", i, item.File.Size, maxBytes),
			}
		}
		mediaRef := item.File.FileRef
		if item.File.Reader != nil {
			attachName := fmt.Sprintf("file%d", i)
			data, err := readUploadCapped(item.File.Reader, maxBytes, c.enforceLimits, method)
			if err != nil {
				return nil, err
			}
			fileName := item.File.FileName
			if fileName == "" {
				fileName = attachName
			}
			part, err := mw.CreateFormFile(attachName, fileName)
			if err != nil {
				return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "create multipart album file failed", Err: err}
			}
			if _, err := part.Write(data); err != nil {
				return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "write multipart album file failed", Err: err}
			}
			mediaRef = "attach://" + attachName
		}
		if mediaRef == "" {
			return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: fmt.Sprintf("album item %d has neither file content nor reference", i)}
		}
		mediaItems = append(mediaItems, inputMedia{
			Type:      item.Type,
			Media:     mediaRef,
			Caption:   item.Caption,
			ParseMode: item.ParseMode,
		})
	}

	rawMedia, err := json.Marshal(mediaItems)
	if err != nil {
		return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "marshal media array failed", Err: err}
	}
	_ = mw.WriteField("media", string(rawMedia))

	if err := mw.Close(); err != nil {
		return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "finalize multipart album failed", Err: err}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.methodURL(method), bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, &APIError{Kind: ErrKindInvalidArgument, Method: method, Description: "build request failed", Err: SanitizeError(err, c.token)}
	}
	httpReq.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.Do(httpReq, false)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Method == "" {
			ae.Method = method
		}
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	var msgs []Message
	if err := c.decodeAPIResponse(method, resp, &msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

func readUploadCapped(r io.Reader, maxBytes int64, enforce bool, method string) ([]byte, error) {
	if !enforce {
		return io.ReadAll(r)
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, &APIError{Kind: ErrKindUpstream, Method: method, Description: "read upload stream failed", Err: err}
	}
	if int64(len(data)) > maxBytes {
		return nil, &APIError{
			Kind:        ErrKindTooLarge,
			Method:      method,
			Description: fmt.Sprintf("upload payload exceeds %s limit of %d bytes", method, maxBytes),
		}
	}
	return data, nil
}

// EditMessageText edits text and game messages.
func (c *Client) EditMessageText(ctx context.Context, req EditMessageTextRequest) (*Message, error) {
	var msg Message
	if err := c.callJSON(ctx, "editMessageText", req, &msg, false); err != nil {
		return nil, err
	}
	return &msg, nil
}

// EditMessageCaption edits captions of messages.
func (c *Client) EditMessageCaption(ctx context.Context, req EditMessageCaptionRequest) (*Message, error) {
	var msg Message
	if err := c.callJSON(ctx, "editMessageCaption", req, &msg, false); err != nil {
		return nil, err
	}
	return &msg, nil
}

// DeleteMessage deletes a single message.
func (c *Client) DeleteMessage(ctx context.Context, chatID, messageID int64) error {
	var ok bool
	return c.callJSON(ctx, "deleteMessage", map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}, &ok, false)
}

// DeleteMessages deletes multiple messages in one chat (1..100).
func (c *Client) DeleteMessages(ctx context.Context, chatID int64, messageIDs []int64) error {
	if len(messageIDs) == 0 {
		return nil
	}
	if len(messageIDs) == 1 {
		return c.DeleteMessage(ctx, chatID, messageIDs[0])
	}
	var ok bool
	return c.callJSON(ctx, "deleteMessages", map[string]any{
		"chat_id":     chatID,
		"message_ids": messageIDs,
	}, &ok, false)
}

// SetMessageReaction changes the chosen reactions on a message.
func (c *Client) SetMessageReaction(ctx context.Context, req SetMessageReactionRequest) error {
	var ok bool
	return c.callJSON(ctx, "setMessageReaction", req, &ok, false)
}

// AnswerCallbackQuery sends answers to callback queries sent from inline keyboards.
func (c *Client) AnswerCallbackQuery(ctx context.Context, req AnswerCallbackQueryRequest) error {
	var ok bool
	return c.callJSON(ctx, "answerCallbackQuery", req, &ok, false)
}

// GetChat gets up-to-date information about a chat.
func (c *Client) GetChat(ctx context.Context, chatID int64) (*ChatFullInfo, error) {
	var info ChatFullInfo
	if err := c.callJSON(ctx, "getChat", map[string]any{"chat_id": chatID}, &info, false); err != nil {
		return nil, err
	}
	return &info, nil
}

// GetChatMemberCount gets the number of members in a chat.
func (c *Client) GetChatMemberCount(ctx context.Context, chatID int64) (int, error) {
	var count int
	if err := c.callJSON(ctx, "getChatMemberCount", map[string]any{"chat_id": chatID}, &count, false); err != nil {
		return 0, err
	}
	return count, nil
}

// GetChatAdministrators gets the list of administrators in a group, supergroup, or channel.
func (c *Client) GetChatAdministrators(ctx context.Context, chatID int64) ([]ChatMember, error) {
	var members []ChatMember
	if err := c.callJSON(ctx, "getChatAdministrators", map[string]any{"chat_id": chatID}, &members, false); err != nil {
		return nil, err
	}
	return members, nil
}

// ForwardMessage forwards a message of any kind to a target chat (and optional forum topic thread).
func (c *Client) ForwardMessage(ctx context.Context, req ForwardMessageRequest) (*Message, error) {
	var msg Message
	if err := c.callJSON(ctx, "forwardMessage", req, &msg, false); err != nil {
		return nil, err
	}
	return &msg, nil
}

// PinChatMessage adds a message to the list of pinned messages in a chat.
func (c *Client) PinChatMessage(ctx context.Context, chatID, messageID int64, disableNotification bool) error {
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	}
	if disableNotification {
		payload["disable_notification"] = true
	}
	var ok bool
	return c.callJSON(ctx, "pinChatMessage", payload, &ok, false)
}

// UnpinChatMessage removes a message from the list of pinned messages in a chat.
// When messageID <= 0, Telegram unpins the most recent pinned message.
func (c *Client) UnpinChatMessage(ctx context.Context, chatID, messageID int64) error {
	payload := map[string]any{
		"chat_id": chatID,
	}
	if messageID > 0 {
		payload["message_id"] = messageID
	}
	var ok bool
	return c.callJSON(ctx, "unpinChatMessage", payload, &ok, false)
}

// LeaveChat leaves a group, supergroup, or channel via Telegram Bot API leaveChat.
func (c *Client) LeaveChat(ctx context.Context, chatID int64) error {
	var ok bool
	return c.callJSON(ctx, "leaveChat", map[string]any{"chat_id": chatID}, &ok, false)
}

// GetForumTopicIconStickers gets custom emoji stickers usable as forum topic icons.
func (c *Client) GetForumTopicIconStickers(ctx context.Context) ([]Sticker, error) {
	var stickers []Sticker
	if err := c.callJSON(ctx, "getForumTopicIconStickers", nil, &stickers, false); err != nil {
		return nil, err
	}
	return stickers, nil
}

// TestProxy probes connectivity to targetBaseURL (default https://api.telegram.org) using proxyCfg.
// Returns latency in milliseconds when reachable.
func TestProxy(ctx context.Context, proxyCfg config.ProxyConfig, targetBaseURL string) (latencyMS int64, err error) {
	if strings.TrimSpace(targetBaseURL) == "" {
		targetBaseURL = DefaultBaseURL
	}
	tr, err := BuildTransport(proxyCfg)
	if err != nil {
		return 0, err
	}
	defer tr.CloseIdleConnections()

	client := &http.Client{
		Transport: tr,
		Timeout:   10 * time.Second,
		// Do not follow redirects during connectivity probe: real https://api.telegram.org/
		// responds with 302 -> https://core.telegram.org/bots, which already proves reachability
		// without ever leaving the target origin (SSRF-safe).
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimRight(targetBaseURL, "/")+"/", nil)
	if err != nil {
		return 0, &APIError{Kind: ErrKindInvalidArgument, Description: "invalid probe URL", Err: err}
	}
	start := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(start).Milliseconds()
	if err != nil {
		return 0, &APIError{
			Kind:        ErrKindProxyError,
			Description: err.Error(),
			Err:         err,
		}
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusProxyAuthRequired || resp.StatusCode >= 500 {
		return 0, &APIError{
			Kind:        ErrKindProxyError,
			HTTPStatus:  resp.StatusCode,
			Description: fmt.Sprintf("proxy probe returned HTTP %d", resp.StatusCode),
		}
	}
	return elapsed, nil
}
