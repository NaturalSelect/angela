package acp

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/NaturalSelect/angela/internal/acp/protocol"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/question"
)

const (
	permAllowOnce    = "allow_once"
	permAllowAlways  = "allow_always"
	permReject       = "reject"
	permRejectAlways = "reject_always"

	otherSuffix = "__other"
)

// diffPreviewer is implemented by the permission parameters of every tool
// that edits a file.
type diffPreviewer interface {
	DiffPreview() (filePath, oldContent, newContent string)
}

func (p *pump) onPermission(ctx context.Context, req permission.PermissionRequest) {
	if req.Resolved() {
		return
	}
	s, ok := p.route(ctx, req.SessionID)
	if !ok {
		p.ws.PermissionDeny(req)
		return
	}

	toolCallID := req.ToolCallID
	if req.SessionID != s.id {
		s.pendingChildren[req.SessionID] = struct{}{}
		toolCallID = childToolCallID(req.SessionID, req.ToolCallID)
	}
	if _, announced := s.history(req.SessionID).lookupCall(req.ToolCallID); !announced {
		p.reconcile(ctx, s, req.SessionID)
	}

	go func() {
		askCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-req.Done:
				cancel()
			case <-askCtx.Done():
			}
		}()
		resp, err := p.client.RequestPermission(askCtx, permissionRequestFor(s.id, toolCallID, req, p.cwd))
		if req.Resolved() {
			return
		}
		switch {
		case err != nil || resp.Cancelled:
			p.ws.PermissionDeny(req)
		case resp.OptionID == permAllowOnce:
			p.ws.PermissionGrant(req)
		case resp.OptionID == permAllowAlways:
			p.ws.PermissionGrantPersistent(req)
		case resp.OptionID == permRejectAlways:
			p.ws.PermissionDenyPersistent(req)
		default:
			p.ws.PermissionDeny(req)
		}
	}()
}

// NOTE: A denial without a reason ends the turn, as it does in the
// terminal UI. Both always options last for this process and session tree
// only, because Angela stores no permanent rule from a prompt. A forced
// request never stores a grant, so it offers no "always allow", but a
// refusal for the session still holds and stays on offer.
func permissionRequestFor(sessionID, toolCallID string, req permission.PermissionRequest, cwd string) protocol.PermissionRequest {
	call := protocol.ToolCallUpdate{
		ID:       toolCallID,
		Title:    new(cmp.Or(req.Description, req.ToolName)),
		RawInput: req.Params,
	}
	var text string
	switch params := req.Params.(type) {
	case diffPreviewer:
		path, oldContent, newContent := params.DiffPreview()
		call.Content = fileDiff(cwd, path, oldContent == "", oldContent, newContent)
	case tools.BashPermissionsParams:
		call.Title = new(cmp.Or(firstLine(params.Command), req.ToolName))
		text = params.Command
	case string:
		text = params
		if json.Valid([]byte(params)) {
			call.RawInput = json.RawMessage(params)
		}
	default:
		if params != nil {
			if data, err := json.MarshalIndent(params, "", "  "); err == nil {
				text = string(data)
			}
		}
	}
	if text != "" {
		call.Content = []protocol.ToolCallContent{protocol.ToolContent{Block: protocol.TextBlock{Text: text}}}
	}
	options := []protocol.PermissionOption{
		{ID: permAllowOnce, Name: "Allow", Kind: protocol.PermissionKindAllowOnce},
	}
	if !req.Forced {
		options = append(options, protocol.PermissionOption{
			ID: permAllowAlways, Name: "Always allow (this session)", Kind: protocol.PermissionKindAllowAlways,
		})
	}
	options = append(
		options,
		protocol.PermissionOption{ID: permReject, Name: "Deny", Kind: protocol.PermissionKindRejectOnce},
		protocol.PermissionOption{ID: permRejectAlways, Name: "Always deny (this session)", Kind: protocol.PermissionKindRejectAlways},
	)
	return protocol.PermissionRequest{
		SessionID: sessionID,
		ToolCall:  call,
		Options:   options,
	}
}

func (p *pump) onQuestion(ctx context.Context, req question.Request) {
	if req.Resolved() {
		return
	}
	s, ok := p.route(ctx, req.SessionID)
	if !ok || !p.elicitForm {
		p.ws.QuestionCancel(req.ID)
		return
	}

	askCtx := p.questions.open(ctx, req.ID)
	go func() {
		resp, err := p.client.Elicit(askCtx, elicitationFor(s.id, req))
		if !p.questions.claim(req.ID) {
			return
		}
		if err == nil && resp.Action == protocol.ElicitActionAccept {
			p.ws.QuestionAnswer(req.ID, answersFrom(req.Questions, resp.Values))
			return
		}
		p.ws.QuestionCancel(req.ID)
	}()
}

type questionGuard struct {
	mu          sync.Mutex
	openBatches map[string]context.CancelFunc
}

func (g *questionGuard) open(parent context.Context, id string) context.Context {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.openBatches == nil {
		g.openBatches = make(map[string]context.CancelFunc)
	}
	ctx, cancel := context.WithCancel(parent)
	g.openBatches[id] = cancel
	return ctx
}

func (g *questionGuard) dismissed(id string) {
	g.claim(id)
}

func (g *questionGuard) claim(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	cancel := g.openBatches[id]
	if cancel == nil {
		return false
	}
	delete(g.openBatches, id)
	cancel()
	return true
}

// NOTE: Choice questions get a free-text field beside them, which keeps
// the "or write your own" behavior of the terminal UI. Every field is
// optional; a skipped question is reported to the model as skipped.
func elicitationFor(sessionID string, req question.Request) protocol.ElicitationRequest {
	var parts []string
	for _, text := range []string{req.ConfirmTitle, req.ConfirmDescription} {
		if text != "" {
			parts = append(parts, text)
		}
	}
	message := strings.Join(parts, "\n\n")
	if message == "" {
		message = "Angela has a question"
	}

	var fields []protocol.FormField
	for _, q := range req.Questions {
		field := protocol.FormField{Name: q.ID, Title: q.Text, Description: q.Description}
		switch q.Type {
		case question.TypeYesNo:
			field.Kind = protocol.FieldKindBoolean
		case question.TypeSingleChoice:
			field.Kind = protocol.FieldKindSingleSelect
			field.Options = choiceOptions(q.Choices)
		case question.TypeMultiChoice:
			field.Kind = protocol.FieldKindMultiSelect
			field.Options = choiceOptions(q.Choices)
		default:
			field.Kind = protocol.FieldKindText
		}
		fields = append(fields, field)
		if q.Type == question.TypeSingleChoice || q.Type == question.TypeMultiChoice {
			fields = append(fields, protocol.FormField{
				Name:  q.ID + otherSuffix,
				Title: "Other (optional)",
				Kind:  protocol.FieldKindText,
			})
		}
	}
	return protocol.ElicitationRequest{
		SessionID:  sessionID,
		ToolCallID: req.ToolCallID,
		Message:    message,
		Fields:     fields,
	}
}

func choiceOptions(choices []question.Choice) []protocol.FormOption {
	options := make([]protocol.FormOption, 0, len(choices))
	for _, c := range choices {
		options = append(options, protocol.FormOption{Value: c.ID, Title: c.Label})
	}
	return options
}

// answersFrom returns one answer per question, in question order, because
// the question tool matches answers to questions by position.
func answersFrom(qs []question.Question, values map[string]any) []question.Answer {
	answers := make([]question.Answer, 0, len(qs))
	for _, q := range qs {
		answer := question.Answer{QuestionID: q.ID}
		value := values[q.ID]
		other, _ := values[q.ID+otherSuffix].(string)

		switch q.Type {
		case question.TypeYesNo:
			if yes, ok := value.(bool); ok {
				answer.Yes = &yes
			}
		case question.TypeSingleChoice:
			if id, ok := value.(string); ok && id != "" && other == "" {
				answer.SelectedIDs = []string{id}
			}
			answer.FillInText = other
		case question.TypeMultiChoice:
			answer.SelectedIDs = stringList(value)
			answer.FillInText = other
		default:
			answer.FillInText, _ = value.(string)
		}
		answers = append(answers, answer)
	}
	return answers
}

func stringList(v any) []string {
	items, ok := v.([]any)
	if !ok {
		if strs, ok := v.([]string); ok {
			return slices.Clone(strs)
		}
		return nil
	}
	var out []string
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
