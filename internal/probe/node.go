package probe

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type SwapDevice struct {
	Name    string `json:"name"`
	SizeKiB int64  `json:"sizeKiB"`
	Kind    string `json:"kind"` // nvme, ssd, network, hdd, zram or unknown
	Why     string `json:"why"`
}

type NodeFacts struct {
	DB           Reach             `json:"db"`
	DBMode       string            `json:"dbMode"`
	S3           Reach             `json:"s3"`
	Endpoints    []Reach           `json:"endpoints"`
	Hostnames    []Reach           `json:"hostnames"`
	MemTotalKiB  int64             `json:"memTotalKiB"`
	Swap         []SwapDevice      `json:"swap"`
	SwapRead     bool              `json:"swapRead"`
	CgroupV2     bool              `json:"cgroupV2"`
	SwapMax      string            `json:"swapMax"` // memory.swap.max of this pod
	Virtual      bool              `json:"virtual"`
	Machine      string            `json:"machine"`
	StealPercent float64           `json:"stealPercent"`
	StealRead    bool              `json:"stealRead"`
	Sysctls      map[string]string `json:"sysctls"`
}

func readText(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// RunNode looks at the node it runs on. It needs no privileges: everything
// comes from /proc, /sys and outgoing connections.
func RunNode(ctx context.Context, s *Secrets, spec Spec) NodeFacts {
	f := NodeFacts{Sysctls: map[string]string{}}
	if s.MetadataURL != "" {
		f.DB, f.DBMode = ReachDB(ctx, s)
	}
	if s.ObjectStoreURL != "" {
		f.S3 = ReachS3(ctx, s)
	}
	for _, e := range spec.Endpoints {
		r := Reach{Host: e.Host, Port: fmt.Sprint(e.Port)}
		if c, stage, err := dial(r.Host, r.Port); err != nil {
			r.fail(stage, err)
		} else {
			c.Close()
			r.OK = true
		}
		f.Endpoints = append(f.Endpoints, r)
	}
	for _, h := range spec.Hostnames {
		r := Reach{Host: h, OK: true}
		if _, err := net.LookupHost(h); err != nil {
			r.fail("dns", err)
		}
		f.Hostnames = append(f.Hostnames, r)
	}
	for _, l := range strings.Split(readText("/proc/meminfo"), "\n") {
		if strings.HasPrefix(l, "MemTotal:") {
			fmt.Sscanf(strings.TrimPrefix(l, "MemTotal:"), "%d", &f.MemTotalKiB)
		}
	}
	f.Swap, f.SwapRead = swaps("/proc/swaps", "/sys")
	if _, err := os.Stat("/sys/fs/cgroup/cgroup.controllers"); err == nil {
		f.CgroupV2 = true
		f.SwapMax = readText("/sys/fs/cgroup/memory.swap.max")
	}
	for _, k := range spec.Sysctls {
		f.Sysctls[k] = readText("/proc/sys/" + strings.ReplaceAll(k, ".", "/"))
	}
	f.Machine = strings.TrimSpace(readText("/sys/class/dmi/id/sys_vendor") + " " + readText("/sys/class/dmi/id/product_name"))
	f.Virtual = cpuHypervisor() || looksVirtual(f.Machine)
	if a, ok := cpuTimes(); ok {
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(spec.StealS) * time.Second):
		}
		if b, ok := cpuTimes(); ok && b[0] > a[0] {
			f.StealRead = true
			f.StealPercent = 100 * float64(b[1]-a[1]) / float64(b[0]-a[0])
		}
	}
	return f
}

func looksVirtual(m string) bool {
	m = strings.ToLower(m)
	for _, v := range []string{"vmware", "qemu", "kvm", "virtual", "xen", "openstack", "nutanix", "amazon ec2", "google compute", "bochs"} {
		if strings.Contains(m, v) && !strings.Contains(m, "metal") {
			return true
		}
	}
	return false
}

func cpuHypervisor() bool {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "flags") {
			return strings.Contains(sc.Text()+" ", " hypervisor ")
		}
	}
	return false
}

// cpuTimes returns total and stolen ticks for the whole machine.
func cpuTimes() (v [2]uint64, ok bool) {
	line, _, _ := strings.Cut(readText("/proc/stat"), "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return v, false
	}
	for i, s := range f[1:9] { // guest time is already part of user time
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return v, false
		}
		v[0] += n
		if i == 7 {
			v[1] = n
		}
	}
	return v, true
}

func swaps(proc, sys string) ([]SwapDevice, bool) {
	b, err := os.ReadFile(proc)
	if err != nil {
		return nil, false
	}
	out := []SwapDevice{}
	for i, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(l)
		if i == 0 || len(f) < 3 {
			continue
		}
		d := SwapDevice{Name: f[0]}
		d.SizeKiB, _ = strconv.ParseInt(f[2], 10, 64)
		if f[1] == "file" {
			d.Kind, d.Why = "unknown", "swap is a file, so the disk underneath cannot be identified from a pod"
		} else {
			d.Kind, d.Why = diskKind(sys, filepath.Base(f[0]), 0)
		}
		out = append(out, d)
	}
	return out, true
}

// rank orders kinds from best to worst, so a stacked device is only as good
// as its worst part.
var rank = map[string]int{"nvme": 0, "ssd": 1, "unknown": 2, "zram": 3, "hdd": 4, "network": 5}

func diskKind(sys, dev string, depth int) (kind, why string) {
	base := filepath.Join(sys, "class/block", dev)
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "unknown", dev + " is not visible from a pod"
	}
	if _, err := os.Stat(filepath.Join(real, "partition")); err == nil {
		return diskKind(sys, filepath.Base(filepath.Dir(real)), depth)
	}
	if parts, _ := os.ReadDir(filepath.Join(real, "slaves")); len(parts) > 0 && depth < 5 {
		kind = "nvme"
		for _, p := range parts {
			if k, w := diskKind(sys, p.Name(), depth+1); why == "" || rank[k] > rank[kind] {
				kind, why = k, w
			}
		}
		return kind, why
	}
	model := readText(filepath.Join(real, "device/model"))
	id := strings.TrimSpace(readText(filepath.Join(real, "device/vendor")) + " " + model)
	low := strings.ToLower(id)
	has := func(ss ...string) bool {
		for _, s := range ss {
			if strings.Contains(low, s) {
				return true
			}
		}
		return false
	}
	switch {
	case strings.HasPrefix(dev, "zram"):
		return "zram", dev + " is compressed memory, not a disk"
	case strings.HasPrefix(dev, "rbd"), strings.HasPrefix(dev, "nbd"), strings.HasPrefix(dev, "drbd"):
		return "network", dev + " is a network block device"
	case strings.HasPrefix(dev, "nvme"):
		tr := readText(filepath.Join(real, "device/transport"))
		if tr == "" { // namespaces hang one level below the controller
			tr = readText(filepath.Join(real, "../transport"))
		}
		switch {
		case tr != "" && tr != "pcie":
			return "network", dev + " is NVMe over " + tr
		case has("elastic block store", "nvme_card-pd", "msft nvme accelerator"):
			return "network", dev + " is a cloud network disk (" + id + ")"
		case has("vmware", "qemu", "virtual"):
			return "unknown", dev + " is a virtual NVMe disk (" + id + ")"
		}
		return "nvme", strings.TrimSpace(dev + " is a local NVMe disk " + paren(model))
	case strings.HasPrefix(dev, "vd"), strings.HasPrefix(dev, "xvd"), has("vmware", "qemu", "virtual", "msft"):
		return "unknown", dev + " is a virtual disk" + space(paren(id)) + ", which can sit on any kind of storage"
	case strings.Contains(real, "/session"), strings.Contains(real, "/rport-"):
		return "network", dev + " is attached over iSCSI or Fibre Channel"
	case readText(filepath.Join(real, "queue/rotational")) == "1":
		return "hdd", dev + " reports itself as a spinning disk"
	case strings.HasPrefix(dev, "sd"):
		return "ssd", strings.TrimSpace(dev + " is a SATA or SAS SSD " + paren(id))
	}
	return "unknown", dev + " is a kind of disk the checker does not recognise"
}

func paren(s string) string {
	if s == "" {
		return ""
	}
	return "(" + s + ")"
}

func space(s string) string {
	if s == "" {
		return ""
	}
	return " " + s
}
