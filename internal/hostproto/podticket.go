package hostproto

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net/netip"
	"time"

	"github.com/google/uuid"
)

// PodPort is the port a fleet host's agent accepts pod connections from
// other hosts' agents on. The fleet's security group admits it between
// hosts, and every fleet host's agent drops it from its container bridges
// before it listens.
const PodPort = 12123

// VolumePeerPort is the port a fleet host's volume cache serves the other
// hosts of its region on. The fleet's security group admits it between
// hosts, and every fleet host's agent drops it from its container bridges.
const VolumePeerPort = 12122

// PodAddresses holds every pod address. It is reserved for benchmarks, so
// it is neither a container's own network nor routed on the internet, and
// each workspace uses all of it.
func PodAddresses() netip.Prefix {
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{198, 18, 0, 0}), podPrefixBits)
}

// StorageForwardAddress is the address a container reaches the platform's
// own object storage at, on every host: the last of PodAddresses, which no
// pod is given.
func StorageForwardAddress() netip.Addr {
	base := PodAddresses().Addr().As4()
	return netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, binary.BigEndian.Uint32(base[:])+LastPodIndex+1)))
}

// LastPodIndex is the highest index a workspace gives a pod, whose address
// is PodAddresses' first plus the index. The address after it is
// StorageForwardAddress.
const LastPodIndex = 1<<(32-podPrefixBits) - 2

const podPrefixBits = 15

const (
	// PodTicketSize is the size of every pod ticket.
	PodTicketSize = podSigned + ed25519.SignatureSize
	// PodTicketSkew is how far a host's clock may run ahead of the server's
	// before the host refuses fresh tickets as expired.
	PodTicketSkew = 5 * time.Minute

	podNonceSize = 16
	podSigned    = 16 + 16 + 2 + 8 + podNonceSize
)

var (
	// ErrPodTicket means a ticket is malformed or not signed by the server.
	ErrPodTicket = errors.New("the pod ticket is not valid")
	// ErrPodTicketExpired means the server signed a ticket that is past its
	// time: it was held too long, or this host's clock runs ahead.
	ErrPodTicketExpired = errors.New("the pod ticket expired")
)

// PodTicket admits one connection to a port of a container.
type PodTicket struct {
	Container uuid.UUID
	// Workspace is the container's, which an agent bounds connections by.
	Workspace uuid.UUID
	Port      uint16
	// Expires is when agents stop admitting the ticket, PodTicketSkew after
	// the time the server signed it for.
	Expires time.Time
	// Nonce tells one ticket from another, so an agent admits each once.
	Nonce [podNonceSize]byte
}

// SignPodTicket makes a ticket for one connection to the container's port,
// good until expires on the server's clock.
func SignPodTicket(key ed25519.PrivateKey, container, workspace uuid.UUID, port uint16, expires time.Time) []byte {
	ticket := make([]byte, podSigned, PodTicketSize)
	copy(ticket, container[:])
	copy(ticket[16:], workspace[:])
	binary.BigEndian.PutUint16(ticket[32:], port)
	binary.BigEndian.PutUint64(ticket[34:], uint64(expires.Unix())) //nolint:gosec // expiry times are after 1970
	_, _ = rand.Read(ticket[42:podSigned])
	return append(ticket, ed25519.Sign(key, ticket)...)
}

// OpenPodTicket returns the ticket when the holder of key signed it and it
// has not expired at now.
func OpenPodTicket(key ed25519.PublicKey, ticket []byte, now time.Time) (PodTicket, error) {
	if len(key) != ed25519.PublicKeySize || len(ticket) != PodTicketSize || !ed25519.Verify(key, ticket[:podSigned], ticket[podSigned:]) {
		return PodTicket{}, ErrPodTicket
	}
	t := PodTicket{
		Container: uuid.UUID(ticket[:16]),
		Workspace: uuid.UUID(ticket[16:32]),
		Port:      binary.BigEndian.Uint16(ticket[32:]),
		Expires:   time.Unix(int64(binary.BigEndian.Uint64(ticket[34:])), 0).Add(PodTicketSkew), //nolint:gosec // written by SignPodTicket
	}
	copy(t.Nonce[:], ticket[42:podSigned])
	if !now.Before(t.Expires) {
		return PodTicket{}, ErrPodTicketExpired
	}
	return t, nil
}
