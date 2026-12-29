package common

import (
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
)

// NOTE: A load and a later title event can share the same clock tick.
// Capture the UI loop's revision before dispatching each read.
type SessionTitles struct {
	revision uint64
	updates  map[string]sessionTitleUpdate
}

type sessionTitleUpdate struct {
	revision uint64
	text     message.BilingualText
}

func (t *SessionTitles) Revision() uint64 {
	return t.revision
}

func (t *SessionTitles) Record(s session.Session) {
	if t.updates == nil {
		t.updates = make(map[string]sessionTitleUpdate)
	}
	t.revision++
	t.updates[s.ID] = sessionTitleUpdate{revision: t.revision, text: s.TitleText()}
}

func (t *SessionTitles) Forget(id string) {
	delete(t.updates, id)
}

func (t *SessionTitles) ApplySince(revision uint64, s *session.Session) {
	change, ok := t.updates[s.ID]
	if !ok || change.revision <= revision {
		return
	}
	s.Title = change.text.Working
	s.TitleWorkingLanguage = change.text.WorkingLanguage
	s.TitleTranslation = change.text.Communication
}

func (t *SessionTitles) ApplyPageSince(revision uint64, page session.Page) {
	for i := range page.Sessions {
		t.ApplySince(revision, &page.Sessions[i])
	}
}
