package hostproto

import "os"

// DatabaseHostEnv set to 1 in the agent's and the snapshotter's units makes
// a host a database pool host.
const DatabaseHostEnv = "LAZYCLOUD_DATABASE_HOST"

// DatabaseHost reports whether DatabaseHostEnv makes this a database pool
// host.
func DatabaseHost() bool {
	v := os.Getenv(DatabaseHostEnv)
	return v == "1" || v == "true"
}

// A database pool host's Docker runs every container in a user namespace:
// container id n is host id DatabaseRemapRoot+n for n below
// DatabaseRemapIDs, which covers root, the platform uid and every engine
// uid, and container ids at or above it map to nothing. DatabaseRemapUser
// names the range in /etc/subuid and /etc/subgid.
const (
	DatabaseRemapUser        = "lazycloud-remap"
	DatabaseRemapRoot uint32 = 1 << 22
	DatabaseRemapIDs  uint32 = 1 << 21
)

// DatabaseTmpBytes bounds a database container's /tmp, the only writable
// directory its read-only root has: the engine's socket, the platform's
// state files and the start script's configuration live there.
const DatabaseTmpBytes = 64 << 20

// DatabaseCapabilities are the only capabilities a database container
// holds: its start script changes owners and modes on the volume, switches
// to the engine uid and signals its children. Without NET_ADMIN it cannot
// change the netfilter rules that confine its traffic.
func DatabaseCapabilities() []string {
	return []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETUID", "SETGID", "KILL"}
}
