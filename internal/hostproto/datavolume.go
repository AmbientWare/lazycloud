package hostproto

const (
	DataRoot        = "/var/lib/lazycloud-data"
	FrameCacheBytes = 32 << 30
	DiskDirtyBytes  = 4 << 30
	// DiskBlockBytes divides every disk's size, and is the block size of
	// its filesystem; MaxDiskBytes bounds a disk.
	DiskBlockBytes = 4096
	MaxDiskBytes   = 1 << 40
)

// DiskSlots is how many disks a data volume of volumeBytes holds room for
// beside the frame cache, rounded, since the filesystem keeps a little of
// the volume for itself.
func DiskSlots(volumeBytes int64) int64 {
	return max(0, (volumeBytes-FrameCacheBytes+DiskDirtyBytes/2)/DiskDirtyBytes)
}

// DataVolumeBytes is the data volume that holds room for disks.
func DataVolumeBytes(disks int) int64 {
	return FrameCacheBytes + int64(disks)*DiskDirtyBytes
}
