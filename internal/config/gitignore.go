package config

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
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
	return s.oauthProtection(true)
}

// NOTE: CheckOAuthProtection never creates the directory or even a lock file.
func (s *ConfigStore) CheckOAuthProtection() error {
	return s.oauthProtection(false)
}

func (s *ConfigStore) oauthProtection(create bool) error {
	dir := filepath.Dir(s.globalDataPath)
	if dir == "." {
		return fmt.Errorf("cannot protect OAuth credentials: set a global configuration directory")
	}
	path := filepath.Join(dir, ".gitignore")
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if !create {
			return checkOAuthGitignore(path, "")
		}
		if err := createGlobalGitignore(path); err != nil && !os.IsExist(err) {
			return fmt.Errorf("cannot protect OAuth credentials: create %s: %w", path, err)
		}
		info, err = os.Lstat(path)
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
	// NOTE: Unlike rename, Link cannot replace a file created concurrently.
	return os.Link(tmp.Name(), path)
}

// NOTE: Translate Git character classes to go-git's filepath.Match syntax.
var gitignoreClasses = strings.NewReplacer(
	"[!", "[^", "[:digit:]", "0-9", "[:xdigit:]", "0-9a-fA-F",
	"[:alpha:]", "a-zA-Z", "[:alnum:]", "a-zA-Z0-9", "[:lower:]", "a-z", "[:upper:]", "A-Z",
	"[:graph:]", "!-~", "[:print:]", " -~", "[:punct:]", ".",
	"[:blank:]", " \t", "[:space:]", " \t-\r", "[:cntrl:]", "\x00-\x1f\x7f",
)

func checkOAuthGitignore(path, text string) error {
	if len(text) > maxGlobalGitignoreSize {
		return fmt.Errorf("cannot protect OAuth credentials: reduce %s to at most 1 MiB", path)
	}
	var globs []string
	credential := gitignore.NoMatch
	tempsCovered := false
	for raw := range strings.Lines(strings.TrimPrefix(text, "\ufeff")) {
		line := strings.TrimSuffix(strings.TrimSuffix(raw, "\n"), "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// NOTE: At the root, /** and **/name reduce to ** and name.
		glob, negated := strings.CutPrefix(line, "!")
		glob = strings.TrimPrefix(glob, "/")
		for strings.HasPrefix(glob, "**/") {
			glob = glob[3:]
		}
		if strings.Contains(glob, "/") || glob == "" || strings.HasPrefix(glob, "!") {
			continue
		}
		glob = gitignoreClasses.Replace(glob)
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
		// NOTE: Only digits and classes distinguish equal-length numbers.
		if i := strings.IndexAny(glob, "0123456789["); i >= 0 {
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
