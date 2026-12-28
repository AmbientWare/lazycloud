package cpu

import "testing"

func TestHostsNameOneProcessorOnlyWhenTheyOfferTheSameFeatures(t *testing.T) {
	t.Parallel()
	const milan = "processor\t: 0\nvendor_id\t: AuthenticAMD\ncpu family\t: 25\nmodel\t\t: 1\nmodel name\t: AMD EPYC 7R13 Processor\nflags\t\t: fpu sse hypervisor lahf_lm\n"
	for _, c := range []struct {
		name, cpuinfo string
		want          Processor
	}{
		{"a virtual machine", milan + "\nprocessor\t: 1\nvendor_id\t: AuthenticAMD\n", X86("AuthenticAMD", 25, 1, true)},
		{"another generation", "vendor_id : AuthenticAMD\ncpu family : 23\nmodel : 49\nflags : fpu hypervisor\n", X86("AuthenticAMD", 23, 49, true)},
		{"bare metal", "vendor_id : AuthenticAMD\ncpu family : 25\nmodel : 1\nflags : fpu svm\n", X86("AuthenticAMD", 25, 1, false)},
		{"an ARM machine", "processor\t: 0\nBogoMIPS\t: 2100.00\nCPU implementer\t: 0x41\nCPU architecture: 8\nCPU part\t: 0xd40\n", ARM(0x41, 0xd40)},
		{"one that names none", "processor\t: 0\n", ""},
	} {
		if got := ParseProcessor(c.cpuinfo); got != c.want {
			t.Errorf("%s is %q, want %q", c.name, got, c.want)
		}
	}
	if X86("AuthenticAMD", 25, 1, true) == X86("AuthenticAMD", 25, 1, false) {
		t.Error("bare metal and a virtual machine name the same processor")
	}
}
