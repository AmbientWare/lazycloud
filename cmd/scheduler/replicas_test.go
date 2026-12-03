package main

import (
	"bufio"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/AmbientWare/lazycloud/internal/database/dbtest"
	"github.com/AmbientWare/lazycloud/internal/testkit"
)

const idlePassLimit = 16

// An idle scheduler runs few passes, and a second replica adds none: only
// the elected leader runs timed passes, and with no live work its quiet
// loops wait for a wake. Every pass is at least one transaction, so this
// bounds the idle statement rate without depending on when PostgreSQL
// publishes its statistics.
func TestIdlePassesDoNotGrowWithReplicas(t *testing.T) {
	pool := dbtest.New(t)
	schedulerEnv(t, pool)
	rollupCurrent(t, pool)
	release := holdLeadership(t, pool)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var metrics []string
	var stops []func()
	for range 2 {
		health, scrape := freeAddr(t), freeAddr(t)
		t.Setenv("LAZYCLOUD_HEALTH_ADDR", health)
		t.Setenv("LAZYCLOUD_METRICS_ADDR", scrape)
		stops = append(stops, runScheduler(ctx, t))
		waitOK(t, "http://"+health+"/readyz")
		metrics = append(metrics, "http://"+scrape+"/metrics")
	}
	release()
	leader, before := led(t, metrics)
	standby := total(passes(t, metrics[1-leader]))
	after := passesUntil(t, metrics[leader], "host_loss", before["host_loss"]+2)
	ran := total(after) - total(before)
	t.Logf("idle passes over two slow ticks: %v by the leader", ran)
	if ran > idlePassLimit {
		t.Errorf("an idle leader ran %v passes over two slow ticks, over %d", ran, idlePassLimit)
	}
	if n := total(passes(t, metrics[1-leader])) - standby; n > 1 {
		t.Errorf("the standby ran %v idle passes", n)
	}

	cancel()
	for _, stopped := range stops {
		stopped()
	}
}

func rollupCurrent(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "update container_metric_rollup set rolled_through = date_trunc('minute', now() - interval '2 minutes')"); err != nil {
		t.Fatal(err)
	}
}

func led(t *testing.T, urls []string) (int, map[string]float64) {
	t.Helper()
	var leader int
	var counts map[string]float64
	testkit.Eventually(t, "a replica runs every loop's lead pass", func() bool {
		for i, url := range urls {
			counts = passes(t, url)
			if !slices.ContainsFunc(slices.Collect(maps.Values(counts)), func(n float64) bool { return n < 2 }) {
				leader = i
				return true
			}
		}
		return false
	})
	return leader, counts
}

func passesUntil(t *testing.T, url, loop string, n float64) map[string]float64 {
	t.Helper()
	return testkit.Await(t, fmt.Sprintf("%s finishes %v passes", loop, n), func() (map[string]float64, bool) {
		counts := passes(t, url)
		return counts, counts[loop] >= n
	})
}

func total(counts map[string]float64) float64 {
	n := 0.0
	for _, c := range counts {
		n += c
	}
	return n
}

func passes(t *testing.T, url string) map[string]float64 {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out := map[string]float64{}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "lazycloud_scheduler_pass_seconds_count{pass=\"") {
			continue
		}
		loop, _, _ := strings.Cut(strings.TrimPrefix(line, "lazycloud_scheduler_pass_seconds_count{pass=\""), "\"")
		fields := strings.Fields(line)
		n, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil {
			t.Fatal(err)
		}
		out[loop] = n
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
