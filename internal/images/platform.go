package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/database"
	"github.com/AmbientWare/lazycloud/internal/imagefs"
	"github.com/AmbientWare/lazycloud/internal/pick"
	"github.com/AmbientWare/lazycloud/internal/platformimages"
	"github.com/AmbientWare/lazycloud/internal/telemetry"
)

const (
	// PlatformConverted is the ChannelImageBuild key a platform image
	// conversion announces its outcome on.
	PlatformConverted         = "platform-images"
	platformConversionTimeout = 15 * time.Minute
	platformLease             = time.Minute
	platformTransientRetry    = 30 * time.Second
	platformFailureRetry      = 10 * time.Minute
	maxPlatformImageBytes     = 4 << 30
	platformLayerParallelism  = 2
	platformPullWindow        = 30 * time.Minute
	platformTransferAttempts  = 3
)

// ErrServerDisk means the server could not create the files a platform
// image conversion keeps on its own disk: its temporary directory is
// missing, read-only or full. Only the server's deployment fixes it, so it
// is recorded as a failure hosts see and retried after
// platformFailureRetry, like a failure of the image.
var ErrServerDisk = errors.New("the server cannot write platform image conversion files")

// PlatformPull is how a host runs one platform image it named: Pull once
// the image is converted, or Failure when it cannot be. With neither the
// image is converting, or waits for ConvertPlatformImage to convert it.
type PlatformPull struct {
	Reference    string
	Architecture string
	Pull         *Pull
	Failure      string
	// RetryAt is when a recorded failure may be converted again; zero for
	// a reference no conversion accepts.
	RetryAt time.Time
	// Traceparent is the trace of the conversion last claimed.
	Traceparent string
}

// PlatformPulls returns how host pulls each of references, the platform
// images its agent named, for the host's architecture. A reference that
// is not a public image by digest is a Failure.
func (i *Images) PlatformPulls(ctx context.Context, host compute.HostID, references []string) ([]PlatformPull, error) {
	if len(references) == 0 {
		return nil, nil
	}
	rows, err := i.queries.PlatformImages(ctx, PlatformImagesParams{Host: uuid.UUID(host), Refs: references})
	if err != nil {
		return nil, fmt.Errorf("read platform images: %w", err)
	}
	architecture := pick.Value(rows[0].HostArchitecture)
	if architecture == "" {
		return nil, fmt.Errorf("read platform images: host %s does not exist", uuid.UUID(host))
	}
	byReference := make(map[string]PlatformImagesRow, len(rows))
	for _, row := range rows {
		if row.Reference != nil {
			byReference[*row.Reference] = row
		}
	}
	out := make([]PlatformPull, len(references))
	for n, reference := range references {
		out[n] = PlatformPull{Reference: reference, Architecture: architecture}
		if _, err := i.platformSource(reference); err != nil {
			out[n].Failure = err.Error()
			continue
		}
		row := byReference[reference]
		out[n].Traceparent = pick.Value(row.Traceparent)
		switch {
		case row.Converted:
			pull, err := i.pull(ctx, *row.Mirror, architecture, platformPullWindow)
			if err != nil {
				return nil, err
			}
			out[n].Pull = &pull
		case failureStands(row.Failure, row.FailureTransient, row.FailedAt):
			out[n].Failure, out[n].RetryAt = *row.Failure, row.FailedAt.Add(platformFailureRetry)
		}
	}
	return out, nil
}

func failureStands(failure *string, transient *bool, at *time.Time) bool {
	return failure != nil && at != nil && !*transient && time.Since(*at) < platformFailureRetry
}

// PlatformImagePull is how host pulls reference, a platform image the
// server starts a container from: the managed Python image or a database
// engine. An image still converting is a PlatformWaitError, and one that
// cannot be converted a ConversionError.
func (i *Images) PlatformImagePull(ctx context.Context, host compute.HostID, reference string) (Pull, error) {
	pulls, err := i.PlatformPulls(ctx, host, []string{reference})
	if err != nil {
		return Pull{}, err
	}
	switch p := pulls[0]; {
	case p.Pull != nil:
		return *p.Pull, nil
	case p.Failure != "":
		return Pull{}, &ConversionError{Reason: p.Failure}
	default:
		return Pull{}, &PlatformWaitError{Reference: reference, Architecture: p.Architecture, Traceparent: p.Traceparent}
	}
}

// PlatformCopies returns the converted platform image copies among
// mirrors, images the host's containers run, with the reference each
// copies. Others are left out.
func (i *Images) PlatformCopies(ctx context.Context, mirrors []string) ([]PlatformPull, error) {
	if len(mirrors) == 0 {
		return nil, nil
	}
	rows, err := i.queries.PlatformImages(ctx, PlatformImagesParams{Mirrors: mirrors})
	if err != nil {
		return nil, fmt.Errorf("read platform image copies: %w", err)
	}
	var out []PlatformPull
	for _, row := range rows {
		if row.Converted {
			out = append(out, PlatformPull{
				Reference: *row.Reference, Architecture: *row.Architecture,
				Pull: &Pull{Reference: *row.Mirror, Platform: "linux/" + *row.Architecture},
			})
		}
	}
	return out, nil
}

func (i *Images) fromPlatformRegistry(ctx context.Context, dockerfile, architecture string) (string, []string, error) {
	lines := strings.Split(dockerfile, "\n")
	named := map[string][]int{}
	for n, line := range lines {
		for _, reference := range platformimages.Builds() {
			if line == "FROM "+reference || strings.HasPrefix(line, "FROM "+reference+" ") || strings.HasPrefix(line, "COPY --from="+reference+" ") {
				named[reference] = append(named[reference], n)
			}
		}
	}
	if len(named) == 0 {
		return dockerfile, nil, nil
	}
	rows, err := i.queries.PlatformSources(ctx, PlatformSourcesParams{
		Refs: slices.Sorted(maps.Keys(named)), Architecture: architecture,
	})
	if err != nil {
		return "", nil, fmt.Errorf("read platform image copies: %w", err)
	}
	copies := make([]string, len(rows))
	for n, row := range rows {
		switch {
		case row.Mirror != nil:
		case failureStands(row.Failure, row.FailureTransient, row.FailedAt):
			return "", nil, &ConversionError{Reason: *row.Failure}
		default:
			return "", nil, &PlatformWaitError{Reference: row.Reference, Architecture: architecture, Traceparent: pick.Value(row.Traceparent)}
		}
		copies[n] = *row.Mirror
		for _, line := range named[row.Reference] {
			lines[line] = strings.Replace(lines[line], row.Reference, *row.Mirror, 1)
		}
	}
	return strings.Join(lines, "\n"), copies, nil
}

func (i *Images) platformSource(reference string) (name.Digest, error) {
	var options []name.Option
	if strings.HasPrefix(reference, i.config.Registry+"/") {
		options = i.config.platformNames()
	}
	parsed, err := name.NewDigest(reference, options...)
	if err != nil {
		return name.Digest{}, apitypes.Invalid("platform image %q is not an image by digest", reference)
	}
	host := parsed.RegistryStr()
	if host == i.config.Registry {
		if _, workload := i.config.repositoryOf(reference); workload {
			return name.Digest{}, apitypes.Invalid("platform image %s is a workload image", reference)
		}
		return parsed, nil
	}
	if err := checkRegistryHost(host); err != nil {
		return name.Digest{}, err
	}
	return parsed, nil
}

type platformConversion struct {
	reference, architecture string
	token                   uuid.UUID
}

// ConvertPlatformImage converts reference, a platform image, for
// architecture unless it is converted, another replica's conversion holds
// its lease, or its last attempt failed within the retry period. The
// outcome is recorded and announced on ChannelImageBuild under
// PlatformConverted. A failure of the image is a ConversionError.
func (i *Images) ConvertPlatformImage(ctx context.Context, reference, architecture string) error {
	return i.convertPlatformImage(ctx, reference, architecture, platformLease)
}

func (i *Images) convertPlatformImage(ctx context.Context, reference, architecture string, lease time.Duration) error {
	source, err := i.platformSource(reference)
	if err != nil {
		return err
	}
	c := platformConversion{reference: reference, architecture: architecture, token: uuid.New()}
	claimed, err := i.queries.ClaimPlatformImage(ctx, ClaimPlatformImageParams{
		Reference: reference, Architecture: architecture, Token: c.token, LeaseSeconds: lease.Seconds(),
		TransientRetrySeconds: platformTransientRetry.Seconds(), FailureRetrySeconds: platformFailureRetry.Seconds(),
		Traceparent: telemetry.StoredTraceParent(ctx),
	})
	trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("lazycloud.claimed", err == nil))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("claim platform image: %w", err)
	}
	if claimed.Converted {
		return pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error { return c.finish(ctx, tx, *claimed.Mirror) })
	}
	convertCtx, cancel := context.WithTimeout(ctx, platformConversionTimeout)
	defer cancel()
	renewCtx, lost := context.WithCancelCause(convertCtx)
	var renewals sync.WaitGroup
	renewals.Go(func() { i.renewPlatform(renewCtx, lost, c, lease) })
	err = i.convertPlatform(renewCtx, source, c)
	lost(nil)
	renewals.Wait()
	if err == nil {
		return nil
	}
	var unconvertible *ConversionError
	transient := !errors.As(err, &unconvertible) && apitypes.CodeOf(err) != apitypes.InvalidRequest && !errors.Is(err, ErrServerDisk)
	record := context.WithoutCancel(ctx)
	failed := pgx.BeginFunc(record, i.pool, func(tx pgx.Tx) error {
		if err := i.queries.WithTx(tx).FailPlatformImage(record, FailPlatformImageParams{
			Reference: reference, Architecture: architecture, Token: c.token, Failure: database.TruncateTail(err.Error(), maxFailureBytes), Transient: transient,
		}); err != nil {
			return fmt.Errorf("record platform image failure: %w", err)
		}
		return database.Notify(record, tx, database.ChannelImageBuild, PlatformConverted)
	})
	return errors.Join(fmt.Errorf("convert platform image %s: %w", reference, err), failed)
}

var errLeaseLost = errors.New("another owner took the conversion's lease")

func (i *Images) renewPlatform(ctx context.Context, lost context.CancelCauseFunc, c platformConversion, lease time.Duration) {
	ticker := time.NewTicker(lease / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		n, err := i.queries.RenewPlatformImage(ctx, RenewPlatformImageParams{
			Reference: c.reference, Architecture: c.architecture, Token: c.token, LeaseSeconds: lease.Seconds(),
		})
		if err == nil && n == 0 {
			lost(errLeaseLost)
			return
		}
	}
}

func (c platformConversion) finish(ctx context.Context, tx pgx.Tx, mirror string) error {
	if err := New(tx).FinishPlatformImage(ctx, FinishPlatformImageParams{
		Reference: c.reference, Architecture: c.architecture, Token: c.token, Mirror: mirror,
	}); err != nil {
		return fmt.Errorf("record platform image: %w", err)
	}
	return database.Notify(ctx, tx, database.ChannelImageBuild, PlatformConverted)
}

func (i *Images) convertPlatform(ctx context.Context, source name.Digest, c platformConversion) (err error) {
	sourceAuth, _, err := i.registryLogin(ctx, source.RegistryStr())
	if err != nil {
		return err
	}
	img, err := remote.Image(source, remote.WithContext(ctx), remote.WithAuth(sourceAuth.authenticator()), remote.WithTransport(i.resolver.transport),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: c.architecture}))
	if err != nil {
		return registryError(c.reference, err)
	}
	layers, err := imageLayers(c.reference, img, c.architecture)
	var rejected *apitypes.Error
	if errors.As(err, &rejected) && rejected.Code == apitypes.InvalidRequest {
		return &ConversionError{Reason: rejected.Message}
	}
	if err != nil {
		return err
	}
	var size int64
	for _, l := range layers {
		size += l.size
	}
	if size > maxPlatformImageBytes {
		return &ConversionError{Reason: fmt.Sprintf("%s has %d bytes of layers, more than %d", c.reference, size, int64(maxPlatformImageBytes))}
	}
	digest, err := img.Digest()
	if err != nil {
		return fmt.Errorf("digest %s: %w", c.reference, err)
	}
	repository := i.config.Repository + "/platform/" + strings.ReplaceAll(hostOf(source.Context()), ":", "-") + "/" + source.RepositoryStr()
	mirror := i.config.Registry + "/" + repository + "@" + digest.String()
	auth, err := i.login.auth(ctx)
	if err != nil {
		return err
	}
	target, err := name.NewDigest(mirror, i.config.platformNames()...)
	if err != nil {
		return fmt.Errorf("mirror reference %q: %w", mirror, err)
	}
	if _, err := remote.Head(target, remote.WithContext(ctx), remote.WithAuth(auth.authenticator()), remote.WithTransport(i.resolver.transport)); err != nil {
		copyCtx, span := telemetry.Start(ctx, "images.copy_platform_image", trace.WithAttributes(attribute.Int64("lazycloud.bytes", size)))
		err = i.retryPlatform(copyCtx, func() error {
			return remote.Write(target, img, remote.WithContext(copyCtx), remote.WithAuth(auth.authenticator()), remote.WithTransport(i.resolver.transport))
		})
		telemetry.Fail(span, err)
		if err != nil {
			return fmt.Errorf("%w: copy %s into the platform registry: %w", ErrRegistryUnavailable, c.reference, err)
		}
	}
	pushed := publication{reference: mirror, owner: c.token, deadline: time.Now().Add(platformConversionTimeout), layers: layers}
	defer func() { err = errors.Join(err, i.endUploads(context.WithoutCancel(ctx), c.token)) }()
	offers, err := i.platformRound(ctx, c, pushed, nil, nil)
	if err != nil || len(offers) == 0 {
		return err
	}
	dir, err := os.MkdirTemp("", "lazycloud-platform-")
	if err != nil {
		return fmt.Errorf("%w: create conversion directory: %w", ErrServerDisk, err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	blobBytes := make(map[string]int64, len(layers))
	for _, l := range layers {
		blobBytes[l.blob] = l.size
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.Int("lazycloud.layers", len(layers)), attribute.Int("lazycloud.layers_converted", len(offers)))
	files, err := i.convertPlatformLayers(ctx, target, auth, dir, offers, blobBytes)
	if err != nil {
		return err
	}
	sizes := make([]ConvertedLayer, 0, len(files))
	for blob, f := range files {
		sizes = append(sizes, ConvertedLayer{Blob: blob, DataBytes: f.DataBytes, IndexBytes: int64(len(f.Index))})
	}
	if offers, err = i.platformRound(ctx, c, pushed, nil, sizes); err != nil || len(offers) == 0 {
		return err
	}
	uploads, err := i.presignUploads(ctx, offers)
	if err != nil {
		return err
	}
	uploaded, err := i.uploadPlatformLayers(ctx, uploads, files)
	if err != nil {
		return err
	}
	converted, failure, err := i.checkConversions(ctx, pushed, uploaded)
	if err != nil {
		return err
	}
	if failure != "" {
		return &ConversionError{Reason: failure}
	}
	publishCtx, publish := telemetry.Start(ctx, "images.publish_platform_image")
	offers, err = i.platformRound(publishCtx, c, pushed, converted, nil)
	telemetry.Fail(publish, err)
	if err != nil {
		return err
	}
	if len(offers) > 0 {
		return fmt.Errorf("%d layers of %s are still not converted", len(offers), c.reference)
	}
	return nil
}

func (i *Images) platformRound(ctx context.Context, c platformConversion, pushed publication, converted []RecordLayerParams, sizes []ConvertedLayer) ([]offer, error) {
	var offers []offer
	var failure string
	err := pgx.BeginFunc(ctx, i.pool, func(tx pgx.Tx) error {
		var err error
		offers, failure, err = i.recordLayers(ctx, i.queries.WithTx(tx), pushed, converted, sizes)
		if err != nil || failure != "" || len(offers) > 0 {
			return err
		}
		return c.finish(ctx, tx, pushed.reference)
	})
	if err != nil {
		return nil, fmt.Errorf("record platform image layers: %w", err)
	}
	if failure != "" {
		return nil, &ConversionError{Reason: failure}
	}
	return offers, nil
}

func (i *Images) convertPlatformLayers(ctx context.Context, image name.Digest, auth *Auth, dir string, offers []offer, blobBytes map[string]int64) (map[string]*imagefs.ConvertedFile, error) {
	out := make([]*imagefs.ConvertedFile, len(offers))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(platformLayerParallelism)
	for n, o := range offers {
		g.Go(func() error {
			blob := image.Context().Digest(o.blob)
			layerCtx, span := telemetry.Start(ctx, "images.convert_layer", trace.WithAttributes(
				attribute.String(telemetry.AttrLayer, o.diffID), attribute.Int64("lazycloud.bytes", blobBytes[o.blob])))
			err := i.retryPlatform(layerCtx, func() error {
				l, err := i.convertPlatformLayer(layerCtx, blob, auth, dir, o.diffID, blobBytes[o.blob])
				out[n] = l
				return err
			})
			telemetry.Fail(span, err)
			if err != nil {
				return fmt.Errorf("convert layer %s: %w", o.blob, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	files := make(map[string]*imagefs.ConvertedFile, len(offers))
	for n, o := range offers {
		files[o.blob] = out[n]
	}
	return files, nil
}

func (i *Images) convertPlatformLayer(ctx context.Context, blob name.Digest, auth *Auth, dir, diffID string, size int64) (*imagefs.ConvertedFile, error) {
	fetchCtx, fetch := telemetry.Start(ctx, "images.download_layer")
	path, mediaType, err := i.fetchPlatformBlob(fetchCtx, blob, auth, dir, size)
	telemetry.Fail(fetch, err)
	if err != nil {
		return nil, err
	}
	ctx, convert := telemetry.Start(ctx, "images.convert_layer_data")
	defer convert.End()
	defer func() { _ = os.Remove(path) }()
	layer, err := tarball.LayerFromFile(path, tarball.WithMediaType(mediaType))
	if err != nil {
		return nil, fmt.Errorf("open layer %s: %w", blob.DigestStr(), err)
	}
	uncompressed, err := layer.Uncompressed()
	if err != nil {
		return nil, fmt.Errorf("open layer %s: %w", blob.DigestStr(), err)
	}
	defer func() { _ = uncompressed.Close() }()
	l, err := imagefs.ConvertFile(ctx, uncompressed, dir, imagefs.Digest(diffID))
	switch {
	case errors.Is(err, imagefs.ErrInvalidLayer):
		return nil, &ConversionError{Reason: fmt.Sprintf("layer %s: %v", blob.DigestStr(), err)}
	case errors.Is(err, imagefs.ErrDataFile):
		return nil, fmt.Errorf("%w: %w", ErrServerDisk, err)
	case err != nil:
		return nil, fmt.Errorf("convert layer: %w", err)
	}
	return l, nil
}

func (i *Images) fetchPlatformBlob(ctx context.Context, blob name.Digest, auth *Auth, dir string, size int64) (string, types.MediaType, error) {
	layer, err := remote.Layer(blob, remote.WithContext(ctx), remote.WithAuth(auth.authenticator()), remote.WithTransport(i.resolver.transport))
	if err != nil {
		return "", "", fmt.Errorf("%w: read layer %s: %w", ErrRegistryUnavailable, blob.DigestStr(), err)
	}
	mediaType, err := layer.MediaType()
	if err != nil {
		return "", "", fmt.Errorf("%w: read layer %s: %w", ErrRegistryUnavailable, blob.DigestStr(), err)
	}
	body, err := layer.Compressed()
	if err != nil {
		return "", "", fmt.Errorf("%w: read layer %s: %w", ErrRegistryUnavailable, blob.DigestStr(), err)
	}
	defer func() { _ = body.Close() }()
	file, err := os.CreateTemp(dir, "blob-*")
	if err != nil {
		return "", "", fmt.Errorf("%w: create layer blob file: %w", ErrServerDisk, err)
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(body, size+1))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	got := "sha256:" + hex.EncodeToString(hash.Sum(nil))
	switch {
	case err != nil:
		err = fmt.Errorf("%w: download layer %s: %w", ErrRegistryUnavailable, blob.DigestStr(), err)
	case n != size || got != blob.DigestStr():
		err = fmt.Errorf("%w: the registry sent %d bytes holding %s for layer %s of %d bytes", ErrRegistryUnavailable, n, got, blob.DigestStr(), size)
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return "", "", err
	}
	return file.Name(), mediaType, nil
}

func (i *Images) uploadPlatformLayers(ctx context.Context, uploads []LayerUpload, files map[string]*imagefs.ConvertedFile) ([]UploadedLayer, error) {
	for _, u := range uploads {
		if files[u.Blob] == nil || u.Index == "" {
			return nil, fmt.Errorf("layer %s has no converted data or no upload", u.Blob)
		}
	}
	out := make([]UploadedLayer, len(uploads))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(platformLayerParallelism)
	for n, u := range uploads {
		l := files[u.Blob]
		g.Go(func() error {
			uploadCtx, span := telemetry.Start(ctx, "images.upload_layer", trace.WithAttributes(
				attribute.String(telemetry.AttrLayer, u.DiffID), attribute.Int64("lazycloud.bytes", l.DataBytes+int64(len(l.Index)))))
			etags, err := l.Upload(uploadCtx, i.transfer, u.DataParts, u.PartBytes, u.Index, i.retryPlatform)
			telemetry.Fail(span, err)
			if err != nil {
				return fmt.Errorf("upload layer %s: %w", u.Blob, err)
			}
			out[n] = UploadedLayer{Blob: u.Blob, ETags: etags}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

func (i *Images) retryPlatform(ctx context.Context, fn func() error) error {
	final := func(err error) bool {
		var unconvertible *ConversionError
		return errors.As(err, &unconvertible) || errors.Is(err, ErrServerDisk)
	}
	return imagefs.Retry(ctx, platformTransferAttempts, i.config.PlatformTransferBackoff, final, fn)
}
