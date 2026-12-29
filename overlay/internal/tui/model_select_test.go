package tui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/gleanwork/api-client-go/models/components"
	"github.com/gleanwork/glean-cli/internal/config"
	"github.com/gleanwork/glean-cli/internal/modelpref"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tuiTestModels = `{"results":[
 {"id":"TEST_MODEL_A","display_name":"Test Model A","creator":"Acme","endpoints":{"chat":{"reasoning_efforts":["LOW","HIGH"]}}},
 {"id":"FAST_MODEL","display_name":"Fast Model","creator":"Other","endpoints":{"chat":{"reasoning_efforts":[]}}}
],"has_more":false,"next_cursor":null}`

const tuiTestSSE = "event: RESPONSE_PROGRESS\ndata: {\"type\":\"RESPONSE_PROGRESS\",\"text\":\"**Searching:** docs\"}\n\n" +
	"event: RESPONSE_OUTPUT_TEXT_DELTA\ndata: {\"type\":\"RESPONSE_OUTPUT_TEXT_DELTA\",\"delta\":\"Hi\"}\n\n" +
	"event: RESPONSE_COMPLETED\ndata: {\"type\":\"RESPONSE_COMPLETED\",\"response\":{\"status\":\"COMPLETED\",\"conversation_id\":\"conv_9\",\"output\":[{\"content\":[{\"text\":\"Hi\",\"annotations\":[{\"type\":\"CITATION\",\"sources\":[{\"type\":\"DOCUMENT\",\"title\":\"Doc\",\"url\":\"https://x/d\",\"datasource\":\"drive\"}]}]}]}]}}\n\n"

func newPlatformTestModel(t *testing.T) (*Model, *sync.Mutex, *map[string]any) {
	t.Helper()
	modelsMu.Lock()
	modelsCache = nil
	modelsMu.Unlock()
	var mu sync.Mutex
	body := map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/models":
			_, _ = io.WriteString(w, tuiTestModels)
		case "/api/chat":
			b, _ := io.ReadAll(r.Body)
			body = map[string]any{}
			_ = json.Unmarshal(b, &body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, tuiTestSSE)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GLEAN_MODEL", "")
	t.Setenv("GLEAN_EFFORT", "")
	t.Setenv("GLEAN_MODEL_FILE", filepath.Join(t.TempDir(), "model.json"))
	cfg := &config.Config{GleanServerURL: srv.URL, GleanToken: "tok"}
	m, err := New(cfg, &Session{}, "test@example.com · test", "dev", context.Background())
	require.NoError(t, err)
	m.width, m.height = 120, 40
	return m, &mu, &body
}

func lastSystemTurn(m *Model) string {
	for i := len(m.session.Turns) - 1; i >= 0; i-- {
		if m.session.Turns[i].Role == roleSystem {
			return m.session.Turns[i].Content
		}
	}
	return ""
}

func drain(t *testing.T, cmd tea.Cmd) (streamCompleteMsg, []tea.Msg) {
	t.Helper()
	var seen []tea.Msg
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msg := cmd()
		if done, ok := msg.(streamCompleteMsg); ok {
			return done, seen
		}
		if msg == nil {
			break
		}
		seen = append(seen, msg)
	}
	t.Fatal("stream did not complete")
	return streamCompleteMsg{}, nil
}

func TestSlashModelListsPicksAndPersists(t *testing.T) {
	m, _, _ := newPlatformTestModel(t)

	m.handleSlashCommand("/model")
	assert.Contains(t, lastSystemTurn(m), "1. Test Model A")
	assert.Contains(t, lastSystemTurn(m), "Current model: Auto")

	m.handleSlashCommand("/model 1 high")
	assert.Contains(t, lastSystemTurn(m), "Model set to Test Model A (TEST_MODEL_A) · effort high")
	p := modelpref.Effective()
	assert.Equal(t, "TEST_MODEL_A", p.Model)
	assert.Equal(t, "HIGH", p.Effort)

	m.handleSlashCommand("/model effort low")
	assert.Equal(t, "LOW", modelpref.Effective().Effort)

	m.handleSlashCommand("/model fast model high")
	assert.Contains(t, lastSystemTurn(m), "doesn't accept a reasoning effort")
	assert.Equal(t, "TEST_MODEL_A", modelpref.Effective().Model, "a rejected choice changes nothing")

	m.handleSlashCommand("/model auto")
	assert.Equal(t, "", modelpref.Effective().Model)
}

func TestSlashModelInPickerList(t *testing.T) {
	found := false
	for _, c := range allSlashCommands {
		if c.name == "/model" {
			found = true
		}
	}
	assert.True(t, found)
}

func TestCallAPIUsesChosenModel(t *testing.T) {
	m, mu, body := newPlatformTestModel(t)
	require.NoError(t, modelpref.Save(modelpref.Pref{Model: "TEST_MODEL_A", DisplayName: "Test Model A", Effort: "HIGH"}))

	text := "What changed?"
	m.conversationMsgs = []components.ChatMessage{{
		Author:      components.AuthorUser.ToPointer(),
		MessageType: components.MessageTypeContent.ToPointer(),
		Fragments:   []components.ChatMessageFragment{{Text: &text}},
	}}
	done, seen := drain(t, m.callAPI())
	require.NoError(t, done.err)
	assert.Equal(t, "Hi", done.text)
	require.NotNil(t, done.chatID)
	assert.Equal(t, "conv_9", *done.chatID)
	assert.Equal(t, []Source{{Title: "Doc", URL: "https://x/d", Datasource: "drive"}}, done.sources)
	assert.Contains(t, done.elapsed, "Test Model A")
	assert.Contains(t, seen, tea.Msg(streamStageMsg{stage: "Searching", detail: "docs"}))

	mu.Lock()
	assert.Equal(t, "TEST_MODEL_A", (*body)["model"])
	assert.Equal(t, "HIGH", (*body)["reasoning_effort"])
	assert.Equal(t, "What changed?", (*body)["input"])
	mu.Unlock()

	// Follow-up continues the same conversation.
	m.Update(done)
	text2 := "And why?"
	m.conversationMsgs = append(m.conversationMsgs, components.ChatMessage{
		Author:      components.AuthorUser.ToPointer(),
		MessageType: components.MessageTypeContent.ToPointer(),
		Fragments:   []components.ChatMessageFragment{{Text: &text2}},
	})
	done, _ = drain(t, m.callAPI())
	require.NoError(t, done.err)
	mu.Lock()
	assert.Equal(t, "conv_9", (*body)["conversation_id"])
	assert.Equal(t, "And why?", (*body)["input"])
	mu.Unlock()
}

func TestCallAPIWithAutoKeepsStockPath(t *testing.T) {
	m, _, _ := newPlatformTestModel(t)
	assert.Nil(t, m.platformCallAPI(), "Auto must fall through to the stock request")
}

func TestSurfaceChangeDropsForeignConversationID(t *testing.T) {
	m, _, _ := newPlatformTestModel(t)
	assert.Nil(t, m.platformCallAPI()) // classic surface recorded
	id := "classic-chat-id"
	m.chatID = &id
	require.NoError(t, modelpref.Save(modelpref.Pref{Model: "TEST_MODEL_A"}))
	text := "q"
	m.conversationMsgs = []components.ChatMessage{{Author: components.AuthorUser.ToPointer(), Fragments: []components.ChatMessageFragment{{Text: &text}}}}
	cmd := m.platformCallAPI()
	require.NotNil(t, cmd)
	assert.Nil(t, m.chatID, "a classic chat ID must not be sent to the Platform API")
	drain(t, cmd)
}

func TestToInputMessagesEndsOnUser(t *testing.T) {
	u, a := "question", "answer"
	msgs := []components.ChatMessage{
		{Author: components.AuthorUser.ToPointer(), Fragments: []components.ChatMessageFragment{{Text: &u}}},
		{Author: components.AuthorGleanAi.ToPointer(), Fragments: []components.ChatMessageFragment{{Text: &a}}},
	}
	out := toInputMessages(msgs)
	require.Len(t, out, 1)
	assert.Equal(t, "USER", out[0].Role)
	assert.Equal(t, "question", out[0].Content)
}
