package compute

import (
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/google/uuid"
)

// Fleet configures the AWS capacity of the platform and connected
// accounts. Without regions it launches nothing, which is how a local stack
// runs.
type Fleet struct {
	// Name tags every instance the fleet launches, in every account, so
	// reconciliation finds them.
	Name string
	// AWS holds the platform's credentials and default region.
	AWS aws.Config
	// AccountID is the platform account; its instances enroll as NodeRoleARN.
	AccountID string
	// PrincipalARN is the platform principal connection roles trust.
	PrincipalARN string
	// BucketPrefix starts the names of workspace buckets, which a connected
	// account holds as <prefix>-<account id>-*.
	BucketPrefix string
	// TemplateBucket is the platform bucket, in the platform's AWS region,
	// whose connection/ objects anyone may read. The server publishes the
	// connection template there for CloudFormation to read.
	TemplateBucket string
	// NodeRoleARN and InstanceProfile are what platform instances run as.
	NodeRoleARN     string
	InstanceProfile string
	// Regions are where the fleet runs, in every account: each account
	// gets a network in each, and adding one here is all expanding takes.
	Regions []string
	// StorageRegion holds the platform's registry and object store; hosts in
	// another region pay transfer on what they move to and from them.
	StorageRegion string
	// Images are the node images fleet hosts launch from. Nil launches
	// the stock Amazon Linux images, which carry no gVisor.
	Images *NodeImages
	// MaxHosts bounds the running and starting cloud hosts of each
	// account, which may hold as many stopped reserves besides.
	MaxHosts int
	// MaxDatabaseHosts bounds the database pool hosts of each account,
	// which MaxHosts does not count.
	MaxDatabaseHosts int
	// DatabasePlaceTimeout is how long a ready, empty pool host may wait
	// for a database container packed onto it before it ends as failed.
	DatabasePlaceTimeout time.Duration
	// DatabaseIOOversubscription multiplies a pool host's EBS baseline into
	// the IO budget its database containers' io.max limits share.
	DatabaseIOOversubscription int64
	// BootTimeout is how long a launched instance may take to enroll.
	BootTimeout time.Duration
	// CapacityCooldown is how long an offer that lacked capacity is skipped.
	CapacityCooldown time.Duration
	// DrainWait bounds how long a disconnect waits for the account's
	// instances to end while its role still works.
	DrainWait time.Duration
	// Endpoints override AWS service endpoints; tests point them at
	// recorded responses.
	Endpoints Endpoints
}

// Endpoints are AWS service base URLs; empty uses AWS.
type Endpoints struct {
	EC2            string
	STS            string
	CloudFormation string
	ServiceQuotas  string
	// S3 serves the template bucket and connected accounts' buckets,
	// path-style.
	S3 string
}

type Network struct {
	VPCID           string   `json:"vpc_id"`
	SecurityGroupID string   `json:"security_group_id"`
	Subnets         []Subnet `json:"subnets"`
}

// NodeImages are the node images by region: amd64 CPU, GPU and arm64 CPU.
type NodeImages struct {
	CPU      map[string]string `json:"cpu"`
	GPU      map[string]string `json:"gpu"`
	CPUArm64 map[string]string `json:"cpu_arm64"`
}

type Subnet struct {
	ID     string `json:"id"`
	Zone   string `json:"zone"`
	ZoneID string `json:"zone_id"`
}

func (f Fleet) withDefaults() Fleet {
	if f.Name == "" {
		f.Name = "lazycloud"
	}
	if f.MaxHosts == 0 {
		f.MaxHosts = 20
	}
	if f.MaxDatabaseHosts == 0 {
		f.MaxDatabaseHosts = 20
	}
	if f.DatabasePlaceTimeout == 0 {
		f.DatabasePlaceTimeout = 5 * time.Minute
	}
	if f.DatabaseIOOversubscription == 0 {
		f.DatabaseIOOversubscription = 4
	}
	if f.BootTimeout == 0 {
		f.BootTimeout = 10 * time.Minute
	}
	if f.CapacityCooldown == 0 {
		f.CapacityCooldown = 10 * time.Minute
	}
	if f.DrainWait == 0 {
		f.DrainWait = time.Hour
	}
	return f
}

const gib = int64(1) << 30

func subnetFor(network Network, zone string, host uuid.UUID) (Subnet, bool) {
	var candidates []Subnet
	for _, s := range network.Subnets {
		if zone == "" || strings.EqualFold(s.Zone, zone) {
			candidates = append(candidates, s)
		}
	}
	if len(candidates) == 0 {
		return Subnet{}, false
	}
	return candidates[int(host[15])%len(candidates)], true
}
