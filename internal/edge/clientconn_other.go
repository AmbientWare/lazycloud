//go:build !linux

package edge

// peerClosed cannot tell without reading where the socket does not report
// a peer's close apart from its data.
func peerClosed(uintptr) bool { return false }
