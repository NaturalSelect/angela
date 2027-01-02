package shim

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

func waitSessionExit(pid int) error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}

func sessionCandidates(session int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		ok, err := inSession(pid, session)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			// Only ignore a missing entry if the process really left.
			stillMember, checkErr := inSession(pid, session)
			if checkErr != nil {
				return nil, checkErr
			}
			if !stillMember {
				continue
			}
		}
		if err != nil {
			return nil, err
		}
		live, err := procStatLive(stat)
		if err != nil {
			return nil, fmt.Errorf("inspect process %d: %w", pid, err)
		}
		if live {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func procStatLive(stat []byte) (bool, error) {
	// The comm field can contain spaces, parentheses and even newlines. The
	// fields after the last ')' start with state (3) and include threads (20).
	end := bytes.LastIndexByte(stat, ')')
	fields := bytes.Fields(stat[end+1:])
	if end < 0 || len(fields) < 18 || len(fields[0]) != 1 {
		return false, errors.New("malformed /proc stat")
	}
	switch fields[0][0] {
	case 'Z', 'X', 'x':
		// A zombie leader may still have running threads. Otherwise only
		// its new parent can reap it, and sending further signals is futile.
		threads, err := strconv.Atoi(string(fields[17]))
		return threads > 1, err
	default:
		return true, nil
	}
}
