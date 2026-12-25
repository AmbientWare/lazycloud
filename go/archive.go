package lazycloud

import (
	"archive/zip"
	"compress/flate"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// archive is a zip file on disk that lasts until it is closed.
type archive struct {
	localFile

	digest string
}

func (a *archive) close() error {
	a.localFile.close()
	if err := os.Remove(a.path); err != nil {
		return fmt.Errorf("remove a temporary archive: %w", err)
	}
	return nil
}

// packFiles zips files of a directory, given by slash paths. The same files
// give the same bytes on every machine.
func packFiles(directory string, files []string) (*archive, error) {
	file, err := os.CreateTemp("", "lazycloud-*.zip")
	if err != nil {
		return nil, fmt.Errorf("create an archive: %w", err)
	}
	packed := &archive{localFile: localFile{file: file, path: file.Name()}}
	digest := sha256.New()
	if err := zipFiles(io.MultiWriter(file, digest), directory, files); err != nil {
		return nil, errors.Join(err, packed.close())
	}
	if packed.size, err = file.Seek(0, io.SeekCurrent); err != nil {
		return nil, errors.Join(fmt.Errorf("measure an archive: %w", err), packed.close())
	}
	packed.digest = hex.EncodeToString(digest.Sum(nil))
	return packed, nil
}

func zipFiles(to io.Writer, directory string, files []string) error {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return fmt.Errorf("open %s: %w", directory, err)
	}
	defer func() { _ = root.Close() }()
	writer := zip.NewWriter(to)
	writer.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(w, flate.BestCompression)
	})
	for _, name := range files {
		if err := zipFile(writer, root, name); err != nil {
			return fmt.Errorf("archive %s: %w", name, err)
		}
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("finish an archive: %w", err)
	}
	return nil
}

func zipFile(writer *zip.Writer, root *os.Root, name string) error {
	file, err := root.Open(filepath.FromSlash(name))
	if err != nil {
		return err //nolint:wrapcheck // The caller names the file.
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return err //nolint:wrapcheck // The caller names the file.
	}
	header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)}
	header.SetMode(info.Mode().Perm())
	entry, err := writer.CreateHeader(header)
	if err != nil {
		return err //nolint:wrapcheck // The caller names the file.
	}
	_, err = io.Copy(entry, file)
	return err //nolint:wrapcheck // The caller names the file.
}

// filesUnder lists a directory's files as sorted slash paths. ignored is asked
// about every entry; an ignored directory is left out whole. A symlink is
// refused, because its target may lie outside, unless followLinks: then one to
// a file counts as that file and any other is left out.
func filesUnder(directory string, followLinks bool, ignored func(path string, isDirectory bool) bool) ([]string, error) {
	var files []string
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if path == directory {
			return err
		}
		if errors.Is(err, fs.ErrNotExist) {
			// It was removed since its directory was read.
			return nil
		}
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err //nolint:wrapcheck // The path is under the directory being walked.
		}
		name, kind := filepath.ToSlash(relative), entry.Type()
		if ignored(name, entry.IsDir()) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if kind&fs.ModeSymlink != 0 {
			if !followLinks {
				return fmt.Errorf("%s is a symlink; replace it with the file it names", name)
			}
			target, err := os.Stat(path)
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err //nolint:wrapcheck // It names the path.
			}
			kind = target.Mode().Type()
		}
		if kind.IsRegular() {
			files = append(files, name)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", directory, err)
	}
	slices.Sort(files)
	return files, nil
}

func ignoredInContext(name string) bool {
	return slices.Contains([]string{".git", ".venv", "__pycache__", ".pytest_cache", ".ruff_cache"}, name)
}

// contextFiles lists the files of an image's build context that patterns
// select, all of them without one.
func contextFiles(directory string, patterns []string) ([]string, error) {
	var selected []*regexp.Regexp
	for _, pattern := range patterns {
		expression, err := patternExpression(pattern)
		if err != nil {
			return nil, err
		}
		selected = append(selected, expression)
	}
	return filesUnder(directory, false, func(name string, isDirectory bool) bool {
		return ignoredInContext(path.Base(name)) || !isDirectory && len(selected) > 0 &&
			!slices.ContainsFunc(selected, func(e *regexp.Regexp) bool { return e.MatchString(name) })
	})
}

// patternExpression reads a pattern as the Python SDK does: a star crosses
// directories, and a pattern that names a directory selects what it holds.
func patternExpression(pattern string) (*regexp.Regexp, error) {
	if pattern == "**/*" {
		pattern = "*"
	}
	var glob strings.Builder
	for rest := pattern; rest != ""; {
		character, size := utf8.DecodeRuneInString(rest)
		rest = rest[size:]
		switch character {
		case '*':
			glob.WriteString(".*")
		case '?':
			glob.WriteString(".")
		case '[':
			class, after, closed := characterClass(rest)
			if !closed {
				glob.WriteString(`\[`)
				continue
			}
			glob.WriteString(class)
			rest = after
		default:
			glob.WriteString(regexp.QuoteMeta(string(character)))
		}
	}
	expression, err := regexp.Compile("(?s)^(?:" + regexp.QuoteMeta(pattern) + "|" + glob.String() + ")(?:/.*)?$")
	if err != nil {
		return nil, fmt.Errorf("include pattern %q: %w", pattern, err)
	}
	return expression, nil
}

// characterClass reads what follows the [ of a pattern as a class of a
// regular expression, with what comes after it. closed is false when no ]
// ends it.
func characterClass(text string) (class, after string, closed bool) {
	negation := ""
	if text != "" && strings.Contains("!^", text[:1]) {
		text, negation = text[1:], "^"
	}
	// A ] that comes first is a member of the class.
	end := strings.IndexByte(text[min(1, len(text)):], ']') + 1
	if end == 0 {
		return "", "", false
	}
	return "[" + negation + strings.ReplaceAll(text[:end], `\`, `\\`) + "]", text[end+1:], true
}
