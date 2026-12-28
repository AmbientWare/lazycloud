package lazycloud

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
	"uuid"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// Artifact is a file or directory to keep with a task's results. A directory
// is saved as a zip file.
type Artifact struct {
	Path string
	// Reader is what to save when Path is empty; it needs a Name.
	Reader io.Reader
	// Name is the file name it is saved as; Path's own when empty.
	Name string
	// ContentType is told from the name by the platform when empty.
	ContentType string
	// TaskID is the task it belongs to; the one ctx's handler runs for when
	// empty.
	TaskID string
}

// SavedArtifact is an artifact the platform keeps, by its ID. One saved
// outside a task has no ID; Path is its file on this machine.
type SavedArtifact struct{ ID, Path string }

// Save uploads the artifact and keeps it with its task. Outside a task it
// uploads nothing: it packs a directory, or writes the Reader, to a temporary
// file, and leaves a file where it is.
func (a Artifact) Save(ctx context.Context) (SavedArtifact, error) {
	id := cmp.Or(a.TaskID, CurrentTaskID(ctx))
	if id == "" {
		return a.keepLocal()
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
		TaskID: task, Filename: name, SizeBytes: source.size,
		ContentType: unlessZero(a.ContentType),
	})
	return saved, errors.Join(err, remove())
}

func (a Artifact) keepLocal() (SavedArtifact, error) {
	if info, err := os.Stat(a.Path); err == nil && info.Mode().IsRegular() {
		return SavedArtifact{Path: a.Path}, nil
	}
	source, name, remove, err := a.open()
	if err != nil {
		return SavedArtifact{}, err
	}
	directory, err := os.MkdirTemp("", "lazycloud-artifact-")
	if err != nil {
		return SavedArtifact{}, errors.Join(fmt.Errorf("keep the artifact: %w", err), remove())
	}
	path := filepath.Join(directory, filepath.Base(name))
	source.close()
	if err := os.Rename(source.path, path); err != nil {
		return SavedArtifact{}, errors.Join(fmt.Errorf("keep the artifact: %w", err), remove())
	}
	return SavedArtifact{Path: path}, nil
}

func (c platform) saveArtifact(ctx context.Context, source localFile, request api.CreateArtifactRequest) (SavedArtifact, error) {
	created, err := fetch[artifactUpload](ctx, c, apiRequest{method: http.MethodPost, path: []string{"artifacts"}, body: request})
	if err != nil {
		return SavedArtifact{}, err
	}
	parts, err := c.uploadParts(ctx, source, created.Upload.Parts)
	if err != nil {
		return SavedArtifact{}, err
	}
	var complete completeArtifactRequest
	if created.Upload.UploadID != nil {
		complete.Parts = parts
	}
	id := created.Artifact.ID.String()
	return SavedArtifact{ID: id}, c.tell(ctx, apiRequest{
		method: http.MethodPost, path: []string{"artifacts", id, "complete"}, body: complete,
	})
}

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
	files, err := filesUnder(path, true, nothingIgnored)
	if err != nil {
		return localFile{}, "", nil, err
	}
	packed, err := packFiles(path, files, keptAsArtifact)
	if err != nil {
		return localFile{}, "", nil, err
	}
	return packed.localFile, cmp.Or(a.Name, name+".zip"), packed.close, nil
}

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

func (a SavedArtifact) stored() (uuid.UUID, error) {
	if a.ID == "" {
		return uuid.Nil(), errors.New("the artifact was saved outside a task, so the platform does not have it")
	}
	id, err := uuid.Parse(a.ID)
	if err != nil {
		return uuid.Nil(), &ArtifactNotFoundError{ArtifactID: a.ID}
	}
	return id, nil
}

func (a SavedArtifact) refused(err error) error {
	if hasCode(err, CodeNotFound) {
		return &ArtifactNotFoundError{ArtifactID: a.ID}
	}
	return err
}

// Info describes the artifact.
func (a SavedArtifact) Info(ctx context.Context) (ArtifactInfo, error) {
	if _, err := a.stored(); err != nil {
		return ArtifactInfo{}, err
	}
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
// expires: after an hour when expires is zero, and at the latest when the
// artifact does.
func (a SavedArtifact) PublicURL(ctx context.Context, expires time.Duration) (PresignedURL, error) {
	seconds, err := wholeSeconds("a public URL's expires", cmp.Or(expires, defaultExpiry))
	if err != nil {
		return PresignedURL{}, err
	}
	if _, err := a.stored(); err != nil {
		return PresignedURL{}, err
	}
	request := api.PresignArtifactRequest{ExpiresSeconds: &seconds}
	url, err := ask[PresignedURL](ctx, apiRequest{method: http.MethodPost, path: []string{"artifacts", a.ID, "url"}, body: request})
	return url, a.refused(err)
}

// Delete removes the artifact.
func (a SavedArtifact) Delete(ctx context.Context) error {
	id, err := a.stored()
	if err != nil {
		return err
	}
	answer, err := ask[api.DeletedArtifacts](ctx, apiRequest{
		method: http.MethodPost, path: []string{"artifacts", "delete"}, body: api.DeleteArtifactsRequest{Ids: []uuid.UUID{id}},
	})
	if err == nil && len(answer.Deleted) == 0 {
		err = &ArtifactNotFoundError{ArtifactID: a.ID}
	}
	return err
}
