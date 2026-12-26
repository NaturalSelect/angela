package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NaturalSelect/angela/internal/config"
)

func TestLoginCmd_Aliases(t *testing.T) {
	t.Parallel()

	require.Equal(t, "auth", loginCmd.Aliases[0])
}

func TestLoginCmd_ForceFlag(t *testing.T) {
	t.Parallel()

	flag := loginCmd.Flags().Lookup("force")
	require.NotNil(t, flag)
	require.Equal(t, "f", flag.Shorthand)
}

// TestGetLoginContext_CreatesValidContext mirrors the equivalent logout
// test: both build a context.Context via signal.NotifyContext the same way.
func TestGetLoginContext_CreatesValidContext(t *testing.T) {
	ctx := getLoginContext()
	require.NotNil(t, ctx)
	require.NoError(t, ctx.Err())
}

// TestWaitEnter_ReturnsOnNewline proves waitEnter unblocks once a newline
// arrives on stdin, rather than hanging forever.
func TestWaitEnter_ReturnsOnNewline(t *testing.T) {
	swapStdinPipe(t, "\n")
	waitEnter()
}

type fakeConfigWorkspace struct {
	loggedIn  bool
	statusErr error
	guardErr  error
	guardRuns int
	importErr error
	imports   int
}

func (f *fakeConfigWorkspace) LoginCopilotFromDisk(context.Context) (bool, error) {
	f.imports++
	return f.importErr == nil, f.importErr
}

func (f *fakeConfigWorkspace) EnsureOAuthProtection() error {
	f.guardRuns++
	return f.guardErr
}

func (f *fakeConfigWorkspace) CopilotLoginStatus() (bool, error) {
	return f.loggedIn, f.statusErr
}

func (*fakeConfigWorkspace) SetProviderAPIKey(config.Scope, string, any) error {
	panic("unexpected credential write")
}

func TestLoginCopilot_UnavailableBeforeImportOrDeviceLogin(t *testing.T) {
	t.Parallel()

	for _, force := range []bool{false, true} {
		ws := &fakeConfigWorkspace{statusErr: errors.New("Copilot provider is unavailable")}
		require.ErrorIs(t, loginCopilot(ws, force), ws.statusErr)
		require.Zero(t, ws.guardRuns)
		require.Zero(t, ws.imports)
	}
}

func TestLoginCopilot_ProtectionFailureStopsLogin(t *testing.T) {
	t.Parallel()

	for _, force := range []bool{false, true} {
		ws := &fakeConfigWorkspace{guardErr: errors.New("unprotected OAuth store")}
		require.ErrorIs(t, loginCopilot(ws, force), ws.guardErr)
		require.Equal(t, 1, ws.guardRuns)
		require.Zero(t, ws.imports)
	}
}

func TestLoginCopilot_ImportDoesNotWriteTwiceOrFallBack(t *testing.T) {
	for _, err := range []error{nil, errors.New("import failed")} {
		ws := &fakeConfigWorkspace{loggedIn: true, importErr: err}
		require.ErrorIs(t, loginCopilot(ws, true), err)
		require.Equal(t, 1, ws.guardRuns)
		require.Equal(t, 1, ws.imports)
	}
}

func TestLoginCopilot_AlreadyLoggedInSkipsReauth(t *testing.T) {
	getOutput := swapStdoutPipe(t)

	ws := &fakeConfigWorkspace{loggedIn: true}
	err := loginCopilot(ws, false)
	require.NoError(t, err)
	require.Contains(t, getOutput(), "already logged in")
	require.Zero(t, ws.guardRuns)
}
