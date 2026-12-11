package hostsession

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/AmbientWare/lazycloud/internal/images"
	"github.com/AmbientWare/lazycloud/internal/secrets"
)

func TestOnlyStartErrorsOfTheContainerFailIt(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err    error
		failed bool
	}{
		{fmt.Errorf("resolve: %w", &secrets.NotFoundError{Name: "API_KEY"}), true},
		{&images.ArchitectureError{Image: "amd64", Host: "arm64"}, true},
		{refusal("volumes", errors.New("lock volume data: database is restarting")), false},
		{refusal("storage grant", &smithy.GenericAPIError{Code: "SlowDown"}), false},
		{refusal("volumes", context.Canceled), false},
		{errors.New("presign source download: connection refused"), false},
		{fmt.Errorf("read image img_1: %w", errors.New("database is restarting")), false},
		{nil, false},
	}
	for _, c := range cases {
		if reason, failed := startFailure(c.err); failed != c.failed || (reason != "") != c.failed {
			t.Errorf("%v: failed %v %q; want %v", c.err, failed, reason, c.failed)
		}
	}
}
