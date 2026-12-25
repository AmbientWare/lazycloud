package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	multipartOver  = 64 << 20
	minPartBytes   = 16 << 20
	maxUploadParts = 10_000
	maxReadBytes   = 1 << 30
	defaultExpiry  = time.Hour
)

// VolumeInfo is a volume as the platform describes it.
type VolumeInfo = api.Volume

// VolumeFile is a file or directory of a volume.
type VolumeFile = api.VolumeFile

// MultipartUpload is a started multipart upload with an address for each part.
type MultipartUpload = api.MultipartUpload

// PresignedURL is an address anyone can use until it expires.
type PresignedURL = api.PresignedURL

// PresignMethod is what a presigned URL allows.
type PresignMethod = api.PresignVolumeFileRequestMethod

const (
	PresignGet        PresignMethod = api.PresignVolumeFileRequestMethodGet
	PresignHead       PresignMethod = api.PresignVolumeFileRequestMethodHead
	PresignPut        PresignMethod = api.PresignVolumeFileRequestMethodPut
	PresignUploadPart PresignMethod = api.PresignVolumeFileRequestMethodUploadPart
)

// PresignOptions says what a presigned URL is for. The zero value reads the
// file for an hour.
type PresignOptions struct {
	Method  PresignMethod
	Expires time.Duration
	// UploadID and PartNumber name the part a PresignUploadPart URL receives.
	UploadID   string
	PartNumber int
}

// Volumes yields the workspace's volumes.
func Volumes(ctx context.Context) iter.Seq2[VolumeInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"volumes"}},
		func(page api.VolumePage) ([]VolumeInfo, *string) { return page.Volumes, page.NextCursor })
}

func (v Volume) path(operation ...string) []string {
	return append([]string{"volumes", v.Name}, operation...)
}

// Path is where a workload that mounts the volume finds it.
func (v Volume) Path() string { return cmp.Or(v.MountPath, "/volumes/"+v.Name) }

// Create makes the volume, or returns the one that has its name.
func (v Volume) Create(ctx context.Context) (VolumeInfo, error) {
	return ask[VolumeInfo](ctx, apiRequest{
		method: http.MethodPost, path: []string{"volumes"}, body: api.CreateVolumeRequest{Name: v.Name},
	})
}

// Delete removes the volume and its files.
func (v Volume) Delete(ctx context.Context) error {
	return tell(ctx, apiRequest{method: http.MethodDelete, path: v.path()})
}

func volumePath(name string) (string, error) {
	clean := path.Clean(name)
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("volume path %q must be relative and stay inside the volume", name)
	}
	return clean, nil
}

// List yields the entries of one directory, the volume's own for an empty
// name. A missing directory has none.
func (v Volume) List(ctx context.Context, directory string) iter.Seq2[VolumeFile, error] {
	clean, err := volumePath(directory)
	if err != nil {
		return func(yield func(VolumeFile, error) bool) { yield(VolumeFile{}, err) }
	}
	return list(ctx, apiRequest{method: http.MethodGet, path: v.path("files"), query: query("path", clean)},
		func(page api.VolumeFilePage) ([]VolumeFile, *string) { return page.Files, page.NextCursor })
}

// Stat describes a file or directory.
func (v Volume) Stat(ctx context.Context, name string) (VolumeFile, error) {
	clean, err := volumePath(name)
	if err != nil {
		return VolumeFile{}, err
	}
	return ask[VolumeFile](ctx, apiRequest{method: http.MethodGet, path: v.path("files", "stat"), query: query("path", clean)})
}

// Move renames a file or directory.
func (v Volume) Move(ctx context.Context, from, to string) (VolumeFile, error) {
	source, err := volumePath(from)
	if err != nil {
		return VolumeFile{}, err
	}
	target, err := volumePath(to)
	if err != nil {
		return VolumeFile{}, err
	}
	return ask[VolumeFile](ctx, apiRequest{
		method: http.MethodPost, path: v.path("files", "move"), body: api.MoveVolumeFileRequest{From: source, To: target},
	})
}

// Remove deletes a file, or a directory and all in it, and returns the files
// it removed.
func (v Volume) Remove(ctx context.Context, name string) ([]string, error) {
	clean, err := volumePath(name)
	if err != nil {
		return nil, err
	}
	answer, err := ask[api.RemovedVolumeFiles](ctx, apiRequest{
		method: http.MethodDelete, path: v.path("files"), query: query("path", clean),
	})
	return answer.Removed, err
}

// PresignedURL makes an address anyone can use for one file until it expires.
func (v Volume) PresignedURL(ctx context.Context, name string, options PresignOptions) (PresignedURL, error) {
	c, err := connect(ctx)
	if err != nil {
		return PresignedURL{}, err
	}
	return v.presign(ctx, c, name, options)
}

func (v Volume) presign(ctx context.Context, c platform, name string, options PresignOptions) (PresignedURL, error) {
	clean, err := volumePath(name)
	if err != nil {
		return PresignedURL{}, err
	}
	request := api.PresignVolumeFileRequest{
		Path: clean, Method: cmp.Or(options.Method, PresignGet),
		ExpiresSeconds: new(int(cmp.Or(options.Expires, defaultExpiry) / time.Second)),
	}
	if options.UploadID != "" {
		request.UploadID, request.PartNumber = &options.UploadID, &options.PartNumber
	}
	return fetch[PresignedURL](ctx, c, apiRequest{method: http.MethodPost, path: v.path("files", "url"), body: request})
}

// WriteBytes writes a whole file.
func (v Volume) WriteBytes(ctx context.Context, name string, data []byte) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return v.write(ctx, c, name, bytesContent(data))
}

// WriteText writes a whole text file.
func (v Volume) WriteText(ctx context.Context, name, text string) error {
	return v.WriteBytes(ctx, name, []byte(text))
}

func (v Volume) write(ctx context.Context, c platform, name string, body content) error {
	target, err := v.presign(ctx, c, name, PresignOptions{Method: PresignPut})
	if err != nil {
		return err
	}
	_, err = c.upload(ctx, target.URL, nil, body)
	return err
}

// ReadBytes reads a whole file into memory. It refuses one over 1 GiB; use Get
// for those.
func (v Volume) ReadBytes(ctx context.Context, name string) ([]byte, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	source, err := v.presign(ctx, c, name, PresignOptions{})
	if err != nil {
		return nil, err
	}
	var data []byte
	err = c.transfer(ctx, "download", outgoing{method: http.MethodGet, url: source.URL}, func(response *http.Response) error {
		data, err = readBounded(response.Body, maxReadBytes)
		return err
	})
	return data, err
}

// ReadText reads a whole text file.
func (v Volume) ReadText(ctx context.Context, name string) (string, error) {
	data, err := v.ReadBytes(ctx, name)
	return string(data), err
}

// Get downloads a file to a local path. A file already there stays until the
// whole download has arrived.
func (v Volume) Get(ctx context.Context, name, localPath string) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	source, err := v.presign(ctx, c, name, PresignOptions{})
	if err != nil {
		return err
	}
	return c.download(ctx, source.URL, localPath)
}

// Put uploads a file, or a directory with all in it, under name or under its
// own name when that is empty. Large files go up a few parts at a time.
func (v Volume) Put(ctx context.Context, localPath, name string) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	source, err := filepath.Abs(localPath)
	if err != nil {
		return fmt.Errorf("find %s: %w", localPath, err)
	}
	target, err := volumePath(cmp.Or(name, filepath.Base(source)))
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("read the file to upload: %w", err)
	}
	if !info.IsDir() {
		return v.putFile(ctx, c, source, target)
	}
	// WalkDir does not enter a root that is a link.
	if source, err = filepath.EvalSymlinks(source); err != nil {
		return fmt.Errorf("read the directory to upload: %w", err)
	}
	//nolint:wrapcheck // The function below says what each error is about.
	return filepath.WalkDir(source, func(file string, _ fs.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("read the directory to upload: %w", err)
		}
		// A link to a file uploads that file; a link to a directory is not
		// followed, because it may lead back here.
		info, err := os.Stat(file)
		if err != nil {
			return fmt.Errorf("read the directory to upload: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		relative, err := filepath.Rel(source, file)
		if err != nil {
			return fmt.Errorf("read the directory to upload: %w", err)
		}
		return v.putFile(ctx, c, file, path.Join(target, filepath.ToSlash(relative)))
	})
}

func (v Volume) putFile(ctx context.Context, c platform, localPath, target string) error {
	source, err := openLocal(localPath)
	if err != nil {
		return err
	}
	defer source.close()
	if source.size <= multipartOver {
		return v.write(ctx, c, target, source.content(0, source.size))
	}
	partSize := max(minPartBytes, (source.size+maxUploadParts-1)/maxUploadParts)
	upload, err := v.startUpload(ctx, c, target, source.size, partSize)
	if err != nil {
		return err
	}
	parts, err := c.uploadParts(ctx, source, upload.Parts)
	if err == nil {
		_, err = v.completeUpload(ctx, c, upload.UploadID, target, parts)
	}
	if err != nil {
		// Parts of an upload nobody ends are kept, and charged for.
		aborting, stop := detached(ctx)
		defer stop()
		return errors.Join(err, v.abortUpload(aborting, c, upload.UploadID, target))
	}
	return nil
}

// CreateMultipartUpload starts an upload whose parts the caller sends to the
// addresses it returns. A partSize of zero takes the platform's.
func (v Volume) CreateMultipartUpload(ctx context.Context, name string, size, partSize int64) (MultipartUpload, error) {
	c, err := connect(ctx)
	if err != nil {
		return MultipartUpload{}, err
	}
	return v.startUpload(ctx, c, name, size, partSize)
}

// CompleteMultipartUpload makes the uploaded parts the file.
func (v Volume) CompleteMultipartUpload(ctx context.Context, uploadID, name string, parts []CompletedPart) (VolumeFile, error) {
	c, err := connect(ctx)
	if err != nil {
		return VolumeFile{}, err
	}
	return v.completeUpload(ctx, c, uploadID, name, parts)
}

// AbortMultipartUpload drops an upload and its parts.
func (v Volume) AbortMultipartUpload(ctx context.Context, uploadID, name string) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return v.abortUpload(ctx, c, uploadID, name)
}

func (v Volume) startUpload(ctx context.Context, c platform, name string, size, partSize int64) (MultipartUpload, error) {
	clean, err := volumePath(name)
	if err != nil {
		return MultipartUpload{}, err
	}
	request := api.CreateVolumeUploadRequest{Path: clean, SizeBytes: size}
	if partSize != 0 {
		request.PartSizeBytes = &partSize
	}
	return fetch[MultipartUpload](ctx, c, apiRequest{method: http.MethodPost, path: v.path("uploads"), body: request})
}

func (v Volume) completeUpload(ctx context.Context, c platform, uploadID, name string, parts []CompletedPart) (VolumeFile, error) {
	clean, err := volumePath(name)
	if err != nil {
		return VolumeFile{}, err
	}
	return fetch[VolumeFile](ctx, c, apiRequest{
		method: http.MethodPost, path: v.path("uploads", "complete"),
		body: api.CompleteVolumeUploadRequest{Path: clean, UploadID: uploadID, Parts: parts},
	})
}

func (v Volume) abortUpload(ctx context.Context, c platform, uploadID, name string) error {
	clean, err := volumePath(name)
	if err != nil {
		return err
	}
	return c.tell(ctx, apiRequest{
		method: http.MethodPost, path: v.path("uploads", "abort"), body: api.AbortVolumeUploadRequest{Path: clean, UploadID: uploadID},
	})
}
