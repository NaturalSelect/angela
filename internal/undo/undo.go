// Package undo reverts the file edits and conversation messages of a
// session's most recently completed turn: the user message(s) that
// started it, whatever the agent replied and did in response, and any
// subagent sessions it spawned along the way.
package undo

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/NaturalSelect/angela/internal/agent/tools"
	"github.com/NaturalSelect/angela/internal/filepathext"
	"github.com/NaturalSelect/angela/internal/filetracker"
	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/session"
	"github.com/NaturalSelect/angela/internal/shim"
	"github.com/NaturalSelect/angela/internal/toolnames"
)

// ErrNothingToUndo reports that a session has no user message left to
// undo: either it is empty, or nothing in it is a user message.
var ErrNothingToUndo = errors.New("nothing to undo")

// ErrStale reports that the session changed between a Preview and the
// Undo that named its CutMessageID, so the turn Undo was asked to
// remove no longer matches what the session computes on its own.
// Undo recomputes the plan itself rather than trusting the caller's
// snapshot, so a stale request is refused instead of acting on
// outdated data.
var ErrStale = errors.New("session changed since the preview was taken")

// ErrSessionBusy reports that a session in scope for this turn still
// has agent activity this process is holding open. For the session
// undo was asked about that means a turn in progress. For a subagent
// session its last turn spawned it also means a branch whose parent
// tool call is suspended waiting on it. Undoing either would race that
// activity or delete a session out from under its suspended parent, so
// the whole plan is refused rather than computed against a turn that
// has not actually finished.
var ErrSessionBusy = errors.New("session has agent activity in progress")

// SkippedFile is a file undo left untouched, and why.
type SkippedFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Preview is what undoing a session's last turn would do, without
// doing it.
type Preview struct {
	// CutMessageID identifies the turn: it is the earliest message
	// Undo would remove, and must be passed back to Undo unchanged.
	CutMessageID string        `json:"cut_message_id"`
	PoppedText   string        `json:"popped_text"`
	MessageCount int           `json:"message_count"`
	Revert       []string      `json:"revert"`
	Delete       []string      `json:"delete"`
	Skipped      []SkippedFile `json:"skipped"`
}

// Result is what undoing a session's last turn actually did.
type Result struct {
	PoppedText string `json:"popped_text"`
	// PoppedAttachments are the files and images the removed user
	// messages carried, in message order, so they can be attached to
	// the next prompt along with PoppedText.
	PoppedAttachments []message.Attachment `json:"popped_attachments"`
	Reverted          []string             `json:"reverted"`
	Deleted           []string             `json:"deleted"`
	Skipped           []SkippedFile        `json:"skipped"`
	MessageCount      int                  `json:"message_count"`
}

// Service rolls back the last turn of a session: the files its tools
// touched are restored to how they were before the turn (or deleted,
// if the turn created them), and the turn itself is removed from
// history so its user messages can be retyped and sent again.
//
// A turn is undone as a whole: partial undo of a single tool call
// within a turn is not supported. Only tracked file-editing tools
// (Edit, MultiEdit, Write, LSPRename, LSPReplaceSymbol) are reverted;
// other side effects, notably anything a Bash call did, are not.
type Service interface {
	// Preview reports what Undo would do without doing it.
	Preview(ctx context.Context, sessionID string) (Preview, error)

	// Undo reverts the turn identified by cutMessageID, as returned by
	// a prior Preview for the same session. It recomputes the plan
	// from scratch and returns ErrStale if the session no longer
	// agrees the turn starts there, rather than trusting the caller's
	// snapshot.
	Undo(ctx context.Context, sessionID, cutMessageID string) (Result, error)
}

// BusyChecker reports whether a session has agent activity in this
// process that undo must not disturb, and lets undo reserve a session
// against a concurrent turn start for the extent of an undo operation.
// agent.Coordinator satisfies it without this package importing agent.
type BusyChecker interface {
	IsSessionBusy(sessionID string) bool
	IsSessionBranch(sessionID string) bool
	// LockSession blocks until it can guarantee sessionID is not about
	// to transition to a new active turn, then returns a release func
	// the caller must call exactly once. ok is false when the session
	// has no resolvable executor, meaning nothing runs there and there
	// is nothing to guard against; release is nil in that case.
	LockSession(ctx context.Context, sessionID string) (release func(), ok bool)
}

// sessionReservation accumulates the per-session locks Undo acquires as
// it discovers sessions to touch — the top-level session up front, then
// each subagent session as walkMessages finds it — and releases them
// all, in reverse acquisition order, exactly once. A nil
// *sessionReservation is valid and every method on it is a no-op, so
// Preview's read-only path (which must not hold anything) can share the
// same plan/walkMessages code as Undo by passing nil.
type sessionReservation struct {
	busy    BusyChecker
	locked  map[string]bool
	release []func()
}

// acquire locks sessionID against a concurrent turn start and remembers
// the release. Locking the same session twice within one reservation
// (which should not happen — session IDs are unique per turn — but
// would deadlock on a non-reentrant mutex if it ever did) is guarded
// against explicitly. A session with no resolvable executor has
// nothing to guard against and is silently skipped, matching how an
// unresolvable child session is already treated elsewhere in undo.
func (r *sessionReservation) acquire(ctx context.Context, sessionID string) {
	if r == nil {
		return
	}
	if r.locked == nil {
		r.locked = make(map[string]bool)
	}
	if r.locked[sessionID] {
		return
	}
	release, ok := r.busy.LockSession(ctx, sessionID)
	if !ok || release == nil {
		return
	}
	r.locked[sessionID] = true
	r.release = append(r.release, release)
}

// releaseAll releases every lock acquired so far, in reverse order.
func (r *sessionReservation) releaseAll() {
	if r == nil {
		return
	}
	for i := len(r.release) - 1; i >= 0; i-- {
		r.release[i]()
	}
	r.release = nil
}

type service struct {
	messages    message.Service
	history     history.Service
	sessions    session.Service
	filetracker filetracker.Service
	busy        BusyChecker
	workingDir  string
	fileLocks   *fsext.FileLocks
	worker      *shim.Supervisor
}

// NewService builds the undo service. workingDir must match the value
// every tracked tool resolves relative file paths against, so a
// path recorded by a tool call and a path read back here name the
// same file.
func NewService(
	messages message.Service,
	history history.Service,
	sessions session.Service,
	filetracker filetracker.Service,
	busy BusyChecker,
	workingDir string,
	fileLocks *fsext.FileLocks,
	workers ...*shim.Supervisor,
) Service {
	s := &service{
		messages:    messages,
		history:     history,
		sessions:    sessions,
		filetracker: filetracker,
		busy:        busy,
		workingDir:  workingDir,
		fileLocks:   fileLocks,
	}
	if len(workers) > 0 {
		s.worker = workers[0]
	}
	return s
}

// checkBusy refuses to compute or apply a plan touching the session
// undo was asked about while a turn is running on it. Being a live
// branch does not count: the user drives a branch directly, and
// undoing its own turns disturbs nothing its suspended parent is
// waiting on.
func (s *service) checkBusy(sessionID string) error {
	if s.busy.IsSessionBusy(sessionID) {
		return fmt.Errorf("%w: %s", ErrSessionBusy, sessionID)
	}
	return nil
}

// checkChildBusy is checkBusy for a subagent session a turn spawned.
// Such a session is also off limits while it is a live branch, since
// deleting it would pull it out from under the parent tool call still
// suspended on it.
func (s *service) checkChildBusy(sessionID string) error {
	if err := s.checkBusy(sessionID); err != nil {
		return err
	}
	if s.busy.IsSessionBranch(sessionID) {
		return fmt.Errorf("%w: %s", ErrSessionBusy, sessionID)
	}
	return nil
}

func (s *service) Preview(ctx context.Context, sessionID string) (Preview, error) {
	p, resolved, err := s.resolve(ctx, sessionID)
	if err != nil {
		return Preview{}, err
	}

	preview := Preview{
		CutMessageID: p.cutMessageID,
		PoppedText:   p.poppedText,
		MessageCount: p.messageCount,
	}
	for _, rf := range resolved {
		switch {
		case rf.skip != "":
			preview.Skipped = append(preview.Skipped, SkippedFile{Path: rf.path, Reason: rf.skip})
		case rf.created:
			preview.Delete = append(preview.Delete, rf.path)
		default:
			preview.Revert = append(preview.Revert, rf.path)
		}
	}
	return preview, nil
}

func (s *service) Undo(ctx context.Context, sessionID, cutMessageID string) (Result, error) {
	// Reserve the top-level session before doing anything else — even
	// before the busy check — and every subagent session plan()
	// discovers along the way (see walkMessages), holding all of them
	// until this call returns. checkBusy only observes one instant;
	// without a reservation held across the whole operation, a turn
	// that starts on this session right after the check would run
	// concurrently with the file, session and message mutations below.
	// Reserving first, then checking busy, closes that window: nothing
	// in this process can transition a reserved session to a new
	// active turn until release below runs.
	reservation := &sessionReservation{busy: s.busy}
	defer reservation.releaseAll()
	reservation.acquire(ctx, sessionID)

	if err := s.checkBusy(sessionID); err != nil {
		return Result{}, err
	}
	p, err := s.plan(ctx, sessionID, reservation)
	if err != nil {
		return Result{}, err
	}
	resolved, err := s.resolveFiles(ctx, p.files)
	if err != nil {
		return Result{}, err
	}
	if p.cutMessageID != cutMessageID {
		return Result{}, ErrStale
	}

	result := Result{PoppedText: p.poppedText, PoppedAttachments: p.poppedAttachments}

	// Files first, messages last: if a message delete were to fail
	// after files had already been reverted, the user still gets
	// their files back and can retry. The reverse order would risk
	// losing the conversation for nothing.
	for _, rf := range resolved {
		if rf.skip == "" {
			if s.worker != nil {
				rf.skip, err = s.workerFile(ctx, rf, true)
				if err != nil {
					return result, fmt.Errorf("undo interrupted; inspect %q before retrying, history retained: %w", rf.path, err)
				}
			} else {
				rf.skip = s.revertFile(ctx, rf)
			}
		}
		switch {
		case rf.skip != "":
			result.Skipped = append(result.Skipped, SkippedFile{Path: rf.path, Reason: rf.skip})
		case rf.created:
			result.Deleted = append(result.Deleted, rf.path)
		default:
			result.Reverted = append(result.Reverted, rf.path)
			// The file on disk is now exactly what the agent saw
			// before this turn, and that read is still further back
			// in history (undo never touches it), so recording it
			// again keeps the next edit from being refused as
			// "modified since read" against the turn we just removed.
			s.filetracker.RecordRead(ctx, sessionID, rf.path)
		}
	}

	if err := s.clearDanglingSummary(ctx, sessionID, p); err != nil {
		return Result{}, err
	}

	// Subagent sessions are not linked to their parent by a foreign
	// key, so nothing deletes them on its own; Undo must do it, or
	// they and their file history outlive the turn that created them.
	// Deleting a session also deletes its descendants, so a nested
	// one may already be gone by the time its entry comes up.
	for _, childID := range p.childSessions {
		if err := s.sessions.Delete(ctx, childID); err != nil && !errors.Is(err, session.ErrSessionNotFound) {
			slog.Error("Failed to delete subagent session during undo", "session_id", childID, "error", err)
		}
	}

	n, err := s.messages.DeleteFrom(ctx, sessionID, cutMessageID)
	if err != nil {
		return Result{}, err
	}
	result.MessageCount = n

	return result, nil
}

// clearDanglingSummary blanks the session's SummaryMessageID when it
// names a message this undo is about to delete, so a session is never
// left pointing at a summary that no longer exists. The context those
// messages held is not lost: undo never deletes the messages a
// summary was built from, only the turn after it.
func (s *service) clearDanglingSummary(ctx context.Context, sessionID string, p turnPlan) error {
	sess, err := s.sessions.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	if sess.SummaryMessageID == "" || !p.deletedMessageIDs[sess.SummaryMessageID] {
		return nil
	}
	return s.sessions.ClearSummaryIfMatches(ctx, sessionID, sess.SummaryMessageID)
}

// resolve computes the turn plan for sessionID and checks every file
// it touched against the current state of disk. It is Preview's
// read-only path: no reservation is held, since nothing here mutates
// anything and holding a lock across it would only cost concurrency
// for no correctness benefit. Undo computes the same plan itself,
// through plan, so the two can never disagree about what a turn would
// do — but Undo holds a reservation across its own call, which resolve
// does not need.
func (s *service) resolve(ctx context.Context, sessionID string) (turnPlan, []resolvedFile, error) {
	if err := s.checkBusy(sessionID); err != nil {
		return turnPlan{}, nil, err
	}
	p, err := s.plan(ctx, sessionID, nil)
	if err != nil {
		return turnPlan{}, nil, err
	}
	files, err := s.resolveFiles(ctx, p.files)
	return p, files, err
}

// turnPlan is the fully resolved shape of a session's last turn: the
// message range it spans, the text to hand back to the editor, the
// subagent sessions it spawned, and what its tracked tool calls did
// to which files.
type turnPlan struct {
	cutMessageID      string
	poppedText        string
	poppedAttachments []message.Attachment
	messageCount      int
	deletedMessageIDs map[string]bool
	childSessions     []string
	files             map[string]fileAction
}

// plan locates sessionID's last turn and walks it for file actions.
// It returns ErrNothingToUndo if the session holds no user message
// past its starting point (see firstUndoable).
// reserve is nil for Preview's read-only path; Undo passes its
// reservation so every subagent session found while walking is locked
// against a concurrent turn start the moment it is discovered, and
// stays locked until Undo itself releases it.
func (s *service) plan(ctx context.Context, sessionID string, reserve *sessionReservation) (turnPlan, error) {
	msgs, err := s.messages.List(ctx, sessionID)
	if err != nil {
		return turnPlan{}, err
	}
	sess, err := s.sessions.Get(ctx, sessionID)
	if err != nil {
		return turnPlan{}, err
	}

	first := firstUndoable(msgs, sess.BaseMessageID)
	cut := findCut(msgs[first:])
	if cut < 0 {
		return turnPlan{}, ErrNothingToUndo
	}
	cut += first

	toDelete := msgs[cut:]
	deletedIDs := make(map[string]bool, len(toDelete))
	var poppedTexts []string
	var poppedAttachments []message.Attachment
	unnamed := 0
	for _, m := range toDelete {
		deletedIDs[m.ID] = true
		if m.Role == message.User && !m.IsReminder() {
			poppedTexts = append(poppedTexts, m.TypedText())
			for _, bc := range m.BinaryContent() {
				att := message.Attachment{FilePath: bc.Path, MimeType: bc.MIMEType, Content: bc.Data}
				if bc.Path != "" {
					att.FileName = filepath.Base(bc.Path)
				} else {
					unnamed++
					att.FileName = unnamedAttachmentName(bc.MIMEType, unnamed)
				}
				poppedAttachments = append(poppedAttachments, att)
			}
		}
	}

	walk := &walkState{actions: make(map[string]fileAction)}
	if err := s.walkMessages(ctx, sessionID, toDelete, reserve, walk); err != nil {
		return turnPlan{}, err
	}

	return turnPlan{
		cutMessageID:      msgs[cut].ID,
		poppedText:        strings.Join(poppedTexts, "\n\n"),
		poppedAttachments: poppedAttachments,
		messageCount:      len(toDelete),
		deletedMessageIDs: deletedIDs,
		childSessions:     walk.childSessions,
		files:             walk.actions,
	}, nil
}

// unnamedAttachmentName builds a display name for an attachment that was
// stored without a path, such as an image sent by an editor over ACP. n
// numbers the unnamed attachments of one undo so the names stay distinct.
func unnamedAttachmentName(mimeType string, n int) string {
	base, _, _ := strings.Cut(mimeType, ";")
	kind, subtype, _ := strings.Cut(strings.ToLower(strings.TrimSpace(base)), "/")
	subtype = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, subtype)
	switch subtype {
	case "jpeg":
		subtype = "jpg"
	case "":
		subtype = "bin"
	}
	if kind == "image" {
		return fmt.Sprintf("image-%d.%s", n, subtype)
	}
	return fmt.Sprintf("attachment-%d.%s", n, subtype)
}

// firstUndoable returns the index of the first message undo may
// remove. An ordinary session starts at 0. A branch starts after the
// history it inherited from its parent and after its opening turn:
// the run of user messages right behind baseMessageID, which holds the
// fork prompt the branch was started from. Removing that turn would
// leave the branch with nothing to continue from, and the next undo
// would start eating the parent's history. A base message that is not
// in msgs imposes no limit.
func firstUndoable(msgs []message.Message, baseMessageID string) int {
	if baseMessageID == "" {
		return 0
	}
	base := slices.IndexFunc(msgs, func(m message.Message) bool { return m.ID == baseMessageID })
	if base < 0 {
		return 0
	}
	i := base + 1
	for i < len(msgs) && msgs[i].Role == message.User {
		i++
	}
	return i
}

// findCut returns the index of the earliest message in the run of user
// messages that drove the turn. The turn's prompt is the last user
// message that is real input: reminders persisted between steps, such
// as background agent notifications, are skipped so they cannot be
// mistaken for the prompt, and everything after that prompt is the
// turn's reply. Consecutive user messages are then collected back from
// the prompt to the first non-user message or the top of the session.
// Returns -1 if msgs holds no real user message.
func findCut(msgs []message.Message) int {
	i := len(msgs) - 1
	for i >= 0 && (msgs[i].Role != message.User || msgs[i].IsReminder()) {
		i--
	}
	if i < 0 {
		return -1
	}
	for i > 0 && msgs[i-1].Role == message.User {
		i--
	}
	return i
}

// fileAction is what a walk decided happened to one file during the
// turn: the content to restore it to (or, if created, to delete it
// back to not existing), and which session's file history holds the
// content the walk most recently found for it.
type fileAction struct {
	target          string
	created         bool
	latestSessionID string
}

// walkState accumulates the result of walking a turn's messages,
// including every subagent session recursed into along the way.
type walkState struct {
	actions       map[string]fileAction
	childSessions []string
}

// walkMessages scans msgs newest first, recording what each tracked
// file-editing tool call did and recursing into any subagent session
// an Agent tool call spawned. Walking newest-to-oldest and always
// overwriting a path's target/created on every match, but only
// setting latestSessionID the first time the path is seen, means a
// path touched more than once resolves target/created to its oldest
// touch (the state to restore) while latestSessionID stays pinned to
// its newest touch (whose recorded history holds the drift-check
// baseline). Recursing into a subagent session at the point its Agent
// call appears keeps that ordering correct across session boundaries
// too: the whole subagent call completes atomically from its parent's
// point of view, so nothing else in the parent can be interleaved
// with it.
//
// reserve is nil for Preview's read-only path. When Undo passes its
// reservation, every subagent session found here is locked against a
// concurrent turn start before its busy check runs, immediately on
// discovery, and stays locked until Undo releases the whole
// reservation — the same guarantee Undo gives the top-level session.
func (s *service) walkMessages(ctx context.Context, ownerSessionID string, msgs []message.Message, reserve *sessionReservation, out *walkState) error {
	toolCalls := make(map[string]message.ToolCall)
	for _, msg := range msgs {
		for _, tc := range msg.ToolCalls() {
			toolCalls[tc.ID] = tc
		}
	}

	for i := len(msgs) - 1; i >= 0; i-- {
		msg := msgs[i]

		for _, tr := range msg.ToolResults() {
			if tr.Metadata == tools.MissingFileChangeMetadata && tools.RecordsFileChanges(tr.Name) {
				return fmt.Errorf("cannot undo: %s may have committed file changes but its result was lost; inspect the files manually", tr.Name)
			}
			for _, touch := range s.decodeToolResult(tr, toolCalls[tr.ToolCallID]) {
				a, seen := out.actions[touch.path]
				if !seen {
					a.latestSessionID = ownerSessionID
				}
				a.target = touch.target
				a.created = touch.created
				out.actions[touch.path] = a
			}
		}

		for _, tc := range msg.ToolCalls() {
			if tc.Name != toolnames.Agent {
				continue
			}
			childID := s.sessions.CreateAgentToolSessionID(msg.ID, tc.ID)
			child, err := s.sessions.Get(ctx, childID)
			if err != nil {
				// Never dispatched: refused, or the agent was
				// unavailable before a session could be created.
				continue
			}
			reserve.acquire(ctx, child.ID)
			if err := s.checkChildBusy(child.ID); err != nil {
				return err
			}
			childMsgs, err := s.messages.ListSince(ctx, child.ID, child.BaseMessageID)
			if err != nil {
				return fmt.Errorf("listing subagent session %s: %w", child.ID, err)
			}
			if child.BaseMessageID != "" {
				if len(childMsgs) == 0 || childMsgs[0].ID != child.BaseMessageID {
					return fmt.Errorf("locating base message %s in subagent session %s: %w", child.BaseMessageID, child.ID, message.ErrCursorNotFound)
				}
				childMsgs = childMsgs[1:]
			}
			out.childSessions = append(out.childSessions, child.ID)
			if err := s.walkMessages(ctx, child.ID, childMsgs, reserve, out); err != nil {
				return err
			}
		}
	}
	return nil
}

// fileTouch is one tracked tool call's effect on one file.
type fileTouch struct {
	path    string
	target  string
	created bool
}

// decodeToolResult resolves a tool's recorded paths for undo.
func (s *service) decodeToolResult(tr message.ToolResult, call message.ToolCall) []fileTouch {
	input := call.Input
	// NOTE: Errors can carry a refused preview. Only a committed target in
	// the result itself can establish a change in that case.
	if call.ID == "" || tr.IsError {
		input = ""
	}
	var touches []fileTouch
	for _, c := range tools.DecodeFileChanges(tr.Name, input, tr.Metadata) {
		touches = append(touches, fileTouch{path: filepathext.SmartJoin(s.workingDir, c.Path), target: c.OldContent, created: c.Created})
	}
	return touches
}

// resolvedFile is a file action checked against the current state of
// disk, ready to preview or apply.
type resolvedFile struct {
	path    string
	target  string
	created bool
	// expected is the content the agent left the file with, with line
	// endings normalized. Disk holding anything else means drift.
	expected string
	// skip explains why this file will not be touched. Empty means
	// undo can safely act on it.
	skip string
}

var errFileDrifted = errors.New("file changed since it was checked")

// driftReason says why the file as it is now is not the one undo last saw
// the agent leave, or "" when it still is.
func (rf resolvedFile) driftReason(disk []byte, exists bool) string {
	if !exists {
		// A created file that is already gone needs nothing further:
		// disk already matches what undo would leave it as.
		if rf.created {
			return ""
		}
		return "deleted outside the session"
	}
	diskContent, _ := fsext.ToUnixLineEndings(string(disk))
	if diskContent != rf.expected {
		return "modified outside the session"
	}
	return ""
}

// revertFile writes the pre-turn content back and returns why it left the
// file alone, or "" once it is reverted. The drift check runs under the
// file's lock: another Angela process sharing the data directory may write
// between resolveFile and here, and that edit must not be overwritten.
func (s *service) revertFile(ctx context.Context, rf resolvedFile) string {
	if rf.created {
		var reason string
		err := s.fileLocks.RemoveFile(ctx, rf.path, func(current []byte) error {
			if reason = rf.driftReason(current, true); reason != "" {
				return errFileDrifted
			}
			return ctx.Err()
		})
		if err != nil && reason == "" {
			return fmt.Sprintf("could not delete: %v", err)
		}
		return reason
	}
	var drift string
	err := s.fileLocks.UpdateFile(ctx, rf.path, 0o644, func(current []byte, exists bool) ([]byte, error) {
		if drift = rf.driftReason(current, exists); drift != "" {
			return nil, errFileDrifted
		}
		return []byte(rf.target), ctx.Err()
	})
	switch {
	case drift != "":
		return drift
	case err != nil:
		return fmt.Sprintf("could not write: %v", err)
	}
	return ""
}

func (s *service) resolveFiles(ctx context.Context, files map[string]fileAction) ([]resolvedFile, error) {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)

	resolved := make([]resolvedFile, 0, len(paths))
	for _, path := range paths {
		rf, err := s.resolveFile(ctx, path, files[path])
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, rf)
	}
	return resolved, nil
}

// resolveFile checks one file's action against disk. A file undo
// last saw the agent leave in state X is safe to touch only if it is
// still in state X: anything else means something outside the
// session changed it since, and undoing would clobber that change.
func (s *service) resolveFile(ctx context.Context, path string, action fileAction) (resolvedFile, error) {
	rf := resolvedFile{path: path, target: action.target, created: action.created}

	expected, err := s.history.GetByPathAndSession(ctx, path, action.latestSessionID)
	if err != nil {
		rf.skip = "no recorded pre-turn content"
		return rf, nil
	}
	rf.expected, _ = fsext.ToUnixLineEndings(expected.Content)

	if s.worker != nil {
		rf.skip, err = s.workerFile(ctx, rf, false)
	} else {
		rf.skip = rf.inspect()
	}
	return rf, err
}

type fileRequest struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
	Apply   bool   `json:"apply"`
}

// NOTE: Preview needs only the drift baseline, but must reject an oversized
// restore before any file in the turn is changed.
func (rf resolvedFile) pack(apply bool) ([]byte, error) {
	req := fileRequest{Path: rf.path, Created: rf.created, Apply: true}
	if !apply {
		if err := shim.CheckPayload(req, rf.target, rf.expected); err != nil {
			return nil, err
		}
		req.Apply = false
		return shim.Pack(req, nil, []byte(rf.expected))
	}
	return shim.Pack(req, []byte(rf.target), []byte(rf.expected))
}

func (s *service) workerFile(ctx context.Context, rf resolvedFile, apply bool) (string, error) {
	data, err := rf.pack(apply)
	if err != nil {
		return "", fmt.Errorf("packing undo for %q: %w", rf.path, err)
	}
	reason, err := s.worker.Call(ctx, "undo.file", data)
	return string(reason), err
}

func WorkerFile(ctx context.Context, locks *fsext.FileLocks, data []byte) ([]byte, error) {
	var in fileRequest
	var target, expected []byte
	if err := shim.Unpack(data, &in, &target, &expected); err != nil {
		return nil, err
	}
	rf := resolvedFile{path: in.Path, target: string(target), expected: string(expected), created: in.Created}
	if !in.Apply {
		return []byte(rf.inspect()), nil
	}
	return []byte((&service{fileLocks: locks}).revertFile(ctx, rf)), nil
}

func (rf resolvedFile) inspect() string {
	disk, err := os.ReadFile(rf.path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Sprintf("could not read file: %v", err)
	}
	return rf.driftReason(disk, err == nil)
}
