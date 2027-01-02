package cmd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/message"
)

// NOTE: The fixed command can report readiness, a recording budget and one
// final answer. Only the launcher knows which host files to open.
type runFilePipe struct {
	in, out *os.File
	flags   runFileFlags
}

type runFilePipeKey struct{}

func connectRunFiles(cmd *cobra.Command, in, out *os.File) {
	pipe := &runFilePipe{in: in, out: out, flags: runFilesFromFlags(cmd)}
	cmd.SetContext(context.WithValue(cmd.Context(), runFilePipeKey{}, pipe))
}

func filesForRun(cmd *cobra.Command, flags runFileFlags) runFiles {
	if pipe, ok := cmd.Context().Value(runFilePipeKey{}).(*runFilePipe); ok {
		return pipe
	}
	cwd, _ := cmd.Flags().GetString("cwd")
	return flags.pin(cmd.Context(), cwd, cmd.ErrOrStderr())
}

func (p *runFilePipe) close() error { return errors.Join(p.in.Close(), p.out.Close()) }

type waitRun func() (int, error)

func launchWithRunFiles(cmd *cobra.Command, cwd string, start func(in, out *os.File) (waitRun, error)) (code int, retErr error) {
	ctx := cmd.Context()
	flags := runFilesFromFlags(cmd)
	files := flags.pin(ctx, cwd, cmd.ErrOrStderr())
	defer func() { retErr = errors.Join(retErr, files.close()) }()

	input, send, err := os.Pipe()
	if err != nil {
		return 0, err
	}
	receive, output, err := os.Pipe()
	if err != nil {
		input.Close()
		send.Close()
		return 0, err
	}
	pipe := runFilePipe{in: receive, out: send, flags: flags}
	wait, err := start(input, output)
	input.Close()
	output.Close()
	if err != nil {
		pipe.close()
		return 0, err
	}
	// NOTE: Wait concurrently so PSEC can stop the job on cancellation even
	// while the child is blocked on stdin or a provider.
	var final string
	var transferErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer pipe.close()
		final, transferErr = pipe.exchange(ctx, files)
	}()
	code, err = wait()
	<-done
	if err != nil || code != 0 {
		// NOTE: A rejected startup or failed run has already printed its error.
		return code, err
	}
	if transferErr != nil {
		return 0, fmt.Errorf("transfer run files: %w", transferErr)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return 0, files.save(final)
}

func (p *runFilePipe) exchange(ctx context.Context, files *hostRunFiles) (string, error) {
	var ready byte
	if err := binary.Read(p.in, binary.LittleEndian, &ready); err != nil {
		return "", err
	}
	if ready != 1 {
		return "", errors.New("invalid run startup")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := p.reply(files.openOutput()); err != nil {
		return "", err
	}
	if len(p.flags.paths) > 0 {
		var limit int64
		if err := binary.Read(p.in, binary.LittleEndian, &limit); err != nil {
			return "", err
		}
		attachments, err := files.attachments(ctx, limit)
		if err := p.reply(err); err != nil {
			return "", err
		}
		for _, file := range attachments {
			if err := writeRunBlock(p.out, []byte(file.MimeType)); err != nil {
				return "", err
			}
			if err := writeRunBlock(p.out, file.Content); err != nil {
				return "", err
			}
		}
	}
	if p.flags.output == "" {
		return "", nil
	}
	final, err := readRunBlock(p.in, maxRunResult)
	return string(final), err
}

func (p *runFilePipe) reply(err error) error {
	if err != nil {
		return errors.Join(err, writeRunBlock(p.out, []byte(err.Error())))
	}
	return writeRunBlock(p.out, nil)
}

func (p *runFilePipe) readReply() error {
	data, err := readRunBlock(p.in, 1<<20)
	if err != nil {
		return fmt.Errorf("receive host files: %w", err)
	}
	if len(data) > 0 {
		return errors.New(string(data))
	}
	return nil
}

func (p *runFilePipe) openOutput() error {
	if _, err := p.out.Write([]byte{1}); err != nil {
		return err
	}
	return p.readReply()
}

func (p *runFilePipe) attachments(ctx context.Context, limit int64) ([]message.Attachment, error) {
	if len(p.flags.paths) == 0 {
		return nil, nil
	}
	if err := binary.Write(p.out, binary.LittleEndian, limit); err != nil {
		return nil, err
	}
	if err := p.readReply(); err != nil {
		return nil, err
	}
	return message.ReadAttachmentsWith(ctx, p.flags.paths, limit, p.readAttachment)
}

func (p *runFilePipe) readAttachment(ctx context.Context, path string, remaining int64) (message.Attachment, error) {
	if err := ctx.Err(); err != nil {
		return message.Attachment{}, err
	}
	mime, err := readRunBlock(p.in, 128)
	if err != nil {
		return message.Attachment{}, err
	}
	if message.IsPDFPath(path) {
		remaining = message.MaxPDFSize
	}
	content, err := readRunBlock(p.in, remaining)
	return message.Attachment{FilePath: path, FileName: filepath.Base(path), MimeType: string(mime), Content: content}, err
}

// NOTE: Match the worker's result bound, never its frame size for media.
const maxRunResult = 64 << 20

func (p *runFilePipe) save(final string) error {
	if p.flags.output == "" {
		return nil
	}
	if len(final) > maxRunResult {
		return errors.New("final response exceeds 64 MiB")
	}
	return writeRunBlock(p.out, []byte(final))
}

func writeRunBlock(w io.Writer, data []byte) error {
	if err := binary.Write(w, binary.LittleEndian, int64(len(data))); err != nil || len(data) == 0 {
		return err
	}
	_, err := w.Write(data)
	return err
}

func readRunBlock(r io.Reader, limit int64) ([]byte, error) {
	var size int64
	if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
		return nil, err
	}
	if size < 0 || size > limit {
		return nil, fmt.Errorf("invalid run file size %d", size)
	}
	var data bytes.Buffer
	_, err := io.CopyN(&data, r, size)
	return data.Bytes(), err
}
