// Model and reasoning-effort selection (local fork):
//
//   glean model            choose a default model and effort (saved; applies to every chat)
//   glean models           list the models available to you
//   glean chat --model X   override the default for one message
//
// This file sorts after schema.go on purpose: Go runs a package's init
// functions in file-name order, and the init below extends the "chat" schema
// that schema.go registers.
package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/briandowns/spinner"
	"github.com/gleanwork/glean-cli/internal/modelpref"
	"github.com/gleanwork/glean-cli/internal/output"
	"github.com/gleanwork/glean-cli/internal/platformchat"
	"github.com/gleanwork/glean-cli/internal/schema"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// Set at build time with -ldflags "-X github.com/gleanwork/glean-cli/cmd.forkBuild=..."
var (
	forkBuild = "local"
	forkRepo  = ""
)

// ---------------------------------------------------------------------------
// glean chat --model / --effort
// ---------------------------------------------------------------------------

// withModelSelection adds --model, --effort, --conversation-id and
// --no-validate to the stock chat command. With no model chosen (Auto), the
// original code path runs unchanged.
func withModelSelection(chat *cobra.Command) *cobra.Command {
	var model, effort, conversationID string
	var noValidate bool

	chat.Flags().StringVar(&model, "model", "", "Model for this message: ID, name, or 'auto' (default: the model chosen with 'glean model')")
	chat.Flags().StringVar(&effort, "effort", "", "Reasoning effort for this message: none, minimal, low, medium, high, xhigh (extra), max")
	chat.Flags().StringVar(&conversationID, "conversation-id", "", "Continue a stored conversation (its ID is printed to stderr after each reply)")
	chat.Flags().BoolVar(&noValidate, "no-validate", false, "Send --model and --effort as typed without checking them against 'glean models'")

	chat.Long += `

Model selection (custom build):
  glean model                                   # choose a default model and effort for every chat
  glean chat "question"                         # uses that default
  glean chat --model <ID or name> "question"    # override for one message
  glean chat --model auto "question"            # let Glean pick, for one message
  glean chat --conversation-id <id> "follow-up" # continue a conversation`

	original := chat.RunE
	chat.RunE = func(cmd *cobra.Command, args []string) error {
		jsonPayload := msStringFlag(cmd, "json")
		var m, e string
		fromPref := false
		switch {
		case cmd.Flags().Changed("model"):
			m, e = strings.TrimSpace(model), effort
			if modelpref.IsAuto(m) {
				m = ""
			}
		case jsonPayload != "":
			// An explicit request body always uses the stock code path.
		default:
			p := modelpref.Effective()
			m, e, fromPref = p.Model, p.Effort, p.Model != ""
			if cmd.Flags().Changed("effort") {
				e = effort
			}
		}

		if m == "" && conversationID == "" {
			if cmd.Flags().Changed("effort") {
				return errors.New("--effort needs a model: pass --model, or choose a default with 'glean model'")
			}
			return original(cmd, args)
		}
		if jsonPayload != "" {
			return errors.New("--json can't be combined with --model or --conversation-id; for raw requests use: glean api /api/chat --method POST --raw-field '{...}'")
		}
		if strings.TrimSpace(e) != "" && m == "" {
			return errors.New("--effort needs a model")
		}

		question := ""
		if len(args) > 0 {
			question = args[0]
		} else {
			q, err := readStdin()
			if err != nil {
				return err
			}
			question = q
		}
		return msRunChat(cmd, question, msChatOptions{
			Model:          m,
			Effort:         e,
			ConversationID: strings.TrimSpace(conversationID),
			Store:          msBoolFlag(cmd, "save", true),
			DryRun:         msBoolFlag(cmd, "dry-run", false),
			// A saved default was validated when it was chosen.
			NoValidate: noValidate || (fromPref && !cmd.Flags().Changed("effort")),
		})
	}
	return chat
}

type msChatOptions struct {
	Model, Effort, ConversationID string
	Store, DryRun, NoValidate     bool
}

func msRunChat(cmd *cobra.Command, question string, o msChatOptions) error {
	ctx := msContext(cmd)
	question = strings.TrimSpace(question)
	if question == "" {
		return errors.New("no message provided")
	}
	effort, err := platformchat.NormalizeEffort(o.Effort)
	if err != nil {
		return err
	}
	if o.ConversationID != "" && !o.Store {
		return errors.New("--conversation-id can't be combined with --save=false")
	}
	store := o.Store
	req := platformchat.ChatRequest{
		Input:           question,
		Stream:          true,
		Store:           &store,
		ConversationID:  o.ConversationID,
		Model:           o.Model,
		ReasoningEffort: effort,
	}
	if o.DryRun {
		return output.WriteJSON(cmd.OutOrStdout(), req)
	}

	c, err := msClient()
	if err != nil {
		return err
	}
	if o.Model != "" && !o.NoValidate {
		models, lerr := c.ListModels(ctx)
		if lerr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "warning: couldn't check the model against your model list (%s); sending it as typed\n", msFirstLine(lerr.Error()))
		} else {
			mdl, rerr := platformchat.ResolveModel(models, o.Model)
			if rerr != nil {
				return rerr
			}
			if cerr := platformchat.CheckEffort(mdl, effort); cerr != nil {
				return cerr
			}
			req.Model = mdl.ID
		}
	}
	return msStream(ctx, cmd, c, req)
}

func msStream(ctx context.Context, cmd *cobra.Command, c *platformchat.Client, req platformchat.ChatRequest) error {
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	var spin *spinner.Spinner
	if msIsTerminal(errOut) {
		spin = spinner.New(spinner.CharSets[14], 100*time.Millisecond, spinner.WithWriter(errOut))
		spin.Prefix = "  "
		spin.Start()
	}
	stopSpin := func() {
		if spin != nil {
			spin.Stop()
			spin = nil
		}
	}
	defer stopSpin()

	printed, endsWithNewline := false, false
	res, err := c.Chat(ctx, req, platformchat.Handlers{
		OnDelta: func(s string) {
			stopSpin()
			_, _ = io.WriteString(out, s)
			printed = true
			endsWithNewline = strings.HasSuffix(s, "\n")
		},
	})
	stopSpin()
	if printed && !endsWithNewline {
		_, _ = io.WriteString(out, "\n")
	}
	if err != nil {
		return fmt.Errorf("chat request failed: %w", err)
	}
	if res != nil && res.ConversationID != "" && req.Store != nil && *req.Store {
		fmt.Fprintf(errOut, "conversation_id: %s\n", res.ConversationID)
	}
	return nil
}

// ---------------------------------------------------------------------------
// glean model
// ---------------------------------------------------------------------------

// NewCmdModel shows or sets the default model and effort.
func NewCmdModel() *cobra.Command {
	var effortFlag string
	var show bool

	cmd := &cobra.Command{
		Use:   "model [auto | <number | ID | name> [effort]]",
		Short: "Choose the default model and reasoning effort for every chat",
		Long: `Choose the model and reasoning effort that every 'glean chat' and full-screen
chat uses until you change it. Inside the full-screen chat, /model does the same.

Run with no arguments for a numbered picker.

Examples:
  glean model                     # numbered picker
  glean model 3 high              # pick model #3 from the picker list, effort high
  glean model "<name or ID>" max  # pick by name or ID
  glean model auto                # go back to letting Glean pick
  glean model --show              # print the current choice`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			cur := modelpref.Effective()
			interactive := len(args) == 0 && !show && (msIsTerminal(os.Stdin) || cmd.InOrStdin() != io.Reader(os.Stdin))

			if show || (len(args) == 0 && !interactive) {
				fmt.Fprintf(out, "Default model: %s\n", cur.Label())
				msWarnEnvOverride(cmd)
				return nil
			}
			if len(args) == 1 && modelpref.IsAuto(args[0]) {
				if err := modelpref.Clear(); err != nil {
					return err
				}
				fmt.Fprintln(out, "Default model: Auto (Glean picks the model)")
				msWarnEnvOverride(cmd)
				return nil
			}

			c, err := msClient()
			if err != nil {
				return err
			}
			all, err := c.ListModels(msContext(cmd))
			if err != nil {
				sel, eff := platformchat.ParseModelArgs(args)
				if len(args) > 0 && !platformchat.IsNumber(sel) {
					// Can't list models: save the exact ID as typed; the server
					// checks it on the next chat.
					if effortFlag != "" {
						eff = effortFlag
					}
					e, nerr := platformchat.NormalizeEffort(eff)
					if nerr != nil {
						return nerr
					}
					p := modelpref.Pref{Model: sel, Effort: e}
					if serr := modelpref.Save(p); serr != nil {
						return fmt.Errorf("saving your model choice: %w", serr)
					}
					fmt.Fprintf(out, "Default model: %s\n", p.Label())
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: not verified, because the model list isn't available (%s)\n", msFirstLine(err.Error()))
					msWarnEnvOverride(cmd)
					return nil
				}
				return msExplainModelsError(err)
			}
			chat := platformchat.ChatModels(all)
			if len(chat) == 0 {
				return errors.New("no chat models are configured for your account")
			}

			var picked *platformchat.Model
			effortInput := effortFlag
			in := bufio.NewReader(cmd.InOrStdin())

			if interactive {
				fmt.Fprintf(out, "Current: %s\n\n", cur.Label())
				msPrintModelTable(out, chat, true)
				fmt.Fprint(out, "\nModel number, name, or 'auto' (Enter keeps the current choice): ")
				line := msReadLine(in)
				switch {
				case line == "":
					fmt.Fprintln(out, "No change.")
					return nil
				case modelpref.IsAuto(line):
					if err := modelpref.Clear(); err != nil {
						return err
					}
					fmt.Fprintln(out, "Default model: Auto (Glean picks the model)")
					return nil
				}
				sel, eff := platformchat.ParseModelArgs(strings.Fields(line))
				if picked, err = platformchat.PickModel(all, sel); err != nil {
					return err
				}
				if effortInput == "" {
					effortInput = eff
				}
				if effortInput == "" && len(picked.Efforts()) > 0 {
					fmt.Fprintf(out, "Reasoning effort [%s] (Enter = model default): ", platformchat.FormatEfforts(picked.Efforts()))
					effortInput = msReadLine(in)
				}
			} else {
				sel, eff := platformchat.ParseModelArgs(args)
				if picked, err = platformchat.PickModel(all, sel); err != nil {
					return err
				}
				if effortInput == "" {
					effortInput = eff
				}
			}

			if strings.EqualFold(strings.TrimSpace(effortInput), "default") {
				effortInput = ""
			}
			effort, err := platformchat.NormalizeEffort(effortInput)
			if err != nil {
				return err
			}
			if err := platformchat.CheckEffort(picked, effort); err != nil {
				return err
			}
			p := modelpref.Pref{Model: picked.ID, DisplayName: picked.DisplayName, Effort: effort}
			if err := modelpref.Save(p); err != nil {
				return fmt.Errorf("saving your model choice: %w", err)
			}
			fmt.Fprintf(out, "Default model: %s\nEvery chat uses it until you run 'glean model' (or /model in the full-screen chat) again.\n", p.Label())
			msWarnEnvOverride(cmd)
			return nil
		},
	}
	cmd.Flags().StringVar(&effortFlag, "effort", "", "Reasoning effort to save with the model")
	cmd.Flags().BoolVar(&show, "show", false, "Print the current choice and exit")
	return cmd
}

// ---------------------------------------------------------------------------
// glean models
// ---------------------------------------------------------------------------

// NewCmdModels lists the models configured for the signed-in user.
func NewCmdModels() *cobra.Command {
	var outputFormat string
	var all bool

	cmd := &cobra.Command{
		Use:   "models",
		Short: "List the models you can choose with 'glean model'",
		Long: `List the models your Glean deployment configures for you, numbered in the
order 'glean model' and /model use, with the reasoning efforts each accepts.

Examples:
  glean models
  glean models --output json
  glean models --all          # include models that can't be used with chat`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := msClient()
			if err != nil {
				return err
			}
			models, err := c.ListModels(msContext(cmd))
			if err != nil {
				return msExplainModelsError(err)
			}
			if all {
				platformchat.SortModels(models)
			} else {
				models = platformchat.ChatModels(models)
			}
			switch outputFormat {
			case "json":
				if models == nil {
					models = []platformchat.Model{}
				}
				return output.WriteJSON(cmd.OutOrStdout(), models)
			case "text":
				if len(models) == 0 {
					fmt.Fprintln(cmd.ErrOrStderr(), "No chat models are configured for your account.")
					return nil
				}
				msPrintModelTable(cmd.OutOrStdout(), models, !all)
				return nil
			default:
				return fmt.Errorf("invalid --output %q: use text or json", outputFormat)
			}
		},
	}
	cmd.Flags().StringVar(&outputFormat, "output", "text", "Output format: text or json")
	cmd.Flags().BoolVar(&all, "all", false, "Include models that can't be used with chat")
	return cmd
}

func msPrintModelTable(w io.Writer, models []platformchat.Model, numbered bool) {
	cur := modelpref.Effective()
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if numbered {
		fmt.Fprintln(tw, "#\tNAME\tMODEL ID\tCREATOR\tREASONING EFFORTS")
	} else {
		fmt.Fprintln(tw, "NAME\tMODEL ID\tCREATOR\tREASONING EFFORTS")
	}
	for i, m := range models {
		efforts := "(not available in chat)"
		if m.ChatCapable() {
			efforts = platformchat.FormatEfforts(m.Efforts())
		}
		name := m.DisplayName
		if m.ID == cur.Model {
			name += " *"
		}
		if numbered {
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\n", i+1, name, m.ID, m.Creator, efforts)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", name, m.ID, m.Creator, efforts)
		}
	}
	_ = tw.Flush()
}

// ---------------------------------------------------------------------------
// glean update (disabled)
// ---------------------------------------------------------------------------

// newForkUpdateCmd replaces `glean update`, which would overwrite this build
// with the stock release.
func newForkUpdateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Show where to get new versions of this custom build",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "This is a custom build of glean with model selection (build %s).\n", forkBuild)
			fmt.Fprintln(out, "'glean update' is turned off so it can't replace this build with the stock release.")
			if forkRepo != "" {
				fmt.Fprintf(out, "New builds: https://github.com/%s/releases/latest\n", forkRepo)
			}
			return nil
		},
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func msClient() (*platformchat.Client, error) {
	c, err := platformchat.NewFromConfig()
	if errors.Is(err, platformchat.ErrNotAuthenticated) {
		return nil, authError(err)
	}
	return c, err
}

func msContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func msExplainModelsError(err error) error {
	var apiErr *platformchat.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("%w\n\nYour sign-in may not include permission to list models. Run 'glean auth login' again;\n"+
				"this build asks for that permission when your Glean server offers it.\n"+
				"If you know a model ID, 'glean chat --model <ID> --no-validate \"question\"' still works", err)
		case http.StatusNotFound:
			return fmt.Errorf("%w\n\nThis Glean instance doesn't expose model listing (a beta API) to you", err)
		}
	}
	return fmt.Errorf("listing models: %w", err)
}

func msWarnEnvOverride(cmd *cobra.Command) {
	if v := strings.TrimSpace(os.Getenv("GLEAN_MODEL")); v != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "note: the GLEAN_MODEL environment variable (%s) overrides the saved choice\n", v)
	}
}

func msReadLine(r *bufio.Reader) string {
	line, _ := r.ReadString('\n')
	return strings.TrimSpace(line)
}

func msStringFlag(cmd *cobra.Command, name string) string {
	v, err := cmd.Flags().GetString(name)
	if err != nil {
		return ""
	}
	return v
}

func msBoolFlag(cmd *cobra.Command, name string, def bool) bool {
	v, err := cmd.Flags().GetBool(name)
	if err != nil {
		return def
	}
	return v
}

func msFirstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func msIsTerminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func init() {
	schema.Register(schema.CommandSchema{
		Command:     "model",
		Description: "Show or set the default chat model and reasoning effort, saved in ~/.glean/model.json and used by every chat until changed.",
		WhenToUse:   "Pin the model and reasoning effort for all later chats, or reset to Auto.",
		Surface:     schema.SurfaceLocal,
		Flags: map[string]schema.FlagSchema{
			"--effort": {Type: "enum", Enum: []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, Description: "Reasoning effort to save with the model"},
			"--show":   {Type: "boolean", Default: false, Description: "Print the current choice"},
		},
		Example: "glean model --show\nglean model \"<model ID>\" high\nglean model auto",
	})
	schema.Register(schema.CommandSchema{
		Command:     "models",
		Description: "List models configured for the caller (GET /api/models, beta) with the reasoning efforts each accepts for chat.",
		WhenToUse:   "Find a model ID and its accepted reasoning efforts before 'glean model' or 'glean chat --model'.",
		Surface:     schema.SurfacePlatform,
		Flags: map[string]schema.FlagSchema{
			"--output": {Type: "enum", Enum: []string{"text", "json"}, Default: "text", Description: "Output format"},
			"--all":    {Type: "boolean", Default: false, Description: "Include models that can't be used with chat"},
		},
		Example: "glean models\nglean models --output json | jq '.[].id'",
	})

	// Extend the chat schema registered in schema.go (which runs first).
	if s, err := schema.Get("chat"); err == nil {
		flags := make(map[string]schema.FlagSchema, len(s.Flags)+4)
		for k, v := range s.Flags {
			flags[k] = v
		}
		flags["--model"] = schema.FlagSchema{Type: "string", Description: "Model ID, name, or 'auto' for this message (default: the model saved with 'glean model')"}
		flags["--effort"] = schema.FlagSchema{Type: "enum", Enum: []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, Description: "Reasoning effort for this message"}
		flags["--conversation-id"] = schema.FlagSchema{Type: "string", Description: "Continue a stored conversation"}
		flags["--no-validate"] = schema.FlagSchema{Type: "boolean", Default: false, Description: "Skip checking --model/--effort against GET /api/models"}
		s.Flags = flags
		s.Example += "\nglean chat --model <MODEL_ID> --effort high \"Summarize our Q1 goals\""
		schema.Register(s)
	}
}
