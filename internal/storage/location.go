package storage

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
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

// Host is the host name requests for the bucket go to.
func (l Location) Host() (string, error) {
	endpoint, err := url.Parse(l.Endpoint)
	if err != nil || endpoint.Hostname() == "" {
		return "", fmt.Errorf("storage endpoint %q names no host", l.Endpoint)
	}
	if l.PathStyle {
		return endpoint.Hostname(), nil
	}
	return l.Bucket + "." + endpoint.Hostname(), nil
}

// PlatformHosts lists the host names the platform's own bucket answers at,
// which the URLs it signs for artifacts, sources and snapshots name. A
// server without a bucket has none.
func (s *Storage) PlatformHosts() ([]string, error) {
	if s.platform.name == "" {
		return nil, nil
	}
	o := s.platform.client.Options()
	location, err := locate(aws.ToString(o.BaseEndpoint), s.platform.region, s.platform.name, o.UsePathStyle)
	if err != nil {
		return nil, fmt.Errorf("locate the platform bucket: %w", err)
	}
	host, err := location.Host()
	if err != nil {
		return nil, err
	}
	return []string{host}, nil
}

// CloudBucketLocation is the address of a user's bucket, path-style as its
// spec forces.
func CloudBucketLocation(b apitypes.CloudBucketSpec) (Location, error) {
	return locate(pick.Value(b.Endpoint), pick.Value(b.Region), b.Bucket, b.ForcePathStyle != nil && *b.ForcePathStyle)
}
