package serverlink

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// SleepThreshold is the shortest gap that counts as a sleep.
const SleepThreshold = time.Second

const clockJumpHorizon = 10 * 365 * 24 * time.Hour

// Clock is the kernel's view of sleep. CLOCK_MONOTONIC stops while the
// machine sleeps and CLOCK_BOOTTIME does not, so their gap grows by the length
// of each sleep. The kernel treats a resume as a wall clock change, which is
// what Jumped waits for.
type Clock interface {
	Gap() time.Duration
	Jumped(ctx context.Context) error
	Close() error
}

// kernelClock is a timerfd armed with TFD_TIMER_CANCEL_ON_SET: the kernel
// cancels it on every wall clock change, including a resume, which makes it
// readable at once.
type kernelClock struct {
	timer *os.File
}

// OpenKernelClock opens this machine's clock.
func OpenKernelClock() (Clock, error) {
	fd, err := unix.TimerfdCreate(unix.CLOCK_REALTIME, unix.TFD_NONBLOCK|unix.TFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("a host needs a timerfd clock jump notice to see a resume from sleep: %w", err)
	}
	// A non-blocking descriptor joins the runtime poller, so a read waits
	// without holding a thread and ends on a deadline.
	c := &kernelClock{timer: os.NewFile(uintptr(fd), "clock-jumps")}
	if err := c.arm(); err != nil {
		_ = c.timer.Close()
		return nil, err
	}
	return c, nil
}

func (c *kernelClock) arm() error {
	conn, err := c.timer.SyscallConn()
	if err != nil {
		return fmt.Errorf("arm the clock jump timer: %w", err)
	}
	at := unix.NsecToTimespec(time.Now().Add(clockJumpHorizon).UnixNano())
	var setErr error
	if err := conn.Control(func(fd uintptr) {
		if fd > math.MaxInt {
			setErr = fmt.Errorf("descriptor %d is out of range", fd)
			return
		}
		setErr = unix.TimerfdSettime(int(fd), unix.TFD_TIMER_ABSTIME|unix.TFD_TIMER_CANCEL_ON_SET, &unix.ItimerSpec{Value: at}, nil)
	}); err != nil {
		return fmt.Errorf("arm the clock jump timer: %w", err)
	}
	if setErr != nil {
		return fmt.Errorf("arm the clock jump timer: %w", setErr)
	}
	return nil
}

func (kernelClock) Gap() time.Duration {
	var boot, mono unix.Timespec
	// Both clocks exist on every kernel Go supports; reading them cannot
	// fail with valid arguments. CLOCK_BOOTTIME is read second, so the time
	// between the reads never makes the gap negative.
	_ = unix.ClockGettime(unix.CLOCK_MONOTONIC, &mono)
	_ = unix.ClockGettime(unix.CLOCK_BOOTTIME, &boot)
	return time.Duration(boot.Nano() - mono.Nano())
}

func (c *kernelClock) Jumped(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() { _ = c.timer.SetReadDeadline(time.Now()) })
	defer stop()
	var buf [8]byte
	_, err := c.timer.Read(buf[:])
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// A cancelled timer reads ECANCELED; an expired one, ten years on,
	// reads its count. Both rearm.
	if err != nil && !errors.Is(err, unix.ECANCELED) {
		return fmt.Errorf("read the clock jump timer: %w", err)
	}
	return c.arm()
}

func (c *kernelClock) Close() error { return c.timer.Close() } //nolint:wrapcheck // Closing a local descriptor.

// WatchSleep calls resumed after each sleep of the machine, with how long it
// slept, until ctx ends or the clock fails.
func WatchSleep(ctx context.Context, clock Clock, resumed func(slept time.Duration)) error {
	last := clock.Gap()
	for {
		if err := clock.Jumped(ctx); err != nil {
			return err
		}
		gap := clock.Gap()
		slept := gap - last
		last = gap
		if slept > SleepThreshold {
			resumed(slept)
		}
	}
}
