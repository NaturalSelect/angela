package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"charm.land/log/v2"
	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/app"
	"github.com/NaturalSelect/angela/internal/event"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/ui/anim"
	"github.com/NaturalSelect/angela/internal/ui/spinner"
	"github.com/NaturalSelect/angela/internal/ui/styles"
)

var runCmd = &cobra.Command{
	Aliases: []string{"r"},
	Use:     "run [prompt...]",
	Short:   "Run a single non-interactive prompt",
	Long: `Run a single prompt in non-interactive mode and exit.
Provide text as arguments or on stdin, or attach local PDFs or recordings with --attach.
Text is optional when attaching files.`,
	Example: `
# Run a simple prompt
angela run "Guess my 5 favorite Pokémon"

# Pipe input from stdin
curl https://charm.land | angela run "Summarize this website"

# Ask about a PDF document
angela run --attach report.pdf "Summarize the main findings"

# Send recordings to a model that accepts both audio and video
angela run --attach voice.wav --attach demo.mp4 "Compare the narration to the demo"

# Read from a file
angela run "What is this code doing?" <<< prrr.go

# Redirect output to a file
angela run "Generate a hot README for this project" > MY_HOT_README.md

# Save the final response to a file (stdout still shows the whole conversation)
angela run --output MY_HOT_README.md "Generate a hot README for this project"

# Run in quiet mode (hide the spinner)
angela run --quiet "Generate a README for this project"

# Run in verbose mode (show logs)
angela run --verbose "Generate a README for this project"

# Use the default OS sandbox even if disabled in the global config
angela run --sandbox "Generate a README for this project"

# Run in yolo mode (auto-accept all permissions; use with care). Without
# it, a headless run has no one to answer a prompt and refuses anything
# it cannot already settle on its own.
angela run --yolo "Refactor this package and run the tests"

# Auto-accept file edits only; commands, network, etc. that need
# approval are still refused since there is no one to answer.
angela run --auto-accept-edits "Fix the typos in README.md"

# Continue a previous session
angela run --session {session-id} "Follow up on your last response"

# Continue the most recent session
angela run --continue "Follow up on your last response"

  `,
	RunE: func(cmd *cobra.Command, args []string) (retErr error) {
		defer serveProfiles()()

		var (
			quiet, _      = cmd.Flags().GetBool("quiet")
			verbose, _    = cmd.Flags().GetBool("verbose")
			debug, _      = cmd.Flags().GetBool("debug")
			largeModel, _ = cmd.Flags().GetString("model")
			smallModel, _ = cmd.Flags().GetString("small-model")
			sessionID, _  = cmd.Flags().GetString("session")
			useLast, _    = cmd.Flags().GetBool("continue")
			outputPath, _ = cmd.Flags().GetString("output")
			paths, _      = cmd.Flags().GetStringArray("attach")
		)

		// Cancel on SIGINT or SIGTERM.
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, os.Kill)
		defer cancel()

		prompt := strings.Join(args, " ")

		input, err := readRunStdin()
		if err != nil {
			slog.Error("Failed to read from stdin", "error", err)
			return err
		}

		if prompt == "" && len(input) == 0 && len(paths) == 0 {
			return fmt.Errorf("no prompt provided")
		}

		// NOTE: Resolve before --cwd, but open only under the verified policy.
		if outputPath != "" {
			outputPath, err = runOutputPath(outputPath)
			if err != nil {
				return err
			}
		}

		event.SetNonInteractive(true)

		switch {
		case sessionID != "":
			event.SetContinueBySessionID(true)
		case useLast:
			event.SetContinueLastSession(true)
		}

		ws, cleanup, err := setupLocalWorkspace(cmd)
		if err != nil {
			return err
		}
		defer cleanup()
		resultFile, workerOutput, err := openRunOutput(ctx, ws.App(), outputPath)
		if err != nil {
			return fmt.Errorf("failed to open output file: %w", err)
		}
		if resultFile != nil && resultFile != os.Stdout {
			defer func() { retErr = errors.Join(retErr, resultFile.Close()) }()
		}

		event.AppInitialized()

		cfg := ws.Config()
		if !cfg.IsConfigured() {
			return fmt.Errorf("no providers configured - please run 'angela' to set up a provider interactively")
		}

		if verbose {
			logToStderr(debug)
		}

		if sessionID != "" {
			sess, err := resolveSessionID(ctx, ws.App().Sessions, sessionID)
			if err != nil {
				return err
			}
			sessionID = sess.ID
		}

		var newSpinner app.SpinnerFunc
		if !quiet && !verbose {
			t := styles.AngelaTeal()
			newSpinner = func(ctx context.Context, cancel context.CancelFunc) app.Spinner {
				return spinner.New(ctx, cancel, anim.Settings{
					Size:        10,
					Label:       "Generating",
					GradColorA:  t.WorkingGradFromColor,
					GradColorB:  t.WorkingGradToColor,
					CycleColors: true,
				})
			}
		}

		policy := ws.TranslationPolicy()
		if policy.Warning != "" && !slices.Contains(ws.StartupWarnings(), policy.Warning) {
			fmt.Fprintln(cmd.ErrOrStderr(), "warning:", policy.Warning)
		}
		files, err := ws.App().ReadAttachments(ctx, paths)
		if err != nil {
			return fmt.Errorf("--attach: %w", err)
		}
		prompt, attachments := runPrompt(prompt, input, policy.Enabled, files...)
		final, err := ws.App().RunNonInteractive(ctx, os.Stdout, prompt, largeModel, smallModel, newSpinner, sessionID, useLast, attachments...)
		if workerOutput && err == nil {
			_, err = ws.App().Worker.Call(context.WithoutCancel(ctx), "app.saveOutput", []byte(final))
			if err == nil {
				warnEmptyResult(cmd.ErrOrStderr(), outputPath, final)
			}
			return err
		}
		return saveRunResult(resultFile, final, err, cmd.ErrOrStderr())
	},
}

func openRunOutput(ctx context.Context, a *app.App, path string) (file *os.File, inWorker bool, err error) {
	if path == "" {
		return nil, false, nil
	}
	// NOTE: Only the caller owns stdout. The worker's stdout is private.
	if runtime.GOOS != "windows" && path == "/dev/stdout" {
		return os.Stdout, false, nil
	}
	if worker := a.Worker; worker != nil {
		_, err := worker.Call(ctx, "app.openOutput", []byte(path))
		return nil, true, err
	}
	file, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE, 0o644)
	return file, false, err
}

// NOTE: Anchor before --cwd without cleaning. Unix follows a symlink
// before resolving a subsequent .. component.
func runOutputPath(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	if runtime.GOOS == "windows" {
		// NOTE: Windows also has drive-relative and rooted paths.
		return filepath.Abs(path)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(cwd, "/") + "/" + path, nil
}

func runPrompt(prompt string, input []byte, translate bool, files ...message.Attachment) (string, []message.Attachment) {
	if len(input) == 0 {
		return prompt, files
	}
	if !translate {
		return string(input) + "\n\n" + prompt, files
	}
	if prompt == "" {
		return string(input), files
	}
	stdin := message.Attachment{FileName: "stdin", MimeType: "text/plain", Content: input}
	return prompt, append([]message.Attachment{stdin}, files...)
}

func init() {
	runCmd.Flags().StringArray("attach", nil, "Attach a local PDF (.pdf), audio (.wav, .mp3, .m4a, .ogg, .weba) or video (.mp4, .webm); repeat for multiple files")
	runCmd.Flags().BoolP("quiet", "q", false, "Hide spinner")
	runCmd.Flags().BoolP("verbose", "v", false, "Show logs on stderr; combine with --debug for debug level")
	runCmd.Flags().StringP("output", "o", "", "Replace this file with the final response when the run succeeds; stdout still streams the whole conversation")
	runCmd.Flags().StringP("model", "m", "", "Model to use. Accepts 'model' or 'provider/model' to disambiguate models with the same name across providers")
	runCmd.Flags().String("small-model", "", "Small model to use. If not provided, uses the default small model for the provider")
	runCmd.Flags().StringP("session", "s", "", "Continue a previous session by ID")
	runCmd.Flags().BoolP("continue", "C", false, "Continue the most recent session")
	runCmd.MarkFlagsMutuallyExclusive("session", "continue")
	addSandboxFlags(runCmd)
	addTranslationFlag(runCmd)
}

// saveRunResult replaces the contents of f with a successful run's final
// response. A failed or cancelled run leaves f as it was, because its error
// already tells a script not to use the file. A successful run always
// rewrites f, so a zero exit status never leaves an earlier run's text
// behind as if it were this one's. A run that finished with nothing to say
// empties f and warns on warn. A nil f means --output was not given.
func saveRunResult(f *os.File, final string, runErr error, warn io.Writer) error {
	if runErr != nil || f == nil {
		return runErr
	}
	if err := app.WriteRunOutput(f, final); err != nil {
		return err
	}
	warnEmptyResult(warn, f.Name(), final)
	return nil
}

func warnEmptyResult(warn io.Writer, path, final string) {
	if strings.TrimSpace(final) == "" {
		fmt.Fprintf(warn, "Warning: the run produced no final response, so %s was left empty\n", path)
	}
}

// logToStderr sends logs to stderr, where a headless run's stdout is
// usually already redirected to capture the answer.
//
// It replaces the handler angelalog.Setup installed rather than adding to
// it, so the level has to be restated here: reading --debug from the flag
// is what keeps `--debug --verbose` from showing less than --debug alone.
func logToStderr(debug bool) {
	level := log.InfoLevel
	if debug {
		level = log.DebugLevel
	}
	slog.SetDefault(slog.New(log.NewWithOptions(os.Stderr, log.Options{Level: level})))
}
