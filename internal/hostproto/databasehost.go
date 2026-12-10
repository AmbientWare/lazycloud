package hostproto

const (
	DatabaseRemapUser        = "lazycloud-remap"
	DatabaseRemapRoot uint32 = 1 << 22
	DatabaseRemapIDs  uint32 = 1 << 21
)

const DatabaseTmpBytes = 64 << 20

func DatabaseCapabilities() []string {
	return []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "SETUID", "SETGID", "KILL"}
}
