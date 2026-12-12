package edge

import (
	"errors"
	"math"

	"golang.org/x/sys/unix"
)

func peerClosed(fd uintptr) bool {
	if fd > math.MaxInt32 {
		return false
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLRDHUP}}
	for {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err == nil && n > 0 && fds[0].Revents&(unix.POLLRDHUP|unix.POLLHUP|unix.POLLERR) != 0
	}
}
