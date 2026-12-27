// Package publicip owns the rule for whether an address reaches the public
// internet.
package publicip

import (
	"errors"
	"fmt"
	"net/netip"
	"syscall"
)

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

// ErrNotPublic marks a connection refused because its address is not public.
var ErrNotPublic = errors.New("the address is not public")

// DialControl returns a net.Dialer Control that refuses every address that is
// not public. The dialer calls it with each address it is about to connect
// to, so a name cannot resolve to a public address for a check and a private
// one for the connection.
func DialControl(n NAT64) func(network, address string, conn syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		addr, err := netip.ParseAddrPort(address)
		if err != nil || !Is(addr.Addr(), n) {
			return fmt.Errorf("%w: %s", ErrNotPublic, address)
		}
		return nil
	}
}
