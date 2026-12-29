package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/gleanwork/glean-cli/internal/modelpref"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const msTestModels = `{"results":[
 {"id":"TEST_MODEL_A","display_name":"Test Model A","creator":"Acme","endpoints":{"chat":{"reasoning_efforts":["LOW","MEDIUM","HIGH","MAX"]}}},
 {"id":"TEST_MODEL_B","display_name":"Test Model B","creator":"Acme","endpoints":{"chat":{"reasoning_efforts":["LOW","HIGH","XHIGH"]}}},
 {"id":"FAST_MODEL","display_name":"Fast Model","creator":"Other","endpoints":{"chat":{"reasoning_efforts":[]}}},
 {"id":"EMBED_ONLY","display_name":"Embedding Only","creator":"Other","endpoints":{}}
],"has_more":false,"next_cursor":null}`

const msTestSSE = "event: RESPONSE_OUTPUT_TEXT_DELTA\ndata: {\"type\":\"RESPONSE_OUTPUT_TEXT_DELTA\",\"delta\":\"Hello\"}\n\n" +
	"event: RESPONSE_OUTPUT_TEXT_DELTA\ndata: {\"type\":\"RESPONSE_OUTPUT_TEXT_DELTA\",\"delta\":\" world\"}\n\n" +
	"event: RESPONSE_COMPLETED\ndata: {\"type\":\"RESPONSE_COMPLETED\",\"response\":{\"status\":\"COMPLETED\",\"conversation_id\":\"conv_123\",\"output\":[{\"content\":[{\"text\":\"Hello world\"}]}]}}\n\n"

type msFake struct {
	mu           sync.Mutex
	modelsStatus int
	modelsCalls  int
	chatCalls    int
	chatBody     map[string]any
}

type msSnapshot struct {
	modelsCalls int
	chatCalls   int
	chatBody    map[string]any
}

func (f *msFake) set(fn func(*msFake)) { f.mu.Lock(); fn(f); f.mu.Unlock() }
func (f *msFake) get() msSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return msSnapshot{modelsCalls: f.modelsCalls, chatCalls: f.chatCalls, chatBody: f.chatBody}
}

func newMSFake(t *testing.T) *msFake {
	t.Helper()
	f := &msFake{modelsStatus: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/api/models":
			f.modelsCalls++
			if f.modelsStatus != http.StatusOK {
				w.WriteHeader(f.modelsStatus)
				_, _ = io.WriteString(w, `{"title":"Forbidden","status":403,"detail":"token lacks scope","code":"insufficient_scope","request_id":"req_x"}`)
				return
			}
			_, _ = io.WriteString(w, msTestModels)
		case "/api/chat":
			f.chatCalls++
			b, _ := io.ReadAll(r.Body)
			f.chatBody = map[string]any{}
			_ = json.Unmarshal(b, &f.chatBody)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, msTestSSE)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("GLEAN_SERVER_URL", srv.URL)
	t.Setenv("GLEAN_API_TOKEN", "test-token")
	t.Setenv("GLEAN_MODEL", "")
	t.Setenv("GLEAN_EFFORT", "")
	t.Setenv("GLEAN_MODEL_FILE", filepath.Join(t.TempDir(), "model.json"))
	return f
}

func runMS(t *testing.T, newCmd func() *cobra.Command, stdin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := newCmd()
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	cmd.SetOut(out)
	cmd.SetErr(errOut)
	if stdin != "" {
		cmd.SetIn(strings.NewReader(stdin))
	}
	if args == nil {
		args = []string{} // nil would make cobra read the test binary's os.Args
	}
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.Execute()
	return out.String(), errOut.String(), err
}

func msChat() *cobra.Command { return withModelSelection(NewCmdChat()) }

func TestModelsListIsNumberedAndChatOnly(t *testing.T) {
	newMSFake(t)
	out, _, err := runMS(t, NewCmdModels, "")
	require.NoError(t, err)
	assert.Contains(t, out, "REASONING EFFORTS")
	assert.Contains(t, out, "low, medium, high, max")
	assert.NotContains(t, out, "EMBED_ONLY")
	assert.Less(t, strings.Index(out, "TEST_MODEL_A"), strings.Index(out, "FAST_MODEL"))

	out, _, err = runMS(t, NewCmdModels, "", "--all")
	require.NoError(t, err)
	assert.Contains(t, out, "(not available in chat)")

	out, _, err = runMS(t, NewCmdModels, "", "--output", "json")
	require.NoError(t, err)
	var models []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &models))
	assert.Len(t, models, 3)
}

func TestModelsScopeHint(t *testing.T) {
	f := newMSFake(t)
	f.set(func(f *msFake) { f.modelsStatus = http.StatusForbidden })
	_, _, err := runMS(t, NewCmdModels, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "insufficient_scope")
	assert.Contains(t, err.Error(), "glean auth login")
}

func TestModelSetIsStickyForChat(t *testing.T) {
	f := newMSFake(t)
	out, _, err := runMS(t, NewCmdModel, "", "test", "model", "b", "extra")
	require.NoError(t, err)
	assert.Contains(t, out, "Test Model B (TEST_MODEL_B) · effort xhigh")

	p := modelpref.Effective()
	assert.Equal(t, "TEST_MODEL_B", p.Model)
	assert.Equal(t, "XHIGH", p.Effort)

	// No flags: chat uses the saved model and effort, without re-listing models.
	before := f.get().modelsCalls
	out, errOut, err := runMS(t, msChat, "", "hi there")
	require.NoError(t, err)
	assert.Equal(t, "Hello world\n", out)
	assert.Contains(t, errOut, "conversation_id: conv_123")
	got := f.get()
	assert.Equal(t, before, got.modelsCalls)
	assert.Equal(t, "TEST_MODEL_B", got.chatBody["model"])
	assert.Equal(t, "XHIGH", got.chatBody["reasoning_effort"])
	assert.Equal(t, "hi there", got.chatBody["input"])

	// --model overrides for one message; the saved default is untouched.
	_, _, err = runMS(t, msChat, "", "--model", "TEST_MODEL_A", "--effort", "low", "q")
	require.NoError(t, err)
	assert.Equal(t, "TEST_MODEL_A", f.get().chatBody["model"])
	assert.Equal(t, "TEST_MODEL_B", modelpref.Effective().Model)

	// show, then reset to Auto.
	out, _, err = runMS(t, NewCmdModel, "", "--show")
	require.NoError(t, err)
	assert.Contains(t, out, "TEST_MODEL_B")
	out, _, err = runMS(t, NewCmdModel, "", "auto")
	require.NoError(t, err)
	assert.Contains(t, out, "Auto")
	assert.Equal(t, "", modelpref.Effective().Model)
}

func TestModelInteractivePicker(t *testing.T) {
	newMSFake(t)
	out, _, err := runMS(t, NewCmdModel, "1\nhigh\n")
	require.NoError(t, err)
	assert.Contains(t, out, "Model number")
	assert.Contains(t, out, "Reasoning effort [low, medium, high, max]")
	p := modelpref.Effective()
	assert.Equal(t, "TEST_MODEL_A", p.Model)
	assert.Equal(t, "HIGH", p.Effort)

	// Enter keeps the current choice.
	out, _, err = runMS(t, NewCmdModel, "\n")
	require.NoError(t, err)
	assert.Contains(t, out, "No change.")
	assert.Equal(t, "TEST_MODEL_A", modelpref.Effective().Model)
}

func TestModelRejectsBadChoices(t *testing.T) {
	newMSFake(t)
	_, _, err := runMS(t, NewCmdModel, "", "TEST_MODEL_B", "max")
	assert.ErrorContains(t, err, "accepts reasoning effort low, high, xhigh")
	_, _, err = runMS(t, NewCmdModel, "", "9")
	assert.ErrorContains(t, err, "only 3 chat models")
	_, _, err = runMS(t, NewCmdModel, "", "FAST_MODEL", "--effort", "low")
	assert.ErrorContains(t, err, "doesn't accept a reasoning effort")
	assert.Equal(t, "", modelpref.Effective().Model, "nothing saved on error")
}

func TestModelSavesUnverifiedIDWhenListingFails(t *testing.T) {
	f := newMSFake(t)
	f.set(func(f *msFake) { f.modelsStatus = http.StatusForbidden })
	out, errOut, err := runMS(t, NewCmdModel, "", "SOME_EXACT_ID", "high")
	require.NoError(t, err)
	assert.Contains(t, out, "SOME_EXACT_ID")
	assert.Contains(t, errOut, "not verified")
	_, _, err = runMS(t, msChat, "", "q")
	require.NoError(t, err)
	assert.Equal(t, "SOME_EXACT_ID", f.get().chatBody["model"])
}

func TestChatWithoutModelUsesStockPathAndValidation(t *testing.T) {
	f := newMSFake(t)
	_, _, err := runMS(t, msChat, "", "--effort", "high", "q")
	assert.ErrorContains(t, err, "--effort needs a model")

	_, _, err = runMS(t, msChat, "", "--model", "test model", "q")
	assert.ErrorContains(t, err, "matches 2 models")

	_, _, err = runMS(t, msChat, "", "--model", "TEST_MODEL_A", "--json", `{"messages":[]}`)
	assert.ErrorContains(t, err, "--json can't be combined")

	out, _, err := runMS(t, msChat, "", "--model", "TEST_MODEL_A", "--effort", "medium", "--dry-run", "q")
	require.NoError(t, err)
	var dry map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &dry))
	assert.Equal(t, "MEDIUM", dry["reasoning_effort"])
	assert.Equal(t, "TEST_MODEL_A", dry["model"])
	assert.Zero(t, f.get().chatCalls)
}

func TestForkUpdateCommandDoesNotUpdate(t *testing.T) {
	out, _, err := runMS(t, newForkUpdateCmd, "")
	require.NoError(t, err)
	assert.Contains(t, out, "turned off")
}
