package config

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-git/v5/plumbing/format/gitignore"

	"github.com/NaturalSelect/angela/internal/fsext"
	"github.com/NaturalSelect/angela/internal/sandbox"
)

const maxGlobalGitignoreSize = 1 << 20

var globalGitignoreRules = []string{
	"/.angela.json", "/.oauth.json", "/recent_models.json", "/projects.json", "/locks/",
	"/angela.json.lock", "/angela.json.*.tmp",
	"/.angela.json.lock", "/.angela.json.*.tmp",
	"/.oauth.json.lock", "/.oauth.json.*.tmp",
	"/recent_models.json.lock", "/recent_models.json.*.tmp",
	"/.gitignore.lock", "/.gitignore.*.tmp",
}

// NOTE: Existing rules belong to the user, even when the file is empty.
func (s *ConfigStore) EnsureOAuthProtection() error {
	dir := filepath.Dir(s.globalDataPath)
	if s.execution != nil {
		release, err := s.execution.Admit()
		if err != nil {
			return err
		}
		defer release()
		if err := sandbox.CheckStatePath(dir); err != nil {
			return err
		}
	}
	// NOTE: The host only publishes fixed rules. Git checks stay confined.
	if dir == "." {
		return fmt.Errorf("cannot protect OAuth credentials: set a global configuration directory")
	}
	path := filepath.Join(dir, ".gitignore")
	if _, err := os.Lstat(path); os.IsNotExist(err) {
		if err := createGlobalGitignore(path); err != nil && !os.IsExist(err) {
			return fmt.Errorf("cannot protect OAuth credentials: create %s: %w", path, err)
		}
	}
	return s.CheckOAuthProtection()
}

func (s *ConfigStore) CheckOAuthProtection() error {
	if s.execution != nil {
		return s.execution.Request(context.Background(), "config.oauthProtection", s.globalDataPath, nil)
	}
	dir := filepath.Dir(s.globalDataPath)
	if dir == "." {
		return fmt.Errorf("cannot protect OAuth credentials: set a global configuration directory")
	}
	path := filepath.Join(dir, ".gitignore")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return checkOAuthGitignore(path, "")
	}
	if err != nil {
		return fmt.Errorf("cannot protect OAuth credentials: check access to %s: %w", path, err)
	}
	// NOTE: Git does not follow symlinks when reading a worktree .gitignore.
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o444 == 0 {
		return fmt.Errorf("cannot protect OAuth credentials: make %s a readable regular file", path)
	}
	// NOTE: Bound memory use before parsing a user-supplied rule file.
	if info.Size() > maxGlobalGitignoreSize {
		return fmt.Errorf("cannot protect OAuth credentials: reduce %s to at most 1 MiB", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot protect OAuth credentials: check read permissions for %s: %w", path, err)
	}
	text := string(data)
	if strings.IndexByte(text, 0) >= 0 {
		return fmt.Errorf("cannot protect OAuth credentials: remove NUL bytes from %s", path)
	}
	return checkOAuthGitignore(path, text)
}

func createGlobalGitignore(path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if info, err := os.Stat(dir); err == nil && info.Mode().Perm()&0o222 == 0 {
		return os.ErrPermission
	}
	tmp, err := os.CreateTemp(dir, ".gitignore.*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(strings.Join(globalGitignoreRules, "\n") + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return fsext.PublishNewFile(tmp.Name(), path)
}

func gitIgnoreCase(dir string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--type=bool", "--default=false", "--get", "core.ignoreCase")
	cmd.Dir = dir
	// NOTE: Use the credential directory's repository, not the caller's.
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(entry), "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return false, err
	}
	return strconv.ParseBool(strings.TrimSpace(string(out)))
}

func checkOAuthGitignore(path, text string) error {
	if len(text) > maxGlobalGitignoreSize {
		return fmt.Errorf("cannot protect OAuth credentials: reduce %s to at most 1 MiB", path)
	}
	ignoreCase := sync.OnceValues(func() (bool, error) { return gitIgnoreCase(filepath.Dir(path)) })
	var globs []string
	credential := gitignore.NoMatch
	tempsCovered := false
	for raw := range strings.Lines(strings.TrimPrefix(text, "\ufeff")) {
		line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// NOTE: All credential filenames are lowercase ASCII.
		if strings.ContainsAny(line, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			fold, err := ignoreCase()
			if err != nil {
				return fmt.Errorf("cannot verify .oauth.json protection in %s: read Git core.ignoreCase: %w", path, err)
			}
			if fold {
				line = strings.ToLower(line)
			}
		}
		glob, negated := strings.CutPrefix(line, "!")
		glob = strings.TrimPrefix(glob, "/")
		for {
			dir, rest, ok := strings.Cut(glob, "/")
			if !ok || len(dir) < 2 || strings.Trim(dir, "*") != "" {
				break
			}
			glob = rest
		}
		// NOTE: Git parses classes and escapes differently. Fail closed
		// unless the literal parts rule out both credential filenames.
		if strings.ContainsAny(glob, "[\\") {
			if !negated || hasGitDirectorySeparator(glob) || !mayMatchOAuthFilename(glob) {
				continue
			}
			glob = "*"
		}
		if strings.Contains(glob, "/") || glob == "" || strings.HasPrefix(glob, "!") {
			continue
		}
		if negated {
			glob = "!" + glob
			tempsCovered = false
		} else if glob == ".oauth.json.*.tmp" || glob == "*.tmp" || glob == "*" {
			// NOTE: Earlier exceptions cannot survive this blanket rule.
			globs = nil
			tempsCovered = true
		}
		globs = append(globs, glob)
		rule := gitignore.ParsePattern(glob, nil)
		if result := rule.Match([]string{".oauth.json"}, false); result != gitignore.NoMatch {
			credential = result
		}
	}
	if credential != gitignore.Exclude {
		return fmt.Errorf("OAuth credentials are not protected: add /.oauth.json to %s and remove any matching negation (!)", path)
	}
	if tempsCovered {
		return nil
	}

	var rules, prefixes []gitignore.Pattern
	for _, glob := range globs {
		rules = append(rules, gitignore.ParsePattern(glob, nil))
		// NOTE: Only digits distinguish equal-length suffixes.
		if i := strings.IndexAny(glob, "0123456789"); i >= 0 {
			if len(prefixes)+len(glob)-i > 2048 {
				return fmt.Errorf("cannot verify OAuth temporary files: simplify the patterns in %s", path)
			}
			for end := i + 1; end <= len(glob); end++ {
				prefixes = append(prefixes, gitignore.ParsePattern(glob[:end], nil))
			}
		}
	}
	if !oauthTempsIgnored(gitignore.NewMatcher(rules), prefixes) {
		return fmt.Errorf("OAuth temporary files are not protected: add /.oauth.json.*.tmp to %s and remove any matching negation (!)", path)
	}
	return nil
}

var oauthDigits = regexp.MustCompile(`[0-9]+`)

// NOTE: A slash inside a character class need not denote a directory.
func hasGitDirectorySeparator(glob string) bool {
	inClass := false
	for i := 0; i < len(glob); i++ {
		switch glob[i] {
		case '\\':
			i++
		case '/':
			if !inClass {
				return true
			}
		case '[':
			if inClass {
				// NOTE: POSIX classes have a nested ].
				if strings.HasPrefix(glob[i:], "[:") {
					end := strings.IndexByte(glob[i+2:], ']')
					if end < 0 || glob[i+1+end] != ':' {
						return false
					}
					i += 2 + end
				}
				continue
			}
			inClass = true
			if i+1 < len(glob) && (glob[i+1] == '!' || glob[i+1] == '^') {
				i++
			}
			// NOTE: The first ] in a class is literal.
			if i+1 < len(glob) && glob[i+1] == ']' {
				i++
			}
		case ']':
			inClass = false
		}
	}
	return false
}

func mayMatchOAuthFilename(glob string) bool {
	const prefix = ".oauth.json."
	if i := strings.IndexAny(glob, "*?[\\"); i >= 0 && !strings.HasPrefix(prefix, glob[:min(i, len(prefix))]) {
		return false
	}
	// NOTE: Before the first class or escape every run between wildcards
	// must appear literally. Collapse decimal digits to cover all temp names.
	plain, _, _ := strings.Cut(glob, "[")
	plain, _, _ = strings.Cut(plain, `\`)
	for _, part := range strings.FieldsFunc(plain, func(r rune) bool { return r == '*' || r == '?' }) {
		if !strings.Contains(prefix+"0.tmp", oauthDigits.ReplaceAllString(part, "0")) {
			return false
		}
	}
	glob = strings.TrimRight(glob, " ")
	suffix := glob[strings.LastIndexAny(glob, "*?[]\\")+1:]
	return strings.HasSuffix(".oauth.json", suffix) || strings.HasSuffix(".tmp", suffix) || strings.HasSuffix(suffix, ".tmp")
}

// NOTE: Check every uint64 suffix class so exceptions like !*.42.tmp count.
func oauthTempsIgnored(matcher gitignore.Matcher, prefixes []gitignore.Pattern) bool {
	ignored := func(number string) bool {
		return matcher.Match([]string{".oauth.json." + number + ".tmp"}, false)
	}
	if !ignored("0") {
		return false
	}
	maxNumber := strconv.FormatUint(math.MaxUint64, 10)
	frontier := []string{""}
	// NOTE: Fail closed rather than expand an exponential set of exceptions.
	budget := 1 << 20
	for size := 1; size <= len(maxNumber); size++ {
		budget -= 10 * len(frontier) * len(prefixes)
		if budget < 0 {
			return false
		}
		var next []string
		seen := make(map[string]bool)
		for _, prev := range frontier {
			for digit := '0'; digit <= '9'; digit++ {
				number := prev + string(digit)
				if number == "0" || (size == len(maxNumber) && number > maxNumber) {
					continue
				}
				key := make([]byte, len(prefixes))
				for i, prefix := range prefixes {
					key[i] = byte(prefix.Match([]string{".oauth.json." + number}, false))
				}
				// NOTE: Equal glob states admit the same suffixes. Keep the smallest.
				if seen[string(key)] {
					continue
				}
				if !ignored(number) {
					return false
				}
				seen[string(key)] = true
				next = append(next, number)
				if len(prefixes) == 0 {
					break
				}
			}
		}
		frontier = next
	}
	return true
}
