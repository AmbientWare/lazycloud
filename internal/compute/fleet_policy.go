package compute

import (
	"slices"
	"time"

	"github.com/AmbientWare/lazycloud/internal/cpu"
)

// Plus is a + b in every dimension.
func (a FleetCapacity) Plus(b FleetCapacity) FleetCapacity {
	return FleetCapacity{CPUMillis: a.CPUMillis + b.CPUMillis, MemoryBytes: a.MemoryBytes + b.MemoryBytes, GPUs: a.GPUs + b.GPUs}
}

func (a FleetCapacity) Minus(b FleetCapacity) FleetCapacity {
	return FleetCapacity{CPUMillis: a.CPUMillis - b.CPUMillis, MemoryBytes: a.MemoryBytes - b.MemoryBytes, GPUs: a.GPUs - b.GPUs}
}

func (a FleetCapacity) Times(n int) FleetCapacity {
	return FleetCapacity{CPUMillis: a.CPUMillis * cpu.Millis(n), MemoryBytes: a.MemoryBytes * int64(n), GPUs: a.GPUs * n}
}

func (a FleetCapacity) Covers(b FleetCapacity) bool {
	return a.CPUMillis >= b.CPUMillis && a.MemoryBytes >= b.MemoryBytes && a.GPUs >= b.GPUs
}

func (a FleetCapacity) Upper(b FleetCapacity) FleetCapacity {
	return FleetCapacity{CPUMillis: max(a.CPUMillis, b.CPUMillis), MemoryBytes: max(a.MemoryBytes, b.MemoryBytes), GPUs: max(a.GPUs, b.GPUs)}
}

func (a FleetCapacity) Lower(b FleetCapacity) FleetCapacity {
	return FleetCapacity{CPUMillis: min(a.CPUMillis, b.CPUMillis), MemoryBytes: min(a.MemoryBytes, b.MemoryBytes), GPUs: min(a.GPUs, b.GPUs)}
}

func (a FleetCapacity) Clamp() FleetCapacity { return a.Upper(FleetCapacity{}) }

// Percent is p percent of a: CPU and memory rounded up, GPUs rounded down to
// whole cards. A share of GPU capacity under one card is empty.
func (a FleetCapacity) Percent(p int64) FleetCapacity {
	roundUp := func(v int64) int64 { return (v*p + 99) / 100 }
	wholeCards := int64(a.GPUs) * p / 100
	if underOneCard := a.GPUs > 0 && wholeCards == 0; underOneCard {
		return FleetCapacity{}
	}
	return FleetCapacity{CPUMillis: cpu.Millis(roundUp(int64(a.CPUMillis))), MemoryBytes: roundUp(a.MemoryBytes), GPUs: int(wholeCards)}
}

// Empty reports whether a has nothing positive in any dimension.
func (a FleetCapacity) Empty() bool { return FleetCapacity{}.Covers(a) }

func (a FleetCapacity) fits(shape FleetCapacity, limit int) int {
	n := int64(limit)
	for _, d := range [][2]int64{{int64(a.CPUMillis), int64(shape.CPUMillis)}, {a.MemoryBytes, shape.MemoryBytes}, {int64(a.GPUs), int64(shape.GPUs)}} {
		if d[1] > 0 {
			n = min(n, max(d[0], 0)/d[1])
		}
	}
	return int(n)
}

func totalOf[T any](items []T, f func(T) FleetCapacity) FleetCapacity {
	var total FleetCapacity
	for _, item := range items {
		total = total.Plus(f(item))
	}
	return total
}

type ReserveMarket struct {
	Preemptible bool
	GPU         string
}

func (m ReserveMarket) String() string {
	market, gpu := "on_demand", "cpu"
	if m.Preemptible {
		market = "spot"
	}
	if m.GPU != "" {
		gpu = m.GPU
	}
	return market + ":" + gpu
}

func (m ReserveMarket) spotCPU() bool { return m == ReserveMarket{Preemptible: true} }

func (m ReserveMarket) buyMarket() Market {
	if m.Preemptible {
		return MarketSpot
	}
	return MarketOnDemand
}

func reserveMarketOf(market Market, gpu string) ReserveMarket {
	return ReserveMarket{Preemptible: market == MarketSpot, GPU: gpu}
}

// HeadroomTarget is a minimum spare capacity and the share of current load
// kept free, whichever is larger.
type HeadroomTarget struct {
	Floor       FleetCapacity
	LoadPercent int64
}

func (t HeadroomTarget) Of(load FleetCapacity) FleetCapacity {
	return t.Floor.Upper(load.Percent(t.LoadPercent))
}

// MarketReserve is the running headroom a market keeps warm and the
// headroom it keeps as stopped machines.
type MarketReserve struct {
	Warm        HeadroomTarget
	Stopped     HeadroomTarget
	FitLargest  bool
	AwaitReturn bool
}

type LargestShape struct {
	Window                time.Duration
	Default, SpotGPU, Cap FleetCapacity
	CapDisks              int
}

func (s LargestShape) of(m ReserveMarket, largest FleetCapacity, disks int, catalog []CatalogType) (FleetCapacity, int) {
	switch {
	case m.GPU == "":
		largest = largest.Upper(s.Default)
	case largest.GPUs > 0:
		largest.GPUs = 1
	case m.Preemptible:
		largest = s.SpotGPU
	default:
		return FleetCapacity{}, 0
	}
	var offered FleetCapacity
	for _, t := range catalog {
		if u := t.Usable(0); t.GPU == m.GPU && s.Cap.Covers(u) {
			offered = offered.Upper(u)
		}
	}
	return largest.Lower(s.Cap).Lower(offered), min(disks, s.CapDisks)
}

type GPUReserve struct{ Spot, OnDemand MarketReserve }

type BatchWindow struct {
	Quiet, Max time.Duration
}

// Policy is the fleet capacity policy, reviewed like prices. Every capacity
// is usable capacity, what hosts advertise.
type Policy struct {
	// MarginPercent is the share of rate-card revenue a purchase keeps after
	// its supplier cost.
	MarginPercent int64
	// Provision is how long a bought host runs, paid for, before it serves
	// or stops as a reserve.
	Provision time.Duration
	// CostHorizon is how long a purchase is priced over and how long a
	// market holds its stopped target.
	CostHorizon time.Duration
	// MaxGrowthActions bounds one market's resumes and purchases in a pass.
	MaxGrowthActions int
	Spot, OnDemand   MarketReserve
	// GPU is the reserve per GPU model; a model left out keeps none.
	GPU          map[string]GPUReserve
	LargestShape LargestShape
	// ArrivalWindow is how far back the CPU Spot market's arrivals set its
	// warm headroom.
	ArrivalWindow time.Duration
	// WarmWindow is how far back a market's starts size its warm floor and
	// headroom.
	WarmWindow time.Duration
	Batch      BatchWindow
	// Keep is how long a market holds its running target once its load
	// falls, and how long a host resumed for a burst counts as due back.
	Keep time.Duration
	// SpotPriceAge is the oldest Spot quote that prices a purchase.
	SpotPriceAge time.Duration
	// SpotWait is how long Spot-tolerant GPU work waits for an offer within
	// the margin before it buys a host at a loss.
	SpotWait time.Duration
	// LossCapPercent is the most of a host's hourly cost bought at a loss,
	// and LossBudget, in micros, what those hosts may lose a day.
	LossCapPercent int64
	LossBudget     int64
	// QueueTimeout is how long pending fleet work waits for a host that has
	// not launched before execution ends it as a start failure.
	QueueTimeout time.Duration
	Starts       StartTimes
}

// StartTimes are how long work waits for its first container after each
// way a host starts. SpotDisable is how long EC2 takes, on average, to
// disable a stopped Spot instance's persistent request before it starts,
// and SpotDisableMax the longest work waits for that.
type StartTimes struct {
	Launch, GPULaunch, Resume, GPUResume, SpotDisable, SpotDisableMax time.Duration
}

// DefaultPolicy is the policy the planner runs. The CPU Spot market keeps
// only its floor stopped. A Spot GPU market counts its serving hosts as
// reserve supply. The default largest shape is the largest CPU host that
// hibernates, the Spot GPU largest shape a one-card host, and the cap a
// one-card host of 16 cores and 64 GiB.
func DefaultPolicy() Policy {
	gpuModelsReserved := []string{"T4", "A10G", "L4"}
	cpuWarmHeadroom := HeadroomTarget{Floor: FleetCapacity{CPUMillis: 1000, MemoryBytes: 4 * gib}, LoadPercent: 25}
	cpuStoppedHeadroom := HeadroomTarget{Floor: FleetCapacity{CPUMillis: 3000, MemoryBytes: 12 * gib}, LoadPercent: 50}
	gpuWarmHeadroom := HeadroomTarget{LoadPercent: 25}
	gpuStoppedHeadroom := HeadroomTarget{LoadPercent: 50}
	onDemandCPU := MarketReserve{Warm: cpuWarmHeadroom, Stopped: cpuStoppedHeadroom, FitLargest: true}
	spotCPU := onDemandCPU
	spotCPU.Stopped.LoadPercent = 0
	onDemandGPU := MarketReserve{Warm: gpuWarmHeadroom, Stopped: gpuStoppedHeadroom, FitLargest: true}
	spotGPU := onDemandGPU
	spotGPU.AwaitReturn = true
	gpus := map[string]GPUReserve{}
	for _, model := range gpuModelsReserved {
		gpus[model] = GPUReserve{Spot: spotGPU, OnDemand: onDemandGPU}
	}
	largestHibernatingCPUHost := CatalogType{Topology: twoPerCore(16), MemoryBytes: 32 * gib}.Usable(0)
	oneCardSpotFloorHost := CatalogType{Topology: twoPerCore(8), MemoryBytes: 32 * gib, GPUCount: 1}.Usable(0)
	largestReserveType := CatalogType{Topology: twoPerCore(32), MemoryBytes: 64 * gib, GPUCount: 1}
	return Policy{
		MarginPercent:    5,
		Provision:        300 * time.Second,
		CostHorizon:      time.Hour,
		MaxGrowthActions: 16,
		Spot:             spotCPU,
		OnDemand:         onDemandCPU,
		GPU:              gpus,
		LargestShape: LargestShape{
			Window: 7 * 24 * time.Hour, Default: largestHibernatingCPUHost, SpotGPU: oneCardSpotFloorHost,
			Cap: largestReserveType.Usable(0), CapDisks: largestReserveType.DiskSlots(),
		},
		ArrivalWindow:  2 * time.Minute,
		WarmWindow:     30 * time.Minute,
		Batch:          BatchWindow{Quiet: time.Second, Max: 5 * time.Second},
		Keep:           2 * time.Minute,
		SpotWait:       2 * time.Minute,
		LossCapPercent: 15,
		LossBudget:     20_000_000,
		QueueTimeout:   20 * time.Minute,
		SpotPriceAge:   time.Hour,
		Starts: StartTimes{
			Launch: 23 * time.Second, GPULaunch: 150 * time.Second, Resume: 15 * time.Second, GPUResume: 70 * time.Second,
			SpotDisable: 66 * time.Second, SpotDisableMax: 180 * time.Second,
		},
	}
}

func (p Policy) Reserve(m ReserveMarket) MarketReserve {
	switch {
	case m.GPU != "" && m.Preemptible:
		return p.GPU[m.GPU].Spot
	case m.GPU != "":
		return p.GPU[m.GPU].OnDemand
	case m.Preemptible:
		return p.Spot
	}
	return p.OnDemand
}

func (p Policy) Markets() []ReserveMarket {
	markets := []ReserveMarket{{Preemptible: true}, {}}
	cards := make([]string, 0, len(p.GPU))
	for card := range p.GPU {
		cards = append(cards, card)
	}
	slices.Sort(cards)
	for _, card := range cards {
		markets = append(markets, ReserveMarket{Preemptible: true, GPU: card}, ReserveMarket{GPU: card})
	}
	return markets
}
