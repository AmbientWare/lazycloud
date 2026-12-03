package layersource

import "golang.org/x/sys/unix"

// UntracedOpen opens a served disk file for reads that stay out of the
// disk's start trace.
const UntracedOpen = unix.O_NOATIME
