package lazycloud

import (
	"context"
	"fmt"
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

	maxSandboxFileMiB = 64
)

// SandboxFiles reads and writes a sandbox's files.
type SandboxFiles struct {
	conn platform
	id   string
}

func (f SandboxFiles) request(method, path string, operation ...string) apiRequest {
	return apiRequest{method: method, path: append([]string{"containers", f.id}, operation...), query: query("path", path)}
}

// Stat describes a file or directory.
func (f SandboxFiles) Stat(ctx context.Context, path string) (FileInfo, error) {
	return fetch[FileInfo](ctx, f.conn, f.request(http.MethodGet, path, "files", "stat"))
}

// List is a directory's entries. One with more than 10,000 is an error.
func (f SandboxFiles) List(ctx context.Context, path string) ([]FileInfo, error) {
	listed, err := fetch[containerFileList](ctx, f.conn, f.request(http.MethodGet, path, "files"))
	if err == nil && listed.Truncated {
		err = fmt.Errorf("%s holds more entries than one listing returns", path)
	}
	if err != nil {
		return nil, err
	}
	return listed.Files, nil
}

// Read is a whole file, of 64 MiB at most. A volume holds larger ones.
func (f SandboxFiles) Read(ctx context.Context, path string) ([]byte, error) {
	var data []byte
	err := f.download(ctx, path, func(body io.Reader) error {
		var err error
		data, err = io.ReadAll(body)
		return err //nolint:wrapcheck // download names what failed.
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
	if hasCode(err, CodePayloadTooLarge) {
		return tooLarge(path + " is")
	}
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	return read(response.Body)
}

// Write writes a whole file and the directories above it; mode is 0644 when
// zero. The data is 64 MiB at most; a volume holds more.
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
	if body.size > maxSandboxFileMiB<<20 {
		return tooLarge(fmt.Sprintf("%s is %d bytes,", path, body.size))
	}
	r := withMode(f.request(http.MethodPut, path, "files", "content"), mode, defaultFileMode)
	r.body, r.hold = body, transferWait
	return f.conn.tell(ctx, r)
}

func tooLarge(measured string) error {
	return &APIError{StatusCode: http.StatusRequestEntityTooLarge, Code: CodePayloadTooLarge, Message: fmt.Sprintf(
		"%s more than the %d MiB a sandbox file can have; put a larger one in a volume", measured, maxSandboxFileMiB)}
}

func withMode(r apiRequest, mode, standard fs.FileMode) apiRequest {
	if mode == 0 {
		mode = standard
	}
	r.query.Set("mode", strconv.FormatUint(uint64(mode.Perm()), 10))
	return r
}

// Delete deletes a file. A missing one is no error; a directory is.
func (f SandboxFiles) Delete(ctx context.Context, path string) error {
	return f.remove(ctx, path)
}

func (f SandboxFiles) remove(ctx context.Context, path string) error {
	return f.conn.tell(ctx, f.request(http.MethodDelete, path, "files"))
}

// CreateDir makes a directory; mode is 0755 when zero.
func (f SandboxFiles) CreateDir(ctx context.Context, path string, mode fs.FileMode) error {
	r := withMode(f.request(http.MethodPost, path, "directories"), mode, defaultDirectoryMode)
	return f.conn.tell(ctx, r)
}

// DeleteDir deletes a directory and everything in it. A missing one is no
// error.
func (f SandboxFiles) DeleteDir(ctx context.Context, path string) error {
	return f.conn.tell(ctx, f.request(http.MethodDelete, path, "directories"))
}

// Find is where the text files under a path hold a literal text.
func (f SandboxFiles) Find(ctx context.Context, path, text string) (FileMatches, error) {
	return fetch[FileMatches](ctx, f.conn, apiRequest{
		method: http.MethodPost, path: []string{"containers", f.id, "files", "find"}, body: api.FindInFilesRequest{Path: path, Pattern: text},
	})
}

// Replace puts another text in place of a literal one in the text files under
// a path.
func (f SandboxFiles) Replace(ctx context.Context, path, old, new string) (ReplacedFiles, error) {
	return fetch[ReplacedFiles](ctx, f.conn, apiRequest{
		method: http.MethodPost, path: []string{"containers", f.id, "files", "replace"},
		body: api.ReplaceInFilesRequest{Path: path, Pattern: old, Replacement: new},
	})
}
