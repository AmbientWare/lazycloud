package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/AmbientWare/lazycloud/internal/awsclient"
)

type BucketProvider string

const (
	// ProviderGarage uses the Garage admin API: a bucket per workspace and an
	// expiring key allowed on that bucket alone.
	ProviderGarage BucketProvider = "garage"
	// ProviderAWS uses S3 buckets and STS AssumeRole with a session policy
	// limited to the workspace bucket.
	ProviderAWS BucketProvider = "aws"
)

// WorkspaceBuckets configures the buckets that hold volumes and disks.
type WorkspaceBuckets struct {
	Provider BucketProvider
	// Prefix starts every workspace bucket name (bucketName), at most
	// maxPrefix characters. A connection role manages only the buckets
	// named <prefix>-<its account id>-*.
	Prefix string
	// AccountID is the platform's 12-digit account id, which names its
	// workspace buckets.
	AccountID        string
	GarageAdminURL   string
	GarageAdminToken string
	// RoleARN is the role STS issues host credentials for. Its permissions
	// must cover every platform workspace bucket; the session policy
	// narrows them.
	RoleARN string
}

// ErrBucketsUnconfigured means volumes and disks were used on a server
// without a workspace bucket provider for the workspace's account.
var ErrBucketsUnconfigured = errors.New("workspace buckets are not configured")

const grantLifetime = time.Hour

// Grant is a credential that reaches one workspace bucket until ExpiresAt.
type Grant struct {
	Location
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	ExpiresAt       time.Time
}

type bucketProvider interface {
	ensureBucket(ctx context.Context, store bucketClient) error
	// issue returns a credential for bucket alone, or with readPrefix one
	// that reads the objects under it, or the bucket where the store cannot
	// scope a key to a prefix. revocable means the key must be deleted after
	// it expires.
	issue(ctx context.Context, bucket, readPrefix, name string, lifetime time.Duration) (creds aws.Credentials, revocable bool, err error)
	revoke(ctx context.Context, accessKeyID string) error
}

func newBucketProvider(cfg Config) bucketProvider {
	switch cfg.Workspaces.Provider {
	case ProviderGarage:
		return &garageBuckets{admin: NewGarageAdmin(cfg.Workspaces.GarageAdminURL, cfg.Workspaces.GarageAdminToken), platformKey: cfg.AccessKeyID}
	case ProviderAWS:
		client := sts.New(sts.Options{Region: cfg.Region, Credentials: credentialProvider(cfg)},
			func(o *sts.Options) { o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient) })
		role := cfg.Workspaces.RoleARN
		return &awsBuckets{account: cfg.Workspaces.AccountID, assume: func(ctx context.Context, session, policy string, lifetime time.Duration) (aws.Credentials, error) {
			creds, err := stscreds.NewAssumeRoleProvider(client, role, func(o *stscreds.AssumeRoleOptions) {
				o.RoleSessionName, o.Policy, o.Duration = session, aws.String(policy), lifetime
			}).Retrieve(ctx)
			if err != nil {
				return aws.Credentials{}, fmt.Errorf("assume %s: %w", role, err)
			}
			return creds, nil
		}}
	}
	return nil
}

// StoreRefusedError is the object store refusing a request with a client
// error that retrying does not fix, such as access denied. Code is the
// store's error code, or the HTTP status where it gives none.
type StoreRefusedError struct {
	Code string
	Err  error
}

func (e *StoreRefusedError) Error() string { return e.Err.Error() }

func (e *StoreRefusedError) Unwrap() error { return e.Err }

func storeError(err error) error {
	var garage *GarageError
	if errors.As(err, &garage) {
		if !refusedStatus(garage.Status) {
			return err
		}
		return &StoreRefusedError{Code: "HTTP " + strconv.Itoa(garage.Status), Err: err}
	}
	var response *awshttp.ResponseError
	var api smithy.APIError
	if !errors.As(err, &response) || !errors.As(err, &api) || !refusedStatus(response.HTTPStatusCode()) ||
		retry.IsErrorThrottles(retry.DefaultThrottles).IsErrorThrottle(err) == aws.TrueTernary ||
		retry.IsErrorRetryables(retry.DefaultRetryables).IsErrorRetryable(err) == aws.TrueTernary {
		return err
	}
	return &StoreRefusedError{Code: api.ErrorCode(), Err: err}
}

func refusedStatus(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

type garageBuckets struct {
	admin       GarageAdmin
	platformKey string
}

// GarageAdmin calls the admin API of a Garage object store.
type GarageAdmin struct {
	url   string
	token string
	http  *http.Client
}

func NewGarageAdmin(adminURL, token string) GarageAdmin {
	return GarageAdmin{url: strings.TrimRight(adminURL, "/"), token: token, http: &http.Client{Timeout: 30 * time.Second}}
}

// GarageError is the admin API answering a call with an error status.
type GarageError struct {
	Op     string
	Status int
	Body   string
}

func (e *GarageError) Error() string {
	return fmt.Sprintf("garage %s: HTTP %d: %s", e.Op, e.Status, e.Body)
}

// Call runs one admin operation, sending body and decoding the answer into
// out where they are not nil. An error status is a *GarageError.
func (g GarageAdmin) Call(ctx context.Context, method, op string, query url.Values, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode garage %s: %w", op, err)
		}
		reader = bytes.NewReader(encoded)
	}
	target := g.url + "/v2/" + op
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return fmt.Errorf("garage %s: %w", op, err)
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("garage %s: %w", op, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("garage %s: read response: %w", op, err)
	}
	if resp.StatusCode >= 300 {
		return &GarageError{Op: op, Status: resp.StatusCode, Body: strings.TrimSpace(string(data))}
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("garage %s: decode response: %w", op, err)
		}
	}
	return nil
}

type garagePerms struct {
	Read  bool `json:"read"`
	Write bool `json:"write"`
	Owner bool `json:"owner"`
}

func (g *garageBuckets) allow(ctx context.Context, bucketID, key string, perms garagePerms) error {
	return g.admin.Call(ctx, http.MethodPost, "AllowBucketKey", nil, map[string]any{
		"bucketId": bucketID, "accessKeyId": key, "permissions": perms,
	}, nil)
}

func (g *garageBuckets) bucketID(ctx context.Context, bucket string) (string, error) {
	var info struct {
		ID string `json:"id"`
	}
	err := g.admin.Call(ctx, http.MethodGet, "GetBucketInfo", url.Values{"globalAlias": {bucket}}, nil, &info)
	return info.ID, err
}

func (g *garageBuckets) ensureBucket(ctx context.Context, store bucketClient) error {
	bucket := store.name
	id, err := g.bucketID(ctx, bucket)
	var missing *GarageError
	if errors.As(err, &missing) && missing.Status == http.StatusNotFound {
		var created struct {
			ID string `json:"id"`
		}
		err = g.admin.Call(ctx, http.MethodPost, "CreateBucket", nil, map[string]string{"globalAlias": bucket}, &created)
		if errors.As(err, &missing) && missing.Status == http.StatusConflict {
			id, err = g.bucketID(ctx, bucket)
		} else {
			id = created.ID
		}
	}
	if err != nil {
		return err
	}
	return g.allow(ctx, id, g.platformKey, garagePerms{Read: true, Write: true, Owner: true})
}

func (g *garageBuckets) issue(ctx context.Context, bucket, readPrefix, name string, lifetime time.Duration) (aws.Credentials, bool, error) {
	id, err := g.bucketID(ctx, bucket)
	if err != nil {
		return aws.Credentials{}, false, err
	}
	expires := time.Now().Add(lifetime).UTC().Truncate(time.Second)
	var key struct {
		AccessKeyID     string `json:"accessKeyId"`
		SecretAccessKey string `json:"secretAccessKey"`
	}
	if err := g.admin.Call(ctx, http.MethodPost, "CreateKey", nil, map[string]any{
		"name": name, "expiration": expires.Format(time.RFC3339),
	}, &key); err != nil {
		return aws.Credentials{}, false, err
	}
	if err := g.allow(ctx, id, key.AccessKeyID, garagePerms{Read: true, Write: readPrefix == ""}); err != nil {
		return aws.Credentials{}, false, errors.Join(err, g.revoke(context.WithoutCancel(ctx), key.AccessKeyID))
	}
	return aws.Credentials{AccessKeyID: key.AccessKeyID, SecretAccessKey: key.SecretAccessKey, CanExpire: true, Expires: expires}, true, nil
}

func (g *garageBuckets) revoke(ctx context.Context, accessKeyID string) error {
	err := g.admin.Call(ctx, http.MethodPost, "DeleteKey", url.Values{"id": {accessKeyID}}, nil, nil)
	var missing *GarageError
	if errors.As(err, &missing) && missing.Status == http.StatusNotFound {
		return nil
	}
	return err
}

type awsBuckets struct {
	account string
	assume  func(ctx context.Context, session, policy string, lifetime time.Duration) (aws.Credentials, error)
}

func (a *awsBuckets) ensureBucket(ctx context.Context, store bucketClient) error {
	input := &s3.CreateBucketInput{Bucket: aws.String(store.name)}
	if store.region != "us-east-1" {
		input.CreateBucketConfiguration = &s3types.CreateBucketConfiguration{
			LocationConstraint: s3types.BucketLocationConstraint(store.region),
		}
	}
	_, err := store.client.CreateBucket(ctx, input)
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "BucketAlreadyOwnedByYou" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("create bucket %s: %w", store.name, err)
	}
	return nil
}

func (a *awsBuckets) issue(ctx context.Context, bucket, readPrefix, name string, lifetime time.Duration) (aws.Credentials, bool, error) {
	policy := hostPolicy(bucket, a.account)
	if readPrefix != "" {
		policy = readPolicy(bucket, readPrefix, a.account)
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return aws.Credentials{}, false, fmt.Errorf("encode session policy: %w", err)
	}
	creds, err := a.assume(ctx, name, string(encoded), lifetime)
	if err != nil {
		return aws.Credentials{}, false, fmt.Errorf("assume role for %s: %w", bucket, err)
	}
	return creds, false, nil
}

func (a *awsBuckets) revoke(context.Context, string) error { return nil }

// hostPolicy allows s3:ListBucketMultipartUploads without a prefix
// condition: S3 does not condition that action on a prefix.
func hostPolicy(bucket, account string) map[string]any {
	arn := "arn:aws:s3:::" + bucket
	owned := map[string]any{"s3:ResourceAccount": account}
	return map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{
			{
				"Effect": "Allow",
				"Action": []string{
					"s3:GetObject", "s3:PutObject", "s3:DeleteObject",
					"s3:AbortMultipartUpload", "s3:ListMultipartUploadParts",
				},
				"Resource":  []string{arn + "/volumes/*", arn + "/disks/*"},
				"Condition": map[string]any{"StringEquals": owned},
			},
			{
				"Effect":   "Allow",
				"Action":   []string{"s3:ListBucket"},
				"Resource": []string{arn},
				"Condition": map[string]any{
					"StringEquals": owned,
					"StringLike":   map[string]any{"s3:prefix": []string{"volumes/*", "disks/*"}},
				},
			},
			{
				"Effect":    "Allow",
				"Action":    []string{"s3:ListBucketMultipartUploads"},
				"Resource":  []string{arn},
				"Condition": map[string]any{"StringEquals": owned},
			},
		},
	}
}

func readPolicy(bucket, prefix, account string) map[string]any {
	return map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{{
			"Effect":    "Allow",
			"Action":    []string{"s3:GetObject"},
			"Resource":  []string{"arn:aws:s3:::" + bucket + "/" + prefix + "*"},
			"Condition": map[string]any{"StringEquals": map[string]any{"s3:ResourceAccount": account}},
		}},
	}
}
