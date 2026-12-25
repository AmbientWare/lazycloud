package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// ArtifactInfo is a saved artifact as the platform describes it.
type ArtifactInfo = api.Artifact

// Artifact is a file or directory to keep with a task's results. A directory
// is saved as a zip file.
type Artifact struct {
	Path string
	// Reader is what to save when Path is empty; it needs a Name.
	Reader io.Reader
	// Name is the file name it is saved as; Path's own when empty.
	Name string
	// ContentType is told from the name when empty.
	ContentType string
	// TaskID is the task it belongs to; the one ctx's handler runs for when
	// empty.
	TaskID string
}

// SavedArtifact is an artifact the platform keeps, by its ID.
type SavedArtifact struct{ ID string }

// Save uploads the artifact.
func (a Artifact) Save(ctx context.Context) (SavedArtifact, error) {
	id := cmp.Or(a.TaskID, TaskID(ctx))
	if id == "" {
		return SavedArtifact{}, errors.New("an artifact belongs to a task: save it from a handler or set TaskID")
	}
	task, err := uuid.Parse(id)
	if err != nil {
		return SavedArtifact{}, &TaskNotFoundError{TaskID: id}
	}
	c, err := connect(ctx)
	if err != nil {
		return SavedArtifact{}, err
	}
	source, name, remove, err := a.open()
	if err != nil {
		return SavedArtifact{}, err
	}
	saved, err := c.saveArtifact(ctx, source, api.CreateArtifactRequest{
		TaskId: task, Filename: name, SizeBytes: source.size,
		ContentType: new(cmp.Or(a.ContentType, mime.TypeByExtension(filepath.Ext(name)), "application/octet-stream")),
	})
	return saved, errors.Join(err, remove())
}

func (c platform) saveArtifact(ctx context.Context, source localFile, request api.CreateArtifactRequest) (SavedArtifact, error) {
	created, err := fetch[api.ArtifactUpload](ctx, c, apiRequest{method: http.MethodPost, path: []string{"artifacts"}, body: request})
	if err != nil {
		return SavedArtifact{}, err
	}
	parts, err := c.uploadParts(ctx, source, created.Upload.Parts)
	if err != nil {
		return SavedArtifact{}, err
	}
	var complete api.CompleteArtifactRequest
	if created.Upload.UploadId != nil {
		complete.Parts = &parts
	}
	id := created.Artifact.Id.String()
	return SavedArtifact{ID: id}, c.tell(ctx, apiRequest{
		method: http.MethodPost, path: []string{"artifacts", id, "complete"}, body: complete,
	})
}

// open is the file to upload, its name, and what to call when it is done.
func (a Artifact) open() (localFile, string, func() error, error) {
	if a.Path == "" {
		return a.spool()
	}
	path, err := filepath.Abs(a.Path)
	if err != nil {
		return localFile{}, "", nil, fmt.Errorf("find the artifact: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return localFile{}, "", nil, fmt.Errorf("read the artifact: %w", err)
	}
	name := cmp.Or(a.Name, filepath.Base(path))
	if !info.IsDir() {
		source, err := openLocal(path)
		return source, name, func() error { source.close(); return nil }, err
	}
	everything := func(string) bool { return true }
	files, err := filesUnder(path, func(string) bool { return false }, everything)
	if err != nil {
		return localFile{}, "", nil, err
	}
	packed, err := packFiles(path, files)
	if err != nil {
		return localFile{}, "", nil, err
	}
	return packed.localFile, cmp.Or(a.Name, name+".zip"), packed.close, nil
}

// spool keeps what Reader holds in a file, so that a part can be sent again.
func (a Artifact) spool() (localFile, string, func() error, error) {
	if a.Reader == nil || a.Name == "" {
		return localFile{}, "", nil, errors.New("an artifact needs a Path, or a Reader and a Name")
	}
	file, err := os.CreateTemp("", "lazycloud-artifact-")
	if err != nil {
		return localFile{}, "", nil, fmt.Errorf("keep the artifact: %w", err)
	}
	source := localFile{file: file, path: file.Name()}
	remove := func() error { source.close(); return os.Remove(source.path) }
	if source.size, err = io.Copy(file, a.Reader); err != nil {
		return localFile{}, "", nil, errors.Join(fmt.Errorf("read the artifact: %w", err), remove())
	}
	return source, a.Name, remove, nil
}

func (a SavedArtifact) refused(err error) error {
	if hasCode(err, CodeNotFound) {
		return &ArtifactNotFoundError{ArtifactID: a.ID}
	}
	return err
}

// Info describes the artifact.
func (a SavedArtifact) Info(ctx context.Context) (ArtifactInfo, error) {
	info, err := ask[ArtifactInfo](ctx, apiRequest{method: http.MethodGet, path: []string{"artifacts", a.ID}})
	return info, a.refused(err)
}

// Exists is whether the platform still keeps the artifact.
func (a SavedArtifact) Exists(ctx context.Context) (bool, error) {
	_, err := a.Info(ctx)
	if _, missing := errors.AsType[*ArtifactNotFoundError](err); missing {
		return false, nil
	}
	return err == nil, err
}

// PublicURL makes an address anyone can download the artifact from until it
// expires, at the latest when the artifact does.
func (a SavedArtifact) PublicURL(ctx context.Context, expires time.Duration) (PresignedURL, error) {
	request := api.PresignArtifactRequest{}
	if expires > 0 {
		request.ExpiresSeconds = new(int(expires / time.Second))
	}
	url, err := ask[PresignedURL](ctx, apiRequest{method: http.MethodPost, path: []string{"artifacts", a.ID, "url"}, body: request})
	return url, a.refused(err)
}

// Delete removes the artifact.
func (a SavedArtifact) Delete(ctx context.Context) error {
	id, err := uuid.Parse(a.ID)
	if err != nil {
		return &ArtifactNotFoundError{ArtifactID: a.ID}
	}
	answer, err := ask[api.DeletedArtifacts](ctx, apiRequest{
		method: http.MethodPost, path: []string{"artifacts", "delete"}, body: api.DeleteArtifactsRequest{Ids: []uuid.UUID{id}},
	})
	if err == nil && len(answer.Deleted) == 0 {
		err = &ArtifactNotFoundError{ArtifactID: a.ID}
	}
	return err
}
