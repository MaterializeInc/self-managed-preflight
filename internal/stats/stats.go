// Package stats records latencies in a fixed-size histogram.
package stats

import (
	"math"
	"sync"
	"time"
)

const (
	growth  = 1.02 // buckets are 2% wide, so a percentile is at most 2% high
	buckets = 1100 // covers 1 microsecond to about 40 minutes
)

var logGrowth = math.Log(growth)

type Hist struct {
	mu     sync.Mutex
	counts [buckets]uint32
	n      uint64
	max    time.Duration
}

func (h *Hist) Add(d time.Duration) {
	us := float64(d) / float64(time.Microsecond)
	i := 0
	if us > 1 {
		i = min(int(math.Ceil(math.Log(us)/logGrowth)), buckets-1)
	}
	h.mu.Lock()
	h.counts[i]++
	h.n++
	if d > h.max {
		h.max = d
	}
	h.mu.Unlock()
}

func (h *Hist) Count() uint64 { h.mu.Lock(); defer h.mu.Unlock(); return h.n }

// Quantile returns the upper edge of the bucket holding quantile q, in ms.
func (h *Hist) Quantile(q float64) float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.n == 0 {
		return 0
	}
	want := uint64(math.Ceil(q * float64(h.n)))
	want = max(want, 1)
	var seen uint64
	for i, c := range h.counts {
		seen += uint64(c)
		if seen >= want {
			return min(math.Pow(growth, float64(i))/1000, ms(h.max))
		}
	}
	return ms(h.max)
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

type Summary struct {
	Count uint64  `json:"count"`
	P50   float64 `json:"p50Ms"`
	P99   float64 `json:"p99Ms"`
	Max   float64 `json:"maxMs"`
}

func (h *Hist) Summary() Summary {
	s := Summary{Count: h.Count(), P50: h.Quantile(.5), P99: h.Quantile(.99)}
	h.mu.Lock()
	s.Max = ms(h.max)
	h.mu.Unlock()
	return s
}
