package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/history"
	"github.com/NaturalSelect/angela/internal/toolnames"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// requireStalePlan changes the file between preview and approval and checks
// that applying the plan leaves the intervening change alone.
func requireStalePlan(t *testing.T, ctx context.Context, plan Plan, path, changed string) {
	t.Helper()
	require.Nil(t, plan.Response)
	require.NotNil(t, plan.Apply)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o644))
	resp := plan.Apply(ctx).Response()
	require.True(t, resp.IsError)
	require.Contains(t, resp.Content, errFileChangedSincePlan.Error())
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, changed, string(content))
}

func TestFileChangeLimitsRejectBeforeCreatingFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "file")
	plan, ctx := editPlan(t, dir, nil, nil, EditParams{FilePath: path, NewString: "<>&"})
	require.NotNil(t, plan.Apply)
	for _, checkErr := range []error{errors.New("history too large"), nil} {
		limited := WithFileChangeLimits(ctx, FileChangeLimits{
			Check: func(change FileChange, index int) error {
				require.Zero(t, index)
				require.Equal(t, FileChange{Path: path, NewContent: "<>&", Created: true}, change)
				return checkErr
			},
			MetadataBytes: 8,
		})
		resp := plan.Apply(limited).Response()
		require.True(t, resp.IsError)
		if checkErr != nil {
			require.Contains(t, resp.Content, checkErr.Error())
		} else {
			require.Contains(t, resp.Content, "metadata")
		}
		require.Empty(t, resp.Metadata)
		require.NoDirExists(t, filepath.Dir(path))
	}
}

func TestFileCommitterStartsHistoryWithoutDuplicate(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	files, versions := newRecordingHistoryService(t, "", true)
	c := fileCommitter{files: files}
	require.NoError(t, c.commit(t.Context(), "session", path, diskState{exists: true, content: []byte("old")}, "old", "new"))
	require.Equal(t, []string{"old", "new"}, *versions)
}

func TestFileCommitterDoesNotRecordFailedWrite(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	c := fileCommitter{NewMockHistoryService(ctrl), NewMockFileTracker(ctrl), nil}
	path := filepath.Join(t.TempDir(), "directory") + string(filepath.Separator)
	require.ErrorContains(t, c.commit(t.Context(), "session", path, diskState{}, "", "new"), "failed to write file")
}

func TestFileCommitterKeepsWriteOnHistoryError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "file")
	files := NewMockHistoryService(gomock.NewController(t))
	files.EXPECT().GetByPathAndSession(gomock.Any(), path, "session").Return(history.File{}, os.ErrNotExist)
	files.EXPECT().Create(gomock.Any(), "session", path, "").Return(history.File{}, errors.New("history unavailable"))
	tracker, reads := newRecordingFileTracker(t, time.Time{})
	c := fileCommitter{files, tracker, nil}
	require.NoError(t, c.commit(t.Context(), "session", path, diskState{}, "", "new"))
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "new", string(content))
	require.Equal(t, []string{path}, *reads)
}

func TestFileCommitterDoesNotRecreateDeletedFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "deleted")
	planned := diskState{exists: true, content: []byte{}}
	c := fileCommitter{}
	require.ErrorIs(t, c.commit(t.Context(), "session", path, planned, "", "new"), errFileChangedSincePlan)
	require.NoFileExists(t, path)
}

// NOTE: The check follows symlinks as planning does, so a link that now
// reaches an existing file is stale and nothing is written through it.
func TestFileCommitterRefusesALinkToAFileCreatedAfterPreview(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}
	require.NoError(t, os.WriteFile(target, []byte("theirs"), 0o644))
	c := fileCommitter{}
	require.ErrorIs(t, c.commit(t.Context(), "session", link, diskState{}, "", "new"), errFileChangedSincePlan)
	content, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "theirs", string(content))
}

func TestFileCommitterConcurrentCommitsKeepOneWinner(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "shared.txt")
	require.NoError(t, os.WriteFile(path, []byte("base"), 0o644))

	const workers = 20
	locks := fsext.NewFileLocks(t.TempDir())
	start := make(chan struct{})
	errs := make([]error, workers)
	contents := make([]string, workers)
	var wg sync.WaitGroup
	for i := range workers {
		contents[i] = fmt.Sprintf("winner-%02d", i)
		wg.Go(func() {
			<-start
			c := fileCommitter{locks: locks}
			planned := diskState{exists: true, content: []byte("base")}
			errs[i] = c.commit(t.Context(), "session", path, planned, "base", contents[i])
		})
	}
	close(start)
	wg.Wait()

	winner := -1
	stale := 0
	for i, err := range errs {
		switch {
		case err == nil:
			require.Equal(t, -1, winner, "expected only one winner")
			winner = i
		case errors.Is(err, errFileChangedSincePlan):
			stale++
		default:
			t.Fatalf("worker %d returned unexpected error: %v", i, err)
		}
	}
	require.NotEqual(t, -1, winner, "expected one winning commit")
	require.Equal(t, workers-1, stale)

	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, contents[winner], string(got))
}

func TestFileCommitterDoesNotWriteAfterCancel(t *testing.T) {
	t.Parallel()

	t.Run("leaves existing file untouched", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "existing.txt")
		require.NoError(t, os.WriteFile(path, []byte("before"), 0o644))

		ctrl := gomock.NewController(t)
		c := fileCommitter{NewMockHistoryService(ctrl), NewMockFileTracker(ctrl), nil}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := c.commit(ctx, "session", path, diskState{exists: true, content: []byte("before")}, "before", "after")
		require.ErrorIs(t, err, context.Canceled)

		got, readErr := os.ReadFile(path)
		require.NoError(t, readErr)
		require.Equal(t, "before", string(got))
	})

	t.Run("creates neither file nor parent directory", func(t *testing.T) {
		t.Parallel()
		parent := filepath.Join(t.TempDir(), "nested", "dir")
		path := filepath.Join(parent, "new.txt")

		ctrl := gomock.NewController(t)
		c := fileCommitter{NewMockHistoryService(ctrl), NewMockFileTracker(ctrl), nil}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := c.commit(ctx, "session", path, diskState{}, "", "created")
		require.ErrorIs(t, err, context.Canceled)

		require.NoFileExists(t, path)
		require.NoDirExists(t, parent)
	})
}

func TestFileCommitterRecordsDespiteCancel(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "recorded.txt")
	ctrl := gomock.NewController(t)
	files := NewMockHistoryService(ctrl)
	tracker := NewMockFileTracker(ctrl)

	tracker.EXPECT().RecordRead(gomock.Any(), "session", path).
		Do(func(ctx context.Context, _, _ string) {
			require.NoError(t, ctx.Err())
		})
	files.EXPECT().GetByPathAndSession(gomock.Any(), path, "session").
		DoAndReturn(func(ctx context.Context, _, _ string) (history.File, error) {
			require.NoError(t, ctx.Err())
			return history.File{}, os.ErrNotExist
		})
	files.EXPECT().Create(gomock.Any(), "session", path, "old").
		DoAndReturn(func(ctx context.Context, _, p, content string) (history.File, error) {
			require.NoError(t, ctx.Err())
			return history.File{Path: p, Content: content}, nil
		})
	files.EXPECT().CreateVersion(gomock.Any(), "session", path, "new").
		DoAndReturn(func(ctx context.Context, _, p, content string) (history.File, error) {
			require.NoError(t, ctx.Err())
			return history.File{Path: p, Content: content}, nil
		})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c := fileCommitter{files, tracker, nil}
	c.record(ctx, "session", path, "old", "new")
}

func TestDecodeFileChanges(t *testing.T) {
	t.Parallel()
	const input = `{"file_path":"dir/file","content":"from input"}`
	const meta = `{"old_content":"old","new_content":"new","created":true}`
	for _, tc := range []struct {
		name, tool, input, meta string
		want                    []FileChange
	}{
		{"edit", toolnames.Edit, input, meta, []FileChange{{"dir/file", "old", "new", true}}},
		{"multi edit", toolnames.MultiEdit, input, meta, []FileChange{{"dir/file", "old", "new", true}}},
		{"write", toolnames.Write, input, meta, []FileChange{{"dir/file", "old", "from input", true}}},
		{"replace symbol", toolnames.LSPReplaceSymbol, "", `{"file_path":"src","old_content":"a","new_content":"b"}`, []FileChange{{"src", "a", "b", false}}},
		{"rename", toolnames.LSPRename, "", `{"files":[{"path":"a","old_content":"x","new_content":"y"},{},{"path":"b","old_content":"u","new_content":"v"}]}`, []FileChange{{"a", "x", "y", false}, {"b", "u", "v", false}}},
		{"hook denial", toolnames.Write, input, `{"hook":{"decision":"deny"}}`, nil},
		{"hook failure", toolnames.Edit, input, `{"hook":{"hook_count":1}}`, nil},
		{"all edits failed", toolnames.MultiEdit, input, `{"edits_applied":0,"edits_failed":[{}]}`, nil},
		{"empty object", toolnames.Write, input, `{}`, nil},
		{"null", toolnames.MultiEdit, input, `null`, nil},
		{"unknown rewritten target", toolnames.Write, input, `{"created":true,"hook":{"input_rewrite":true}}`, nil},
		{"rewritten edit", toolnames.Edit, input, `{"file_path":"other","old_content":"a","new_content":"b"}`, []FileChange{{"other", "a", "b", false}}},
		{"rewritten batch", toolnames.MultiEdit, input, `{"file_path":"other","created":true}`, []FileChange{{"other", "", "", true}}},
		{"committed write", toolnames.Write, input, `{"file_path":"other","new_content":"actual","created":true}`, []FileChange{{"other", "", "actual", true}}},
		{"rewritten empty write", toolnames.Write, input, `{"file_path":"other","new_content":"","hook":{"input_rewrite":true}}`, []FileChange{{"other", "", "", false}}},
		{"invalid metadata", toolnames.Edit, input, "{", nil},
		{"missing metadata", toolnames.Write, input, "", nil},
		{"missing input", toolnames.Write, "", meta, nil},
		{"missing path", toolnames.LSPReplaceSymbol, input, meta, nil},
		{"untracked", toolnames.Read, input, meta, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tc.want, DecodeFileChanges(tc.tool, tc.input, tc.meta))
		})
	}
}
