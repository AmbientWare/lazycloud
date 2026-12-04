package images

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecr"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/awsclient"
)

//nolint:gosec // Names of credentials, not credentials.
const (
	awsAccessKeyID         = "AWS_ACCESS_KEY_ID"
	awsSecretAccessKey     = "AWS_SECRET_ACCESS_KEY"
	awsSessionToken        = "AWS_SESSION_TOKEN"
	awsRegion              = "AWS_REGION"
	githubUsername         = "GITHUB_USERNAME"
	githubToken            = "GITHUB_TOKEN"
	gcpAccessToken         = "GCP_ACCESS_TOKEN"
	googleCredentials      = "GOOGLE_APPLICATION_CREDENTIALS"
	gcpProjectID           = "GCP_PROJECT_ID"
	azureClientID          = "AZURE_CLIENT_ID"
	azureClientSecret      = "AZURE_CLIENT_SECRET"
	azureTenantID          = "AZURE_TENANT_ID"
	ngcAPIKey              = "NGC_API_KEY"
	dockerhubToken         = "DOCKERHUB_TOKEN"
	dockerhubUsername      = "DOCKERHUB_USERNAME"
	dockerhubPassword      = "DOCKERHUB_PASSWORD"
	dockerUsername         = "DOCKER_USERNAME"
	dockerPassword         = "DOCKER_PASSWORD"
	registryUsername       = "REGISTRY_USERNAME"
	registryPassword       = "REGISTRY_PASSWORD"
	genericUsername        = "USERNAME"
	genericPassword        = "PASSWORD"
	lowercaseUsername      = "username"
	lowercasePassword      = "password"
	githubTokenOnlyAccount = "x-access-token"
)

func basicPairs() [][2]string {
	return [][2]string{
		{lowercaseUsername, lowercasePassword},
		{dockerhubUsername, dockerhubPassword},
		{dockerUsername, dockerPassword},
		{registryUsername, registryPassword},
		{genericUsername, genericPassword},
		{githubUsername, githubToken},
	}
}

func knownCredential(name string) bool {
	switch name {
	case awsAccessKeyID, awsSecretAccessKey, awsSessionToken, awsRegion, gcpAccessToken, googleCredentials,
		gcpProjectID, azureClientID, azureClientSecret, azureTenantID, ngcAPIKey, dockerhubToken:
		return true
	}
	for _, pair := range basicPairs() {
		if name == pair[0] || name == pair[1] {
			return true
		}
	}
	return false
}

var ecrHost = regexp.MustCompile(`^\d{12}\.dkr\.ecr(?:-fips)?\.([a-z0-9-]+)\.amazonaws\.com(?:\.cn)?$`)

type ecrToken func(ctx context.Context, region, accessKey, secretKey, sessionToken string) (*Auth, error)

func registryAuth(ctx context.Context, host string, given map[string]string, exchange ecrToken) (*Auth, error) {
	creds := map[string]string{}
	for k, v := range given {
		if knownCredential(k) && v != "" {
			creds[k] = v
		}
	}
	if len(creds) == 0 {
		return nil, nil // No credentials means anonymous access.
	}
	switch {
	case ecrHost.MatchString(host):
		if err := require(creds, awsAccessKeyID, awsSecretAccessKey); err != nil {
			return nil, err
		}
		region := ecrHost.FindStringSubmatch(host)[1]
		auth, err := exchange(ctx, region, creds[awsAccessKeyID], creds[awsSecretAccessKey], creds[awsSessionToken])
		if err != nil {
			return nil, apitypes.Invalid("ECR refused the AWS credentials for %s: %v", host, err)
		}
		return auth, nil
	case hostIn(host, "gcr.io", "pkg.dev"):
		if token := creds[gcpAccessToken]; token != "" {
			return &Auth{Username: "oauth2accesstoken", Password: token}, nil
		}
		if account := creds[googleCredentials]; account != "" {
			if err := validServiceAccount(account); err != nil {
				return nil, err
			}
			return &Auth{Username: "_json_key", Password: account}, nil
		}
		return nil, apitypes.Invalid("%s or %s is required for %s", gcpAccessToken, googleCredentials, host)
	case hostIn(host, "azurecr.io"):
		if err := require(creds, azureClientID, azureClientSecret); err != nil {
			return nil, err
		}
		return &Auth{Username: creds[azureClientID], Password: creds[azureClientSecret]}, nil
	case hostIn(host, "nvcr.io"):
		if err := require(creds, ngcAPIKey); err != nil {
			return nil, err
		}
		return &Auth{Username: "$oauthtoken", Password: creds[ngcAPIKey]}, nil
	case hostIn(host, "ghcr.io"):
		if pair, err := basicPair(creds, githubUsername, githubToken); pair != nil || err != nil {
			return pair, err
		}
		// GHCR takes a token with any user name.
		if token := creds[githubToken]; token != "" {
			return &Auth{Username: githubTokenOnlyAccount, Password: token}, nil
		}
		return nil, nil // Anonymous.
	}
	for _, name := range []string{ngcAPIKey, githubToken, dockerhubToken} {
		if token := creds[name]; token != "" && (name != githubToken || creds[githubUsername] == "") {
			return &Auth{IdentityToken: token}, nil
		}
	}
	for _, pair := range basicPairs() {
		if auth, err := basicPair(creds, pair[0], pair[1]); auth != nil || err != nil {
			return auth, err
		}
	}
	return nil, nil // Anonymous.
}

func hostIn(host string, suffixes ...string) bool {
	host = strings.ToLower(host)
	for _, s := range suffixes {
		if host == s || strings.HasSuffix(host, "."+s) {
			return true
		}
	}
	return false
}

func require(creds map[string]string, names ...string) error {
	for _, n := range names {
		if creds[n] == "" {
			return apitypes.Invalid("registry credential %s is missing or empty", n)
		}
	}
	return nil
}

func basicPair(creds map[string]string, user, password string) (*Auth, error) {
	u, p := creds[user], creds[password]
	switch {
	case u == "" && p == "":
		return nil, nil // Neither is set.
	case u == "" || p == "":
		if user == githubUsername && u == "" {
			return nil, nil // A token alone is handled by the caller.
		}
		return nil, apitypes.Invalid("set both %s and %s", user, password)
	}
	return &Auth{Username: u, Password: p}, nil
}

func validServiceAccount(value string) error {
	var account struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
	}
	if err := json.Unmarshal([]byte(value), &account); err != nil {
		return apitypes.Invalid("%s must hold service-account JSON", googleCredentials)
	}
	if account.Type != "service_account" || account.ClientEmail == "" || account.PrivateKey == "" {
		return apitypes.Invalid("%s is not service-account JSON", googleCredentials)
	}
	return nil
}

func exchangeECR(ctx context.Context, region, accessKey, secretKey, sessionToken string) (*Auth, error) {
	client := ecr.New(ecr.Options{
		Region:      region,
		Credentials: credentials.NewStaticCredentialsProvider(accessKey, secretKey, sessionToken),
	}, func(o *ecr.Options) { o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient) })
	auth, _, err := ecrLogin(ctx, client)
	return auth, err
}
