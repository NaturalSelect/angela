package filepathext

import (
	"os"

	"golang.org/x/sys/windows"
)

// NOTE: EvalSymlinks enumerates every ancestor on Windows, including
// directories above the workspace that a confined process cannot list.
func ResolveExisting(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return FinalPath(windows.Handle(file.Fd()))
}

func FinalPath(handle windows.Handle) (string, error) {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if n < uint32(len(buf)) {
			return windows.UTF16ToString(buf[:n]), nil
		}
		buf = make([]uint16, n+1)
	}
}
