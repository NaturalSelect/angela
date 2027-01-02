package agent

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"

	"github.com/NaturalSelect/angela/internal/agent/notify"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/pubsub"
)

// awsSSOURLRe matches the https verification URL that `aws sso login` and
// related commands print to stdout or stderr.
var awsSSOURLRe = regexp.MustCompile(`https://[^\s]+`)

// extractAWSSSOURL returns the first HTTPS URL in the given command output
// line, or empty if none is present.
func extractAWSSSOURL(line string) string {
	return awsSSOURLRe.FindString(line)
}

// refreshAWSCredentials runs the provider's configured AWS SSO refresh
// command (e.g. "aws sso login") on the machine that makes the Bedrock
// calls, streaming the verification URL to the UI for display, then rebuilds
// models so the AWS SDK re-reads the refreshed credentials. It returns nil to
// signal that the failed request should be retried.
//
// The command runs here, in the coordinator, rather than in the UI dialog so
// the refreshed credentials land where the model calls are made.
func (c *coordinator) refreshAWSCredentials(ctx context.Context, providerCfg config.ProviderConfig) error {
	if c.notify == nil {
		return errNoInteractiveAuth
	}
	slog.Info("AWS credentials expired, running refresh command",
		"provider", providerCfg.ID, "command", providerCfg.AWSAuthRefresh)

	// Open the dialog immediately so the user sees progress even before the
	// command prints its verification URL.
	c.notify.Publish(pubsub.CreatedEvent, notify.Notification{
		Type:         notify.TypeAWSSSOAuth,
		ProviderID:   providerCfg.ID,
		AWSSOCommand: providerCfg.AWSAuthRefresh,
	})

	runCtx, cancel := interactiveAuthContext(ctx)
	defer cancel()

	runErr := c.runAWSAuthRefresh(runCtx, providerCfg)

	result := notify.Notification{Type: notify.TypeAWSSSOAuthResult, ProviderID: providerCfg.ID}
	if runErr != nil {
		result.Message = runErr.Error()
	}
	c.notify.Publish(pubsub.CreatedEvent, result)

	if runErr != nil {
		slog.Error("AWS SSO refresh command failed", "provider", providerCfg.ID, "error", runErr)
		return runErr
	}
	// If the turn's context was cancelled while the command ran, fantasy's
	// retry would fail immediately, so surface the cancellation instead.
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Rebuild models so the AWS SDK credential chain re-reads the refreshed
	// SSO cache on the next attempt.
	if err := c.UpdateModels(runCtx); err != nil {
		slog.Error("Failed to update models after AWS SSO refresh", "provider", providerCfg.ID, "error", err)
		return err
	}
	slog.Info("AWS SSO refresh complete, retrying request", "provider", providerCfg.ID)
	return nil
}

// runAWSAuthRefresh executes the refresh command, publishing the SSO
// verification URL to the UI as soon as it appears in the output and
// returning any failure with captured stderr for context.
func (c *coordinator) runAWSAuthRefresh(ctx context.Context, providerCfg config.ProviderConfig) error {
	publish := func(url string) {
		c.notify.Publish(pubsub.CreatedEvent, notify.Notification{Type: notify.TypeAWSSSOAuth, ProviderID: providerCfg.ID, AWSSOCommand: providerCfg.AWSAuthRefresh, AWSSOURL: url})
	}
	if worker := c.cfg.Execution(); worker != nil {
		return runWorkerAuth(ctx, worker, providerCfg.AWSAuthRefresh, publish)
	}
	return runAuthCommand(ctx, c.cfg.WorkingDir(), providerCfg.AWSAuthRefresh, publish)
}

func runAuthCommand(ctx context.Context, dir, command string, publish func(string)) error {
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	stderrPipe, stderrWriter, err := os.Pipe()
	if err != nil {
		stdoutWriter.Close()
		return err
	}
	defer stderrPipe.Close()

	wait, err := startAuthShell(ctx, dir, command, stdoutWriter, stderrWriter)
	stdoutWriter.Close()
	stderrWriter.Close()
	if err != nil {
		return err
	}

	// NOTE: A child outside the group may still hold both pipes open.
	stop := context.AfterFunc(ctx, func() {
		_ = stdout.Close()
		_ = stderrPipe.Close()
	})
	defer stop()

	// Drain stdout and stderr concurrently so a command that fills one pipe
	// buffer before closing the other can't deadlock. Both are scanned for
	// the verification URL; stderr is also captured for error detail.
	var (
		stderrBuf bytes.Buffer
		mu        sync.Mutex // Guards the single-shot URL publish across goroutines.
		urlSent   bool
	)
	publishURL := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		if urlSent {
			return
		}
		if url := extractAWSSSOURL(line); url != "" {
			urlSent = true
			publish(url)
		}
	}

	var wg sync.WaitGroup
	scan := func(r io.Reader) {
		defer wg.Done()
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			publishURL(scanner.Text())
		}
	}
	wg.Add(2)
	go scan(stdout)
	go scan(io.TeeReader(stderrPipe, &stderrBuf))
	wg.Wait()

	if err := wait(); err != nil {
		if stderr := strings.TrimSpace(stderrBuf.String()); stderr != "" {
			return fmt.Errorf("%w: %s", err, stderr)
		}
		return err
	}
	return nil
}
