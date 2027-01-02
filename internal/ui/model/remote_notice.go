package model

import (
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/NaturalSelect/angela/internal/remote"
	"github.com/NaturalSelect/angela/internal/ui/util"
)

type remoteFeedback struct {
	target    *remoteOperation
	current   remote.Notice
	published remote.Notice
}

// NOTE: Pointer identity distinguishes concurrent requests in the same session.
type remoteOperation struct {
	sessionID  string
	generation uint64
}

type remoteOutcome struct {
	target *remoteOperation
	local  tea.Msg
	level  string
	text   string
}

type remoteNoticeExpired struct{ target *remoteOperation }

func (m *UI) startRemoteNotice(pending string) *remoteOperation {
	r := &m.control
	if r.generation == 0 || r.paused {
		return nil
	}
	target := &remoteOperation{sessionID: m.currentSessionID(), generation: r.generation}
	r.feedback.target = target
	if pending != "" {
		r.feedback.current = remote.Notice{Level: "info", Text: pending, Pending: true}
	}
	return target
}

// NOTE: Only the producer knows what can be shared. Never forward local errors.
func (target *remoteOperation) result(local tea.Msg, level, text string) tea.Msg {
	if target == nil {
		return local
	}
	return remoteOutcome{target: target, local: local, level: level, text: text}
}

func (target *remoteOperation) failed(err error, summary string) tea.Msg {
	return target.result(util.NewErrorMsg(err), "error", summary)
}

func (m *UI) currentRemoteOperation(target *remoteOperation) bool {
	return target != nil && target == m.control.feedback.target &&
		target.generation == m.control.generation && target.sessionID == m.currentSessionID()
}

func (m *UI) finishRemoteNotice(target *remoteOperation, level, text string) tea.Cmd {
	if !m.currentRemoteOperation(target) {
		return nil
	}
	feedback := &m.control.feedback
	feedback.current = remote.Notice{Level: level, Text: text}
	if text == "" {
		feedback.target = nil
		return nil
	}
	return tea.Tick(DefaultStatusTTL, func(time.Time) tea.Msg { return remoteNoticeExpired{target} })
}

func (m *UI) projectRemoteNotice(delta *remote.Changes, full, switchSession bool) {
	feedback := &m.control.feedback
	if switchSession && !m.currentRemoteOperation(feedback.target) {
		*feedback = remoteFeedback{}
	}
	if full || switchSession || feedback.published != feedback.current {
		feedback.published = feedback.current
		delta.Notice = new(feedback.current)
	}
}

func (m *UI) remoteSettingNotice(level, text string) tea.Cmd {
	if m.control.applying == nil {
		return nil
	}
	target := m.startRemoteNotice("")
	return m.finishRemoteNotice(target, level, text)
}

func (m *UI) reportBusy(local string) tea.Cmd {
	target := m.startRemoteNotice("")
	expire := m.finishRemoteNotice(target, "warning", "Agent is busy. Try again when the turn ends.")
	return tea.Batch(util.ReportWarn(local), expire)
}
