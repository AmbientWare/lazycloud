package agent

import (
	"strings"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

type agentMetrics struct {
	sessions prometheus.Counter
	sampling prometheus.Histogram
	samples  prometheus.Counter
}

func newAgentMetrics(a *Agent, registerer prometheus.Registerer) agentMetrics {
	m := agentMetrics{
		sessions: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "lazycloud_agent_sessions_total", Help: "Control sessions the agent opened.",
		}),
		sampling: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "lazycloud_agent_metric_sampling_seconds", Help: "Time to sample every running container once.",
			Buckets: prometheus.ExponentialBuckets(0.0001, 3, 12),
		}),
		samples: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "lazycloud_agent_metric_samples_total", Help: "Container metric samples sent.",
		}),
	}
	if registerer != nil {
		registerer.MustRegister(m.sessions, m.sampling, m.samples, containerCollector{a}, diskDeviceCollector{a})
	}
	return m
}

var diskDevicesDesc = prometheus.NewDesc("lazycloud_agent_disk_devices", //nolint:gochecknoglobals // An immutable metric description.
	"The host's nbd devices by use: attached to a disk, held by a detached disk's mount that a running container keeps, or free.", []string{"use"}, nil)

type diskDeviceCollector struct{ a *Agent }

func (diskDeviceCollector) Describe(ch chan<- *prometheus.Desc) { ch <- diskDevicesDesc }

func (c diskDeviceCollector) Collect(ch chan<- prometheus.Metric) {
	if c.a.diskErr != nil {
		return
	}
	use, err := c.a.diskEngine.DeviceUse()
	if err != nil {
		return
	}
	for name, n := range map[string]int{"attached": use.Attached, "held": use.Held, "free": use.All - use.Attached - use.Held} {
		ch <- prometheus.MustNewConstMetric(diskDevicesDesc, prometheus.GaugeValue, float64(n), name)
	}
}

var containersDesc = prometheus.NewDesc("lazycloud_agent_containers", "Containers the agent tracks by phase.", []string{"phase"}, nil) //nolint:gochecknoglobals // An immutable metric description.

type containerCollector struct{ a *Agent }

func (containerCollector) Describe(ch chan<- *prometheus.Desc) { ch <- containersDesc }

func (c containerCollector) Collect(ch chan<- prometheus.Metric) {
	counts := map[hostproto.ContainerPhase]int{}
	for _, ctr := range c.a.trackedContainers() {
		ctr.mu.Lock()
		counts[ctr.phase]++
		ctr.mu.Unlock()
	}
	for phase, n := range counts {
		name := strings.ToLower(strings.TrimPrefix(phase.String(), "CONTAINER_PHASE_"))
		ch <- prometheus.MustNewConstMetric(containersDesc, prometheus.GaugeValue, float64(n), name)
	}
}
