package shim

import "golang.org/x/sys/unix"

// Observe exit without reaping the session leader. Darwin's waitid can also
// wake for a stopped process, so subscribe specifically to NOTE_EXIT.
func waitSessionExit(pid int) error {
	queue, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(queue)
	unix.CloseOnExec(queue)
	var change unix.Kevent_t
	unix.SetKevent(&change, pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change.Fflags = unix.NOTE_EXIT
	for {
		_, err = unix.Kevent(queue, []unix.Kevent_t{change}, nil, nil)
		if err != unix.EINTR {
			break
		}
	}
	if err == unix.ESRCH {
		// The child already exited before registration.
		return nil
	}
	if err != nil {
		return err
	}
	var events [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(queue, nil, events[:], nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n != 1 || events[0].Flags&unix.EV_ERROR != 0 || events[0].Fflags&unix.NOTE_EXIT == 0 {
			return unix.EIO
		}
		return nil
	}
}

func sessionCandidates(session int) ([]int, error) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	const szomb = 5 // Darwin sys/proc.h.
	var pids []int
	for _, process := range processes {
		if process.Proc.P_stat == szomb {
			continue
		}
		pid := int(process.Proc.P_pid)
		ok, err := inSession(pid, session)
		if err != nil {
			return nil, err
		}
		if ok {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
