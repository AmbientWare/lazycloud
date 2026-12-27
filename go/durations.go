package lazycloud

import (
	"fmt"
	"time"
)

// KeepWarmAlways, as in KeepWarm: new(lazycloud.KeepWarmAlways), never stops a
// container for being idle.
const KeepWarmAlways = -1 * time.Second

func wholeSeconds(of string, value time.Duration) (int, error) {
	if value <= 0 {
		return 0, fmt.Errorf("%s must be longer than zero, not %s", of, value)
	}
	return ceilSeconds(value), nil
}

func ceilSeconds(value time.Duration) int {
	seconds := value / time.Second
	if value%time.Second > 0 {
		seconds++
	}
	return int(seconds)
}

func idleSeconds(of string, value time.Duration) (int, error) {
	if value == KeepWarmAlways {
		return -1, nil
	}
	if value <= 0 {
		return 0, fmt.Errorf("%s must be longer than zero, or KeepWarmAlways, not %s", of, value)
	}
	return ceilSeconds(value), nil
}
