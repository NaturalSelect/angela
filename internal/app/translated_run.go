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
	output, warnings              io.Writer
	messages                      message.Service
	sessionID, after, endID       string
	lastID, lastText, lastWorking string
}

// NOTE: Events can be dropped. The ordered transcript is authoritative.
func (o *translatedRunOutput) pending(ctx context.Context, through string) ([]message.Message, error) {
	if o.after != "" && (o.after == through || o.after == o.endID) {
		return nil, nil
	}
	rows, err := o.messages.ListSince(ctx, o.sessionID, o.after)
	if err != nil {
		return nil, err
	}
	if o.after != "" {
		if len(rows) == 0 || rows[0].ID != o.after {
			return nil, message.ErrCursorNotFound
		}
		rows = rows[1:]
	}
	if through == "" {
		return rows, nil
	}
	end := slices.IndexFunc(rows, func(m message.Message) bool { return m.ID == through || m.ID == o.endID })
	if end < 0 || rows[end].ID != through {
		return nil, nil
	}
	return rows[:end+1], nil
}

func (o *translatedRunOutput) flush(ctx context.Context, through string, cancelled bool) error {
	rows, err := o.pending(ctx, through)
	if err != nil {
		return err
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
			o.lastID, o.lastText, o.lastWorking = msg.ID, text, msg.Content().Text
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
	waitCtx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	var result agent.RunResult
	var settled chan error
	var cancelled bool
loop:
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			msg := ev.Payload
			if ev.Type == message.TranslationEvent && msg.SessionID == o.sessionID && msg.Role == message.Assistant && msg.Translation != "" && ctx.Err() == nil {
				stopSpinner()
				// NOTE: FIFO means every preceding reply has settled, even on failure.
				if err := o.flush(ctx, msg.ID, false); err != nil {
					return "", err
				}
			}
		case result = <-done:
			done = nil
			o.endID = result.MessageID
			if result.Cancelled || errors.Is(result.Err, context.Canceled) || errors.Is(result.Err, agent.ErrRequestCancelled) || ctx.Err() != nil {
				cancelled = true
				break loop
			}
			// NOTE: Keep streaming earlier replies while the last one translates.
			settled = make(chan error, 1)
			go func() { settled <- coord.WaitForTranslations(waitCtx, o.sessionID) }()
		case waitErr := <-settled:
			cancelled = waitErr != nil || ctx.Err() != nil
			break loop
		case <-ctx.Done():
			cancelled = true
			break loop
		}
	}
	stopSpinner()
	return o.finish(ctx, result, cancelled)
}

func (o *translatedRunOutput) finish(ctx context.Context, result agent.RunResult, cancelled bool) (string, error) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if cancelled {
		if err := o.messages.FlushAll(readCtx); err != nil {
			return "", err
		}
	}
	if err := o.flush(readCtx, o.endID, cancelled); err != nil {
		return "", err
	}
	if cancelled {
		return "", agent.ErrRequestCancelled
	}
	if result.Truncated && result.Err == nil {
		return "", agent.ErrOutputTruncated
	}
	final, err := finalResponseText(result.Result, result.Err)
	if err != nil {
		return "", err
	}
	// NOTE: A tool-only last step can return the previous step's text.
	if o.lastID != "" && (o.lastID == o.endID || final == o.lastWorking) {
		return o.lastText, nil
	}
	if o.lastID == "" && final != "" {
		if err := writeRunOutput(o.output, final); err != nil {
			return "", err
		}
	}
	return final, nil
}
