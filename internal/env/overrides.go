package env

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// ErrNotOverridden is returned by [Overrides.Unset] for a variable that
// was never set through the same [Overrides].
var ErrNotOverridden = errors.New("variable was not set at runtime")

// ValidateName reports whether name is usable as an environment variable
// name that a shell can expand as $NAME: a letter or underscore followed
// by letters, digits or underscores.
func ValidateName(name string) error {
	if name == "" {
		return errors.New("name is empty")
	}
	for i, r := range name {
		isLetter := r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		isDigit := r >= '0' && r <= '9'
		if !isLetter && (i == 0 || !isDigit) {
			return fmt.Errorf("name %q must start with a letter or underscore and contain only letters, digits and underscores", name)
		}
	}
	return nil
}

// Overrides sets environment variables on the running process, which the
// commands it spawns inherit, and remembers what each one replaced so it
// can be put back. Nothing is persisted: the changes last as long as the
// process does. The zero value is ready to use.
type Overrides struct {
	// NOTE: A failed worker update must leave the local override intact.
	BeforeChange func(name, value string, present bool) error

	mu    sync.Mutex
	saved map[string]override
}

type override struct {
	value    string
	previous string
	wasSet   bool
}

func (o *Overrides) savedName(name string) string {
	if runtime.GOOS == "windows" {
		for saved := range o.saved {
			if strings.EqualFold(saved, name) {
				return saved
			}
		}
	}
	return name
}

// NOTE: A config reload can overwrite process values after the user sets them.
func (o *Overrides) Snapshot(base []string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()

	env := make([]string, len(base), len(base)+len(o.saved))
	copy(env, base)
	for name, entry := range o.saved {
		env = append(env, name+"="+entry.value)
	}
	return env
}

// Set sets name to value in the process environment. Overriding a name
// again keeps the value it had before the first override.
func (o *Overrides) Set(name, value string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if strings.ContainsRune(value, 0) {
		return errors.New("value contains a NUL byte")
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	name = o.savedName(name)
	entry, ok := o.saved[name]
	if !ok {
		entry.previous, entry.wasSet = os.LookupEnv(name)
	}
	if err := o.apply(name, value, true); err != nil {
		return err
	}
	if o.saved == nil {
		o.saved = make(map[string]override)
	}
	entry.value = value
	o.saved[name] = entry
	return nil
}

// Unset restores name to what it held before it was first overridden, or
// removes it if it did not exist. A name that was never overridden is left
// alone and reported as [ErrNotOverridden].
func (o *Overrides) Unset(name string) error {
	o.mu.Lock()
	defer o.mu.Unlock()

	name = o.savedName(name)
	entry, ok := o.saved[name]
	if !ok {
		return fmt.Errorf("%s: %w", name, ErrNotOverridden)
	}
	if err := o.apply(name, entry.previous, entry.wasSet); err != nil {
		return err
	}
	delete(o.saved, name)
	return nil
}

func (o *Overrides) apply(name, value string, present bool) error {
	if o.BeforeChange != nil {
		if err := o.BeforeChange(name, value, present); err != nil {
			return err
		}
	}
	if !present {
		return os.Unsetenv(name)
	}
	return os.Setenv(name, value)
}

// Names returns the overridden variable names in alphabetical order.
func (o *Overrides) Names() []string {
	o.mu.Lock()
	defer o.mu.Unlock()

	names := make([]string, 0, len(o.saved))
	for name := range o.saved {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
