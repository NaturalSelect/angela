package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/charmbracelet/x/ansi"
)

func writeRunOutput(output io.Writer, text string) error {
	n, err := io.WriteString(output, text)
	if err == nil && n != len(text) {
		err = io.ErrShortWrite
	}
	if err != nil {
		return fmt.Errorf("failed to write run output: %w", err)
	}
	return nil
}

type translatedRunOutput struct {
	output, warnings io.Writer
	messages         message.Service
	sessionID, after string
	lastID, lastText string
}

// NOTE: Events can be dropped. The ordered transcript is authoritative.
func (o *translatedRunOutput) flush(ctx context.Context, through string, cancelled bool) error {
	if through != "" && through == o.after {
		return nil
	}
	rows, err := o.messages.ListSince(ctx, o.sessionID, o.after)
	if err != nil {
		return err
	}
	if o.after != "" {
		if len(rows) == 0 || rows[0].ID != o.after {
			return message.ErrCursorNotFound
		}
		rows = rows[1:]
	}
	if through != "" {
		end := slices.IndexFunc(rows, func(m message.Message) bool { return m.ID == through })
		if end < 0 {
			return nil
		}
		rows = rows[:end+1]
	}
	for _, msg := range rows {
		o.after = msg.ID
		if msg.IsSummaryMessage || strings.TrimSpace(msg.Content().Text) == "" {
			continue
		}
		switch msg.Role {
		case message.User:
			if !cancelled && msg.Translation == "" && agent.IsTranslatablePrompt(msg) {
				fmt.Fprintln(o.warnings, "Input translation failed. Sent the original message.")
			}
		case message.Assistant:
			if !cancelled && msg.Translation == "" {
				fmt.Fprintln(o.warnings, "Reply translation failed. Showing the original message.")
			}
			text := msg.DisplayText(!cancelled)
			if o.lastID != "" && !strings.HasSuffix(o.lastText, "\n") {
				if err := writeRunOutput(o.output, "\n"); err != nil {
					return err
				}
			}
			if err := writeRunOutput(o.output, text); err != nil {
				return err
			}
			o.lastID, o.lastText = msg.ID, text
		}
	}
	return nil
}

func (o *translatedRunOutput) stream(ctx context.Context, coord agent.Coordinator, events <-chan pubsub.Event[message.Message], done <-chan agent.RunResult, stopSpinner func(), progress bool) (final string, err error) {
	if progress {
		fmt.Fprint(o.warnings, ansi.SetIndeterminateProgressBar)
		defer fmt.Fprint(o.warnings, ansi.ResetProgressBar)
	}
	defer func() {
		if writeErr := writeRunOutput(o.output, "\n"); err == nil && writeErr != nil {
			final, err = "", writeErr
		}
	}()
	var result agent.RunResult
loop:
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			msg := ev.Payload
			if msg.SessionID == o.sessionID && msg.Role == message.Assistant && msg.Translation != "" && !msg.IsSummaryMessage && ctx.Err() == nil {
				stopSpinner()
				// NOTE: FIFO means every preceding reply has settled, even on failure.
				if err := o.flush(ctx, msg.ID, false); err != nil {
					return "", err
				}
			}
		case result = <-done:
			break loop
		case <-ctx.Done():
			break loop
		}
	}
	cancelled := result.Cancelled || errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, agent.ErrRequestCancelled) || ctx.Err() != nil
	if !cancelled {
		cancelled = coord.WaitForTranslations(ctx, o.sessionID) != nil
	}
	stopSpinner()
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := o.flush(readCtx, result.MessageID, cancelled); err != nil {
		return "", err
	}
	if cancelled {
		return "", agent.ErrRequestCancelled
	}
	if result.Truncated && result.Err == nil {
		return "", agent.ErrOutputTruncated
	}
	final, err = finalResponseText(result.Result, result.Err)
	if err == nil && o.lastID != "" && (o.lastID == result.MessageID || result.MessageID == "") {
		final = o.lastText
	}
	return final, err
}
