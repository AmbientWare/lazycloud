package publicip

import (
	"net/netip"
	"testing"
)

func TestNonPublicAddresses(t *testing.T) {
	t.Parallel()
	for addr, public := range map[string]bool{
		"8.8.8.8": true, "2606:4700::1111": true,
		"10.0.0.1": false, "127.0.0.1": false, "169.254.169.254": false, "100.64.0.1": false,
		"::1": false, "fd00::1": false, "64:ff9b::a9fe:a9fe": false, "64:ff9b:1::1": false,
	} {
		if got := Is(netip.MustParseAddr(addr), RefuseNAT64); got != public {
			t.Errorf("Is(%s) = %v", addr, got)
		}
	}
	if !Is(netip.MustParseAddr("64:ff9b::808:808"), AllowNAT64) || Is(netip.MustParseAddr("100.64.0.1"), AllowNAT64) {
		t.Error("AllowNAT64 must admit NAT64 addresses and nothing else that is refused")
	}
}
