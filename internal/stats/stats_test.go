package stats

import (
	"testing"
	"time"
)

func TestQuantiles(t *testing.T) {
	h := &Hist{}
	for i := 1; i <= 1000; i++ {
		h.Add(time.Duration(i) * time.Millisecond)
	}
	s := h.Summary()
	if s.P50 < 500 || s.P50 > 511 || s.P99 < 990 || s.P99 > 1000 || s.Max != 1000 {
		t.Errorf("%+v", s)
	}
}
