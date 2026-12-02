package update

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProgressBar_DrawsPercentAndSize(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	bar := newProgressBar(&out, 2<<20)
	bar.interval = 0

	_, err := bar.Write(make([]byte, 1<<20))
	require.NoError(t, err)
	require.Contains(t, out.String(), "50%")
	require.Contains(t, out.String(), "1.0/2.0 MB")
	require.Equal(t, progressBarWidth/2, strings.Count(out.String(), progressFilledRune))

	_, err = bar.Write(make([]byte, 1<<20))
	require.NoError(t, err)
	require.Contains(t, out.String(), "100%")
}

func TestProgressBar_FinishDrawsFinalStateOnItsOwnLine(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	bar := newProgressBar(&out, 100)
	bar.interval = time.Hour

	_, err := bar.Write(make([]byte, 10))
	require.NoError(t, err)
	_, err = bar.Write(make([]byte, 90))
	require.NoError(t, err)
	require.NotContains(t, out.String(), "100%", "writes inside the redraw interval must not draw")

	bar.Finish()
	require.Contains(t, out.String(), "100%")
	require.True(t, strings.HasSuffix(out.String(), "\n"))
}

func TestProgressBar_UnknownTotalShowsOnlySize(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	bar := newProgressBar(&out, -1)
	bar.interval = 0

	_, err := bar.Write(make([]byte, 3<<19))
	require.NoError(t, err)
	require.Contains(t, out.String(), "1.5 MB")
	require.NotContains(t, out.String(), "%")
	require.NotContains(t, out.String(), progressFilledRune)
}

func TestProgressBar_ExtraBytesDoNotOverflowTheBar(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	bar := newProgressBar(&out, 100)
	bar.interval = 0

	_, err := bar.Write(make([]byte, 150))
	require.NoError(t, err)
	require.Contains(t, out.String(), "100%")
	require.Equal(t, progressBarWidth, strings.Count(out.String(), progressFilledRune))
}

func TestTrackProgress_StaysSilentOffTerminal(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	progress, finish := trackProgress(&out, 100)
	_, err := progress.Write(make([]byte, 100))
	require.NoError(t, err)
	finish()

	require.Empty(t, out.String())
}
