package compute

import (
	"slices"
	"strings"
	"time"

	"github.com/AmbientWare/lazycloud/internal/arith"
	"github.com/AmbientWare/lazycloud/internal/cpu"
	"github.com/AmbientWare/lazycloud/internal/hostproto"
)

// CatalogType is an instance type the platform fleet buys.
type CatalogType struct {
	Name          string
	Architecture  string
	Processor     cpu.Processor
	Topology      cpu.Topology
	MemoryBytes   int64
	GPU           string
	GPUCount      int
	Hibernates    bool
	InstanceStore bool
	DatabasePool  bool
	// SharedOnly is a pool type bought only for a database it holds two of:
	// one larger database alone on it costs more than on a type it shares.
	SharedOnly bool
	EBS        IOLimit
	prices     [4]int64
}

type IOLimit struct {
	IOPS           int64
	BytesPerSecond int64
}

// nitroAttachments is how many EBS volumes and network interfaces a Nitro
// instance attaches at once; the root and data volumes and one network
// interface take three of them.
const nitroAttachments = 28

const BlockVolumeSlots = nitroAttachments - 3

func priceRegions() []string { return []string{"us-east-2", "us-west-1", "us-east-1", "us-west-2"} }

func (t CatalogType) OnDemandMicros(region string) (int64, bool) {
	n := slices.Index(priceRegions(), region)
	if n < 0 || t.prices[n] == 0 {
		return 0, false
	}
	return t.prices[n], true
}

func (t CatalogType) CPUMillis() cpu.Millis { return t.Topology.CPUMillis() }

func (t CatalogType) VCPUs() int64 { return int64(t.Topology.Threads) }

// Usable is what a host of the type offers containers, as the agent computes
// it (agent/capacity.go): every core, and memory less the larger of a floor
// and a tenth. Memory is 94% of nominal until a host of the type has
// reported, then what it reported.
func (t CatalogType) Usable(reportedMemory int64) FleetCapacity {
	memory := reportedMemory
	if memory <= 0 {
		nominal := t.MemoryBytes * 94 / 100
		memory = nominal - max(512<<20, nominal/10)
	}
	return FleetCapacity{CPUMillis: t.CPUMillis(), MemoryBytes: memory, GPUs: t.GPUCount}
}

func (t CatalogType) RootGiB(hibernate bool) int64 {
	if hibernate && t.Hibernates {
		return rootVolumeGiB + arith.CeilDiv(t.MemoryBytes, gib)
	}
	return rootVolumeGiB
}

const (
	diskSlotCores = 1
	minDiskSlots  = 2
)

func (t CatalogType) DiskSlots() int {
	return max(minDiskSlots, t.Topology.Cores/diskSlotCores)
}

func (t CatalogType) DataVolumeGiB() int64 {
	if t.InstanceStore {
		return 0
	}
	return hostproto.DataVolumeBytes(t.DiskSlots()) / gib
}

func (t CatalogType) volumesMicros(region string, hibernate, reserve bool) int64 {
	return rootDiskMicros(region, t.RootGiB(hibernate)+t.DataVolumeGiB(), t.pricedRootMiBps(reserve))
}

func twoPerCore(vcpus int) cpu.Topology { return cpu.Topology{Threads: vcpus, Cores: vcpus / 2} }

func onePerCore(vcpus int) cpu.Topology { return cpu.Topology{Threads: vcpus, Cores: vcpus} }

func Catalog(databasePool bool) []CatalogType {
	return slices.DeleteFunc(FleetCatalog(), func(t CatalogType) bool { return t.DatabasePool != databasePool })
}

// CatalogTypeNamed finds a catalog type by name.
func CatalogTypeNamed(name string) (CatalogType, bool) {
	for _, t := range FleetCatalog() {
		if t.Name == name {
			return t, true
		}
	}
	return CatalogType{}, false
}

func (c *Compute) LaunchesDatabaseHosts() bool {
	return slices.ContainsFunc(c.fleet.Regions, func(region string) bool {
		return slices.ContainsFunc(Catalog(true), func(t CatalogType) bool {
			_, sold := t.OnDemandMicros(region)
			_, imaged := c.fleet.Images.of(region, t)
			return sold && imaged
		})
	})
}

func FleetArchitectures(databasePool bool) []string {
	var architectures []string
	for _, t := range Catalog(databasePool) {
		if !slices.Contains(architectures, t.Architecture) {
			architectures = append(architectures, t.Architecture)
		}
	}
	return architectures
}

type regionRates struct {
	gp3GiBMonth, gp3MiBpsMonth, ipv4Hour int64
}

func ratesIn(region string) regionRates {
	if region == "us-west-1" {
		return regionRates{gp3GiBMonth: 96_000, gp3MiBpsMonth: 48_000, ipv4Hour: 5_000}
	}
	return regionRates{gp3GiBMonth: 80_000, gp3MiBpsMonth: 40_000, ipv4Hour: 5_000}
}

func transferMicrosPerGB(from, to string) int64 {
	switch {
	case from == to:
		return 0
	case from+" "+to == "us-east-1 us-east-2" || from+" "+to == "us-east-2 us-east-1":
		return 10_000
	}
	return 20_000
}

const (
	torchColdReadMilliGB       = 2000
	coreHoursPerTorchColdRead  = 4
	transferMilliGBPerCoreHour = torchColdReadMilliGB / coreHoursPerTorchColdRead
)

func transferMicros(storageRegion, region string, t CatalogType) int64 {
	return int64(t.Topology.Cores) * transferMilliGBPerCoreHour * transferMicrosPerGB(storageRegion, region) / 1000
}

func readMicros(p Policy, read *VolumeRead, region string) int64 {
	if read == nil {
		return 0
	}
	return read.Bytes * transferMicrosPerGB(read.Region, region) / 1e9 * int64(time.Hour/time.Second) / int64(p.CostHorizon/time.Second)
}

const (
	baselineMiBps = 125
	buildMiBps    = 500
	buildCores    = 4
)

func (t CatalogType) RootMiBps() int64 {
	if t.Topology.Cores >= buildCores {
		return buildMiBps
	}
	return baselineMiBps
}

func (t CatalogType) pricedRootMiBps(reserve bool) int64 {
	if reserve {
		return reserveRootPricedMiBps
	}
	return t.RootMiBps()
}

const reserveRootPricedMiBps = baselineMiBps

func rootDiskMicros(region string, gib, mibps int64) int64 {
	r := ratesIn(region)
	return (gib*r.gp3GiBMonth + (mibps-baselineMiBps)*r.gp3MiBpsMonth + 719) / 720
}

func processorOf(instanceType string) cpu.Processor {
	const amd, intel = "AuthenticAMD", "GenuineIntel"
	family, size, _ := strings.Cut(instanceType, ".")
	virtual := size != "metal"
	switch family {
	case "c6a", "m6a", "r6a", "g6", "gr6", "g6e", "p5": // Milan
		return cpu.X86(amd, 25, 1, virtual)
	case "g5": // Rome
		return cpu.X86(amd, 23, 49, virtual)
	case "c7i", "m7i", "r7i": // Sapphire Rapids
		return cpu.X86(intel, 6, 143, virtual)
	case "g7e": // Emerald Rapids
		return cpu.X86(intel, 6, 207, virtual)
	case "c6i": // Ice Lake
		return cpu.X86(intel, 6, 106, virtual)
	case "g4dn", "p4d": // Cascade Lake
		return cpu.X86(intel, 6, 85, virtual)
	case "r7g": // Graviton3
		return cpu.ARM(0x41, 0xd40)
	}
	return ""
}

func FleetCatalog() []CatalogType {
	cpuType := func(name string, vcpus int, memGiB int64, hibernates bool, prices [4]int64) CatalogType {
		return CatalogType{
			Name: name, Architecture: "amd64", Processor: processorOf(name), Topology: twoPerCore(vcpus), MemoryBytes: memGiB * gib,
			Hibernates: hibernates, prices: prices,
		}
	}
	gpu := func(name string, vcpus int, memGiB int64, model string, cards int, prices [4]int64) CatalogType {
		return CatalogType{
			Name: name, Architecture: "amd64", Processor: processorOf(name), Topology: twoPerCore(vcpus), MemoryBytes: memGiB * gib,
			GPU: model, GPUCount: cards, InstanceStore: true, prices: prices,
		}
	}
	pool := func(name string, vcpus int, memGiB int64, ebs IOLimit, prices [4]int64) CatalogType {
		return CatalogType{
			Name: name, Architecture: "arm64", Processor: processorOf(name), Topology: onePerCore(vcpus), MemoryBytes: memGiB * gib,
			DatabasePool: true, EBS: ebs, prices: prices,
		}
	}
	smallestPool := pool("r7g.medium", 1, 8, IOLimit{IOPS: 2500, BytesPerSecond: 39_375_000}, [4]int64{53600, 0, 53600, 53600})
	smallestPool.SharedOnly = true
	return []CatalogType{
		smallestPool,
		pool("r7g.large", 2, 16, IOLimit{IOPS: 3600, BytesPerSecond: 78_750_000}, [4]int64{107100, 0, 107100, 107100}),
		pool("r7g.xlarge", 4, 32, IOLimit{IOPS: 6000, BytesPerSecond: 156_250_000}, [4]int64{214200, 0, 214200, 214200}),
		pool("r7g.2xlarge", 8, 64, IOLimit{IOPS: 12000, BytesPerSecond: 312_500_000}, [4]int64{428400, 0, 428400, 428400}),
		pool("r7g.4xlarge", 16, 128, IOLimit{IOPS: 20000, BytesPerSecond: 625_000_000}, [4]int64{856800, 0, 856800, 856800}),
		cpuType("m7i.large", 2, 8, true, [4]int64{100800, 117600, 100800, 100800}),
		cpuType("m7i.xlarge", 4, 16, true, [4]int64{201600, 235200, 201600, 201600}),
		cpuType("c6a.2xlarge", 8, 16, true, [4]int64{306000, 381600, 306000, 306000}),
		cpuType("c7i.2xlarge", 8, 16, true, [4]int64{357000, 445200, 357000, 357000}),
		cpuType("m6a.2xlarge", 8, 32, true, [4]int64{345600, 403200, 345600, 345600}),
		cpuType("m7i.2xlarge", 8, 32, true, [4]int64{403200, 470400, 403200, 403200}),
		cpuType("r6a.2xlarge", 8, 64, true, [4]int64{453600, 504000, 453600, 453600}),
		cpuType("r7i.2xlarge", 8, 64, true, [4]int64{529200, 588000, 529200, 529200}),
		cpuType("c6a.4xlarge", 16, 32, true, [4]int64{612000, 763200, 612000, 612000}),
		cpuType("m6a.4xlarge", 16, 64, true, [4]int64{691200, 806400, 691200, 691200}),
		cpuType("m7i.4xlarge", 16, 64, true, [4]int64{806400, 940800, 806400, 806400}),
		cpuType("r6a.4xlarge", 16, 128, true, [4]int64{907200, 1008000, 907200, 907200}),
		cpuType("c6a.8xlarge", 32, 64, true, [4]int64{1224000, 1526400, 1224000, 1224000}),
		cpuType("c6i.8xlarge", 32, 64, true, [4]int64{1360000, 1696000, 1360000, 1360000}),
		cpuType("m6a.8xlarge", 32, 128, true, [4]int64{1382400, 1612800, 1382400, 1382400}),
		cpuType("m7i.8xlarge", 32, 128, true, [4]int64{1612800, 1881600, 1612800, 1612800}),
		cpuType("r6a.8xlarge", 32, 256, false, [4]int64{1814400, 2016000, 1814400, 1814400}),
		cpuType("m7i.12xlarge", 48, 192, false, [4]int64{2419200, 2822400, 2419200, 2419200}),
		cpuType("m7i.16xlarge", 64, 256, false, [4]int64{3225600, 3763200, 3225600, 3225600}),
		gpu("g4dn.xlarge", 4, 16, "T4", 1, [4]int64{526000, 631000, 526000, 526000}),
		gpu("g4dn.2xlarge", 8, 32, "T4", 1, [4]int64{752000, 902000, 752000, 752000}),
		gpu("g4dn.4xlarge", 16, 64, "T4", 1, [4]int64{1204000, 1445000, 1204000, 1204000}),
		gpu("g4dn.8xlarge", 32, 128, "T4", 1, [4]int64{2176000, 2611000, 2176000, 2176000}),
		gpu("g4dn.16xlarge", 64, 256, "T4", 1, [4]int64{4352000, 5222000, 4352000, 4352000}),
		gpu("g4dn.12xlarge", 48, 192, "T4", 4, [4]int64{3912000, 4694000, 3912000, 3912000}),
		gpu("g4dn.metal", 96, 384, "T4", 8, [4]int64{7824000, 9389000, 7824000, 7824000}),
		gpu("g5.xlarge", 4, 16, "A10G", 1, [4]int64{1006000, 0, 1006000, 1006000}),
		gpu("g5.2xlarge", 8, 32, "A10G", 1, [4]int64{1212000, 0, 1212000, 1212000}),
		gpu("g5.4xlarge", 16, 64, "A10G", 1, [4]int64{1624000, 0, 1624000, 1624000}),
		gpu("g5.8xlarge", 32, 128, "A10G", 1, [4]int64{2448000, 0, 2448000, 2448000}),
		gpu("g5.16xlarge", 64, 256, "A10G", 1, [4]int64{4096000, 0, 4096000, 4096000}),
		gpu("g5.12xlarge", 48, 192, "A10G", 4, [4]int64{5672000, 0, 5672000, 5672000}),
		gpu("g5.24xlarge", 96, 384, "A10G", 4, [4]int64{8144000, 0, 8144000, 8144000}),
		gpu("g5.48xlarge", 192, 768, "A10G", 8, [4]int64{16288000, 0, 16288000, 16288000}),
		gpu("g6.xlarge", 4, 16, "L4", 1, [4]int64{804800, 0, 804800, 804800}),
		gpu("g6.2xlarge", 8, 32, "L4", 1, [4]int64{977600, 0, 977600, 977600}),
		gpu("g6.4xlarge", 16, 64, "L4", 1, [4]int64{1323200, 0, 1323200, 1323200}),
		gpu("g6.8xlarge", 32, 128, "L4", 1, [4]int64{2014400, 0, 2014400, 2014400}),
		gpu("g6.16xlarge", 64, 256, "L4", 1, [4]int64{3396800, 0, 3396800, 3396800}),
		gpu("g6.12xlarge", 48, 192, "L4", 4, [4]int64{4601600, 0, 4601600, 4601600}),
		gpu("g6.24xlarge", 96, 384, "L4", 4, [4]int64{6675200, 0, 6675200, 6675200}),
		gpu("g6.48xlarge", 192, 768, "L4", 8, [4]int64{13350400, 0, 13350400, 13350400}),
		gpu("gr6.4xlarge", 16, 128, "L4", 1, [4]int64{1539200, 0, 1539200, 1539200}),
		gpu("gr6.8xlarge", 32, 256, "L4", 1, [4]int64{2446400, 0, 2446400, 2446400}),
		gpu("g6e.xlarge", 4, 32, "L40S", 1, [4]int64{1861000, 0, 1861000, 1861000}),
		gpu("g6e.2xlarge", 8, 64, "L40S", 1, [4]int64{2242080, 0, 2242080, 2242080}),
		gpu("g6e.4xlarge", 16, 128, "L40S", 1, [4]int64{3004240, 0, 3004240, 3004240}),
		gpu("g6e.8xlarge", 32, 256, "L40S", 1, [4]int64{4528560, 0, 4528560, 4528560}),
		gpu("g6e.16xlarge", 64, 512, "L40S", 1, [4]int64{7577190, 0, 7577190, 7577190}),
		gpu("g6e.12xlarge", 48, 384, "L40S", 4, [4]int64{10492640, 0, 10492640, 10492640}),
		gpu("g6e.24xlarge", 96, 768, "L40S", 4, [4]int64{15065590, 0, 15065590, 15065590}),
		gpu("g6e.48xlarge", 192, 1536, "L40S", 8, [4]int64{30131180, 0, 30131180, 30131180}),
		gpu("g7e.2xlarge", 8, 64, "RTXPro6000", 1, [4]int64{3363120, 0, 3363120, 3363120}),
		gpu("g7e.4xlarge", 16, 128, "RTXPro6000", 1, [4]int64{3998160, 0, 3998160, 3998160}),
		gpu("g7e.8xlarge", 32, 256, "RTXPro6000", 1, [4]int64{5268240, 0, 5268240, 5268240}),
		gpu("g7e.12xlarge", 48, 512, "RTXPro6000", 2, [4]int64{8286080, 0, 8286080, 8286080}),
		gpu("g7e.24xlarge", 96, 1024, "RTXPro6000", 4, [4]int64{16572160, 0, 16572160, 16572160}),
		gpu("g7e.48xlarge", 192, 2048, "RTXPro6000", 8, [4]int64{33144320, 0, 33144320, 33144320}),
		gpu("p4d.24xlarge", 96, 1152, "A100-40", 8, [4]int64{21957640, 0, 21957642, 21957640}),
		gpu("p5.4xlarge", 16, 256, "H100", 1, [4]int64{6880000, 0, 6880000, 6880000}),
		gpu("p5.48xlarge", 192, 2048, "H100", 8, [4]int64{55040000, 68800000, 55040000, 55040000}),
	}
}
