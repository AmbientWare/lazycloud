package compute

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/AmbientWare/lazycloud/internal/awsclient"
)

type awsScope struct {
	credentials aws.CredentialsProvider
	key         string
}

type awsClients struct {
	base      aws.Config
	endpoints Endpoints
	platform  *sts.Client
}

func (a awsClients) config(scope awsScope, region string) aws.Config {
	cfg := a.base.Copy()
	if region != "" {
		cfg.Region = region
	}
	if scope.credentials != nil {
		cfg.Credentials = scope.credentials
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 30 * time.Second}
	}
	return cfg
}

func (a awsClients) ec2(scope awsScope, region string) *ec2.Client {
	return ec2.NewFromConfig(a.config(scope, region), func(o *ec2.Options) {
		if a.endpoints.EC2 != "" {
			o.BaseEndpoint = aws.String(a.endpoints.EC2)
		}
		o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient)
	})
}

func (a awsClients) sts(scope awsScope, region string) *sts.Client {
	return sts.NewFromConfig(a.config(scope, region), func(o *sts.Options) {
		if a.endpoints.STS != "" {
			o.BaseEndpoint = aws.String(a.endpoints.STS)
		}
		o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient)
	})
}

func (a awsClients) serviceQuotas(scope awsScope, region string) *servicequotas.Client {
	return servicequotas.NewFromConfig(a.config(scope, region), func(o *servicequotas.Options) {
		if a.endpoints.ServiceQuotas != "" {
			o.BaseEndpoint = aws.String(a.endpoints.ServiceQuotas)
		}
		o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient)
	})
}

func (a awsClients) cloudFormation(scope awsScope, region string) *cloudformation.Client {
	return cloudformation.NewFromConfig(a.config(scope, region), func(o *cloudformation.Options) {
		if a.endpoints.CloudFormation != "" {
			o.BaseEndpoint = aws.String(a.endpoints.CloudFormation)
		}
		o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient)
	})
}

// iam reaches IAM, which serves every region from us-east-1.
func (a awsClients) iam(scope awsScope) *iam.Client {
	return iam.NewFromConfig(a.config(scope, "us-east-1"), func(o *iam.Options) {
		if a.endpoints.IAM != "" {
			o.BaseEndpoint = aws.String(a.endpoints.IAM)
		}
		o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient)
	})
}

func (a awsClients) s3(scope awsScope, region string) *s3.Client {
	return s3.NewFromConfig(a.config(scope, region), func(o *s3.Options) {
		if a.endpoints.S3 != "" {
			o.BaseEndpoint, o.UsePathStyle = aws.String(a.endpoints.S3), true
		}
		o.HTTPClient = awsclient.ReadOnlyBodies(o.HTTPClient)
	})
}

func (a awsClients) assume(role, externalID, session, key string) awsScope {
	provider := stscreds.NewAssumeRoleProvider(a.platform, role, func(o *stscreds.AssumeRoleOptions) {
		o.ExternalID = aws.String(externalID)
		o.RoleSessionName = session
		o.Duration = time.Hour
	})
	return awsScope{credentials: aws.NewCredentialsCache(provider), key: key}
}

func awsCode(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

func capacityRefusal(code string) bool {
	switch code {
	case "InsufficientInstanceCapacity", "InstanceLimitExceeded", "VcpuLimitExceeded",
		"MaxSpotInstanceCountExceeded", "SpotMaxPriceTooLow", "Unsupported", "InsufficientCapacity":
		return true
	}
	return false
}

func quotaRefusal(code string) bool {
	return code == "VcpuLimitExceeded" || code == "MaxSpotInstanceCountExceeded" || code == "InstanceLimitExceeded"
}

func transientAWS(err error) bool {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return true
	}
	switch api.ErrorCode() {
	case "RequestLimitExceeded", "Throttling", "ThrottlingException", "IncorrectInstanceState", "InternalError", "Unavailable":
		return true
	}
	return api.ErrorFault() == smithy.FaultServer
}

func accessDenied(err error) bool {
	code := awsCode(err)
	return code == "AccessDenied" || code == "AccessDeniedException" || code == "UnauthorizedOperation" ||
		strings.HasSuffix(code, "AccessDenied")
}

func describeAWSError(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return fmt.Sprintf("%s: %s", api.ErrorCode(), api.ErrorMessage())
	}
	return err.Error()
}
