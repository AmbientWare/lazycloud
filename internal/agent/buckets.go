package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/AmbientWare/lazycloud/internal/awsclient"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

const bucketCheckWait = 10 * time.Second

// checkBucket refuses a bucket that does not exist or is in another region.
// GeeseFS mounts either and then retries each file operation for minutes. It
// reports every other failure itself.
func checkBucket(ctx context.Context, b *hostproto.CloudBucket) error {
	ctx, cancel := context.WithTimeout(ctx, bucketCheckWait)
	defer cancel()
	client := s3.New(s3.Options{
		Region: b.GetRegion(), BaseEndpoint: aws.String(b.GetEndpoint()), UsePathStyle: b.GetForcePathStyle(),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: b.GetAccessKeyId(), SecretAccessKey: b.GetSecretAccessKey()}, nil
		}),
	}, func(o *s3.Options) { o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient) })
	_, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(b.GetBucket()), Prefix: aws.String(b.GetPrefix()), MaxKeys: aws.Int32(1)})
	if err == nil {
		return nil
	}
	var refused smithy.APIError
	if errors.As(err, &refused) && refused.ErrorCode() == "NoSuchBucket" {
		return tell(reasonf("cloud bucket %s does not exist", b.GetBucket()), err)
	}
	var answer *awshttp.ResponseError
	if errors.As(err, &answer) {
		if region := answer.HTTPResponse().Header.Get("X-Amz-Bucket-Region"); region != "" && region != b.GetRegion() {
			return tell(reasonf("cloud bucket %s is in region %s, not %s", b.GetBucket(), region, b.GetRegion()), err)
		}
	}
	return nil
}

func (v *volumes) mountKeys(name string) string {
	return filepath.Join(v.a.cfg.StateDir, "storage", "buckets", name)
}

func (v *volumes) bucketSpec(name string, group []*hostproto.VolumeMount) (mountSpec, []string, error) {
	b := group[0].GetCloudBucket()
	if b.GetBucket() == "" || b.GetEndpoint() == "" || b.GetAccessKeyId() == "" || b.GetSecretAccessKey() == "" {
		return mountSpec{}, nil, fmt.Errorf("cloud bucket at %s needs a bucket, an endpoint and keys", group[0].GetMountPath())
	}
	shared, readOnly := b.GetPrefix(), true
	for _, s := range group {
		shared = sharedDirs(shared, s.GetCloudBucket().GetPrefix())
		readOnly = readOnly && s.GetReadOnly()
	}
	dirs := make([]string, len(group))
	for i, s := range group {
		dirs[i] = strings.TrimPrefix(s.GetCloudBucket().GetPrefix(), shared)
	}
	creds := v.mountKeys(name)
	if err := writeCredentials(creds, processCredentials{Version: 1, AccessKeyID: b.GetAccessKeyId(), SecretAccessKey: b.GetSecretAccessKey()}, false); err != nil {
		return mountSpec{}, nil, err
	}
	return mountSpec{
		what: "the mount of cloud bucket " + b.GetBucket(), creds: creds, source: b.GetBucket() + ":" + shared, endpoint: b.GetEndpoint(), region: b.GetRegion(),
		pathStyle: b.GetForcePathStyle(), readOnly: readOnly, usersBucket: true,
	}, dirs, nil
}

func sharedDirs(a, b string) string {
	n := 0
	for i := 0; i < min(len(a), len(b)) && a[i] == b[i]; i++ {
		if a[i] == '/' {
			n = i + 1
		}
	}
	return a[:n]
}
