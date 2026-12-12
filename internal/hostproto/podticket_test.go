package hostproto

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func TestNoPodIsGivenTheStorageForwardAddress(t *testing.T) {
	t.Parallel()
	base := PodAddresses().Addr().As4()
	last := netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, binary.BigEndian.Uint32(base[:])+LastPodIndex)))
	if !PodAddresses().Contains(last) || !PodAddresses().Contains(StorageForwardAddress()) {
		t.Fatalf("the last pod's address %s or the forward %s is outside %s", last, StorageForwardAddress(), PodAddresses())
	}
	if last.Next() != StorageForwardAddress() || PodAddresses().Contains(StorageForwardAddress().Next()) {
		t.Fatalf("the last pod is at %s and the forward at %s; want the forward last in %s and right after the last pod", last, StorageForwardAddress(), PodAddresses())
	}
}
