// Package platformchat is a small client for the Glean Platform API endpoints
// this fork uses: GET /api/models and POST /api/chat (streaming).
//
// It reuses the CLI's stored credentials, so `glean auth login` is all the
// setup it needs.
package platformchat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"

	gleanClient "github.com/gleanwork/glean-cli/internal/client"
	"github.com/gleanwork/glean-cli/internal/config"
	"github.com/gleanwork/glean-cli/internal/httputil"
)

// ErrNotAuthenticated means no server URL or credentials are configured.
var ErrNotAuthenticated = errors.New("not signed in to Glean")

// ---------------------------------------------------------------------------
// Wire shapes
// ---------------------------------------------------------------------------

// ModelChat describes how POST /api/chat accepts a model.
type ModelChat struct {
	ReasoningEfforts []string `json:"reasoning_efforts"`
	StructuredOutput bool     `json:"structured_output,omitempty"`
}

// ModelEndpoints lists the Platform endpoints that accept a model.
type ModelEndpoints struct {
	Chat *ModelChat `json:"chat,omitempty"`
}

// Model is one entry from GET /api/models.
type Model struct {
	ID          string         `json:"id"`
	DisplayName string         `json:"display_name"`
	Creator     string         `json:"creator"`
	Description string         `json:"description,omitempty"`
	Endpoints   ModelEndpoints `json:"endpoints"`
}

// ChatCapable reports whether POST /api/chat accepts the model.
func (m Model) ChatCapable() bool { return m.Endpoints.Chat != nil }

// Efforts returns the reasoning efforts chat accepts for the model.
func (m Model) Efforts() []string {
	if m.Endpoints.Chat == nil {
		return nil
	}
	return m.Endpoints.Chat.ReasoningEfforts
}

type modelsPage struct {
	Results    []Model `json:"results"`
	HasMore    bool    `json:"has_more"`
	NextCursor *string `json:"next_cursor"`
}

// InputMessage is one turn of message-array chat input.
type InputMessage struct {
	Role    string `json:"role"` // USER or ASSISTANT
	Content string `json:"content"`
}

// ChatRequest is the POST /api/chat body. Input is a string or []InputMessage.
type ChatRequest struct {
	Input           any    `json:"input"`
	Stream          bool   `json:"stream"`
	Store           *bool  `json:"store,omitempty"`
	ConversationID  string `json:"conversation_id,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

type citationSource struct {
	Type       string `json:"type"`
	Title      string `json:"title"`
	Name       string `json:"name"`
	URL        string `json:"url"`
	Datasource string `json:"datasource"`
}

type chatResponse struct {
	Status         string  `json:"status"`
	ConversationID *string `json:"conversation_id"`
	Output         []struct {
		Content []struct {
			Text        string `json:"text"`
			Annotations []struct {
				Type    string           `json:"type"`
				Sources []citationSource `json:"sources"`
			} `json:"annotations"`
		} `json:"content"`
	} `json:"output"`
	Error *struct {
		Code    *string `json:"code"`
		Message string  `json:"message"`
	} `json:"error"`
}

func (r *chatResponse) text() string {
	var sb strings.Builder
	for _, o := range r.Output {
		for _, c := range o.Content {
			sb.WriteString(c.Text)
		}
	}
	return sb.String()
}

func (r *chatResponse) sources() []Source {
	var out []Source
	seen := map[string]bool{}
	for _, o := range r.Output {
		for _, c := range o.Content {
			for _, a := range c.Annotations {
				for _, s := range a.Sources {
					key := s.URL
					if key == "" {
						key = s.Title + "|" + s.Name
					}
					if key == "|" || seen[key] {
						continue
					}
					seen[key] = true
					title := s.Title
					if title == "" {
						title = s.Name
					}
					out = append(out, Source{Title: title, URL: s.URL, Datasource: s.Datasource})
				}
			}
		}
	}
	return out
}

func (r *chatResponse) failure() error {
	if r.Error == nil && r.Status != "FAILED" {
		return nil
	}
	msg, code := "chat response failed", ""
	if r.Error != nil {
		if r.Error.Message != "" {
			msg = r.Error.Message
		}
		if r.Error.Code != nil {
			code = *r.Error.Code
		}
	}
	if code != "" {
		return fmt.Errorf("%s (%s)", msg, code)
	}
	return errors.New(msg)
}

type chatEvent struct {
	Type           string        `json:"type"`
	Delta          string        `json:"delta"`
	Text           string        `json:"text"`
	ConversationID string        `json:"conversation_id"`
	Response       *chatResponse `json:"response"`
}

// Source is a cited document.
type Source struct {
	Title      string
	URL        string
	Datasource string
}

// Result is a completed chat turn.
type Result struct {
	Text           string
	ConversationID string
	Sources        []Source
}

// Handlers receive streaming callbacks. Either may be nil.
type Handlers struct {
	OnDelta    func(text string) // answer text as it arrives
	OnProgress func(text string) // Glean progress updates ("**Searching:** ...")
}

// APIError is an RFC 9457 problem response from a Platform endpoint.
type APIError struct {
	Status    int
	Code      string
	Title     string
	Detail    string
	Fields    []string
	RequestID string
}

func (e *APIError) Error() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Glean API returned HTTP %d", e.Status)
	if e.Code != "" {
		fmt.Fprintf(&sb, " (%s)", e.Code)
	}
	msg := strings.TrimSpace(e.Detail)
	if msg == "" {
		msg = strings.TrimSpace(e.Title)
	}
	if msg != "" {
		sb.WriteString(": " + msg)
	}
	for _, f := range e.Fields {
		sb.WriteString("\n  - " + f)
	}
	if e.RequestID != "" {
		sb.WriteString("\n  request_id: " + e.RequestID)
	}
	return sb.String()
}

func decodeProblem(resp *http.Response) error {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &APIError{Status: resp.StatusCode}
	var pd struct {
		Title     string          `json:"title"`
		Detail    string          `json:"detail"`
		Code      json.RawMessage `json:"code"`
		RequestID string          `json:"request_id"`
		Errors    []struct {
			Pointer string `json:"pointer"`
			Detail  string `json:"detail"`
		} `json:"errors"`
	}
	if json.Unmarshal(data, &pd) == nil {
		e.Title, e.Detail, e.RequestID = pd.Title, pd.Detail, pd.RequestID
		var code string
		if json.Unmarshal(pd.Code, &code) == nil {
			e.Code = code
		}
		for _, fe := range pd.Errors {
			e.Fields = append(e.Fields, strings.TrimSpace(fe.Pointer+" "+fe.Detail))
		}
	}
	if e.Title == "" && e.Detail == "" {
		raw := strings.TrimSpace(string(data))
		if len(raw) > 500 {
			raw = raw[:500] + "..."
		}
		e.Detail = raw
	}
	return e
}

// ---------------------------------------------------------------------------
// Client
// ---------------------------------------------------------------------------

// Client calls Platform endpoints with the CLI's stored credentials.
type Client struct {
	BaseURL  string
	Token    string
	AuthType string
	HTTP     *http.Client
}

// NewFromConfig loads the CLI config and builds a client.
func NewFromConfig() (*Client, error) {
	cfg, err := config.LoadConfig()
	if err != nil {
		return nil, err
	}
	return NewClient(cfg)
}

// NewClient builds a client from an already-loaded config. OAuth tokens are
// refreshed through the CLI's normal credential lookup.
func NewClient(cfg *config.Config) (*Client, error) {
	if cfg == nil || cfg.GleanServerURL == "" {
		return nil, ErrNotAuthenticated
	}
	token, authType := gleanClient.ResolveToken(cfg)
	if token == "" {
		return nil, ErrNotAuthenticated
	}
	return &Client{
		BaseURL:  strings.TrimRight(cfg.GleanServerURL, "/"),
		Token:    token,
		AuthType: authType,
		HTTP:     &http.Client{Transport: httputil.NewTransport(http.DefaultTransport)},
	}, nil
}

func (c *Client) do(ctx context.Context, method, path string, body any, accept string) (*http.Response, error) {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if c.AuthType != "" {
		req.Header.Set("X-Glean-Auth-Type", c.AuthType)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	// GET /api/models and the chat model/reasoning_effort fields are beta.
	// Every Glean instance accepts this opt-in header name.
	req.Header.Set("X-Glean-Include-Experimental", "true")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, decodeProblem(resp)
	}
	return resp, nil
}

// ListModels returns every model configured for the caller.
func (c *Client) ListModels(ctx context.Context) ([]Model, error) {
	var all []Model
	cursor := ""
	for page := 0; page < 50; page++ {
		q := url.Values{}
		q.Set("page_size", "100")
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		resp, err := c.do(ctx, http.MethodGet, "/api/models?"+q.Encode(), nil, "application/json")
		if err != nil {
			return nil, err
		}
		var p modelsPage
		err = json.NewDecoder(resp.Body).Decode(&p)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decoding /api/models response: %w", err)
		}
		all = append(all, p.Results...)
		if !p.HasMore || p.NextCursor == nil || *p.NextCursor == "" {
			break
		}
		cursor = *p.NextCursor
	}
	return all, nil
}

var errStreamDone = errors.New("stream done")

// Chat runs one assistant turn. Streaming is always requested; a plain JSON
// reply is handled too.
func (c *Client) Chat(ctx context.Context, req ChatRequest, h Handlers) (*Result, error) {
	req.Stream = true
	resp, err := c.do(ctx, http.MethodPost, "/api/chat", req, "text/event-stream")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	res := &Result{}
	var sb strings.Builder
	emit := func(s string) {
		if s == "" {
			return
		}
		sb.WriteString(s)
		if h.OnDelta != nil {
			h.OnDelta(s)
		}
	}
	finish := func(r *chatResponse) {
		if r.ConversationID != nil {
			res.ConversationID = *r.ConversationID
		}
		if sb.Len() == 0 {
			emit(r.text())
		}
		res.Sources = r.sources()
	}

	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		var r chatResponse
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			return nil, fmt.Errorf("decoding chat response: %w", err)
		}
		if err := r.failure(); err != nil {
			return nil, err
		}
		finish(&r)
		res.Text = sb.String()
		return res, nil
	}

	err = ReadSSE(resp.Body, func(event string, data []byte) error {
		var ev chatEvent
		if json.Unmarshal(data, &ev) != nil {
			return nil // tolerate frames we don't understand
		}
		if ev.Type == "" {
			ev.Type = event
		}
		if ev.ConversationID != "" {
			res.ConversationID = ev.ConversationID
		}
		switch ev.Type {
		case "RESPONSE_PROGRESS":
			if h.OnProgress != nil && ev.Text != "" {
				h.OnProgress(ev.Text)
			}
		case "RESPONSE_OUTPUT_TEXT_DELTA":
			emit(ev.Delta)
		case "RESPONSE_OUTPUT_TEXT_DONE":
			if sb.Len() == 0 {
				emit(ev.Text)
			}
		case "RESPONSE_COMPLETED":
			if ev.Response != nil {
				finish(ev.Response)
			}
			return errStreamDone
		case "RESPONSE_FAILED":
			if ev.Response != nil {
				if ferr := ev.Response.failure(); ferr != nil {
					return ferr
				}
			}
			return errors.New("chat response failed")
		}
		return nil
	})
	if errors.Is(err, errStreamDone) {
		err = nil
	}
	res.Text = sb.String()
	if err != nil {
		return res, err
	}
	return res, nil
}

// ReadSSE parses a text/event-stream body and calls fn once per event.
func ReadSSE(r io.Reader, fn func(event string, data []byte) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	event := ""
	var data bytes.Buffer
	flush := func() error {
		defer func() {
			event = ""
			data.Reset()
		}()
		if data.Len() == 0 {
			return nil
		}
		return fn(event, data.Bytes())
	}
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // comment / keep-alive
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(value)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return flush()
}

// ---------------------------------------------------------------------------
// Helpers shared by the CLI commands and the TUI
// ---------------------------------------------------------------------------

var effortAliases = map[string]string{
	"none": "NONE", "minimal": "MINIMAL", "min": "MINIMAL",
	"low": "LOW", "medium": "MEDIUM", "med": "MEDIUM", "high": "HIGH",
	"xhigh": "XHIGH", "x-high": "XHIGH", "extra": "XHIGH", // the Glean UI calls XHIGH "Extra"
	"max": "MAX",
}

// NormalizeEffort maps user input such as "high" or "extra" to the API enum.
func NormalizeEffort(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if v, ok := effortAliases[strings.ToLower(s)]; ok {
		return v, nil
	}
	if up := strings.ToUpper(s); isEnumToken(up) && strings.Contains(up, "_") {
		return up, nil // pass through levels added after this fork, e.g. ULTRA_HIGH
	}
	return "", fmt.Errorf("invalid reasoning effort %q: use none, minimal, low, medium, high, xhigh (extra), or max", s)
}

func isEnumToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '_' {
			return false
		}
	}
	return true
}

// SortModels orders models by creator, then display name. Numbered pickers
// rely on this order being stable.
func SortModels(models []Model) {
	sort.SliceStable(models, func(i, j int) bool {
		ci, cj := strings.ToLower(models[i].Creator), strings.ToLower(models[j].Creator)
		if ci != cj {
			return ci < cj
		}
		return strings.ToLower(models[i].DisplayName) < strings.ToLower(models[j].DisplayName)
	})
}

// ChatModels returns the chat-capable models, sorted.
func ChatModels(models []Model) []Model {
	var out []Model
	for _, m := range models {
		if m.ChatCapable() {
			out = append(out, m)
		}
	}
	SortModels(out)
	return out
}

// ResolveModel matches want against the caller's models: exact ID first, then
// case-insensitive ID or display name, then a unique substring.
func ResolveModel(models []Model, want string) (*Model, error) {
	want = strings.TrimSpace(want)
	for i := range models {
		if models[i].ID == want {
			if !models[i].ChatCapable() {
				return nil, fmt.Errorf("model %s (%s) is configured for you but can't be used with chat", want, models[i].DisplayName)
			}
			m := models[i]
			return &m, nil
		}
	}
	chat := ChatModels(models)
	var hits []Model
	for _, m := range chat {
		if strings.EqualFold(m.ID, want) || strings.EqualFold(m.DisplayName, want) {
			hits = append(hits, m)
		}
	}
	if len(hits) == 0 {
		lw := strings.ToLower(want)
		for _, m := range chat {
			if strings.Contains(strings.ToLower(m.ID), lw) || strings.Contains(strings.ToLower(m.DisplayName), lw) {
				hits = append(hits, m)
			}
		}
	}
	switch len(hits) {
	case 1:
		return &hits[0], nil
	case 0:
		return nil, fmt.Errorf("no chat model matches %q; run 'glean models' to see the models available to you", want)
	}
	names := make([]string, 0, len(hits))
	for _, m := range hits {
		names = append(names, fmt.Sprintf("%s (%s)", m.ID, m.DisplayName))
	}
	return nil, fmt.Errorf("%q matches %d models: %s; use the exact model ID", want, len(hits), strings.Join(names, ", "))
}

// CheckEffort returns an error when effort isn't accepted by the model.
func CheckEffort(m *Model, effort string) error {
	if effort == "" {
		return nil
	}
	efforts := m.Efforts()
	for _, e := range efforts {
		if e == effort {
			return nil
		}
	}
	if len(efforts) == 0 {
		return fmt.Errorf("%s (%s) doesn't accept a reasoning effort", m.DisplayName, m.ID)
	}
	return fmt.Errorf("%s (%s) accepts reasoning effort %s, not %s", m.DisplayName, m.ID, FormatEfforts(efforts), strings.ToLower(effort))
}

// FormatEfforts renders efforts for display, e.g. "low, medium, high".
func FormatEfforts(efforts []string) string {
	if len(efforts) == 0 {
		return "-"
	}
	out := make([]string, len(efforts))
	for i, e := range efforts {
		out[i] = strings.ToLower(e)
	}
	return strings.Join(out, ", ")
}

// ParseModelArgs splits picker arguments like ["Claude", "Fable", "high"] into
// a model selector ("Claude Fable") and an optional effort ("HIGH"). The last
// word is treated as an effort only when it is one.
func ParseModelArgs(args []string) (selector, effort string) {
	if len(args) >= 2 {
		if e, err := NormalizeEffort(args[len(args)-1]); err == nil && e != "" {
			return strings.TrimSpace(strings.Join(args[:len(args)-1], " ")), e
		}
	}
	return strings.TrimSpace(strings.Join(args, " ")), ""
}

// PickModel resolves a selector that is either a 1-based number from the
// sorted chat-model list or anything ResolveModel accepts.
func PickModel(all []Model, selector string) (*Model, error) {
	chat := ChatModels(all)
	if n, ok := parsePositiveInt(selector); ok {
		if n > len(chat) {
			return nil, fmt.Errorf("there are only %d chat models; pick a number from 1 to %d", len(chat), len(chat))
		}
		m := chat[n-1]
		return &m, nil
	}
	return ResolveModel(all, selector)
}

func parsePositiveInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 4 {
		return 0, false
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, n > 0
}

// IsNumber reports whether s is a positive picker number such as "3".
func IsNumber(s string) bool {
	_, ok := parsePositiveInt(s)
	return ok
}
