package billing

import (
	"fmt"
	"math/big"
	"time"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/cpu"
)

const (
	bytesPerGiB        = int64(1) << 30
	microsPerHour      = int64(3_600_000_000)
	millisPerCPU       = int64(1_000)
	microsecondsPerSec = int64(1_000_000)
)

// Shape is what the control plane placed, which is what prices: never what
// a host says it ran.
type Shape struct {
	Owner       BillingOwner
	Class       RateClass
	GPU         GPUType
	GPUCount    int
	CPUMillis   cpu.Millis
	MemoryBytes int64
}

// Charge is one interval's price, per component. Each component rounds to
// whole nanodollars on its own, half to even, so a component's total on the
// usage page is the sum of what the ledger holds.
type Charge struct {
	Version        string
	ContainerNanos int64
	CPUNanos       int64
	MemoryNanos    int64
	GPUNanos       int64
	// StoredBytes and AttachedBytes are what a storage source held over the
	// interval; StorageNanos and AttachedNanos are their price.
	StoredBytes   int64
	AttachedBytes int64
	StorageNanos  int64
	AttachedNanos int64
	// EgressBytes left for the internet; EgressNanos is their price.
	EgressBytes int64
	EgressNanos int64
	// Seats are the members an account held past the number its plan
	// includes; SeatNanos is their price.
	Seats     int
	SeatNanos int64
}

func (c Charge) Total() int64 {
	return c.ContainerNanos + c.CPUNanos + c.MemoryNanos + c.GPUNanos + c.StorageNanos + c.AttachedNanos + c.EgressNanos + c.SeatNanos
}

// price is the cost of holding shape for d under card. The arithmetic is
// exact: an hourly rate times the resource times microseconds, divided once.
func (c RateCard) price(shape Shape, d time.Duration) (Charge, error) {
	gpu := shape.GPU
	switch {
	case shape.GPUCount == 0:
		gpu = noGPU
	case gpu == noGPU:
		return Charge{}, fmt.Errorf("a container holds %d GPUs of no recorded model", shape.GPUCount)
	}
	rate, err := c.computeRate(shape.Owner, shape.Class, gpu)
	if err != nil {
		return Charge{}, err
	}
	micros := d.Microseconds()
	return Charge{
		Version:        c.Version,
		ContainerNanos: cost(rate.ContainerHour, 1, 1, micros),
		CPUNanos:       cost(rate.CPUHour, int64(shape.CPUMillis), millisPerCPU, micros),
		MemoryNanos:    cost(rate.MemoryGiBHour, shape.MemoryBytes, bytesPerGiB, micros),
		GPUNanos:       cost(rate.GPUCardHour, int64(shape.GPUCount), 1, micros),
	}, nil
}

const databaseMonth = 730 * time.Hour

type DatabaseSize struct {
	Name        string
	CPUMillis   cpu.Millis
	MemoryBytes int64
}

const DefaultDatabaseSize = "small"

func DatabaseSizes() []DatabaseSize {
	return []DatabaseSize{
		{Name: "nano", CPUMillis: 125, MemoryBytes: bytesPerGiB / 2},
		{Name: "xsmall", CPUMillis: 250, MemoryBytes: 2 * bytesPerGiB},
		{Name: "small", CPUMillis: 500, MemoryBytes: 4 * bytesPerGiB},
		{Name: "medium", CPUMillis: 1000, MemoryBytes: 8 * bytesPerGiB},
		{Name: "large", CPUMillis: 2000, MemoryBytes: 16 * bytesPerGiB},
		{Name: "xlarge", CPUMillis: 4000, MemoryBytes: 32 * bytesPerGiB},
	}
}

func DatabaseSizeNamed(name string) (DatabaseSize, bool) {
	for _, s := range DatabaseSizes() {
		if s.Name == name {
			return s, true
		}
	}
	return DatabaseSize{}, false
}

func DatabaseSizePrices(t time.Time, owner BillingOwner) ([]apitypes.DatabaseSize, error) {
	card, err := newRates().cardAt(t)
	if err != nil {
		return nil, apitypes.Invalid("%s", err)
	}
	return card.databaseSizes(owner)
}

func (c RateCard) databaseSizes(owner BillingOwner) ([]apitypes.DatabaseSize, error) {
	out := []apitypes.DatabaseSize{}
	if _, priced := c.classSince[DatabaseClass(false)]; !priced {
		return out, nil
	}
	for _, size := range DatabaseSizes() {
		month := func(standby bool) (int64, error) {
			charge, err := c.price(Shape{Owner: owner, Class: DatabaseClass(standby), CPUMillis: size.CPUMillis, MemoryBytes: size.MemoryBytes}, databaseMonth)
			return charge.Total(), err
		}
		primary, err := month(false)
		if err != nil {
			return nil, err
		}
		standby, err := month(true)
		if err != nil {
			return nil, err
		}
		out = append(out, apitypes.DatabaseSize{
			Name: size.Name, CpuMillis: int(size.CPUMillis), MemoryBytes: size.MemoryBytes,
			MonthlyNanos: primary, HighAvailabilityMonthlyNanos: primary + standby,
		})
	}
	return out, nil
}

// storageCost is bytes held for d at a GiB-month rate, a month being the
// published 30 days.
func storageCost(gibMonth, bytes int64, d time.Duration) int64 {
	return costOver(gibMonth, bytes, bytesPerGiB, d.Microseconds(), billingMonthSeconds*microsecondsPerSec)
}

func seatCost(seatMonth int64, seats int, d time.Duration) int64 {
	return costOver(seatMonth, int64(seats), 1, d.Microseconds(), billingMonthSeconds*microsecondsPerSec)
}

// cost is hourly × units/perUnit × micros/microsPerHour, rounded half to
// even.
func cost(hourly, units, perUnit, micros int64) int64 {
	return costOver(hourly, units, perUnit, micros, microsPerHour)
}

// costOver is rate × units/perUnit × micros/periodMicros, exactly, rounded
// half to even.
func costOver(rate, units, perUnit, micros, periodMicros int64) int64 {
	if rate == 0 || units == 0 || micros == 0 {
		return 0
	}
	num := new(big.Int).Mul(big.NewInt(rate), big.NewInt(units))
	num.Mul(num, big.NewInt(micros))
	den := new(big.Int).Mul(big.NewInt(perUnit), big.NewInt(periodMicros))
	q, r := new(big.Int).QuoRem(num, den, new(big.Int))
	switch new(big.Int).Lsh(r, 1).Cmp(den) {
	case 1:
		q.Add(q, big.NewInt(1))
	case 0:
		if q.Bit(0) == 1 {
			q.Add(q, big.NewInt(1))
		}
	}
	return q.Int64()
}
