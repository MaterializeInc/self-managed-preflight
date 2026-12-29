package probe

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestParseS3URL(t *testing.T) {
	o, err := ParseS3URL("s3://ke%2By:s%2Fecret@bucket/some/path?endpoint=https%3A%2F%2Fs3.example.com%3A9000&region=dc1")
	if err != nil || o.AccessKey != "ke+y" || o.SecretKey != "s/ecret" || o.Prefix != "some/path" || o.Endpoint != "https://s3.example.com:9000" {
		t.Fatalf("%+v %v", o, err)
	}
	if o.key("a") != "some/path/a" {
		t.Error(o.key("a"))
	}
	for _, bad := range []string{"", "http://x", "s3://bucket", "s3://k:hunter2@b?region=x", "s3://k:hunter2@b?endpoint=nohost&region=x", "s3://k:hun%zzter2@b"} {
		if _, err := ParseS3URL(bad); err == nil {
			t.Errorf("accepted %q", bad)
		} else if strings.Contains(err.Error(), "hun") {
			t.Errorf("error shows the secret: %v", err)
		}
	}
}

func TestSensitiveCoversBrokenURLs(t *testing.T) {
	s := &Secrets{MetadataURL: "postgres://user:p%zz@ss@host/db"}
	if !strings.Contains(strings.Join(s.Sensitive(), "|")+"|", "|p%zz@ss|") {
		t.Errorf("%q", s.Sensitive())
	}
}

func TestSimplifyLifecycle(t *testing.T) {
	r := simplify(types.LifecycleRule{Expiration: &types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)}, NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(21)}})
	if r.ExpiresCurrent || r.NoncurrentDays != 21 {
		t.Errorf("removing leftover delete markers does not expire data: %+v", r)
	}
	if !simplify(types.LifecycleRule{Expiration: &types.LifecycleExpiration{Days: aws.Int32(30)}}).ExpiresCurrent {
		t.Error("missed a rule that deletes data")
	}
}

func TestDiskKind(t *testing.T) {
	root := t.TempDir()
	mk := func(real string, files map[string]string) {
		dir := filepath.Join(root, "devices", real)
		os.MkdirAll(filepath.Join(root, "class/block"), 0o755)
		os.MkdirAll(dir, 0o755)
		for f, v := range files {
			os.MkdirAll(filepath.Dir(filepath.Join(dir, f)), 0o755)
			os.WriteFile(filepath.Join(dir, f), []byte(v), 0o644)
		}
		os.Symlink(dir, filepath.Join(root, "class/block", filepath.Base(real)))
	}
	mk("pci0/nvme0n1", map[string]string{"device/transport": "pcie\n", "device/model": "Fast 990"})
	mk("pci0/nvme0n1/nvme0n1p2", map[string]string{"partition": "2"})
	mk("fab/nvme1n1", map[string]string{"device/transport": "tcp"})
	mk("pci0/nvme2n1", map[string]string{"device/transport": "pcie", "device/model": "Amazon Elastic Block Store"})
	mk("host1/session3/sda", map[string]string{"device/model": "LUN", "queue/rotational": "0"})
	mk("ata1/sdb", map[string]string{"device/model": "SomeSSD", "queue/rotational": "0"})
	mk("ata2/sdc", map[string]string{"device/model": "Old", "queue/rotational": "1"})
	mk("scsi/sdd", map[string]string{"device/vendor": "VMware", "device/model": "Virtual disk", "queue/rotational": "0"})
	mk("virt/vda", map[string]string{"queue/rotational": "1"})
	mk("virt/zram0", nil)
	mk("virt/dm-0", map[string]string{"slaves/nvme0n1p2/x": "", "slaves/sdc/x": ""})
	mk("virt/dm-1", map[string]string{"slaves/nvme0n1p2/x": ""})
	for dev, want := range map[string]string{"nvme0n1": "nvme", "nvme0n1p2": "nvme", "nvme1n1": "network", "nvme2n1": "network", "sda": "network",
		"sdb": "ssd", "sdc": "hdd", "sdd": "unknown", "vda": "unknown", "zram0": "zram", "dm-0": "hdd", "dm-1": "nvme", "gone": "unknown"} {
		if k, why := diskKind(root, dev, 0); k != want || why == "" {
			t.Errorf("%s: got %s (%s), want %s", dev, k, why, want)
		}
	}
}

func TestPeersOnLoopback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go Serve(ctx, []int{39101, 39102}, t.Logf)
	time.Sleep(100 * time.Millisecond)
	r := RunPeers(ctx, Spec{Ports: []int{39101, 39102, 39103}, ClockCount: 10, BandwidthS: 1}, []Peer{{"n", "127.0.0.1"}}, "n")[0]
	if r.Error != "" || len(r.BlockedPorts) != 1 || r.BlockedPorts[0] != 39103 || r.Gbps < 1 || r.RTT.Count == 0 || r.OffsetMs > 5 || r.OffsetMs < -5 {
		t.Errorf("%+v", r)
	}
}

func TestScratchFileIsRemoved(t *testing.T) {
	dir := t.TempDir()
	r := RunSwap(context.Background(), config.SwapRun{Method: "path", SizeMiB: 64, DurationSeconds: 1, Concurrency: 8}, dir)
	if r.Error != "" {
		t.Skip("no direct I/O here: ", r.Error)
	}
	left, _ := os.ReadDir(dir)
	if r.IOPS == 0 || len(left) != 0 {
		t.Errorf("%+v, %d files left", r, len(left))
	}
}
