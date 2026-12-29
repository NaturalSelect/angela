package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/zeebo/xxh3"

	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/db"
	"github.com/NaturalSelect/angela/internal/event"
	"github.com/NaturalSelect/angela/internal/message"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

// ErrSessionNotFound reports that a session the caller named does not
// exist. A write that matches no row is this, not a success, and a read
// that matches no row is this rather than a bare driver error — callers
// above this package answer 404 on it and must not have to know that
// the storage underneath is SQL.
var ErrSessionNotFound = db.ErrSessionNotFound

type TodoStatus string

const (
	TodoStatusPending    TodoStatus = "pending"
	TodoStatusInProgress TodoStatus = "in_progress"
	TodoStatusCompleted  TodoStatus = "completed"
)

// HashID returns the XXH3 hash of a session ID (UUID) as a hex string.
func HashID(id string) string {
	h := xxh3.New()
	h.WriteString(id)
	return fmt.Sprintf("%x", h.Sum(nil))
}

type Todo struct {
	Content     string          `json:"content"`
	Status      TodoStatus      `json:"status"`
	ActiveForm  string          `json:"active_form"`
	Translation TodoTranslation `json:"translation,omitzero"`
}

type TodoKey struct{ content, activeForm string }

func (t Todo) Key() TodoKey {
	return TodoKey{t.Content, t.ActiveForm}
}

type TodoTranslation struct {
	Content               string `json:"content"`
	ActiveForm            string `json:"active_form,omitempty"`
	WorkingLanguage       string `json:"working_language"`
	CommunicationLanguage string `json:"communication_language"`
}

func (t Todo) DisplayText(showTranslation bool) string {
	text := message.BilingualText{Working: t.Content, Communication: t.Translation.Content}
	if t.Status == TodoStatusInProgress && t.ActiveForm != "" {
		text = message.BilingualText{Working: t.ActiveForm, Communication: t.Translation.ActiveForm}
	}
	return text.Shown(showTranslation)
}

// HasIncompleteTodos returns true if there are any non-completed todos.
func HasIncompleteTodos(todos []Todo) bool {
	for _, todo := range todos {
		if todo.Status != TodoStatusCompleted {
			return true
		}
	}
	return false
}

type Session struct {
	ID                   string
	ParentSessionID      string
	Title                string
	TitleTranslation     string
	TitleWorkingLanguage string

	// Agent names the agent the session runs. It is a projection of
	// ActiveAgent.Agent kept as its own column so callers that only
	// need the name do not have to decode the JSON; both are written
	// together by UpdateActiveAgent and cannot drift.
	Agent string

	// ActiveAgent is the session's own agent instance, reduced to the
	// part worth keeping: which agent, and which model it was pointed
	// at. The agent definition is deliberately absent — prompts, tools
	// and permissions are re-read from the config files on load.
	ActiveAgent      config.ActiveAgentState
	MessageCount     int64
	PromptTokens     int64
	CompletionTokens int64
	EstimatedUsage   bool
	SummaryMessageID string

	// ThinkingStartedAt is the Unix-millisecond time the model began the
	// step now running in this session, or 0 while no step is running.
	// It is never persisted: it lives in the service's memory, so a
	// restart cannot leave a stale clock behind.
	ThinkingStartedAt int64

	// BaseMessageID is set on a branch session to the last message copied
	// in from its parent when it forked. That message and the opening
	// turn after it are the branch's starting point, which undo never
	// removes. Empty on every other session.
	BaseMessageID   string
	Cost            float64
	translationCost float64

	// GenOutputTokens and GenDurationMs are cumulative totals accumulated
	// across every model-generation step for the session's entire
	// lifetime: every output token generated and every millisecond spent
	// generating it. Unlike PromptTokens and CompletionTokens, which
	// reflect current context-window usage and are reset when the
	// conversation is compacted/summarized, these two never shrink. The
	// UI derives an average tokens-per-second rate from them as
	// GenOutputTokens / (GenDurationMs / 1000).
	GenOutputTokens int64
	GenDurationMs   int64

	// TTFTTotalMs and TTFTStepCount are cumulative totals accumulated the
	// same way as GenOutputTokens/GenDurationMs: every step with a known
	// time to first token adds its milliseconds and one to the count. The
	// UI derives an average TTFT as TTFTTotalMs / TTFTStepCount.
	TTFTTotalMs   int64
	TTFTStepCount int64

	// CacheReadTokens, CacheCreationTokens, and UncachedInputTokens are
	// cumulative totals accumulated the same way as
	// GenOutputTokens/GenDurationMs: every step's usage adds to the
	// session's lifetime total and none ever shrinks. The UI derives a
	// cache hit rate from them as CacheReadTokens / (CacheReadTokens +
	// CacheCreationTokens + UncachedInputTokens). UncachedInputTokens
	// holds the plain non-cached portion of input (usage.InputTokens)
	// so that providers like OpenAI — which report all cached tokens as
	// CacheReadTokens and never set CacheCreationTokens — do not
	// spuriously show 100% hit rate.
	CacheReadTokens     int64
	CacheCreationTokens int64
	UncachedInputTokens int64

	Todos     []Todo
	CreatedAt int64
	UpdatedAt int64
}

func (s Session) TitleText() message.BilingualText {
	return message.BilingualText{Working: s.Title, Communication: s.TitleTranslation, WorkingLanguage: s.TitleWorkingLanguage}
}

func (s Session) DisplayTitle(showTranslation bool) string {
	return s.TitleText().Shown(showTranslation)
}

// NOTE: Translation charges already include every ancestor.
func (s Session) TurnCost() float64 {
	return s.Cost - s.translationCost
}

// PageCursor marks a position in the list of top-level sessions, which is
// ordered newest update first. The zero value is the start of the list.
// Callers pass back the Next of the previous page and never build one.
type PageCursor struct {
	UpdatedAt int64
	ID        string
}

// Page is a contiguous run of top-level sessions, most recently updated
// first.
type Page struct {
	Sessions []Session
	// HasMore reports whether older sessions remain after Sessions.
	HasMore bool
	// Next is where the following page starts. It equals the cursor the page
	// was read from when Sessions is empty.
	Next PageCursor
}

type Summary struct {
	ID        string
	Title     string
	UpdatedAt int64
}

type SummaryPage struct {
	Sessions []Summary
	Next     PageCursor
}

type Service interface {
	pubsub.Subscriber[Session]
	Create(ctx context.Context, title string) (Session, error)
	CreateTaskSession(ctx context.Context, toolCallID, parentSessionID, title string) (Session, error)
	Get(ctx context.Context, id string) (Session, error)
	GetLast(ctx context.Context) (Session, error)
	List(ctx context.Context) ([]Session, error)

	// ListPage returns up to limit top-level sessions that come after the
	// cursor, most recently updated first. A zero cursor starts at the
	// newest session. limit must be positive.
	ListPage(ctx context.Context, after PageCursor, limit int) (Page, error)

	// NOTE: ACP cursors break ties by ascending ID, unlike ListPage.
	ListSummaryPage(ctx context.Context, after PageCursor, limit int) (SummaryPage, error)

	// ListChildren returns the direct children of parentSessionID in
	// creation order.
	ListChildren(ctx context.Context, parentSessionID string) ([]Session, error)

	// GetTree returns the whole tree sessionID belongs to, rooted at its
	// top-level session.
	GetTree(ctx context.Context, sessionID string) (Tree, error)
	Save(ctx context.Context, session Session) (Session, error)
	// NOTE: Context counts are absolute. Cost and lifetime counts are deltas.
	SaveStep(ctx context.Context, step Session) (Session, error)
	UpdateTodos(ctx context.Context, id string, todos []Todo) error
	ClearSummaryIfMatches(ctx context.Context, id, summaryMessageID string) error
	UpdateTitleAndUsage(ctx context.Context, sessionID, title string, promptTokens, completionTokens int64, cost float64) error
	AddCost(ctx context.Context, sessionID string, delta float64) error
	AddTranslationCost(ctx context.Context, sessionID string, delta float64) error

	// AddUsage adds delta's Cost and lifetime token counters to the
	// session delta.ID, in a single statement. Every other field of delta
	// is ignored.
	AddUsage(ctx context.Context, delta Session) error
	UpdateActiveAgent(ctx context.Context, id string, state config.ActiveAgentState) error

	// SetThinkingStartedAt records when the model began the step now
	// running in id; the zero time clears it. It is kept out of Save so a
	// stale copy of the session can never overwrite it.
	SetThinkingStartedAt(ctx context.Context, id string, at time.Time) error
	Rename(ctx context.Context, id string, title string) error
	RenameWithTranslation(ctx context.Context, id string, title message.BilingualText) error
	RenameIfProvisional(ctx context.Context, id, initial string, title message.BilingualText) error
	SetForkBoundary(ctx context.Context, id, baseID, summaryID string) error
	Delete(ctx context.Context, id string) error

	// Agent tool session management
	CreateAgentToolSessionID(messageID, toolCallID string) string
	ParseAgentToolSessionID(sessionID string) (messageID string, toolCallID string, ok bool)
	IsAgentToolSession(sessionID string) bool
}

type service struct {
	*pubsub.Broker[Session]
	db *sql.DB
	q  *db.Queries

	// Estimated usage stays in memory so fetch-modify-save paths (e.g.,
	// updating todos or parent-session cost) do not rebuild a session from
	// SQLite and incorrectly clear the UI "~" marker.
	estimatedUsageMu sync.RWMutex
	estimatedUsage   map[string]bool

	// The thinking clock stays in memory for the same reason, and because
	// it only means something while a run holds the session.
	thinkingMu        sync.RWMutex
	thinkingStartedAt map[string]int64
}

func (s *service) Create(ctx context.Context, title string) (Session, error) {
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:    uuid.New().String(),
		Title: title,
	})
	if err != nil {
		return Session{}, err
	}
	session, err := s.fromDBItem(dbSession)
	if err != nil {
		return Session{}, err
	}
	s.Publish(pubsub.CreatedEvent, session)
	event.SessionCreated()
	return session, nil
}

func (s *service) CreateTaskSession(ctx context.Context, toolCallID, parentSessionID, title string) (Session, error) {
	dbSession, err := s.q.CreateSession(ctx, db.CreateSessionParams{
		ID:              toolCallID,
		ParentSessionID: sql.NullString{String: parentSessionID, Valid: true},
		Title:           title,
	})
	if err != nil {
		return Session{}, err
	}
	session, err := s.fromDBItem(dbSession)
	if err != nil {
		return Session{}, err
	}
	s.Publish(pubsub.CreatedEvent, session)
	return session, nil
}

func (s *service) Delete(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	qtx := s.q.WithTx(tx)

	dbSession, err := qtx.GetSessionByID(ctx, id)
	if err != nil {
		return notFound(err, id)
	}

	// NOTE: Subagent sessions point at their parent only through
	// parent_session_id, with no foreign key, so the database never
	// removes them. The whole subtree goes in the same transaction.
	doomed := []db.Session{dbSession}
	for i := 0; i < len(doomed); i++ {
		children, err := qtx.ListChildSessions(ctx, sql.NullString{String: doomed[i].ID, Valid: true})
		if err != nil {
			return fmt.Errorf("listing child sessions: %w", err)
		}
		doomed = append(doomed, children...)
	}
	for _, row := range doomed {
		if err = qtx.DeleteSessionMessages(ctx, row.ID); err != nil {
			return fmt.Errorf("deleting session messages: %w", err)
		}
		if err = qtx.DeleteSessionFiles(ctx, row.ID); err != nil {
			return fmt.Errorf("deleting session files: %w", err)
		}
		if err = qtx.DeleteSession(ctx, row.ID); err != nil {
			return fmt.Errorf("deleting session: %w", err)
		}
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}

	// The rows are gone, so what they ran is moot: subscribers need the
	// identity of each session that went away, and refusing to announce
	// a deletion because a deleted row held a bad blob would leave
	// every listener holding it forever. Descendants are announced
	// first so the requested session is the last to go.
	for _, row := range slices.Backward(doomed) {
		session := s.sessionFromRow(row)
		s.clearEstimatedUsageState(row.ID)
		s.clearThinkingState(row.ID)
		s.Publish(pubsub.DeletedEvent, session)
	}
	event.SessionDeleted()
	return nil
}

func (s *service) Get(ctx context.Context, id string) (Session, error) {
	dbSession, err := s.q.GetSessionByID(ctx, id)
	if err != nil {
		return Session{}, notFound(err, id)
	}
	session, err := s.fromDBItem(dbSession)
	if err != nil {
		return Session{}, err
	}
	s.applyEstimatedUsageState(&session)
	s.applyThinkingState(&session)
	return session, nil
}

func (s *service) GetLast(ctx context.Context) (Session, error) {
	dbSession, err := s.q.GetLastSession(ctx)
	if err != nil {
		return Session{}, notFound(err, "")
	}
	session, err := s.fromDBItem(dbSession)
	if err != nil {
		return Session{}, err
	}
	s.applyEstimatedUsageState(&session)
	s.applyThinkingState(&session)
	return session, nil
}

// notFound restates "no such row" as this package's own error, so
// callers can tell a missing session from a database that is broken.
// Anything else is passed through untouched.
func notFound(err error, id string) error {
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if id == "" {
		return ErrSessionNotFound
	}
	return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
}

func (s *service) Save(ctx context.Context, session Session) (Session, error) {
	todosJSON, err := marshalTodos(session.Todos)
	if err != nil {
		return Session{}, err
	}

	dbSession, err := s.q.UpdateSession(ctx, db.UpdateSessionParams{
		ID:                   session.ID,
		Title:                session.Title,
		TitleTranslation:     session.TitleTranslation,
		TitleWorkingLanguage: session.TitleWorkingLanguage,
		PromptTokens:         session.PromptTokens,
		CompletionTokens:     session.CompletionTokens,
		SummaryMessageID: sql.NullString{
			String: session.SummaryMessageID,
			Valid:  session.SummaryMessageID != "",
		},
		BaseMessageID: sql.NullString{
			String: session.BaseMessageID,
			Valid:  session.BaseMessageID != "",
		},
		Cost:                session.TurnCost(),
		GenOutputTokens:     session.GenOutputTokens,
		GenDurationMs:       session.GenDurationMs,
		TtftTotalMs:         session.TTFTTotalMs,
		TtftStepCount:       session.TTFTStepCount,
		CacheReadTokens:     session.CacheReadTokens,
		CacheCreationTokens: session.CacheCreationTokens,
		UncachedInputTokens: session.UncachedInputTokens,
		Todos: sql.NullString{
			String: todosJSON,
			Valid:  todosJSON != "",
		},
	})
	if err != nil {
		return Session{}, err
	}
	saved, err := s.fromDBItem(dbSession)
	if err != nil {
		return Session{}, err
	}
	return s.publishSaved(saved, session.EstimatedUsage), nil
}

func (s *service) SaveStep(ctx context.Context, step Session) (Session, error) {
	// NOTE: A failed scan must roll back before fallback billing.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Session{}, err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := s.q.WithTx(tx).SaveSessionStep(ctx, db.SaveSessionStepParams{
		ID:                  step.ID,
		PromptTokens:        step.PromptTokens,
		CompletionTokens:    step.CompletionTokens,
		SummaryMessageID:    sql.NullString{String: step.SummaryMessageID, Valid: step.SummaryMessageID != ""},
		Cost:                step.Cost,
		GenOutputTokens:     step.GenOutputTokens,
		GenDurationMs:       step.GenDurationMs,
		TtftTotalMs:         step.TTFTTotalMs,
		TtftStepCount:       step.TTFTStepCount,
		CacheReadTokens:     step.CacheReadTokens,
		CacheCreationTokens: step.CacheCreationTokens,
		UncachedInputTokens: step.UncachedInputTokens,
	})
	if err != nil {
		return Session{}, err
	}
	saved, err := s.fromDBItem(row)
	if err != nil {
		return Session{}, err
	}
	if err := tx.Commit(); err != nil {
		return Session{}, err
	}
	return s.publishSaved(saved, step.EstimatedUsage), nil
}

func (s *service) publishSaved(saved Session, estimatedUsage bool) Session {
	s.setEstimatedUsageState(saved.ID, estimatedUsage)
	saved.EstimatedUsage = estimatedUsage
	s.applyThinkingState(&saved)
	s.Publish(pubsub.UpdatedEvent, saved)
	return saved
}

func (s *service) UpdateTodos(ctx context.Context, id string, todos []Todo) error {
	data, err := marshalTodos(todos)
	if err != nil {
		return fmt.Errorf("marshal session todos: %w", err)
	}
	rows, err := s.q.UpdateSessionTodos(ctx, db.UpdateSessionTodosParams{
		ID:    id,
		Todos: sql.NullString{String: data, Valid: data != ""},
	})
	if err != nil {
		return fmt.Errorf("update session todos: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	s.publishSessionUpdate(ctx, id)
	return nil
}

func (s *service) ClearSummaryIfMatches(ctx context.Context, id, summaryMessageID string) error {
	rows, err := s.q.ClearSessionSummaryIfMatches(ctx, db.ClearSessionSummaryIfMatchesParams{
		ID:               id,
		SummaryMessageID: sql.NullString{String: summaryMessageID, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("clear session summary: %w", err)
	}
	if rows > 0 {
		s.publishSessionUpdate(ctx, id)
	}
	return nil
}

// UpdateTitleAndUsage updates only the title and usage fields atomically.
// This is safer than fetching, modifying, and saving the entire session.
func (s *service) UpdateTitleAndUsage(ctx context.Context, sessionID, title string, promptTokens, completionTokens int64, cost float64) error {
	if err := s.q.UpdateSessionTitleAndUsage(ctx, db.UpdateSessionTitleAndUsageParams{
		ID:               sessionID,
		Title:            title,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		Cost:             cost,
	}); err != nil {
		return err
	}
	s.publishSessionUpdate(ctx, sessionID)
	return nil
}

// AddCost adds delta to a session's cost in a single statement.
//
// It is deliberately not expressed as Get, add, Save. Two roll-ups landing
// on the same ancestor would each read the same starting value and the
// later write would swallow the earlier increment; and because Save writes
// the whole row, it would also clobber a title, token count or todo list
// another writer changed in the meantime.
func (s *service) AddCost(ctx context.Context, sessionID string, delta float64) error {
	rows, err := s.q.AddSessionCost(ctx, db.AddSessionCostParams{
		ID:   sessionID,
		Cost: delta,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, sessionID)
	}
	s.publishSessionUpdate(ctx, sessionID)
	return nil
}

func (s *service) AddTranslationCost(ctx context.Context, sessionID string, delta float64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.q.WithTx(tx)
	var ids []string
	for id := sessionID; id != ""; {
		parent, err := q.RecordTranslationCost(ctx, db.RecordTranslationCostParams{ID: id, Delta: delta})
		if err != nil {
			return notFound(err, id)
		}
		ids = append(ids, id)
		id = parent.String
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, id := range ids {
		s.publishSessionUpdate(ctx, id)
	}
	return nil
}

// AddUsage is AddCost for the lifetime token counters too, and is a single
// statement for the same reason.
func (s *service) AddUsage(ctx context.Context, delta Session) error {
	rows, err := s.q.AddSessionUsage(ctx, db.AddSessionUsageParams{
		ID:                  delta.ID,
		Cost:                delta.Cost,
		CacheReadTokens:     delta.CacheReadTokens,
		CacheCreationTokens: delta.CacheCreationTokens,
		UncachedInputTokens: delta.UncachedInputTokens,
		GenOutputTokens:     delta.GenOutputTokens,
		GenDurationMs:       delta.GenDurationMs,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, delta.ID)
	}
	s.publishSessionUpdate(ctx, delta.ID)
	return nil
}

// UpdateActiveAgent records the session's own agent instance. It is
// deliberately its own method: Save writes the caller's whole in-memory
// session back, so folding these columns into it would let any stale
// copy clobber them.
func (s *service) UpdateActiveAgent(ctx context.Context, id string, state config.ActiveAgentState) error {
	stateJSON, err := marshalActiveAgent(state)
	if err != nil {
		return err
	}
	rows, err := s.q.UpdateSessionActiveAgent(ctx, db.UpdateSessionActiveAgentParams{
		ID:          id,
		Agent:       sql.NullString{String: state.Agent, Valid: state.Agent != ""},
		ActiveAgent: sql.NullString{String: stateJSON, Valid: stateJSON != ""},
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	s.publishSessionUpdate(ctx, id)
	return nil
}

// SetThinkingStartedAt records the start of the step now running in id.
// It is deliberately its own method: Save writes the caller's whole
// in-memory session back, and a run holds one copy for its entire
// length, so folding the clock into Save would let that copy clobber it.
func (s *service) SetThinkingStartedAt(ctx context.Context, id string, at time.Time) error {
	session, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	var startedAt int64
	if !at.IsZero() {
		startedAt = at.UnixMilli()
	}
	s.setThinkingState(id, startedAt)
	session.ThinkingStartedAt = startedAt
	s.Publish(pubsub.UpdatedEvent, session)
	return nil
}

func (s *service) Rename(ctx context.Context, id string, title string) error {
	return s.RenameWithTranslation(ctx, id, message.BilingualText{Working: title})
}

func (s *service) RenameWithTranslation(ctx context.Context, id string, title message.BilingualText) error {
	rows, err := s.q.RenameSession(ctx, db.RenameSessionParams{
		ID: id, Title: title.Working, TitleTranslation: title.Communication, TitleWorkingLanguage: title.WorkingLanguage,
	})
	if err != nil {
		return fmt.Errorf("rename session: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	s.publishSessionUpdate(ctx, id)
	return nil
}

// NOTE: A manual translation may have exactly the same working title.
func (s *service) RenameIfProvisional(ctx context.Context, id, initial string, title message.BilingualText) error {
	rows, err := s.q.RenameProvisionalSession(ctx, db.RenameProvisionalSessionParams{
		ID: id, InitialTitle: initial, Title: title.Working,
		TitleTranslation: title.Communication, TitleWorkingLanguage: title.WorkingLanguage,
	})
	if err != nil {
		return fmt.Errorf("rename provisional session: %w", err)
	}
	if rows != 0 {
		s.publishSessionUpdate(ctx, id)
	}
	return nil
}

func (s *service) SetForkBoundary(ctx context.Context, id, baseID, summaryID string) error {
	rows, err := s.q.SetForkBoundary(ctx, db.SetForkBoundaryParams{
		ID:               id,
		BaseMessageID:    sql.NullString{String: baseID, Valid: true},
		SummaryMessageID: sql.NullString{String: summaryID, Valid: summaryID != ""},
	})
	if err != nil {
		return fmt.Errorf("set fork boundary: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("%w: %s", ErrSessionNotFound, id)
	}
	s.publishSessionUpdate(ctx, id)
	return nil
}

func (s *service) List(ctx context.Context) ([]Session, error) {
	dbSessions, err := s.q.ListSessions(ctx)
	if err != nil {
		return nil, err
	}
	return s.fromDBItems(dbSessions)
}

// ListPage returns one page of top-level sessions. See [Service.ListPage].
func (s *service) ListPage(ctx context.Context, after PageCursor, limit int) (Page, error) {
	if limit <= 0 {
		return Page{}, fmt.Errorf("page limit must be positive, got %d", limit)
	}

	// One row beyond the page tells whether anything older is left.
	fetch := int64(limit) + 1
	var rows []db.Session
	var err error
	if after == (PageCursor{}) {
		rows, err = s.q.ListSessionsHead(ctx, fetch)
	} else {
		rows, err = s.q.ListSessionsAfter(ctx, db.ListSessionsAfterParams{
			AfterUpdatedAt: after.UpdatedAt,
			AfterID:        after.ID,
			Lim:            fetch,
		})
	}
	if err != nil {
		return Page{}, err
	}

	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	sessions, err := s.fromDBItems(rows)
	if err != nil {
		return Page{}, err
	}
	page := Page{Sessions: sessions, HasMore: hasMore, Next: after}
	if len(rows) > 0 {
		last := rows[len(rows)-1]
		page.Next = PageCursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
	}
	return page, nil
}

func (s *service) ListSummaryPage(ctx context.Context, after PageCursor, limit int) (SummaryPage, error) {
	if limit <= 0 {
		return SummaryPage{}, fmt.Errorf("page limit must be positive, got %d", limit)
	}
	if after == (PageCursor{}) {
		// NOTE: The empty ID precedes every session at this timestamp.
		after.UpdatedAt = math.MaxInt64
	}
	rows, err := s.q.ListSessionSummaries(ctx, db.ListSessionSummariesParams{
		AfterUpdatedAt: after.UpdatedAt,
		AfterID:        after.ID,
		Lim:            int64(limit) + 1,
	})
	if err != nil {
		return SummaryPage{}, err
	}

	var page SummaryPage
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[limit-1]
		page.Next = PageCursor{UpdatedAt: last.UpdatedAt, ID: last.ID}
	}
	page.Sessions = make([]Summary, len(rows))
	for i, row := range rows {
		page.Sessions[i] = Summary(row)
	}
	return page, nil
}

func (s *service) ListChildren(ctx context.Context, parentSessionID string) ([]Session, error) {
	dbSessions, err := s.q.ListChildSessions(ctx, sql.NullString{String: parentSessionID, Valid: true})
	if err != nil {
		return nil, err
	}
	return s.fromDBItems(dbSessions)
}

func (s *service) GetTree(ctx context.Context, sessionID string) (Tree, error) {
	row, err := s.q.GetSessionByID(ctx, sessionID)
	if err != nil {
		return Tree{}, notFound(err, sessionID)
	}
	for row.ParentSessionID.Valid {
		parent, err := s.q.GetSessionByID(ctx, row.ParentSessionID.String)
		// NOTE: The parent link has no foreign key, so a session whose parent
		// is gone is the top of what is left.
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return Tree{}, fmt.Errorf("getting parent session: %w", err)
		}
		row = parent
	}
	nodes, err := s.appendSubtree(ctx, nil, row, 0)
	if err != nil {
		return Tree{}, err
	}
	return Tree{Nodes: nodes}, nil
}

// appendSubtree appends row and its descendants to nodes, depth first.
//
// NOTE: Rows are read with sessionFromRow rather than fromDBItem so that one
// session whose stored active agent will not decode cannot fail a report
// that does not use it.
func (s *service) appendSubtree(ctx context.Context, nodes []TreeNode, row db.Session, depth int) ([]TreeNode, error) {
	nodes = append(nodes, TreeNode{Session: s.sessionFromRow(row), Depth: depth})
	children, err := s.q.ListChildSessions(ctx, sql.NullString{String: row.ID, Valid: true})
	if err != nil {
		return nil, fmt.Errorf("listing child sessions: %w", err)
	}
	for _, child := range children {
		nodes, err = s.appendSubtree(ctx, nodes, child, depth+1)
		if err != nil {
			return nil, err
		}
	}
	return nodes, nil
}

// fromDBItems rebuilds sessions from their rows and overlays the state kept
// in memory.
func (s *service) fromDBItems(items []db.Session) ([]Session, error) {
	sessions := make([]Session, len(items))
	var err error
	for i, item := range items {
		sessions[i], err = s.fromDBItem(item)
		if err != nil {
			return nil, err
		}
		s.applyEstimatedUsageState(&sessions[i])
		s.applyThinkingState(&sessions[i])
	}
	return sessions, nil
}

// publishSessionUpdate re-fetches a session and publishes an UpdatedEvent so
// that UI subscribers reflect title or usage changes.
func (s *service) publishSessionUpdate(ctx context.Context, sessionID string) {
	session, err := s.Get(ctx, sessionID)
	if err != nil {
		slog.Error("Failed to re-fetch session for event publish", "error", err, "sessionID", sessionID)
		return
	}
	s.Publish(pubsub.UpdatedEvent, session)
}

func (s *service) applyEstimatedUsageState(session *Session) {
	s.estimatedUsageMu.RLock()
	session.EstimatedUsage = s.estimatedUsage[session.ID]
	s.estimatedUsageMu.RUnlock()
}

func (s *service) setEstimatedUsageState(sessionID string, estimatedUsage bool) {
	s.estimatedUsageMu.Lock()
	defer s.estimatedUsageMu.Unlock()
	if estimatedUsage {
		s.estimatedUsage[sessionID] = true
		return
	}
	delete(s.estimatedUsage, sessionID)
}

func (s *service) clearEstimatedUsageState(sessionID string) {
	s.estimatedUsageMu.Lock()
	delete(s.estimatedUsage, sessionID)
	s.estimatedUsageMu.Unlock()
}

func (s *service) applyThinkingState(session *Session) {
	s.thinkingMu.RLock()
	session.ThinkingStartedAt = s.thinkingStartedAt[session.ID]
	s.thinkingMu.RUnlock()
}

func (s *service) setThinkingState(sessionID string, startedAt int64) {
	s.thinkingMu.Lock()
	defer s.thinkingMu.Unlock()
	if startedAt == 0 {
		delete(s.thinkingStartedAt, sessionID)
		return
	}
	s.thinkingStartedAt[sessionID] = startedAt
}

func (s *service) clearThinkingState(sessionID string) {
	s.setThinkingState(sessionID, 0)
}

// fromDBItem rebuilds a session from its row. A stored active agent
// that will not decode is reported rather than dropped: the zero value
// reads downstream as "this session never picked anything", which would
// silently move a session onto a different agent, model and provider
// than the one it was running.
func (s *service) fromDBItem(item db.Session) (Session, error) {
	session := s.sessionFromRow(item)
	active, err := unmarshalActiveAgent(item.ActiveAgent.String)
	if err != nil {
		return Session{}, fmt.Errorf("decode the active agent of session %s: %w", item.ID, err)
	}
	session.ActiveAgent = active
	return session, nil
}

// sessionFromRow copies the columns whose loss cannot change what the
// session runs. Todos are logged rather than reported: an empty list is
// visible and recoverable, while refusing to load the session over it
// would strand the user from the conversation itself.
func (s *service) sessionFromRow(item db.Session) Session {
	todos, err := unmarshalTodos(item.Todos.String)
	if err != nil {
		slog.Error("Failed to unmarshal todos", "session_id", item.ID, "error", err)
	}
	return Session{
		ID:                   item.ID,
		ParentSessionID:      item.ParentSessionID.String,
		Title:                item.Title,
		TitleTranslation:     item.TitleTranslation,
		TitleWorkingLanguage: item.TitleWorkingLanguage,
		Agent:                item.Agent.String,
		MessageCount:         item.MessageCount,
		PromptTokens:         item.PromptTokens,
		CompletionTokens:     item.CompletionTokens,
		SummaryMessageID:     item.SummaryMessageID.String,
		BaseMessageID:        item.BaseMessageID.String,
		Cost:                 item.Cost,
		translationCost:      item.TranslationCost,
		GenOutputTokens:      item.GenOutputTokens,
		GenDurationMs:        item.GenDurationMs,
		TTFTTotalMs:          item.TtftTotalMs,
		TTFTStepCount:        item.TtftStepCount,
		CacheReadTokens:      item.CacheReadTokens,
		CacheCreationTokens:  item.CacheCreationTokens,
		UncachedInputTokens:  item.UncachedInputTokens,
		Todos:                todos,
		CreatedAt:            item.CreatedAt,
		UpdatedAt:            item.UpdatedAt,
	}
}

func marshalActiveAgent(state config.ActiveAgentState) (string, error) {
	if state.IsZero() {
		return "", nil
	}
	data, err := json.Marshal(state)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalActiveAgent(data string) (config.ActiveAgentState, error) {
	if data == "" {
		return config.ActiveAgentState{}, nil
	}
	var state config.ActiveAgentState
	if err := json.Unmarshal([]byte(data), &state); err != nil {
		return config.ActiveAgentState{}, err
	}
	return state, nil
}

func marshalTodos(todos []Todo) (string, error) {
	if len(todos) == 0 {
		return "", nil
	}
	data, err := json.Marshal(todos)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func unmarshalTodos(data string) ([]Todo, error) {
	if data == "" {
		return []Todo{}, nil
	}
	var todos []Todo
	if err := json.Unmarshal([]byte(data), &todos); err != nil {
		return []Todo{}, err
	}
	return todos, nil
}

func NewService(q *db.Queries, conn *sql.DB) Service {
	broker := pubsub.NewBroker[Session]()
	return &service{
		Broker:            broker,
		db:                conn,
		q:                 q,
		estimatedUsage:    make(map[string]bool),
		thinkingStartedAt: make(map[string]int64),
	}
}

// CreateAgentToolSessionID creates a session ID for agent tool sessions using the format "messageID$$toolCallID"
func (s *service) CreateAgentToolSessionID(messageID, toolCallID string) string {
	return fmt.Sprintf("%s$$%s", messageID, toolCallID)
}

// ParseAgentToolSessionID parses an agent tool session ID into its components
func (s *service) ParseAgentToolSessionID(sessionID string) (messageID string, toolCallID string, ok bool) {
	parts := strings.Split(sessionID, "$$")
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// IsAgentToolSession checks if a session ID follows the agent tool session format
func (s *service) IsAgentToolSession(sessionID string) bool {
	_, _, ok := s.ParseAgentToolSessionID(sessionID)
	return ok
}
