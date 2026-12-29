package probe

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/stats"
)

const (
	opPing = 'P' // each byte sent is answered with the server's clock
	opBulk = 'B' // bytes are counted and discarded until the sender stops
)

// Serve listens on every port Materialize uses between its pods, so that
// other nodes can test the way through.
func Serve(ctx context.Context, ports []int, logf func(string, ...any)) error {
	var ls []net.Listener
	for _, p := range ports {
		l, err := net.Listen("tcp", fmt.Sprintf(":%d", p))
		if err != nil {
			return err
		}
		ls = append(ls, l)
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go answer(c)
			}
		}()
	}
	logf("listening on %d ports", len(ls))
	<-ctx.Done()
	for _, l := range ls {
		l.Close()
	}
	return nil
}

func answer(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Minute))
	op := make([]byte, 1)
	if _, err := io.ReadFull(c, op); err != nil {
		return
	}
	switch op[0] {
	case opPing:
		out := make([]byte, 8)
		for {
			if _, err := io.ReadFull(c, op); err != nil {
				return
			}
			binary.BigEndian.PutUint64(out, uint64(time.Now().UnixNano()))
			if _, err := c.Write(out); err != nil {
				return
			}
		}
	case opBulk:
		n, _ := io.CopyBuffer(struct{ io.Writer }{io.Discard}, struct{ io.Reader }{c}, make([]byte, 1<<20))
		out := make([]byte, 8)
		binary.BigEndian.PutUint64(out, uint64(n))
		c.Write(out)
	}
}

type Peer struct {
	Node string `json:"node"`
	IP   string `json:"ip"`
}

type PeerResult struct {
	Node         string        `json:"node"`
	BlockedPorts []int         `json:"blockedPorts"`
	Error        string        `json:"error,omitempty"`
	RTT          stats.Summary `json:"rtt"`
	OffsetMs     float64       `json:"offsetMs"`
	OffsetErrMs  float64       `json:"offsetErrMs"`
	Gbps         float64       `json:"gbps"`
}

// RunPeers tests every port to every peer, then latency, clock difference
// and, for one peer, bandwidth.
func RunPeers(ctx context.Context, spec Spec, peers []Peer, bandwidthTo string) []PeerResult {
	var out []PeerResult
	for _, p := range peers {
		r := PeerResult{Node: p.Node, BlockedPorts: []int{}}
		open := 0
		var mu sync.Mutex
		var wg sync.WaitGroup
		for _, port := range spec.Ports {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := net.DialTimeout("tcp", net.JoinHostPort(p.IP, fmt.Sprint(port)), 5*time.Second)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					r.BlockedPorts = append(r.BlockedPorts, port)
					return
				}
				c.Close()
				open = port
			}()
		}
		wg.Wait()
		if open == 0 {
			r.Error = "no port could be reached"
			out = append(out, r)
			continue
		}
		addr := net.JoinHostPort(p.IP, fmt.Sprint(open))
		if err := r.ping(ctx, addr, spec.ClockCount); err != nil {
			r.Error = err.Error()
		}
		if p.Node == bandwidthTo {
			g, err := bandwidth(ctx, addr, time.Duration(spec.BandwidthS)*time.Second)
			if err != nil {
				r.Error = err.Error()
			}
			r.Gbps = g
		}
		out = append(out, r)
	}
	return out
}

func (r *PeerResult) ping(ctx context.Context, addr string, n int) error {
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(60 * time.Second))
	c.Write([]byte{opPing})
	h := &stats.Hist{}
	best := time.Duration(math.MaxInt64)
	buf := make([]byte, 8)
	for i := 0; i < max(n, 1000) && ctx.Err() == nil; i++ {
		t := time.Now()
		if _, err := c.Write([]byte{1}); err != nil {
			return err
		}
		if _, err := io.ReadFull(c, buf); err != nil {
			return err
		}
		rtt := time.Since(t)
		h.Add(rtt)
		if rtt < best {
			best = rtt
			theirs := time.Unix(0, int64(binary.BigEndian.Uint64(buf)))
			r.OffsetMs = float64(theirs.Sub(t.Add(rtt/2))) / 1e6
			r.OffsetErrMs = float64(rtt/2) / 1e6
		}
		time.Sleep(time.Millisecond)
	}
	r.RTT = h.Summary()
	return ctx.Err()
}

func bandwidth(ctx context.Context, addr string, d time.Duration) (float64, error) {
	const streams = 8
	var total atomic.Int64
	var wg sync.WaitGroup
	errs := make([]error, streams)
	buf := make([]byte, 1<<20)
	t0 := time.Now()
	for i := range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				errs[i] = err
				return
			}
			defer c.Close()
			c.SetDeadline(t0.Add(d + 30*time.Second))
			c.Write([]byte{opBulk})
			for time.Since(t0) < d && ctx.Err() == nil {
				if _, err := c.Write(buf); err != nil {
					errs[i] = err
					return
				}
			}
			c.(*net.TCPConn).CloseWrite()
			n := make([]byte, 8)
			if _, err := io.ReadFull(c, n); err != nil {
				errs[i] = err
				return
			}
			total.Add(int64(binary.BigEndian.Uint64(n)))
		}()
	}
	wg.Wait()
	return float64(total.Load()) * 8 / 1e9 / time.Since(t0).Seconds(), errors.Join(errs...)
}
