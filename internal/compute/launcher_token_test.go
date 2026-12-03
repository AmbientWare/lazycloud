package compute

import (
	"testing"

	"github.com/google/uuid"
)

func TestALaunchTokenFollowsTheLaunchArguments(t *testing.T) {
	t.Parallel()
	h := ClaimHostActionsRow{ID: uuid.New(), InstanceType: "g6.xlarge", AvailabilityZone: "us-east-2a", LaunchPools: 1}
	same := launchToken(h, "ami-1")
	if same != launchToken(h, "ami-1") || len(same) > 64 {
		t.Fatalf("token %q is not stable or too long", same)
	}
	moved := h
	moved.AvailabilityZone = "us-east-2b"
	resized := h
	resized.InstanceType = "g6.2xlarge"
	if launchToken(moved, "ami-1") == same || launchToken(resized, "ami-1") == same || launchToken(h, "ami-2") == same {
		t.Fatal("a launch with other arguments reuses the token")
	}
}
