package lazycloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	transferWait     = 10 * time.Minute
	transferAttempts = 5
	partsAtOnce      = 4
)

// CompletedPart is an uploaded part of a multipart upload.
type CompletedPart = api.CompletedPart

// transfer exchanges bytes with an object store. A presigned URL is the only
// credential it gets.
func (c platform) transfer(ctx context.Context, action string, out outgoing, read func(*http.Response) error) error {
	out.wait = transferWait
	limit := budget{delay: c.retryDelay, attempts: transferAttempts}
	_, err := retry(ctx, limit, func() (struct{}, error) {
		response, err := send(ctx, out)
		if err != nil {
			return struct{}{}, err
		}
		if response.StatusCode >= http.StatusMultipleChoices {
			return struct{}{}, refusal(response)
		}
		defer func() { _ = response.Body.Close() }()
		return struct{}{}, read(response)
	})
	if changed, ok := errors.AsType[*LocalFileChangedError](err); ok {
		return changed
	}
	if err != nil {
		return &StorageTransferError{Action: action, Err: err}
	}
	return nil
}

// upload puts one object, or one part of it, and returns its ETag.
func (c platform) upload(ctx context.Context, url string, header http.Header, body content) (string, error) {
	var etag string
	out := outgoing{method: http.MethodPut, url: url, header: header, content: body}
	err := c.transfer(ctx, "upload", out, func(response *http.Response) error {
		etag = response.Header.Get("ETag")
		return nil
	})
	return etag, err
}

// download writes an object to a new file at path.
func (c platform) download(ctx context.Context, url, path string) error {
	return replaceFile(path, func(file *os.File) error {
		return c.transfer(ctx, "download", outgoing{method: http.MethodGet, url: url}, func(response *http.Response) error {
			if _, err := file.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("start the download over: %w", err)
			}
			if err := file.Truncate(0); err != nil {
				return fmt.Errorf("start the download over: %w", err)
			}
			_, err := io.Copy(file, response.Body)
			return err //nolint:wrapcheck // transfer names what failed.
		})
	})
}

// replaceFile puts what write leaves in a file at path, and its directory
// when that is missing. What was at path stays until write has succeeded.
func replaceFile(path string, write func(*os.File) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // G301: an ordinary directory of the user's.
		return fmt.Errorf("make the directory of %s: %w", path, err)
	}
	folder, err := os.MkdirTemp(filepath.Dir(path), ".lazycloud-")
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	defer func() { _ = os.RemoveAll(folder) }()
	staged := filepath.Join(folder, "file")
	file, err := os.Create(staged) //nolint:gosec // G304: the path is in the folder made above.
	if err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	if err := errors.Join(write(file), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	return nil
}

// localFile is an open file being uploaded, with the size it had.
type localFile struct {
	file *os.File
	path string
	size int64
}

func openLocal(path string) (localFile, error) {
	file, err := os.Open(path) //nolint:gosec // G304: the caller names the file to upload.
	if err != nil {
		return localFile{}, fmt.Errorf("open the file to upload: %w", err)
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("%s is not a regular file", path)
	}
	if err != nil {
		_ = file.Close()
		return localFile{}, fmt.Errorf("read the file to upload: %w", err)
	}
	return localFile{file: file, path: path, size: info.Size()}, nil
}

func (f localFile) close() { _ = f.file.Close() }

func (f localFile) content(offset, size int64) content {
	return content{size: size, open: func() io.Reader {
		return &rangeReader{section: io.NewSectionReader(f.file, offset, size), left: size, path: f.path, end: offset + size}
	}}
}

type rangeReader struct {
	section   *io.SectionReader
	left, end int64
	path      string
}

func (r *rangeReader) Read(p []byte) (int, error) {
	n, err := r.section.Read(p)
	r.left -= int64(n)
	if errors.Is(err, io.EOF) && r.left > 0 {
		return n, &LocalFileChangedError{Path: r.path, ExpectedBytes: r.end}
	}
	return n, err //nolint:wrapcheck // io.EOF is part of the io.Reader contract.
}

// uploadParts sends a file's parts and returns them in the order given.
func (c platform) uploadParts(ctx context.Context, source localFile, parts []api.UploadPart) ([]CompletedPart, error) {
	completed := make([]CompletedPart, len(parts))
	err := forEach(ctx, partsAtOnce, parts, func(ctx context.Context, n int, part api.UploadPart) error {
		etag, err := c.upload(ctx, part.URL, nil, source.content(part.Offset, part.SizeBytes))
		completed[n] = CompletedPart{Number: part.Number, Etag: etag}
		return err
	})
	if err != nil {
		return nil, err
	}
	return completed, nil
}

// forEach does work on every item, a few at a time, and returns when all of
// it ended. The first failure stops the rest.
func forEach[T any](ctx context.Context, atOnce int, items []T, do func(ctx context.Context, n int, item T) error) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	places := make(chan struct{}, atOnce)
	var workers sync.WaitGroup
	for n, item := range items {
		places <- struct{}{}
		if ctx.Err() != nil {
			break
		}
		workers.Go(func() {
			defer func() { <-places }()
			if err := do(ctx, n, item); err != nil {
				stop(err)
			}
		})
	}
	workers.Wait()
	if ctx.Err() != nil {
		return cause(ctx)
	}
	return nil
}

// storeFiles archives files of a directory where the platform finds them by
// the digest it returns, unless it has them.
func (c platform) storeFiles(ctx context.Context, directory string, files []string) (digest string, err error) {
	packed, err := packFiles(directory, files)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, packed.close()) }()
	request := apiRequest{
		method: http.MethodPost, path: []string{"sources"}, body: api.SourceUploadRequest{Sha256: packed.digest, SizeBytes: packed.size},
	}
	stored, err := fetch[api.SourceUpload](ctx, c, request)
	if err != nil || stored.Present {
		return packed.digest, err
	}
	if stored.Upload == nil {
		return "", &StorageTransferError{Action: "upload", Err: errors.New("the platform gave no address for a source it does not have")}
	}
	header := http.Header{}
	for name, value := range stored.Upload.Headers {
		header.Set(name, value)
	}
	if _, err := c.upload(ctx, stored.Upload.URL, header, packed.content(0, packed.size)); err != nil {
		return "", err
	}
	stored, err = fetch[api.SourceUpload](ctx, c, request)
	if err == nil && !stored.Present {
		err = &StorageTransferError{Action: "upload", Err: errors.New("the platform does not have the source after its upload")}
	}
	return packed.digest, err
}
