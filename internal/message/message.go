package message

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

// defaultUpdateDebounce is the default debounce window for [Service.Update].
// Streaming deltas that arrive within the window are coalesced into a
// single SQL write and a single pubsub event. Terminal updates
// (finish/error/cancel/tool-call structural changes) bypass the
// debounce and flush synchronously.
const defaultUpdateDebounce = 33 * time.Millisecond

// NOTE: Only display text changed, not the stream or its tool calls.
const TranslationEvent pubsub.EventType = "translation"

// ErrCursorNotFound is wrapped by the error [Service.ListPage] returns for a
// cursor that is not a message of the session. Reading again cannot help.
var ErrCursorNotFound = errors.New("page cursor is not a message of the session")

type CreateMessageParams struct {
	Role             MessageRole
	Parts            []ContentPart
	Translation      string
	Model            string
	Provider         string
	Agent            string
	IsSummaryMessage bool
}

// Service is the public interface to the message store.
//
// [Service.Update] is eventually consistent: it accepts new state into
// an in-memory buffer and writes it to SQLite plus publishes a
// [pubsub.UpdatedEvent] on the next debounce tick (default
// [defaultUpdateDebounce]) or on the next terminal-state update,
// whichever comes first. Terminal-state updates — those that finish
// the message, add or finish a tool call, or end a reasoning section —
// flush synchronously before [Service.Update] returns.
//
// Callers that need stronger ordering (e.g. tests, shutdown,
// session-switch reads) must use [Service.Flush] or [Service.FlushAll]
// before reading via [Service.Get] / [Service.List]. Without an
// explicit flush, a read can race the debounce timer and miss the
// most recent in-memory state.
type Service interface {
	pubsub.Subscriber[Message]
	Create(ctx context.Context, sessionID string, params CreateMessageParams) (Message, error)

	// CreateUnpublished is Create without the event, for filling a session
	// nobody is reading yet. See ForkSession for why a branch's history
	// must not be announced.
	CreateUnpublished(ctx context.Context, sessionID string, params CreateMessageParams) (Message, error)
	Update(ctx context.Context, message Message) error
	// SetTranslation synchronously stores the user-facing text and publishes
	// the updated message. An empty translation clears it.
	SetTranslation(ctx context.Context, id, translation string) error
	Get(ctx context.Context, id string) (Message, error)
	List(ctx context.Context, sessionID string) ([]Message, error)

	// ListSince returns sessionID's messages from sinceMessageID (inclusive)
	// to the end, in insertion order. An empty sinceMessageID, or one that
	// is not in sessionID, lists the whole session, same as List.
	ListSince(ctx context.Context, sessionID, sinceMessageID string) ([]Message, error)
	ListRunText(ctx context.Context, sessionID, afterID, throughID string) ([]Message, error)
	ListTranslationPage(ctx context.Context, sessionID, summaryID, beforeID string, limit int) ([]Message, error)
	ListTranslationPrefix(ctx context.Context, sessionID, afterID, beforeID string, limit int) ([]Message, error)
	GetTranslationSummary(ctx context.Context, boundary TranslationBoundary) (TranslationSummary, error)
	AdvanceTranslationSummary(ctx context.Context, previous TranslationSummary, throughID, text string, pairCount int) (bool, error)
	// NOTE: The next cursor names the first unread message, inclusive.
	ListSincePage(ctx context.Context, sessionID, sinceMessageID string, limit int) ([]Message, string, error)
	// NOTE: Returns the last inserted ID or "" if the session is empty.
	GetLastMessageID(ctx context.Context, sessionID string) (string, error)
	// NOTE: ListTail skips the search for a prompt before the page.
	ListTail(ctx context.Context, sessionID string, limit int) (Page, error)

	// ListPage returns up to limit messages of sessionID that come before
	// beforeMessageID (exclusive), oldest first. An empty beforeMessageID
	// means the end of the session, so the first call returns the tail.
	//
	// Feed the first message of a page back as beforeMessageID to get the
	// page before it. It is an error for a non-empty beforeMessageID not to
	// belong to sessionID, which wraps [ErrCursorNotFound], or for limit not
	// to be positive.
	//
	// A page may start in the middle of a turn. [Page.PromptAt] carries the
	// time of the prompt that turn belongs to.
	ListPage(ctx context.Context, sessionID, beforeMessageID string, limit int) (Page, error)
	ListUserMessages(ctx context.Context, sessionID string) ([]Message, error)
	ListAllUserMessages(ctx context.Context) ([]Message, error)
	GetLastAssistantMessage(ctx context.Context, sessionID string) (Message, error)
	Delete(ctx context.Context, id string) error
	DeleteSessionMessages(ctx context.Context, sessionID string) error

	// DeleteFrom removes fromMessageID and every message after it in
	// sessionID, deleting newest first so a caller observing the
	// session mid-delete never sees later messages survive their
	// earlier ones. It returns the number of messages removed.
	//
	// It is an error for fromMessageID not to belong to sessionID;
	// nothing is deleted in that case.
	DeleteFrom(ctx context.Context, sessionID, fromMessageID string) (int, error)

	// ForkSession seeds dstSessionID with a copy of every message in
	// srcSessionID from sinceMessageID (inclusive) up to beforeMessageID
	// (exclusive), in order, with fresh IDs. An empty sinceMessageID copies
	// from the start of the session, same as before this parameter existed.
	// NOTE: The ID map links pending translations to their copies.
	//
	// It is an error for beforeMessageID not to belong to srcSessionID, or
	// for a non-empty sinceMessageID to come after it; nothing is written
	// in either case.
	//
	// Nothing is published. The destination has no reader yet, and a create
	// event per copied message would replay the source's entire tool history
	// into whatever the user currently has on screen.
	ForkSession(ctx context.Context, srcSessionID, dstSessionID, sinceMessageID, beforeMessageID string) (map[string]string, error)

	// Flush synchronously drains any pending debounced state for the
	// given message ID, performs the SQL write, and publishes the
	// resulting [pubsub.UpdatedEvent]. Idempotent; cheap no-op if no
	// updates are pending. Use this before any read that must observe
	// the latest [Service.Update].
	Flush(ctx context.Context, id string) error

	// FlushAll synchronously drains pending debounced state for every
	// message known to the service. Intended for shutdown and
	// session-switch paths.
	FlushAll(ctx context.Context) error
}

// pendingState holds the in-memory coalescing buffer for a single
// message ID. All fields except where noted are guarded by
// service.mu. The flushing flag serializes concurrent flushers for
// the same ID so SQL writes never reorder.
type pendingState struct {
	// latest is the most recent [Message] passed to [Service.Update]
	// that has not yet been flushed.
	latest Message

	// dirty is true when latest contains state that has not been
	// written to SQL since the last successful flush.
	dirty bool

	// flushing is true while a goroutine is performing the SQL write
	// for this ID. New updates are still accepted (and re-mark dirty)
	// but other flushers must back off.
	flushing bool

	// timer is the active debounce timer, or nil if no flush is
	// scheduled. Stopped and reset when a terminal update preempts
	// the debounce window.
	timer *time.Timer

	// lastFlushed is the snapshot most recently written to SQL. Used
	// as the baseline for terminal-state detection.
	lastFlushed Message

	// hasFlushed is false until the first successful write for this
	// ID; until then lastFlushed is the zero value and must not be
	// treated as a real prior state.
	hasFlushed bool
}

type service struct {
	*pubsub.Broker[Message]
	q        db.Querier
	debounce time.Duration

	mu      sync.Mutex
	pending map[string]*pendingState
}

// ServiceOption configures a [Service] at construction.
type ServiceOption func(*service)

// WithDebounce overrides the debounce window for [Service.Update]. A
// zero or negative value disables debouncing entirely (every update
// flushes synchronously). Intended primarily for tests.
func WithDebounce(d time.Duration) ServiceOption {
	return func(s *service) {
		s.debounce = d
	}
}

func NewService(q db.Querier, opts ...ServiceOption) Service {
	s := &service{
		Broker:   pubsub.NewBroker[Message](),
		q:        q,
		debounce: defaultUpdateDebounce,
		pending:  make(map[string]*pendingState),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *service) Delete(ctx context.Context, id string) error {
	message, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	err = s.q.DeleteMessage(ctx, message.ID)
	if err != nil {
		return err
	}
	// Drop any pending coalesced state for this ID. We never want to
	// flush back over a deleted row.
	s.mu.Lock()
	if p, ok := s.pending[id]; ok {
		if p.timer != nil {
			p.timer.Stop()
		}
		delete(s.pending, id)
	}
	s.mu.Unlock()
	// Clone the message before publishing to avoid race conditions with
	// concurrent modifications to the Parts slice.
	s.Publish(pubsub.DeletedEvent, message.Clone())
	return nil
}

type promptWriteKey struct{}

type promptWrite struct {
	withReminders bool
	tx            *sql.Tx
	store         *service
	messages      []Message
}

func (b *promptWrite) queries(ctx context.Context, s *service) (db.Querier, error) {
	if !b.withReminders {
		return s.q, nil
	}
	if b.tx == nil {
		tx, err := db.BeginTx(ctx, s.q)
		if err != nil {
			return nil, err
		}
		b.tx, b.store = tx, s
	}
	return db.New(b.tx), nil
}

// NOTE: Publish a queued prompt and its reminders only if the prompt commits.
func WriteQueuedPrompt(ctx context.Context, introduce func(context.Context) error, write func(context.Context) (Message, error)) (Message, error) {
	batch := &promptWrite{withReminders: introduce != nil}
	ctx = context.WithValue(ctx, promptWriteKey{}, batch)
	if introduce != nil {
		defer func() {
			if batch.tx != nil {
				_ = batch.tx.Rollback()
			}
		}()
		if err := introduce(ctx); err != nil {
			return Message{}, err
		}
	}
	msg, err := write(ctx)
	if err != nil || batch.tx == nil {
		return msg, err
	}
	if err := batch.tx.Commit(); err != nil {
		return Message{}, err
	}
	for _, row := range batch.messages {
		batch.store.publishSnapshot(ctx, pubsub.CreatedEvent, row, false)
	}
	return msg, nil
}

func (s *service) Create(ctx context.Context, sessionID string, params CreateMessageParams) (Message, error) {
	message, err := s.insert(ctx, sessionID, params)
	if err != nil {
		return Message{}, err
	}
	if batch, ok := ctx.Value(promptWriteKey{}).(*promptWrite); ok && batch.tx != nil {
		batch.messages = append(batch.messages, message.Clone())
		return message, nil
	}
	// Clone the message before publishing to avoid race conditions with
	// concurrent modifications to the Parts slice.
	s.publishSnapshot(ctx, pubsub.CreatedEvent, message.Clone(), false)
	return message, nil
}

func (s *service) CreateUnpublished(ctx context.Context, sessionID string, params CreateMessageParams) (Message, error) {
	return s.insert(ctx, sessionID, params)
}

func (s *service) insert(ctx context.Context, sessionID string, params CreateMessageParams) (Message, error) {
	if params.Role != Assistant {
		params.Parts = append(params.Parts, Finish{
			Reason: "stop",
		})
	}
	partsJSON, err := marshalParts(params.Parts)
	if err != nil {
		return Message{}, err
	}
	isSummary := int64(0)
	if params.IsSummaryMessage {
		isSummary = 1
	}
	batch, _ := ctx.Value(promptWriteKey{}).(*promptWrite)
	if batch != nil || params.IsSummaryMessage {
		// NOTE: Canceling Scan can hide a successful INSERT RETURNING.
		if err := ctx.Err(); err != nil {
			return Message{}, err
		}
		ctx = context.WithoutCancel(ctx)
	}
	q := s.q
	if batch != nil {
		q, err = batch.queries(ctx, s)
		if err != nil {
			return Message{}, err
		}
	}
	var languages TranslationLanguages
	if params.Translation != "" {
		msg := Message{Parts: params.Parts}
		languages = msg.Content().Languages
	}
	dbMessage, err := q.CreateMessage(ctx, db.CreateMessageParams{
		ID:                       uuid.New().String(),
		SessionID:                sessionID,
		Role:                     string(params.Role),
		Parts:                    string(partsJSON),
		Translation:              sql.NullString{String: params.Translation, Valid: params.Translation != ""},
		TranslationWorking:       languages.Working,
		TranslationCommunication: languages.Communication,
		Model:                    sql.NullString{String: string(params.Model), Valid: true},
		Provider:                 sql.NullString{String: params.Provider, Valid: params.Provider != ""},
		Agent:                    sql.NullString{String: params.Agent, Valid: params.Agent != ""},
		IsSummaryMessage:         isSummary,
	})
	if err != nil {
		// NOTE: A message's only foreign key is its session.
		if db.IsForeignKeyViolation(err) {
			return Message{}, fmt.Errorf("%w: %s: %w", db.ErrSessionNotFound, sessionID, err)
		}
		return Message{}, err
	}
	return s.fromDBItem(dbMessage)
}

func (s *service) ForkSession(ctx context.Context, srcSessionID, dstSessionID, sinceMessageID, beforeMessageID string) (map[string]string, error) {
	rows, err := s.q.ListMessagesBySession(ctx, srcSessionID)
	if err != nil {
		return nil, err
	}
	cut := slices.IndexFunc(rows, func(row db.Message) bool { return row.ID == beforeMessageID })
	if cut < 0 {
		return nil, fmt.Errorf("fork point %q does not belong to session %s", beforeMessageID, srcSessionID)
	}
	since := 0
	if sinceMessageID != "" {
		since = slices.IndexFunc(rows, func(row db.Message) bool { return row.ID == sinceMessageID })
		if since < 0 || since > cut {
			return nil, fmt.Errorf("fork start %q does not precede %q in session %s", sinceMessageID, beforeMessageID, srcSessionID)
		}
	}
	copies := make(map[string]string, cut-since)
	for i, row := range rows[since:cut] {
		// Parts travels verbatim: it is already the marshalled form, and a
		// decode/encode round trip would be a chance to lose something.
		newID := uuid.New().String()
		_, err := s.q.CreateMessage(ctx, db.CreateMessageParams{
			ID:                       newID,
			SessionID:                dstSessionID,
			Role:                     row.Role,
			Parts:                    row.Parts,
			Translation:              row.Translation,
			TranslationWorking:       row.TranslationWorking,
			TranslationCommunication: row.TranslationCommunication,
			Model:                    row.Model,
			Provider:                 row.Provider,
			Agent:                    row.Agent,
			IsSummaryMessage:         row.IsSummaryMessage,
		})
		if err != nil {
			return nil, fmt.Errorf("copying message %d of %d into %s: %w", i+1, cut-since, dstSessionID, err)
		}
		copies[row.ID] = newID
	}
	return copies, nil
}

func (s *service) DeleteSessionMessages(ctx context.Context, sessionID string) error {
	messages, err := s.List(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, message := range messages {
		if message.SessionID == sessionID {
			err = s.Delete(ctx, message.ID)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *service) DeleteFrom(ctx context.Context, sessionID, fromMessageID string) (int, error) {
	messages, err := s.List(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	cut := slices.IndexFunc(messages, func(m Message) bool { return m.ID == fromMessageID })
	if cut < 0 {
		return 0, fmt.Errorf("message %q does not belong to session %s", fromMessageID, sessionID)
	}
	toDelete := messages[cut:]
	for i := len(toDelete) - 1; i >= 0; i-- {
		if err := s.Delete(ctx, toDelete[i].ID); err != nil {
			return 0, err
		}
	}
	return len(toDelete), nil
}

// Pending state is shared by stream updates and translation writes. The
// caller must hold s.mu.
func (s *service) pendingLocked(id string) *pendingState {
	p := s.pending[id]
	if p == nil {
		p = &pendingState{}
		s.pending[id] = p
	}
	return p
}

// Update accepts a new state for a message and either flushes
// synchronously (terminal updates, debounce <= 0) or buffers it until
// the next debounce tick. See [Service] for the contract.
func (s *service) Update(ctx context.Context, msg Message) error {
	cloned := msg.Clone()

	s.mu.Lock()
	p := s.pendingLocked(msg.ID)
	p.latest = cloned
	p.dirty = true

	var prev *Message
	if p.hasFlushed {
		prev = &p.lastFlushed
	}
	if s.debounce <= 0 || shouldFlushNow(prev, &cloned) {
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		s.mu.Unlock()
		return s.flushOne(ctx, msg.ID, true)
	}

	s.scheduleFlushLocked(msg.ID, p)
	s.mu.Unlock()
	return nil
}

func (s *service) scheduleFlushLocked(id string, p *pendingState) {
	if p.timer == nil && !p.flushing {
		p.timer = time.AfterFunc(s.debounce, func() {
			// Detached from caller ctx so a cancelled stream context
			// does not strand the buffered write.
			_ = s.flushOne(context.Background(), id, false)
		})
	}
}

func (s *service) SetTranslation(ctx context.Context, id, translation string) error {
	// Claim the same per-message writer through publication. Drain buffered
	// content first and recheck, since an Update can race with Flush.
	var p *pendingState
	for {
		s.mu.Lock()
		p = s.pendingLocked(id)
		if !p.dirty && !p.flushing {
			p.flushing = true
			s.mu.Unlock()
			break
		}
		s.mu.Unlock()
		if err := s.Flush(ctx, id); err != nil {
			return err
		}
	}

	var msg Message
	var languages TranslationLanguages
	if translation != "" {
		languages = TranslationLanguagesFromContext(ctx)
	}
	row, err := s.q.SetMessageTranslation(ctx, db.SetMessageTranslationParams{
		ID:                       id,
		Translation:              sql.NullString{String: translation, Valid: translation != ""},
		TranslationWorking:       languages.Working,
		TranslationCommunication: languages.Communication,
	})
	if err == nil {
		msg, err = s.fromDBItem(row)
	}
	if err == nil {
		s.publishSnapshot(ctx, TranslationEvent, msg.Clone(), true)
	}

	s.mu.Lock()
	p.flushing = false
	if err == nil {
		s.recordFlushLocked(p, msg)
		// Merge into any delta that arrived while SQL was in flight.
		if p.dirty {
			p.latest.Translation = translation
			p.latest.SetTranslationLanguages(languages)
		}
	} else if !p.dirty && !p.hasFlushed && s.pending[id] == p {
		delete(s.pending, id)
	}
	if p.dirty {
		s.scheduleFlushLocked(id, p)
	}
	s.mu.Unlock()
	return err
}

func (s *service) recordFlushLocked(p *pendingState, msg Message) {
	if !p.dirty {
		// NOTE: Finished fork copies may never receive another update.
		if msg.IsFinished() && s.pending[msg.ID] == p {
			delete(s.pending, msg.ID)
			return
		}
		p.latest = Message{}
	}
	p.lastFlushed = msg
	p.hasFlushed = true
}

// Flush implements [Service.Flush].
func (s *service) Flush(ctx context.Context, id string) error {
	return s.flushOne(ctx, id, true)
}

// FlushAll implements [Service.FlushAll]. It snapshots every ID with
// outstanding work — either dirty buffered state or a flush already in
// flight — then drains each one. Picking up in-flight IDs ensures
// FlushAll cannot return while a timer-fired write is still mid-SQL,
// which is what shutdown and session-switch callers rely on.
func (s *service) FlushAll(ctx context.Context) error {
	s.mu.Lock()
	ids := make([]string, 0, len(s.pending))
	for id, p := range s.pending {
		if p.dirty || p.flushing {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	var firstErr error
	for _, id := range ids {
		if err := s.flushOne(ctx, id, true); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// flushOne drains a single message ID. When syncCaller is true the
// caller is willing to wait through a concurrent in-flight flush so
// that, on return, lastFlushed equals latest at the moment of return.
// When false (timer-fired path) we bail if another flusher is already
// running; that flusher will pick up the trailing dirty bit.
//
// Order matters: a sync caller must wait for any in-flight flush to
// drain even when the buffer is currently clean — that in-flight
// write has not yet updated the SQL row, so returning early would
// violate the contract that on success lastFlushed reflects the most
// recent state.
func (s *service) flushOne(ctx context.Context, id string, syncCaller bool) error {
	for {
		s.mu.Lock()
		p, ok := s.pending[id]
		if !ok {
			s.mu.Unlock()
			return nil
		}
		if p.flushing {
			if !syncCaller {
				s.mu.Unlock()
				return nil
			}
			s.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			// Brief yield; in-flight write should land in <1ms typical.
			time.Sleep(time.Millisecond)
			continue
		}
		if !p.dirty {
			s.mu.Unlock()
			return nil
		}

		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		snap := p.latest
		// Decide whether this snapshot represents a terminal event
		// against the prior baseline. We must do this before resetting
		// dirty/flushing because shouldFlushNow looks at p.lastFlushed
		// (which is what was on disk before this write).
		var prev *Message
		if p.hasFlushed {
			prev = &p.lastFlushed
		}
		isTerminal := shouldFlushNow(prev, &snap)
		p.flushing = true
		p.dirty = false
		s.mu.Unlock()

		err := s.write(ctx, &snap)
		if err == nil {
			// NOTE: Publish before releasing the flusher so a result cannot overtake its call.
			s.publishSnapshot(ctx, pubsub.UpdatedEvent, snap, isTerminal)
		}

		s.mu.Lock()
		p.flushing = false
		if err != nil {
			p.dirty = true
		} else {
			s.recordFlushLocked(p, snap)
			if p.dirty && !syncCaller {
				s.scheduleFlushLocked(id, p)
			}
		}
		// If a delta arrived during the SQL write and we are a sync
		// caller, the user expects that delta to land too.
		wasDirty := p.dirty
		s.mu.Unlock()

		if err != nil {
			return err
		}

		if wasDirty && syncCaller {
			continue
		}
		return nil
	}
}

// NOTE: Persisted tool events must survive cancellation of the producing run.
func (s *service) publishSnapshot(ctx context.Context, typ pubsub.EventType, msg Message, terminal bool) {
	switch {
	case msg.HasToolParts():
		s.PublishReliable(context.WithoutCancel(ctx), typ, msg)
	case terminal:
		s.PublishMustDeliver(ctx, typ, msg)
	default:
		s.Publish(typ, msg)
	}
}

func (s *service) write(ctx context.Context, msg *Message) error {
	parts, err := marshalParts(msg.Parts)
	if err != nil {
		return err
	}
	finishedAt := sql.NullInt64{}
	if f := msg.FinishPart(); f != nil {
		finishedAt.Int64 = f.Time
		finishedAt.Valid = true
	}
	// NOTE: A late tool snapshot may predate the stored translation.
	languages := msg.Content().Languages
	translation, err := s.q.UpdateMessage(ctx, db.UpdateMessageParams{
		ID:                       msg.ID,
		Parts:                    string(parts),
		Translation:              sql.NullString{String: msg.Translation, Valid: msg.Translation != ""},
		TranslationWorking:       languages.Working,
		TranslationCommunication: languages.Communication,
		FinishedAt:               finishedAt,
	})
	if err != nil {
		return err
	}
	msg.Translation = translation.String
	return nil
}

// shouldFlushNow returns true when next represents a structural
// change that must not be silently coalesced: the message just
// finished, the tool-call set grew, a tool call transitioned to
// finished, or reasoning just finished. prev is the last-flushed
// snapshot (or nil if no write has landed yet).
func shouldFlushNow(prev, next *Message) bool {
	if next.IsFinished() {
		return true
	}

	var prevCalls []ToolCall
	var prevReasoningFinishedAt int64
	if prev != nil {
		prevCalls = prev.ToolCalls()
		prevReasoningFinishedAt = prev.ReasoningContent().FinishedAt
	}
	nextCalls := next.ToolCalls()
	if len(nextCalls) != len(prevCalls) {
		return true
	}
	for i := range nextCalls {
		// Bounds-safe: lengths are equal here.
		if nextCalls[i].Finished != prevCalls[i].Finished {
			return true
		}
		// A tool call's input only matters once it has landed (Finished
		// flips true). Earlier deltas to Input are debounced with the
		// rest of the streaming state.
	}
	if next.ReasoningContent().FinishedAt > 0 && prevReasoningFinishedAt == 0 {
		return true
	}
	return false
}

func (s *service) Get(ctx context.Context, id string) (Message, error) {
	dbMessage, err := s.q.GetMessage(ctx, id)
	if err != nil {
		return Message{}, err
	}
	return s.fromDBItem(dbMessage)
}

// List returns a session's transcript in insertion order.
//
// NOTE: the query orders by rowid, not created_at. created_at is
// strftime('%s') seconds, so a burst of messages — a turn's assistant reply
// plus its tool results, or a whole forked history — shares one value and the
// order within it would be undefined. Ordering by the clock would also let a
// backwards step scramble a conversation.
func (s *service) List(ctx context.Context, sessionID string) ([]Message, error) {
	dbMessages, err := s.q.ListMessagesBySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	messages := make([]Message, len(dbMessages))
	for i, dbMessage := range dbMessages {
		messages[i], err = s.fromDBItem(dbMessage)
		if err != nil {
			return nil, err
		}
	}
	return messages, nil
}

// Page is a contiguous run of a session's transcript, oldest first.
type Page struct {
	Messages []Message
	// HasOlder reports whether messages before Messages[0] remain.
	HasOlder bool
	// PromptAt is the CreatedAt of the last prompt before Messages[0], the
	// one a turn that runs into the start of the page belongs to. A prompt
	// is a user message that is not a reminder. It is zero when Messages[0]
	// is itself a prompt, or when no prompt comes before it.
	PromptAt int64
}

// ListSince returns a session's transcript from sinceMessageID on, in
// insertion order. See [Service.ListSince].
func (s *service) ListSince(ctx context.Context, sessionID, sinceMessageID string) ([]Message, error) {
	dbMessages, err := s.q.ListMessagesBySessionSince(ctx, db.ListMessagesBySessionSinceParams{
		SessionID: sessionID,
		SinceID:   sinceMessageID,
		Lim:       -1,
	})
	if err != nil {
		return nil, err
	}
	return s.fromDBItems(dbMessages)
}

func (s *service) ListRunText(ctx context.Context, sessionID, afterID, throughID string) ([]Message, error) {
	rows, err := s.q.ListRunText(ctx, db.ListRunTextParams{SessionID: sessionID, AfterID: afterID, ThroughID: throughID})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 && afterID != "" {
		_, err := s.q.GetSessionMessageID(ctx, db.GetSessionMessageIDParams{ID: afterID, SessionID: sessionID})
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrCursorNotFound
		}
		return nil, err
	}
	msgs := make([]Message, len(rows))
	for i, row := range rows {
		msg := Message{ID: row.ID, Role: MessageRole(row.Role), Translation: row.Translation.String}
		if err := msg.decodeTextPart(row.TextPart); err != nil {
			return nil, err
		}
		msgs[i] = msg
	}
	return msgs, nil
}

func (m *Message) decodeTextPart(part string) error {
	if part == "" {
		return nil
	}
	var content TextContent
	if err := json.Unmarshal([]byte(part), &content); err != nil {
		return err
	}
	m.Parts = []ContentPart{content}
	return nil
}

func (s *service) ListTranslationPage(ctx context.Context, sessionID, summaryID, beforeID string, limit int) ([]Message, error) {
	languages := TranslationLanguagesFromContext(ctx)
	rows, err := s.q.ListTranslationPage(ctx, db.ListTranslationPageParams{
		WorkingLanguage: languages.Working, CommunicationLanguage: languages.Communication,
		SessionID: sessionID, SummaryID: summaryID, BeforeID: beforeID, Lim: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 && beforeID != "" {
		// NOTE: Undo can remove a queued reply before translation starts.
		_, err = s.q.GetSessionMessageID(ctx, db.GetSessionMessageIDParams{ID: beforeID, SessionID: sessionID})
		return nil, err
	}
	return decodeTranslationMessages(rows)
}

func (s *service) ListTranslationPrefix(ctx context.Context, sessionID, afterID, beforeID string, limit int) ([]Message, error) {
	languages := TranslationLanguagesFromContext(ctx)
	rows, err := s.q.ListTranslationPrefix(ctx, db.ListTranslationPrefixParams{
		WorkingLanguage: languages.Working, CommunicationLanguage: languages.Communication,
		SessionID: sessionID, AfterID: afterID, BeforeID: beforeID, Lim: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	return decodeTranslationMessages(rows)
}

func decodeTranslationMessages(rows []db.TranslationMessage) ([]Message, error) {
	msgs := make([]Message, len(rows))
	for i, row := range rows {
		msg := Message{ID: row.ID, Role: MessageRole(row.Role), IsSummaryMessage: row.IsSummaryMessage != 0, Translation: row.Translation.String}
		if err := msg.decodeTextPart(row.TextPart); err != nil {
			return nil, err
		}
		msgs[i] = msg
	}
	return msgs, nil
}

func (s *service) ListSincePage(ctx context.Context, sessionID, sinceMessageID string, limit int) ([]Message, string, error) {
	if limit <= 0 {
		return nil, "", fmt.Errorf("page limit must be positive, got %d", limit)
	}
	rows, err := s.q.ListMessagesBySessionSince(ctx, db.ListMessagesBySessionSinceParams{
		SessionID: sessionID,
		SinceID:   sinceMessageID,
		Lim:       int64(limit) + 1,
	})
	if err != nil {
		return nil, "", err
	}
	// NOTE: Falling back to the start here would repeat earlier pages.
	if sinceMessageID != "" && (len(rows) == 0 || rows[0].ID != sinceMessageID) {
		return nil, "", fmt.Errorf("message %q: %w", sinceMessageID, ErrCursorNotFound)
	}
	var next string
	if len(rows) > limit {
		next = rows[limit].ID
		rows = rows[:limit]
	}
	msgs, err := s.fromDBItems(rows)
	if err != nil {
		return nil, "", err
	}
	return msgs, next, nil
}

func (s *service) GetLastMessageID(ctx context.Context, sessionID string) (string, error) {
	id, err := s.q.GetLastMessageIDBySession(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func (s *service) ListTail(ctx context.Context, sessionID string, limit int) (Page, error) {
	return s.readPage(ctx, sessionID, "", limit)
}

// ListPage returns one page of a session's transcript. See
// [Service.ListPage].
//
// NOTE: The cursor is a message ID, resolved to a rowid inside the query.
// A rowid kept on the caller's side would not survive VACUUM, which may
// renumber the rowids of a table without an integer primary key.
func (s *service) ListPage(ctx context.Context, sessionID, beforeMessageID string, limit int) (Page, error) {
	page, err := s.readPage(ctx, sessionID, beforeMessageID, limit)
	if err != nil {
		return Page{}, err
	}
	if page.HasOlder && !isPrompt(&page.Messages[0]) {
		page.PromptAt, err = s.lastPromptBefore(ctx, sessionID, page.Messages[0].ID)
		if err != nil {
			return Page{}, err
		}
	}
	return page, nil
}

func (s *service) readPage(ctx context.Context, sessionID, beforeMessageID string, limit int) (Page, error) {
	if limit <= 0 {
		return Page{}, fmt.Errorf("page limit must be positive, got %d", limit)
	}

	// One row beyond the page tells whether anything older is left.
	fetch := int64(limit) + 1
	var rows []db.Message
	var err error
	if beforeMessageID == "" {
		rows, err = s.q.ListMessagesBySessionTail(ctx, db.ListMessagesBySessionTailParams{
			SessionID: sessionID,
			Lim:       fetch,
		})
	} else {
		var before db.Message
		before, err = s.q.GetMessage(ctx, beforeMessageID)
		if errors.Is(err, sql.ErrNoRows) {
			return Page{}, fmt.Errorf("message %q: %w", beforeMessageID, ErrCursorNotFound)
		}
		if err != nil {
			return Page{}, fmt.Errorf("message %q: %w", beforeMessageID, err)
		}
		if before.SessionID != sessionID {
			return Page{}, fmt.Errorf("message %q does not belong to session %s: %w", beforeMessageID, sessionID, ErrCursorNotFound)
		}
		rows, err = s.q.ListMessagesBySessionBefore(ctx, db.ListMessagesBySessionBeforeParams{
			SessionID: sessionID,
			BeforeID:  beforeMessageID,
			Lim:       fetch,
		})
	}
	if err != nil {
		return Page{}, err
	}
	if beforeMessageID != "" && len(rows) == 0 {
		// NOTE: The cursor may have been deleted after the lookup above, which
		// the query reports as no rows. Re-check before claiming the start
		// of the session.
		_, gerr := s.q.GetMessage(ctx, beforeMessageID)
		if errors.Is(gerr, sql.ErrNoRows) {
			return Page{}, fmt.Errorf("message %q: %w", beforeMessageID, ErrCursorNotFound)
		}
		if gerr != nil {
			return Page{}, fmt.Errorf("message %q: %w", beforeMessageID, gerr)
		}
	}

	// The rows came newest first; the extra one is the oldest.
	hasOlder := len(rows) > limit
	if hasOlder {
		rows = rows[:limit]
	}
	slices.Reverse(rows)

	// A tool result is stored after the assistant message that called it.
	// A page that began with results would show their calls as
	// interrupted, so those results go to the page before, which then
	// ends with the call they answer. Dropping every row would leave
	// nothing to continue from, so that case keeps the page as read.
	if hasOlder {
		lead := 0
		for lead < len(rows) && MessageRole(rows[lead].Role) == Tool {
			lead++
		}
		if lead < len(rows) {
			rows = rows[lead:]
		}
	}

	messages, err := s.fromDBItems(rows)
	if err != nil {
		return Page{}, err
	}
	return Page{Messages: messages, HasOlder: hasOlder}, nil
}

func isPrompt(m *Message) bool {
	return m.Role == User && !m.IsReminder()
}

// lastPromptBefore returns the CreatedAt of the last prompt before
// beforeMessageID, or zero when there is none.
//
// NOTE: Reminders are user messages too, but only the parts tell them apart,
// so the query cannot skip them. They come in short runs, which a small
// batch walks past in one read.
func (s *service) lastPromptBefore(ctx context.Context, sessionID, beforeMessageID string) (int64, error) {
	const batch = 8
	for {
		rows, err := s.q.ListUserMessagesBySessionBefore(ctx, db.ListUserMessagesBySessionBeforeParams{
			SessionID: sessionID,
			BeforeID:  beforeMessageID,
			Lim:       batch,
		})
		if err != nil {
			return 0, err
		}
		for _, row := range rows {
			msg, err := s.fromDBItem(row)
			if err != nil {
				return 0, err
			}
			if isPrompt(&msg) {
				return msg.CreatedAt, nil
			}
		}
		if len(rows) < batch {
			return 0, nil
		}
		beforeMessageID = rows[len(rows)-1].ID
	}
}

func (s *service) fromDBItems(dbMessages []db.Message) ([]Message, error) {
	messages := make([]Message, len(dbMessages))
	for i, dbMessage := range dbMessages {
		var err error
		messages[i], err = s.fromDBItem(dbMessage)
		if err != nil {
			return nil, err
		}
	}
	return messages, nil
}

func (s *service) ListUserMessages(ctx context.Context, sessionID string) ([]Message, error) {
	dbMessages, err := s.q.ListUserMessagesBySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	messages := make([]Message, 0, len(dbMessages))
	for _, dbMessage := range dbMessages {
		msg, err := s.fromDBItem(dbMessage)
		if err != nil {
			return nil, err
		}
		// Persisted reminders are harness-internal, not something the
		// user typed; prompt-history recall must not surface them.
		if msg.IsReminder() {
			continue
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

func (s *service) ListAllUserMessages(ctx context.Context) ([]Message, error) {
	dbMessages, err := s.q.ListAllUserMessages(ctx)
	if err != nil {
		return nil, err
	}
	messages := make([]Message, 0, len(dbMessages))
	for _, dbMessage := range dbMessages {
		msg, err := s.fromDBItem(dbMessage)
		if err != nil {
			return nil, err
		}
		if msg.IsReminder() {
			continue
		}
		messages = append(messages, msg)
	}
	return messages, nil
}

func (s *service) GetLastAssistantMessage(ctx context.Context, sessionID string) (Message, error) {
	dbMessage, err := s.q.GetLastAssistantMessageBySession(ctx, sessionID)
	if err != nil {
		return Message{}, err
	}
	return s.fromDBItem(dbMessage)
}

func (s *service) fromDBItem(item db.Message) (Message, error) {
	parts, err := unmarshalParts([]byte(item.Parts))
	if err != nil {
		return Message{}, err
	}
	msg := Message{
		ID:               item.ID,
		SessionID:        item.SessionID,
		Role:             MessageRole(item.Role),
		Parts:            parts,
		Translation:      item.Translation.String,
		Model:            item.Model.String,
		Provider:         item.Provider.String,
		Agent:            item.Agent.String,
		CreatedAt:        item.CreatedAt,
		UpdatedAt:        item.UpdatedAt,
		IsSummaryMessage: item.IsSummaryMessage != 0,
	}
	if msg.Translation != "" {
		msg.SetTranslationLanguages(TranslationLanguages{item.TranslationWorking, item.TranslationCommunication})
	}
	return msg, nil
}

type partType string

const (
	reasoningType    partType = "reasoning"
	textType         partType = "text"
	imageURLType     partType = "image_url"
	binaryType       partType = "binary"
	toolCallType     partType = "tool_call"
	toolResultType   partType = "tool_result"
	finishType       partType = "finish"
	shellCommandType partType = "shell_command"
)

type partWrapper struct {
	Type partType    `json:"type"`
	Data ContentPart `json:"data"`
}

func marshalParts(parts []ContentPart) ([]byte, error) {
	wrappedParts := make([]partWrapper, len(parts))

	for i, part := range parts {
		var typ partType

		switch part.(type) {
		case ReasoningContent:
			typ = reasoningType
		case TextContent:
			typ = textType
		case ImageURLContent:
			typ = imageURLType
		case BinaryContent:
			typ = binaryType
		case ToolCall:
			typ = toolCallType
		case ToolResult:
			typ = toolResultType
		case Finish:
			typ = finishType
		case ShellCommand:
			typ = shellCommandType
		default:
			return nil, fmt.Errorf("unknown part type: %T", part)
		}

		wrappedParts[i] = partWrapper{
			Type: typ,
			Data: part,
		}
	}
	return json.Marshal(wrappedParts)
}

func unmarshalParts(data []byte) ([]ContentPart, error) {
	temp := []json.RawMessage{}

	if err := json.Unmarshal(data, &temp); err != nil {
		return nil, err
	}

	parts := make([]ContentPart, 0)

	for _, rawPart := range temp {
		var wrapper struct {
			Type partType        `json:"type"`
			Data json.RawMessage `json:"data"`
		}

		if err := json.Unmarshal(rawPart, &wrapper); err != nil {
			return nil, err
		}

		switch wrapper.Type {
		case reasoningType:
			part := ReasoningContent{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case textType:
			part := TextContent{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case imageURLType:
			part := ImageURLContent{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case binaryType:
			part := BinaryContent{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case toolCallType:
			part := ToolCall{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case toolResultType:
			part := ToolResult{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case finishType:
			part := Finish{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		case shellCommandType:
			part := ShellCommand{}
			if err := json.Unmarshal(wrapper.Data, &part); err != nil {
				return nil, err
			}
			parts = append(parts, part)
		default:
			return nil, fmt.Errorf("unknown part type: %s", wrapper.Type)
		}
	}

	return parts, nil
}
