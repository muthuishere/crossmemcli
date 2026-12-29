// Package budget turns this machine's RAM into the memory crossmem may use.
//
// The rule: all crossmem processes together stay within a share of physical RAM,
// 5% on large machines and 10% on small ones. One
// heavy command runs at a time (see the gate in pkg/crossmem), so the plan
// below is for that single holder and leaves the other half of the budget for
// waiting processes and for memory the Go heap does not count.
package budget

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// All crossmem processes together may use a percent of physical RAM. The
// config can set it within MinPercent and MaxPercent; unset, it is
// smallMachinePercent up to 16 GB and largeMachinePercent above, because small
// machines need the larger share to read long transcript lines.
const (
	MinPercent = 1
	MaxPercent = 20

	smallMachinePercent = 10
	largeMachinePercent = 5
	// smallMachine is 16 GiB with headroom for systems that report a little
	// more than the nominal size.
	smallMachine = 17 << 30
)

// fallbackRAM is assumed when the machine's RAM cannot be read.
const fallbackRAM = 4 << 30

// Env lowers the budget, for example "200M". It can never raise it.
const Env = "CROSSMEM_MEMORY_BUDGET"

// Total is the number of bytes all crossmem processes may use together, at the
// given percent of RAM; zero or less means the default.
func Total(percent float64) int64 { return totalFor(machineRAM(), percent) }

// Default is the percent used on this machine when none is configured.
func Default() float64 { return defaultFor(machineRAM()) }

func machineRAM() uint64 {
	if ram := totalRAM(); ram > 0 {
		return ram
	}
	return fallbackRAM
}

func defaultFor(ram uint64) float64 {
	if ram <= smallMachine {
		return smallMachinePercent
	}
	return largeMachinePercent
}

func totalFor(ram uint64, percent float64) int64 {
	if !(percent > 0) {
		percent = defaultFor(ram)
	}
	percent = min(max(percent, MinPercent), MaxPercent)
	total := int64(float64(ram) / 100 * percent)
	if v, ok := parseBytes(os.Getenv(Env)); ok && v < total {
		total = v
	}
	return total
}

// Plan is how the one heavy command may spend the budget.
type Plan struct {
	// Heap is the soft Go heap limit.
	Heap int64
	// Workers caps the transcripts read at once.
	Workers int
	// InFlight caps the summed size of the transcripts being read at once.
	InFlight int64
	// MaxLine is the longest transcript line that is read; a longer one is
	// skipped and reported.
	MaxLine int
	// MaxTurn caps the text kept for one question/answer turn.
	MaxTurn int
}

// For returns the plan for a shared total.
func For(total int64) Plan { return planFor(total, runtime.GOMAXPROCS(0)) }

func planFor(total int64, procs int) Plan {
	heap := total / 2
	return Plan{
		Heap:     heap,
		Workers:  int(clamp(min(int64(procs), heap/(96<<20)), 1, 8)),
		InFlight: max(heap/4, 1<<20),
		MaxLine:  int(clamp(heap/24, 1<<20, 32<<20)),
		MaxTurn:  int(clamp(heap/16, 1<<20, 64<<20)),
	}
}

func clamp(v, lo, hi int64) int64 { return max(lo, min(v, hi)) }

func parseBytes(s string) (int64, bool) {
	s = strings.ToUpper(strings.TrimSpace(s))
	shift := 0
	switch {
	case strings.HasSuffix(s, "K"):
		shift = 10
	case strings.HasSuffix(s, "M"):
		shift = 20
	case strings.HasSuffix(s, "G"):
		shift = 30
	}
	if shift > 0 {
		s = s[:len(s)-1]
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 || n > 1<<50>>shift {
		return 0, false
	}
	return n << shift, true
}
