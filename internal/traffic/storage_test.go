package traffic_test

import (
	"slices"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
	"github.com/AmbientWare/lazycloud/internal/traffic"
)

func TestAStartRefusesAStorageEndpointItCannotForward(t *testing.T) {
	t.Parallel()
	forward := hostproto.StorageForwardAddress()
	for name, endpoints := range map[string][]string{
		"a name with a space":         {"store test:443"},
		"a name that ends its line":   {"store.test # :443"},
		"no port":                     {"store.test"},
		"port zero":                   {"store.test:0"},
		"an IPv6 address":             {"[fd00::1]:443"},
		"a pod address":               {"198.18.0.7:443"},
		"the forward address":         {forward.String() + ":443"},
		"more than a start may carry": slices.Repeat([]string{"store.test:443"}, 1000),
	} {
		if forwards, err := traffic.ParseStorageForwards(endpoints); err == nil {
			t.Fatalf("%s was read as %v; want it refused", name, forwards)
		}
	}
}
