package acp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/message"
)

const (
	defaultCompletionGrace = 10 * time.Second
	maxAttachmentBytes     = 5 * 1024 * 1024
)

func (a *Agent) Prompt(ctx context.Context, req protocol.PromptRequest) (protocol.PromptResponse, error) {
	s, ok := a.reg.get(req.SessionID)
	if !ok {
		return protocol.PromptResponse{}, notFound("session %s not found", req.SessionID)
	}
	ws, _ := a.current()
	return a.runTurn(ctx, ws, s, req)
}

func (a *Agent) Cancel(_ context.Context, req protocol.CancelRequest) error {
	if s, ok := a.reg.get(req.SessionID); ok {
		ws, _ := a.current()
		cancelTurn(ws, s)
	}
	return nil
}

func cancelTurn(ws Workspace, s *liveSession) {
	s.signalCancelled()
	ws.AgentCancel(s.id)
}

func (a *Agent) runTurn(ctx context.Context, ws Workspace, s *liveSession, req protocol.PromptRequest) (protocol.PromptResponse, error) {
	// NOTE: The reservation comes first, so a cancel that lands while the
	// turn is still being set up, or while the run waits on MCP servers, is
	// recorded against it instead of being dropped.
	accept := ws.AgentBeginAccepted(ctx, s.id)
	cancelsBefore := s.cancelCount()

	active := s.activeAgent(ctx, ws)
	text, attachments, err := promptInput(req.Prompt, active.CatwalkCfg.SupportsImages)
	if err != nil {
		accept.Close()
		return protocol.PromptResponse{}, err
	}
	exp, err := a.catalog.expandCommand(ctx, s.id, text)
	if err != nil {
		accept.Close()
		return protocol.PromptResponse{}, err
	}
	if exp.act != nil {
		accept.Close()
		resp, err := runAction(ctx, a.client, s, exp, cancelsBefore)
		if err == nil && exp.command == "reload" && resp.StopReason == protocol.StopReasonEndTurn {
			a.reg.invalidateAgents()
			a.catalog.invalidateLocal()
		}
		// NOTE: A failed action never hands off to its queue. If the
		// session is still busy the action did not own it, so the run that
		// does will hand off to those prompts and they must stay.
		if err != nil && !ws.AgentIsSessionBusy(s.id) {
			ws.AgentClearQueue(s.id)
		}
		return resp, err
	}
	text = exp.text
	attachments = append(attachments, exp.attachments...)

	runID := uuid.NewString()
	t := s.expect(runID)
	defer s.forget(runID)

	results, err := ws.AgentSubmit(agent.WithRunID(ctx, runID), accept, s.id, text, attachments...)
	if err != nil {
		accept.Close()
		return resultOf(err)
	}

	var reconcile chan<- turnEnd
	var graceDone <-chan time.Time
	cancelled := t.cancelled
	terminal := turnEnd{rc: notify.RunComplete{Cancelled: true}}
	for {
		select {
		case end := <-t.done:
			return stopReasonOf(end)
		case result, ok := <-results:
			if !ok {
				return protocol.PromptResponse{}, internalError("run ended without a result")
			}
			if result.SessionID == "" {
				return resultOf(result.Err)
			}
			results = nil
			terminal = turnEnd{rc: result.RunComplete, finish: result.FinishReason}
			if terminal.rc.Error != "" && !terminal.rc.Cancelled {
				ws.AgentClearQueue(s.id)
			}
			reconcile = a.completions
		case reconcile <- terminal:
			reconcile = nil
		case <-cancelled:
			cancelled = nil
		case <-graceDone:
			slog.Warn("Run completion timed out", "session_id", s.id, "run_id", runID)
			return stopReasonOf(terminal)
		case <-ctx.Done():
			return protocol.PromptResponse{}, ctx.Err()
		case <-a.ctx.Done():
			return protocol.PromptResponse{}, a.ctx.Err()
		}
		if graceDone == nil {
			graceDone = time.After(a.completionGrace)
		}
	}
}

// runAction carries out a built-in command that answers by itself, then
// shows its reply as the agent's message.
//
// NOTE: The action is registered as a turn so session/cancel reaches it. A
// cancel ends the action's context, which stops a compaction part-way. One
// that landed before the action registered is told apart by the cancel
// count, and the action is then not started at all.
func runAction(ctx context.Context, c protocol.Client, s *liveSession, exp expansion, cancelsBefore int) (protocol.PromptResponse, error) {
	runID := uuid.NewString()
	t := s.expect(runID)
	defer s.forget(runID)

	if s.cancelCount() > cancelsBefore {
		return protocol.PromptResponse{StopReason: protocol.StopReasonCancelled}, nil
	}

	actCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-t.cancelled:
			stop()
		case <-actCtx.Done():
		}
	}()

	reply, err := exp.act(actCtx)
	select {
	case <-t.cancelled:
		return protocol.PromptResponse{StopReason: protocol.StopReasonCancelled}, nil
	default:
	}
	if ctx.Err() != nil {
		return protocol.PromptResponse{}, ctx.Err()
	}
	if err != nil {
		return protocol.PromptResponse{}, builtinError(exp.command, err)
	}
	if strings.TrimSpace(reply) != "" {
		note := protocol.SessionNotification{
			SessionID: s.id,
			Update:    protocol.AgentMessageChunk{Content: protocol.TextBlock{Text: reply}},
		}
		if err := c.SessionUpdate(ctx, note); err != nil {
			slog.Warn("Failed to send command reply", "session_id", s.id, "error", err)
		}
	}
	return protocol.PromptResponse{StopReason: protocol.StopReasonEndTurn}, nil
}

func runError(err error) error {
	return internalError("%v", err)
}

func resultOf(err error) (protocol.PromptResponse, error) {
	switch {
	case err == nil:
		return protocol.PromptResponse{StopReason: protocol.StopReasonEndTurn}, nil
	case errors.Is(err, context.Canceled):
		return protocol.PromptResponse{StopReason: protocol.StopReasonCancelled}, nil
	default:
		return protocol.PromptResponse{}, runError(err)
	}
}

// stopReasonOf prefers cancellation over an error: the protocol wants a
// cancelled turn to finish normally.
//
// NOTE: Angela has no turn limit, so max_turn_requests never occurs.
func stopReasonOf(end turnEnd) (protocol.PromptResponse, error) {
	switch {
	case end.rc.Cancelled:
		return protocol.PromptResponse{StopReason: protocol.StopReasonCancelled}, nil
	case end.rc.Error != "":
		return protocol.PromptResponse{}, internalError("%s", end.rc.Error)
	case end.rc.Truncated:
		return protocol.PromptResponse{StopReason: protocol.StopReasonMaxTokens}, nil
	case end.finish == message.FinishReasonContentFilter:
		return protocol.PromptResponse{StopReason: protocol.StopReasonRefusal}, nil
	default:
		return protocol.PromptResponse{StopReason: protocol.StopReasonEndTurn}, nil
	}
}

// promptInput turns the editor's content blocks into prompt text and
// attachments.
//
// NOTE: An image the model cannot accept is an error here. Angela would
// otherwise drop it silently and the user would think the model saw it.
func promptInput(blocks []protocol.ContentBlock, supportsImages bool) (string, []message.Attachment, error) {
	var (
		texts       []string
		links       []string
		attachments []message.Attachment
		images      int
	)
	for _, block := range blocks {
		switch b := block.(type) {
		case protocol.TextBlock:
			texts = append(texts, b.Text)
		case protocol.ImageBlock:
			if !supportsImages {
				return "", nil, invalidParams("the current model does not accept images")
			}
			if len(b.Data) > maxAttachmentBytes {
				return "", nil, invalidParams("image exceeds the %d MiB limit", maxAttachmentBytes>>20)
			}
			images++
			attachments = append(attachments, message.Attachment{
				FileName: fmt.Sprintf("image-%d.%s", images, imageExtension(b.MIMEType)),
				MimeType: b.MIMEType,
				Content:  b.Data,
			})
		case protocol.ResourceBlock:
			att, link, err := resourceInput(b, supportsImages)
			if err != nil {
				return "", nil, err
			}
			if link != "" {
				links = append(links, link)
			} else {
				attachments = append(attachments, att)
			}
		case protocol.ResourceLinkBlock:
			links = append(links, "@"+resourcePath(b.URI))
		}
	}

	prompt := strings.Join(append(texts, links...), "\n")
	if strings.TrimSpace(prompt) == "" && len(attachments) == 0 {
		return "", nil, invalidParams("the prompt is empty")
	}
	return prompt, attachments, nil
}

// resourceInput attaches an embedded resource when Angela can read its type
// inline, and otherwise leaves the model a reference to open itself.
func resourceInput(b protocol.ResourceBlock, supportsImages bool) (message.Attachment, string, error) {
	mime := cmp.Or(b.MIMEType, "text/plain")
	content := b.Blob
	if content == nil {
		content = []byte(b.Text)
	}

	isImage := strings.HasPrefix(mime, "image/")
	if !isImage && !strings.HasPrefix(mime, "text/") {
		return message.Attachment{}, "@" + resourcePath(b.URI), nil
	}
	if isImage && !supportsImages {
		return message.Attachment{}, "", invalidParams("the current model does not accept images")
	}
	if len(content) > maxAttachmentBytes {
		return message.Attachment{}, "", invalidParams("%s exceeds the %d MiB limit", b.URI, maxAttachmentBytes>>20)
	}

	path := resourcePath(b.URI)
	return message.Attachment{
		FilePath: path,
		FileName: baseName(path),
		MimeType: mime,
		Content:  content,
	}, "", nil
}

func resourcePath(uri string) string {
	return fileURIPath(uri, runtime.GOOS == "windows")
}

// fileURIPath turns a file:// URI into a path the tools can open.
//
// NOTE: Windows editors send file:///C:/proj/main.go, whose URL path is
// /C:/proj/main.go. Windows treats a leading slash as absolute, so left
// alone the path would point at the current drive's root instead of C:.
func fileURIPath(uri string, windows bool) string {
	if !strings.HasPrefix(uri, "file://") {
		return uri
	}
	u, err := url.Parse(uri)
	if err != nil || u.Path == "" {
		return uri
	}
	if !windows {
		return u.Path
	}

	path := u.Path
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' && isASCIILetter(path[1]) {
		path = path[1:]
	} else if u.Host != "" && u.Host != "localhost" {
		path = "//" + u.Host + path
	}
	return strings.ReplaceAll(path, "/", `\`)
}

func isASCIILetter(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func baseName(path string) string {
	if i := strings.LastIndexAny(path, `/\`); i >= 0 {
		return path[i+1:]
	}
	return path
}

func imageExtension(mime string) string {
	switch ext := strings.TrimPrefix(mime, "image/"); ext {
	case "jpeg":
		return "jpg"
	case "":
		return "img"
	default:
		return strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, ext)
	}
}
