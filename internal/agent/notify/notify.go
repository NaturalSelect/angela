// Package notify defines domain notification types for agent events.
// These types are decoupled from UI concerns so the agent can publish
// events without importing UI packages.
package notify

import "time"

// Type identifies the kind of agent notification.
type Type string

const (
	// TypeAgentFinished indicates the agent has completed its turn.
	TypeAgentFinished Type = "agent_finished"
	// TypeReAuthenticate indicates the agent encountered an
	// authentication error and the user needs to re-authenticate.
	TypeReAuthenticate Type = "re_authenticate"
	// TypeAgentError indicates the agent's turn terminated with an
	// error. The error text is carried in Notification.Message.
	TypeAgentError Type = "error"
	// TypeAgentRetrying indicates a provider request failed with a
	// transient error and is being retried after a backoff delay. It
	// is purely informational — there is no matching "resolved" event,
	// since a subscriber can tell the retry is over once RetryDelay
	// has elapsed. Without it, the whole retry-plus-backoff window
	// (which can run tens of seconds to minutes) passes with no
	// visible sign of what is happening, easily mistaken for a hang.
	TypeAgentRetrying Type = "agent_retrying"
	// TypeAWSSSOAuth indicates AWS SSO credentials have expired and the
	// coordinator is running the configured refresh command. It opens the
	// AWS SSO dialog; a follow-up with the same type carries the SSO URL
	// once it appears in the command output. AWSSOCommand carries the
	// command being run; AWSSOURL carries the verification URL when known.
	TypeAWSSSOAuth Type = "aws_sso_auth"
	// TypeAWSSSOAuthResult indicates the AWS SSO refresh command has
	// finished. Message carries the error text when it failed, empty on
	// success.
	TypeAWSSSOAuthResult Type = "aws_sso_auth_result"
	// TypeBranchForked indicates a branch session now exists and is
	// waiting on the user. SessionID and SessionTitle name the branch
	// itself, not whatever dispatched it. Published for every branch,
	// including ones forked from the top-level session; a subscriber
	// decides whether the fork is already visible on screen and only
	// surfaces the ones that are not.
	TypeBranchForked Type = "branch_forked"
	// TypeBranchEnded indicates a branch session is no longer waiting on
	// the user (merged, abandoned, or cancelled). SessionID and
	// SessionTitle name the branch itself. Published after the rendezvous
	// has been cleared so a subscriber re-probing branch status sees it as
	// ended.
	TypeBranchEnded       Type = "branch_ended"
	TypeTranslationFailed Type = "translation_failed"
	TypeConfigReloaded    Type = "config_reloaded"
)

// Notification represents a domain event published by the agent.
type Notification struct {
	SessionID               string
	SessionTitle            string
	SessionTitleTranslation string
	Type                    Type
	ProviderID              string
	// RunID, when non-empty, is the caller-supplied correlator
	// (set via agent.WithRunID) for the run that produced this
	// notification. It lets observers attribute a TypeAgentError to a
	// specific request rather than to any in-flight run on the
	// session. Empty when no caller set one.
	RunID string
	// Message carries the error text for TypeAgentError, or the short
	// failure reason for TypeAgentRetrying. Other notification types
	// ignore it.
	Message string
	// AWSSOCommand carries the shell command for TypeAWSSSOAuth.
	AWSSOCommand string
	// AWSSOURL carries the SSO verification URL for TypeAWSSSOAuth once it
	// appears in the refresh command's output.
	AWSSOURL string
	// RetryAttempt and RetryMaxAttempts describe progress for
	// TypeAgentRetrying (e.g. attempt 2 of 3).
	RetryAttempt     int
	RetryMaxAttempts int
	// RetryDelay is how long the agent will wait before the next
	// attempt, for TypeAgentRetrying.
	RetryDelay time.Duration
}

// RunComplete is the authoritative end-of-run signal for a session.
// It is published exactly once per top-level agent run (per
// [sessionAgent.Run] invocation that actually executed) after all
// message updates for the turn have been flushed via
// message.Service.FlushAll. Carries the final assistant text and
// message ID so non-interactive clients can reconcile stdout even if
// events arrive out of order or are dropped by the broker. Error
// is non-empty when the run terminated with an error; Cancelled is
// true when the run terminated due to context cancellation. The two
// are mutually exclusive in the success case but may overlap when a
// cancel triggers a downstream error. Truncated is true when the run
// ended on the output token limit, so Text stops short of the answer.
//
// RunID identifies the specific request that produced this event.
// It is the value the caller set with agent.WithRunID on the context
// that reaches the coordinator; empty when no caller set one. Filtering
// by RunID lets a client correlate a run with its terminal event even
// when the session is busy and other turns are finishing on the same
// session.
type RunComplete struct {
	SessionID string
	RunID     string
	MessageID string
	Text      string
	Error     string
	Cancelled bool
	Truncated bool
}
