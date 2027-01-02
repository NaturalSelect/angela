//go:build linux || darwin

package shim

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func waitAndDrainSession(session int) error {
	if err := waitSessionExit(session); err != nil {
		return fmt.Errorf("observe worker exit: %w", err)
	}
	return drainSession(session)
}

// Inspect the kernel's session membership, never a worker-supplied PID.
func drainSession(session int) error {
	own, err := unix.Getsid(0)
	if err != nil {
		return fmt.Errorf("inspect supervisor session: %w", err)
	}
	if session <= 1 || session == own {
		return fmt.Errorf("invalid worker session %d", session)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		pids, err := sessionCandidates(session)
		if err != nil {
			return fmt.Errorf("inspect worker session: %w", err)
		}
		if len(pids) == 0 {
			return nil
		}
		for _, pid := range pids {
			if err := killSessionMember(pid, session); err != nil {
				return fmt.Errorf("terminate worker process %d: %w", pid, err)
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("worker session %d still has managed processes", session)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func inSession(pid, session int) (bool, error) {
	if pid <= 1 || pid == session {
		return false, nil
	}
	sid, err := unix.Getsid(pid)
	if errors.Is(err, unix.ESRCH) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect process %d session: %w", pid, err)
	}
	return sid == session, nil
}

func killSessionMember(pid, session int) error {
	// Open the process first (a pidfd where supported), then recheck its
	// session. A group ID from an earlier snapshot may already be stale.
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer p.Release()
	ok, err := inSession(pid, session)
	if err != nil || !ok {
		return err
	}
	err = p.Kill()
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return err
}
