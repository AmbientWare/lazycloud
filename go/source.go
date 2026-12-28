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
	sourceIgnoreFile  = ".lazycloudignore"
	platformDirectory = ".lazycloud/"
	syncPoll          = 500 * time.Millisecond
	syncRetry         = 2 * time.Second
	syncsAtOnce       = 8
)

func baselineIgnores() []string {
	return []string{
		".git", sourceIgnoreFile, ".venv", "venv", "**/.venv/", "__pycache__", "**/__pycache__/", "*.pyc",
		".env", ".env.local", ".envrc", platformDirectory,
	}
}

func defaultIgnores() []string {
	return append(baselineIgnores(),
		".idea", ".python-version", ".vscode", ".DS_Store", ".config", ".coverage", ".pytest_cache", ".ruff_cache",
		".dockerignore", ".ipynb_checkpoints", "**/.pytest_cache/", "**/node_modules/", "**/playwright-report/",
		"**/test-results/", ".next/", ".circleci", ".agents/", ".claude/", "AGENTS.md")
}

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

func sourceFiles(directory string) ([]string, error) {
	ignores, err := readSourceIgnores(directory)
	if err != nil {
		return nil, err
	}
	outputs := redirectedOutputs()
	return filesUnder(directory, true, func(name string, isDirectory bool) bool {
		return ignores.match(name, isDirectory) ||
			!isDirectory && isAnyOf(outputs, filepath.Join(directory, filepath.FromSlash(name)))
	})
}

// redirectedOutputs are the files this process prints to. One in the synced
// directory would change with every sync it reports.
func redirectedOutputs() []os.FileInfo {
	var outputs []os.FileInfo
	for _, output := range []*os.File{os.Stdout, os.Stderr} {
		if info, err := output.Stat(); err == nil && info.Mode().IsRegular() {
			outputs = append(outputs, info)
		}
	}
	return outputs
}

func isAnyOf(files []os.FileInfo, path string) bool {
	if len(files) == 0 {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && slices.ContainsFunc(files, func(file os.FileInfo) bool { return os.SameFile(file, info) })
}

func readSourceIgnores(directory string) (ignoreRules, error) {
	patterns := defaultIgnores()
	data, err := os.ReadFile(filepath.Join(directory, sourceIgnoreFile)) //nolint:gosec // G304: a fixed name in the user's own directory.
	switch {
	case err == nil:
		patterns = append(baselineIgnores(), strings.Split(string(data), "\n")...)
		// The last match wins, so a user's pattern cannot bring the
		// platform's own directory back.
		patterns = append(patterns, platformDirectory)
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

// directorySync copies a directory's changes into a container. A failure
// stands until a later copy succeeds, and the files it met are not tried again
// until they differ, unless it may pass by itself.
type directorySync struct {
	files     SandboxFiles
	directory string
	root      *os.Root
	// synced is what the last whole copy left in the container, and unsynced
	// what a failed one since may have changed there.
	synced   map[string]fileState
	unsynced map[string]bool
	tried    map[string]fileState
	failure  error
}

type fileState struct {
	size, modified int64
	mode           fs.FileMode
}

func startSync(ctx context.Context, files SandboxFiles, directory string) (*directorySync, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, fmt.Errorf("open the directory: %w", err)
	}
	s := &directorySync{files: files, directory: directory, root: root, unsynced: map[string]bool{}}
	if err = writeSourceIgnores(directory); err == nil {
		err = s.sync(ctx)
	}
	if err != nil {
		return nil, errors.Join(err, root.Close())
	}
	return s, nil
}

func (s *directorySync) follow(ctx context.Context) error {
	defer func() { _ = s.root.Close() }()
	var told string
	var toldOf map[string]fileState
	for pause(ctx, syncPoll) == nil {
		failure := s.sync(ctx)
		if ctx.Err() != nil {
			break
		}
		s.failure = failure
		if failure == nil {
			continue
		}
		if failure.Error() != told || !maps.Equal(s.tried, toldOf) {
			told, toldOf = failure.Error(), s.tried
			_, _ = fmt.Fprintf(ErrorOutput(ctx), "your last change was not synced: %v\n", failure)
		}
		if isTransient(failure) {
			s.tried = nil
			_ = pause(ctx, syncRetry)
		}
	}
	return s.failure
}

func (s *directorySync) sync(ctx context.Context) error {
	current, err := s.read()
	if err != nil {
		s.tried = nil
		return err
	}
	if s.tried != nil && maps.Equal(current, s.tried) {
		return s.failure
	}
	s.tried = current
	for name, state := range current {
		if known, there := s.synced[name]; !there || known != state {
			s.unsynced[name] = true
		}
	}
	for name := range s.synced {
		if _, there := current[name]; !there {
			s.unsynced[name] = true
		}
	}
	var changed, removed []string
	for _, name := range slices.Sorted(maps.Keys(s.unsynced)) {
		if _, there := current[name]; there {
			changed = append(changed, name)
		} else {
			removed = append(removed, name)
		}
	}
	// What was removed goes first: a directory may stand where a file was.
	if err := forEach(ctx, syncsAtOnce, removed, func(ctx context.Context, _ int, name string) error {
		return s.repeat(ctx, func() error { return s.files.remove(ctx, name) })
	}); err != nil {
		return err
	}
	if err := forEach(ctx, syncsAtOnce, changed, s.copyFile); err != nil {
		return err
	}
	s.synced = current
	clear(s.unsynced)
	return nil
}

func (s *directorySync) read() (map[string]fileState, error) {
	names, err := sourceFiles(s.directory)
	if err != nil {
		return nil, err
	}
	current := make(map[string]fileState, len(names))
	for _, name := range names {
		info, err := os.Stat(filepath.Join(s.directory, filepath.FromSlash(name)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		current[name] = fileState{size: info.Size(), modified: info.ModTime().UnixNano(), mode: info.Mode().Perm()}
	}
	return current, nil
}

func (s *directorySync) copyFile(ctx context.Context, _ int, name string) error {
	file, err := openUnder(s.root, name)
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
	err = s.repeat(ctx, func() error { return s.files.write(ctx, name, source.content(0, source.size), info.Mode()) })
	if _, changed := errors.AsType[*LocalFileChangedError](err); changed {
		return nil
	}
	if err != nil {
		return fmt.Errorf("copy %s: %w", name, err)
	}
	return nil
}

func (s *directorySync) repeat(ctx context.Context, call func() error) error {
	_, err := retry(ctx, s.files.conn.reads(), func() (struct{}, error) { return struct{}{}, call() })
	return err
}
