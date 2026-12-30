package probe

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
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
	Threads  int           `json:"threads"` // at once while Latency was measured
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
		err = r.swapMemory(ctx, run, "/sys/fs/cgroup")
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

// swapMemory uses more memory than the pod's limit allows, so that the kernel
// has to keep part of it in swap, and touches it at random. Only touches that
// really waited for the disk are counted: a page that was written out can
// still sit in memory, and reading that one back costs nothing.
func (r *SwapResult) swapMemory(ctx context.Context, run config.SwapRun, cgroup string) error {
	limit := func(name string) (int64, bool) {
		switch v := readText(filepath.Join(cgroup, name)); v {
		case "":
			return 0, false
		case "max":
			return math.MaxInt64, true
		default:
			n, err := strconv.ParseInt(v, 10, 64)
			return n, err == nil
		}
	}
	swapMax, ok := limit("memory.swap.max")
	if !ok {
		r.Skipped = "the pod's swap limit could not be read"
		return nil
	}
	if swapMax == 0 {
		r.Skipped = "this pod is not allowed to use swap"
		return nil
	}
	memMax, ok := limit("memory.max")
	if !ok || memMax > 4<<30 {
		r.Skipped = "the pod has no suitable memory limit, so it would not swap"
		return nil
	}
	var mi unix.Sysinfo_t
	if err := unix.Sysinfo(&mi); err != nil {
		return err
	}
	out := min(int64(run.SizeMiB)*mib, swapMax/4*3, int64(mi.Freeswap)*int64(mi.Unit)/2)
	if out < 64*mib {
		r.Skipped = "the pod may use too little swap for a meaningful test"
		return nil
	}
	const chunk = mib
	n := int((memMax + out) / chunk)
	// A page fault blocks its thread without telling the Go scheduler.
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(run.Concurrency + 4))
	mem, err := unix.Mmap(-1, 0, n*chunk, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return err
	}
	defer unix.Munmap(mem)
	unix.Madvise(mem, unix.MADV_NOHUGEPAGE)
	unix.Madvise(mem, unix.MADV_RANDOM)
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
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if _, o, _ := swapActivity(); o-outBefore < uint64(out/page/2) {
		r.Skipped = "the kernel did not move the test memory to swap"
		return nil
	}
	free := make(chan int, n)
	for _, i := range mrand.Perm(n) {
		free <- i
	}
	r.Method = "swap"
	if err := r.twice(run, func(threads int, d time.Duration, h *stats.Hist) (reads, all float64, err error) {
		return swapLoad(ctx, mem, free, threads, d, h)
	}); err != nil {
		return err
	}
	if r.ReadIOPS*r.Seconds/2 < 1000 || r.Latency.Count == 0 {
		r.Skipped = "too few of the test's reads had to wait for the swap disk"
	}
	return nil
}

// twice measures speed with many threads at once, to find what the disk can
// do, and then waiting time with one thread for each CPU, which is about as
// many as can wait for memory in a Materialize process. With many more, each
// thread mostly waits for the others, and even a fast disk looks slow.
func (r *SwapResult) twice(run config.SwapRun, load func(int, time.Duration, *stats.Hist) (reads, all float64, err error)) error {
	d := time.Duration(run.DurationSeconds) * time.Second / 2
	t0 := time.Now()
	var err error
	if r.ReadIOPS, r.IOPS, err = load(run.Concurrency, d, &stats.Hist{}); err != nil {
		return err
	}
	h := &stats.Hist{}
	r.Threads = min(run.Concurrency, runtime.NumCPU())
	_, _, err = load(r.Threads, d, h)
	r.Seconds, r.Latency = time.Since(t0).Seconds(), h.Summary()
	return err
}

// spread keeps the pages touched in one visit further apart than the kernel
// reads ahead (8 pages by default). Nobody waits for a page that was read
// ahead, so it would go uncounted while still keeping the disk busy.
const spread = 16

func swapLoad(ctx context.Context, mem []byte, free chan int, threads int, d time.Duration, h *stats.Hist) (reads, all float64, err error) {
	const chunk = mib
	var waits, changed atomic.Uint64
	var firstErr atomic.Value
	in0, out0, err := swapActivity()
	if err != nil {
		return 0, 0, err
	}
	t0 := time.Now()
	var wg sync.WaitGroup
	for range threads {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			faults := func() int64 {
				var u unix.Rusage
				unix.Getrusage(unix.RUSAGE_THREAD, &u)
				return u.Majflt
			}
			for ctx.Err() == nil && time.Since(t0) < d {
				var i int
				select {
				case i = <-free:
				default:
					time.Sleep(time.Millisecond)
					continue
				}
				b := mem[i*chunk : (i+1)*chunk]
				first := mrand.IntN(spread)
				before := faults()
				for _, j := range mrand.Perm(chunk / page / spread) {
					if time.Since(t0) >= d {
						break
					}
					p := (*uint64)(unsafe.Pointer(&b[(first+j*spread)*page]))
					t := time.Now()
					*p++ // reads the page back in and makes it need writing again
					took := time.Since(t)
					changed.Add(1)
					if now := faults(); now != before {
						before = now
						h.Add(took)
						waits.Add(1)
					}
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
	// The kernel's counters cover the whole machine and our own counts are only
	// ours, so take the smaller figure for each direction. Every page we change
	// has to be written, also the few that were still in memory and so did not
	// have to be read first.
	reads = min(float64(waits.Load()), float64(in1-in0)) / secs
	all = reads + min(float64(changed.Load()), float64(out1-out0))/secs
	if e, ok := firstErr.Load().(error); ok {
		return reads, all, e
	}
	return reads, all, ctx.Err()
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
	return r.twice(run, func(threads int, d time.Duration, h *stats.Hist) (float64, float64, error) {
		return fileLoad(ctx, fd, size, threads, d, h)
	})
}

func fileLoad(ctx context.Context, fd int, size int64, threads int, d time.Duration, h *stats.Hist) (reads, all float64, err error) {
	var nAll, nReads atomic.Uint64
	var firstErr atomic.Value
	t0 := time.Now()
	var wg sync.WaitGroup
	for w := range threads {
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
					nReads.Add(1)
				} else {
					_, err = unix.Pwrite(fd, b, off)
				}
				if err != nil {
					firstErr.Store(err)
					return
				}
				h.Add(time.Since(t))
				nAll.Add(1)
			}
		}()
	}
	wg.Wait()
	secs := time.Since(t0).Seconds()
	reads, all = float64(nReads.Load())/secs, float64(nAll.Load())/secs
	if e, ok := firstErr.Load().(error); ok {
		return reads, all, e
	}
	return reads, all, ctx.Err()
}
