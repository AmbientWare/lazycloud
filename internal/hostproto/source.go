package hostproto

import "fmt"

const (
	maxSourceFiles    = 100_000
	MaxUnpackedSource = 4 << 30
)

func RefuseSource(files int, unpacked uint64) string {
	switch {
	case files > maxSourceFiles:
		return fmt.Sprintf("the source has %d files, more than the %d a container can hold; leave out what it does not need", files, maxSourceFiles)
	case unpacked > MaxUnpackedSource:
		return fmt.Sprintf("the source is over %d GiB unpacked, more than a container can hold; leave out what it does not need", MaxUnpackedSource>>30)
	}
	return ""
}
