package stagedcommit

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestReadDiff(t *testing.T) {
	t.Parallel()

	failure := errors.New("git failed")
	for _, tt := range []struct {
		name     string
		probeErr error
		diff     string
		diffErr  error
		want     string
		wantErr  error
	}{
		{name: "staged changes", diff: "+a\n-b", want: "+a\n-b"},
		{name: "outside repository", probeErr: failure, wantErr: ErrNotRepository},
		{name: "blank diff", diff: " \n\t", wantErr: ErrNothingStaged},
		{name: "diff failed", diffErr: failure, wantErr: failure},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var calls [][]string
			git := func(ctx context.Context, args ...string) (string, error) {
				require.Equal(t, t.Context(), ctx)
				calls = append(calls, args)
				if len(calls) == 1 {
					return "true", tt.probeErr
				}
				return tt.diff, tt.diffErr
			}
			got, err := ReadDiff(t.Context(), git)
			require.ErrorIs(t, err, tt.wantErr)
			require.Equal(t, tt.want, got)
			wantCalls := [][]string{{"rev-parse", "--is-inside-work-tree"}}
			if tt.probeErr == nil {
				wantCalls = append(wantCalls, []string{"diff", "--cached", "--no-color"})
			}
			require.Equal(t, wantCalls, calls)
		})
	}
}

func TestReadDiffKeepsGitsMessageWhenTheProbeFails(t *testing.T) {
	t.Parallel()

	failure := errors.New("fatal: detected dubious ownership in repository")
	git := func(context.Context, ...string) (string, error) { return "", failure }
	_, err := ReadDiff(t.Context(), git)
	require.ErrorIs(t, err, ErrNotRepository)
	require.ErrorIs(t, err, failure)
	require.ErrorContains(t, err, failure.Error())
}

func TestBuildCommitArgs(t *testing.T) {
	t.Parallel()

	message := "fix: keep message intact\n\nBody with 'quotes' and $HOME."
	require.Equal(t, []string{"commit", "-s", "--no-verify", "-m", message}, BuildCommitArgs(message))
}
