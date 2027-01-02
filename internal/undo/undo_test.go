package undo

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/reminder"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// fixture wires a real, temporary-database-backed undo.Service the
// same way app.New does, so tests exercise the same SQL and the same
// disk operations undo runs in production.
type fixture struct {
	svc        Service
	messages   message.Service
	history    history.Service
	sessions   session.Service
	busy       *fakeBusyChecker
	workingDir string
}

// fakeBusyChecker lets tests mark specific sessions as having live
// agent activity, the same thing agent.Coordinator reports in
// production. LockSession hands back a real per-session mutex, the
// same way agent.Coordinator's own dispatch mutex works, so tests can
// verify undo actually holds a session reserved for the extent of an
// operation rather than just calling the method.
type fakeBusyChecker struct {
	busy   map[string]bool
	branch map[string]bool

	mu    sync.Mutex
	locks map[string]*sync.Mutex
	// locked, when set, is called synchronously every time LockSession
	// acquires a session's lock, letting a test observe each
	// acquisition as it happens.
	locked func(sessionID string)
}

func (f *fakeBusyChecker) IsSessionBusy(sessionID string) bool   { return f.busy[sessionID] }
func (f *fakeBusyChecker) IsSessionBranch(sessionID string) bool { return f.branch[sessionID] }

func (f *fakeBusyChecker) LockSession(ctx context.Context, sessionID string) (func(), bool) {
	f.mu.Lock()
	if f.locks == nil {
		f.locks = make(map[string]*sync.Mutex)
	}
	mu, ok := f.locks[sessionID]
	if !ok {
		mu = &sync.Mutex{}
		f.locks[sessionID] = mu
	}
	f.mu.Unlock()

	mu.Lock()
	if f.locked != nil {
		f.locked(sessionID)
	}
	return mu.Unlock, true
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	conn, err := db.Connect(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	q := db.New(conn)
	sessions := session.NewService(q, conn)
	messages := message.NewService(q)
	historySvc := history.NewService(q, conn)
	filetrackerSvc := filetracker.NewService(q)
	workingDir := t.TempDir()
	busy := &fakeBusyChecker{busy: map[string]bool{}, branch: map[string]bool{}}

	return fixture{
		svc:        NewService(messages, historySvc, sessions, filetrackerSvc, busy, workingDir, nil),
		messages:   messages,
		history:    historySvc,
		sessions:   sessions,
		busy:       busy,
		workingDir: workingDir,
	}
}

func (f fixture) newSession(t *testing.T) string {
	t.Helper()
	sess, err := f.sessions.Create(t.Context(), "test")
	require.NoError(t, err)
	return sess.ID
}

func (f fixture) userMessage(t *testing.T, sessionID, text string) {
	t.Helper()
	_, err := f.messages.Create(t.Context(), sessionID, message.CreateMessageParams{
		Role:  message.User,
		Parts: []message.ContentPart{message.TextContent{Text: text}},
	})
	require.NoError(t, err)
}

// editCall simulates one Edit tool call the same way the real tool
// leaves it behind: the file written to disk, its version chain in
// file history, and the assistant/tool message pair recording the
// call, so undo can be tested against the same data shapes the real
// tool produces without going through tool execution itself.
func (f fixture) editCall(t *testing.T, sessionID, path, oldContent, newContent string, created bool) {
	t.Helper()
	ctx := t.Context()

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(newContent), 0o644))

	if _, err := f.history.GetByPathAndSession(ctx, path, sessionID); err != nil {
		seed := oldContent
		if created {
			seed = ""
		}
		_, err := f.history.Create(ctx, sessionID, path, seed)
		require.NoError(t, err)
	}
	_, err := f.history.CreateVersion(ctx, sessionID, path, newContent)
	require.NoError(t, err)

	callID := uuid.New().String()
	input, err := json.Marshal(map[string]string{"file_path": path})
	require.NoError(t, err)
	_, err = f.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.ToolCall{ID: callID, Name: toolnames.Edit, Input: string(input)}},
	})
	require.NoError(t, err)

	meta, err := json.Marshal(tools.EditResponseMetadata{OldContent: oldContent, NewContent: newContent, Created: created})
	require.NoError(t, err)
	_, err = f.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: []message.ContentPart{message.ToolResult{ToolCallID: callID, Name: toolnames.Edit, Metadata: string(meta)}},
	})
	require.NoError(t, err)
}

// agentCall simulates one Agent (subagent) tool call: it creates the
// child session under the same derived ID the coordinator uses,
// invokes build to populate the child's own messages, then records
// the call and its result on the parent session.
func (f fixture) agentCall(t *testing.T, parentSessionID string, build func(childSessionID string)) string {
	t.Helper()
	ctx := t.Context()

	callID := uuid.New().String()
	msg, err := f.messages.Create(ctx, parentSessionID, message.CreateMessageParams{
		Role:  message.Assistant,
		Parts: []message.ContentPart{message.ToolCall{ID: callID, Name: toolnames.Agent, Input: "{}"}},
	})
	require.NoError(t, err)

	childID := f.sessions.CreateAgentToolSessionID(msg.ID, callID)
	_, err = f.sessions.CreateTaskSession(ctx, childID, parentSessionID, "sub")
	require.NoError(t, err)

	build(childID)

	_, err = f.messages.Create(ctx, parentSessionID, message.CreateMessageParams{
		Role:  message.Tool,
		Parts: []message.ContentPart{message.ToolResult{ToolCallID: callID, Name: toolnames.Agent, Content: "done"}},
	})
	require.NoError(t, err)
	return childID
}

func TestFindCut(t *testing.T) {
	t.Parallel()

	msg := func(id string, role message.MessageRole) message.Message {
		return message.Message{ID: id, Role: role}
	}
	reminderMsg := func(id string) message.Message {
		return message.Message{
			ID:    id,
			Role:  message.User,
			Parts: []message.ContentPart{message.TextContent{Text: reminder.Wrap("agent finished")}},
		}
	}

	tests := []struct {
		name string
		msgs []message.Message
		want int
	}{
		{
			name: "empty session",
			msgs: nil,
			want: -1,
		},
		{
			name: "no user message at all",
			msgs: []message.Message{msg("a1", message.Assistant), msg("t1", message.Tool)},
			want: -1,
		},
		{
			name: "single pending user message with no reply yet",
			msgs: []message.Message{msg("u1", message.User)},
			want: 0,
		},
		{
			name: "one completed turn following another",
			msgs: []message.Message{
				msg("u1", message.User), msg("a1", message.Assistant), msg("t1", message.Tool),
				msg("u2", message.User), msg("a2", message.Assistant), msg("t2", message.Tool),
			},
			want: 3,
		},
		{
			name: "consecutive queued user messages with no reply yet",
			msgs: []message.Message{
				msg("u1", message.User), msg("a1", message.Assistant),
				msg("u2", message.User), msg("u3", message.User),
			},
			want: 2,
		},
		{
			name: "a notification between assistant steps does not become the cut",
			msgs: []message.Message{
				msg("u1", message.User), msg("a1", message.Assistant), msg("t1", message.Tool),
				reminderMsg("n1"), msg("a2", message.Assistant),
			},
			want: 0,
		},
		{
			name: "a notification after the final reply is skipped too",
			msgs: []message.Message{
				msg("u1", message.User), msg("a1", message.Assistant),
				msg("u2", message.User), msg("a2", message.Assistant), reminderMsg("n1"),
			},
			want: 2,
		},
		{
			name: "only reminders and replies means nothing to undo",
			msgs: []message.Message{reminderMsg("n1"), msg("a1", message.Assistant)},
			want: -1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, findCut(tt.msgs))
		})
	}
}

func TestFirstUndoable(t *testing.T) {
	t.Parallel()

	msg := func(id string, role message.MessageRole) message.Message {
		return message.Message{ID: id, Role: role}
	}

	tests := []struct {
		name string
		msgs []message.Message
		base string
		want int
	}{
		{
			name: "no base means the whole session is undoable",
			msgs: []message.Message{msg("u1", message.User), msg("a1", message.Assistant)},
			base: "",
			want: 0,
		},
		{
			name: "a base that is not in the session imposes no limit",
			msgs: []message.Message{msg("u1", message.User), msg("a1", message.Assistant)},
			base: "gone",
			want: 0,
		},
		{
			name: "the opening turn behind the base is protected too",
			msgs: []message.Message{
				msg("u0", message.User), msg("a0", message.Assistant),
				msg("remind", message.User), msg("fork", message.User), msg("a1", message.Assistant),
				msg("u2", message.User), msg("a2", message.Assistant),
			},
			base: "a0",
			want: 4,
		},
		{
			name: "a branch with only its inherited history and a pending opening prompt",
			msgs: []message.Message{
				msg("u0", message.User), msg("a0", message.Assistant), msg("fork", message.User),
			},
			base: "a0",
			want: 3,
		},
		{
			name: "a base at the very end leaves nothing to undo",
			msgs: []message.Message{msg("u0", message.User), msg("a0", message.Assistant)},
			base: "a0",
			want: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, firstUndoable(tt.msgs, tt.base))
		})
	}
}

// A branch inherits its parent's history and then runs an opening turn
// from the fork prompt. Neither is the user's to undo: removing them
// would leave the branch with nothing to continue from, and the next
// undo would start deleting what belongs to the parent.
func TestUndoStopsAtABranchStartingPoint(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "parent question")
	base, err := f.messages.Create(ctx, sessionID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)
	sess, err := f.sessions.Get(ctx, sessionID)
	require.NoError(t, err)
	sess.BaseMessageID = base.ID
	_, err = f.sessions.Save(ctx, sess)
	require.NoError(t, err)

	f.userMessage(t, sessionID, "fork prompt")
	_, err = f.messages.Create(ctx, sessionID, message.CreateMessageParams{Role: message.Assistant})
	require.NoError(t, err)

	_, err = f.svc.Preview(ctx, sessionID)
	require.ErrorIs(t, err, ErrNothingToUndo, "the opening turn must not be undoable")

	f.userMessage(t, sessionID, "second turn")
	path := filepath.Join(f.workingDir, "branch.txt")
	f.editCall(t, sessionID, path, "", "second\n", true)

	preview, err := f.svc.Preview(ctx, sessionID)
	require.NoError(t, err)
	require.Equal(t, "second turn", preview.PoppedText)

	_, err = f.svc.Undo(ctx, sessionID, preview.CutMessageID)
	require.NoError(t, err)

	remaining, err := f.messages.List(ctx, sessionID)
	require.NoError(t, err)
	require.Len(t, remaining, 4, "the inherited history and the opening turn must survive")

	_, err = f.svc.Preview(ctx, sessionID)
	require.ErrorIs(t, err, ErrNothingToUndo)
}

// The files and images a popped user message carried must come back
// with its text, or undoing a turn silently drops them.
func TestUndoPopsAttachmentsWithTheText(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "first turn")
	_, err := f.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role:        message.User,
		Translation: "look at these",
		Parts: []message.ContentPart{
			message.TextContent{Text: "working language"},
			message.BinaryContent{Path: "/work/notes.txt", MIMEType: "text/plain", Data: []byte("notes")},
			message.BinaryContent{Path: "paste_1.png", MIMEType: "image/png", Data: []byte{0x89, 0x50}},
		},
	})
	require.NoError(t, err)

	preview, err := f.svc.Preview(ctx, sessionID)
	require.NoError(t, err)

	result, err := f.svc.Undo(ctx, sessionID, preview.CutMessageID)
	require.NoError(t, err)
	require.Equal(t, "first turn\n\nlook at these", result.PoppedText)
	require.Equal(t, []message.Attachment{
		{FilePath: "/work/notes.txt", FileName: "notes.txt", MimeType: "text/plain", Content: []byte("notes")},
		{FilePath: "paste_1.png", FileName: "paste_1.png", MimeType: "image/png", Content: []byte{0x89, 0x50}},
	}, result.PoppedAttachments)
}

func TestUndoNamesAttachmentsStoredWithoutAPath(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "first turn")
	_, err := f.messages.Create(ctx, sessionID, message.CreateMessageParams{
		Role: message.User,
		Parts: []message.ContentPart{
			message.TextContent{Text: "look at these"},
			message.BinaryContent{MIMEType: "image/png", Data: []byte{1}},
			message.BinaryContent{Path: "/work/notes.txt", MIMEType: "text/plain", Data: []byte("notes")},
			message.BinaryContent{MIMEType: "image/jpeg", Data: []byte{2}},
			message.BinaryContent{MIMEType: "application/pdf", Data: []byte("%PDF")},
		},
	})
	require.NoError(t, err)

	preview, err := f.svc.Preview(ctx, sessionID)
	require.NoError(t, err)

	result, err := f.svc.Undo(ctx, sessionID, preview.CutMessageID)
	require.NoError(t, err)

	var names []string
	for _, att := range result.PoppedAttachments {
		names = append(names, att.FileName)
	}
	require.Equal(t, []string{"image-1.png", "notes.txt", "image-2.jpg", "attachment-3.pdf"}, names)
}

func TestUndoRevertsTheLastTurnAndPopsItsText(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "first turn")
	path := filepath.Join(f.workingDir, "a.txt")
	f.editCall(t, sessionID, path, "", "first\n", true)

	f.userMessage(t, sessionID, "second turn")
	f.editCall(t, sessionID, path, "first\n", "second\n", false)

	preview, err := f.svc.Preview(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, "second turn", preview.PoppedText)
	require.Equal(t, []string{path}, preview.Revert)
	require.Empty(t, preview.Delete)
	require.Empty(t, preview.Skipped)

	result, err := f.svc.Undo(t.Context(), sessionID, preview.CutMessageID)
	require.NoError(t, err)
	require.Equal(t, "second turn", result.PoppedText)
	require.Equal(t, []string{path}, result.Reverted)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "first\n", string(content))

	remaining, err := f.messages.List(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, remaining, 3, "only the first turn's user/assistant/tool-result messages should survive")
}

func TestUndoSkipsFilesModifiedOutsideTheSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "edit two files")
	pathA := filepath.Join(f.workingDir, "a.txt")
	pathB := filepath.Join(f.workingDir, "b.txt")
	f.editCall(t, sessionID, pathA, "old a\n", "new a\n", false)
	f.editCall(t, sessionID, pathB, "old b\n", "new b\n", false)

	// Something outside Angela touches a.txt after the agent's edit.
	require.NoError(t, os.WriteFile(pathA, []byte("drifted\n"), 0o644))

	preview, err := f.svc.Preview(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, []string{pathB}, preview.Revert)
	require.Len(t, preview.Skipped, 1)
	require.Equal(t, pathA, preview.Skipped[0].Path)
	require.Equal(t, "modified outside the session", preview.Skipped[0].Reason)

	result, err := f.svc.Undo(t.Context(), sessionID, preview.CutMessageID)
	require.NoError(t, err)
	require.Equal(t, []string{pathB}, result.Reverted)

	driftedContent, err := os.ReadFile(pathA)
	require.NoError(t, err)
	require.Equal(t, "drifted\n", string(driftedContent), "a drifted file must be left exactly as found")

	revertedContent, err := os.ReadFile(pathB)
	require.NoError(t, err)
	require.Equal(t, "old b\n", string(revertedContent))
}

func TestUndoDistinguishesRefusedPreviewFromCommittedEdit(t *testing.T) {
	t.Parallel()
	s := service{workingDir: t.TempDir()}
	call := message.ToolCall{ID: "edit", Name: toolnames.Edit, Input: `{"file_path":"requested"}`}
	result := message.ToolResult{ToolCallID: call.ID, Name: call.Name, IsError: true, Metadata: `{"created":true,"new_content":"preview"}`}
	require.Empty(t, s.decodeToolResult(result, call))
	result.Metadata = `{"file_path":"actual","created":true,"new_content":"applied"}`
	require.Equal(t, []fileTouch{{path: filepath.Join(s.workingDir, "actual"), created: true}}, s.decodeToolResult(result, call))
}

func TestUndoRetainsTurnWhenCommittedResultWasLost(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.newSession(t)
	f.userMessage(t, id, "edit")
	_, err := f.messages.Create(t.Context(), id, message.CreateMessageParams{
		Role: message.Tool,
		Parts: []message.ContentPart{message.ToolResult{
			ToolCallID: "edit", Name: toolnames.Edit, IsError: true, Metadata: tools.MissingFileChangeMetadata,
		}},
	})
	require.NoError(t, err)
	msgs, err := f.messages.List(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	_, err = f.svc.Preview(t.Context(), id)
	require.ErrorContains(t, err, "committed file changes")
	_, err = f.svc.Undo(t.Context(), id, msgs[0].ID)
	require.ErrorContains(t, err, "committed file changes")
	msgs, err = f.messages.List(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
}

func TestUndoIgnoresUnrelatedToolMetadata(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	id := f.newSession(t)
	f.userMessage(t, id, "list")
	_, err := f.messages.Create(t.Context(), id, message.CreateMessageParams{
		Role: message.Tool,
		Parts: []message.ContentPart{message.ToolResult{
			ToolCallID: "list", Name: toolnames.LS, Metadata: tools.MissingFileChangeMetadata,
		}},
	})
	require.NoError(t, err)
	preview, err := f.svc.Preview(t.Context(), id)
	require.NoError(t, err)
	require.Empty(t, preview.Revert)
}

func TestWorkerFilePreviewRejectsOversizedRestore(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("a", 32<<20)
	rf := resolvedFile{path: "fixture", target: body, expected: body}
	_, err := rf.pack(false)
	require.ErrorContains(t, err, "64 MiB")
}

func TestWorkerFileLargeEscapedEdit(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "edited")
	locks := fsext.NewFileLocks(t.TempDir())
	// NOTE: These versions exceed 64 MiB as JSON, but are only 12 MiB
	// on disk. Neither escaping nor UTF-8 repair belongs in the transport.
	body := strings.Repeat("<>&", 2<<20)
	rf := resolvedFile{path: path, target: "old\xff" + body, expected: "new\xfe" + body}
	require.NoError(t, os.WriteFile(path, []byte(rf.expected), 0o600))
	preview, err := rf.pack(false)
	require.NoError(t, err)
	require.Less(t, len(preview), 7<<20)
	reason, err := WorkerFile(t.Context(), locks, preview)
	require.NoError(t, err)
	require.Empty(t, reason)

	apply, err := rf.pack(true)
	require.NoError(t, err)
	require.Less(t, len(apply), 13<<20)
	_, err = WorkerFile(t.Context(), locks, apply[:len(apply)-1])
	require.Error(t, err)
	reason, err = WorkerFile(t.Context(), locks, apply)
	require.NoError(t, err)
	require.Empty(t, reason)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.True(t, string(got) == rf.target)

	reason, err = WorkerFile(t.Context(), locks, apply)
	require.NoError(t, err)
	require.Equal(t, "modified outside the session", string(reason))
}

// resolveFile checks the file before the write, and another Angela process
// can write in between. revertFile is handed a file that passed that check
// and must look again under the lock.
func TestRevertFileRechecksTheFileUnderTheLock(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		disk        *string
		wantReason  string
		wantContent string
	}{
		{name: "still as the agent left it", disk: ptr("new\n"), wantContent: "old\n"},
		{name: "line endings are not drift", disk: ptr("new\r\n"), wantContent: "old\n"},
		{name: "written by another process", disk: ptr("other\n"), wantReason: "modified outside the session", wantContent: "other\n"},
		{name: "deleted by another process", wantReason: "deleted outside the session"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "a.txt")
			if tc.disk != nil {
				require.NoError(t, os.WriteFile(path, []byte(*tc.disk), 0o644))
			}
			s := &service{}

			reason := s.revertFile(t.Context(), resolvedFile{path: path, target: "old\n", expected: "new\n"})

			require.Equal(t, tc.wantReason, reason)
			if tc.disk == nil {
				require.NoFileExists(t, path, "a file that is gone must not be written back")
				return
			}
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, tc.wantContent, string(content))
		})
	}
}

func ptr[T any](v T) *T { return &v }

func TestUndoDeletesFilesTheTurnCreated(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "create a file")
	path := filepath.Join(f.workingDir, "new.txt")
	f.editCall(t, sessionID, path, "", "created content\n", true)

	preview, err := f.svc.Preview(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, []string{path}, preview.Delete)
	require.Empty(t, preview.Revert)

	result, err := f.svc.Undo(t.Context(), sessionID, preview.CutMessageID)
	require.NoError(t, err)
	require.Equal(t, []string{path}, result.Deleted)
	require.NoFileExists(t, path)
}

func TestUndoRevertsSubagentFilesAndDeletesTheChildSession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "delegate to a subagent")
	path := filepath.Join(f.workingDir, "sub.txt")
	childID := f.agentCall(t, sessionID, func(child string) {
		f.editCall(t, child, path, "before\n", "after\n", false)
	})

	preview, err := f.svc.Preview(t.Context(), sessionID)
	require.NoError(t, err)
	require.Equal(t, []string{path}, preview.Revert)

	result, err := f.svc.Undo(t.Context(), sessionID, preview.CutMessageID)
	require.NoError(t, err)
	require.Equal(t, []string{path}, result.Reverted)

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "before\n", string(content))

	_, err = f.sessions.Get(t.Context(), childID)
	require.Error(t, err, "the subagent session must not outlive the turn that created it")
}

func TestUndoPreservesEarlierEditToSameFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		branch bool
	}{
		{name: "ordinary turn"},
		{name: "branch opening turn", branch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := t.Context()
			parent := f.newSession(t)
			path := filepath.Join(f.workingDir, "shared.txt")
			f.userMessage(t, parent, "first turn")
			f.editCall(t, parent, path, "A", "B", false)
			f.userMessage(t, parent, "second turn")

			if tc.branch {
				f.agentCall(t, parent, func(child string) {
					forkCall, err := f.messages.GetLastAssistantMessage(ctx, parent)
					require.NoError(t, err)
					_, err = f.messages.ForkSession(ctx, parent, child, "", forkCall.ID)
					require.NoError(t, err)
					baseID, err := f.messages.GetLastMessageID(ctx, child)
					require.NoError(t, err)
					require.NotEmpty(t, baseID)
					sess, err := f.sessions.Get(ctx, child)
					require.NoError(t, err)
					sess.BaseMessageID = baseID
					_, err = f.sessions.Save(ctx, sess)
					require.NoError(t, err)

					f.userMessage(t, child, "fork prompt")
					f.editCall(t, child, path, "B", "C", false)
				})
			} else {
				f.editCall(t, parent, path, "B", "C", false)
			}

			preview, err := f.svc.Preview(ctx, parent)
			require.NoError(t, err)
			require.Equal(t, "second turn", preview.PoppedText)
			require.Equal(t, []string{path}, preview.Revert)
			result, err := f.svc.Undo(ctx, parent, preview.CutMessageID)
			require.NoError(t, err)
			require.Equal(t, []string{path}, result.Reverted)
			content, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, "B", string(content))
		})
	}
}

func TestUndoRefusesMissingBranchBase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := t.Context()
	parent := f.newSession(t)
	f.userMessage(t, parent, "start a branch")
	f.agentCall(t, parent, func(child string) {
		sess, err := f.sessions.Get(ctx, child)
		require.NoError(t, err)
		sess.BaseMessageID = "missing"
		_, err = f.sessions.Save(ctx, sess)
		require.NoError(t, err)
		f.userMessage(t, child, "fork prompt")
	})

	_, err := f.svc.Preview(ctx, parent)
	require.ErrorIs(t, err, message.ErrCursorNotFound)
}

type undoSummarySnapshot struct {
	session.Service
	snapshot session.Session
}

func (s undoSummarySnapshot) Get(context.Context, string) (session.Session, error) {
	return s.snapshot, nil
}

func TestClearDanglingSummaryPreservesBackgroundUpdates(t *testing.T) {
	t.Parallel()
	for _, currentSummary := range []string{"deleted", "replacement"} {
		t.Run(currentSummary, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			ctx := t.Context()
			id := f.newSession(t)
			sess, err := f.sessions.Get(ctx, id)
			require.NoError(t, err)
			sess.SummaryMessageID = "deleted"
			snapshot, err := f.sessions.Save(ctx, sess)
			require.NoError(t, err)
			sess.SummaryMessageID = currentSummary
			_, err = f.sessions.Save(ctx, sess)
			require.NoError(t, err)
			require.NoError(t, f.sessions.AddCost(ctx, id, 0.75))

			s := &service{sessions: undoSummarySnapshot{f.sessions, snapshot}}
			require.NoError(t, s.clearDanglingSummary(ctx, id, turnPlan{deletedMessageIDs: map[string]bool{"deleted": true}}))
			after, err := f.sessions.Get(ctx, id)
			require.NoError(t, err)
			if currentSummary == "deleted" {
				require.Empty(t, after.SummaryMessageID)
			} else {
				require.Equal(t, currentSummary, after.SummaryMessageID)
			}
			require.Equal(t, 0.75, after.Cost)
		})
	}
}

func TestUndoRejectsAStaleCutMessageID(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "hello")

	_, err := f.svc.Undo(t.Context(), sessionID, "not-the-real-cut-point")
	require.ErrorIs(t, err, ErrStale)
}

func TestPreviewReportsNothingToUndoOnAnEmptySession(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	_, err := f.svc.Preview(t.Context(), sessionID)
	require.ErrorIs(t, err, ErrNothingToUndo)
}

func TestUndoRefusesWhenTheSessionItselfIsBusy(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)
	f.userMessage(t, sessionID, "hello")

	f.busy.busy[sessionID] = true

	_, err := f.svc.Preview(t.Context(), sessionID)
	require.ErrorIs(t, err, ErrSessionBusy)

	_, err = f.svc.Undo(t.Context(), sessionID, "whatever")
	require.ErrorIs(t, err, ErrSessionBusy)
}

func TestUndoRefusesWhenASubagentSessionIsAnActiveBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "delegate to a branch")
	path := filepath.Join(f.workingDir, "sub.txt")
	childID := f.agentCall(t, sessionID, func(child string) {
		f.editCall(t, child, path, "before\n", "after\n", false)
	})

	// The branch's own ToolResult is already recorded (agentCall always
	// finishes it), but the coordinator still reports it as a live
	// branch: e.g. this process still has the parent tool call
	// suspended pending a merge decision.
	f.busy.branch[childID] = true

	_, err := f.svc.Preview(t.Context(), sessionID)
	require.ErrorIs(t, err, ErrSessionBusy)

	_, err = f.svc.Undo(t.Context(), sessionID, "whatever")
	require.ErrorIs(t, err, ErrSessionBusy)

	// A refused undo must not touch anything: the file stays as the
	// branch left it, and its session survives.
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after\n", string(content))
	_, err = f.sessions.Get(t.Context(), childID)
	require.NoError(t, err, "a busy child session must survive a refused undo")
}

// A branch the user is driving is a live branch for as long as its
// parent tool call stays suspended on it, so being one must not stop
// undo from running on the branch itself.
func TestUndoWorksOnTheSessionItselfBeingALiveBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "first turn")
	path := filepath.Join(f.workingDir, "branch.txt")
	f.editCall(t, sessionID, path, "", "first\n", true)

	f.busy.branch[sessionID] = true

	preview, err := f.svc.Preview(t.Context(), sessionID)
	require.NoError(t, err)

	_, err = f.svc.Undo(t.Context(), sessionID, preview.CutMessageID)
	require.NoError(t, err)

	_, err = os.Stat(path)
	require.True(t, os.IsNotExist(err), "the file the turn created must be deleted")
}

// TestUndoHoldsTheSessionReservedForTheWholeOperation is the
// regression test for the race the fix closes: checkBusy alone only
// observes one instant, so a turn that starts on the session right
// after it passes could previously run concurrently with Undo's file
// and message mutations. It verifies that once Undo has acquired its
// reservation, a second LockSession attempt for the same session — the
// same call a dispatched Run's own dispatch step makes — cannot
// proceed until Undo's file and message mutations are already done,
// not merely until its busy check has passed.
//
// The competing goroutine proves this by reading the mutations
// themselves (the reverted file, and the session's next undoable
// turn) right after it acquires the lock, rather than checking a flag
// the Undo goroutine would set after Undo itself returns. That flag
// can only be set from the calling goroutine after Undo's own
// reservation-release defer has already run, which unlocks the very
// mutex the competing goroutine is waiting on — leaving a real,
// unsynchronized gap that goroutine can win before the flag is ever
// set, regardless of whether the reservation logic is correct. Undo's
// mutations, in contrast, happen inside the critical section itself,
// so the mutex's own happens-before guarantee (an Unlock happens
// before the next Lock returns) makes them visible to whichever
// goroutine acquires the lock next, deterministically rather than by
// scheduling luck.
func TestUndoHoldsTheSessionReservedForTheWholeOperation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)

	f.userMessage(t, sessionID, "first turn")
	path := filepath.Join(f.workingDir, "a.txt")
	f.editCall(t, sessionID, path, "", "first\n", true)
	f.userMessage(t, sessionID, "second turn")
	f.editCall(t, sessionID, path, "first\n", "second\n", false)

	preview, err := f.svc.Preview(t.Context(), sessionID)
	require.NoError(t, err)

	// Fires the instant Undo's own top-level reservation is acquired —
	// the same moment a competing turn's own dispatch lock attempt
	// would start blocking in production.
	acquired := make(chan struct{}, 1)
	f.busy.locked = func(id string) {
		if id == sessionID {
			select {
			case acquired <- struct{}{}:
			default:
			}
		}
	}

	undoDone := make(chan struct{})
	go func() {
		defer close(undoDone)
		_, err := f.svc.Undo(t.Context(), sessionID, preview.CutMessageID)
		require.NoError(t, err)
	}()

	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("undo never acquired the session's reservation")
	}

	// Simulate a concurrent turn start racing in right after undo's
	// reservation was taken: the same LockSession call a dispatched Run
	// would make for this session. It must not proceed until Undo has
	// released its reservation at the very end of the operation, by
	// which point the file revert and the "second turn" message
	// deletion below are already complete.
	type raceObservation struct {
		ok          bool
		fileContent string
		poppedText  string
	}
	raceObserved := make(chan raceObservation, 1)
	go func() {
		release, ok := f.busy.LockSession(t.Context(), sessionID)
		obs := raceObservation{ok: ok}
		if ok {
			if b, err := os.ReadFile(path); err == nil {
				obs.fileContent = string(b)
			}
			if p, err := f.svc.Preview(t.Context(), sessionID); err == nil {
				obs.poppedText = p.PoppedText
			}
			release()
		}
		raceObserved <- obs
	}()

	select {
	case observed := <-raceObserved:
		require.True(t, observed.ok, "the concurrent LockSession attempt must succeed once undo releases its reservation")
		require.Equal(t, "first\n", observed.fileContent,
			"a concurrent turn start must not see the file until undo has reverted it")
		require.Equal(t, "first turn", observed.poppedText,
			"a concurrent turn start must not see the session until undo has removed the second turn")
	case <-time.After(2 * time.Second):
		t.Fatal("the concurrent LockSession attempt never completed")
	}
	<-undoDone
}

// TestUndoAbortsAndReleasesIfTheSessionBecomesBusyAfterReservation
// covers the narrower window a plain busy check cannot see: a turn
// that has already been dispatched but has not yet registered as
// active is invisible to IsSessionBusy alone. Undo must therefore
// re-check busy state after it holds the reservation, not only before
// acquiring it. This models a concurrent Run winning the race into its
// own dispatch lock and becoming active in the instant right after
// Undo's reservation is taken, and verifies Undo detects that, applies
// no mutation, and still releases the reservation on its way out.
func TestUndoAbortsAndReleasesIfTheSessionBecomesBusyAfterReservation(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sessionID := f.newSession(t)
	f.userMessage(t, sessionID, "hello")
	path := filepath.Join(f.workingDir, "a.txt")
	f.editCall(t, sessionID, path, "before\n", "after\n", false)

	preview, err := f.svc.Preview(t.Context(), sessionID)
	require.NoError(t, err)

	// The instant Undo's reservation is acquired, mark the session
	// busy — standing in for a concurrent Run that won the race into
	// its own dispatch lock a moment earlier and is now active.
	f.busy.locked = func(id string) {
		if id == sessionID {
			f.busy.busy[sessionID] = true
		}
	}

	_, err = f.svc.Undo(t.Context(), sessionID, preview.CutMessageID)
	require.ErrorIs(t, err, ErrSessionBusy)

	// Nothing was touched: the file is still what the (simulated)
	// active turn left it as, not reverted.
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "after\n", string(content))

	// The reservation was released on the way out: a fresh attempt
	// succeeds immediately rather than blocking on a leaked lock.
	f.busy.locked = nil
	release, ok := f.busy.LockSession(t.Context(), sessionID)
	require.True(t, ok)
	release()
}
