package tui

// Local fork: /model in the full-screen chat, and sending turns through the
// Platform Chat API when a model is chosen. With no model chosen (Auto), the
// stock code path in callAPI runs unchanged.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/gleanwork/api-client-go/models/components"
	"github.com/gleanwork/glean-cli/internal/modelpref"
	"github.com/gleanwork/glean-cli/internal/platformchat"
)

const (
	surfaceClassic  = "classic"
	surfacePlatform = "platform"
)

var (
	// chatSurface records which API issued each model's m.chatID, so a
	// conversation ID is never sent to the other API after a model change.
	surfaceMu   sync.Mutex
	chatSurface = map[*Model]string{}

	modelsMu    sync.Mutex
	modelsCache []platformchat.Model
)

func (m *Model) tuiModels() ([]platformchat.Model, error) {
	modelsMu.Lock()
	defer modelsMu.Unlock()
	if len(modelsCache) > 0 {
		return modelsCache, nil
	}
	c, err := platformchat.NewClient(m.cfg)
	if err != nil {
		return nil, err
	}
	ctx := m.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	all, err := c.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	modelsCache = all
	return all, nil
}

func envOverrideNote() string {
	if v := strings.TrimSpace(os.Getenv("GLEAN_MODEL")); v != "" {
		return "\nNote: the GLEAN_MODEL environment variable (" + v + ") overrides this choice."
	}
	return ""
}

// handleModelSlash implements /model.
//
//	/model                         list models (numbered) and show the current choice
//	/model <number|name> [effort]  choose a model (and effort); saved for future chats
//	/model effort <level|default>  change only the effort
//	/model auto                    let Glean pick
func (m *Model) handleModelSlash(args []string) (tea.Model, tea.Cmd) {
	cur := modelpref.Effective()

	if len(args) == 1 && modelpref.IsAuto(args[0]) {
		if err := modelpref.Clear(); err != nil {
			m.addSystemMessage("Couldn't save the model choice: " + err.Error())
			return m, nil
		}
		m.addSystemMessage("Model set to Auto. Glean picks the model for each chat." + envOverrideNote())
		return m, nil
	}

	all, err := m.tuiModels()
	if err != nil {
		sel, eff := platformchat.ParseModelArgs(args)
		if len(args) > 0 && !strings.EqualFold(args[0], "effort") && !platformchat.IsNumber(sel) {
			// Can't list models (for example, the sign-in lacks that permission):
			// save the exact ID as typed; the server checks it on the next chat.
			p := modelpref.Pref{Model: sel, Effort: eff}
			if serr := modelpref.Save(p); serr != nil {
				m.addSystemMessage("Couldn't save the model choice: " + serr.Error())
				return m, nil
			}
			m.addSystemMessage("Model set to " + p.Label() + " (not verified: couldn't list models: " + friendlyError(err) + ")." + envOverrideNote())
			return m, nil
		}
		m.addSystemMessage("Current model: " + cur.Label() + "\nCouldn't list models: " + friendlyError(err))
		return m, nil
	}

	if len(args) == 0 {
		chat := platformchat.ChatModels(all)
		var sb strings.Builder
		sb.WriteString("Current model: " + cur.Label() + "\n")
		for i, md := range chat {
			marker := " "
			if md.ID == cur.Model {
				marker = "*"
			}
			fmt.Fprintf(&sb, "  %s %2d. %s  (%s)  efforts: %s\n", marker, i+1, md.DisplayName, md.ID, platformchat.FormatEfforts(md.Efforts()))
		}
		sb.WriteString("Type /model <number or name> [effort], /model effort <level>, or /model auto")
		m.addSystemMessage(sb.String())
		return m, nil
	}

	var picked *platformchat.Model
	effort := ""
	if strings.EqualFold(args[0], "effort") {
		if len(args) < 2 {
			m.addSystemMessage("Usage: /model effort none | minimal | low | medium | high | xhigh | max | default")
			return m, nil
		}
		if cur.Model == "" {
			m.addSystemMessage("Choose a model first: /model <number or name>")
			return m, nil
		}
		picked, err = platformchat.ResolveModel(all, cur.Model)
		if err == nil && !strings.EqualFold(args[1], "default") {
			effort, err = platformchat.NormalizeEffort(args[1])
		}
	} else {
		sel, eff := platformchat.ParseModelArgs(args)
		effort = eff
		picked, err = platformchat.PickModel(all, sel)
	}
	if err == nil {
		err = platformchat.CheckEffort(picked, effort)
	}
	if err != nil {
		m.addSystemMessage(err.Error())
		return m, nil
	}

	p := modelpref.Pref{Model: picked.ID, DisplayName: picked.DisplayName, Effort: effort}
	if err := modelpref.Save(p); err != nil {
		m.addSystemMessage("Couldn't save the model choice: " + err.Error())
		return m, nil
	}
	m.addSystemMessage("Model set to " + p.Label() + ". It's used for this and future chats." + envOverrideNote())
	return m, nil
}

// platformCallAPI sends the turn through POST /api/chat when a model is
// chosen. It returns nil when the stock path should run instead.
func (m *Model) platformCallAPI() tea.Cmd {
	pref := modelpref.Effective()
	surface := surfaceClassic
	if pref.Model != "" {
		surface = surfacePlatform
	}
	surfaceMu.Lock()
	prev := chatSurface[m]
	chatSurface[m] = surface
	surfaceMu.Unlock()
	if m.chatID != nil && prev != "" && prev != surface {
		m.chatID = nil // that conversation ID belongs to the other API
	}
	if pref.Model == "" {
		return nil
	}

	effort, err := platformchat.NormalizeEffort(pref.Effort)
	if err != nil {
		effort = ""
	}
	var input any
	if m.chatID != nil && len(m.conversationMsgs) > 0 {
		input = chatMessageText(m.conversationMsgs[len(m.conversationMsgs)-1])
	} else {
		msgs := toInputMessages(m.conversationMsgs)
		if len(msgs) == 1 {
			input = msgs[0].Content
		} else if len(msgs) > 1 {
			input = msgs
		}
	}

	ch := make(chan tea.Msg, 32)
	m.streamCh = ch
	if input == nil || input == "" {
		go func() {
			defer close(ch)
			ch <- streamCompleteMsg{err: fmt.Errorf("nothing to send")}
		}()
		return listenStreamCh(ch)
	}

	conv := ""
	if m.chatID != nil {
		conv = *m.chatID
	}
	store := true
	req := platformchat.ChatRequest{
		Input:           input,
		Store:           &store,
		ConversationID:  conv,
		Model:           pref.Model,
		ReasoningEffort: effort,
	}
	label := pref.DisplayName
	if label == "" {
		label = pref.Model
	}
	cfg, ctx := m.cfg, m.ctx
	if ctx == nil {
		ctx = context.Background()
	}

	go func() {
		defer close(ch)
		start := time.Now()
		c, err := platformchat.NewClient(cfg)
		if err != nil {
			ch <- streamCompleteMsg{err: err}
			return
		}
		res, err := c.Chat(ctx, req, platformchat.Handlers{
			OnDelta: func(s string) { ch <- streamContentMsg{content: s} },
			OnProgress: func(t string) {
				if stage, detail := parseStageText(t); stage != "" {
					ch <- streamStageMsg{stage: stage, detail: detail}
				}
			},
		})
		if err != nil {
			ch <- streamCompleteMsg{err: err}
			return
		}
		var chatID *string
		if res.ConversationID != "" {
			id := res.ConversationID
			chatID = &id
		}
		sources := make([]Source, 0, len(res.Sources))
		for _, s := range res.Sources {
			sources = append(sources, Source{Title: s.Title, URL: s.URL, Datasource: s.Datasource})
		}
		elapsed := fmt.Sprintf("%ds · %s", int(time.Since(start).Round(time.Second).Seconds()), label)
		ch <- streamCompleteMsg{text: res.Text, sources: sources, chatID: chatID, elapsed: elapsed}
	}()
	return listenStreamCh(ch)
}

func chatMessageText(msg components.ChatMessage) string {
	var sb strings.Builder
	for _, f := range msg.Fragments {
		if f.Text != nil {
			sb.WriteString(*f.Text)
		}
	}
	return sb.String()
}

// toInputMessages converts the TUI's history into Platform chat input,
// ending on the latest user message.
func toInputMessages(msgs []components.ChatMessage) []platformchat.InputMessage {
	var out []platformchat.InputMessage
	for _, msg := range msgs {
		text := strings.TrimSpace(chatMessageText(msg))
		if text == "" {
			continue
		}
		role := "ASSISTANT"
		if msg.Author != nil && *msg.Author == components.AuthorUser {
			role = "USER"
		}
		out = append(out, platformchat.InputMessage{Role: role, Content: text})
	}
	for len(out) > 0 && out[len(out)-1].Role != "USER" {
		out = out[:len(out)-1]
	}
	return out
}
