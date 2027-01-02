package dialog

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"github.com/charmbracelet/x/ansi"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/commands"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/permission"
	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/list"
)

const (
	remoteRows        = 64
	remoteLabelLimit  = 512
	remoteTextLimit   = 4096
	remoteViewerLimit = 64 << 10
)

// NOTE: Bind each visit, even when a dialog or question is reopened.
var remoteRequests atomic.Uint64

func newRemoteRequest() string {
	return "panel:" + strconv.FormatUint(remoteRequests.Add(1), 10)
}

func (d *Overlay) RemotePanel() (remote.Panel, bool) {
	var front remote.Panel
	for _, panel := range d.dialogs {
		var ok bool
		front, ok = RemotePanel(panel)
		if !ok {
			return remote.Panel{}, false
		}
	}
	if front.ID == "" || front.ID == PermissionsID || front.Loading {
		return front, true
	}
	front.RequestID = d.remoteRequest
	// NOTE: A single dialog can change the action behind the same row.
	switch panel := d.DialogLast().(type) {
	case *Session:
		if panel.sessionsMode != sessionsModeNormal {
			front.RequestID += fmt.Sprintf(":%d", panel.sessionsMode)
		}
	case *SubSessions:
		if panel.stopFocused {
			front.RequestID += ":stop"
		}
	case *Commands:
		front.RequestID += fmt.Sprintf(":%d", panel.selected)
	case *Arguments:
		// NOTE: Enter advances between fields but submits the last one.
		if len(panel.inputs) > 1 {
			front.RequestID += fmt.Sprintf(":%d", panel.focused)
		}
	}
	return front, true
}

func RemotePanel(d Dialog) (remote.Panel, bool) {
	switch d := d.(type) {
	case *Permissions:
		return remotePermission(d)
	case *Arguments:
		if d != nil {
			return remoteArguments(d)
		}
	case *Viewer:
		if d.spec.ShareRemotely {
			return remote.Panel{
				ID: ViewerID, Title: remoteLabel(d.spec.Title), Selected: -1,
				Text: remoteText(d.spec.Content, remoteViewerLimit),
			}, true
		}
	case *Commands:
		if d.selected > MCPPrompts {
			return remote.Panel{}, false
		}
		title := "Commands: " + d.selected.String()
		if d.loading {
			title += " (loading)"
		}
		return remotePicker(d, title, d.list.List, &d.input)
	case *Notifications:
		p, ok := remotePicker(d, d.frame.Spec().Title, d.list.List, &d.input)
		if ok {
			p.Text = "Changes the host’s global notification setting, not browser notifications."
		}
		return p, ok
	case *DataMasking:
		p, ok := remotePicker(d, d.frame.Spec().Title, d.list.List, &d.input)
		if ok {
			p.Text = "Applies to this workspace starting with the next turn or task."
		}
		return p, ok
	case *Session:
		if d.sessionsMode == sessionsModeNormal {
			return remotePicker(d, "Sessions", d.list.List, &d.input)
		}
		idx := d.targetIndex()
		if idx < 0 {
			return remote.Panel{}, false
		}
		switch d.sessionsMode {
		case sessionsModeUpdating:
			return remotePickerAt(d, "Rename session", d.list.List, &d.renameItem.updateTitleInput, idx)
		case sessionsModeDeleting:
			return remotePickerAt(d, "Delete selected session? (y/n)", d.list.List, nil, idx)
		}
	case *SubSessions:
		title := "Sub-sessions"
		if item, ok := d.list.SelectedItem().(*SubSessionItem); ok && d.stopFocused {
			title += ": " + item.entry.End.actionHelp()
		}
		return remotePicker(d, title, d.list.List, &d.input)
	case *Models:
		if !d.isOnboarding {
			title := "Switch Model"
			if d.forAgent != "" {
				title = "Model for " + remoteLabel(d.forAgent)
			}
			return remotePicker(d, title, d.list.List, &d.input)
		}
	case *Variants:
		title := "Select Variant"
		if d.forAgent != nil {
			title += " for " + remoteLabel(d.forAgent.agentID)
		}
		return remotePicker(d, title, d.list.List, &d.input)
	case *StackVariants:
		title := stackVariantsTitle
		if d.forAgent != nil {
			title = "Stack Variants for " + remoteLabel(d.forAgent.agentID)
		}
		return remotePicker(d, title, d.list.List, &d.input)
	case *Agents:
		title := "Switch Agent"
		if d.ID() == AgentModelAgentsID {
			title = "Switch Agent Model"
		}
		return remotePicker(d, title, d.list.List, &d.input)
	case *Quit:
		p := remote.Panel{ID: QuitID, Title: "Quit", Text: "Are you sure you want to quit?"}
		remoteButtons(&p, "Yep!", "Nope", d.selectedNo)
		return p, true
	case *Undo:
		v := d.preview
		p := remote.Panel{ID: UndoID, Title: "Undo the last turn?"}
		p.Text = fmt.Sprintf("Revert: %d. Delete: %d. Skipped: %d. Remove %d message(s). Other side effects are not reverted.",
			len(v.Revert), len(v.Delete), len(v.Skipped), v.MessageCount)
		for _, path := range v.Revert[:min(len(v.Revert), maxUndoListItems)] {
			p.Fields = append(p.Fields, remote.Field{Label: "Revert", Value: remoteLabel(path)})
		}
		for _, path := range v.Delete[:min(len(v.Delete), maxUndoListItems)] {
			p.Fields = append(p.Fields, remote.Field{Label: "Delete", Value: remoteLabel(path)})
		}
		for _, file := range v.Skipped[:min(len(v.Skipped), maxUndoListItems)] {
			p.Fields = append(p.Fields, remote.Field{Label: "Skipped", Value: remoteLabel(file.Path)})
		}
		remoteButtons(&p, "Undo", "Cancel", d.selectedNo)
		return p, true
	}
	return remote.Panel{}, false
}

func remoteText(s string, limit int) string {
	if len(s) > limit {
		limit -= len("…")
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		s = s[:limit] + "…"
	}
	return strings.Map(func(r rune) rune {
		if (unicode.IsControl(r) && r != '\n' && r != '\t') || unicode.Is(unicode.Bidi_Control, r) {
			return -1
		}
		return r
	}, ansi.Strip(s))
}

func remoteLabel(s string) string { return remoteText(s, remoteLabelLimit) }

// NOTE: Truncated or sanitized IDs must not alias another option.
func remoteOptionID(id string) string {
	if id != "" && len(id) <= remoteLabelLimit && !strings.HasPrefix(id, ":") && remotePlainLine(id) {
		return id
	}
	return fmt.Sprintf(":%x", sha256.Sum256([]byte(id)))
}

func remoteInput(input textinput.Model) (string, bool) {
	// NOTE: Measure on a value copy before Value allocates the full string.
	input.SetWidth(0)
	input.CursorEnd()
	if input.Position() > remoteTextLimit || input.EchoMode != textinput.EchoNormal {
		return "", false
	}
	value := input.Value()
	return value, remotePlainLine(value)
}

func remoteCommandArgumentsAllowed(args []commands.Argument) bool {
	if len(args) > remoteRows {
		return false
	}
	for _, arg := range args {
		label := cmp.Or(arg.Title, arg.ID)
		if len(label) > remoteLabelLimit || !remotePlainLine(label) || strings.TrimSpace(label) == "" {
			return false
		}
	}
	return true
}

// NOTE: Other forms and their metadata may contain private host values.
func remoteArguments(d *Arguments) (remote.Panel, bool) {
	if len(d.arguments) != len(d.inputs) || d.focused < 0 || d.focused >= len(d.inputs) {
		return remote.Panel{}, false
	}
	args := d.arguments
	p := remote.Panel{ID: ArgumentsID, Selected: -1}
	var labels []string
	switch d.resultAction.(type) {
	case ActionAskSideQuestion:
		if len(args) != 1 || args[0].ID != "QUESTION" || !args[0].Required {
			return remote.Panel{}, false
		}
		p.Title, labels = "Ask Side Question", []string{"Question"}
		p.Text = "Ask about this conversation without using tools or saving the exchange in session history."
		if d.validationMessage != "" {
			p.Text = "Question is required"
		}
	case ActionGenerateTitle:
		if len(args) != 1 || args[0].ID != "PROMPT" || args[0].Required {
			return remote.Panel{}, false
		}
		p.Title, labels = "Generate Session Title", []string{"Prompt"}
		p.Text = "Give optional guidance for the title or leave the prompt blank to use the opening message."
	case ActionDescribe:
		if len(args) != 2 || args[0].ID != "BASE" || !args[0].Required || args[1].ID != "HEAD" || args[1].Required {
			return remote.Panel{}, false
		}
		p.Title, labels = "Describe Branch Changes", []string{"Base Branch", "Head Branch"}
		p.Text = "Enter the base branch or commit, then the head branch. Leave the head blank to use the checked-out commit."
		if d.validationMessage != "" {
			p.Text = "Base branch is required."
		}
	case ActionSetSubagentLimits:
		if len(args) != 2 || args[0].ID != "DEPTH" || !args[0].Required || args[1].ID != "MAX" || !args[1].Required {
			return remote.Panel{}, false
		}
		p.Title, labels = "Subagent Limits", []string{"Subagent Depth", "Maximum Concurrent Subagents"}
		p.Text = cmp.Or(d.validationMessage, subagentLimitsDescription)
	case ActionRunCustomCommand, ActionRunMCPPrompt:
		if !d.ShareCommandArguments || !remoteCommandArgumentsAllowed(args) {
			return remote.Panel{}, false
		}
		p.Title = "Custom Command Arguments"
		if _, ok := d.resultAction.(ActionRunMCPPrompt); ok {
			p.Title = "MCP Prompt Arguments"
			if d.loading {
				p.Loading, p.Text = true, "Generating prompt…"
				return p, true
			}
		}
		p.Text = cmp.Or(d.validationMessage, "Enter advances to the next field or submits the last one. Do not enter secrets.")
		for _, arg := range args {
			label := cmp.Or(arg.Title, arg.ID)
			if arg.Required {
				label += " (required)"
			} else {
				label += " (optional)"
			}
			labels = append(labels, label)
		}
	default:
		return remote.Panel{}, false
	}
	if d.loading {
		return remote.Panel{}, false
	}
	for i, input := range d.inputs {
		value, ok := remoteInput(input)
		if !ok || input.Focused() != (i == d.focused) {
			return remote.Panel{}, false
		}
		p.Fields = append(p.Fields, remote.Field{Label: labels[i], Value: value, Cursor: input.Position(), Focused: input.Focused()})
		if input.Focused() {
			p.Input, p.Cursor = value, input.Position()
		}
	}
	return p, true
}

func remoteButtons(p *remote.Panel, yes, no string, selectedNo bool) {
	p.Selected = 0
	if selectedNo {
		p.Selected = 1
	}
	p.Options = []remote.Option{{ID: "yes", Label: yes, Selected: !selectedNo}, {ID: "no", Label: no, Selected: selectedNo}}
}

// NOTE: Custom commands can reuse a built-in label or shortcut.
func RemoteCommandUnavailableReason(action Action) string {
	const private = "Private setup — use the host"
	switch a := action.(type) {
	case ActionOpenDialog:
		switch a.DialogID {
		case RemoteID, SandboxID, SetEnvID, ProvidersID, CustomProviderID, APIKeyInputID, OAuthID, AWSSSOID, MCPAuthID:
			return private
		case CommandsID, SessionsID, SubSessionsID, ModelsID, VariantsID, AgentsID, AgentModelAgentsID, QuitID,
			NotificationsID, DataMaskingID:
			return ""
		}
	case RemoteChanged, ActionSelectProvider, ActionAddCustomProvider, ActionChangeCustomProviderState,
		ActionChangeAPIKeyState, ActionInitiateOAuth, *ActionMCPAuthStarted:
		return private
	case ActionRunCustomCommand:
		if remoteCommandArgumentsAllowed(a.Arguments) {
			return ""
		}
	case ActionRunMCPPrompt:
		if remoteCommandArgumentsAllowed(a.Arguments) {
			return ""
		}
	case ActionCmd, ActionClose, ActionNewSession, ActionToggleDetails, ActionAskSideQuestion, ActionEditSubagentLimits,
		ActionGenerateTitle, ActionSummarize, ActionUndo, ActionCommit, ActionDescribe, ActionReload, ActionAttachSkill,
		ActionShowTodos, ActionShowTPS, ActionShowCache, ActionShowTreeUsage, ActionShowTTFT,
		ActionScrollToTop, ActionScrollToBottom, ActionScrollToLatestUser, ActionGoToParent, ActionAbortBranch,
		ActionToggleThinking, ActionClearSessionModel, ActionClearAgentModels, ActionCyclePermissionMode,
		ActionEnableYoloSkipMerge, ActionDisableYoloSkipMerge, ActionEnableDockerMCP, ActionDisableDockerMCP,
		ActionToggleHelp, ActionToggleCompactMode, ActionToggleTranslation, ActionToggleTransparentBackground,
		ActionToggleSummaryDisplay, ActionInitializeProject, ActionSuspend, ActionQuit:
		return ""
	}
	return "Not available in the browser"
}

// NOTE: Provider errors can contain details private to the host.
func RemoteModelUnavailableReason(cfg *config.Config, agentID string, model config.SelectedModel) string {
	const setup = "Set up on host"
	if cfg == nil || cfg.Providers == nil || !cfg.IsModelAvailable(model.Provider, model.Model) {
		return setup
	}
	if agentID == config.AgentImage {
		if _, err := agent.ImageModelProvider(cfg, model.Provider); err != nil {
			return setup
		}
	}
	return ""
}

func remotePicker(d Dialog, title string, rows *list.List, input *textinput.Model) (remote.Panel, bool) {
	return remotePickerAt(d, title, rows, input, rows.Selected())
}

func remotePickerAt(d Dialog, title string, rows *list.List, input *textinput.Model, selected int) (remote.Panel, bool) {
	p := remote.Panel{ID: d.ID(), Title: title, Selected: -1}
	if input != nil {
		value, ok := remoteInput(*input)
		if !ok {
			return remote.Panel{}, false
		}
		p.Input, p.Cursor = value, input.Position()
	}
	models, _ := d.(*Models)
	var cfg *config.Config
	var current config.SelectedModel
	if models != nil {
		cfg = models.com.Config()
		current = models.modelInEffect(cfg)
	}
	// NOTE: FilteredItems would re-run the filter and mutate match state.
	n := rows.Len()
	start := max(0, min(selected-remoteRows/2, n-remoteRows))
	end := min(n, start+remoteRows)
	if n > remoteRows {
		p.Text = fmt.Sprintf("Rows %d–%d of %d", start+1, end, n)
	}
	for i := start; i < end; i++ {
		o := remote.Option{Selected: i == selected}
		switch item := rows.ItemAt(i).(type) {
		case *NotificationItem:
			o.ID, o.Label, o.Description = item.ID(), item.style.Title, item.style.Description
			o.Selected = item.isCurrent
		case *CommandItem:
			if picker, ok := d.(*DataMasking); ok {
				o.ID, o.Label, o.Selected = item.ID(), item.title, item == picker.current
				break
			}
			o.Label, o.Description = item.title, cmp.Or(item.description, item.shortcut)
			o.UnavailableReason = RemoteCommandUnavailableReason(item.Action())
			o.ID = item.id
			if strings.HasPrefix(item.id, "custom_") || strings.HasPrefix(item.id, toolnames.MCPPrefix) {
				o.ID = fmt.Sprintf("command:%x", sha256.Sum256([]byte(item.id)))
			}
		case *SessionItem:
			o.ID, o.Label = item.ID(), item.Filter()
		case *SubSessionItem:
			o.ID, o.Label = item.ID(), remoteLabel(item.entry.Agent)+" — "+remoteLabel(item.entry.Task)
			o.Description = item.entry.State.label()
		case *ModelGroup:
			o = remote.Option{ID: fmt.Sprintf(":group:%d", i), Label: item.Title, Disabled: true}
		case *list.SpacerItem:
			continue
		case *ModelItem:
			model := item.SelectedModel()
			o.ID = item.ID()
			// NOTE: The local picker shares IDs across groups and can alias
			// provider:model pairs when a provider ID contains a colon.
			if item.recent || strings.Contains(model.Provider, ":") {
				o.ID = fmt.Sprintf(":model:%t:%q:%q", item.recent, model.Provider, model.Model)
			}
			o.Label = cmp.Or(item.model.Name, model.Model)
			o.Description = cmp.Or(item.prov.Name, model.Provider)
			if item.inherited {
				o.Selected = models.inherited
			} else {
				o.Selected = !models.inherited && model.Provider == current.Provider && model.Model == current.Model
				o.UnavailableReason = RemoteModelUnavailableReason(cfg, models.forAgent, model)
			}
		case *VariantItem:
			o.ID, o.Label, o.Description = item.ID(), item.title, item.info
			o.Selected = item.isCurrent || item.stack && item.info != ""
			if o.Selected {
				o.Description = strings.TrimSpace("Current " + remoteLabel(item.info))
			}
		case *StackVariantItem:
			o.ID, o.Label = item.ID(), item.title()
			o.Selected = item.ordinal > 0 || item.stackEmpty
			if item.ordinal > 0 {
				o.Description = fmt.Sprintf("Stack position %d", item.ordinal)
			}
		case *AgentItem:
			o.ID, o.Label, o.Description = item.agentID, item.title, item.description
		default:
			return remote.Panel{}, false
		}
		if i == selected {
			p.Selected = len(p.Options)
		}
		o.ID, o.Label, o.Description = remoteOptionID(o.ID), remoteLabel(o.Label), remoteLabel(o.Description)
		p.Options = append(p.Options, o)
	}
	return p, true
}

func remotePermission(d *Permissions) (remote.Panel, bool) {
	r := d.permission
	if r.ID == "" || len(r.ID) > remoteLabelLimit || !remotePlainLine(r.ID) || !remotePlainLine(r.ToolName) || !remotePlainLine(r.Path) {
		return remote.Panel{}, false
	}
	p := remote.Panel{ID: PermissionsID, RequestID: r.ID, Selected: d.selectedOption}
	hidden := "Content hidden. Review it locally before allowing."
	var path string
	switch params := r.Params.(type) {
	case tools.ReadPermissionsParams:
		if r.ToolName != toolnames.Read || (r.Action != "" && r.Action != permission.ActionRead.String()) {
			return remote.Panel{}, false
		}
		path = params.FilePath
		p.Text = fmt.Sprintf("Offset: %d, limit: %d", params.Offset, params.Limit)
	case tools.LSPermissionsParams:
		if r.ToolName != toolnames.LS || (r.Action != "" && r.Action != permission.ActionList.String()) || len(params.Ignore) > remoteRows {
			return remote.Panel{}, false
		}
		path = params.Path
		p.Text = fmt.Sprintf("Depth: %d", params.Depth)
		for _, pattern := range params.Ignore {
			if !remotePlainLine(pattern) || len(p.Text)+len(pattern)+10 > remoteTextLimit {
				return remote.Panel{}, false
			}
			p.Text += "\nIgnore: " + pattern
		}
	case tools.BashPermissionsParams:
		if r.ToolName != toolnames.Bash || (r.Action != "" && r.Action != permission.ActionExecute.String()) {
			return remote.Panel{}, false
		}
		// NOTE: Approval requires an exact command preview.
		if r.Path == "" || params.Command == "" || remoteText(params.Command, remoteTextLimit) != params.Command {
			return remote.Panel{}, false
		}
		p.Text = "Working directory: " + r.Path + "\nCommand:\n" + params.Command
		if description := remoteLabel(params.Description); description != "" && remotePlainLine(description) {
			p.Text = description + "\n\n" + p.Text
		}
	case tools.EditPermissionsParams:
		path = params.FilePath
	case tools.WritePermissionsParams:
		path = params.FilePath
	case tools.MultiEditPermissionsParams:
		path = params.FilePath
	case tools.ReplaceSymbolPermissionsParams:
		path = params.FilePath
	case tools.MergePermissionsParams:
		path = params.Name
	case tools.DownloadPermissionsParams:
		path = params.FilePath
	default:
		hidden = "Arguments hidden. Review them locally before allowing."
	}
	if p.Text == "" {
		if r.ToolName == toolnames.Read || r.ToolName == toolnames.LS || r.ToolName == toolnames.Bash {
			return remote.Panel{}, false
		}
		p.Text = hidden
	}
	if !remotePlainLine(path) {
		return remote.Panel{}, false
	}
	p.Title = "Permission: " + r.ToolName
	if path != "" {
		p.Text = r.ToolName + " " + path + "\n" + p.Text
	}
	if path != "" && r.Path != "" && r.Path != path {
		p.Text += "\nResolved path: " + r.Path
	}
	if len(p.Text) > remoteTextLimit {
		return remote.Panel{}, false
	}
	if d.denyReasonMode {
		value, ok := remoteInput(d.denyReasonInput)
		if !ok {
			return remote.Panel{}, false
		}
		p.Title, p.Selected = "Deny with reason: "+r.ToolName, -1
		p.Input, p.Cursor = value, d.denyReasonInput.Position()
		p.Fields = []remote.Field{{Label: "Reason", Value: value, Cursor: p.Cursor, Focused: true}}
	} else {
		for i, opt := range d.options() {
			p.Options = append(p.Options, remote.Option{ID: string(opt.action), Label: opt.label, Selected: i == p.Selected})
		}
	}
	return p, true
}

func remotePlainLine(s string) bool {
	return len(s) <= remoteTextLimit && utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
	}) < 0
}

func RemoteQuestion(form *QuestionForm) remote.Panel {
	if form == nil || form.activeIdx < 0 || form.activeIdx >= len(form.labels) {
		return remote.Panel{}
	}
	p := remote.Panel{ID: "question", RequestID: form.remoteRequest, Selected: -1}
	if form.isConfirmTab() {
		c := form.confirmComp
		p.Title, p.Text = remoteLabel(c.Title), remoteText(c.Description, remoteTextLimit)
		for i, label := range c.QuestionLabels[:min(len(c.QuestionLabels), question.MaxQuestions)] {
			p.Fields = append(p.Fields, remote.Field{Label: remoteLabel(label), Value: remoteText(c.answerSummary(i), remoteTextLimit)})
		}
		remoteButtons(&p, "Yup!", "Not yet", !c.confirmYes)
		return p
	}
	idx := form.activeIdx
	p.Title = fmt.Sprintf("Question %d/%d: %s", idx+1, form.numQuestions, remoteLabel(form.labels[idx]))
	var req question.Question
	var editor *questionEditor
	switch q := form.questions[idx].(type) {
	case *YesNo:
		req, editor = q.Request, &q.questionEditor
		remoteButtons(&p, "Yes", "No", q.selectedNo)
	case *SingleChoice:
		req, editor = q.Request, &q.questionEditor
		remoteChoices(&p, &q.choiceList, nil)
	case *MultiChoice:
		req, editor = q.Request, &q.questionEditor
		p.Title += " (multiple choice)"
		remoteChoices(&p, &q.choiceList, q.selected)
	case *FreeText:
		req = q.Request
		remoteAnswer(&p, "Answer", &q.editor, q.editor.Focused())
	default:
		return remote.Panel{}
	}
	p.Text = remoteText(req.Text, remoteTextLimit)
	if req.Description != "" {
		p.Text += "\n" + remoteText(req.Description, remoteTextLimit)
	}
	if editor != nil {
		if editor.activeNoteKey != "" {
			p.RequestID += ":note"
		}
		note := func(id, label string) {
			if editor.activeNoteKey != "" && editor.activeNoteKey == id {
				remoteAnswer(&p, label, &editor.noteEditor, editor.noteEditor.Focused())
			} else if text := editor.notes[id]; text != "" {
				p.Fields = append(p.Fields, remote.Field{Label: label, Value: remoteText(text, remoteTextLimit)})
			}
		}
		note("_question", "Note")
		for _, choice := range req.Choices[:min(len(req.Choices), question.MaxChoices)] {
			note(choice.ID, "Note: "+remoteLabel(choice.Label))
		}
	}
	return p
}

func remoteChoices(p *remote.Panel, q *choiceList, selected map[int]bool) {
	p.Selected = q.effectiveCursor()
	choices := q.Request.Choices
	for i, choice := range choices[:min(len(choices), question.MaxChoices)] {
		p.Options = append(p.Options, remote.Option{
			ID: remoteOptionID(choice.ID), Label: remoteLabel(choice.Label),
			Description: remoteLabel(choice.Description),
			Selected:    selected[i] || (selected == nil && i == p.Selected),
		})
	}
	const other = "Something else?"
	onFillIn := p.Selected == len(choices)
	focused := onFillIn && q.activeNoteKey == "" && q.fillIn.Focused()
	value := remoteAnswer(p, other, &q.fillIn, focused)
	id := ":custom"
	// NOTE: Enter on a hover focuses the field, not its saved draft.
	if onFillIn && !focused {
		id = ":focus"
	}
	p.Options = append(p.Options, remote.Option{ID: id, Label: other, Selected: (selected != nil || onFillIn) && strings.TrimSpace(value) != ""})
}

func remoteAnswer(p *remote.Panel, label string, editor *textarea.Model, focused bool) string {
	value := remoteText(editor.Value(), remoteTextLimit)
	cursor := editor.Column()
	rest := value
	for range editor.Line() {
		line, after, found := strings.Cut(rest, "\n")
		if !found {
			break
		}
		cursor += utf8.RuneCountInString(line) + 1
		rest = after
	}
	cursor = min(cursor, utf8.RuneCountInString(value))
	p.Fields = append(p.Fields, remote.Field{Label: label, Value: value, Focused: focused, Cursor: cursor})
	if focused {
		p.Input, p.Cursor = value, cursor
	}
	return value
}
