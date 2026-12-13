package storage

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/identity"
)

const (
	// maxPrefix is the longest bucket name prefix: with a hyphen, a
	// 12-digit account id, a hyphen and workspaceDigits, a name fills S3's
	// 63 characters.
	maxPrefix       = 24
	workspaceDigits = 25
)

// bucketName is <prefix>-<account>-<workspace id in base 36>. S3 bucket
// names are global, and the account id keeps anyone else from creating a
// workspace's name before the platform does.
func bucketName(prefix, account string, workspace identity.WorkspaceID) string {
	id := uuid.UUID(workspace)
	digits := new(big.Int).SetBytes(id[:]).Text(36)
	return prefix + "-" + account + "-" + strings.Repeat("0", workspaceDigits-len(digits)) + digits
}

type bucketClient struct {
	name       string
	region     string
	connection *uuid.UUID
	client     *s3.Client
	presign    *s3.PresignClient
}

func (s *Storage) storeOf(ctx context.Context, name, region string, connection *uuid.UUID) (bucketClient, error) {
	if connection == nil && region == s.platform.region {
		b := s.platform
		b.name = name
		return b, nil
	}
	key := region
	if connection != nil {
		key += " " + connection.String()
	}
	s.kept.Lock()
	b, ok := s.kept.clients[key]
	s.kept.Unlock()
	if !ok {
		options := []func(*s3.Options){func(o *s3.Options) { o.Region = region }}
		if connection != nil {
			account, err := s.connectedAccount(ctx, *connection)
			if err != nil {
				return bucketClient{}, err
			}
			endpoint, credentials := s.connections.S3Endpoint(), s.connectionCredentials(*connection)
			options = append(options, expectOwner(account.AWSAccountID), func(o *s3.Options) {
				o.Credentials, o.BaseEndpoint, o.UsePathStyle = credentials, nil, endpoint != ""
				if endpoint != "" {
					o.BaseEndpoint = aws.String(endpoint)
				}
			})
		}
		client := s3.New(s.platform.client.Options(), options...)
		b = bucketClient{region: region, connection: connection, client: client, presign: s3.NewPresignClient(client)}
		s.kept.Lock()
		if cached, ok := s.kept.clients[key]; ok {
			b = cached
		} else {
			s.kept.clients[key] = b
		}
		s.kept.Unlock()
	}
	b.name = name
	return b, nil
}

// expectOwner makes every request but CreateBucket name account as the
// owner of its bucket, so S3 refuses a bucket of the same name that
// another account holds. Presigned URLs carry it as a query parameter. It
// replaces the owner of the options it extends.
func expectOwner(account string) func(*s3.Options) {
	const id = "ExpectedBucketOwner"
	owner := middleware.BuildMiddlewareFunc(id, func(ctx context.Context, in middleware.BuildInput, next middleware.BuildHandler) (middleware.BuildOutput, middleware.Metadata, error) {
		if req, ok := in.Request.(*smithyhttp.Request); ok && awsmiddleware.GetOperationName(ctx) != "CreateBucket" {
			req.Header.Set("X-Amz-Expected-Bucket-Owner", account)
		}
		return next.HandleBuild(ctx, in)
	})
	return func(o *s3.Options) {
		o.APIOptions = append(slices.Clone(o.APIOptions), func(stack *middleware.Stack) error {
			if _, ok := stack.Build.Get(id); ok {
				_, err := stack.Build.Swap(id, owner)
				return err //nolint:wrapcheck // The SDK reports the stack's own error.
			}
			return stack.Build.Add(owner, middleware.After)
		})
	}
}

func (s *Storage) connectedAccount(ctx context.Context, connection uuid.UUID) (compute.ConnectedAccount, error) {
	account, err := s.connections.ConnectedAccount(ctx, connection)
	var refused *apitypes.Error
	if errors.As(err, &refused) && refused.Code == apitypes.Conflict {
		return compute.ConnectedAccount{}, conflict("%s", refused.Message)
	}
	if err != nil {
		return compute.ConnectedAccount{}, fmt.Errorf("connection %s: %w", connection, err)
	}
	return account, nil
}

// accountRecheck is how long storage signs for a connected account before
// it reads the account's active authorization again: the most it keeps the
// role of an authorization a reconnect replaced. Retiring deletes a role
// its stack retained at least one connection step (10 s) after deleting
// the stack.
const accountRecheck = 5 * time.Second

// accountCredentials signs for a connected account with the role of the
// authorization it last read, until accountRecheck.
type accountCredentials struct {
	signing       *aws.CredentialsCache
	authorization uuid.UUID
	role          *aws.CredentialsCache
}

func (s *Storage) connectionCredentials(connection uuid.UUID) aws.CredentialsProvider {
	s.kept.Lock()
	defer s.kept.Unlock()
	if c, ok := s.kept.credentials[connection]; ok {
		return c.signing
	}
	c := &accountCredentials{}
	c.signing = aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		account, err := s.connectedAccount(ctx, connection)
		if err != nil {
			return aws.Credentials{}, err
		}
		if c.role == nil || c.authorization != account.Authorization {
			c.authorization, c.role = account.Authorization, aws.NewCredentialsCache(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
				return s.connections.AssumeConnectionRole(ctx, account, "lazycloud-storage", "", time.Hour)
			}), renewEarly)
		}
		creds, err := c.role.Retrieve(ctx)
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("connection %s: %w", connection, err)
		}
		if recheck := time.Now().Add(accountRecheck); !creds.CanExpire || creds.Expires.After(recheck) {
			creds.CanExpire, creds.Expires = true, recheck
		}
		return creds, nil
	}))
	s.kept.credentials[connection] = c
	return c.signing
}

func (s *Storage) providerOf(ctx context.Context, store bucketClient) (bucketProvider, error) {
	if store.connection == nil {
		if s.buckets == nil {
			return nil, ErrBucketsUnconfigured
		}
		return s.buckets, nil
	}
	account, err := s.connectedAccount(ctx, *store.connection)
	if err != nil {
		return nil, err
	}
	return &awsBuckets{account: account.AWSAccountID, assume: func(ctx context.Context, session, policy string, lifetime time.Duration) (aws.Credentials, error) {
		creds, err := s.connections.AssumeConnectionRole(ctx, account, session, policy, lifetime)
		if err != nil {
			return aws.Credentials{}, fmt.Errorf("connection %s: %w", *store.connection, err)
		}
		return creds, nil
	}}, nil
}

func (s *Storage) workspaceStore(ctx context.Context, workspace identity.WorkspaceID) (bucketClient, error) {
	store, made, err := s.workspaceBucket(ctx, workspace)
	if err != nil || made {
		return store, err
	}
	return s.createWorkspaceBucket(ctx, workspace, store)
}

func (s *Storage) workspaceBucket(ctx context.Context, workspace identity.WorkspaceID) (bucketClient, bool, error) {
	row, err := s.queries.WorkspaceBucket(ctx, uuid.UUID(workspace))
	if errors.Is(err, pgx.ErrNoRows) {
		return bucketClient{}, false, ErrNotFound
	}
	if err != nil {
		return bucketClient{}, false, fmt.Errorf("read workspace bucket: %w", err)
	}
	if row.Bucket != nil && row.Region != nil {
		store, err := s.storeOf(ctx, *row.Bucket, *row.Region, row.ConnectionID)
		return store, true, err
	}
	account, region := s.config.Workspaces.AccountID, s.config.Region
	if row.ConnectionID != nil {
		connected, err := s.connectedAccount(ctx, *row.ConnectionID)
		if err != nil {
			return bucketClient{}, false, err
		}
		account, region = connected.AWSAccountID, connected.Region
	}
	if s.config.Workspaces.Prefix == "" {
		return bucketClient{}, false, ErrBucketsUnconfigured
	}
	store, err := s.storeOf(ctx, bucketName(s.config.Workspaces.Prefix, account, workspace), region, row.ConnectionID)
	return store, false, err
}

func (s *Storage) createWorkspaceBucket(ctx context.Context, workspace identity.WorkspaceID, store bucketClient) (bucketClient, error) {
	provider, err := s.providerOf(ctx, store)
	if err != nil {
		return bucketClient{}, err
	}
	if err := provider.ensureBucket(ctx, store); err != nil {
		return bucketClient{}, storeError(fmt.Errorf("create workspace bucket: %w", err))
	}
	if _, err := store.client.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(store.name),
		LifecycleConfiguration: &s3types.BucketLifecycleConfiguration{Rules: []s3types.LifecycleRule{{
			ID: aws.String("abort-incomplete-uploads"), Status: s3types.ExpirationStatusEnabled,
			Filter:                         &s3types.LifecycleRuleFilter{Prefix: aws.String("")},
			AbortIncompleteMultipartUpload: &s3types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(1)},
		}}},
	}); err != nil {
		return bucketClient{}, storeError(fmt.Errorf("set workspace bucket lifecycle: %w", err))
	}
	if err := s.allowBrowser(ctx, store); err != nil {
		return bucketClient{}, storeError(err)
	}
	recorded, err := s.queries.InsertWorkspaceBucket(ctx, InsertWorkspaceBucketParams{
		WorkspaceID: uuid.UUID(workspace), Bucket: store.name, Region: store.region,
	})
	if err != nil {
		return bucketClient{}, fmt.Errorf("record workspace bucket: %w", err)
	}
	return s.storeOf(ctx, recorded.Bucket, recorded.Region, store.connection)
}

// AllowBrowserAccess lets the dashboard's pages use presigned requests on
// the platform bucket, which holds artifacts. Workspace buckets get the same
// rule when they are created.
func (s *Storage) AllowBrowserAccess(ctx context.Context) error {
	return s.allowBrowser(ctx, s.platform)
}

// allowBrowser sets the bucket's CORS rule for the dashboard origin: GET,
// HEAD and PUT of presigned URLs, with ETag readable so multipart uploads
// can name their parts.
func (s *Storage) allowBrowser(ctx context.Context, bucket bucketClient) error {
	if s.config.BrowserOrigin == "" {
		return nil
	}
	if _, err := bucket.client.PutBucketCors(ctx, &s3.PutBucketCorsInput{
		Bucket: aws.String(bucket.name),
		CORSConfiguration: &s3types.CORSConfiguration{CORSRules: []s3types.CORSRule{{
			AllowedOrigins: []string{s.config.BrowserOrigin},
			AllowedMethods: []string{http.MethodGet, http.MethodHead, http.MethodPut},
			AllowedHeaders: []string{"*"},
			ExposeHeaders:  []string{"ETag"},
			MaxAgeSeconds:  aws.Int32(3600),
		}}},
	}); err != nil {
		return fmt.Errorf("allow the dashboard on bucket %s: %w", bucket.name, err)
	}
	return nil
}
