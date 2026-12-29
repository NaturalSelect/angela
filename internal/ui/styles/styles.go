// Package styles define styling and theming for the project.
package styles

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/bubbles/v2/filepicker"
	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	"charm.land/glamour/v2/ansi"
	"charm.land/lipgloss/v2"
	"github.com/NaturalSelect/angela/internal/ui/diffview"
	"github.com/alecthomas/chroma/v2"
	uv "github.com/charmbracelet/ultraviolet"
)

const (
	CheckIcon   string = "✓"
	SpinnerIcon string = "⠋"
	LoadingIcon string = "⟳"
	ModelIcon   string = "◇"

	// HelpSeparator divides hints on a help row. A rule reads as chrome; a
	// bullet reads as prose. Shared so the main help row and every dialog
	// footer agree.
	HelpSeparator string = " │ "

	ArrowRightIcon string = "→"

	ToolPending string = "●"
	ToolSuccess string = "✓"
	ToolError   string = "×"

	// Tool kind icons. The glyph says what kind of work a call does; its
	// color says how the call ended. Status alone left every row looking
	// the same, so a screenful of tool calls could not be skimmed.
	ToolIconShell   string = "$"
	ToolIconWrite   string = "←"
	ToolIconRead    string = "→"
	ToolIconSearch  string = "✱"
	ToolIconFetch   string = "%"
	ToolIconWeb     string = "◈"
	ToolIconAgent   string = "◆"
	ToolIconTodo    string = "≡"
	ToolIconLSP     string = "▪"
	ToolIconMCP     string = "▸"
	ToolIconGeneric string = "●"

	RadioOn  string = "◉"
	RadioOff string = "○"

	SectionSeparator string = "─"

	FoldClosedIcon string = "▸"
	FoldOpenIcon   string = "▾"

	TodoCompletedIcon  string = "✓"
	TodoPendingIcon    string = "•"
	TodoInProgressIcon string = "→"

	ImageIcon  string = "■"
	AudioIcon  string = "♪"
	VideoIcon  string = "▷"
	TextIcon   string = "≡"
	SkillIcon  string = "▲"
	RemoveIcon string = "✕"

	ScrollbarThumb string = "▊"
	ScrollbarTrack string = "▏"

	LSPErrorIcon   string = "E"
	LSPWarningIcon string = "W"
	LSPInfoIcon    string = "I"
	LSPHintIcon    string = "H"

	VSCodeIcon string = "◧"
)

const (
	defaultMargin     = 2
	defaultListIndent = 2
)

type Styles struct {
	// ANSI holds the 16 standard ANSI colors (0-7 normal, 8-15 bright)
	// used to remap legible colors onto raw terminal output, such as the
	// output of bang-mode shell commands. Terminal programs emit the
	// basic 16-color SGR codes (red, green, blue, …) and leave the actual
	// colors up to the terminal; without this palette they fall through
	// to the user's terminal defaults, which are often illegible on
	// Angela's background. Defining them here keeps output readable and
	// on-brand regardless of terminal configuration.
	ANSI [16]color.Color

	// Header
	Header struct { // Style for context percentage // Style for keystroke hints (e.g., "ctrl+d") // Style for keystroke action text (e.g., "open", "close")
		WorkingDir        lipgloss.Style // Style for current working directory
		Separator         lipgloss.Style // Style for separator dots (•)
		Wrapper           lipgloss.Style // Outer container for the entire header row
		Band              lipgloss.Style // Background fill for the entire header row
		SessionTitle      lipgloss.Style
		Sharing           lipgloss.Style
		Breadcrumb        lipgloss.Style // Ancestor levels and separators in the session trail
		LogoGradCanvas    lipgloss.Style // Canvas for the compact "angela" gradient
		LogoGradFromColor color.Color    // "angela" wordmark gradient start
		LogoGradToColor   color.Color    // "angela" wordmark gradient end
	}

	CompactDetails struct {
		View    lipgloss.Style
		Version lipgloss.Style
		Title   lipgloss.Style
	}

	// Tool calls
	ToolCallSuccess lipgloss.Style

	// Text selection
	TextSelection lipgloss.Style

	// Markdown & Chroma
	Markdown      ansi.StyleConfig
	QuietMarkdown ansi.StyleConfig

	// Inputs
	TextInput textinput.Styles

	// Help
	Help help.Styles

	// Diff
	Diff diffview.Style

	// FilePicker
	FilePicker filepicker.Styles

	// Buttons
	Button struct {
		Focused  lipgloss.Style
		Blurred  lipgloss.Style
		Hovered  lipgloss.Style
		Negative lipgloss.Style // Selected negative/destructive action.
	}

	// Editor
	Editor struct {
		Textarea textarea.Styles

		// Mode colors. They tint the box border and the prompt marker, so
		// the input's state stays legible without a separate accent rail.
		Rail                lipgloss.Style
		RailBang            lipgloss.Style
		RailYolo            lipgloss.Style
		RailYoloSandbox     lipgloss.Style // Yolo rail while a sandbox is active: reads as less dangerous.
		RailAutoAcceptEdits lipgloss.Style

		// Border is the box drawn around the textarea.
		Border        lipgloss.Style
		BorderFocused lipgloss.Style

		// Prompt marker ("> ") on the first editor line.
		PromptMarkerFocused lipgloss.Style
		PromptMarkerBlurred lipgloss.Style

		// Caption is the one-line run context. BottomLabel is the style it
		// is drawn with when inset into the bottom border: its background
		// masks the border glyphs so the label sits in a notch.
		Caption     lipgloss.Style
		BottomLabel lipgloss.Style

		// Question mode prompt (" ? " icon).
		PromptQuestionIconFocused lipgloss.Style
		PromptQuestionIconBlurred lipgloss.Style

		// Question choice styling.
		QuestionSelected   lipgloss.Style // Active choice text (Dolly).
		QuestionUnselected lipgloss.Style // Inactive header text (Sash).
		QuestionBody       lipgloss.Style // Description/body text.
		QuestionConfirm    lipgloss.Style // Confirm tab title (primary).
		QuestionNote       lipgloss.Style // Saved note text (dimmer than body).
		QuestionCursorBar  lipgloss.Style // Active cursor indicator bar.
		QuestionRadioOn    lipgloss.Style // Selected single-choice radio.
		QuestionRadioOff   lipgloss.Style // Unselected single-choice radio.
		QuestionCheckOn    lipgloss.Style // Checked multi-choice indicator.
		QuestionCheckOff   lipgloss.Style // Unchecked multi-choice indicator.
	}

	// Radio
	Radio struct {
		On    lipgloss.Style
		Off   lipgloss.Style
		Label lipgloss.Style // Text next to a radio button
	}

	// Tabs for batch question forms. Uses uv types for direct
	// screen rendering without lipgloss.
	Tab struct {
		ActiveBorder          uv.Border
		InactiveBorder        uv.Border
		ActiveBorderBlurred   uv.Border
		InactiveBorderBlurred uv.Border
		ActiveStyle           uv.Style
		InactiveStyle         uv.Style
	}

	// Background
	Background color.Color

	// Logo
	Logo struct {
		TitleColorA        color.Color
		TitleColorB        color.Color
		VersionColor       color.Color
		GradCanvas         lipgloss.Style // Blank canvas for gradient painting
		SmallGradFromColor color.Color    // Single-line wordmark gradient start
		SmallGradToColor   color.Color    // Single-line wordmark gradient end
	}

	// Turn status: the single authoritative runtime line under the editor.
	TurnStatus struct {
		Spinner   lipgloss.Style // Busy spinner
		Activity  lipgloss.Style // Current activity, e.g. "Edit main.go"
		Field     lipgloss.Style // Metric fields (elapsed, tokens, cost, todos)
		Separator lipgloss.Style // " · " between fields
		HintKey   lipgloss.Style // Right-hand hint key, e.g. "esc"
		HintDesc  lipgloss.Style // Right-hand hint description
		Idle      lipgloss.Style // Idle-state text
	}

	// Working indicator gradient (spinners/shimmers on assistant "thinking",
	// tool-call pending, CLI generating, startup).
	WorkingGradFromColor color.Color
	WorkingGradToColor   color.Color
	WorkingLabelColor    color.Color // Label text color next to the indicator
	WorkingTimerColor    color.Color // Elapsed timer suffix color

	// Section Title
	Section struct {
		Title lipgloss.Style
		Line  lipgloss.Style
	}

	// Initialize
	Initialize struct {
		Header  lipgloss.Style
		Content lipgloss.Style
		Accent  lipgloss.Style
	}

	// LSP
	LSP struct {
		ErrorDiagnostic   lipgloss.Style
		WarningDiagnostic lipgloss.Style
		HintDiagnostic    lipgloss.Style
		InfoDiagnostic    lipgloss.Style
	}

	// WorkingDirText styles a working-directory path (see common.PrettyPath).
	WorkingDirText lipgloss.Style

	// Landing
	Landing struct {
		Hint      lipgloss.Style // One-line entry hint under the wordmark
		MenuLabel lipgloss.Style // Landing menu entry label
		MenuKey   lipgloss.Style // Landing menu entry shortcut
	}

	// ModelInfo (model name, provider, reasoning, token/cost summary)
	ModelInfo struct {
		Icon                 lipgloss.Style // Model icon (◇)
		Name                 lipgloss.Style // Model name text
		Provider             lipgloss.Style // "via <provider>" text
		ProviderFallback     lipgloss.Style // Provider on its own second line
		Reasoning            lipgloss.Style // Reasoning effort text
		TokenCount           lipgloss.Style // "(42K)" token count
		TokenPercentage      lipgloss.Style // "42%" percent of context window
		EstimatedUsagePrefix lipgloss.Style // "~" prefix for estimated usage
		Cost                 lipgloss.Style // "$0.42" cost readout
	}

	// Resource styles the LSP/MCP/skills sidebar lists: their heading,
	// each row's status icon, name, status text, and truncation hints.
	Resource struct {
		Heading         lipgloss.Style // Section header ("LSPs", "MCPs", "Skills")
		Name            lipgloss.Style // Resource name (e.g. "gopls")
		StatusText      lipgloss.Style // Row status description (e.g. "starting...")
		OfflineIcon     lipgloss.Style // Offline/unstarted/stopped status icon
		DisabledIcon    lipgloss.Style // Disabled status icon
		BusyIcon        lipgloss.Style // Busy/starting status icon
		ErrorIcon       lipgloss.Style // Error status icon
		OnlineIcon      lipgloss.Style // Online/ready status icon
		NeedsAuthIcon   lipgloss.Style // Needs authentication status icon
		AdditionalText  lipgloss.Style // "None" and "…and N more" text
		CapabilityCount lipgloss.Style // "N tools" / "N prompts" / "N resources"
		RowTitleBase    lipgloss.Style // Base style applied over row titles in common.Status
		RowDescBase     lipgloss.Style // Base style applied over row descriptions in common.Status
		DefaultTitleFg  color.Color    // Default title color when opt is zero
		DefaultDescFg   color.Color    // Default description color when opt is zero
	}

	// Files
	Files struct {
		Path           lipgloss.Style
		Additions      lipgloss.Style
		Deletions      lipgloss.Style
		SectionTitle   lipgloss.Style // "Modified Files" heading
		EmptyMessage   lipgloss.Style // "None" placeholder when no files
		TruncationHint lipgloss.Style // "…and N more" message
	}

	// Chat
	// Messages - chat message item styles
	Messages struct {
		// The user message band: a filled surface, not a text prefix.
		// Text drawn onto it must carry no background of its own.
		UserBand          lipgloss.Style
		UserBandPrompt    lipgloss.Style
		UserBandTimestamp lipgloss.Style
		AssistantBlurred  lipgloss.Style
		AssistantFocused  lipgloss.Style
		NoContent         lipgloss.Style
		Thinking          lipgloss.Style
		ErrorTag          lipgloss.Style
		ErrorTitle        lipgloss.Style
		ErrorDetails      lipgloss.Style
		ToolCallFocused   lipgloss.Style
		ToolCallCompact   lipgloss.Style
		ToolCallBlurred   lipgloss.Style

		// Shell (bang mode) item styles.
		ShellBarFocused    lipgloss.Style // Left vertical bar when focused.
		ShellBarBlurred    lipgloss.Style // Left vertical bar when blurred.
		ShellPrompt        lipgloss.Style // "$" prompt symbol (focused).
		ShellPromptBlurred lipgloss.Style // "$" prompt symbol (blurred).
		ShellCommand       lipgloss.Style // Command text (syntax-highlighted).
		ShellOutput        lipgloss.Style // Plain output text.
		ShellExitCode      lipgloss.Style // Non-zero exit code indicator.
		ShellTruncation    lipgloss.Style // "N more lines" hint.
		SectionHeader      lipgloss.Style

		// Thinking section styles
		ThinkingBox            lipgloss.Style // Background for thinking content
		ThinkingTruncationHint lipgloss.Style // "+ (N lines hidden)" / "- (N earlier lines hidden)" hint
		ThinkingFooterTitle    lipgloss.Style // "Thought for" text
		ThinkingFooterDuration lipgloss.Style // Duration value
		AssistantInfoIcon      lipgloss.Style
		AssistantInfoModel     lipgloss.Style
		AssistantInfoProvider  lipgloss.Style
		AssistantInfoDuration  lipgloss.Style
		AssistantCanceled      lipgloss.Style // Italic "Canceled" footer

		// Code box styles. The frame and the language carry no background,
		// so they sit on the surface; the Copy labels are filled like buttons.
		CodeBoxBorder   lipgloss.Style // Rounded frame around a fenced code block
		CodeBoxLanguage lipgloss.Style // Language name inset into the top border
		CodeBoxCopy     lipgloss.Style // "Copy N" button inset into the top border
		CodeBoxCopied   lipgloss.Style // The same button right after a copy

		// Summary (conversation compaction) item styles.
		SummaryText           lipgloss.Style // Header line text and progress stats
		SummaryProgressFilled lipgloss.Style // Filled cells of the compaction progress bar
		SummaryProgressEmpty  lipgloss.Style // Empty cells of the compaction progress bar
		SummaryResumeRequest  lipgloss.Style // The user's own request under a folded resume prompt
		// Queued prompt styles.
		QueuedMarker lipgloss.Style // "queued" tag on a waiting prompt
		QueuedText   lipgloss.Style // The waiting prompt's own text
	}

	// Tool - styles for tool call rendering
	Tool struct {
		// Icon styles with tool status. The four colors are the only
		// signal a skimming reader gets from a screenful of calls, so
		// they stay far apart: running is blue, done green, failed or
		// abandoned red, and blocked on the user yellow.
		IconPending            lipgloss.Style // Running
		IconAwaitingPermission lipgloss.Style // Blocked on an approval
		IconSuccess            lipgloss.Style
		IconError              lipgloss.Style
		IconCancelled          lipgloss.Style

		// Tool name styles
		NameNormal lipgloss.Style // Top-level tool name
		NameNested lipgloss.Style // Nested child tool name (inside Agent)

		// Parameter list styles
		ParamMain lipgloss.Style
		ParamKey  lipgloss.Style

		// Content rendering styles
		ContentLine           lipgloss.Style // Individual content line, no background
		ContentAccent         lipgloss.Style // Left accent bar marking a plain content line
		ContentTruncation     lipgloss.Style // Truncation message "… (N lines)"
		ContentCodeLine       lipgloss.Style // Code line with background and width
		ContentCodeTruncation lipgloss.Style // Code truncation message with bgBase
		ContentCodeBg         color.Color    // Background color for syntax highlighting
		Body                  lipgloss.Style // Body content padding (PaddingLeft(2))

		// Deprecated - kept for backward compatibility
		ContentBg         lipgloss.Style // Content background
		ContentText       lipgloss.Style // Content text
		ContentLineNumber lipgloss.Style // Line numbers in code

		// State message styles
		StateWaiting   lipgloss.Style // "Waiting for tool response..."
		StateCancelled lipgloss.Style // "Canceled."

		// Error styles
		ErrorTag     lipgloss.Style // ERROR tag
		ErrorMessage lipgloss.Style // Error message text

		// Warning styles (used for permission denied)
		WarnTag     lipgloss.Style // WARN tag
		WarnMessage lipgloss.Style // Warning message text

		// Diff styles
		DiffTruncation lipgloss.Style // Diff truncation message with padding

		// Multi-edit note styles
		NoteTag     lipgloss.Style // NOTE tag (yellow background)
		NoteMessage lipgloss.Style // Note message text

		// Job header styles (for bash jobs)
		JobIconPending lipgloss.Style // Pending job icon (green dark)
		JobIconError   lipgloss.Style // Error job icon (red dark)
		JobIconSuccess lipgloss.Style // Success job icon (green)
		JobToolName    lipgloss.Style // Job tool name "Bash" (blue)
		JobAction      lipgloss.Style // Action text (Start, Output, Kill)
		JobPID         lipgloss.Style // PID text
		JobDescription lipgloss.Style // Description text

		// Agent task styles
		AgentTaskTag lipgloss.Style // Agent task tag (blue background, bold)
		AgentPrompt  lipgloss.Style // Agent prompt text

		// Todo styles
		TodoRatio          lipgloss.Style // Todo ratio (e.g., "2/5")
		TodoCompletedIcon  lipgloss.Style // Completed todo icon
		TodoInProgressIcon lipgloss.Style // In-progress todo icon
		TodoPendingIcon    lipgloss.Style // Pending todo icon
		TodoStatusNote     lipgloss.Style // " · completed N" / " · starting task" trailing note
		TodoItem           lipgloss.Style // Default body text for todo list items

		// MCP tools
		MCPName     lipgloss.Style // The mcp name
		MCPToolName lipgloss.Style // The mcp tool name
		MCPArrow    lipgloss.Style // The mcp arrow icon

		// Images and external resources
		ResourceLoadedText      lipgloss.Style
		ResourceLoadedIndicator lipgloss.Style
		ResourceName            lipgloss.Style
		ResourceSize            lipgloss.Style
		MediaType               lipgloss.Style

		// Hooks
		HookLabel        lipgloss.Style // "Hook" label
		HookName         lipgloss.Style // Hook command name
		HookMatcher      lipgloss.Style // Matcher regex pattern
		HookArrow        lipgloss.Style // Arrow indicator
		HookDetail       lipgloss.Style // Decision detail text
		HookOK           lipgloss.Style // "OK" status
		HookDenied       lipgloss.Style // "Denied" status
		HookDeniedLabel  lipgloss.Style // "Hook" label when denied
		HookDeniedReason lipgloss.Style // Denied reason text
		HookRewrote      lipgloss.Style // "Rewrote Input" indicator

		// Action verb colors for tool-call headers.
		ActionCreate  lipgloss.Style // Constructive actions (e.g. "Add", "Create")
		ActionDestroy lipgloss.Style // Destructive actions (e.g. "Remove", "Delete")

		// Tool result helpers.
		ResultEmpty      lipgloss.Style // "No results" placeholder
		ResultTruncation lipgloss.Style // "… and N more" truncation line
		ResultItemName   lipgloss.Style // Item name (left column in result lists)
		ResultItemDesc   lipgloss.Style // Item description (right column)
	}

	// Dialog styles
	Dialog struct {
		Title              lipgloss.Style
		TitleText          lipgloss.Style
		TitleError         lipgloss.Style
		TitleAccent        lipgloss.Style
		TitleLineBase      lipgloss.Style // Base for the gradient ╱╱╱ next to dialog titles
		TitleGradFromColor color.Color    // Default dialog title ╱╱╱ gradient start
		TitleGradToColor   color.Color    // Default dialog title ╱╱╱ gradient end
		// View is the main content area style.
		View          lipgloss.Style
		PrimaryText   lipgloss.Style
		SecondaryText lipgloss.Style
		// WarningText marks something a dialog wants read as a risk. It
		// carries no padding, so callers place it inline.
		WarningText lipgloss.Style
		// HelpView is the line that contains the help.
		HelpView lipgloss.Style
		Help     struct {
			Ellipsis       lipgloss.Style
			ShortKey       lipgloss.Style
			ShortDesc      lipgloss.Style
			ShortSeparator lipgloss.Style
			FullKey        lipgloss.Style
			FullDesc       lipgloss.Style
			FullSeparator  lipgloss.Style
		}

		NormalItem   lipgloss.Style
		SelectedItem lipgloss.Style
		InputPrompt  lipgloss.Style

		List lipgloss.Style

		Spinner lipgloss.Style

		// ContentPanel is used for content blocks with subtle background.
		ContentPanel lipgloss.Style

		// Scrollbar styles for scrollable content.
		ScrollbarThumb lipgloss.Style
		ScrollbarTrack lipgloss.Style

		// Arguments
		Arguments struct {
			Content                  lipgloss.Style
			Description              lipgloss.Style
			InputLabelBlurred        lipgloss.Style
			InputLabelFocused        lipgloss.Style
			InputRequiredMarkBlurred lipgloss.Style
			InputRequiredMarkFocused lipgloss.Style
		}

		// ListItem styles the info-text rendered alongside list items (commands,
		// models, reasoning options). Sessions have their own overrides below.
		ListItem struct {
			InfoBlurred lipgloss.Style
			InfoFocused lipgloss.Style
		}

		Models struct {
			ConfiguredText lipgloss.Style // "Configured" badge shown on the ModelGroup header
		}

		// Variants styles the stackable variant picker. Row pieces are
		// rendered one by one, so each style here carries no padding and
		// takes its background from the row it sits on.
		Variants struct {
			Badge      lipgloss.Style // Ordinal of a staged variant, or the selected baseline radio
			BadgeOff   lipgloss.Style // Marker of an unstaged variant, or the unselected baseline radio
			Effect     lipgloss.Style // What a variant sets, on a row that is not focused
			Overridden lipgloss.Style // A setting a later variant overrides
			Result     lipgloss.Style // The combined result line below the list
		}

		Permissions struct {
			KeyText   lipgloss.Style // Left key cell of a key/value row
			ValueText lipgloss.Style // Right value cell of a key/value row
			ParamsBg  color.Color    // Background color behind highlighted JSON parameters
		}

		Quit struct {
			Content lipgloss.Style // Wrapper for the quit dialog's inner content
			Hint    lipgloss.Style // Style for quit hint
			Frame   lipgloss.Style // Outer rounded border framing the quit dialog
		}

		APIKey struct {
			Spinner lipgloss.Style // Loading spinner while validating the key
		}

		OAuth struct {
			Spinner      lipgloss.Style // Loading spinner
			Instructions lipgloss.Style // Emphasized instruction text
			UserCode     lipgloss.Style // Prominent user code display
			Success      lipgloss.Style // Positive status text (e.g. "Authentication successful!")
			Link         lipgloss.Style // Underlined verification URL
			Enter        lipgloss.Style // "enter" keyword highlight in instructions
			ErrorText    lipgloss.Style // Error message when authentication fails
			StatusText   lipgloss.Style // Narrative status text ("Initializing...", "Verifying...", etc.)
			UserCodeBg   color.Color    // Background color of the centered user-code box
		}

		ImagePreview lipgloss.Style

		Sessions struct {
			// styles for when we are in delete mode
			DeletingView                   lipgloss.Style
			DeletingItemFocused            lipgloss.Style
			DeletingItemBlurred            lipgloss.Style
			DeletingTitle                  lipgloss.Style
			DeletingMessage                lipgloss.Style
			DeletingTitleGradientFromColor color.Color
			DeletingTitleGradientToColor   color.Color

			// styles for when we are in update mode
			RenamingView                   lipgloss.Style
			RenamingingItemFocused         lipgloss.Style
			RenamingItemBlurred            lipgloss.Style
			RenamingingTitle               lipgloss.Style
			RenamingingMessage             lipgloss.Style
			RenamingTitleGradientFromColor color.Color
			RenamingTitleGradientToColor   color.Color
			RenamingPlaceholder            lipgloss.Style

			InfoBlurred lipgloss.Style // Timestamp text on unfocused session items
			InfoFocused lipgloss.Style // Timestamp text on the focused session item
		}
	}

	// Status bar and help
	Status struct {
		Help lipgloss.Style

		ErrorIndicator   lipgloss.Style
		WarnIndicator    lipgloss.Style
		InfoIndicator    lipgloss.Style
		UpdateIndicator  lipgloss.Style
		SuccessIndicator lipgloss.Style

		ErrorMessage   lipgloss.Style
		WarnMessage    lipgloss.Style
		InfoMessage    lipgloss.Style
		UpdateMessage  lipgloss.Style
		SuccessMessage lipgloss.Style
	}

	// Completions popup styles
	Completions struct {
		Normal  lipgloss.Style
		Focused lipgloss.Style
		Match   lipgloss.Style
	}

	// Attachments styles
	Attachments struct {
		Normal   lipgloss.Style
		Image    lipgloss.Style
		Text     lipgloss.Style
		Skill    lipgloss.Style
		Remove   lipgloss.Style
		Deleting lipgloss.Style
	}
}

// ChromaTheme converts the current markdown chroma styles to a chroma
// StyleEntries map.
func (s *Styles) ChromaTheme() chroma.StyleEntries {
	rules := s.Markdown.CodeBlock

	return chroma.StyleEntries{
		chroma.Text:                chromaStyle(rules.Chroma.Text),
		chroma.Error:               chromaStyle(rules.Chroma.Error),
		chroma.Comment:             chromaStyle(rules.Chroma.Comment),
		chroma.CommentPreproc:      chromaStyle(rules.Chroma.CommentPreproc),
		chroma.Keyword:             chromaStyle(rules.Chroma.Keyword),
		chroma.KeywordReserved:     chromaStyle(rules.Chroma.KeywordReserved),
		chroma.KeywordNamespace:    chromaStyle(rules.Chroma.KeywordNamespace),
		chroma.KeywordType:         chromaStyle(rules.Chroma.KeywordType),
		chroma.Operator:            chromaStyle(rules.Chroma.Operator),
		chroma.Punctuation:         chromaStyle(rules.Chroma.Punctuation),
		chroma.Name:                chromaStyle(rules.Chroma.Name),
		chroma.NameBuiltin:         chromaStyle(rules.Chroma.NameBuiltin),
		chroma.NameTag:             chromaStyle(rules.Chroma.NameTag),
		chroma.NameAttribute:       chromaStyle(rules.Chroma.NameAttribute),
		chroma.NameClass:           chromaStyle(rules.Chroma.NameClass),
		chroma.NameConstant:        chromaStyle(rules.Chroma.NameConstant),
		chroma.NameDecorator:       chromaStyle(rules.Chroma.NameDecorator),
		chroma.NameException:       chromaStyle(rules.Chroma.NameException),
		chroma.NameFunction:        chromaStyle(rules.Chroma.NameFunction),
		chroma.NameOther:           chromaStyle(rules.Chroma.NameOther),
		chroma.Literal:             chromaStyle(rules.Chroma.Literal),
		chroma.LiteralNumber:       chromaStyle(rules.Chroma.LiteralNumber),
		chroma.LiteralDate:         chromaStyle(rules.Chroma.LiteralDate),
		chroma.LiteralString:       chromaStyle(rules.Chroma.LiteralString),
		chroma.LiteralStringEscape: chromaStyle(rules.Chroma.LiteralStringEscape),
		chroma.GenericDeleted:      chromaStyle(rules.Chroma.GenericDeleted),
		chroma.GenericEmph:         chromaStyle(rules.Chroma.GenericEmph),
		chroma.GenericInserted:     chromaStyle(rules.Chroma.GenericInserted),
		chroma.GenericStrong:       chromaStyle(rules.Chroma.GenericStrong),
		chroma.GenericSubheading:   chromaStyle(rules.Chroma.GenericSubheading),
		chroma.Background:          chromaStyle(rules.Chroma.Background),
	}
}

// DialogHelpStyles returns the styles for dialog help.
func (s *Styles) DialogHelpStyles() help.Styles {
	return help.Styles(s.Dialog.Help)
}

// hex returns a pointer to the "#rrggbb" representation of c. It's used to
// satisfy glamour's string-pointer API when configuring markdown colors
// from the theme palette.
func hex(c color.Color) *string {
	r, g, b, _ := c.RGBA()
	s := fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
	return &s
}

func chromaStyle(style ansi.StylePrimitive) string {
	var s strings.Builder

	if style.Color != nil {
		s.WriteString(*style.Color)
	}
	if style.BackgroundColor != nil {
		if s.Len() > 0 {
			s.WriteString(" ")
		}
		s.WriteString("bg:")
		s.WriteString(*style.BackgroundColor)
	}
	if style.Italic != nil && *style.Italic {
		if s.Len() > 0 {
			s.WriteString(" ")
		}
		s.WriteString("italic")
	}
	if style.Bold != nil && *style.Bold {
		if s.Len() > 0 {
			s.WriteString(" ")
		}
		s.WriteString("bold")
	}
	if style.Underline != nil && *style.Underline {
		if s.Len() > 0 {
			s.WriteString(" ")
		}
		s.WriteString("underline")
	}

	return s.String()
}
