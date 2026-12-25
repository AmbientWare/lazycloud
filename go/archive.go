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

// filesUnder lists a directory's files as sorted slash paths. Directories skip
// names are left out whole. keep is asked about every other entry; a symlink
// it keeps is refused, because its target may lie outside.
func filesUnder(directory string, skip func(name string) bool, keep func(path string) bool) ([]string, error) {
	var files []string
	err := filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(directory, path)
		if err != nil {
			return err //nolint:wrapcheck // The path is under the directory being walked.
		}
		name := filepath.ToSlash(relative)
		switch {
		case name == ".":
		case entry.IsDir() && skip(entry.Name()):
			return filepath.SkipDir
		case entry.IsDir() || skip(entry.Name()) || !keep(name):
		case entry.Type()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink; replace it with the file it names", name)
		case entry.Type().IsRegular():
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
	return filesUnder(directory, ignoredInContext, func(path string) bool {
		return len(selected) == 0 || slices.ContainsFunc(selected, func(e *regexp.Regexp) bool { return e.MatchString(path) })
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
			class, after, closed := strings.Cut(rest, "]")
			if !closed || class == "" {
				glob.WriteString(`\[`)
				continue
			}
			if negated, ok := strings.CutPrefix(class, "!"); ok {
				class = "^" + negated
			}
			glob.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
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
