package config

import (
	"sort"
	"strings"
)

// Better says which way a measured value improves.
type Better int

const (
	LowerIsBetter Better = iota
	HigherIsBetter
)

// Measures names the numbers behind each check that can warn about one. An
// accepted warning is tied to these, so that it does not also cover a much
// worse result later on.
var Measures = map[string]map[string]Better{
	"IN-1":  {"daysLeft": HigherIsBetter},
	"DB-1":  {"p50Ms": LowerIsBetter, "p99Ms": LowerIsBetter, "maxMs": LowerIsBetter, "seconds": HigherIsBetter},
	"DB-2":  {"commitsPerSecond": HigherIsBetter, "p50Ms": LowerIsBetter, "p99Ms": LowerIsBetter, "seconds": HigherIsBetter},
	"DB-3":  {"p50Ms": LowerIsBetter},
	"DB-6":  {"diskGiB": HigherIsBetter},
	"DB-7":  {"freeConnections": HigherIsBetter},
	"DB-14": {"retentionDays": HigherIsBetter},
	"OS-4":  {"p50Ms": LowerIsBetter, "p99Ms": LowerIsBetter, "seconds": HigherIsBetter},
	"OS-5":  {"MiBps": HigherIsBetter, "seconds": HigherIsBetter},
	"OS-6":  {"MiBps": HigherIsBetter, "seconds": HigherIsBetter},
	"OS-7":  {"errorPercent": LowerIsBetter, "seconds": HigherIsBetter},
	"OS-10": {"timesExpectedData": HigherIsBetter},
	"OS-12": {"p50Ms": LowerIsBetter},
	"K8-6":  {"daysLeft": HigherIsBetter},
	"K8-8":  {"differenceMs": LowerIsBetter},
	"ND-1":  {"GiBPerVCPU": HigherIsBetter},
	"ND-3":  {"timesPlan": HigherIsBetter},
	"ND-4":  {"nodes": HigherIsBetter},
	"ND-5":  {"stealPercent": LowerIsBetter},
	"SW-2":  {"timesMemory": HigherIsBetter},
	"SW-6":  {"IOPS": HigherIsBetter, "p99Ms": LowerIsBetter},
	"NW-3":  {"Gbps": HigherIsBetter},
	"NW-4":  {"p99Ms": LowerIsBetter},
	"NW-5":  {"daysLeft": HigherIsBetter},
}

func measureNames(id string) string {
	var l []string
	for k := range Measures[id] {
		l = append(l, k)
	}
	if len(l) == 0 {
		return "Leave limits out for this check"
	}
	sort.Strings(l)
	return "Use " + strings.Join(l, ", ")
}
