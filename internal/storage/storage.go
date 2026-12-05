// Package storage owns object bytes and their metadata: source archives,
// volumes, disks, artifacts, queues and maps. PostgreSQL holds metadata and
// authority; an S3-compatible object store holds the bytes. Each workspace's
// volumes and disks live in a bucket of their own, so a host can be given
// short-lived credentials that reach one workspace alone; a workspace in a
// connected AWS account keeps that bucket in the account.
package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/awsclient"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const (
	uploadURLLifetime   = 15 * time.Minute
	downloadURLLifetime = time.Hour
)

// ErrInvalidDigest means a digest is not 64 lowercase hex characters.
var ErrInvalidDigest error = apitypes.Invalid("invalid sha256 digest")

// Digest is the SHA-256 of an object's bytes.
type Digest [32]byte

// ParseDigest reads a lowercase hex digest.
func ParseDigest(s string) (Digest, error) {
	d, err := hostproto.ParseSHA256(s)
	if err != nil {
		return Digest{}, ErrInvalidDigest
	}
	return d, nil
}

func (d Digest) String() string { return hex.EncodeToString(d[:]) }

// Config locates the object store. With Endpoint, as for Garage or R2,
// requests use path-style addressing; without it they go to AWS S3. The key
// pair is optional; without it the AWS default credential chain applies.
type Config struct {
	Endpoint string
	Region   string
	Bucket   string
	// LayerBucket holds converted image layers, which hosts read through
	// presigned URLs.
	LayerBucket string
	// LayerReplicas maps a region to the bucket there that S3 replication
	// copies LayerBucket to. Hosts in that region read a layer from its copy
	// once images confirmed the copy holds it.
	LayerReplicas   map[string]string
	AccessKeyID     string
	SecretAccessKey string
	Workspaces      WorkspaceBuckets
	// BrowserOrigin is the dashboard's origin. When set, buckets let pages
	// from it send and read presigned requests: uploads, downloads and
	// previews go from the browser to the store, not through the API.
	BrowserOrigin string
	// Links serves download URLs that outlive the server's credentials.
	Links Links
	// DeleteChunk is the most objects one step of the sweep or of a
	// workspace's deletion removes under a prefix: from 1 to
	// DefaultDeleteChunk, the most one S3 listing returns.
	DeleteChunk int32
}

type Storage struct {
	pool        *pgxpool.Pool
	queries     *Queries
	platform    bucketClient
	layers      bucketClient
	replicas    map[string]bucketClient
	config      Config
	buckets     bucketProvider
	connections *compute.Compute
	// mu guards clients, storeOf's clients by account and region, and
	// credentials, each connection's role credentials, which its clients
	// in every region share.
	mu          sync.Mutex
	clients     map[string]bucketClient
	credentials map[uuid.UUID]aws.CredentialsProvider
	orphanAge   time.Duration
}

// NewStorage returns the storage owner over pool and the configured bucket.
// connections reaches the connected accounts whose workspaces keep their
// volumes and disks there.
func NewStorage(pool *pgxpool.Pool, cfg Config, connections *compute.Compute) *Storage {
	var endpoint *string
	if cfg.Endpoint != "" {
		endpoint = aws.String(cfg.Endpoint)
	}
	options := []func(*s3.Options){func(o *s3.Options) { o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient) }}
	if cfg.Workspaces.Provider == ProviderAWS {
		options = append(options, expectOwner(cfg.Workspaces.AccountID))
	}
	client := s3.New(s3.Options{
		Region:       cfg.Region,
		BaseEndpoint: endpoint,
		UsePathStyle: cfg.Endpoint != "",
		Credentials:  credentialProvider(cfg),
		// Only send checksums the request asks for; S3-compatible stores
		// differ in their support for the SDK's default trailing checksums.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}, options...)
	platform := bucketClient{name: cfg.Bucket, region: cfg.Region, client: client, presign: s3.NewPresignClient(client)}
	layers := platform
	layers.name = cfg.LayerBucket
	replicas := make(map[string]bucketClient, len(cfg.LayerReplicas))
	for region, bucket := range cfg.LayerReplicas {
		regional := s3.New(client.Options(), func(o *s3.Options) { o.Region = region })
		replicas[region] = bucketClient{name: bucket, region: region, client: regional, presign: s3.NewPresignClient(regional)}
	}
	return &Storage{
		pool: pool, queries: New(pool), platform: platform, layers: layers, replicas: replicas, config: cfg,
		buckets: newBucketProvider(cfg), connections: connections, clients: map[string]bucketClient{},
		credentials: map[uuid.UUID]aws.CredentialsProvider{}, orphanAge: orphanAge,
	}
}

// UploadTarget is a presigned request that stores an object's bytes.
type UploadTarget struct {
	URL       string
	Method    string
	Headers   map[string]string
	ExpiresAt time.Time
}

// SourceUpload is the state of a source archive after registration.
type SourceUpload struct {
	// Present means the archive is stored and recorded for the workspace.
	Present bool
	// Upload is set when the archive must be uploaded and registered again.
	Upload *UploadTarget
}

func sourceKey(workspace identity.WorkspaceID, digest Digest) string {
	return fmt.Sprintf("workspaces/%s/sources/%s.zip", workspace, digest)
}

// RegisterSource records the archive with digest and size for workspace
// when the object store holds it, and otherwise returns a presigned upload.
// The upload request carries the digest, so the store rejects other bytes.
func (s *Storage) RegisterSource(ctx context.Context, workspace identity.WorkspaceID, digest Digest, size int64) (SourceUpload, error) {
	_, err := s.queries.SourceObjectSize(ctx, SourceObjectSizeParams{WorkspaceID: uuid.UUID(workspace), Sha256: digest[:]})
	if err == nil {
		return SourceUpload{Present: true}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return SourceUpload{}, fmt.Errorf("read source object: %w", err)
	}

	key := sourceKey(workspace, digest)
	checksum := base64.StdEncoding.EncodeToString(digest[:])
	stored, err := head(ctx, s.platform, key)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return SourceUpload{}, err
	}
	if err == nil && stored.Size == size && (stored.SHA256 == "" || stored.SHA256 == checksum) {
		if err := s.queries.InsertSourceObject(ctx, InsertSourceObjectParams{
			WorkspaceID: uuid.UUID(workspace), Sha256: digest[:], SizeBytes: size,
		}); err != nil {
			return SourceUpload{}, fmt.Errorf("record source object: %w", err)
		}
		return SourceUpload{Present: true}, nil
	}

	lifetime, err := s.signedLifetime(ctx, s.platform.client, uploadURLLifetime)
	if err != nil {
		return SourceUpload{}, err
	}
	req, err := s.platform.presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket:         aws.String(s.platform.name),
		Key:            aws.String(key),
		ContentLength:  aws.Int64(size),
		ContentType:    aws.String("application/zip"),
		ChecksumSHA256: aws.String(checksum),
	}, s3.WithPresignExpires(lifetime))
	if err != nil {
		return SourceUpload{}, fmt.Errorf("presign source upload: %w", err)
	}
	headers := map[string]string{}
	for name, values := range req.SignedHeader {
		if len(values) > 0 && http.CanonicalHeaderKey(name) != "Host" {
			headers[name] = values[0]
		}
	}
	return SourceUpload{Upload: &UploadTarget{
		URL: req.URL, Method: req.Method, Headers: headers, ExpiresAt: time.Now().Add(lifetime),
	}}, nil
}

// StoreSource stores an archive the server assembled as a source of
// workspace and returns its digest. Clients upload theirs through
// RegisterSource.
func (s *Storage) StoreSource(ctx context.Context, workspace identity.WorkspaceID, archive []byte) (Digest, error) {
	digest := Digest(sha256.Sum256(archive))
	size := int64(len(archive))
	if _, err := s.platform.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.platform.name), Key: aws.String(sourceKey(workspace, digest)),
		Body: bytes.NewReader(archive), ContentLength: aws.Int64(size), ContentType: aws.String("application/zip"),
		ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(digest[:])),
	}); err != nil {
		return Digest{}, fmt.Errorf("store source: %w", err)
	}
	if err := s.queries.InsertSourceObject(ctx, InsertSourceObjectParams{
		WorkspaceID: uuid.UUID(workspace), Sha256: digest[:], SizeBytes: size,
	}); err != nil {
		return Digest{}, fmt.Errorf("record source object: %w", err)
	}
	return digest, nil
}

// SourceURL is a presigned GET for a workspace's source archive.
func (s *Storage) SourceURL(ctx context.Context, workspace identity.WorkspaceID, digest Digest) (string, error) {
	lifetime, err := s.signedLifetime(ctx, s.platform.client, downloadURLLifetime)
	if err != nil {
		return "", err
	}
	req, err := s.platform.presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(s.platform.name),
		Key:    aws.String(sourceKey(workspace, digest)),
	}, s3.WithPresignExpires(lifetime))
	if err != nil {
		return "", fmt.Errorf("presign source download: %w", err)
	}
	return req.URL, nil
}
