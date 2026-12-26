package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"charm.land/lipgloss/v2"
	"github.com/pkg/browser"
	"github.com/spf13/cobra"

	"github.com/NaturalSelect/angela/internal/clipboard"
	"github.com/NaturalSelect/angela/internal/config"
	"github.com/NaturalSelect/angela/internal/oauth/copilot"
)

var loginCmd = &cobra.Command{
	Aliases: []string{"auth"},
	Use:     "login [platform]",
	Short:   "Login Angela to a platform",
	Long: `Login Angela to a specified platform.
The platform should be provided as an argument.
Available platforms are: copilot.`,
	Example: `
# Authenticate with GitHub Copilot
angela login copilot

# Force re-authentication even if already logged in
angela login -f copilot
  `,
	ValidArgs: []cobra.Completion{
		"copilot",
		"github",
		"github-copilot",
	},
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ws, cleanup, err := setupWorkspaceWithProgressBar(cmd)
		if err != nil {
			return err
		}
		defer cleanup()

		provider := "copilot"
		if len(args) > 0 {
			provider = args[0]
		}
		force, _ := cmd.Flags().GetBool("force")
		switch provider {
		case "copilot", "github", "github-copilot":
			return loginCopilot(ws.Store(), force)
		default:
			return fmt.Errorf("unknown platform: %s", args[0])
		}
	},
}

func init() {
	loginCmd.Flags().BoolP("force", "f", false, "Force re-authentication even if already logged in")
}

type copilotLoginStore interface {
	CopilotLoginStatus() (bool, error)
	EnsureOAuthProtection() error
	LoginCopilotFromDisk(ctx context.Context) (bool, error)
	SetProviderAPIKey(scope config.Scope, providerID string, apiKey any) error
}

func loginCopilot(ws copilotLoginStore, force bool) error {
	loggedIn, err := ws.CopilotLoginStatus()
	if err != nil {
		return err
	}
	if !force && loggedIn {
		fmt.Println("You are already logged in to GitHub Copilot.")
		fmt.Println("Use --force to re-authenticate.")
		return nil
	}

	if err := ws.EnsureOAuthProtection(); err != nil {
		return err
	}
	loginCtx := getLoginContext()
	imported, err := ws.LoginCopilotFromDisk(loginCtx)
	if err != nil {
		return err
	}
	if !imported {
		if err := ws.EnsureOAuthProtection(); err != nil {
			return err
		}
		fmt.Println("Requesting device code from GitHub...")
		dc, err := copilot.RequestDeviceCode(loginCtx)
		if err != nil {
			return err
		}

		clipboard.WriteText(dc.UserCode)
		fmt.Println()
		fmt.Println("The following code should be on clipboard already:")
		fmt.Println()
		lipgloss.Println(lipgloss.NewStyle().Bold(true).Render(dc.UserCode))
		fmt.Println()
		fmt.Println("Press enter to open this URL and authenticate with GitHub Copilot:")
		fmt.Println()
		lipgloss.Println(lipgloss.NewStyle().Hyperlink(dc.VerificationURI, "id=copilot").Render(dc.VerificationURI))
		fmt.Println()
		waitEnter()
		if err := browser.OpenURL(dc.VerificationURI); err != nil {
			fmt.Println("Could not open the URL. You'll need to manually open the URL in your browser.")
		}

		fmt.Println("Waiting for authorization...")

		token, err := copilot.PollForToken(loginCtx, dc, ws.EnsureOAuthProtection)
		if err == copilot.ErrNotAvailable {
			fmt.Println()
			fmt.Println("GitHub Copilot is unavailable for this account. To signup, go to the following page:")
			fmt.Println()
			lipgloss.Println(lipgloss.NewStyle().Hyperlink(copilot.SignupURL, "id=copilot-signup").Render(copilot.SignupURL))
			fmt.Println()
			fmt.Println("You may be able to request free access if eligible. For more information, see:")
			fmt.Println()
			lipgloss.Println(lipgloss.NewStyle().Hyperlink(copilot.FreeURL, "id=copilot-free").Render(copilot.FreeURL))
		}
		if err != nil {
			return err
		}
		if err := ws.SetProviderAPIKey(config.ScopeGlobal, "copilot", token); err != nil {
			return err
		}
	}

	fmt.Println()
	fmt.Println("You're now authenticated with GitHub Copilot!")
	return nil
}

func getLoginContext() context.Context {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, os.Kill)
	go func() {
		<-ctx.Done()
		cancel()
		os.Exit(1)
	}()
	return ctx
}

func waitEnter() {
	_, _ = fmt.Scanln()
}
