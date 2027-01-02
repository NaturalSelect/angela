package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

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
	flags     runFileFlags
	warn      io.Writer
	sources   []*os.File
	sourceErr error
	output    *os.File
	parent    *os.Root
	outputErr error
}

// NOTE: Pin the caller's selections before any project code can retarget a
// link. The recording budget and permission to create output arrive later.
func (f runFileFlags) pin(ctx context.Context, cwd string, warn io.Writer) *hostRunFiles {
	host := &hostRunFiles{flags: f, warn: warn}
	if f.output != "" {
		host.outputErr = host.pinOutput(f.output)
	}
	for _, path := range f.paths {
		file, err := message.OpenAttachment(ctx, runAttachmentPath(cwd, path))
		if err != nil {
			host.sourceErr = err
			break
		}
		host.sources = append(host.sources, file)
	}
	return host
}

func runAttachmentPath(cwd, path string) string {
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
	h.output, err = os.OpenFile(path, os.O_WRONLY, 0)
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// NOTE: Split, not Dir, preserves symlink/.. traversal on Unix.
	dir, _ := filepath.Split(path)
	h.parent, err = os.OpenRoot(dir)
	return err
}

func (h *hostRunFiles) openOutput() error {
	if h.parent != nil {
		// NOTE: Never follow a link planted while the workspace was loading.
		h.output, h.outputErr = h.parent.OpenFile(filepath.Base(h.flags.output), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	}
	return h.outputErr
}

func (h *hostRunFiles) attachments(ctx context.Context, limit int64) ([]message.Attachment, error) {
	index := 0
	return message.ReadAttachmentsWith(ctx, h.flags.paths, limit, func(ctx context.Context, path string, remaining int64) (message.Attachment, error) {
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
