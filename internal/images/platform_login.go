package images

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/AmbientWare/lazycloud/internal/awsclient"
)

// ECR authorization tokens last 12 hours.
const ecrRefresh = 2 * time.Hour

type platformLogin struct {
	static        *Auth
	ecr           *ecr.Client
	ecrConfig     aws.Config
	sts           *sts.Client
	hostRole      string
	repositoryARN string

	mu      sync.Mutex
	current *Auth
	expires time.Time
	hosts   map[string]hostLogin
}

func newPlatformLogin(config Config) *platformLogin {
	login := &platformLogin{static: config.Auth, hostRole: config.HostRole, hosts: map[string]hostLogin{}}
	if config.ECR != nil {
		cfg := config.ECR.Copy()
		if match := ecrHost.FindStringSubmatch(config.Registry); match != nil {
			cfg.Region = match[1]
		}
		login.ecr = ecr.NewFromConfig(cfg, func(o *ecr.Options) { o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient) })
		login.ecrConfig = cfg
		login.sts = sts.NewFromConfig(cfg, func(o *sts.Options) { o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient) })
		login.repositoryARN = ecrRepositoryARN(config.Registry)
	}
	return login
}

func ConfigFromEnv() Config {
	repository, set := os.LookupEnv("LAZYCLOUD_IMAGE_REPOSITORY")
	if !set {
		repository = "lazycloud"
	}
	return Config{
		Registry:   os.Getenv("LAZYCLOUD_IMAGE_REGISTRY"),
		Repository: repository,
		Insecure:   os.Getenv("LAZYCLOUD_IMAGE_REGISTRY_INSECURE") == "true",
	}
}

func (c *Config) LoadRegistryAuth(ctx context.Context) error {
	switch user := os.Getenv("LAZYCLOUD_IMAGE_REGISTRY_USERNAME"); {
	case c.Registry == "":
		return errors.New("the image registry is required: set LAZYCLOUD_IMAGE_REGISTRY")
	case user != "":
		c.Auth = &Auth{Username: user, Password: os.Getenv("LAZYCLOUD_IMAGE_REGISTRY_PASSWORD")}
	case ecrHost.MatchString(c.Registry):
		cfg, err := config.LoadDefaultConfig(ctx)
		if err != nil {
			return fmt.Errorf("load AWS configuration for the image registry: %w", err)
		}
		c.ECR = &cfg
		c.HostRole = os.Getenv("LAZYCLOUD_IMAGE_REGISTRY_HOST_ROLE_ARN")
	}
	return nil
}

func (l *platformLogin) auth(ctx context.Context) (*Auth, error) {
	if l.ecr == nil {
		return l.static, nil
	}
	l.mu.Lock()
	current, expires := l.current, l.expires
	l.mu.Unlock()
	if current != nil && time.Until(expires) > ecrRefresh {
		return current, nil
	}
	// Concurrent refreshes each fetch a token; any of them is valid.
	auth, expires, err := ecrLogin(ctx, l.ecr)
	if err != nil {
		return nil, fmt.Errorf("get platform registry login: %w", err)
	}
	l.mu.Lock()
	l.current, l.expires = auth, expires
	l.mu.Unlock()
	return auth, nil
}

func ecrLogin(ctx context.Context, client *ecr.Client) (*Auth, time.Time, error) {
	out, err := client.GetAuthorizationToken(ctx, &ecr.GetAuthorizationTokenInput{})
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("get ECR authorization token: %w", err)
	}
	if len(out.AuthorizationData) == 0 {
		return nil, time.Time{}, errors.New("ECR returned no authorization data")
	}
	data := out.AuthorizationData[0]
	decoded, err := base64.StdEncoding.DecodeString(aws.ToString(data.AuthorizationToken))
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("decode ECR token: %w", err)
	}
	user, password, ok := strings.Cut(string(decoded), ":")
	if !ok {
		return nil, time.Time{}, errors.New("ECR token is not user:password")
	}
	return &Auth{Username: user, Password: password}, aws.ToTime(data.ExpiresAt), nil
}

func (l *platformLogin) deleteRepository(ctx context.Context, repository string) error {
	_, err := l.ecr.DeleteRepository(ctx, &ecr.DeleteRepositoryInput{RepositoryName: aws.String(repository), Force: true})
	var gone *ecrtypes.RepositoryNotFoundException
	if err != nil && !errors.As(err, &gone) {
		return fmt.Errorf("delete repository %s from ECR: %w", repository, err)
	}
	return nil
}

func (l *platformLogin) deleteImage(ctx context.Context, repository, digest string) error {
	out, err := l.ecr.BatchDeleteImage(ctx, &ecr.BatchDeleteImageInput{
		RepositoryName: aws.String(repository), ImageIds: []ecrtypes.ImageIdentifier{{ImageDigest: aws.String(digest)}},
	})
	var gone *ecrtypes.RepositoryNotFoundException
	if errors.As(err, &gone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete %s@%s from ECR: %w", repository, digest, err)
	}
	for _, failure := range out.Failures {
		if failure.FailureCode != ecrtypes.ImageFailureCodeImageNotFound {
			return fmt.Errorf("delete %s@%s from ECR: %s: %s", repository, digest, failure.FailureCode, aws.ToString(failure.FailureReason))
		}
	}
	return nil
}
