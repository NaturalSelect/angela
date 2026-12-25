package model

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/NaturalSelect/angela/internal/question"
	"github.com/NaturalSelect/angela/internal/ui/dialog"
)

// questionFormTestUI builds a fully laid-out UI (width/height set, a real
// textarea, an overlay) wired to a mock workspace. Both openBatchFormDialog
// and handleQuestionNotification are only reachable through a UI that has
// already been through updateLayoutAndSize once (openBatchFormDialog calls
// it again internally), which newDialogUI's zero-size UI does not provide.
func questionFormTestUI(t *testing.T) (*UI, *MockWorkspace) {
	t.Helper()

	u := newTestUI()
	ctrl := gomock.NewController(t)
	ws := NewMockWorkspace(ctrl)
	u.com.Workspace = ws
	u.dialog = dialog.NewOverlay()
	u.updateLayoutAndSize()
	return u, ws
}

func freeTextRequest(batchID string) question.Request {
	return question.Request{
		ID: batchID,
		Questions: []question.Question{{
			ID:   "q1",
			Type: question.TypeFreeText,
			Text: "What is your favorite color?",
		}},
	}
}

// ---------------------------------------------------------------------
// openBatchFormDialog / handleQuestionNotification (internal/ui/model/ui.go)
// ---------------------------------------------------------------------

func TestOpenBatchFormDialog_InstallsFormAndBlursTextarea(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	require.True(t, u.textarea.Focused())

	u.openBatchFormDialog(freeTextRequest("batch-1"))

	form, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok, "expected activeInline to be a *dialog.QuestionForm, got %T", u.activeInline)
	require.Equal(t, "batch-1", form.BatchID)
	require.False(t, u.textarea.Focused())
	require.Equal(t, uiFocusEditor, u.focus)
}

func TestOpenBatchFormDialog_QueuesConcurrentForms(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)

	u.openBatchFormDialog(freeTextRequest("batch-a"))
	first, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok)

	u.openBatchFormDialog(freeTextRequest("batch-b"))
	u.openBatchFormDialog(freeTextRequest("batch-c"))
	require.Same(t, first, u.activeInline)

	u.handleQuestionNotification(question.Notification{BatchID: "batch-b"})
	require.Same(t, first, u.activeInline)
	u.handleQuestionNotification(question.Notification{BatchID: "batch-a"})
	require.Equal(t, "batch-c", u.activeInline.(*dialog.QuestionForm).BatchID)
	u.handleQuestionNotification(question.Notification{BatchID: "batch-a"})
	require.Equal(t, "batch-c", u.activeInline.(*dialog.QuestionForm).BatchID)
}

func TestQuestionForms_LocalAnswerAdvancesWithoutLosingDraft(t *testing.T) {
	t.Parallel()

	u, ws := questionFormTestUI(t)
	u.openBatchFormDialog(freeTextRequest("first"))
	u.handleKeyPressMsg(keyMsg("x"))
	u.openBatchFormDialog(freeTextRequest("second"))
	u.openBatchFormDialog(freeTextRequest("third"))

	ws.EXPECT().QuestionAnswer("first", []question.Answer{{QuestionID: "q1", FillInText: "x"}}).Return(true)
	u.handleKeyPressMsg(keyMsg("enter"))
	require.Equal(t, "second", u.activeInline.(*dialog.QuestionForm).BatchID)
	ws.EXPECT().QuestionCancel("second").Return(true)
	u.handleKeyPressMsg(keyMsg("esc"))
	require.Equal(t, "third", u.activeInline.(*dialog.QuestionForm).BatchID)
}

func TestQuestionForms_ResolvedBeforeDelivery(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	s := question.NewService()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	events := s.Subscribe(ctx)
	notifications := s.SubscribeNotifications(ctx)
	req := freeTextRequest("late")
	req.Questions[0].Description = "Choose a color."
	go func() { _, _ = s.Ask(ctx, req) }()
	ev := <-events
	require.True(t, s.Cancel(ev.Payload.ID))
	n := <-notifications
	require.Equal(t, ev.Payload.ID, n.Payload.BatchID)
	u.Update(n)
	u.Update(ev)
	require.Nil(t, u.activeInline)
}

func TestOpenBatchFormDialog_EmptyQuestionsSliceDoesNotPanic(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	require.NotPanics(t, func() {
		u.openBatchFormDialog(question.Request{ID: "empty-batch"})
	})
	form, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok)
	require.Equal(t, "empty-batch", form.BatchID)
}

func TestOpenBatchFormDialog_OnAnswerReachesWorkspace(t *testing.T) {
	t.Parallel()

	u, ws := questionFormTestUI(t)
	want := []question.Answer{{QuestionID: "q1", FillInText: "blue"}}
	ws.EXPECT().QuestionAnswer("batch-1", want).Return(true)

	u.openBatchFormDialog(freeTextRequest("batch-1"))
	form, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok)
	require.NotNil(t, form.OnAnswer, "openBatchFormDialog must wire OnAnswer")

	form.OnAnswer(want)
}

func TestOpenBatchFormDialog_OnCancelReachesWorkspace(t *testing.T) {
	t.Parallel()

	u, ws := questionFormTestUI(t)
	ws.EXPECT().QuestionCancel("batch-1").Return(true)

	u.openBatchFormDialog(freeTextRequest("batch-1"))
	form, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok)
	require.NotNil(t, form.OnCancel, "openBatchFormDialog must wire OnCancel")

	form.OnCancel()
}

func TestHandleQuestionNotification_DismissesActiveFormAndRefocusesTextarea(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	u.openBatchFormDialog(freeTextRequest("batch-1"))
	require.NotNil(t, u.activeInline)
	require.False(t, u.textarea.Focused())

	u.handleQuestionNotification(question.Notification{BatchID: "batch-1"})

	require.Nil(t, u.activeInline)
	require.True(t, u.textarea.Focused())
}

func TestHandleQuestionNotification_MismatchedBatchIDKeepsForm(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	u.openBatchFormDialog(freeTextRequest("batch-1"))

	u.handleQuestionNotification(question.Notification{BatchID: "some-other-batch"})

	require.Equal(t, "batch-1", u.activeInline.(*dialog.QuestionForm).BatchID)
	require.False(t, u.textarea.Focused())
}

func TestHandleQuestionNotification_NoActiveFormIsNoOp(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	require.NotPanics(t, func() {
		u.handleQuestionNotification(question.Notification{BatchID: "whatever"})
	})
	require.Nil(t, u.activeInline)
}

func questionClick(t *testing.T, u *UI, label string) tea.MouseClickMsg {
	t.Helper()
	for y, line := range strings.Split(ansi.Strip(u.View().Content), "\n") {
		if prefix, _, ok := strings.Cut(line, label); ok {
			return tea.MouseClickMsg{X: ansi.StringWidth(prefix), Y: y, Button: uv.MouseLeft}
		}
	}
	t.Fatalf("question label %q not visible", label)
	return tea.MouseClickMsg{}
}

func TestUpdate_MouseClick_ExpandedQuestionRegainsFocus(t *testing.T) {
	t.Parallel()

	u, ws := newMockBusyUI(t)
	u.status = NewStatus(u.com, u)
	u.openBatchFormDialog(question.Request{ID: "batch", Questions: []question.Question{{
		ID: "pick", Type: question.TypeSingleChoice, Text: "Pick one",
		Choices: []question.Choice{{ID: "a", Label: "Alpha"}, {ID: "b", Label: "Beta"}},
	}}})
	u.Update(keyMsg("tab"))
	require.Equal(t, uiFocusMain, u.focus)

	u.Update(questionClick(t, u, "Beta"))
	require.Equal(t, uiFocusEditor, u.focus)
	other := questionClick(t, u, "Alpha")
	u.Update(tea.MouseMotionMsg{X: other.X, Y: other.Y})
	want := []question.Answer{{QuestionID: "pick", SelectedIDs: []string{"b"}}}
	ws.EXPECT().QuestionAnswer("batch", want).Return(true)
	u.Update(keyMsg("enter"))
	require.Nil(t, u.activeInline)
}

// ---------------------------------------------------------------------
// Mouse clicks on a collapsed question form (internal/ui/model/ui.go)
// ---------------------------------------------------------------------

func TestUpdate_MouseClick_CollapsedQuestionFormRefocusesOnClick(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	u.openBatchFormDialog(freeTextRequest("batch-1"))

	// Simulate having Tab'd away to the chat: the form loses editor
	// focus, and shrinking the height clears the 2/5 collapse threshold
	// for any non-trivial form, forcing the one-line summary render.
	u.focus = uiFocusMain
	u.height = 10
	u.updateLayoutAndSize()
	form, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok)
	require.True(t, u.shouldCollapseQuestion(form),
		"test setup must actually force the collapsed render path")
	require.Positive(t, u.layout.editor.Dx())
	require.Positive(t, u.layout.editor.Dy())

	u.Update(tea.MouseClickMsg{X: u.layout.editor.Min.X, Y: u.layout.editor.Min.Y})

	// Before the fix, every click was routed to the form's
	// HandleMouseClick first, which hit-tests against layout coordinates
	// from the last full (expanded) Draw. While collapsed that layout is
	// stale, so a click here must fall through handleClickFocus instead
	// of being swallowed or misrouted by the stale hit-test.
	require.Equal(t, uiFocusEditor, u.focus,
		"clicking the collapsed summary must re-expand and focus the form")
	require.Same(t, form, u.activeInline,
		"the same form must still be active, not cleared or replaced")
}

func TestUpdate_MouseClick_CollapsedQuestionFormOutsideEditorReachesChat(t *testing.T) {
	t.Parallel()

	u, _ := questionFormTestUI(t)
	u.openBatchFormDialog(freeTextRequest("batch-1"))
	u.focus = uiFocusMain
	u.height = 10
	u.updateLayoutAndSize()
	form, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok)
	require.True(t, u.shouldCollapseQuestion(form))
	require.Positive(t, u.layout.main.Dx())
	require.Positive(t, u.layout.main.Dy())

	// A click above the editor band, in the chat pane, must not be
	// captured by the collapsed form's stale hit-test: it stays routed
	// to the chat pane (e.g. so re-entering a parked branch by clicking
	// its Agent tool card keeps working).
	require.NotPanics(t, func() {
		u.Update(tea.MouseClickMsg{X: u.layout.main.Min.X, Y: u.layout.main.Min.Y})
	})
	require.Equal(t, uiFocusMain, u.focus)
	require.Same(t, form, u.activeInline,
		"a click outside the editor must not disturb the parked form")
}

func TestQuestionFormShortHelp_AdvertisesTabToViewChat(t *testing.T) {
	t.Parallel()

	// Tab is intercepted by the parent UI before it ever reaches the
	// form's own HandleKey, so nothing here exercises the keybinding
	// itself: this only guards that the hint advertising it stays in
	// ShortHelp, since that hint is the only place this behavior is
	// documented anywhere for the user.
	u, _ := questionFormTestUI(t)
	u.openBatchFormDialog(freeTextRequest("batch-1"))
	form, ok := u.activeInline.(*dialog.QuestionForm)
	require.True(t, ok)

	var found bool
	for _, b := range form.ShortHelp() {
		if b.Help().Key == "tab" {
			found = true
			require.Equal(t, "view chat", b.Help().Desc)
		}
	}
	require.True(t, found, "ShortHelp must advertise that tab views the chat")
}
