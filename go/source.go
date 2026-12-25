package lazycloud

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	sourceIgnoreFile = ".lazycloudignore"
	syncPoll         = 500 * time.Millisecond
	syncsAtOnce      = 8
)

// baselineIgnores is what no ignore file has to name. A file can take one back
// with an exclamation mark.
func baselineIgnores() []string {
	return []string{
		".git", sourceIgnoreFile, ".venv", "venv", "**/.venv/", "__pycache__", "**/__pycache__/", "*.pyc",
		".env", ".env.local", ".envrc", ".lazycloud/",
	}
}

func defaultIgnores() []string {
	return append(baselineIgnores(),
		".idea", ".python-version", ".vscode", ".DS_Store", ".config", ".coverage", ".pytest_cache", ".ruff_cache",
		".dockerignore", ".ipynb_checkpoints", "**/.pytest_cache/", "**/node_modules/", "**/playwright-report/",
		"**/test-results/", ".next/", ".circleci", ".agents/", ".claude/", "AGENTS.md")
}

// writeSourceIgnores gives a directory without an ignore file the default one.
func writeSourceIgnores(directory string) error {
	file, err := os.OpenFile(filepath.Join(directory, sourceIgnoreFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // G302: a file the user commits.
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("write the default ignore file: %w", err)
	}
	lines := append([]string{
		"# Written by the LazyCloud SDK. Edit and commit it; patterns use gitignore syntax.",
		"# A short baseline (.git, .venv, __pycache__, .env, .lazycloud/) always applies.",
	}, defaultIgnores()...)
	_, err = file.WriteString(strings.Join(lines, "\n") + "\n")
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("write the default ignore file: %w", err)
	}
	return nil
}

// sourceFiles lists the files of a directory that are the user's source, as
// sorted slash paths.
func sourceFiles(directory string) ([]string, error) {
	ignores, err := readSourceIgnores(directory)
	if err != nil {
		return nil, err
	}
	var outputs []os.FileInfo
	for _, output := range []*os.File{os.Stdout, os.Stderr} {
		if info, err := output.Stat(); err == nil && info.Mode().IsRegular() {
			outputs = append(outputs, info)
		}
	}
	return filesUnder(directory, true, func(name string, isDirectory bool) bool {
		if ignores.match(name, isDirectory) {
			return true
		}
		if isDirectory || len(outputs) == 0 {
			return false
		}
		// What this process prints into is not source: sending it would print
		// more.
		info, err := os.Stat(filepath.Join(directory, filepath.FromSlash(name)))
		return err == nil && slices.ContainsFunc(outputs, func(output os.FileInfo) bool { return os.SameFile(output, info) })
	})
}

func readSourceIgnores(directory string) (ignoreRules, error) {
	patterns := defaultIgnores()
	data, err := os.ReadFile(filepath.Join(directory, sourceIgnoreFile)) //nolint:gosec // G304: a fixed name in the user's own directory.
	switch {
	case err == nil:
		patterns = append(baselineIgnores(), strings.Split(string(data), "\n")...)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("read the ignore file: %w", err)
	}
	var rules ignoreRules
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" || pattern == "/" || strings.HasPrefix(pattern, "#") {
			continue
		}
		taken, back := strings.CutPrefix(pattern, "!")
		expression, err := ignoreExpression(taken)
		if err != nil {
			return nil, fmt.Errorf("%s: pattern %q: %w", sourceIgnoreFile, pattern, err)
		}
		rules = append(rules, ignoreRule{expression: expression, ignored: !back})
	}
	return rules, nil
}

// ignoreRules are patterns in gitignore syntax. The last that matches decides.
type ignoreRules []ignoreRule

type ignoreRule struct {
	expression *regexp.Regexp
	ignored    bool
}

func (r ignoreRules) match(name string, isDirectory bool) bool {
	if isDirectory {
		name += "/"
	}
	for _, rule := range slices.Backward(r) {
		if rule.expression.MatchString(name) {
			return rule.ignored
		}
	}
	return false
}

// ignoreExpression matches the path a gitignore pattern names, and every path
// under it. A directory's path ends in a slash.
func ignoreExpression(pattern string) (*regexp.Regexp, error) {
	segments := strings.Split(pattern, "/")
	if segments[0] == "" {
		segments = segments[1:]
	} else if len(segments) == 1 || len(segments) == 2 && segments[1] == "" {
		// A name without a slash before its end is looked for at every depth.
		segments = append([]string{"**"}, segments...)
	}
	if len(segments) == 0 {
		return nil, errors.New("it names nothing")
	}
	last := len(segments) - 1
	inside := segments[last] == ""
	if inside {
		segments[last] = "**"
	}
	segments = slices.CompactFunc(segments, func(a, b string) bool { return a == "**" && b == "**" })
	if last = len(segments) - 1; last == 0 && segments[0] == "**" {
		if inside {
			return regexp.MustCompile("/"), nil
		}
		return regexp.MustCompile("."), nil
	}
	var expression strings.Builder
	expression.WriteString("(?s)^")
	slash := ""
	for n, segment := range segments {
		switch {
		case segment == "**" && n == 0:
			expression.WriteString("(?:.+/)?")
			continue
		case segment == "**" && n == last:
			expression.WriteString("/")
			continue
		case segment == "**":
			expression.WriteString("(?:/.+)?")
		case segment == "*":
			expression.WriteString(slash + "[^/]+")
		default:
			glob, err := segmentExpression(segment)
			if err != nil {
				return nil, err
			}
			expression.WriteString(slash + glob)
		}
		slash = "/"
	}
	if segments[last] != "**" {
		expression.WriteString("(?:/|$)")
	}
	compiled, err := regexp.Compile(expression.String())
	if err != nil {
		return nil, fmt.Errorf("read it: %w", err)
	}
	return compiled, nil
}

func segmentExpression(segment string) (string, error) {
	var expression strings.Builder
	for segment != "" {
		character := segment[0]
		segment = segment[1:]
		switch character {
		case '*':
			expression.WriteString("[^/]*")
		case '?':
			expression.WriteString("[^/]")
		case '[':
			class, after, closed := characterClass(segment)
			if !closed {
				return "", errors.New("its [ has no ]")
			}
			expression.WriteString(class)
			segment = after
		case '\\':
			if segment == "" {
				return "", errors.New(`its last \ escapes nothing`)
			}
			expression.WriteString(regexp.QuoteMeta(segment[:1]))
			segment = segment[1:]
		default:
			expression.WriteString(regexp.QuoteMeta(string([]byte{character})))
		}
	}
	return expression.String(), nil
}

// directorySync keeps a directory's source files in a container.
type directorySync struct {
	files     SandboxFiles
	directory string
	// synced is what the container has, as each file was when it was read.
	synced map[string]fileState
}

type fileState struct {
	size, modified int64
	mode           fs.FileMode
}

// run copies the directory and then every change to it until ctx ends, which
// is no failure.
func (s *directorySync) run(ctx context.Context) error {
	root, err := os.OpenRoot(s.directory)
	if err != nil {
		return fmt.Errorf("open the directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := writeSourceIgnores(s.directory); err != nil {
		return err
	}
	for {
		err := s.copyChanges(ctx, root)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if pause(ctx, syncPoll) != nil {
			return nil
		}
	}
}

func (s *directorySync) copyChanges(ctx context.Context, root *os.Root) error {
	names, err := sourceFiles(s.directory)
	if err != nil {
		return err
	}
	current := make(map[string]fileState, len(names))
	var changed, removed []string
	for _, name := range names {
		info, err := os.Stat(filepath.Join(s.directory, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		state := fileState{size: info.Size(), modified: info.ModTime().UnixNano(), mode: info.Mode().Perm()}
		if known, there := s.synced[name]; !there || known != state {
			changed = append(changed, name)
		}
		current[name] = state
	}
	for _, name := range slices.Sorted(maps.Keys(s.synced)) {
		if _, there := current[name]; !there {
			removed = append(removed, name)
		}
	}
	// What was removed goes first: a directory may stand where a file was.
	if err := forEach(ctx, syncsAtOnce, removed, func(ctx context.Context, _ int, name string) error {
		return s.repeat(ctx, func() error { return s.files.remove(ctx, name) })
	}); err != nil {
		return err
	}
	if err := forEach(ctx, syncsAtOnce, changed, func(ctx context.Context, _ int, name string) error {
		return s.copyFile(ctx, root, name)
	}); err != nil {
		return err
	}
	s.synced = current
	return nil
}

func (s *directorySync) copyFile(ctx context.Context, root *os.Root, name string) error {
	file, err := root.Open(filepath.FromSlash(name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	source := localFile{file: file, path: name, size: info.Size()}
	err = s.repeat(ctx, func() error { return s.files.put(ctx, name, source.content(0, source.size), info.Mode()) })
	if _, changed := errors.AsType[*LocalFileChangedError](err); changed {
		// The next look at the directory finds the change.
		return nil
	}
	if err != nil {
		return fmt.Errorf("copy %s: %w", name, err)
	}
	return nil
}

// repeat makes a call until it has an answer. Writing a whole file, or removing
// one, twice is the same as once.
func (s *directorySync) repeat(ctx context.Context, call func() error) error {
	_, err := retry(ctx, s.files.conn.reads(), func() (struct{}, error) { return struct{}{}, call() })
	return err
}
