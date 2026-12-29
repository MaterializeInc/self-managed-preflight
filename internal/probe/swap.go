package probe

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/stats"
	"golang.org/x/sys/unix"
)

type SwapResult struct {
	Method   string        `json:"method"`
	ReadIOPS float64       `json:"readIOPS"`
	IOPS     float64       `json:"iops"` // reads and writes together
	Latency  stats.Summary `json:"latency"`
	Seconds  float64       `json:"seconds"`
	Skipped  string        `json:"skipped,omitempty"`
	Error    string        `json:"error,omitempty"`
}

const page = 4096

// RunSwap measures the swap disk. The auto method never opens the disk: it
// has the kernel move this pod's own memory out to swap and back, which is
// what Materialize will depend on.
func RunSwap(ctx context.Context, run config.SwapRun, dir string) SwapResult {
	r := SwapResult{Method: run.Method}
	var err error
	if run.Method == "path" {
		err = r.scratchFile(ctx, run, dir)
	} else {
		err = r.swapMemory(ctx, run, "/sys/fs/cgroup/memory.swap.max")
	}
	if err != nil {
		r.Error = err.Error()
	}
	return r
}

func swapActivity() (in, out uint64, err error) {
	b, err := os.ReadFile("/proc/vmstat")
	if err != nil {
		return 0, 0, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		k, v, _ := strings.Cut(l, " ")
		switch k {
		case "pswpin":
			in, _ = strconv.ParseUint(v, 10, 64)
		case "pswpout":
			out, _ = strconv.ParseUint(v, 10, 64)
		}
	}
	return in, out, nil
}

func (r *SwapResult) swapMemory(ctx context.Context, run config.SwapRun, limitFile string) error {
	size := int64(run.SizeMiB) * mib
	switch lim := readText(limitFile); lim {
	case "0":
		r.Skipped = "this pod is not allowed to use swap"
		return nil
	case "":
		r.Skipped = "the pod's swap limit could not be read"
		return nil
	case "max":
	default:
		n, err := strconv.ParseInt(lim, 10, 64)
		if err != nil {
			return err
		}
		size = min(size, n*3/4)
	}
	size = size / (4 * mib) * (4 * mib)
	if size < 64*mib {
		r.Skipped = "the pod may use too little swap for a meaningful test"
		return nil
	}
	// A page fault blocks its thread without telling the Go scheduler.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(run.Concurrency + 4))
	mem, err := unix.Mmap(-1, 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return err
	}
	defer unix.Munmap(mem)
	unix.Madvise(mem, unix.MADV_NOHUGEPAGE)
	unix.Madvise(mem, unix.MADV_RANDOM)
	const chunk = mib
	n := int(size / chunk)
	_, outBefore, err := swapActivity()
	if err != nil {
		return err
	}
	for i := range n { // random contents, so compression cannot help
		b := mem[i*chunk : (i+1)*chunk]
		rand.Read(b)
		if err := pageOut(b); err != nil {
			return fmt.Errorf("asking the kernel to swap memory out: %w", err)
		}
	}
	if _, out, _ := swapActivity(); out-outBefore < uint64(size/page/2) {
		r.Skipped = "the kernel did not move the test memory to swap"
		return nil
	}
	h := &stats.Hist{}
	var pages atomic.Uint64
	var firstErr atomic.Value
	free := make(chan int, n)
	for _, i := range mrand.Perm(n) {
		free <- i
	}
	in0, out0, _ := swapActivity()
	t0 := time.Now()
	d := time.Duration(run.DurationSeconds) * time.Second
	var wg sync.WaitGroup
	for range run.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			order := make([]int, chunk/page)
			for ctx.Err() == nil && time.Since(t0) < d {
				var i int
				select {
				case i = <-free:
				default:
					time.Sleep(time.Millisecond)
					continue
				}
				b := mem[i*chunk : (i+1)*chunk]
				for j := range order {
					order[j] = j
				}
				mrand.Shuffle(len(order), func(a, z int) { order[a], order[z] = order[z], order[a] })
				for _, j := range order {
					if time.Since(t0) >= d {
						break
					}
					p := (*uint64)(unsafe.Pointer(&b[j*page]))
					t := time.Now()
					*p++ // reads the page back in and makes it need writing again
					h.Add(time.Since(t))
					pages.Add(1)
				}
				if err := pageOut(b); err != nil {
					firstErr.Store(err)
				}
				free <- i
			}
		}()
	}
	wg.Wait()
	secs := time.Since(t0).Seconds()
	in1, out1, _ := swapActivity()
	r.Method, r.Seconds, r.Latency = "swap", secs, h.Summary()
	// Our own pages are a floor and the kernel's counter covers the whole
	// machine, so take the smaller figure for each direction.
	mine := float64(pages.Load())
	r.ReadIOPS = min(mine, float64(in1-in0)) / secs
	r.IOPS = r.ReadIOPS + min(mine, float64(out1-out0))/secs
	if e, ok := firstErr.Load().(error); ok {
		return e
	}
	return ctx.Err()
}

func pageOut(b []byte) error {
	for try := 0; ; try++ {
		err := unix.Madvise(b, unix.MADV_PAGEOUT)
		if err != unix.EAGAIN && err != unix.EINTR || try > 100 {
			return err
		}
	}
}

// scratchFile runs 4 KiB direct reads and writes against its own new file.
func (r *SwapResult) scratchFile(ctx context.Context, run config.SwapRun, dir string) error {
	f, err := os.CreateTemp(dir, ScratchPrefix+"*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	size := int64(run.SizeMiB) * mib
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		f.Close()
		return err
	}
	if int64(st.Bavail)*st.Bsize < 2*size {
		f.Close()
		return fmt.Errorf("not enough free space in %s for a %d MiB scratch file", filepath.Clean(dir), run.SizeMiB)
	}
	buf := make([]byte, 4*mib)
	for off := int64(0); off < size; off += int64(len(buf)) {
		rand.Read(buf)
		if _, err := f.WriteAt(buf, off); err != nil {
			f.Close()
			return err
		}
	}
	err = errors.Join(f.Sync(), f.Close())
	if err != nil {
		return err
	}
	fd, err := unix.Open(name, unix.O_RDWR|unix.O_DIRECT, 0)
	if err != nil {
		return fmt.Errorf("the scratch file cannot be opened for direct access: %w", err)
	}
	defer unix.Close(fd)
	h := &stats.Hist{}
	var ops, reads atomic.Uint64
	var firstErr atomic.Value
	t0 := time.Now()
	d := time.Duration(run.DurationSeconds) * time.Second
	var wg sync.WaitGroup
	for w := range run.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw := make([]byte, 2*page)
			a := page - int(uintptr(unsafe.Pointer(&raw[0]))%page)
			b := raw[a : a+page]
			rand.Read(b)
			for i := w; ctx.Err() == nil && time.Since(t0) < d; i++ {
				off := mrand.Int64N(size/page) * page
				t := time.Now()
				var err error
				if i%2 == 0 {
					_, err = unix.Pread(fd, b, off)
					reads.Add(1)
				} else {
					_, err = unix.Pwrite(fd, b, off)
				}
				if err != nil {
					firstErr.Store(err)
					return
				}
				h.Add(time.Since(t))
				ops.Add(1)
			}
		}()
	}
	wg.Wait()
	r.Seconds, r.Latency = time.Since(t0).Seconds(), h.Summary()
	r.IOPS, r.ReadIOPS = float64(ops.Load())/r.Seconds, float64(reads.Load())/r.Seconds
	if e, ok := firstErr.Load().(error); ok {
		return e
	}
	return ctx.Err()
}
