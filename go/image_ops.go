package lazycloud

import (
	"context"
	"errors"
	"iter"
	"net/http"

	"github.com/AmbientWare/lazycloud-go/internal/api"
)

// ImageInfo is an image as the platform describes it.
type ImageInfo = api.Image

// ImageVerification says whether an image can be built and is.
type ImageVerification struct {
	// ImageID is the image's id, empty when the platform refuses it.
	ImageID string
	// Valid is whether the platform accepts the image, Ready whether it is
	// built. Reason says why it is not valid.
	Valid  bool
	Ready  bool
	Reason string
	// BuildID is the build under way, if there is one.
	BuildID string
}

// Images yields the images the workspace built, newest first.
func Images(ctx context.Context) iter.Seq2[ImageInfo, error] {
	return list(ctx, apiRequest{method: http.MethodGet, path: []string{"images"}},
		func(page api.ImagePage) ([]ImageInfo, *string) { return page.Images, page.NextCursor })
}

// Verify asks whether the image is valid and built, and builds nothing.
func (i *Image) Verify(ctx context.Context) (ImageVerification, error) {
	c, err := connect(ctx)
	if err != nil {
		return ImageVerification{}, err
	}
	var found api.ImageResolution
	if i.ID != "" {
		found.Image, err = fetch[ImageInfo](ctx, c, apiRequest{method: http.MethodGet, path: []string{"images", i.ID}})
	} else {
		found, err = i.resolve(ctx, c, "images", "resolve")
	}
	if refused, ok := errors.AsType[*APIError](err); ok &&
		(refused.Code == CodeInvalidRequest || refused.Code == CodeUnsupported || refused.Code == CodeNotFound) {
		return ImageVerification{ImageID: i.ID, Reason: refused.Message}, nil
	}
	if err != nil {
		return ImageVerification{}, err
	}
	verified := ImageVerification{ImageID: found.Image.ID, Valid: true, Ready: found.Image.Ready}
	if found.Build != nil {
		verified.BuildID = found.Build.ID.String()
	}
	return verified, nil
}

// Build makes the image ready, printing the build's output when it has to be
// built. An image that cannot be is an ImageBuildError.
func (i *Image) Build(ctx context.Context) (ImageInfo, error) {
	c, err := connect(ctx)
	if err != nil {
		return ImageInfo{}, err
	}
	return i.build(ctx, c)
}

// Delete removes the image from the workspace. The platform refuses while
// something uses it.
func (i *Image) Delete(ctx context.Context) error {
	id := i.ID
	if id == "" {
		found, err := i.Verify(ctx)
		if err != nil {
			return err
		}
		if !found.Valid {
			return &ImageBuildError{Reason: found.Reason}
		}
		id = found.ImageID
	}
	return tell(ctx, apiRequest{method: http.MethodDelete, path: []string{"images", id}})
}

func (i *Image) resolve(ctx context.Context, c platform, path ...string) (api.ImageResolution, error) {
	definition, err := i.definition()
	if err != nil {
		return api.ImageResolution{}, err
	}
	local, err := i.context()
	if err != nil {
		return api.ImageResolution{}, err
	}
	if local != nil {
		var patterns []string
		if local.Include != nil {
			patterns = *local.Include
		}
		files, err := contextFiles(local.Directory, patterns)
		if err != nil {
			return api.ImageResolution{}, err
		}
		digest, err := c.storeFiles(ctx, local.Directory, files)
		if err != nil {
			return api.ImageResolution{}, err
		}
		definition.Context = &api.SourceRef{Sha256: digest}
	}
	return fetch[api.ImageResolution](ctx, c, apiRequest{method: http.MethodPost, path: path, body: definition})
}

func (i *Image) build(ctx context.Context, c platform) (ImageInfo, error) {
	var started api.ImageResolution
	var err error
	if i.ID != "" {
		started, err = fetch[api.ImageResolution](ctx, c, apiRequest{method: http.MethodPost, path: []string{"images", i.ID, "prepare"}})
	} else {
		started, err = i.resolve(ctx, c, "images")
	}
	if refused, ok := errors.AsType[*APIError](err); ok &&
		(refused.Code == CodeInvalidRequest || refused.Code == CodeUnsupported || refused.Code == CodeConflict) {
		return ImageInfo{}, &ImageBuildError{ImageID: i.ID, Reason: refused.Message}
	}
	if err != nil {
		return ImageInfo{}, err
	}
	image := started.Image
	if started.Build == nil {
		if !image.Ready {
			return image, &ImageBuildError{ImageID: image.ID, Reason: "the platform started no build for it"}
		}
		return image, nil
	}
	build, err := c.followBuild(ctx, *started.Build)
	if err != nil {
		return image, err
	}
	if build.Status == api.ImageBuildStatusFailed {
		failed := &ImageBuildError{ImageID: image.ID, BuildID: build.ID.String(), Reason: "the platform gave no reason"}
		if build.Failure != nil {
			failed.Reason = *build.Failure
		}
		return image, failed
	}
	image.Ready = true
	return image, nil
}

func (c platform) followBuild(ctx context.Context, build api.ImageBuild) (api.ImageBuild, error) {
	id := build.ID.String()
	var printed int64
	for build.Status == api.ImageBuildStatusBuilding {
		for entry, err := range c.logs(ctx, LogQuery{After: printed, Follow: true}, "image-builds", id, "logs") {
			if err != nil {
				return build, err
			}
			printed = entry.ID
			if err := printEntry(callOutput(ctx), entry); err != nil {
				return build, err
			}
		}
		var err error
		build, err = retry(ctx, c.reads(), func() (api.ImageBuild, error) {
			return fetch[api.ImageBuild](ctx, c, holding(apiRequest{method: http.MethodGet, path: []string{"image-builds", id}}, maxHold))
		})
		if err != nil {
			return build, err
		}
	}
	return build, nil
}
