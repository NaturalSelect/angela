package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/NaturalSelect/angela/internal/pubsub"
	"github.com/NaturalSelect/angela/internal/sandbox"
	"github.com/NaturalSelect/angela/internal/shim"
)

func (a *App) ChangeSandbox(ctx context.Context, expected uint64, policy sandbox.Policy) error {
	if !a.reloadMu.TryLock() {
		return errors.New("wait for configuration reload to finish")
	}
	defer a.reloadMu.Unlock()
	// NOTE: Revoke editor access while admission is closed. A failed
	// preflight may leave the unrestricted worker in place.
	paused := false
	err := a.Worker.Change(ctx, expected, policy, func() error {
		if err := a.checkExecutionIdle(); err != nil {
			return err
		}
		a.stopEditor()
		paused = true
		return nil
	})
	if paused {
		a.startEditor()
	}
	if err != nil {
		if a.Worker.State().Phase == shim.Unavailable {
			a.resetWorkerServices()
		}
		return err
	}
	a.startWorkerServices(a.globalCtx)
	return nil
}

func (a *App) checkExecutionIdle() error {
	if checker, ok := a.AgentCoordinator.(interface{ CheckExecutionIdle() error }); ok {
		return checker.CheckExecutionIdle()
	}
	if a.AgentCoordinator != nil && a.AgentCoordinator.IsBusy() {
		return errors.New("wait for active sessions and approvals to finish")
	}
	return nil
}

func (a *App) resetWorkerServices() {
	a.lspMu.Lock()
	clear(a.diagnostics)
	lspStates.Reset(map[string]LSPClientInfo{})
	a.lspMu.Unlock()
	a.MCPClients.DisarmInit()
}

func (a *App) workerLost(state shim.State) {
	a.stopEditor()
	a.resetWorkerServices()
	a.events.PublishReliable(a.eventsCtx, pubsub.UpdatedEvent, state)
}

func (a *App) bindWorker(ctx context.Context, client shim.Client) error {
	if err := a.configureWorker(ctx, client); err != nil {
		return err
	}
	if client == a.Worker {
		return nil
	}
	// NOTE: Refresh generation-local bindings before admission reopens.
	a.resetWorkerServices()
	if a.Skills != nil {
		if _, err := a.Skills.ReloadFrom(ctx, client); err != nil {
			return fmt.Errorf("reload skills in replacement worker: %w", err)
		}
	}
	if a.AgentCoordinator != nil {
		if err := a.AgentCoordinator.UpdateModels(ctx); err != nil {
			return err
		}
	}
	a.MCPClients.ArmInit()
	return nil
}

func (a *App) startWorkerServices(ctx context.Context) {
	release, err := a.Worker.Admit()
	if err != nil {
		return
	}
	go func() {
		defer release()
		a.MCPClients.Initialize(ctx, a.config)
	}()
	if !a.config.Config().IsConfigured() {
		return
	}
	releaseLSP, err := a.Worker.Admit()
	if err != nil {
		return
	}
	a.lspMu.Lock()
	paths := a.lspStartPaths
	a.lspStartPaths = nil
	a.lspMu.Unlock()
	go func() {
		defer releaseLSP()
		if err := a.Worker.Request(ctx, "lsp.track", paths, nil); err != nil && ctx.Err() == nil {
			slog.Warn("Failed to track configured language servers", "error", err)
		}
	}()
}
