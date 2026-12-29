package platformchat

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gleanwork/glean-cli/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testModels = `{"results":[
 {"id":"TEST_MODEL_A","display_name":"Test Model A","creator":"Acme","endpoints":{"chat":{"reasoning_efforts":["LOW","MEDIUM","HIGH","MAX"]}}},
 {"id":"TEST_MODEL_B","display_name":"Test Model B","creator":"Acme","endpoints":{"chat":{"reasoning_efforts":["LOW","HIGH","XHIGH"]}}},
 {"id":"FAST_MODEL","display_name":"Fast Model","creator":"Other","endpoints":{"chat":{"reasoning_efforts":[]}}},
 {"id":"EMBED_ONLY","display_name":"Embedding Only","creator":"Other","endpoints":{}}
],"has_more":false,"next_cursor":null}`

const testSSE = "event: RESPONSE_CREATED\ndata: {\"type\":\"RESPONSE_CREATED\"}\n\n" +
	"event: RESPONSE_PROGRESS\ndata: {\"type\":\"RESPONSE_PROGRESS\",\"text\":\"**Searching:** policies\"}\n\n" +
	"event: RESPONSE_OUTPUT_TEXT_DELTA\ndata: {\"type\":\"RESPONSE_OUTPUT_TEXT_DELTA\",\"delta\":\"Hello\"}\n\n" +
	": keep-alive\n\n" +
	"event: RESPONSE_OUTPUT_TEXT_DELTA\ndata: {\"type\":\"RESPONSE_OUTPUT_TEXT_DELTA\",\"delta\":\" world\"}\n\n" +
	"event: RESPONSE_COMPLETED\ndata: {\"type\":\"RESPONSE_COMPLETED\",\"response\":{\"status\":\"COMPLETED\",\"conversation_id\":\"conv_1\",\"output\":[{\"content\":[{\"text\":\"Hello world\",\"annotations\":[{\"type\":\"CITATION\",\"sources\":[{\"type\":\"DOCUMENT\",\"title\":\"Doc 1\",\"url\":\"https://x/1\",\"datasource\":\"confluence\"},{\"type\":\"DOCUMENT\",\"title\":\"Doc 1\",\"url\":\"https://x/1\"}]}]}]}]}}\n\n"

func TestListModelsAndChat(t *testing.T) {
	var mu sync.Mutex
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		assert.Equal(t, "true", r.Header.Get("X-Glean-Include-Experimental"))
		switch r.URL.Path {
		case "/api/models":
			_, _ = io.WriteString(w, testModels)
		case "/api/chat":
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, testSSE)
		}
	}))
	defer srv.Close()

	c, err := NewClient(&config.Config{GleanServerURL: srv.URL, GleanToken: "tok"})
	require.NoError(t, err)
	models, err := c.ListModels(context.Background())
	require.NoError(t, err)
	assert.Len(t, models, 4)

	var deltas, progress []string
	store := true
	res, err := c.Chat(context.Background(), ChatRequest{Input: "hi", Store: &store, Model: "TEST_MODEL_A", ReasoningEffort: "HIGH"},
		Handlers{OnDelta: func(s string) { deltas = append(deltas, s) }, OnProgress: func(s string) { progress = append(progress, s) }})
	require.NoError(t, err)
	assert.Equal(t, "Hello world", res.Text)
	assert.Equal(t, []string{"Hello", " world"}, deltas)
	assert.Equal(t, []string{"**Searching:** policies"}, progress)
	assert.Equal(t, "conv_1", res.ConversationID)
	assert.Equal(t, []Source{{Title: "Doc 1", URL: "https://x/1", Datasource: "confluence"}}, res.Sources)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, "TEST_MODEL_A", body["model"])
	assert.Equal(t, "HIGH", body["reasoning_effort"])
	assert.Equal(t, true, body["stream"])
}

func TestProblemDetailError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"title":"Forbidden","status":403,"detail":"token lacks scope","code":"insufficient_scope","request_id":"req_x"}`)
	}))
	defer srv.Close()
	c, err := NewClient(&config.Config{GleanServerURL: srv.URL, GleanToken: "tok"})
	require.NoError(t, err)
	_, err = c.ListModels(context.Background())
	var apiErr *APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, 403, apiErr.Status)
	assert.Contains(t, err.Error(), "insufficient_scope")
	assert.Contains(t, err.Error(), "HTTP 403")
}

func TestNewClientNeedsConfig(t *testing.T) {
	_, err := NewClient(&config.Config{})
	assert.ErrorIs(t, err, ErrNotAuthenticated)
}

func TestResolvePickAndEffort(t *testing.T) {
	var page modelsPage
	require.NoError(t, json.Unmarshal([]byte(testModels), &page))
	all := page.Results

	m, err := ResolveModel(all, "test model a")
	require.NoError(t, err)
	assert.Equal(t, "TEST_MODEL_A", m.ID)

	_, err = ResolveModel(all, "test model")
	assert.ErrorContains(t, err, "matches 2 models")
	_, err = ResolveModel(all, "EMBED_ONLY")
	assert.ErrorContains(t, err, "can't be used with chat")
	_, err = ResolveModel(all, "nope")
	assert.ErrorContains(t, err, "no chat model matches")

	// Picker order: Acme models first, then Other.
	m, err = PickModel(all, "3")
	require.NoError(t, err)
	assert.Equal(t, "FAST_MODEL", m.ID)
	_, err = PickModel(all, "9")
	assert.ErrorContains(t, err, "only 3 chat models")

	b, _ := ResolveModel(all, "TEST_MODEL_B")
	assert.NoError(t, CheckEffort(b, "XHIGH"))
	assert.ErrorContains(t, CheckEffort(b, "MAX"), "accepts reasoning effort low, high, xhigh")
	f, _ := ResolveModel(all, "FAST_MODEL")
	assert.ErrorContains(t, CheckEffort(f, "LOW"), "doesn't accept a reasoning effort")
}

func TestParseModelArgsAndEffort(t *testing.T) {
	sel, eff := ParseModelArgs([]string{"Test", "Model", "A", "high"})
	assert.Equal(t, "Test Model A", sel)
	assert.Equal(t, "HIGH", eff)
	sel, eff = ParseModelArgs([]string{"2"})
	assert.Equal(t, "2", sel)
	assert.Empty(t, eff)
	for in, want := range map[string]string{"low": "LOW", "Extra": "XHIGH", "max": "MAX", "": "", "ULTRA_HIGH": "ULTRA_HIGH"} {
		got, err := NormalizeEffort(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got)
	}
	_, err := NormalizeEffort("very high")
	assert.Error(t, err)
	assert.True(t, IsNumber("12"))
	assert.False(t, IsNumber("GPT5"))
}

func TestReadSSECRLFAndMultiline(t *testing.T) {
	var got []string
	err := ReadSSE(strings.NewReader("event: A\r\ndata: one\r\ndata: two\r\n\r\ndata: {\"x\":1}\n"), func(e string, d []byte) error {
		got = append(got, e+"|"+string(d))
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"A|one\ntwo", `|{"x":1}`}, got)
}
