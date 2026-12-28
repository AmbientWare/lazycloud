package lazycloud

import (
	"archive/zip"
	"compress/flate"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type archive struct {
	localFile

	digest   string
	unpacked int64
}

func (a *archive) close() error {
	a.localFile.close()
	if err := os.Remove(a.path); err != nil {
		return fmt.Errorf("remove a temporary archive: %w", err)
	}
	return nil
}

const (
	zipVersion   = 20
	madeOnUnix   = 3 << 8
	nameIsUTF8   = 1 << 11
	firstZipDate = 1<<5 | 1 // 1980-01-01
)

type archiveUse int

const (
	storedByDigest archiveUse = iota
	// keptAsArtifact archives hold a linked file wherever it is, and every
	// file's own time.
	keptAsArtifact
)

func packFiles(directory string, files []string, use archiveUse) (*archive, error) {
	file, err := os.CreateTemp("", "lazycloud-*.zip")
	if err != nil {
		return nil, fmt.Errorf("create an archive: %w", err)
	}
	packed := &archive{localFile: localFile{file: file, path: file.Name()}}
	digest := sha256.New()
	if packed.unpacked, err = zipFiles(io.MultiWriter(file, digest), directory, files, use); err != nil {
		return nil, errors.Join(err, packed.close())
	}
	if packed.size, err = file.Seek(0, io.SeekCurrent); err != nil {
		return nil, errors.Join(fmt.Errorf("measure an archive: %w", err), packed.close())
	}
	packed.digest = hex.EncodeToString(digest.Sum(nil))
	return packed, nil
}

func zipFiles(to io.Writer, directory string, files []string, use archiveUse) (unpacked int64, err error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", directory, err)
	}
	defer func() { _ = root.Close() }()
	writer := zip.NewWriter(to)
	writer.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) {
		return flate.NewWriter(w, flate.BestCompression)
	})
	for _, name := range files {
		size, err := zipFile(writer, root, name, use)
		if err != nil {
			return 0, fmt.Errorf("archive %s: %w", name, err)
		}
		unpacked += size
	}
	if err := writer.Close(); err != nil {
		return 0, fmt.Errorf("finish an archive: %w", err)
	}
	return unpacked, nil
}

// openUnder opens a file of the tree root holds. An os.Root refuses every
// absolute link, so one that stays inside is opened by the path it names.
func openUnder(root *os.Root, name string) (*os.File, error) {
	file, refused := root.Open(filepath.FromSlash(name))
	if refused == nil {
		return file, nil
	}
	base, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return nil, refused //nolint:wrapcheck // The caller names the file.
	}
	target, err := filepath.EvalSymlinks(filepath.Join(base, filepath.FromSlash(name)))
	if err != nil {
		return nil, refused //nolint:wrapcheck // The caller names the file.
	}
	if target, err = filepath.Rel(base, target); err != nil || !filepath.IsLocal(target) {
		return nil, refused //nolint:wrapcheck // The caller names the file.
	}
	return root.Open(target) //nolint:wrapcheck // The caller names the file.
}

func zipFile(writer *zip.Writer, root *os.Root, name string, use archiveUse) (size int64, err error) {
	open := openUnder
	if use == keptAsArtifact {
		open = openLinked
	}
	file, err := open(root, name)
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return 0, err //nolint:wrapcheck // The caller names the file.
	}
	if use == storedByDigest {
		return storeFile(writer, file, name, info.Mode().Perm())
	}
	header := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: info.ModTime()}
	header.SetMode(info.Mode().Perm())
	entry, err := writer.CreateHeader(header)
	if err != nil {
		return 0, err //nolint:wrapcheck // The caller names the file.
	}
	size, err = io.Copy(entry, file)
	return size, err //nolint:wrapcheck // The caller names the file.
}

// storeFile writes an entry byte for byte as Python's zipfile writes an
// uncompressed one: every SDK and the CLI must give the same files the same
// digest, which is part of an image's identity.
func storeFile(writer *zip.Writer, file *os.File, name string, mode fs.FileMode) (int64, error) {
	sum := crc32.NewIEEE()
	size, err := io.Copy(sum, file)
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		return 0, err //nolint:wrapcheck // The caller names the file.
	}
	header := &zip.FileHeader{
		Name: name, Method: zip.Store, CreatorVersion: madeOnUnix | zipVersion, ReaderVersion: zipVersion,
		ExternalAttrs: uint32(mode) << 16,
		ModifiedDate:  firstZipDate,                                                                  //nolint:staticcheck // CreateRaw writes this and not Modified.
		CRC32:         sum.Sum32(), CompressedSize64: uint64(size), UncompressedSize64: uint64(size), //nolint:gosec // G115: a size is not negative.
	}
	if strings.ContainsFunc(name, func(r rune) bool { return r >= utf8.RuneSelf }) {
		header.Flags = nameIsUTF8
	}
	entry, err := writer.CreateRaw(header)
	if err != nil {
		return 0, err //nolint:wrapcheck // The caller names the file.
	}
	sum.Reset()
	written, err := io.Copy(io.MultiWriter(entry, sum), file)
	if err == nil && (written != size || sum.Sum32() != header.CRC32) {
		err = errors.New("the file changed while it was read")
	}
	return written, err
}

func openLinked(root *os.Root, name string) (*os.File, error) {
	return os.Open(filepath.Join(root.Name(), filepath.FromSlash(name))) //nolint:wrapcheck // The caller names the file.
}

func nothingIgnored(string, bool) bool { return false }

func filesUnder(directory string, followLinks bool, ignored func(path string, isDirectory bool) bool) ([]string, error) {
	// WalkDir does not enter a root that is a link.
	directory, err := filepath.EvalSymlinks(directory)
	if err != nil {
		return nil, fmt.Errorf("read the directory: %w", err)
	}
	var files []string
	err = filepath.WalkDir(directory, func(path string, entry fs.DirEntry, err error) error {
		if path == directory {
			return err
		}
		if errors.Is(err, fs.ErrNotExist) {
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
