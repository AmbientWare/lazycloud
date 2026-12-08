package hostproto

import "time"

const (
	BlockVolumeCallTimeout = 30 * time.Second
	AcquireBlockVolumeHold = BlockVolumeCallTimeout / 3
)
