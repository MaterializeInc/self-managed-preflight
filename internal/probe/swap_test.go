package probe

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
)

func swapWith(t *testing.T, swapMax, memMax string) SwapResult {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte(swapMax), 0o600)
	os.WriteFile(filepath.Join(dir, "memory.max"), []byte(memMax), 0o600)
	var r SwapResult
	if err := r.swapMemory(context.Background(), config.SwapRun{SizeMiB: 1024, DurationSeconds: 5, Concurrency: 64}, dir); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestSwapIsSkippedNotGuessed(t *testing.T) {
	for _, c := range [][2]string{{"0", "671088640"}, {"", "671088640"}, {"1048576", "671088640"}, {"max", "max"}, {"max", ""}} {
		if r := swapWith(t, c[0], c[1]); r.Skipped == "" {
			t.Errorf("limits %q: want skipped, got %+v", c, r)
		}
	}
}

// Needs a real memory limit and swap. To run it:
//
//	CGO_ENABLED=0 go test -c -o /tmp/probe.test ./internal/probe
//	docker run --rm --memory 640m --memory-swap 1664m -e SWAP_TEST=1 \
//	  -v /tmp/probe.test:/t alpine /t -test.v -test.run SwapForReal
func TestSwapForReal(t *testing.T) {
	if os.Getenv("SWAP_TEST") == "" {
		t.Skip("set SWAP_TEST=1 inside a container with a 640 MiB limit and swap")
	}
	r := swapWith(t, "1073741824", "671088640")
	t.Logf("%+v", r)
	if r.Skipped != "" || r.ReadIOPS <= 0 {
		t.Error("nothing measured")
	}
}

func TestScratchFile(t *testing.T) {
	var r SwapResult
	if err := r.scratchFile(context.Background(), config.SwapRun{SizeMiB: 256, DurationSeconds: 2, Concurrency: 64}, t.TempDir()); err != nil {
		t.Skip("this file system cannot do direct access: ", err)
	}
	t.Logf("%+v", r)
	if r.IOPS <= 0 {
		t.Error("nothing measured")
	}
}
