package cpu

import (
	"fmt"
	"strconv"
	"strings"
)

// Processor names a generation of processor as a host sees it: its maker,
// family and model, and whether the host is bare metal, since a hypervisor
// hides features the metal has and adds one of its own. Two hosts of one
// Processor are taken to offer containers the same features, which is what
// a memory snapshot needs from the host that restores it.
type Processor string

func X86(vendor string, family, model uint64, virtual bool) Processor {
	p := fmt.Sprintf("%s-%d-%d", vendor, family, model)
	if !virtual {
		p += "-metal"
	}
	return Processor(p)
}

func ARM(implementer, part uint64) Processor {
	return Processor(fmt.Sprintf("ARM-%#x-%#x", implementer, part))
}

func ParseProcessor(cpuinfo string) Processor {
	first, _, _ := strings.Cut(strings.TrimSpace(cpuinfo), "\n\n")
	fields := map[string]string{}
	for line := range strings.Lines(first) {
		if key, value, ok := strings.Cut(line, ":"); ok {
			fields[strings.TrimSpace(key)] = strings.TrimSpace(value)
		}
	}
	number := func(key string) (uint64, bool) {
		n, err := strconv.ParseUint(fields[key], 0, 32)
		return n, err == nil
	}
	family, hasFamily := number("cpu family")
	model, hasModel := number("model")
	if vendor := fields["vendor_id"]; vendor != "" && hasFamily && hasModel {
		return X86(vendor, family, model, strings.Contains(" "+fields["flags"]+" ", " hypervisor "))
	}
	implementer, hasImplementer := number("CPU implementer")
	part, hasPart := number("CPU part")
	if hasImplementer && hasPart {
		return ARM(implementer, part)
	}
	return ""
}
