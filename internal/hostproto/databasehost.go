package hostproto

import "os"

const DatabaseHostEnv = "LAZYCLOUD_DATABASE_HOST"

func DatabaseHost() bool {
	v := os.Getenv(DatabaseHostEnv)
	return v == "1" || v == "true"
}

const (
	DatabaseRemapUser        = "lazycloud-remap"
	DatabaseRemapRoot uint32 = 1 << 22
	DatabaseRemapIDs  uint32 = 1 << 21
)

const DatabaseTmpBytes = 64 << 20

func DatabaseCapabilities() []string {
	return []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETUID", "SETGID", "KILL"}
}
