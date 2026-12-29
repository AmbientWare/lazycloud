package traffic

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
)

// ForwardStorage carries conn, which a container opened to destination, as
// the program does once the host redirected it.
func ForwardStorage(ctx context.Context, conn *net.TCPConn, destination netip.AddrPort, names []string) error {
	return newStoreReach(slog.Default()).forward(ctx, conn, destination, names)
}
