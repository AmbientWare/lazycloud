package main

import (
	"regexp"
	"strconv"
	"testing"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

// A second replica adds no idle passes: only the elected leader runs timed
// passes. Every pass is at least one transaction, so idle database load
// does not grow with replicas. Nothing wakes the host loss loop, so its
// passes after the first are all timed.
func TestIdlePassesDoNotGrowWithReplicas(t *testing.T) {
	pool := dbtest.New(t)
	schedulerEnv(t, pool)
	replicas := [2]scheduler{runScheduler(t, testTicks()), runScheduler(t, testTicks())}
	counts := testkit.Await(t, "one replica runs timed passes", func() ([2]int, bool) {
		n := [2]int{passes(t, replicas[0].metrics)["host_loss"], passes(t, replicas[1].metrics)["host_loss"]}
		return n, max(n[0], n[1]) >= 5
	})
	if min(counts[0], counts[1]) != 1 {
		t.Errorf("the replicas ran %v host loss passes, want the standby to run only its first", counts)
	}

	for _, replica := range replicas {
		replica.stop()
	}
}

var passCount = regexp.MustCompile(`(?m)^lazycloud_scheduler_pass_seconds_count\{pass="([^"]+)".*\} (\d+)$`)

func passes(t *testing.T, url string) map[string]int {
	t.Helper()
	_, body, _ := testkit.Get(t, url, nil)
	out := map[string]int{}
	for _, m := range passCount.FindAllStringSubmatch(string(body), -1) {
		n, err := strconv.Atoi(m[2])
		if err != nil {
			t.Fatal(err)
		}
		out[m[1]] = n
	}
	return out
}
