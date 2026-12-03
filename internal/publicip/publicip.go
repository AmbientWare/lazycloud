// Package publicip owns the rule for whether an address reaches the public
// internet.
package publicip

import "net/netip"

type NAT64 bool

const (
	RefuseNAT64 NAT64 = false
	AllowNAT64  NAT64 = true
)

func Is(addr netip.Addr, n NAT64) bool {
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(addr) {
		return false
	}
	if n == AllowNAT64 {
		return true
	}
	return !netip.MustParsePrefix("64:ff9b::/96").Contains(addr) && !netip.MustParsePrefix("64:ff9b:1::/48").Contains(addr)
}
