package lazycloud

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strconv"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	defaultFileMode      fs.FileMode = 0o644
	defaultDirectoryMode fs.FileMode = 0o755
)

// What the platform says about a sandbox's files.
type (
	SandboxFile   = api.ContainerFile
	FileMatches   = api.FileMatches
	ReplacedFiles = api.ReplacedFiles
)

// SandboxFiles reads and writes a sandbox's files. Files are at most 64 MiB.
type SandboxFiles struct {
	conn platform
	id   string
}

func (f SandboxFiles) request(method, path string, operation ...string) apiRequest {
	return apiRequest{method: method, path: append([]string{"containers", f.id}, operation...), query: query("path", path)}
}

func (f SandboxFiles) failure(operation, path string, err error) error {
	if err == nil {
		return nil
	}
	return &SandboxFileError{ContainerID: f.id, Operation: operation, Path: path, Err: err}
}

// Stat describes a file or directory.
func (f SandboxFiles) Stat(ctx context.Context, path string) (SandboxFile, error) {
	file, err := fetch[SandboxFile](ctx, f.conn, f.request(http.MethodGet, path, "files", "stat"))
	return file, f.failure("stat", path, err)
}

// List is a directory's entries. One with more than 10,000 is an error.
func (f SandboxFiles) List(ctx context.Context, path string) ([]SandboxFile, error) {
	listed, err := fetch[api.ContainerFileList](ctx, f.conn, f.request(http.MethodGet, path, "files"))
	if err == nil && listed.Truncated {
		err = errors.New("the directory holds more entries than one listing returns")
	}
	if err != nil {
		return nil, f.failure("list", path, err)
	}
	return listed.Files, nil
}

// Read is a whole file.
func (f SandboxFiles) Read(ctx context.Context, path string) ([]byte, error) {
	var data []byte
	err := f.download(ctx, path, func(body io.Reader) error {
		var err error
		data, err = readBounded(body, maxBodyBytes)
		return err
	})
	return data, err
}

// Download copies a file to a local path.
func (f SandboxFiles) Download(ctx context.Context, path, localPath string) error {
	return replaceFile(localPath, func(file *os.File) error {
		return f.download(ctx, path, func(body io.Reader) error {
			_, err := io.Copy(file, body)
			return err //nolint:wrapcheck // download names what failed.
		})
	})
}

func (f SandboxFiles) download(ctx context.Context, path string, read func(io.Reader) error) error {
	r := f.request(http.MethodGet, path, "files", "content")
	r.hold = transferWait
	response, err := f.conn.open(ctx, r, answerWait)
	if err != nil {
		return f.failure("read", path, err)
	}
	defer func() { _ = response.Body.Close() }()
	return f.failure("read", path, read(response.Body))
}

// Write writes a whole file and the directories above it; mode is 0644 when
// zero.
func (f SandboxFiles) Write(ctx context.Context, path string, data []byte, mode fs.FileMode) error {
	return f.write(ctx, path, bytesContent(data), mode)
}

// Upload copies a local file into the sandbox.
func (f SandboxFiles) Upload(ctx context.Context, localPath, path string) error {
	source, err := openLocal(localPath)
	if err != nil {
		return err
	}
	defer source.close()
	return f.write(ctx, path, source.content(0, source.size), 0)
}

func (f SandboxFiles) write(ctx context.Context, path string, body content, mode fs.FileMode) error {
	return f.failure("write", path, f.put(ctx, path, body, mode))
}

func (f SandboxFiles) put(ctx context.Context, path string, body content, mode fs.FileMode) error {
	r := withMode(f.request(http.MethodPut, path, "files", "content"), mode, defaultFileMode)
	r.body, r.hold = body, transferWait
	return f.conn.tell(ctx, r)
}

func withMode(r apiRequest, mode, standard fs.FileMode) apiRequest {
	if mode == 0 {
		mode = standard
	}
	r.query.Set("mode", strconv.FormatUint(uint64(mode.Perm()), 10))
	return r
}

// Remove deletes a file. A missing one is no error; a directory is.
func (f SandboxFiles) Remove(ctx context.Context, path string) error {
	return f.failure("remove", path, f.remove(ctx, path))
}

func (f SandboxFiles) remove(ctx context.Context, path string) error {
	return f.conn.tell(ctx, f.request(http.MethodDelete, path, "files"))
}

// MakeDir makes a directory; mode is 0755 when zero.
func (f SandboxFiles) MakeDir(ctx context.Context, path string, mode fs.FileMode) error {
	r := withMode(f.request(http.MethodPost, path, "directories"), mode, defaultDirectoryMode)
	return f.failure("make directory", path, f.conn.tell(ctx, r))
}

// RemoveDir deletes a directory.
func (f SandboxFiles) RemoveDir(ctx context.Context, path string) error {
	return f.failure("remove directory", path, f.conn.tell(ctx, f.request(http.MethodDelete, path, "directories")))
}

// Find is where the text files under a path hold a literal text.
func (f SandboxFiles) Find(ctx context.Context, path, text string) (FileMatches, error) {
	matches, err := fetch[FileMatches](ctx, f.conn, apiRequest{
		method: http.MethodPost, path: []string{"containers", f.id, "files", "find"}, body: api.FindInFilesRequest{Path: path, Pattern: text},
	})
	return matches, f.failure("find in", path, err)
}

// Replace puts another text in place of a literal one in the text files under
// a path.
func (f SandboxFiles) Replace(ctx context.Context, path, old, replacement string) (ReplacedFiles, error) {
	replaced, err := fetch[ReplacedFiles](ctx, f.conn, apiRequest{
		method: http.MethodPost, path: []string{"containers", f.id, "files", "replace"},
		body: api.ReplaceInFilesRequest{Path: path, Pattern: old, Replacement: replacement},
	})
	return replaced, f.failure("replace in", path, err)
}
