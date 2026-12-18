package config

import (
	"bytes"
	"log/slog"
	"sync"
	"testing"

	"github.com/NaturalSelect/angela/internal/csync"
	"github.com/stretchr/testify/require"
)

// safeBuffer is the sink captureWarnings installs. slog guards its own
// writer with an internal mutex, so concurrent log calls are already
// serialized against each other — but the test reads the captured text
// while parallel tests elsewhere in the package are still logging
// through the same global handler, and that read needs the same lock.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureWarnings redirects warning-level logging into a buffer for the
// duration of the test. slog.Default is process-global, so a parallel
// test's warnings can land here too; assertions must look for what they
// expect rather than assume the buffer holds only their own output.
func captureWarnings(t *testing.T) *safeBuffer {
	t.Helper()

	buf := &safeBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// TestUnreadModelConfigsAreReported pins that a model config nothing
// resolves gets called out. Only main and chore are read implicitly, so
// a leftover or misspelled key parses fine and is then ignored in
// silence — the user sees their settings having no effect with nothing
// pointing at why.
func TestUnreadModelConfigsAreReported(t *testing.T) {
	t.Run("a name no agent references is reported", func(t *testing.T) {
		buf := captureWarnings(t)

		cfg := &Config{
			Options: &Options{},
			Slots: map[SlotName]SlotDefinition{
				SlotMain: {Provider: "mock", Model: "big"},
				"large":  {Provider: "mock", Model: "leftover"},
			},
			Providers: csync.NewMap[string, ProviderConfig](),
		}
		cfg.SetupAgents()

		require.Contains(t, buf.String(), "never used")
		require.Contains(t, buf.String(), "large")
	})

	t.Run("main and chore are never reported", func(t *testing.T) {
		buf := captureWarnings(t)

		cfg := &Config{
			Options: &Options{},
			Slots: map[SlotName]SlotDefinition{
				SlotMain:  {Provider: "mock", Model: "big"},
				SlotChore: {Provider: "mock", Model: "small"},
			},
			Providers: csync.NewMap[string, ProviderConfig](),
		}
		cfg.SetupAgents()

		require.NotContains(t, buf.String(), "never used")
	})

	t.Run("aliases used by an agent or a seed count transitively", func(t *testing.T) {
		buf := captureWarnings(t)
		cfg := &Config{
			Slots: map[SlotName]SlotDefinition{
				SlotMain: {Alias: "large"},
				"large":  {Provider: "mock", Model: "big"},
				"shared": {Alias: "fast"},
				"fast":   {Alias: "small"},
				"small":  {Provider: "mock", Model: "quick"},
				"unused": {Alias: "large"},
			},
			Agents: map[string]Agent{"scout": {Slot: "shared"}},
		}
		warnUnreadModelConfigs(cfg)
		require.Contains(t, buf.String(), `"model":"unused"`)
		for _, name := range []string{"large", "shared", "fast", "small"} {
			require.NotContains(t, buf.String(), `"model":"`+name+`"`)
		}
	})

	t.Run("a name an agent references is not reported", func(t *testing.T) {
		buf := captureWarnings(t)

		cfg := &Config{
			Options: &Options{},
			Slots: map[SlotName]SlotDefinition{
				SlotMain: {Provider: "mock", Model: "big"},
				"fast":   {Provider: "mock", Model: "quick"},
			},
			AgentConfigs: map[string]Agent{
				"researcher": {ID: "researcher", Slot: "fast"},
			},
			Providers: csync.NewMap[string, ProviderConfig](),
		}
		cfg.SetupAgents()

		require.NotContains(t, buf.String(), "never used")
	})
}

// TestInheritedSlotNameIsReservedNotUnread pins two things about the
// "inherited" sentinel: an agent set to it references no real slot,
// so it must not count as "using" one it happens to share a name
// with; and a model config actually named "inherited" is called out
// as reserved rather than silently ignored or double-reported as
// unread on top of that.
func TestInheritedSlotNameIsReservedNotUnread(t *testing.T) {
	t.Run("an agent set to inherited references no slot", func(t *testing.T) {
		buf := captureWarnings(t)

		cfg := &Config{
			Options: &Options{},
			Slots: map[SlotName]SlotDefinition{
				SlotMain: {Provider: "mock", Model: "big"},
				"fast":   {Provider: "mock", Model: "quick"},
			},
			AgentConfigs: map[string]Agent{
				"researcher": {ID: "researcher", Slot: SlotInherited},
			},
			Providers: csync.NewMap[string, ProviderConfig](),
		}
		cfg.SetupAgents()

		require.Contains(t, buf.String(), "never used")
		require.Contains(t, buf.String(), "fast",
			"an inherited agent must not count as referencing the unrelated \"fast\" slot")
	})

	t.Run("a model config literally named inherited is reported as reserved", func(t *testing.T) {
		buf := captureWarnings(t)

		cfg := &Config{
			Options: &Options{},
			Slots: map[SlotName]SlotDefinition{
				SlotMain:      {Provider: "mock", Model: "big"},
				SlotInherited: {Provider: "mock", Model: "leftover"},
			},
			Providers: csync.NewMap[string, ProviderConfig](),
		}
		cfg.SetupAgents()

		require.Contains(t, buf.String(), "reserved")
		require.NotContains(t, buf.String(), "never used",
			"the reserved-name warning must not be followed by a second, redundant unread warning")
	})
}
