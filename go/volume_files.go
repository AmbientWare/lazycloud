package lazycloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"os"
	pathpkg "path"
	"path/filepath"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// VolumeFiles reads and writes a volume's files. Paths are relative to the
// volume's top and stay inside it.
type VolumeFiles struct{ volume Volume }

// Files is the volume's files.
func (v Volume) Files() VolumeFiles { return VolumeFiles{volume: v} }

// List yields the entries of one directory, the volume's top for an empty path.
// A missing directory has none.
func (f VolumeFiles) List(ctx context.Context, path string) iter.Seq2[VolumeFile, error] {
	clean, err := volumePath(path)
	if err != nil {
		return func(yield func(VolumeFile, error) bool) { yield(VolumeFile{}, err) }
	}
	return list(ctx, apiRequest{method: http.MethodGet, path: f.volume.path("files"), query: query("path", clean)},
		func(page volumeFilePage) ([]VolumeFile, *string) { return page.Files, page.NextCursor })
}

// Stat describes a file or directory.
func (f VolumeFiles) Stat(ctx context.Context, path string) (VolumeFile, error) {
	clean, err := volumePath(path)
	if err != nil {
		return VolumeFile{}, err
	}
	return ask[VolumeFile](ctx, apiRequest{method: http.MethodGet, path: f.volume.path("files", "stat"), query: query("path", clean)})
}

// Move renames a file or directory.
func (f VolumeFiles) Move(ctx context.Context, source, destination string) (VolumeFile, error) {
	from, err := volumePath(source)
	if err != nil {
		return VolumeFile{}, err
	}
	to, err := volumePath(destination)
	if err != nil {
		return VolumeFile{}, err
	}
	return ask[VolumeFile](ctx, apiRequest{
		method: http.MethodPost, path: f.volume.path("files", "move"), body: api.MoveVolumeFileRequest{From: from, To: to},
	})
}

// Delete deletes a file, or a directory and all in it, and returns the files
// it deleted.
func (f VolumeFiles) Delete(ctx context.Context, path string) ([]string, error) {
	clean, err := volumePath(path)
	if err != nil {
		return nil, err
	}
	answer, err := ask[api.DeletedVolumeFiles](ctx, apiRequest{
		method: http.MethodDelete, path: f.volume.path("files"), query: query("path", clean),
	})
	return answer.Deleted, err
}

// Write writes a whole file and the directories above it.
func (f VolumeFiles) Write(ctx context.Context, path string, data []byte) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return f.write(ctx, c, path, bytesContent(data))
}

func (f VolumeFiles) write(ctx context.Context, c platform, path string, body content) error {
	target, err := f.volume.presign(ctx, c, path, PresignOptions{Method: PresignPut})
	if err != nil {
		return err
	}
	_, err = c.upload(ctx, target.URL, nil, body)
	return err
}

// Read is a whole file.
func (f VolumeFiles) Read(ctx context.Context, path string) ([]byte, error) {
	c, err := connect(ctx)
	if err != nil {
		return nil, err
	}
	source, err := f.volume.presign(ctx, c, path, PresignOptions{})
	if err != nil {
		return nil, err
	}
	var data []byte
	err = c.transfer(ctx, "download", outgoing{method: http.MethodGet, url: source.URL}, func(response *http.Response) error {
		var unread error
		data, unread = io.ReadAll(response.Body)
		return unread //nolint:wrapcheck // transfer names what failed.
	})
	return data, err
}

// Download copies a file to a local path. A file already there stays until the
// whole download has arrived.
func (f VolumeFiles) Download(ctx context.Context, path, localPath string) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	source, err := f.volume.presign(ctx, c, path, PresignOptions{})
	if err != nil {
		return err
	}
	return c.download(ctx, source.URL, localPath)
}

// Upload copies a local file, or a directory with all in it, into the volume.
// Large files go up a few parts at a time.
func (f VolumeFiles) Upload(ctx context.Context, localPath, path string) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	target, err := volumePath(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("read the file to upload: %w", err)
	}
	if !info.IsDir() {
		return f.uploadFile(ctx, c, localPath, target)
	}
	files, err := filesUnder(localPath, true, nothingIgnored)
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := f.uploadFile(ctx, c, filepath.Join(localPath, filepath.FromSlash(file)), pathpkg.Join(target, file)); err != nil {
			return err
		}
	}
	return nil
}

func (f VolumeFiles) uploadFile(ctx context.Context, c platform, localPath, path string) error {
	source, err := openLocal(localPath)
	if err != nil {
		return err
	}
	defer source.close()
	if source.size <= multipartOver {
		return f.write(ctx, c, path, source.content(0, source.size))
	}
	partSize := max(minPartBytes, (source.size+maxUploadParts-1)/maxUploadParts)
	upload, err := f.volume.startUpload(ctx, c, path, source.size, partSize)
	if err != nil {
		return err
	}
	parts, err := c.uploadParts(ctx, source, upload.Parts)
	if err == nil {
		_, err = f.volume.completeUpload(ctx, c, path, upload.UploadID, parts)
	}
	if err != nil {
		// Parts of an upload nobody ends are kept, and charged for.
		aborting, stop := detached(ctx)
		defer stop()
		return errors.Join(err, f.volume.abortUpload(aborting, c, path, upload.UploadID))
	}
	return nil
}
