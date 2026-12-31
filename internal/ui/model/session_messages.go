package model

import (
	"context"
	"log/slog"
	"maps"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	xstrings "github.com/charmbracelet/x/exp/strings"

	agenttools "github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/NaturalSelect/angela/internal/ui/chat"
	fimage "github.com/NaturalSelect/angela/internal/ui/image"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

// NOTE: A snapshot may predate results delivered during its load.
type transcriptRead struct {
	notice       *remoteOperation
	sessionID    string
	completed    []*shellExecution
	translations pendingTranslations
	live         []pubsub.Event[message.Message]
}

// NOTE: Keep only the last snapshot of a streaming burst.
func (r *transcriptRead) recordLive(event pubsub.Event[message.Message]) {
	if n := len(r.live); n > 0 && event.Type == pubsub.UpdatedEvent {
		last := &r.live[n-1]
		if last.Type == event.Type && last.Payload.ID == event.Payload.ID {
			*last = event
			return
		}
	}
	r.live = append(r.live, event)
}

// NOTE: Only replay text. The event can predate later tool updates.
type pendingTranslations map[string]message.BilingualText

func (p *pendingTranslations) record(msg message.Message) {
	if *p == nil {
		*p = make(pendingTranslations)
	}
	text := message.BilingualText{Communication: msg.Translation}
	if msg.Role == message.User {
		text.Working = msg.Content().Text
	}
	(*p)[msg.ID] = text
}

func (p pendingTranslations) apply(items []chat.MessageItem) {
	if len(p) == 0 {
		return
	}
	for _, item := range items {
		text, found := p[item.ID()]
		if !found {
			continue
		}
		switch item := item.(type) {
		case *chat.AssistantMessageItem:
			item.SetTranslation(text.Communication)
		case *chat.UserMessageItem:
			item.SetTranslatedPrompt(text)
		}
	}
}

// NOTE: A reloaded row gets a new display ID, but keeps its message ID.
type storedShell struct {
	*chat.ShellItem
	messageID string
}

// loadSessionMessagesCmd fetches the newest page of a session's transcript
// and builds its chat items off the Update goroutine. Both halves belong
// here: the fetch may block, and resolving nested agent tool calls costs one
// more call per nested tool, so doing it inline stalls the render loop for
// the whole tree. Earlier pages come on demand, see loadOlderMessagesCmd.
func (m *UI) loadSessionMessagesCmd(sessionID string) tea.Cmd {
	read := &transcriptRead{sessionID: sessionID}
	if prev := m.loadingTranscript; prev != nil && prev.sessionID == sessionID {
		read.completed = prev.completed
		read.notice = prev.notice
	}
	m.loadingTranscript = read
	m.control.history = remoteHistory{}
	return func() tea.Msg {
		start := time.Now()
		page, err := m.com.Workspace.ListMessagePage(context.Background(), sessionID, "", transcriptPageSize)
		if err != nil {
			return sessionMessagesMsg{transcriptRead: read, err: err}
		}
		listDur := time.Since(start)

		start = time.Now()
		items, lastUserMessageTime, outcomes := m.buildTranscriptItems(sessionID, page.Messages, page.PromptAt, true, nil)
		slog.Debug(
			"Loaded session transcript",
			"session_id", sessionID,
			"messages", len(page.Messages),
			"has_older", page.HasOlder,
			"items", len(items),
			"list", listDur,
			"build", time.Since(start),
		)
		msg := sessionMessagesMsg{
			transcriptRead:      read,
			items:               items,
			lastUserMessageTime: lastUserMessageTime,
			hasOlder:            page.HasOlder,
			outcomes:            outcomes,
		}
		if len(page.Messages) > 0 {
			msg.oldestID = page.Messages[0].ID
		}
		return msg
	}
}

// lastAssistantIndex reports the position of the final assistant message in
// a transcript, or -1 when there is none. Only that message can still be
// producing results: the tool calls in an earlier one were all answered
// before the next assistant message was written, so one left without a
// result was orphaned.
func lastAssistantIndex(msgs []*message.Message) int {
	last := -1
	for i, msg := range msgs {
		if msg.Role == message.Assistant {
			last = i
		}
	}
	return last
}

// hasUnsettledWork reports whether any tool call in the transcript is missing
// its result or any summary has not finished. Probing the agent for liveness
// is not free, and a transcript with every result in place and every summary
// finished has nothing to decide.
func hasUnsettledWork(msgs []*message.Message, results map[string]message.ToolResult) bool {
	for _, msg := range msgs {
		if msg.Role != message.Assistant {
			continue
		}
		if msg.IsSummaryMessage && !msg.IsFinished() {
			return true
		}
		for _, tc := range msg.ToolCalls() {
			if _, ok := results[tc.ID]; !ok {
				return true
			}
		}
	}
	return false
}

// showsAssistantInfo reports whether msg gets the model and duration footer.
// A summary draws its own divider, and its turn timer would also count the
// turn that triggered it.
func showsAssistantInfo(msg *message.Message) bool {
	return !msg.IsSummaryMessage && msg.FinishPart() != nil && msg.FinishPart().Reason == message.FinishReasonEndTurn
}

// buildSessionItems turns a whole transcript into chat items and reports the
// timestamp of the last user message. It touches no UI state, so it is
// safe to run from a command.
func (m *UI) buildSessionItems(sessionID string, msgs []message.Message) ([]chat.MessageItem, int64) {
	items, lastUserMessageTime, _ := m.buildTranscriptItems(sessionID, msgs, 0, true, nil)
	return items, lastUserMessageTime
}

// buildTranscriptItems turns a run of a transcript into chat items. It
// reports the timestamp of the last user message and how the background
// agents named in the run's reminders ended. It touches no UI state, so it
// is safe to run from a command.
//
// promptAt is the time of the prompt before the run, for a run that starts
// in the middle of a turn. Zero means the run starts with its own prompt or
// at the start of the session.
//
// latest says the run reaches the end of the session. Only then can its
// last assistant message still be producing results, so only then is the
// agent asked whether the session is busy. seen holds the outcomes of the
// pages after this one: a notice there ends an agent launched in this run.
func (m *UI) buildTranscriptItems(
	sessionID string,
	msgs []message.Message,
	promptAt int64,
	latest bool,
	seen map[string]agenttools.BackgroundAgentStatus,
) ([]chat.MessageItem, int64, map[string]agenttools.BackgroundAgentStatus) {
	msgPtrs := make([]*message.Message, len(msgs))
	for i := range msgs {
		msgPtrs[i] = &msgs[i]
	}
	toolResultMap := chat.BuildToolResultMap(msgPtrs)

	// Asked per session, not through the busy cache: that cache answers
	// for the whole process and carries a TTL, so another session's run
	// would keep this one's orphans spinning.
	runActive := false
	if latest && hasUnsettledWork(msgPtrs, toolResultMap) {
		runActive = m.com.Workspace.AgentIsSessionBusy(sessionID)
	}
	lastAssistant := lastAssistantIndex(msgPtrs)

	var lastUserMessageTime int64
	switch {
	case promptAt != 0:
		lastUserMessageTime = promptAt
	case len(msgPtrs) > 0:
		lastUserMessageTime = msgPtrs[0].CreatedAt
	}

	var outcomes map[string]agenttools.BackgroundAgentStatus
	items := make([]chat.MessageItem, 0, len(msgs)*2)
	for i, msg := range msgPtrs {
		msgRunActive := runActive && i == lastAssistant
		switch msg.Role {
		case message.User:
			if msg.IsReminder() {
				// Hidden from the transcript, but a notice inside it
				// says how a background agent ended.
				for id, status := range noticeOutcomes(msg) {
					if outcomes == nil {
						outcomes = make(map[string]agenttools.BackgroundAgentStatus)
					}
					outcomes[id] = status
				}
				continue
			}
			lastUserMessageTime = msg.CreatedAt
			parts := chat.ExtractMessageItems(m.com.Styles, msg, toolResultMap, m.com.Workspace.WorkingDir(), msgRunActive)
			if latest && len(parts) == 1 && msg.ID != "" {
				if item, ok := parts[0].(*chat.ShellItem); ok {
					parts[0] = &storedShell{ShellItem: item, messageID: msg.ID}
				}
			}
			items = append(items, parts...)
		case message.Assistant:
			items = append(items, chat.ExtractMessageItems(m.com.Styles, msg, toolResultMap, m.com.Workspace.WorkingDir(), msgRunActive)...)
			if showsAssistantInfo(msg) {
				infoItem := chat.NewAssistantInfoItem(m.com.Styles, msg, m.com.Config(), time.Unix(lastUserMessageTime, 0))
				items = append(items, infoItem)
			}
		default:
			items = append(items, chat.ExtractMessageItems(m.com.Styles, msg, toolResultMap, m.com.Workspace.WorkingDir(), msgRunActive)...)
		}
	}

	// This run's own notices come first and the later pages' override them,
	// as a later notice does within a run.
	settled := outcomes
	if len(seen) > 0 {
		settled = make(map[string]agenttools.BackgroundAgentStatus, len(outcomes)+len(seen))
		maps.Copy(settled, outcomes)
		maps.Copy(settled, seen)
	}
	m.settleBackgroundAgents(items, settled)
	m.loadNestedToolCalls(items)
	return items, lastUserMessageTime, outcomes
}

// applySessionItems installs prebuilt chat items as the current
// session's transcript.
func (m *UI) applySessionItems(items []chat.MessageItem) tea.Cmd {
	var cmds []tea.Cmd

	// If the user switches between sessions while the agent is working we
	// want to make sure the animations are shown. Gate on the agent actually
	// being busy: a session that was killed mid-generation can persist an
	// assistant message with no Finish part, which still reports isSpinning()
	// even though nothing is running. Starting animations for it here would
	// leave a ghost "working" spinner (and a second one alongside any tool
	// spinner) after the session is reloaded.
	//
	// A running background agent is the exception: it works while the
	// session is idle, so its spinner starts whatever the busy state says.
	busy := m.isSessionBusy()
	for _, item := range items {
		if !busy && !backgroundAgentRunning(item) {
			continue
		}
		if animatable, ok := item.(chat.Animatable); ok {
			if cmd := animatable.StartAnimation(); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
	}

	if cmd := m.chat.SetMessages(items...); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.chat.ImageTransmitCmds(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.chat.RestartPausedVisibleAnimations(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	m.chat.SelectLast()
	return tea.Sequence(cmds...)
}

// maybeReportImageSupport reports client image support at most once
// per session, the first time the terminal is confirmed to support
// Kitty graphics Unicode placeholders (virtual placement) — the
// basic Kitty graphics query response alone is not enough, since
// terminals such as VS Code's integrated terminal and WezTerm answer
// it OK without rendering placeholders correctly. If the terminal
// only clears the basic check, it logs a one-time explanation of why
// the built-in image tools stay disabled.
func (m *UI) maybeReportImageSupport() tea.Cmd {
	if m.caps.SupportsKittyPlaceholders() {
		if m.imageSupportReported {
			return nil
		}
		m.imageSupportReported = true
		return m.reportClientImageSupport()
	}
	if m.caps.SupportsKittyGraphics() && !m.placeholderMismatchLogged {
		m.placeholderMismatchLogged = true
		slog.Info("Terminal supports Kitty graphics but not Unicode placeholders; built-in image tools stay disabled unless options.enable_image_tools is true",
			"terminal", m.caps.TerminalVersion,
			"term_program", m.caps.Env.Getenv("TERM_PROGRAM"))
	}
	return nil
}

// reportClientImageSupport returns a fire-and-forget tea.Cmd that
// tells the workspace this client can render images, once the Kitty
// graphics Unicode placeholder handshake has confirmed real terminal
// support. This is what lets the backend register the built-in
// image generation/editing tools. Errors are logged only: the
// report is best-effort background bookkeeping and never surfaces to
// the user.
func (m *UI) reportClientImageSupport() tea.Cmd {
	return func() tea.Msg {
		if err := m.com.Workspace.SetClientImageSupport(context.Background(), true); err != nil {
			slog.Warn("Failed to report client image support", "error", err)
		}
		return nil
	}
}

// applyImageCaps propagates the terminal's current image-rendering
// capabilities to the chat and returns a command that (re)starts any
// image transmissions those capabilities newly make possible: Kitty
// support just confirmed, the per-cell pixel size just resolved, or a
// resize changing the grid an inline image is sized for.
func (m *UI) applyImageCaps() tea.Cmd {
	_, tmux := m.caps.Env.LookupEnv("TMUX")
	cellW, cellH := m.caps.CellSize()
	m.chat.SetImageCaps(chat.ImageCaps{
		Kitty: m.caps.SupportsKittyPlaceholders(),
		Tmux:  tmux,
		Cell:  fimage.CellSize{Width: cellW, Height: cellH},
	})
	return m.chat.ImageTransmitCmds()
}

// loadNestedToolCalls recursively loads nested tool calls for the agent tool.
func (m *UI) loadNestedToolCalls(items []chat.MessageItem) {
	for _, item := range items {
		nestedContainer, ok := item.(chat.NestedToolContainer)
		if !ok {
			continue
		}
		toolItem, ok := item.(chat.ToolMessageItem)
		if !ok {
			continue
		}

		tc := toolItem.ToolCall()
		messageID := toolItem.MessageID()

		// Get the agent tool session ID.
		agentSessionID := m.com.Workspace.CreateAgentToolSessionID(messageID, tc.ID)

		// Fetch nested messages.
		nestedMsgs, err := m.com.Workspace.ListMessages(context.Background(), agentSessionID)
		if err != nil || len(nestedMsgs) == 0 {
			continue
		}

		// Build tool result map for nested messages.
		nestedMsgPtrs := make([]*message.Message, len(nestedMsgs))
		for i := range nestedMsgs {
			nestedMsgPtrs[i] = &nestedMsgs[i]
		}
		nestedToolResultMap := chat.BuildToolResultMap(nestedMsgPtrs)

		// Same predicate as the top level, asked about the sub-session:
		// executorForSession answers false for a child session this
		// process never dispatched, which is exactly the question.
		nestedRunActive := false
		if hasUnsettledWork(nestedMsgPtrs, nestedToolResultMap) {
			nestedRunActive = m.com.Workspace.AgentIsSessionBusy(agentSessionID)
		}
		nestedLastAssistant := lastAssistantIndex(nestedMsgPtrs)

		// Extract nested tool items.
		var nestedTools []chat.ToolMessageItem
		for i, nestedMsg := range nestedMsgPtrs {
			nestedItems := chat.ExtractMessageItems(m.com.Styles, nestedMsg, nestedToolResultMap, m.com.Workspace.WorkingDir(), nestedRunActive && i == nestedLastAssistant)
			for _, nestedItem := range nestedItems {
				if nestedToolItem, ok := nestedItem.(chat.ToolMessageItem); ok {
					// Mark nested tools as simple (compact) rendering.
					if simplifiable, ok := nestedToolItem.(chat.Compactable); ok {
						simplifiable.SetCompact(true)
					}
					nestedTools = append(nestedTools, nestedToolItem)
				}
			}
		}

		// Recursively load nested tool calls for any agent tools within.
		nestedMessageItems := make([]chat.MessageItem, len(nestedTools))
		for i, nt := range nestedTools {
			nestedMessageItems[i] = nt
		}
		m.loadNestedToolCalls(nestedMessageItems)

		// Set nested tools on the parent.
		nestedContainer.SetNestedTools(nestedTools)
		nestedContainer.SetTiming(nestedMsgs[0].CreatedAt, nestedMsgs[len(nestedMsgs)-1].CreatedAt)
	}
}

// appendSessionMessage appends a new message to the current session in the chat
// if the message is a tool result it will update the corresponding tool call message
//
// Items built here always count as active: this path only runs in the
// process carrying the run, driven by its event stream, which delivers the
// results as they land.
func (m *UI) appendSessionMessage(msg message.Message) tea.Cmd {
	var cmds []tea.Cmd

	existing := m.chat.MessageItem(msg.ID)
	if existing != nil {
		// message already exists, skip
		return nil
	}

	switch msg.Role {
	case message.User:
		// Persisted reminders are harness-internal nudges kept in the
		// transcript for prompt caching; they were never typed by the
		// user and must not render as a message from them.
		if msg.IsReminder() {
			// A notice inside it says a background agent ended. The busy
			// probe that follows every created message covers the wake
			// turn this may have started.
			applyBackgroundOutcomes(m.chat.AgentToolItems(), noticeOutcomes(&msg))
			m.noteBackgroundOutcomes(noticeOutcomes(&msg))
			return nil
		}
		// Shell commands are rendered live via shellResultMsg; skip
		// the persisted duplicate.
		if msg.HasShellCommand() {
			return nil
		}
		m.lastUserMessageTime = msg.CreatedAt
		items := chat.ExtractMessageItems(m.com.Styles, &msg, nil, m.com.Workspace.WorkingDir(), true)
		for _, item := range items {
			if animatable, ok := item.(chat.Animatable); ok {
				if cmd := animatable.StartAnimation(); cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		}
		m.chat.AppendMessages(items...)
		if cmd := m.chat.ScrollToBottomAndAnimate(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case message.Assistant:
		items := chat.ExtractMessageItems(m.com.Styles, &msg, nil, m.com.Workspace.WorkingDir(), true)
		for _, item := range items {
			if animatable, ok := item.(chat.Animatable); ok {
				if cmd := animatable.StartAnimation(); cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		}
		m.chat.AppendMessages(items...)
		for _, tc := range msg.ToolCalls() {
			m.observeToolCall(tc)
		}
		if m.chat.Follow() {
			if cmd := m.chat.ScrollToBottomAndAnimate(); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
		if showsAssistantInfo(&msg) {
			infoItem := chat.NewAssistantInfoItem(m.com.Styles, &msg, m.com.Config(), time.Unix(m.lastUserMessageTime, 0))
			m.chat.AppendMessages(infoItem)
			if m.chat.Follow() {
				if cmd := m.chat.ScrollToBottomAndAnimate(); cmd != nil {
					cmds = append(cmds, cmd)
				}
			}
		}
	case message.System:
		items := chat.ExtractMessageItems(m.com.Styles, &msg, nil, m.com.Workspace.WorkingDir(), true)
		if len(items) == 0 {
			break
		}
		m.chat.AppendMessages(items...)
		if m.chat.Follow() {
			if cmd := m.chat.ScrollToBottomAndAnimate(); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
	case message.Tool:
		for _, tr := range msg.ToolResults() {
			toolItem := m.chat.MessageItem(tr.ToolCallID)
			if toolItem == nil {
				// we should have an item!
				continue
			}
			if toolMsgItem, ok := toolItem.(chat.ToolMessageItem); ok {
				toolMsgItem.SetResult(&tr)
				if cmd := m.chat.ImageTransmitCmds(); cmd != nil {
					cmds = append(cmds, cmd)
				}
				if m.chat.Follow() {
					if cmd := m.chat.ScrollToBottomAndAnimate(); cmd != nil {
						cmds = append(cmds, cmd)
					}
				}
			}
		}
	}
	return tea.Sequence(cmds...)
}

// updateSessionMessage updates an existing message in the current session in
// the chat when an assistant message is updated it may include updated tool
// calls as well that is why we need to handle creating/updating each tool call
// message too.
func (m *UI) updateSessionMessage(msg message.Message) tea.Cmd {
	var cmds []tea.Cmd
	existingItem := m.chat.MessageItem(msg.ID)

	switch item := existingItem.(type) {
	case *chat.UserMessageItem:
		item.SetMessage(&msg)
		if m.chat.Follow() {
			return m.chat.ScrollToBottom()
		}
		return nil
	case *chat.AssistantMessageItem:
		// SetMessage returns a StartAnimation Cmd when the message
		// transitions back to spinning (e.g. its streamed content was
		// reset for a retry). Propagate it so the spinner re-arms
		// instead of freezing.
		if cmd := item.SetMessage(&msg); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	shouldRenderAssistant := chat.ShouldRenderAssistantMessage(&msg)
	isEndTurn := msg.FinishPart() != nil && msg.FinishPart().Reason == message.FinishReasonEndTurn
	// If the message of the assistant does not have any response just tool
	// calls we need to remove it, but keep the info item for end-of-turn
	// renders so the footer (model/provider/duration) remains visible when,
	// for example, a hook halts the turn.
	if !shouldRenderAssistant && len(msg.ToolCalls()) > 0 && existingItem != nil {
		m.chat.RemoveMessage(msg.ID)
		if !isEndTurn {
			if infoItem := m.chat.MessageItem(chat.AssistantInfoID(msg.ID)); infoItem != nil {
				m.chat.RemoveMessage(chat.AssistantInfoID(msg.ID))
			}
		}
	}

	if showsAssistantInfo(&msg) {
		if infoItem := m.chat.MessageItem(chat.AssistantInfoID(msg.ID)); infoItem == nil {
			newInfoItem := chat.NewAssistantInfoItem(m.com.Styles, &msg, m.com.Config(), time.Unix(m.lastUserMessageTime, 0))
			m.chat.AppendMessages(newInfoItem)
		}
	}

	// A provider-level retry can reset this message's streamed content
	// mid-step (see message.Message.ResetStreamedContent), wiping tool
	// calls the model had already started emitting. Drop any tool item
	// this message no longer claims before reconciling the tool calls
	// it currently has, so a retried call doesn't leave its predecessor
	// stuck on screen next to the fresh one.
	keepToolIDs := make(map[string]struct{}, len(msg.ToolCalls()))
	for _, tc := range msg.ToolCalls() {
		keepToolIDs[tc.ID] = struct{}{}
	}
	m.chat.RemoveOrphanedToolCalls(msg.ID, keepToolIDs)

	var items []chat.MessageItem
	for _, tc := range msg.ToolCalls() {
		existingToolItem := m.chat.MessageItem(tc.ID)
		if toolItem, ok := existingToolItem.(chat.ToolMessageItem); ok {
			existingToolCall := toolItem.ToolCall()
			// only update if finished state changed or input changed
			// to avoid clearing the cache
			if (tc.Finished && !existingToolCall.Finished) || tc.Input != existingToolCall.Input {
				toolItem.SetToolCall(tc)
			}
		}
		if existingToolItem == nil {
			items = append(items, chat.NewToolMessageItem(m.com.Styles, msg.ID, tc, nil, false, m.com.Workspace.WorkingDir()))
			m.observeToolCall(tc)
		}
	}

	for _, item := range items {
		if animatable, ok := item.(chat.Animatable); ok {
			if cmd := animatable.StartAnimation(); cmd != nil {
				cmds = append(cmds, cmd)
			}
		}
	}

	m.chat.AppendMessages(items...)
	if m.chat.Follow() {
		if cmd := m.chat.ScrollToBottomAndSelectLast(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	return tea.Sequence(cmds...)
}

// observeToolCall records the moment a newly seen tool call started, so
// the turn status line can report its own running time later if it turns
// out to be slow. The Agent tool is excluded: it runs a whole nested
// turn, so a long duration there is expected rather than a sign of
// stalling.
func (m *UI) observeToolCall(tc message.ToolCall) {
	if tc.Name == toolnames.Agent {
		return
	}
	m.activeTool = &toolTiming{id: tc.ID, since: time.Now()}
}

// isWritingText reports whether a child session message is the sub-agent
// streaming reply text. Once the same message grows a tool call, the call
// is what the sub-agent is doing, and once it finishes there is nothing
// left to stream, so unfinished text alone is the signal.
func isWritingText(msg message.Message) bool {
	return msg.Role == message.Assistant &&
		strings.TrimSpace(msg.Content().Text) != "" &&
		len(msg.ToolCalls()) == 0 &&
		msg.FinishPart() == nil
}

// handleChildSessionMessage handles messages from child sessions (agent tools).
func (m *UI) handleChildSessionMessage(event pubsub.Event[message.Message]) tea.Cmd {
	var cmds []tea.Cmd

	// Check if this is an agent tool session and parse it.
	childSessionID := event.Payload.SessionID
	_, toolCallID, ok := m.com.Workspace.ParseAgentToolSessionID(childSessionID)
	if !ok {
		return nil
	}

	// The agent tool's call ID keys the chat's index map directly, so one
	// lookup finds the block that owns this child session.
	item := m.chat.MessageItem(toolCallID)
	if item == nil {
		return nil
	}
	agentItem, ok := item.(chat.NestedToolContainer)
	if !ok {
		return nil
	}

	// Reply text streams in as updates to a message with no tool call, so
	// it has to be read before the tool-only filter below drops it.
	agentItem.SetWriting(isWritingText(event.Payload))

	// Only messages with tool calls or results change the nested tools.
	if len(event.Payload.ToolCalls()) == 0 && len(event.Payload.ToolResults()) == 0 {
		return nil
	}

	// Child messages are the only clock this run has: neither ToolCall nor
	// ToolResult carries a timestamp of its own.
	agentItem.MarkActivity(event.Payload.CreatedAt)

	// Get existing nested tools.
	nestedTools := agentItem.NestedTools()

	// Update or create nested tool calls.
	for _, tc := range event.Payload.ToolCalls() {
		found := false
		for _, existingTool := range nestedTools {
			if existingTool.ToolCall().ID == tc.ID {
				existingTool.SetToolCall(tc)
				found = true
				break
			}
		}
		if !found {
			// Create a new nested tool item. Animation is driven by the
			// parent AgentToolMessageItem's tick chain via AdvanceFrame,
			// so we do not start an independent tick chain here.
			nestedItem := chat.NewToolMessageItem(m.com.Styles, event.Payload.ID, tc, nil, false, m.com.Workspace.WorkingDir())
			if simplifiable, ok := nestedItem.(chat.Compactable); ok {
				simplifiable.SetCompact(true)
			}
			nestedTools = append(nestedTools, nestedItem)
		}
	}

	// Update nested tool results.
	for _, tr := range event.Payload.ToolResults() {
		for _, nestedTool := range nestedTools {
			if nestedTool.ToolCall().ID == tr.ToolCallID {
				nestedTool.SetResult(&tr)
				break
			}
		}
	}

	// Update the agent item with the new nested tools.
	agentItem.SetNestedTools(nestedTools)

	// Update the chat so it updates the index map for animations to work as expected
	m.chat.UpdateNestedToolIDs(toolCallID)

	if m.chat.Follow() {
		if cmd := m.chat.ScrollToBottomAndSelectLast(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	}

	return tea.Sequence(cmds...)
}

func (m *UI) activateSession(msg loadSessionMsg) []tea.Cmd {
	var cmds []tea.Cmd
	if len(m.pendingSessionInputs) > 0 {
		// NOTE: A late creation must not consume the next landing page's inputs.
		m.sessionCreateGen++
		m.interruptedInputs = m.pendingSessionInputs
		m.pendingSessionInputs = nil
		cmds = append(cmds, util.ReportWarn("Session changed. Start a new session to recover your unsent input."))
	}
	// Sub-session navigation: push/pop deferred to here so a
	// failed load (which sends ReportError, not loadSessionMsg)
	// never touches the stack.
	if msg.enterFrame != nil {
		// NOTE: A parent rename may have landed while loading the child.
		frame := *msg.enterFrame
		frame.updateTitle(m.session)
		m.sessionStack = append(m.sessionStack, frame)
	}
	if msg.leaveLevel && len(m.sessionStack) > 0 {
		m.sessionStack = m.sessionStack[:len(m.sessionStack)-1]
	}
	if msg.truncateStackTo != nil && *msg.truncateStackTo <= len(m.sessionStack) {
		m.sessionStack = m.sessionStack[:*msg.truncateStackTo]
	}
	if msg.clearStack {
		m.sessionStack = nil
	}
	m.historyReset()
	if msg.draftAfter != nil {
		m.applyDraft(*msg.draftAfter)
	}
	if m.forceCompactMode {
		m.isCompact = true
	}
	focus := m.focus
	isBranch := msg.isBranch
	if msg.session.ParentSessionID != "" && !isBranch {
		// The editor is closed off down here, so leaving focus in it
		// would strand the user in a box that cannot take input. A
		// branch keeps its editor, so it keeps the focus too.
		focus = uiFocusMain
		m.textarea.Blur()
		m.chat.Focus()
	}
	m.setState(uiChat, focus)
	switched := !m.hasSession() || m.session.ID != msg.session.ID
	m.com.SessionTitles.ApplySince(msg.titleRevision, msg.session)
	m.session = msg.session
	m.sessionLoadRequestedAt = msg.requestedAt
	m.sessionIsBranch = isBranch
	m.branchProbeGen++
	// NOTE: A fork or abort may have raced the load's liveness check.
	if m.hasParentSession() && msg.branchEventGen != m.branchEventGen {
		cmds = append(cmds, m.dispatchBranchStatusRefresh())
	}
	m.sessionFiles = msg.files
	// Session switch: the memoized busy state and queued prompts
	// belong to the previous session. Drop them and re-fetch
	// off-thread so the queue pill and esc behavior track the new
	// session instead of a stale one.
	m.invalidateBusyCaches()
	if switched {
		m.attachmentLoads = nil
		m.isCanceling = false
		// NOTE: Invalidating keeps the value, and the probe for the new
		// session may be a cycle away. Until it lands the old session's
		// answer would gate the new transcript's animations.
		m.sessionBusyCache = ttlCache[bool]{}
		m.backgroundAgentsCache = ttlCache[int]{}
		// NOTE: The previous transcript would otherwise stay on screen,
		// and be laid out at the new size, until the new one arrives.
		m.chat.ClearMessages()
		if q := m.bangQueues[m.session.ID]; q != nil {
			m.chat.AppendMessages(q.pending)
			cmds = append(cmds, q.pending.StartAnimation())
		}
	}
	m.invalidatePromptQueue()
	m.promptQueue = 0
	m.promptQueueItems = nil
	m.promptQueueCheckedAt = time.Time{}
	if cmd := m.restoreStashedPrompts(msg.session.ID); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.dispatchBusyRefresh(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.dispatchPromptQueueRefresh(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	cmds = append(cmds, m.startLSPs(msg.lspFilePaths()))
	m.transcript = transcriptWindow{sessionID: m.session.ID}
	if cmd := m.syncTurnSpinner(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	// Reload prompt history for the new session.
	cmds = append(cmds, m.loadPromptHistory())
	m.updateLayoutAndSize()
	return cmds
}

// NOTE: Consecutive commands can have identical text and output.
func mergeShellItems(items []chat.MessageItem, completed []*shellExecution, q *shellQueue) []chat.MessageItem {
	var positions map[string]int
	for i, item := range items {
		if stored, ok := item.(*storedShell); ok {
			if positions == nil {
				positions = make(map[string]int)
			}
			positions[stored.messageID] = i
			items[i] = stored.ShellItem
		}
	}
	merge := func(run *shellExecution) {
		if id := run.messageID.Load(); id != nil {
			if i, ok := positions[*id]; ok {
				items[i] = run.pending
				return
			}
		}
		items = append(items, run.pending)
	}
	for _, run := range completed {
		merge(run)
	}
	if q != nil {
		merge(q.shellExecution)
	}
	return items
}

// handleSessionMessages handles sessionMessagesMsg.
func (m *UI) handleSessionMessages(msg sessionMessagesMsg) []tea.Cmd {
	if msg.transcriptRead != m.loadingTranscript || msg.sessionID != m.currentSessionID() {
		return nil
	}
	m.loadingTranscript = nil
	m.control.history = remoteHistory{}
	m.clearSessionLoading()
	if msg.err != nil {
		m.transcript.unavailable = true
		expire := m.finishRemoteNotice(msg.notice, "error", "Could not load messages. Check the host.")
		return []tea.Cmd{tea.Batch(util.ReportError(msg.err), expire)}
	}
	m.finishRemoteNotice(msg.notice, "", "")
	var cmds []tea.Cmd
	if !m.sessionLoadRequestedAt.IsZero() {
		slog.Debug(
			"Session transcript shown",
			"session_id", msg.sessionID,
			"since_request", time.Since(m.sessionLoadRequestedAt),
		)
	}
	m.lastUserMessageTime = msg.lastUserMessageTime
	m.transcript = transcriptWindow{
		sessionID: msg.sessionID,
		oldestID:  msg.oldestID,
		hasOlder:  msg.hasOlder && msg.oldestID != "",
		outcomes:  msg.outcomes,
	}
	msg.translations.apply(msg.items)
	msg.items = mergeShellItems(msg.items, msg.completed, m.bangQueues[msg.sessionID])
	if cmd := m.applySessionItems(msg.items); cmd != nil {
		cmds = append(cmds, cmd)
	}
	for _, event := range msg.live {
		cmds = append(cmds, m.handleMessageEvent(event)...)
	}
	// NOTE: Without warming, the first scroll computes the total height
	// of the whole transcript in one blocking pass to size the
	// scrollbar. The layout runs first so the list takes the
	// scrollbar-adjusted width now; otherwise the layout pass at warm
	// completion changes the width and drops everything just warmed.
	m.updateLayoutAndSize()
	cmds = append(cmds, m.chat.BeginWarm())
	return cmds
}

func (m *UI) recordPendingTranslation(msg message.Message) {
	if read := m.loadingTranscript; read != nil && read.sessionID == msg.SessionID {
		read.translations.record(msg)
	}
	if w := &m.transcript; w.loading && w.sessionID == msg.SessionID {
		w.translations.record(msg)
	}
}

func (m *UI) handleTranslation(msg message.Message) tea.Cmd {
	if msg.SessionID != m.currentSessionID() {
		return nil
	}
	m.recordPendingTranslation(msg)
	item, ok := m.chat.MessageItem(msg.ID).(*chat.AssistantMessageItem)
	if !ok || item.Message().Translation == msg.Translation {
		return nil
	}
	if m.chat.ShowTranslation() {
		m.control.history.watchTranslation(m.chat, item)
	}
	item.SetTranslation(msg.Translation)
	if m.chat.ShowTranslation() && m.chat.Follow() {
		return m.chat.ScrollToBottom()
	}
	return nil
}

// handleMessageEvent handles pubsub.Event[message.Message].
func (m *UI) handleMessageEvent(msg pubsub.Event[message.Message]) []tea.Cmd {
	var cmds []tea.Cmd
	// Check if this is a child session message for an agent tool.
	if m.session == nil {
		return cmds
	}
	// NOTE: The opening turn can stream while inherited history loads.
	if read := m.loadingTranscript; read != nil && read.sessionID == msg.Payload.SessionID && m.hasParentSession() {
		read.recordLive(msg)
	}
	if msg.Type == message.TranslationEvent {
		if cmd := m.handleTranslation(msg.Payload); cmd != nil {
			cmds = append(cmds, cmd)
		}
		return cmds
	}
	if msg.Payload.SessionID != m.session.ID {
		// This might be a child session message from an agent tool.
		if cmd := m.handleChildSessionMessage(msg); cmd != nil {
			cmds = append(cmds, cmd)
		}
		return cmds
	}
	switch msg.Type {
	case pubsub.CreatedEvent:
		cmds = append(cmds, m.appendSessionMessage(msg.Payload))
		// A new message is a run boundary — a user prompt starting
		// a turn or the agent replying/dequeueing. Drop the
		// memoized busy state and re-fetch it and the queue
		// off-thread. Per-chunk UpdatedEvents deliberately do NOT
		// trigger this: during streaming that would put workspace
		// probes on every token.
		m.invalidateBusyCaches()
		m.invalidatePromptQueue()
		if cmd := m.dispatchBusyRefresh(); cmd != nil {
			cmds = append(cmds, cmd)
		}
		if cmd := m.dispatchPromptQueueRefresh(); cmd != nil {
			cmds = append(cmds, cmd)
		}
	case pubsub.UpdatedEvent:
		if msg.Payload.Role == message.User && msg.Payload.Translation != "" {
			m.recordPendingTranslation(msg.Payload)
		}
		cmds = append(cmds, m.updateSessionMessage(msg.Payload))
	case pubsub.DeletedEvent:
		// NOTE: A deletion can invalidate older pages in the browser.
		m.control.history = remoteHistory{}
		if msg.Payload.ID == m.transcript.oldestID {
			m.transcript.stale = true
		}
		m.chat.RemoveMessageWithToolCalls(msg.Payload.ID)
	}
	// Follow the turn: spin while the agent works, stop when it stops.
	if cmd := m.syncTurnSpinner(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return cmds
}

// handleTerminalVersion handles tea.TerminalVersionMsg.
func (m *UI) handleTerminalVersion(msg tea.TerminalVersionMsg) []tea.Cmd {
	var cmds []tea.Cmd
	termVersion := strings.ToLower(msg.Name)
	// Only enable progress bar for the following terminals.
	if !m.sendProgressBar {
		m.sendProgressBar = xstrings.ContainsAnyOf(termVersion, "ghostty", "iterm2", "rio")
	}
	// XTVERSION can arrive after the Kitty graphics query reply,
	// so re-evaluate placeholder support now that the terminal
	// is identified.
	if cmd := m.maybeReportImageSupport(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	if cmd := m.applyImageCaps(); cmd != nil {
		cmds = append(cmds, cmd)
	}
	return cmds
}
