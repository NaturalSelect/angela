package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/message"
)

type runFileFlags struct {
	paths  []string
	output string
}

func runFilesFromFlags(cmd *cobra.Command) runFileFlags {
	paths, _ := cmd.Flags().GetStringArray("attach")
	output, _ := cmd.Flags().GetString("output")
	return runFileFlags{paths: paths, output: output}
}

func (f runFileFlags) empty() bool { return len(f.paths) == 0 && f.output == "" }

type runFiles interface {
	openOutput() error
	attachments(context.Context, int64) ([]message.Attachment, error)
	save(string) error
	close() error
}

type hostRunFiles struct {
	paths     []string
	warn      io.Writer
	sources   []*os.File
	sourceErr error
	output    *os.File
	parent    *os.Root
	basename  string
	outputErr error
}

// NOTE: Pin the caller's selections before any project code can retarget a
// link. The recording budget and permission to create output arrive later.
func (f runFileFlags) pin(ctx context.Context, cwd string, warn io.Writer) *hostRunFiles {
	host := &hostRunFiles{paths: f.paths, warn: warn}
	if f.output != "" {
		host.outputErr = host.pinOutput(f.output)
	}
	for _, path := range f.paths {
		file, err := message.OpenAttachment(ctx, runFilePath(cwd, path))
		if err != nil {
			host.sourceErr = err
			break
		}
		host.sources = append(host.sources, file)
	}
	return host
}

func runFilePath(cwd, path string) string {
	if cwd == "" || filepath.IsAbs(path) {
		return path
	}
	if runtime.GOOS == "windows" {
		if strings.HasPrefix(filepath.ToSlash(path), "/") {
			return filepath.VolumeName(cwd) + path
		}
		if volume := filepath.VolumeName(path); volume != "" {
			if !strings.EqualFold(volume, filepath.VolumeName(cwd)) {
				return path
			}
			path = strings.TrimPrefix(path, volume)
		}
		return filepath.Join(cwd, path)
	}
	return strings.TrimSuffix(cwd, "/") + "/" + path
}

func (h *hostRunFiles) pinOutput(path string) error {
	if runtime.GOOS != "windows" && path == "/dev/stdout" {
		h.output = os.Stdout
		return nil
	}
	path, err := runOutputPath(path)
	if err != nil {
		return err
	}
	// NOTE: A FIFO without a reader must not stall startup before the child
	// validates its prompt. A connected reader can still receive the answer.
	flags := os.O_WRONLY
	if runtime.GOOS != "windows" {
		flags |= syscall.O_NONBLOCK
	}
	h.output, err = os.OpenFile(path, flags, 0)
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// NOTE: A dangling link selects its target, not the link itself. Split
	// preserves symlink/.. traversal when the target is relative.
	const maxSymlinkHops = 40
	for hops := 0; hops <= maxSymlinkHops; hops++ {
		dir, name := filepath.Split(path)
		target, err := os.Readlink(path)
		if errors.Is(err, os.ErrNotExist) {
			h.basename = name
			h.parent, err = os.OpenRoot(dir)
			return err
		}
		if err != nil {
			return err
		}
		path = runFilePath(dir, target)
	}
	return errors.New("too many symbolic links resolving output file")
}

func (h *hostRunFiles) openOutput() error {
	if h.parent != nil {
		// NOTE: Never follow a link planted while the workspace was loading.
		h.output, h.outputErr = h.parent.OpenFile(h.basename, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	}
	return h.outputErr
}

func (h *hostRunFiles) attachments(ctx context.Context, limit int64) ([]message.Attachment, error) {
	index := 0
	return message.ReadAttachmentsWith(ctx, h.paths, limit, func(ctx context.Context, path string, remaining int64) (message.Attachment, error) {
		if index == len(h.sources) {
			return message.Attachment{}, h.sourceErr
		}
		file := h.sources[index]
		index++
		return message.ReadOpenAttachment(ctx, file, path, remaining)
	})
}

func (h *hostRunFiles) save(final string) error {
	return saveRunResult(h.output, final, nil, h.warn)
}

func (h *hostRunFiles) close() error {
	var err error
	for _, file := range h.sources {
		err = errors.Join(err, file.Close())
	}
	if h.parent != nil {
		err = errors.Join(err, h.parent.Close())
	}
	if h.output != nil && h.output != os.Stdout {
		err = errors.Join(err, h.output.Close())
	}
	return err
}
