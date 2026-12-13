package compute

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/config"
)

// LoadFleet reads the fleet configuration the server and scheduler share
// from getenv, with AWS credentials from the default chain when it uses AWS:
//
//	LAZYCLOUD_FLEET_NAME              tag on every launched instance (lazycloud)
//	LAZYCLOUD_FLEET_ACCOUNT_ID        platform AWS account
//	LAZYCLOUD_FLEET_NODE_ROLE_ARN     role platform instances run as
//	LAZYCLOUD_FLEET_INSTANCE_PROFILE  its instance profile
//	LAZYCLOUD_FLEET_REGIONS           comma-separated regions every account runs hosts in
//	LAZYCLOUD_OBJECT_STORE_REGION     region of the registry and object store hosts read
//	LAZYCLOUD_FLEET_IMAGES            {"cpu": {"us-east-2": "ami-..."}, "gpu": {...}, "cpu_arm64": {...}}; unset uses stock Amazon Linux
//	LAZYCLOUD_FLEET_MAX_HOSTS         running cloud hosts per account, and its reserves (20)
//	LAZYCLOUD_FLEET_MAX_DATABASE_HOSTS database pool hosts per account (20)
//	LAZYCLOUD_FLEET_DATABASE_IO_OVERSUBSCRIPTION database io.max over a node's memory share of its host's EBS baseline (4)
//	LAZYCLOUD_AWS_PRINCIPAL_ARN       principal connection roles trust
//	LAZYCLOUD_WORKSPACE_BUCKET_PREFIX workspace bucket names' prefix (lazycloud-ws)
//	LAZYCLOUD_AWS_TEMPLATE_BUCKET     public-read bucket the server publishes the connection template to
//	LAZYCLOUD_AWS_ENDPOINT_EC2, _STS, _CLOUDFORMATION  service endpoint overrides
func LoadFleet(ctx context.Context, getenv func(string) string) (Fleet, error) {
	f := Fleet{
		Name: getenv("LAZYCLOUD_FLEET_NAME"), AccountID: getenv("LAZYCLOUD_FLEET_ACCOUNT_ID"),
		NodeRoleARN: getenv("LAZYCLOUD_FLEET_NODE_ROLE_ARN"), InstanceProfile: getenv("LAZYCLOUD_FLEET_INSTANCE_PROFILE"),
		PrincipalARN: getenv("LAZYCLOUD_AWS_PRINCIPAL_ARN"), BucketPrefix: getenv("LAZYCLOUD_WORKSPACE_BUCKET_PREFIX"),
		TemplateBucket: getenv("LAZYCLOUD_AWS_TEMPLATE_BUCKET"),
		StorageRegion:  getenv("LAZYCLOUD_OBJECT_STORE_REGION"),
		Endpoints: Endpoints{
			EC2: getenv("LAZYCLOUD_AWS_ENDPOINT_EC2"), STS: getenv("LAZYCLOUD_AWS_ENDPOINT_STS"),
			CloudFormation: getenv("LAZYCLOUD_AWS_ENDPOINT_CLOUDFORMATION"), IAM: getenv("LAZYCLOUD_AWS_ENDPOINT_IAM"),
		},
	}
	if f.BucketPrefix == "" {
		f.BucketPrefix = "lazycloud-ws"
	}
	for _, region := range strings.Split(getenv("LAZYCLOUD_FLEET_REGIONS"), ",") {
		if region = strings.TrimSpace(region); region != "" {
			if !awsRegionPattern.MatchString(region) {
				return Fleet{}, fmt.Errorf("LAZYCLOUD_FLEET_REGIONS: %q is not an AWS region", region)
			}
			f.Regions = append(f.Regions, region)
		}
	}
	if raw := getenv("LAZYCLOUD_FLEET_IMAGES"); raw != "" {
		f.Images = &NodeImages{}
		if err := json.Unmarshal([]byte(raw), f.Images); err != nil {
			return Fleet{}, fmt.Errorf("LAZYCLOUD_FLEET_IMAGES: %w", err)
		}
	}
	var err error
	if f.MaxHosts, err = intEnv(getenv, "LAZYCLOUD_FLEET_MAX_HOSTS"); err != nil {
		return Fleet{}, err
	}
	if f.MaxDatabaseHosts, err = intEnv(getenv, "LAZYCLOUD_FLEET_MAX_DATABASE_HOSTS"); err != nil {
		return Fleet{}, err
	}
	ratio, err := intEnv(getenv, "LAZYCLOUD_FLEET_DATABASE_IO_OVERSUBSCRIPTION")
	if err != nil {
		return Fleet{}, err
	}
	f.DatabaseIOOversubscription = int64(ratio)
	if len(f.Regions) == 0 && f.PrincipalARN == "" {
		return f, nil
	}
	if f.AWS, err = config.LoadDefaultConfig(ctx); err != nil {
		return Fleet{}, fmt.Errorf("load AWS configuration: %w", err)
	}
	if f.AWS.Region == "" {
		f.AWS.Region = connectionRegion
	}
	return f, nil
}

func intEnv(getenv func(string) string, key string) (int, error) {
	raw := getenv(key)
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return n, nil
}
