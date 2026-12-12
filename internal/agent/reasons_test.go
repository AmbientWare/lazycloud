package agent

import (
	"fmt"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestAServerRefusalReachesTheCustomerInTheServersWords(t *testing.T) {
	t.Parallel()
	const otherwise = "disk data could not be attached on its machine"
	for _, row := range []struct {
		err  error
		want reason
	}{
		{status.Error(codes.FailedPrecondition, "the workspace has no disk space left"), "the workspace has no disk space left"},
		{status.Error(codes.Aborted, "disk data is attached to another container"), "disk data is attached to another container"},
		{status.Error(codes.Unavailable, "dial tcp 10.0.0.1:443: connection refused"), otherwise},
	} {
		err := failing(fmt.Errorf("attach disk data: %w", fmt.Errorf("acquire disk data: %w", refusalOf(row.err))), otherwise)
		if got := reasonOf(err, "the machine could not start the container"); got != row.want {
			t.Errorf("%v reads %q, want %q", row.err, got, row.want)
		}
	}
}
