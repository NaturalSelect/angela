package model

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/agent"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	"github.com/NaturalSelect/angela/internal/ui/common"
	"github.com/NaturalSelect/angela/internal/ui/util"
	"github.com/NaturalSelect/angela/internal/workspace"
)

// bangState is the editor's bang (!) shell mode. It is plain state embedded
// in [UI], not a model of its own.
type bangState struct {
	// bangMode tracks whether the editor is in bang (!) shell mode.
	bangMode     bool
	bangWasEmpty bool // true when bang prompt became empty on last keystroke

	// NOTE: Only sessions with a running shell have an entry.
	bangQueues map[string]*shellQueue

	cancelGesture  cancelGesture
	historyGen     uint64
	historySession string
}

// NOTE: The head owns its live item even while the session is off screen.
type shellQueue struct {
	commands []shellCommand
	*shellExecution
	cancel context.CancelFunc
}

// NOTE: Only the message ID is shared with the workspace writer.
type shellExecution struct {
	pending   *chat.ShellItem
	messageID atomic.Pointer[string]
}

func (s *shellExecution) persisted(id string) {
	s.messageID.Store(&id)
}

type shellCommand struct {
	command string
	first   bool
}

func (m *UI) promptContext() message.PromptContext {
	if m.control.applying != nil {
		return ""
	}
	return message.PromptContext(m.vscode.Notice())
}

const sandboxInputWarning = "Wait for the sandbox change to finish, then submit again."

// NOTE: The worker cannot see pending preparation or dispatch. Track
// these across session switches until their results reach Update.
func (m *UI) beginPromptDispatch() uint64 {
	if m.pendingDispatches == nil {
		m.pendingDispatches = make(map[uint64]struct{})
	}
	m.nextDispatch++
	m.pendingDispatches[m.nextDispatch] = struct{}{}
	return m.nextDispatch
}

func (m *UI) preparePrompt(load func() (string, error)) tea.Cmd {
	dispatch := m.beginPromptDispatch()
	promptContext := m.promptContext()
	return func() tea.Msg {
		text, err := load()
		return sendMessageMsg{
			dispatch: dispatch,
			prompt:   message.QueuedPrompt{Prompt: text, Generated: true, Context: promptContext},
			err:      err,
		}
	}
}

func (m *UI) sendMessage(content string, attachments ...message.Attachment) tea.Cmd {
	return m.submitMessage(message.QueuedPrompt{Prompt: content, Attachments: attachments, Context: m.promptContext()})
}

func (m *UI) submitMessage(prompt message.QueuedPrompt) tea.Cmd {
	if m.viewingSubAgent() {
		return util.ReportWarn("This is a sub-agent's transcript. Press ctrl+up to go back and reply there.")
	}
	return m.submitInput(sessionInput{prompt: prompt})
}

type sessionInput struct {
	command string
	prompt  message.QueuedPrompt
}

type sessionCreatedMsg struct {
	gen     uint64
	session session.Session
	err     error
}

func (m *UI) submitInput(input sessionInput) tea.Cmd {
	if m.sandboxChange != nil {
		return tea.Batch(util.ReportWarn(sandboxInputWarning), m.restoreInputs([]sessionInput{input}))
	}
	if input.command == "" {
		if err := m.com.Workspace.AgentReadyErr(); err != nil {
			return tea.Batch(util.ReportError(err), m.prependPrompts([]message.QueuedPrompt{input.prompt}))
		}
	}
	if m.hasSession() {
		return m.runInput(input, false)
	}

	// NOTE: Further submissions share the same in-flight session creation.
	m.pendingSessionInputs = append(m.pendingSessionInputs, input)
	if len(m.pendingSessionInputs) > 1 {
		return nil
	}
	ws := m.com.Workspace
	gen := m.sessionCreateGen
	return func() tea.Msg {
		sess, err := ws.CreateSession(context.Background(), agent.NewSessionTitle)
		return sessionCreatedMsg{gen: gen, session: sess, err: err}
	}
}

func (m *UI) restoreInputs(inputs []sessionInput) tea.Cmd {
	if len(inputs) == 1 && inputs[0].command != "" && m.unsentEditorText() == (editorText{}) {
		prevHeight := m.textarea.Height()
		m.historyReset()
		m.setEditorText(editorText{text: inputs[0].command, shell: true})
		return m.updateTextareaWithPrevHeight(nil, prevHeight)
	}
	prompts := make([]message.QueuedPrompt, 0, len(inputs))
	for _, input := range inputs {
		prompt := input.prompt
		if input.command != "" {
			// NOTE: Never execute a batch of recovered drafts as one command.
			prompt.Prompt = "!" + input.command
		}
		prompts = append(prompts, prompt)
	}
	return m.prependPrompts(prompts)
}

func (m *UI) handleSessionCreated(msg sessionCreatedMsg) []tea.Cmd {
	if msg.gen != m.sessionCreateGen {
		return nil
	}
	inputs := m.pendingSessionInputs
	m.pendingSessionInputs = nil
	if msg.err != nil {
		return []tea.Cmd{util.ReportError(msg.err), m.restoreInputs(inputs)}
	}

	// NOTE: Reloading an empty transcript could erase live shell output.
	cmds := m.activateSession(loadSessionMsg{session: &msg.session})
	cmds = append(cmds, m.reportCurrentSession(msg.session.ID))
	for i, input := range inputs {
		cmds = append(cmds, m.runInput(input, i == 0))
	}
	return cmds
}

func (m *UI) runInput(input sessionInput, first bool) tea.Cmd {
	if input.command != "" {
		return m.enqueueShellCommand(input.command, first)
	}
	// NOTE: An earlier Esc cannot authorize cancelling this submission.
	m.isCanceling = false
	return m.runPrompt(input.prompt)
}

type promptFailedMsg struct {
	dispatch  uint64
	sessionID string
	err       error
	prompts   []message.QueuedPrompt
}

func (m *UI) runPrompt(prompt message.QueuedPrompt) tea.Cmd {
	common.StartTurn()

	// Sending is an explicit "I am here now": drop whatever scrollback the
	// user was reading and follow the reply as it streams in.
	m.chat.ScrollToBottom()

	var cmds []tea.Cmd
	sessionID := m.session.ID
	paths := m.sessionFileReads
	ws := m.com.Workspace
	ctx := context.Background()
	cmds = append(cmds, func() tea.Msg {
		for _, path := range paths {
			ws.FileTrackerRecordRead(ctx, sessionID, path)
			ws.LSPStart(ctx, path)
		}
		return nil
	})

	// Optimistically mark the agent busy: the prompt we are about to submit
	// either starts a run or is enqueued behind one. This keeps esc pressed
	// right after enter routing to cancelAgent instead of reading a stale
	// idle value; the authoritative state arrives via agentRunSubmittedMsg.
	// Bump the busy/queue generations so any probe started before this
	// optimistic write is discarded rather than reverting us to idle.
	m.agentBusyCache.set(true)
	m.sessionBusyCache.set(true)
	m.busyFetchGen++
	m.invalidatePromptQueue()
	dispatch := m.beginPromptDispatch()
	slot := m.promptDispatch.Reserve(sessionID)
	cmds = append(cmds, func() tea.Msg {
		runCtx := slot.Wait(ctx)
		defer slot.Release()
		err := ws.AgentRun(runCtx, sessionID, prompt)
		if err != nil {
			prompts := slot.UnsavedPrompts()
			if !slot.Registered() {
				prompts = []message.QueuedPrompt{prompt}
			}
			if len(prompts) > 0 || !errors.Is(err, context.Canceled) {
				return promptFailedMsg{dispatch: dispatch, sessionID: sessionID, err: err, prompts: prompts}
			}
		}
		return agentRunSubmittedMsg{dispatch: dispatch}
	})
	return tea.Batch(cmds...)
}

func (m *UI) enqueueShellCommand(command string, first bool) tea.Cmd {
	sessionID := m.session.ID
	if m.bangQueues == nil {
		m.bangQueues = make(map[string]*shellQueue)
	}
	q := m.bangQueues[sessionID]
	if q == nil {
		q = &shellQueue{}
		m.bangQueues[sessionID] = q
	}
	q.commands = append(q.commands, shellCommand{command: command, first: first})
	if len(q.commands) > 1 {
		return nil
	}
	return m.startShellCommand(sessionID, q)
}

func (m *UI) startShellCommand(sessionID string, q *shellQueue) tea.Cmd {
	var cmds []tea.Cmd

	run := q.commands[0]
	contentWidth := min(m.layout.main.Dx()-2, 120)

	q.shellExecution = &shellExecution{pending: chat.NewPendingShellItem(m.com.Styles, run.command)}
	pendingID := q.pending.ID()
	if sessionID == m.currentSessionID() {
		m.isCanceling = false
		m.chat.AppendMessages(q.pending)
		cmds = append(cmds, m.chat.ScrollToBottomAndAnimate(), q.pending.StartAnimation(), m.syncTurnSpinner())
	}

	// Stream output via channel. The progress callback writes chunks
	// to streamCh; a reader cmd converts them to shellStreamMsg values.
	streamCh := make(chan string, 64)

	onProgress := func(chunk string) {
		select {
		case streamCh <- chunk:
		default:
			// Drop if UI can't keep up.
		}
	}

	cmds = append(cmds, readShellStream(sessionID, pendingID, streamCh))

	ctx, cancel := context.WithCancel(context.Background())
	ctx = workspace.WithShellMessageID(ctx, q.persisted)
	q.cancel = cancel

	ws := m.com.Workspace
	cmds = append(cmds, func() tea.Msg {
		defer close(streamCh)
		resp, err := ws.AgentRunShellCommand(ctx, sessionID, run.command, contentWidth, onProgress, run.first)
		// NOTE: The streaming runner may return nil error after cancellation.
		switch {
		case ctx.Err() != nil || errors.Is(err, context.Canceled):
			resp.ExitCode = 130
			err = nil
		case err != nil && resp.ExitCode == 0:
			resp.ExitCode = 1
		}
		return shellResultMsg{
			SessionID: sessionID,
			PendingID: pendingID,
			Command:   run.command,
			Output:    resp.Output,
			ExitCode:  resp.ExitCode,
			Err:       err,
		}
	})
	return tea.Batch(cmds...)
}

const cancelTimerDuration = 2 * time.Second

// NOTE: Returning to the same running command starts a new gesture.
type cancelGesture struct {
	sessionID string
	pendingID string
	agentBusy bool
	gen       uint64
	deadline  time.Time
}

func (m *UI) expireCancel(msg cancelGesture) {
	if msg.sessionID == m.currentSessionID() && msg == m.cancelGesture {
		m.isCanceling = false
	}
}

type cancelAction string

const (
	cancelStop    cancelAction = "stop"
	cancelConfirm cancelAction = "confirm"
	cancelRestore cancelAction = "restore"
)

func (q *shellQueue) pendingID() string {
	if q == nil {
		return ""
	}
	return q.pending.ID()
}

// NOTE: A delayed timer must not extend confirmation to a different turn.
func (m *UI) cancelArmed() bool {
	g := m.cancelGesture
	if !m.isCanceling || g.gen == 0 {
		return m.isCanceling
	}
	id := m.currentSessionID()
	return g.sessionID == id && g.pendingID == m.bangQueues[id].pendingID() &&
		g.agentBusy == m.sessionBusyCache.val && time.Now().Before(g.deadline)
}

// NOTE: Hints and key handling must agree without probing the workspace.
func (m *UI) cancelAction() cancelAction {
	if !m.hasSession() || !m.escapeCancels() {
		return ""
	}
	dialogOpen := m.dialog != nil && m.dialog.HasDialogs()
	if dialogOpen || m.focus == uiFocusEditor && m.activeInline != nil {
		return ""
	}
	if !m.agentReady && m.bangQueues[m.session.ID] == nil {
		return ""
	}
	if m.cancelArmed() {
		return cancelConfirm
	}
	if m.promptQueue > 0 {
		return cancelRestore
	}
	return cancelStop
}

func (m *UI) cancelAgent() tea.Cmd {
	action := m.cancelAction()
	if action == "" {
		return nil
	}
	m.isCanceling = false
	q := m.bangQueues[m.session.ID]
	if action == cancelConfirm {
		if q != nil {
			q.commands = q.commands[:1]
			q.cancel()
			if !m.agentReady || !m.sessionBusyCache.val {
				return nil
			}
		}

		// NOTE: AgentCancel drops the backend queue, so the take must run
		// before it, in the same command; the busy refresh waits for the
		// result so its probe cannot race the cancel.
		m.stopTurnSpinner()
		return m.takeQueuedPromptsToEditorCmd(m.session.ID, true)
	}

	if action == cancelRestore {
		return m.takeQueuedPromptsToEditorCmd(m.session.ID, false)
	}

	// First escape press - set canceling state and start timer.
	m.isCanceling = true
	gesture := cancelGesture{
		sessionID: m.session.ID,
		pendingID: q.pendingID(),
		agentBusy: m.sessionBusyCache.val,
		gen:       m.cancelGesture.gen + 1,
		deadline:  time.Now().Add(cancelTimerDuration),
	}
	m.cancelGesture = gesture
	return tea.Tick(cancelTimerDuration, func(time.Time) tea.Msg { return gesture })
}

// takeQueuedPromptsToEditorCmd takes every user-queued prompt behind
// sessionID's turn off the Update goroutine and, when cancel is set,
// cancels the turn right after. The result lands as queuedPromptsTakenMsg.
func (m *UI) takeQueuedPromptsToEditorCmd(sessionID string, cancel bool) tea.Cmd {
	ws := m.com.Workspace
	localCopy := m.promptQueueItems
	pending := "Restoring queued prompts"
	if cancel {
		pending = "Cancelling turn"
	}
	notice := m.startRemoteNotice(pending)
	// NOTE: Take only after earlier submissions, before any later ones.
	slot := m.promptDispatch.Reserve(sessionID)
	return func() tea.Msg {
		slot.Wait(context.Background())
		defer slot.Release()
		msg := queuedPromptsTakenMsg{sessionID: sessionID, cancelled: cancel}
		prompts, err := ws.AgentTakeQueuedPrompts(sessionID)
		if err != nil {
			// NOTE: AgentCancel drops the backend queue, so fall back to
			// the local copy.
			slog.Warn("Failed to take queued prompts; using the local copy",
				"session", sessionID, "error", err)
			prompts, msg.usedLocalCopy = localCopy, true
			if len(localCopy) > 0 {
				ws.AgentClearQueue(sessionID)
			}
		}
		msg.notice = notice
		msg.prompts = prompts
		if cancel {
			ws.AgentCancel(sessionID)
		}
		return msg
	}
}

func (m *UI) restoreQueuedPrompts(items []message.QueuedPrompt) tea.Cmd {
	// The mirror can be stale (e.g. restoreQueueOnAgentError takes even
	// when it reads 0, since a refresh may not have landed yet), so
	// whether there is anything to sync visually is decided from
	// whichever of the mirror or the take result had something, not
	// from the take result alone.
	hadMirror := m.promptQueue > 0 || len(m.promptQueueItems) > 0
	m.promptQueue = 0
	m.promptQueueItems = nil
	m.promptQueueCheckedAt = time.Now()

	if hadMirror || len(items) > 0 {
		// Bump the queue generation so a fetch started before this take
		// cannot land and repopulate the pill we just emptied.
		m.invalidatePromptQueue()
		m.syncQueuedChatItems()
		m.updateLayoutAndSize()
	}

	return m.prependPrompts(items)
}

func (m *UI) prependPrompts(items []message.QueuedPrompt) tea.Cmd {
	if len(items) == 0 {
		return nil
	}

	texts := make([]string, len(items))
	var atts []message.Attachment
	for i, qp := range items {
		texts[i] = qp.Prompt
		atts = append(atts, qp.Attachments...)
	}
	m.prependAttachments(atts)

	// NOTE: A prompt that held only files has no text, and prepending an
	// empty string would still push the draft down by a blank line.
	text := strings.Join(texts, "\n\n")
	if text == "" {
		return nil
	}
	return m.prependToEditor(text)
}

// restoreQueueOnAgentError pops any prompts still queued behind
// sessionID's turn back into the editor when that turn ends in an
// error instead of finishing normally. A failed turn never drains its
// own queue (see drainQueueForStep), so without this the prompts would
// sit stranded on the backend — indistinguishable from ones an idle
// agent simply has not gotten to yet — until the user noticed and
// pressed esc. Scoped to the session currently on screen: an error on
// a session the user has since navigated away from must not reach
// into the visible editor. The take itself runs off the Update goroutine
// and is applied when queuedPromptsTakenMsg lands.
func (m *UI) restoreQueueOnAgentError(sessionID string) tea.Cmd {
	if sessionID == "" || sessionID != m.currentSessionID() {
		return nil
	}
	return m.takeQueuedPromptsCmd(sessionID)
}

func (m *UI) takeQueuedPromptsCmd(sessionID string) tea.Cmd {
	notice := m.startRemoteNotice("Checking queued prompts")
	ws := m.com.Workspace
	slot := m.promptDispatch.Reserve(sessionID)
	return func() tea.Msg {
		slot.Wait(context.Background())
		defer slot.Release()
		prompts, err := ws.AgentTakeQueuedPrompts(sessionID)
		return queuedPromptsTakenMsg{sessionID: sessionID, prompts: prompts, err: err, notice: notice}
	}
}

func (m *UI) applyQueuedPromptsTaken(msg queuedPromptsTakenMsg) tea.Cmd {
	var cmds []tea.Cmd
	if msg.cancelled {
		// NOTE: A cancelled turn publishes no terminal notification, so
		// the retry banner would otherwise outlive it and show on the
		// next turn until its backoff delay elapses.
		m.clearRetryStatus(msg.sessionID)
		m.invalidateBusyCaches()
		cmds = append(cmds, m.dispatchBusyRefresh())
	}

	switch {
	case msg.err != nil:
		// NOTE: The queue is still on the backend, so leave the mirror alone.
		slog.Warn("Failed to take queued prompts after an agent error",
			"session", msg.sessionID, "error", msg.err)
		const warning = "Could not recover queued prompts; they are still queued."
		cmds = append(cmds, util.ReportWarn(warning), m.finishRemoteNotice(msg.notice, "warning", warning))
	case msg.sessionID != m.currentSessionID():
		// NOTE: The prompts already left the backend queue, so hold them
		// until that session is shown again.
		m.stashRestoredPrompts(msg.sessionID, msg.prompts)
	default:
		switch {
		case msg.usedLocalCopy && len(msg.prompts) > 0:
			const warning = "Could not take queued prompts; restored the local copy (attachments may be missing)."
			cmds = append(cmds, util.ReportWarn(warning), m.finishRemoteNotice(msg.notice, "warning", warning))
		case msg.usedLocalCopy:
			cmds = append(cmds, m.finishRemoteNotice(msg.notice, "warning", "Could not recover queued prompts. Check the host."))
		case len(msg.prompts) > 0:
			cmds = append(cmds, m.finishRemoteNotice(msg.notice, "info", "Queued prompts restored to the editor."))
		case msg.cancelled:
			cmds = append(cmds, m.finishRemoteNotice(msg.notice, "info", "Cancellation requested."))
		default:
			m.finishRemoteNotice(msg.notice, "", "")
		}
		cmds = append(cmds, m.restoreQueuedPrompts(msg.prompts))
	}
	return tea.Batch(cmds...)
}

func (m *UI) stashRestoredPrompts(sessionID string, prompts []message.QueuedPrompt) {
	if len(prompts) == 0 {
		return
	}
	if m.stashedPrompts == nil {
		m.stashedPrompts = make(map[string][]message.QueuedPrompt)
	}
	m.stashedPrompts[sessionID] = append(m.stashedPrompts[sessionID], prompts...)
}

func (m *UI) restoreStashedPrompts(sessionID string) tea.Cmd {
	prompts, ok := m.stashedPrompts[sessionID]
	if !ok {
		return nil
	}
	delete(m.stashedPrompts, sessionID)
	return m.restoreQueuedPrompts(prompts)
}

// prependAttachments places atts ahead of the attachments already on the
// draft, mirroring how prependToEditor treats text.
func (m *UI) prependAttachments(atts []message.Attachment) {
	if len(atts) == 0 {
		return
	}
	draft := m.attachments.List()
	m.attachments.Reset()
	for _, a := range atts {
		m.attachments.Update(a)
	}
	for _, a := range draft {
		m.attachments.Update(a)
	}
}

// prependToEditor places text ahead of whatever draft is being composed,
// so a half-typed follow-up is never clobbered.
func (m *UI) prependToEditor(text string) tea.Cmd {
	prevHeight := m.textarea.Height()
	draft := m.unsentEditorText()
	if draft.shell {
		draft.text = "!" + draft.text
	}
	if draft.text != "" {
		text += "\n\n" + draft.text
	}
	m.historyReset()
	m.setEditorText(editorText{text: text})
	return m.updateTextareaWithPrevHeight(nil, prevHeight)
}

func readShellStream(sessionID, pendingID string, ch <-chan string) tea.Cmd {
	return func() tea.Msg {
		chunk, ok := <-ch
		if !ok {
			return nil
		}
		return shellStreamMsg{SessionID: sessionID, PendingID: pendingID, Chunk: chunk, streamCh: ch}
	}
}

func (m *UI) handleShellStream(msg shellStreamMsg) []tea.Cmd {
	q := m.bangQueues[msg.SessionID]
	if q == nil || q.pending.ID() != msg.PendingID {
		return nil
	}
	var cmds []tea.Cmd
	q.pending.AppendOutput(msg.Chunk)
	if msg.SessionID == m.currentSessionID() && m.chat.MessageItem(msg.PendingID) != nil {
		cmds = append(cmds, m.chat.ScrollToBottomAndAnimate())
	}
	if msg.streamCh != nil {
		cmds = append(cmds, readShellStream(msg.SessionID, msg.PendingID, msg.streamCh))
	}
	return cmds
}

func (m *UI) handleShellResult(msg shellResultMsg) []tea.Cmd {
	q := m.bangQueues[msg.SessionID]
	if q == nil || q.pending.ID() != msg.PendingID {
		return nil
	}
	q.cancel()
	q.pending.Complete(msg.Output, msg.ExitCode)
	if read := m.loadingTranscript; read != nil && read.sessionID == msg.SessionID {
		read.completed = append(read.completed, q.shellExecution)
	}
	q.commands = q.commands[1:]
	if len(q.commands) == 0 {
		delete(m.bangQueues, msg.SessionID)
	}

	var cmds []tea.Cmd
	if msg.SessionID == m.currentSessionID() {
		if msg.Err != nil {
			cmds = append(cmds, util.ReportError(fmt.Errorf("shell: %w", msg.Err)))
		}
		m.isCanceling = false
		if m.chat.MessageItem(msg.PendingID) == nil {
			m.chat.AppendMessages(q.pending)
		}
		cmds = append(cmds, m.chat.ScrollToBottomAndAnimate(), m.loadPromptHistory(), m.syncTurnSpinner())
	}
	if len(q.commands) > 0 {
		cmds = append(cmds, m.startShellCommand(msg.SessionID, q))
	}
	return cmds
}
