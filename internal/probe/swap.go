package probe

import "github.com/MaterializeInc/self-managed-preflight/internal/stats"

type SwapResult struct {
	Method   string        `json:"method"`
	ReadIOPS float64       `json:"readIOPS"`
	IOPS     float64       `json:"iops"` // reads and writes together
	Latency  stats.Summary `json:"latency"`
	Threads  int           `json:"threads"` // at once while Latency was measured
	Seconds  float64       `json:"seconds"`
	Skipped  string        `json:"skipped,omitempty"`
	Error    string        `json:"error,omitempty"`
}
