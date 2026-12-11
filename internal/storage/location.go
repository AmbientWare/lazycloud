package storage

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/identity"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

// ErrNoRegion refuses an AWS S3 bucket that names no region, since its
// address depends on one.
var ErrNoRegion = errors.New("an AWS S3 bucket needs a region")

// Location is a bucket's address as hosts receive it.
type Location struct {
	Endpoint  string
	Region    string
	Bucket    string
	PathStyle bool
}

// locate resolves a bucket's address: at endpoint, such as Garage's, R2's or
// MinIO's, or without one AWS S3 in region. Requests name the bucket in the
// host name unless pathStyle, or the name holds a dot: TLS certificates
// cover one subdomain label, so a dotted bucket's host name fails
// verification.
func locate(endpoint, region, bucket string, pathStyle bool) (Location, error) {
	if endpoint == "" {
		if region == "" {
			return Location{}, ErrNoRegion
		}
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	return Location{Endpoint: endpoint, Region: region, Bucket: bucket, PathStyle: pathStyle || strings.Contains(bucket, ".")}, nil
}

// forward is the host:port requests for the bucket go to, as a host forwards
// a container's connections there. A host name without TLS has none: nothing
// in such a connection says which name it was opened for. Nor has an IPv6
// address: a host forwards what its containers send over IPv4.
func (l Location) forward() (string, bool, error) {
	endpoint, err := url.Parse(l.Endpoint)
	if err != nil || endpoint.Hostname() == "" {
		return "", false, fmt.Errorf("storage endpoint %q names no host", l.Endpoint)
	}
	host, port := endpoint.Hostname(), endpoint.Port()
	if !l.PathStyle {
		host = l.Bucket + "." + host
	}
	if address, err := netip.ParseAddr(host); err != nil && endpoint.Scheme != "https" || err == nil && !address.Is4() {
		return "", false, nil
	}
	if port == "" {
		port = "80"
		if endpoint.Scheme == "https" {
			port = "443"
		}
	}
	return net.JoinHostPort(host, port), true, nil
}

func (b bucketClient) endpoints() ([]string, error) {
	o := b.client.Options()
	location, err := locate(aws.ToString(o.BaseEndpoint), b.region, b.name, o.UsePathStyle)
	if err != nil {
		return nil, fmt.Errorf("locate bucket %s: %w", b.name, err)
	}
	forward, ok, err := location.forward()
	if err != nil || !ok {
		return nil, err
	}
	return []string{forward}, nil
}

// PlatformEndpoints lists where the platform's own bucket answers, which the
// URLs it signs for artifacts name. It reads only configuration. A server
// without a bucket has none.
func (s *Storage) PlatformEndpoints() ([]string, error) {
	if s.platform.name == "" {
		return nil, nil
	}
	return s.platform.endpoints()
}

// WorkspaceEndpoints lists where the workspace's bucket answers, which the
// URLs signed for its volume files name, whether or not the bucket exists
// yet. A server that makes no workspace buckets has none.
func (s *Storage) WorkspaceEndpoints(ctx context.Context, workspace identity.WorkspaceID) ([]string, error) {
	store, _, err := s.workspaceBucket(ctx, workspace)
	if errors.Is(err, ErrBucketsUnconfigured) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return store.endpoints()
}

// CloudBucketLocation is the address of a user's bucket, path-style as its
// spec forces.
func CloudBucketLocation(b apitypes.CloudBucketSpec) (Location, error) {
	return locate(pick.Value(b.Endpoint), pick.Value(b.Region), b.Bucket, b.ForcePathStyle != nil && *b.ForcePathStyle)
}
