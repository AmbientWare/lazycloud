package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

const (
	multipartOver  = 64 << 20
	minPartBytes   = 16 << 20
	maxUploadParts = 10_000
	defaultExpiry  = time.Hour
)

// PresignOptions says what a presigned URL is for. The zero value reads the
// file for an hour.
type PresignOptions struct {
	Method PresignMethod
	// Expires is how long the URL works, in whole seconds rounded up; an hour
	// when zero.
	Expires time.Duration
	// UploadID and PartNumber name the part a PresignUploadPart URL receives.
	UploadID   string
	PartNumber int
}

// Volumes yields the workspace's volumes.
func Volumes(ctx context.Context) iter.Seq2[VolumeInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"volumes"}},
		func(page volumePage) ([]VolumeInfo, *string) { return page.Volumes, page.NextCursor })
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

// PresignedURL makes an address anyone can use for one file until it expires.
func (v Volume) PresignedURL(ctx context.Context, path string, options PresignOptions) (PresignedURL, error) {
	c, err := connect(ctx)
	if err != nil {
		return PresignedURL{}, err
	}
	return v.presign(ctx, c, path, options)
}

func (v Volume) presign(ctx context.Context, c platform, path string, options PresignOptions) (PresignedURL, error) {
	clean, err := volumePath(path)
	if err != nil {
		return PresignedURL{}, err
	}
	seconds, err := wholeSeconds("PresignOptions.Expires", cmp.Or(options.Expires, defaultExpiry))
	if err != nil {
		return PresignedURL{}, invalidRequest(err)
	}
	request := api.PresignVolumeFileRequest{
		Path: clean, Method: api.PresignVolumeFileRequestMethod(cmp.Or(options.Method, PresignGet)),
		ExpiresSeconds: &seconds,
	}
	if (options.UploadID == "") != (options.PartNumber == 0) {
		return PresignedURL{}, invalidRequest(errors.New("PresignOptions' UploadID and PartNumber go together"))
	}
	if options.UploadID != "" {
		request.UploadID, request.PartNumber = &options.UploadID, &options.PartNumber
	}
	return fetch[PresignedURL](ctx, c, apiRequest{method: http.MethodPost, path: v.path("files", "url"), body: request})
}

// CreateMultipartUpload starts an upload whose parts the caller sends to the
// addresses it returns. A partSize of zero takes the platform's.
func (v Volume) CreateMultipartUpload(ctx context.Context, path string, size, partSize int64) (MultipartUpload, error) {
	c, err := connect(ctx)
	if err != nil {
		return MultipartUpload{}, err
	}
	return v.startUpload(ctx, c, path, size, partSize)
}

// CompleteMultipartUpload makes the uploaded parts the file.
func (v Volume) CompleteMultipartUpload(ctx context.Context, path, uploadID string, parts []CompletedPart) (VolumeFile, error) {
	c, err := connect(ctx)
	if err != nil {
		return VolumeFile{}, err
	}
	return v.completeUpload(ctx, c, path, uploadID, parts)
}

// AbortMultipartUpload drops an upload and its parts.
func (v Volume) AbortMultipartUpload(ctx context.Context, path, uploadID string) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	return v.abortUpload(ctx, c, path, uploadID)
}

func (v Volume) startUpload(ctx context.Context, c platform, path string, size, partSize int64) (MultipartUpload, error) {
	clean, err := volumePath(path)
	if err != nil {
		return MultipartUpload{}, err
	}
	request := api.CreateVolumeUploadRequest{Path: clean, SizeBytes: size}
	if partSize != 0 {
		request.PartSizeBytes = &partSize
	}
	return fetch[MultipartUpload](ctx, c, apiRequest{method: http.MethodPost, path: v.path("uploads"), body: request})
}

func (v Volume) completeUpload(ctx context.Context, c platform, path, uploadID string, parts []CompletedPart) (VolumeFile, error) {
	clean, err := volumePath(path)
	if err != nil {
		return VolumeFile{}, err
	}
	return fetch[VolumeFile](ctx, c, apiRequest{
		method: http.MethodPost, path: v.path("uploads", "complete"),
		body: completeVolumeUploadRequest{Path: clean, UploadID: uploadID, Parts: parts},
	})
}

func (v Volume) abortUpload(ctx context.Context, c platform, path, uploadID string) error {
	clean, err := volumePath(path)
	if err != nil {
		return err
	}
	return c.tell(ctx, apiRequest{
		method: http.MethodPost, path: v.path("uploads", "abort"), body: api.AbortVolumeUploadRequest{Path: clean, UploadID: uploadID},
	})
}
