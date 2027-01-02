package agent

import (
	"errors"

	"github.com/NaturalSelect/angela/internal/agent/tools"
)

func (c *coordinator) admitExecution() (func(), error) {
	if c.cfg == nil || c.cfg.Execution() == nil {
		return func() {}, nil
	}
	return c.cfg.Execution().Admit()
}

func (c *coordinator) CheckExecutionIdle() error {
	if c.branches != nil && c.branches.waiters.Len() > 0 {
		return errors.New("finish or abandon active branches before changing sandbox")
	}
	if c.background != nil && c.background.anyRunning() {
		return errors.New("wait for background agents to finish before changing sandbox")
	}
	var blocker error
	c.eachExecutor(func(executor SessionAgent) {
		if blocker != nil || executor == nil {
			return
		}
		if executor.IsBusy() {
			blocker = errors.New("wait for active turns and approvals to finish")
			return
		}
		if pending, ok := executor.(interface{ hasPendingRuns() bool }); ok && pending.hasPendingRuns() {
			blocker = errors.New("wait for accepted and queued prompts to finish")
		}
	})
	return blocker
}

func (r *backgroundAgents) anyRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, entry := range r.byID {
		if entry.info.Status == tools.BackgroundAgentRunning {
			return true
		}
	}
	return false
}

func (s *runState) hasPendingRuns() bool {
	if s.acceptedRuns.Len() > 0 {
		return true
	}
	for queue := range s.messageQueue.Seq() {
		if len(queue) > 0 {
			return true
		}
	}
	return false
}
