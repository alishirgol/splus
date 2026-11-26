package splus

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"math/rand"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	DefaultBaseURL        = "https://api.splus.ir"
	MaxDownloadSize int64 = 20 << 20
	MaxMessageLength      = 4096
)

var WebhookPorts = []int{443, 80, 88, 8443}

var ErrTimeout = errors.New("timed out waiting for reply")

type Error struct {
	Message    string
	Code       int
	Response   any
	RetryAfter time.Duration
}

func (e *Error) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("[%d] %s", e.Code, e.Message)
	}
	return e.Message
}

func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

func IsRateLimited(err error) bool {
	e := asError(err)
	return e != nil && e.Code == http.StatusTooManyRequests
}

func IsForbidden(err error) bool {
	e := asError(err)
	return e != nil && e.Code == http.StatusForbidden
}

func IsNotModified(err error) bool {
	e := asError(err)
	return e != nil && e.Code == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(e.Message), "not modified")
}

type Bot struct {
	Token           string
	BaseURL         string
	HTTPClient      *http.Client
	Retries         int
	Logger          *log.Logger
	AutoAnswer      bool
	Timeout         time.Duration
	Workers         int
	QueueSize       int
	ShutdownTimeout time.Duration
	Debug           bool

	mu       sync.RWMutex
	offset   int64
	running  bool
	stop     context.CancelFunc
	answered map[string]struct{}
	me       *User
	waiters  map[string]chan Message

	messageHandlers []messageHandler
	commands        map[string]func(Message)
	callbacks       []func(CallbackQuery)
	updates         []func(Update)

	middleware []Middleware
	routes     []route
	onError    func(*Ctx, error)

	global  *spacer
	perChat time.Duration
	chatMu  sync.Mutex
	chatSp  map[string]*spacer
}

type MessageFilter struct {
	New    bool
	Edited bool
}

type messageHandler struct {
	filter  MessageFilter
	handler func(Message)
}

type Options struct {
	BaseURL         string
	Timeout         time.Duration
	Retries         int
	AutoAnswer      bool
	HTTPClient      *http.Client
	Logger          *log.Logger
	Workers         int
	QueueSize       int
	MinChatInterval time.Duration
	GlobalRate      int
	ShutdownTimeout time.Duration
	Debug           bool
}

func New(token string) *Bot {
	return NewWithOptions(token, Options{AutoAnswer: true, Retries: 2})
}

func NewWithOptions(token string, opts Options) *Bot {
	base := opts.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	base = strings.TrimRight(base, "/")

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}

	client := opts.HTTPClient
	if client == nil {

		client = &http.Client{}
	}

	retries := opts.Retries
	if retries < 0 {
		retries = 0
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = 8
	}

	queue := opts.QueueSize
	if queue <= 0 {
		queue = 64
	}

	shutdown := opts.ShutdownTimeout
	if shutdown <= 0 {
		shutdown = 10 * time.Second
	}

	b := &Bot{
		Token:           token,
		BaseURL:         base,
		HTTPClient:      client,
		Retries:         retries,
		Logger:          opts.Logger,
		AutoAnswer:      opts.AutoAnswer,
		Timeout:         timeout,
		Workers:         workers,
		QueueSize:       queue,
		ShutdownTimeout: shutdown,
		Debug:           opts.Debug,
		answered:        make(map[string]struct{}),
		waiters:         make(map[string]chan Message),
		commands:        make(map[string]func(Message)),
		perChat:         opts.MinChatInterval,
		chatSp:          make(map[string]*spacer),
	}

	if opts.GlobalRate > 0 {
		b.global = &spacer{interval: time.Second / time.Duration(opts.GlobalRate)}
	}

	return b
}

func (b *Bot) logf(format string, args ...any) {
	if b.Logger != nil {
		b.Logger.Printf(format, args...)
	}
}

func (b *Bot) debugf(format string, args ...any) {
	if b.Debug {
		b.logf(format, args...)
	}
}

func (b *Bot) redact(s string) string {
	if b.Token == "" {
		return s
	}
	return strings.ReplaceAll(s, b.Token, "<token>")
}

func (b *Bot) endpoint(method string) string {
	return b.BaseURL + "/bot" + b.Token + "/" + method
}

type spacer struct {
	mu       sync.Mutex
	next     time.Time
	interval time.Duration
}

func (s *spacer) wait(ctx context.Context) error {
	s.mu.Lock()
	now := time.Now()
	at := s.next
	if at.Before(now) {
		at = now
	}
	s.next = at.Add(s.interval)
	s.mu.Unlock()

	return sleepCtx(ctx, time.Until(at))
}

func (s *spacer) idle(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next.Before(now.Add(-time.Minute))
}

func (b *Bot) chatSpacer(key string) *spacer {
	b.chatMu.Lock()
	defer b.chatMu.Unlock()

	if len(b.chatSp) > 4096 {
		now := time.Now()
		for k, s := range b.chatSp {
			if s.idle(now) {
				delete(b.chatSp, k)
			}
		}
	}

	s := b.chatSp[key]
	if s == nil {
		s = &spacer{interval: b.perChat}
		b.chatSp[key] = s
	}
	return s
}

func (b *Bot) throttle(ctx context.Context, method string, params map[string]any) error {
	if b.global == nil && b.perChat <= 0 {
		return nil
	}

	m := strings.ToLower(method)
	if m == "sendchataction" {
		return nil
	}
	if !(strings.HasPrefix(m, "send") || strings.HasPrefix(m, "edit") ||
		strings.HasPrefix(m, "copy") || strings.HasPrefix(m, "forward")) {
		return nil
	}

	if b.global != nil {
		if err := b.global.wait(ctx); err != nil {
			return err
		}
	}

	if b.perChat > 0 {
		if id, ok := params["chat_id"]; ok {
			return b.chatSpacer(idString(id)).wait(ctx)
		}
	}

	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func backoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << min(attempt, 6)
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d + time.Duration(rand.Int63n(int64(d/2)+1))
}

func (b *Bot) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	return b.call(ctx, method, params, nil, 0)
}

func (b *Bot) CallInto(ctx context.Context, method string, params map[string]any, out any) error {
	raw, err := b.Call(ctx, method, params)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	return decodeJSON(raw, out)
}

func (b *Bot) call(
	ctx context.Context,
	method string,
	params map[string]any,
	files map[string]File,
	extra time.Duration,
) (json.RawMessage, error) {
	params = cleanParams(params)

	if err := b.throttle(ctx, method, params); err != nil {
		return nil, err
	}

	var (
		payload     []byte
		contentType = "application/json"
		err         error
	)

	if len(files) > 0 {
		payload, contentType, err = buildMultipart(params, files)
		if err != nil {
			return nil, err
		}
		extra += time.Duration(len(payload)/(256<<10)) * time.Second
	} else {
		payload, err = json.Marshal(params)
		if err != nil {
			return nil, err
		}
	}

	for attempt := 0; ; attempt++ {
		status, raw, err := b.roundTrip(ctx, method, payload, contentType, extra)

		var (
			final   error
			retryIn time.Duration
		)

		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			final = &Error{Message: "network error: " + b.redact(err.Error())}
			if !isTransient(err) {
				return nil, final
			}
			retryIn = backoff(attempt)
		} else {
			result, apiErr := parseResponse(status, raw)
			if apiErr == nil {
				return result, nil
			}
			final = apiErr

			switch {
			case apiErr.Code == http.StatusTooManyRequests && apiErr.RetryAfter > 0:
				retryIn = apiErr.RetryAfter + 500*time.Millisecond
			case apiErr.Code >= 500:
				retryIn = backoff(attempt)
			default:
				return nil, apiErr
			}
		}

		if attempt >= b.Retries || retryIn > time.Minute {
			return nil, final
		}

		b.debugf("%s failed (%v), retrying in %s", method, final, retryIn.Round(time.Millisecond))

		if err := sleepCtx(ctx, retryIn); err != nil {
			return nil, err
		}
	}
}

func (b *Bot) roundTrip(
	ctx context.Context,
	method string,
	payload []byte,
	contentType string,
	extra time.Duration,
) (int, []byte, error) {
	if b.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.Timeout+extra)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint(method), bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", contentType)

	start := time.Now()

	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))

	b.debugf("%s -> HTTP %d (%s)", method, resp.StatusCode, time.Since(start).Round(time.Millisecond))

	return resp.StatusCode, raw, err
}

func parseResponse(status int, raw []byte) (json.RawMessage, *Error) {
	var payload struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
		Code        int             `json:"error_code"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}

	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, &Error{
			Message: fmt.Sprintf("invalid response (HTTP %d): %s", status, truncate(string(raw), 200)),
			Code:    status,
		}
	}

	if payload.OK {
		return payload.Result, nil
	}

	code := payload.Code
	if code == 0 {
		code = status
	}

	return nil, &Error{
		Message:    payload.Description,
		Code:       code,
		Response:   json.RawMessage(raw),
		RetryAfter: time.Duration(payload.Parameters.RetryAfter) * time.Second,
	}
}

func isTransient(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "connection reset") ||
		strings.Contains(msg, "connection refused") ||
		strings.Contains(msg, "broken pipe")
}

func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Func, reflect.Chan:
		return rv.IsNil()
	}
	return false
}

func cleanParams(params map[string]any) map[string]any {
	out := make(map[string]any, len(params))
	for k, v := range params {
		if !isNil(v) {
			out[k] = v
		}
	}
	return out
}

func formValue(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case json.Number:
		return v.String(), nil
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	}

	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct, reflect.Ptr, reflect.Interface:
		data, err := json.Marshal(value)
		return string(data), err
	}

	return fmt.Sprint(value), nil
}

func buildMultipart(params map[string]any, files map[string]File) ([]byte, string, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	for key, value := range params {
		fieldValue, err := formValue(value)
		if err != nil {
			return nil, "", err
		}
		if err := writer.WriteField(key, fieldValue); err != nil {
			return nil, "", err
		}
	}

	for field, file := range files {
		if err := addFile(writer, field, file); err != nil {
			return nil, "", err
		}
	}

	if err := writer.Close(); err != nil {
		return nil, "", err
	}

	return buf.Bytes(), writer.FormDataContentType(), nil
}

func addFile(writer *multipart.Writer, field string, file File) error {
	var reader io.Reader
	name := file.Name

	switch value := file.Source.(type) {
	case string:
		if name == "" {
			name = filepath.Base(value)
		}
		f, err := os.Open(value)
		if err != nil {
			return err
		}
		defer f.Close()
		reader = f

	case []byte:
		reader = bytes.NewReader(value)

	case io.Reader:
		if f, ok := value.(*os.File); ok && name == "" {
			name = filepath.Base(f.Name())
		}
		reader = value

	default:
		return fmt.Errorf("unsupported file source for %q", field)
	}

	if name == "" {
		name = field
	}

	part, err := writer.CreateFormFile(field, name)
	if err != nil {
		return err
	}

	_, err = io.Copy(part, reader)
	return err
}

type fileKind int

const (
	fileAuto   fileKind = iota
	filePath
	fileRemote
)

type File struct {
	Name   string
	Source any
	kind   fileKind
}

func FromPath(path string) File { return File{Source: path, kind: filePath} }

func FromURL(u string) File { return File{Source: u, kind: fileRemote} }

func FromID(fileID string) File { return File{Source: fileID, kind: fileRemote} }

func FromBytes(name string, data []byte) File { return File{Name: name, Source: data} }

func FromReader(name string, r io.Reader) File { return File{Name: name, Source: r} }

func fileIsPath(path string) bool {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

type FileInfo struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileName     string `json:"file_name"`
	MimeType     string `json:"mime_type"`
	FileSize     int64  `json:"file_size"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
	Duration     int    `json:"duration"`
	Title        string `json:"title"`
	Performer    string `json:"performer"`
}

type Contact struct {
	PhoneNumber string `json:"phone_number"`
	FirstName   string `json:"first_name"`
	LastName    string `json:"last_name"`
	UserID      any    `json:"user_id"`
}

type Location struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

type MessageEntity struct {
	Type   string `json:"type"`
	Offset int    `json:"offset"`
	Length int    `json:"length"`
	URL    string `json:"url"`
	User   *User  `json:"user"`
}

type Message struct {
	MessageID       int64           `json:"message_id"`
	Date            int64           `json:"date"`
	Text            string          `json:"text"`
	Caption         string          `json:"caption"`
	Chat            Chat            `json:"chat"`
	From            User            `json:"from"`
	ReplyTo         *Message        `json:"reply_to_message"`
	Entities        []MessageEntity `json:"entities"`
	CaptionEntities []MessageEntity `json:"caption_entities"`
	MediaGroupID    string          `json:"media_group_id"`

	Photo     []FileInfo `json:"photo"`
	Document  *FileInfo  `json:"document"`
	Audio     *FileInfo  `json:"audio"`
	Video     *FileInfo  `json:"video"`
	Voice     *FileInfo  `json:"voice"`
	Animation *FileInfo  `json:"animation"`
	VideoNote *FileInfo  `json:"video_note"`
	Sticker   *FileInfo  `json:"sticker"`
	Contact   *Contact   `json:"contact"`
	Location  *Location  `json:"location"`

	Raw map[string]any `json:"-"`
}

type Chat struct {
	ID        any    `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

type User struct {
	ID           any    `json:"id"`
	IsBot        bool   `json:"is_bot"`
	FirstName    string `json:"first_name"`
	LastName     string `json:"last_name"`
	Username     string `json:"username"`
	LanguageCode string `json:"language_code"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	EditedMessage *Message       `json:"edited_message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
	Raw           map[string]any `json:"-"`
}

func (u *Update) UnmarshalJSON(data []byte) error {
	type plain Update
	var p plain
	if err := decodeJSON(data, &p); err != nil {
		return err
	}
	*u = Update(p)

	var raw map[string]any
	if err := decodeJSON(data, &raw); err == nil {
		u.Raw = raw
		if u.Message != nil {
			if m, ok := raw["message"].(map[string]any); ok {
				u.Message.Raw = m
			}
		}
		if u.EditedMessage != nil {
			if m, ok := raw["edited_message"].(map[string]any); ok {
				u.EditedMessage.Raw = m
			}
		}
	}
	return nil
}

func decodeJSON(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode(v)
}

func decode[T any](raw json.RawMessage, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	var v T
	if err := decodeJSON(raw, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

func decodeMaybeMessage(raw json.RawMessage) (*Message, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "true" || s == "null" {
		return nil, nil
	}
	return decode[Message](raw, nil)
}

func idString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(t)
	}
}

func Ptr[T any](v T) *T { return &v }

func (c Chat) IDString() string { return idString(c.ID) }
func (c Chat) IsPrivate() bool  { return c.Type == "private" }
func (c Chat) IsGroup() bool    { return c.Type == "group" || c.Type == "supergroup" }

func (u User) IDString() string { return idString(u.ID) }

func (u User) FullName() string {
	return strings.TrimSpace(u.FirstName + " " + u.LastName)
}

func (q CallbackQuery) ChatID() any {
	if q.Message != nil {
		return q.Message.Chat.ID
	}
	return q.From.ID
}

func (m Message) Content() string {
	if m.Text != "" {
		return m.Text
	}
	return m.Caption
}

func (m Message) Time() time.Time { return time.Unix(m.Date, 0) }

func (m Message) ChatID() any { return m.Chat.ID }
func (m Message) UserID() any { return m.From.ID }

func (m Message) IsCommand() bool {
	_, _, ok := parseCommand(m.Text, "")
	return ok
}

func (m Message) Command() string {
	cmd, _, _ := parseCommand(m.Text, "")
	return cmd
}

func (m Message) Args() []string {
	_, args, _ := parseCommand(m.Text, "")
	return args
}

func (m Message) mediaInfo() (string, *FileInfo) {
	if len(m.Photo) > 0 {
		best := m.Photo[0]
		for _, p := range m.Photo[1:] {
			if p.FileSize > best.FileSize ||
				(p.FileSize == best.FileSize && p.Width*p.Height > best.Width*best.Height) {
				best = p
			}
		}
		return "photo", &best
	}

	switch {
	case m.Document != nil:
		return "document", m.Document
	case m.Video != nil:
		return "video", m.Video
	case m.Audio != nil:
		return "audio", m.Audio
	case m.Voice != nil:
		return "voice", m.Voice
	case m.Animation != nil:
		return "animation", m.Animation
	case m.VideoNote != nil:
		return "video_note", m.VideoNote
	case m.Sticker != nil:
		return "sticker", m.Sticker
	}

	return "", nil
}

func (m Message) MediaType() string {
	kind, _ := m.mediaInfo()
	return kind
}

func (m Message) FileID() string {
	_, info := m.mediaInfo()
	if info == nil {
		return ""
	}
	return info.FileID
}

func parseCommand(text, botUsername string) (cmd string, args []string, ok bool) {
	if !strings.HasPrefix(text, "/") {
		return "", nil, false
	}

	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", nil, false
	}

	name, target, hasAt := strings.Cut(strings.TrimPrefix(fields[0], "/"), "@")
	if name == "" {
		return "", nil, false
	}

	if hasAt && botUsername != "" && !strings.EqualFold(target, botUsername) {
		return "", nil, false
	}

	return strings.ToLower(name), fields[1:], true
}

func (b *Bot) OnMessage(handler func(Message)) {
	b.OnMessageFiltered(MessageFilter{New: true}, handler)
}

func (b *Bot) OnEditedMessage(handler func(Message)) {
	b.OnMessageFiltered(MessageFilter{Edited: true}, handler)
}

func (b *Bot) OnAnyMessage(handler func(Message)) {
	b.OnMessageFiltered(MessageFilter{New: true, Edited: true}, handler)
}

func (b *Bot) OnMessageFiltered(filter MessageFilter, handler func(Message)) {
	if handler == nil || (!filter.New && !filter.Edited) {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.messageHandlers = append(b.messageHandlers, messageHandler{filter: filter, handler: handler})
}

func (b *Bot) OnCommand(command string, handler func(Message)) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.commands[strings.ToLower(strings.TrimLeft(command, "/"))] = handler
}

func (b *Bot) OnCallback(handler func(CallbackQuery)) {
	if handler == nil {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.callbacks = append(b.callbacks, handler)
}

func (b *Bot) OnUpdate(handler func(Update)) {
	if handler == nil {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.updates = append(b.updates, handler)
}

type HandlerFunc func(*Ctx) error

type Middleware func(HandlerFunc) HandlerFunc

type routeKind int

const (
	routeCommand routeKind = iota
	routeText
	routeHears
	routeMedia
	routeAction
	routeEdited
)

type route struct {
	kind    routeKind
	name    string
	re      *regexp.Regexp
	handler HandlerFunc
}

func (b *Bot) addRoute(r route) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.routes = append(b.routes, r)
}

func (b *Bot) Use(mw ...Middleware) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.middleware = append(b.middleware, mw...)
}

func (b *Bot) OnError(fn func(*Ctx, error)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onError = fn
}

func (b *Bot) Cmd(name string, h HandlerFunc) {
	b.addRoute(route{kind: routeCommand, name: strings.ToLower(strings.TrimLeft(name, "/")), handler: h})
}

func (b *Bot) Text(h HandlerFunc) { b.addRoute(route{kind: routeText, handler: h}) }

func (b *Bot) Hears(pattern string, h HandlerFunc) {
	b.addRoute(route{kind: routeHears, re: regexp.MustCompile(pattern), handler: h})
}

func (b *Bot) Media(h HandlerFunc) { b.addRoute(route{kind: routeMedia, handler: h}) }

func (b *Bot) Action(prefix string, h HandlerFunc) {
	b.addRoute(route{kind: routeAction, name: prefix, handler: h})
}

func (b *Bot) Edited(h HandlerFunc) { b.addRoute(route{kind: routeEdited, handler: h}) }

type Ctx struct {
	context.Context
	Bot      *Bot
	Update   Update
	Message  *Message
	Callback *CallbackQuery
	Edited   bool

	store map[string]any
}

var errNoMessage = errors.New("no message in this update")

func (c *Ctx) ChatID() any {
	switch {
	case c.Message != nil:
		return c.Message.Chat.ID
	case c.Callback != nil:
		return c.Callback.From.ID
	}
	return nil
}

func (c *Ctx) UserID() any { return c.Sender().ID }

func (c *Ctx) Sender() User {
	if c.Callback != nil {
		return c.Callback.From
	}
	if c.Message != nil {
		return c.Message.From
	}
	return User{}
}

func (c *Ctx) Text() string {
	if c.Message != nil {
		return c.Message.Content()
	}
	return ""
}

func (c *Ctx) Data() string {
	if c.Callback != nil {
		return c.Callback.Data
	}
	return ""
}

func (c *Ctx) Command() string {
	cmd, _, _ := parseCommand(c.Text(), c.Bot.username())
	return cmd
}

func (c *Ctx) Args() []string {
	_, args, _ := parseCommand(c.Text(), c.Bot.username())
	return args
}

func (c *Ctx) ArgString() string {
	text := strings.TrimSpace(c.Text())
	if i := strings.IndexAny(text, " \t\r\n"); i >= 0 {
		return strings.TrimSpace(text[i+1:])
	}
	return ""
}

func (c *Ctx) Set(key string, value any) {
	if c.store == nil {
		c.store = make(map[string]any)
	}
	c.store[key] = value
}

func (c *Ctx) Get(key string) any { return c.store[key] }

func (c *Ctx) Send(text string, opts ...MessageOptions) (*Message, error) {
	return c.Bot.SendText(c, c.ChatID(), text, opts...)
}

func (c *Ctx) Reply(text string, opts ...MessageOptions) (*Message, error) {
	if c.Message == nil {
		return nil, errNoMessage
	}
	return c.Bot.ReplyText(c, *c.Message, text, opts...)
}

func (c *Ctx) ReplyHTML(text string, opts ...MessageOptions) (*Message, error) {
	return c.Reply(text, append([]MessageOptions{OptHTML()}, opts...)...)
}

func (c *Ctx) SendFile(file File, caption string) (*Message, error) {
	return c.Bot.SendFile(c, c.ChatID(), file, caption, nil)
}

func (c *Ctx) Edit(text string, opts ...MessageOptions) (*Message, error) {
	if c.Message == nil {
		return nil, errNoMessage
	}
	return c.Bot.EditText(c, c.Message.Chat.ID, c.Message.MessageID, text, opts...)
}

func (c *Ctx) EditKeyboard(markup any) error {
	if c.Message == nil {
		return errNoMessage
	}
	return c.Bot.EditKeyboard(c, c.Message.Chat.ID, c.Message.MessageID, markup)
}

func (c *Ctx) Delete() error {
	if c.Message == nil {
		return errNoMessage
	}
	_, err := c.Bot.DeleteMessage(c, c.Message.Chat.ID, c.Message.MessageID)
	return err
}

func (c *Ctx) Answer(text string, alert bool) error {
	if c.Callback == nil {
		return errors.New("not a callback update")
	}
	return c.Bot.AnswerCallback(c, c.Callback.ID, text, alert)
}

func (c *Ctx) Typing() { _ = c.Bot.Typing(c, c.ChatID()) }

func (c *Ctx) Ask(prompt string, timeout time.Duration) (string, error) {
	if _, err := c.Send(prompt); err != nil {
		return "", err
	}
	msg, err := c.Bot.WaitForMessage(c, c.ChatID(), c.UserID(), timeout)
	if err != nil {
		return "", err
	}
	return msg.Content(), nil
}

func Logging() Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *Ctx) error {
			start := time.Now()
			err := next(c)
			c.Bot.logf("update=%d user=%s took=%s err=%v",
				c.Update.UpdateID, idString(c.UserID()), time.Since(start).Round(time.Millisecond), err)
			return err
		}
	}
}

func AllowUsers(ids ...string) Middleware {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return func(next HandlerFunc) HandlerFunc {
		return func(c *Ctx) error {
			if _, ok := set[idString(c.UserID())]; !ok {
				return nil
			}
			return next(c)
		}
	}
}

func OnlyPrivate() Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(c *Ctx) error {
			if c.Message == nil || !c.Message.Chat.IsPrivate() {
				return nil
			}
			return next(c)
		}
	}
}

func (b *Bot) dispatch(ctx context.Context, u Update) {
	b.mu.RLock()
	routes := b.routes
	mws := b.middleware
	onErr := b.onError
	b.mu.RUnlock()

	if len(routes) == 0 {
		return
	}

	c := &Ctx{Context: ctx, Bot: b, Update: u}

	var h HandlerFunc

	switch {
	case u.CallbackQuery != nil:
		c.Callback = u.CallbackQuery
		c.Message = u.CallbackQuery.Message
		for _, r := range routes {
			if r.kind == routeAction && strings.HasPrefix(u.CallbackQuery.Data, r.name) {
				h = r.handler
				break
			}
		}

	case u.EditedMessage != nil:
		c.Message = u.EditedMessage
		c.Edited = true
		for _, r := range routes {
			if r.kind == routeEdited {
				h = r.handler
				break
			}
		}

	case u.Message != nil:
		c.Message = u.Message
		h = b.matchMessage(routes, u.Message)
	}

	if h == nil {
		return
	}

	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}

	defer func() {
		if v := recover(); v != nil {
			err := fmt.Errorf("handler panic: %v", v)
			if onErr != nil {
				onErr(c, err)
			} else {
				b.logf("%v", err)
			}
		}
	}()

	if err := h(c); err != nil {
		if onErr != nil {
			onErr(c, err)
		} else {
			b.logf("handler error: %v", err)
		}
	}
}

func (b *Bot) matchMessage(routes []route, msg *Message) HandlerFunc {
	if cmd, _, ok := parseCommand(msg.Text, b.username()); ok {
		for _, r := range routes {
			if r.kind == routeCommand && r.name == cmd {
				return r.handler
			}
		}
	}

	content := msg.Content()

	for _, r := range routes {
		switch r.kind {
		case routeHears:
			if r.re.MatchString(content) {
				return r.handler
			}
		case routeText:
			if msg.Text != "" {
				return r.handler
			}
		case routeMedia:
			if msg.MediaType() != "" {
				return r.handler
			}
		}
	}

	return nil
}

type pool struct {
	parent context.Context
	ctx    context.Context
	cancel context.CancelFunc
	shards []chan Update
	wg     sync.WaitGroup
	bot    *Bot
}

func (b *Bot) startPool(parent context.Context) *pool {

	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))

	n := b.Workers
	if n <= 0 {
		n = 8
	}
	q := b.QueueSize
	if q <= 0 {
		q = 64
	}

	p := &pool{parent: parent, ctx: ctx, cancel: cancel, shards: make([]chan Update, n), bot: b}

	for i := range p.shards {
		ch := make(chan Update, q)
		p.shards[i] = ch

		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			for u := range ch {
				b.processUpdate(ctx, u)
			}
		}()
	}

	return p
}

func (p *pool) submit(u Update) {

	if p.bot.tryWaiter(u) {
		return
	}

	h := fnv.New32a()
	_, _ = h.Write([]byte(updateChatKey(u)))
	idx := int(h.Sum32() % uint32(len(p.shards)))

	select {
	case p.shards[idx] <- u:
	case <-p.parent.Done():
	}
}

func (p *pool) stop(timeout time.Duration) {
	for _, ch := range p.shards {
		close(ch)
	}

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
	}

	p.cancel()
}

func updateChatKey(u Update) string {
	switch {
	case u.Message != nil:
		return idString(u.Message.Chat.ID)
	case u.EditedMessage != nil:
		return idString(u.EditedMessage.Chat.ID)
	case u.CallbackQuery != nil:
		return idString(u.CallbackQuery.ChatID())
	}
	return strconv.FormatInt(u.UpdateID, 10)
}

func waitKey(chatID, userID any) string {
	return idString(chatID) + "|" + idString(userID)
}

func (b *Bot) WaitForMessage(ctx context.Context, chatID, userID any, timeout time.Duration) (Message, error) {
	key := waitKey(chatID, userID)
	ch := make(chan Message, 1)

	b.mu.Lock()
	if _, exists := b.waiters[key]; exists {
		b.mu.Unlock()
		return Message{}, errors.New("already waiting for a message from this user")
	}
	b.waiters[key] = ch
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		if b.waiters[key] == ch {
			delete(b.waiters, key)
		}
		b.mu.Unlock()
	}()

	var expired <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		expired = t.C
	}

	select {
	case m := <-ch:
		return m, nil
	case <-ctx.Done():
		return Message{}, ctx.Err()
	case <-expired:
		return Message{}, ErrTimeout
	}
}

func (b *Bot) Ask(ctx context.Context, chatID, userID any, prompt string, timeout time.Duration) (string, error) {
	if _, err := b.SendText(ctx, chatID, prompt); err != nil {
		return "", err
	}
	m, err := b.WaitForMessage(ctx, chatID, userID, timeout)
	if err != nil {
		return "", err
	}
	return m.Content(), nil
}

func (b *Bot) tryWaiter(u Update) bool {
	m := u.Message
	if m == nil || strings.HasPrefix(m.Text, "/") {
		return false
	}

	key := waitKey(m.Chat.ID, m.From.ID)

	b.mu.Lock()
	ch, ok := b.waiters[key]
	if ok {
		delete(b.waiters, key)
	}
	b.mu.Unlock()

	if !ok {
		return false
	}

	select {
	case ch <- *m:
	default:
	}
	return true
}

func (b *Bot) username() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if b.me != nil {
		return b.me.Username
	}
	return ""
}

func (b *Bot) ProcessUpdate(update Update) {
	if b.tryWaiter(update) {
		return
	}
	b.processUpdate(context.Background(), update)
}

func (b *Bot) processUpdate(ctx context.Context, update Update) {
	b.mu.RLock()
	updateHandlers := b.updates
	messageHandlers := b.messageHandlers
	callbackHandlers := b.callbacks
	b.mu.RUnlock()

	for _, handler := range updateHandlers {
		h := handler
		safeCall(b.Logger, func() { h(update) })
	}

	var msg *Message
	isEdited := false

	if update.Message != nil {
		msg = update.Message
	} else if update.EditedMessage != nil {
		msg = update.EditedMessage
		isEdited = true
	}

	if msg != nil {
		handled := false

		if !isEdited {
			if cmd, _, ok := parseCommand(msg.Text, b.username()); ok {
				b.mu.RLock()
				handler := b.commands[cmd]
				b.mu.RUnlock()

				if handler != nil {
					m := *msg
					safeCall(b.Logger, func() { handler(m) })
					handled = true
				}
			}
		}

		if !handled {
			for _, item := range messageHandlers {
				if isEdited && !item.filter.Edited {
					continue
				}
				if !isEdited && !item.filter.New {
					continue
				}

				h := item.handler
				m := *msg
				safeCall(b.Logger, func() { h(m) })
			}
		}
	}

	if cq := update.CallbackQuery; cq != nil {
		for _, handler := range callbackHandlers {
			h := handler
			q := *cq
			safeCall(b.Logger, func() { h(q) })
		}
	}

	b.dispatch(ctx, update)

	if cq := update.CallbackQuery; cq != nil {
		b.mu.RLock()
		_, answered := b.answered[cq.ID]
		b.mu.RUnlock()

		if b.AutoAnswer && !answered {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_, _ = b.AnswerCallbackQuery(actx, cq.ID, nil)
			cancel()
		}

		b.mu.Lock()
		delete(b.answered, cq.ID)
		b.mu.Unlock()
	}
}

func safeCall(logger *log.Logger, fn func()) {
	defer func() {
		if value := recover(); value != nil && logger != nil {
			logger.Printf("handler panic: %v", value)
		}
	}()

	fn()
}

func (b *Bot) GetMe(ctx context.Context) (json.RawMessage, error) {
	return b.Call(ctx, "getMe", nil)
}

func (b *Bot) Me(ctx context.Context) (*User, error) {
	b.mu.RLock()
	me := b.me
	b.mu.RUnlock()
	if me != nil {
		return me, nil
	}

	u, err := decode[User](b.GetMe(ctx))
	if err != nil {
		return nil, err
	}

	b.mu.Lock()
	b.me = u
	b.mu.Unlock()
	return u, nil
}

func (b *Bot) GetUpdates(
	ctx context.Context,
	offset int64,
	limit, timeout int,
	allowed []string,
) ([]Update, error) {
	if limit <= 0 {
		limit = 100
	}

	params := map[string]any{
		"limit":           limit,
		"timeout":         timeout,
		"allowed_updates": allowed,
	}

	if offset > 0 {
		params["offset"] = offset
	}

	raw, err := b.call(ctx, "getUpdates", params, nil, time.Duration(timeout)*time.Second)
	if err != nil {
		return nil, err
	}

	updates, err := decode[[]Update](raw, nil)
	if err != nil {
		return nil, err
	}
	return *updates, nil
}

func (b *Bot) Running() bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.running
}

func (b *Bot) Start(allowed ...string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	err := b.Run(ctx, 30, false, allowed)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (b *Bot) Run(
	ctx context.Context,
	pollTimeout int,
	dropPending bool,
	allowed []string,
) error {
	if pollTimeout <= 0 {
		pollTimeout = 30
	}

	if t := b.HTTPClient.Timeout; t > 0 && t <= time.Duration(pollTimeout)*time.Second {
		fixed := int(t.Seconds()) - 5
		if fixed < 1 {
			fixed = 1
		}
		b.logf("HTTPClient.Timeout (%s) is too short for pollTimeout=%ds; using %ds", t, pollTimeout, fixed)
		pollTimeout = fixed
	}

	b.mu.Lock()
	if b.running {
		b.mu.Unlock()
		return errors.New("bot is already running")
	}
	b.running = true
	runCtx, cancel := context.WithCancel(ctx)
	b.stop = cancel
	b.mu.Unlock()

	defer func() {
		cancel()
		b.mu.Lock()
		b.running = false
		b.stop = nil
		b.mu.Unlock()
	}()

	if _, err := b.Me(runCtx); err != nil {
		if e := asError(err); e != nil && e.Code == http.StatusUnauthorized {
			return err
		}
		b.logf("getMe failed: %v", err)
	}

	if info, err := b.GetWebhookInfo(runCtx); err == nil {
		var hook struct {
			URL string `json:"url"`
		}
		_ = json.Unmarshal(info, &hook)
		if hook.URL != "" {
			_, _ = b.DeleteWebhook(runCtx, dropPending)
		}
	}

	if dropPending {
		b.mu.Lock()
		b.offset = 0
		b.mu.Unlock()
	}

	p := b.startPool(runCtx)
	defer p.stop(b.ShutdownTimeout)

	failures := 0

	for {
		if runCtx.Err() != nil {
			return runCtx.Err()
		}

		b.mu.RLock()
		offset := b.offset
		b.mu.RUnlock()

		updates, err := b.GetUpdates(runCtx, offset, 100, pollTimeout, allowed)
		if err != nil {
			if runCtx.Err() != nil {
				return runCtx.Err()
			}

			if e := asError(err); e != nil && e.Code == http.StatusUnauthorized {
				return err
			}

			b.logf("polling error: %v", err)

			if err := sleepCtx(runCtx, backoff(failures)); err != nil {
				return err
			}
			failures++
			continue
		}

		failures = 0

		for _, update := range updates {
			b.mu.Lock()
			if update.UpdateID < b.offset {
				b.mu.Unlock()
				continue
			}
			b.offset = update.UpdateID + 1
			b.mu.Unlock()

			p.submit(update)
		}
	}
}

func (b *Bot) Stop() {
	b.mu.Lock()
	stop := b.stop
	b.mu.Unlock()

	if stop != nil {
		stop()
	}
}

type MessageOptions struct {
	ParseMode                string
	Entities                 any
	ReplyMarkup              any
	DisableWebPagePreview    *bool
	ReplyToMessageID         int64
	AllowSendingWithoutReply *bool
}

func OptHTML() MessageOptions          { return MessageOptions{ParseMode: "HTML"} }
func OptMarkdown() MessageOptions      { return MessageOptions{ParseMode: "MarkdownV2"} }
func OptKeyboard(m any) MessageOptions { return MessageOptions{ReplyMarkup: m} }
func OptReplyTo(id int64) MessageOptions {
	return MessageOptions{ReplyToMessageID: id, AllowSendingWithoutReply: Ptr(true)}
}
func OptNoPreview() MessageOptions { return MessageOptions{DisableWebPagePreview: Ptr(true)} }

func mergeOpts(opts []MessageOptions) MessageOptions {
	var out MessageOptions
	for _, o := range opts {
		if o.ParseMode != "" {
			out.ParseMode = o.ParseMode
		}
		if !isNil(o.Entities) {
			out.Entities = o.Entities
		}
		if !isNil(o.ReplyMarkup) {
			out.ReplyMarkup = o.ReplyMarkup
		}
		if o.DisableWebPagePreview != nil {
			out.DisableWebPagePreview = o.DisableWebPagePreview
		}
		if o.ReplyToMessageID != 0 {
			out.ReplyToMessageID = o.ReplyToMessageID
		}
		if o.AllowSendingWithoutReply != nil {
			out.AllowSendingWithoutReply = o.AllowSendingWithoutReply
		}
	}
	return out
}

func (o MessageOptions) params(forSend bool) map[string]any {
	p := make(map[string]any)
	if o.ParseMode != "" {
		p["parse_mode"] = o.ParseMode
	}
	if !isNil(o.Entities) {
		p["entities"] = o.Entities
	}
	if !isNil(o.ReplyMarkup) {
		p["reply_markup"] = o.ReplyMarkup
	}
	if o.DisableWebPagePreview != nil {
		p["disable_web_page_preview"] = *o.DisableWebPagePreview
	}
	if forSend {
		if o.ReplyToMessageID != 0 {
			p["reply_to_message_id"] = o.ReplyToMessageID
		}
		if o.AllowSendingWithoutReply != nil {
			p["allow_sending_without_reply"] = *o.AllowSendingWithoutReply
		}
	}
	return p
}

func (b *Bot) SendMessage(ctx context.Context, chatID any, text string, opts ...MessageOptions) (json.RawMessage, error) {
	params := mergeOpts(opts).params(true)
	params["chat_id"] = chatID
	params["text"] = text

	return b.Call(ctx, "sendMessage", params)
}

func (b *Bot) Reply(ctx context.Context, message Message, text string, opts ...MessageOptions) (json.RawMessage, error) {
	all := append(append([]MessageOptions{}, opts...), MessageOptions{ReplyToMessageID: message.MessageID})
	return b.SendMessage(ctx, message.Chat.ID, text, all...)
}

func (b *Bot) ForwardMessage(ctx context.Context, chatID, fromChatID any, messageID int64) (json.RawMessage, error) {
	return b.Call(ctx, "forwardMessage", map[string]any{
		"chat_id":      chatID,
		"from_chat_id": fromChatID,
		"message_id":   messageID,
	})
}

func (b *Bot) CopyMessage(ctx context.Context, chatID, fromChatID any, messageID int64, caption string) (json.RawMessage, error) {
	return b.Call(ctx, "copyMessage", map[string]any{
		"chat_id":      chatID,
		"from_chat_id": fromChatID,
		"message_id":   messageID,
		"caption":      emptyToNil(caption),
	})
}

func emptyToNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (b *Bot) SendPhoto(ctx context.Context, chatID any, photo File, caption string, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendPhoto", "photo", chatID, photo, caption, extra)
}

func (b *Bot) SendAudio(ctx context.Context, chatID any, audio File, caption string, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendAudio", "audio", chatID, audio, caption, extra)
}

func (b *Bot) SendDocument(ctx context.Context, chatID any, document File, caption string, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendDocument", "document", chatID, document, caption, extra)
}

func (b *Bot) SendVideo(ctx context.Context, chatID any, video File, caption string, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendVideo", "video", chatID, video, caption, extra)
}

func (b *Bot) SendAnimation(ctx context.Context, chatID any, animation File, caption string, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendAnimation", "animation", chatID, animation, caption, extra)
}

func (b *Bot) SendVoice(ctx context.Context, chatID any, voice File, caption string, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendVoice", "voice", chatID, voice, caption, extra)
}

func (b *Bot) SendVideoNote(ctx context.Context, chatID any, videoNote File, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendVideoNote", "video_note", chatID, videoNote, "", extra)
}

func (b *Bot) SendSticker(ctx context.Context, chatID any, sticker File, extra map[string]any) (json.RawMessage, error) {
	return b.sendMedia(ctx, "sendSticker", "sticker", chatID, sticker, "", extra)
}

func (b *Bot) sendMedia(ctx context.Context, method, field string, chatID any, file File, caption string, extra map[string]any) (json.RawMessage, error) {
	params := map[string]any{
		"chat_id": chatID,
		"caption": emptyToNil(caption),
	}

	for k, v := range extra {
		params[k] = v
	}

	if s, ok := file.Source.(string); ok {
		remote := false

		switch file.kind {
		case fileRemote:
			remote = true
		case filePath:
			remote = false
		default:
			remote = strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || !fileIsPath(s)
		}

		if remote {
			params[field] = s
			return b.Call(ctx, method, params)
		}
	}

	return b.call(ctx, method, params, map[string]File{field: file}, 0)
}

func (b *Bot) SendLocation(ctx context.Context, chatID any, lat, lon float64, extra map[string]any) (json.RawMessage, error) {
	params := map[string]any{
		"chat_id":   chatID,
		"latitude":  lat,
		"longitude": lon,
	}

	for k, v := range extra {
		params[k] = v
	}

	return b.Call(ctx, "sendLocation", params)
}

func (b *Bot) SendContact(ctx context.Context, chatID any, phone, firstName string, extra map[string]any) (json.RawMessage, error) {
	params := map[string]any{
		"chat_id":      chatID,
		"phone_number": phone,
		"first_name":   firstName,
	}

	for k, v := range extra {
		params[k] = v
	}

	return b.Call(ctx, "sendContact", params)
}

func (b *Bot) SendMediaGroup(ctx context.Context, chatID any, media []map[string]any) (json.RawMessage, error) {
	if len(media) < 2 || len(media) > 10 {
		return nil, errors.New("media group must contain between 2 and 10 items")
	}

	return b.Call(ctx, "sendMediaGroup", map[string]any{
		"chat_id": chatID,
		"media":   media,
	})
}

func (b *Bot) SendChatAction(ctx context.Context, chatID any, action string) (json.RawMessage, error) {
	return b.Call(ctx, "sendChatAction", map[string]any{
		"chat_id": chatID,
		"action":  action,
	})
}

func (b *Bot) SendText(ctx context.Context, chatID any, text string, opts ...MessageOptions) (*Message, error) {
	return decode[Message](b.SendMessage(ctx, chatID, text, opts...))
}

func (b *Bot) SendHTML(ctx context.Context, chatID any, html string, opts ...MessageOptions) (*Message, error) {
	return b.SendText(ctx, chatID, html, append([]MessageOptions{OptHTML()}, opts...)...)
}

func (b *Bot) SendMarkdown(ctx context.Context, chatID any, md string, opts ...MessageOptions) (*Message, error) {
	return b.SendText(ctx, chatID, md, append([]MessageOptions{OptMarkdown()}, opts...)...)
}

func (b *Bot) SendKeyboard(ctx context.Context, chatID any, text string, markup any, opts ...MessageOptions) (*Message, error) {
	return b.SendText(ctx, chatID, text, append([]MessageOptions{OptKeyboard(markup)}, opts...)...)
}

func (b *Bot) ReplyText(ctx context.Context, message Message, text string, opts ...MessageOptions) (*Message, error) {
	return decode[Message](b.Reply(ctx, message, text, opts...))
}

func (b *Bot) SendLong(ctx context.Context, chatID any, text string, opts ...MessageOptions) ([]*Message, error) {
	parts := splitText(text, MaxMessageLength)
	base := mergeOpts(opts)

	var sent []*Message

	for i, part := range parts {
		o := base
		if i > 0 {
			o.ReplyToMessageID = 0
		}
		if i < len(parts)-1 {
			o.ReplyMarkup = nil
		}

		m, err := b.SendText(ctx, chatID, part, o)
		if err != nil {
			return sent, err
		}
		sent = append(sent, m)
	}

	return sent, nil
}

func splitText(text string, limit int) []string {
	if limit <= 0 {
		limit = MaxMessageLength
	}

	runes := []rune(text)
	if len(runes) <= limit {
		return []string{text}
	}

	var parts []string

	for len(runes) > 0 {
		if len(runes) <= limit {
			parts = append(parts, string(runes))
			break
		}

		cut := limit
		window := runes[:limit]

		if i := lastRune(window, '\n'); i > limit/2 {
			cut = i + 1
		} else if i := lastRune(window, ' '); i > limit/2 {
			cut = i + 1
		}

		parts = append(parts, string(runes[:cut]))
		runes = runes[cut:]
	}

	out := parts[:0]
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

func lastRune(rs []rune, target rune) int {
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i] == target {
			return i
		}
	}
	return -1
}

func (b *Bot) SendFile(ctx context.Context, chatID any, file File, caption string, extra map[string]any) (*Message, error) {
	var (
		raw json.RawMessage
		err error
	)

	switch detectMediaKind(file) {
	case "photo":
		raw, err = b.SendPhoto(ctx, chatID, file, caption, extra)
	case "animation":
		raw, err = b.SendAnimation(ctx, chatID, file, caption, extra)
	case "video":
		raw, err = b.SendVideo(ctx, chatID, file, caption, extra)
	case "audio":
		raw, err = b.SendAudio(ctx, chatID, file, caption, extra)
	case "voice":
		raw, err = b.SendVoice(ctx, chatID, file, caption, extra)
	default:
		raw, err = b.SendDocument(ctx, chatID, file, caption, extra)
	}

	return decode[Message](raw, err)
}

func detectMediaKind(f File) string {
	name := f.Name
	if name == "" {
		if s, ok := f.Source.(string); ok {
			name = s
		}
	}
	if i := strings.IndexAny(name, "?#"); i >= 0 {
		name = name[:i]
	}

	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return "photo"
	case ".gif":
		return "animation"
	case ".mp4", ".mov", ".mkv", ".webm":
		return "video"
	case ".mp3", ".m4a", ".wav", ".flac":
		return "audio"
	case ".ogg", ".oga", ".opus":
		return "voice"
	}
	return "document"
}

func (b *Bot) Typing(ctx context.Context, chatID any) error {
	_, err := b.SendChatAction(ctx, chatID, "typing")
	return err
}

func (b *Bot) WithAction(ctx context.Context, chatID any, action string, fn func(context.Context) error) error {
	actx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = b.SendChatAction(actx, chatID, action)

		t := time.NewTicker(4 * time.Second)
		defer t.Stop()

		for {
			select {
			case <-actx.Done():
				return
			case <-t.C:
				_, _ = b.SendChatAction(actx, chatID, action)
			}
		}
	}()

	defer func() {
		cancel()
		<-done
	}()

	return fn(ctx)
}

func (b *Bot) EditText(ctx context.Context, chatID any, messageID int64, text string, opts ...MessageOptions) (*Message, error) {
	raw, err := b.EditMessageText(ctx, chatID, messageID, text, mergeOpts(opts).params(false))
	if err != nil {
		if IsNotModified(err) {
			return nil, nil
		}
		return nil, err
	}
	return decodeMaybeMessage(raw)
}

func (b *Bot) EditKeyboard(ctx context.Context, chatID any, messageID int64, markup any) error {
	if isNil(markup) {
		markup = InlineKeyboard{InlineKeyboard: [][]Button{}}
	}
	_, err := b.EditMessageReplyMarkup(ctx, chatID, messageID, markup)
	if IsNotModified(err) {
		return nil
	}
	return err
}

func (b *Bot) DeleteMessages(ctx context.Context, chatID any, ids ...int64) error {
	var first error
	for _, id := range ids {
		if _, err := b.DeleteMessage(ctx, chatID, id); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (b *Bot) AnswerCallback(ctx context.Context, id, text string, alert bool) error {
	opts := map[string]any{}
	if text != "" {
		opts["text"] = text
	}
	if alert {
		opts["show_alert"] = true
	}
	_, err := b.AnswerCallbackQuery(ctx, id, opts)
	return err
}

type BroadcastResult struct {
	ChatID any
	Err    error
}

func (b *Bot) Broadcast(ctx context.Context, chatIDs []any, text string, opts ...MessageOptions) []BroadcastResult {
	results := make([]BroadcastResult, 0, len(chatIDs))
	pace := &spacer{interval: 40 * time.Millisecond}

	for _, id := range chatIDs {
		if err := pace.wait(ctx); err != nil {
			results = append(results, BroadcastResult{ChatID: id, Err: err})
			break
		}
		_, err := b.SendText(ctx, id, text, opts...)
		results = append(results, BroadcastResult{ChatID: id, Err: err})
	}

	return results
}

func (b *Bot) GetFile(ctx context.Context, fileID string) (json.RawMessage, error) {
	return b.Call(ctx, "getFile", map[string]any{"file_id": fileID})
}

func (b *Bot) DownloadTo(ctx context.Context, fileID string, w io.Writer) (int64, error) {
	raw, err := b.GetFile(ctx, fileID)
	if err != nil {
		return 0, err
	}

	var info struct {
		Path string `json:"file_path"`
		Size int64  `json:"file_size"`
	}

	if err := json.Unmarshal(raw, &info); err != nil {
		return 0, err
	}
	if info.Path == "" {
		return 0, errors.New("file_path missing in getFile response")
	}
	if info.Size > MaxDownloadSize {
		return 0, errors.New("file exceeds 20 MB download limit")
	}

	if b.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.Timeout+time.Duration(info.Size/(256<<10))*time.Second)
		defer cancel()
	}

	u := b.BaseURL + "/file/bot" + b.Token + "/" + info.Path

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, errors.New(b.redact(err.Error()))
	}

	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return 0, errors.New(b.redact(err.Error()))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}

	n, err := io.Copy(w, io.LimitReader(resp.Body, MaxDownloadSize+1))
	if err != nil {
		return n, errors.New(b.redact(err.Error()))
	}
	if n > MaxDownloadSize {
		return n, errors.New("download exceeds 20 MB limit")
	}

	return n, nil
}

func (b *Bot) DownloadToFile(ctx context.Context, fileID, destination string) error {
	tmp, err := os.CreateTemp(filepath.Dir(destination), ".download-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()

	_, err = b.DownloadTo(ctx, fileID, tmp)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmpName, destination)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}

func (b *Bot) DownloadFile(ctx context.Context, fileID, destination string) ([]byte, error) {
	var buf bytes.Buffer

	if _, err := b.DownloadTo(ctx, fileID, &buf); err != nil {
		return nil, err
	}

	if destination != "" {
		if err := os.WriteFile(destination, buf.Bytes(), 0o644); err != nil {
			return nil, err
		}
	}

	return buf.Bytes(), nil
}

func (b *Bot) AnswerCallbackQuery(ctx context.Context, id string, options map[string]any) (json.RawMessage, error) {
	b.mu.Lock()
	b.answered[id] = struct{}{}
	b.mu.Unlock()

	params := map[string]any{"callback_query_id": id}

	for k, v := range options {
		params[k] = v
	}

	return b.Call(ctx, "answerCallbackQuery", params)
}

func (b *Bot) SetWebhook(ctx context.Context, webhookURL string, extra map[string]any, certificate *File) (json.RawMessage, error) {
	params := map[string]any{"url": webhookURL}

	for k, v := range extra {
		params[k] = v
	}

	if certificate == nil {
		return b.Call(ctx, "setWebhook", params)
	}

	return b.call(ctx, "setWebhook", params, map[string]File{"certificate": *certificate}, 0)
}

func (b *Bot) DeleteWebhook(ctx context.Context, dropPending bool) (json.RawMessage, error) {
	return b.Call(ctx, "deleteWebhook", map[string]any{
		"drop_pending_updates": dropPending,
	})
}

func (b *Bot) GetWebhookInfo(ctx context.Context) (json.RawMessage, error) {
	return b.Call(ctx, "getWebhookInfo", nil)
}

func (b *Bot) LogOut(ctx context.Context) (json.RawMessage, error) {
	return b.Call(ctx, "logOut", nil)
}

func (b *Bot) Close(ctx context.Context) (json.RawMessage, error) {
	return b.Call(ctx, "close", nil)
}

type Command struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func (b *Bot) SetMyCommands(ctx context.Context, commands []Command, extra map[string]any) (json.RawMessage, error) {
	params := map[string]any{"commands": commands}

	for k, v := range extra {
		params[k] = v
	}

	return b.Call(ctx, "setMyCommands", params)
}

func (b *Bot) SetCommands(ctx context.Context, commands ...Command) error {
	_, err := b.SetMyCommands(ctx, commands, nil)
	return err
}

func (b *Bot) DeleteMyCommands(ctx context.Context, extra map[string]any) (json.RawMessage, error) {
	return b.Call(ctx, "deleteMyCommands", extra)
}

func (b *Bot) GetMyCommands(ctx context.Context, extra map[string]any) (json.RawMessage, error) {
	return b.Call(ctx, "getMyCommands", extra)
}

func (b *Bot) GetChat(ctx context.Context, chatID any) (json.RawMessage, error) {
	return b.Call(ctx, "getChat", map[string]any{"chat_id": chatID})
}

func (b *Bot) PinChatMessage(ctx context.Context, chatID any, messageID int64) (json.RawMessage, error) {
	return b.Call(ctx, "pinChatMessage", map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	})
}

func (b *Bot) UnpinChatMessage(ctx context.Context, chatID any, messageID *int64) (json.RawMessage, error) {
	return b.Call(ctx, "unpinChatMessage", map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	})
}

func (b *Bot) GetUserProfilePhotos(ctx context.Context, userID any, offset, limit int) (json.RawMessage, error) {
	return b.Call(ctx, "getUserProfilePhotos", map[string]any{
		"user_id": userID,
		"offset":  offset,
		"limit":   limit,
	})
}

func (b *Bot) GetStickerSet(ctx context.Context, name string) (json.RawMessage, error) {
	return b.Call(ctx, "getStickerSet", map[string]any{"name": name})
}

func (b *Bot) EditMessageText(ctx context.Context, chatID any, messageID int64, text string, extra map[string]any) (json.RawMessage, error) {
	params := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
	}

	for k, v := range extra {
		params[k] = v
	}

	return b.Call(ctx, "editMessageText", params)
}

func (b *Bot) EditMessageCaption(ctx context.Context, chatID any, messageID int64, caption string, extra map[string]any) (json.RawMessage, error) {
	params := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"caption":    caption,
	}

	for k, v := range extra {
		params[k] = v
	}

	return b.Call(ctx, "editMessageCaption", params)
}

func (b *Bot) EditMessageMedia(ctx context.Context, chatID any, messageID int64, media map[string]any, extra map[string]any) (json.RawMessage, error) {
	params := map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"media":      media,
	}

	for k, v := range extra {
		params[k] = v
	}

	return b.Call(ctx, "editMessageMedia", params)
}

func (b *Bot) EditMessageReplyMarkup(ctx context.Context, chatID any, messageID int64, markup any) (json.RawMessage, error) {
	return b.Call(ctx, "editMessageReplyMarkup", map[string]any{
		"chat_id":      chatID,
		"message_id":   messageID,
		"reply_markup": markup,
	})
}

func (b *Bot) DeleteMessage(ctx context.Context, chatID any, messageID int64) (json.RawMessage, error) {
	return b.Call(ctx, "deleteMessage", map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
	})
}

type Button struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

type InlineKeyboard struct {
	InlineKeyboard [][]Button `json:"inline_keyboard"`
}

type KeyButton struct {
	Text            string `json:"text"`
	RequestContact  bool   `json:"request_contact,omitempty"`
	RequestLocation bool   `json:"request_location,omitempty"`
}

type ReplyKeyboard struct {
	Keyboard              [][]any `json:"keyboard"`
	ResizeKeyboard        bool    `json:"resize_keyboard"`
	OneTimeKeyboard       bool    `json:"one_time_keyboard"`
	InputFieldPlaceholder string  `json:"input_field_placeholder,omitempty"`
}

type RemoveKeyboard struct {
	RemoveKeyboard bool `json:"remove_keyboard"`
}

func NewButton(text, callbackData, buttonURL string) (Button, error) {
	if callbackData != "" && len([]byte(callbackData)) > 64 {
		return Button{}, errors.New("callback_data exceeds 64 bytes")
	}

	return Button{
		Text:         text,
		CallbackData: callbackData,
		URL:          buttonURL,
	}, nil
}

func NewInlineKeyboard(rows ...[]Button) InlineKeyboard {
	return InlineKeyboard{InlineKeyboard: rows}
}

func NewReplyKeyboard(rows [][]any, resize, oneTime bool, placeholder string) ReplyKeyboard {
	return ReplyKeyboard{
		Keyboard:              rows,
		ResizeKeyboard:        resize,
		OneTimeKeyboard:       oneTime,
		InputFieldPlaceholder: placeholder,
	}
}

func HideKeyboard() RemoveKeyboard {
	return RemoveKeyboard{RemoveKeyboard: true}
}

func Btn(text, data string) Button { return Button{Text: text, CallbackData: data} }

func URLBtn(text, link string) Button { return Button{Text: text, URL: link} }

func InlineRow(btns ...Button) InlineKeyboard {
	return InlineKeyboard{InlineKeyboard: [][]Button{btns}}
}

func InlineGrid(cols int, btns ...Button) InlineKeyboard {
	if cols <= 0 {
		cols = 1
	}

	rows := make([][]Button, 0, (len(btns)+cols-1)/cols)
	for i := 0; i < len(btns); i += cols {
		end := min(i+cols, len(btns))
		rows = append(rows, btns[i:end])
	}

	return InlineKeyboard{InlineKeyboard: rows}
}

func (k InlineKeyboard) AddRow(btns ...Button) InlineKeyboard {
	rows := append(append([][]Button{}, k.InlineKeyboard...), btns)
	return InlineKeyboard{InlineKeyboard: rows}
}

func ConfirmKeyboard(yesText, yesData, noText, noData string) InlineKeyboard {
	return InlineRow(Btn(yesText, yesData), Btn(noText, noData))
}

func PaginationRow(prefix string, page, totalPages int) []Button {
	var row []Button

	if page > 1 {
		row = append(row, Btn("◀️", CallbackData(prefix, strconv.Itoa(page-1))))
	}

	row = append(row, Btn(fmt.Sprintf("%d/%d", page, totalPages), CallbackData(prefix, "noop")))

	if page < totalPages {
		row = append(row, Btn("▶️", CallbackData(prefix, strconv.Itoa(page+1))))
	}

	return row
}

func CallbackData(prefix string, parts ...string) string {
	return strings.Join(append([]string{prefix}, parts...), ":")
}

func ParseCallbackData(data string) (prefix string, args []string) {
	parts := strings.Split(data, ":")
	return parts[0], parts[1:]
}

func TextKeyboard(rows ...[]string) ReplyKeyboard {
	kb := make([][]any, 0, len(rows))
	for _, row := range rows {
		r := make([]any, 0, len(row))
		for _, label := range row {
			r = append(r, KeyButton{Text: label})
		}
		kb = append(kb, r)
	}
	return ReplyKeyboard{Keyboard: kb, ResizeKeyboard: true}
}

func ContactRequestKeyboard(label string) ReplyKeyboard {
	return ReplyKeyboard{
		Keyboard:        [][]any{{KeyButton{Text: label, RequestContact: true}}},
		ResizeKeyboard:  true,
		OneTimeKeyboard: true,
	}
}

func LocationRequestKeyboard(label string) ReplyKeyboard {
	return ReplyKeyboard{
		Keyboard:        [][]any{{KeyButton{Text: label, RequestLocation: true}}},
		ResizeKeyboard:  true,
		OneTimeKeyboard: true,
	}
}

const markdownV2Special = "_*[]()~`>#+-=|{}.!\\"

func EscapeMarkdownV2(text string) string {
	var out strings.Builder

	for _, r := range text {
		if strings.ContainsRune(markdownV2Special, r) {
			out.WriteByte('\\')
		}
		out.WriteRune(r)
	}

	return out.String()
}

func EscapeHTML(text string) string {
	text = strings.ReplaceAll(text, "&", "&amp;")
	text = strings.ReplaceAll(text, "<", "&lt;")
	text = strings.ReplaceAll(text, ">", "&gt;")
	return text
}

type WebhookOptions struct {
	PublicURL   string
	Port        int
	Host        string
	Path        string
	SetHook     bool
	Extra       map[string]any
	SecretToken string
	CertFile    string
	KeyFile     string
}

func (b *Bot) RunWebhook(
	ctx context.Context,
	publicURL string,
	port int,
	host, secretPath string,
	setHook bool,
	extra map[string]any,
) error {
	return b.RunWebhookWithOptions(ctx, WebhookOptions{
		PublicURL: publicURL,
		Port:      port,
		Host:      host,
		Path:      secretPath,
		SetHook:   setHook,
		Extra:     extra,
	})
}

func (b *Bot) RunWebhookWithOptions(ctx context.Context, o WebhookOptions) error {
	if o.Port == 0 {
		o.Port = 8080
	}
	if o.Host == "" {
		o.Host = "0.0.0.0"
	}
	if o.Path == "" {
		o.Path = strings.ReplaceAll(b.Token, ":", "_")
	}

	path := "/" + strings.TrimLeft(o.Path, "/")
	fullURL := strings.TrimRight(o.PublicURL, "/") + path

	if _, err := b.Me(ctx); err != nil {
		b.logf("getMe failed: %v", err)
	}

	p := b.startPool(ctx)

	mux := http.NewServeMux()

	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})

	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		if o.SecretToken != "" {
			got := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
			if subtle.ConstantTimeCompare([]byte(got), []byte(o.SecretToken)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}

		defer r.Body.Close()

		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		if err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		var update Update
		if err := json.Unmarshal(data, &update); err != nil {
			http.Error(w, "invalid update", http.StatusBadRequest)
			return
		}

		w.WriteHeader(http.StatusOK)
		p.submit(update)
	})

	server := &http.Server{
		Addr:              net.JoinHostPort(o.Host, strconv.Itoa(o.Port)),
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	if o.SetHook {
		extra := make(map[string]any, len(o.Extra)+1)
		for k, v := range o.Extra {
			extra[k] = v
		}
		if o.SecretToken != "" {
			extra["secret_token"] = o.SecretToken
		}

		if _, err := b.SetWebhook(ctx, fullURL, extra, nil); err != nil {
			p.stop(time.Second)
			return err
		}
	}

	errCh := make(chan error, 1)

	go func() {
		if o.CertFile != "" && o.KeyFile != "" {
			errCh <- server.ListenAndServeTLS(o.CertFile, o.KeyFile)
			return
		}
		errCh <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), b.ShutdownTimeout)
		_ = server.Shutdown(sctx)
		cancel()
		p.stop(b.ShutdownTimeout)
		return ctx.Err()

	case err := <-errCh:
		p.stop(b.ShutdownTimeout)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

func ParseID(value string) (int64, error) {
	return strconv.ParseInt(value, 10, 64)
}

func EncodeQuery(values url.Values) string {
	return values.Encode()
}
