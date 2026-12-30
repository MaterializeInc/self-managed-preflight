//go:build !linux

package probe

import (
	"context"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
)

// RunSwap only works on Linux, where the cluster's nodes run. This version lets
// the other commands, such as check-config, run on a laptop.
func RunSwap(_ context.Context, run config.SwapRun, _ string) SwapResult {
	return SwapResult{Method: run.Method, Error: "swap can only be measured on Linux"}
}
