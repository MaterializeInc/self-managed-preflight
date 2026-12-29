// Package run carries out one preflight run from start to report.
package run

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/cluster"
	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/evaluate"
	"github.com/MaterializeInc/self-managed-preflight/internal/license"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
	"github.com/MaterializeInc/self-managed-preflight/internal/report"
)

type Options struct {
	Version, OutputDir, Kubeconfig, Namespace, Image, ConfigMap string
	PullSecrets                                                 []string
}

const interrupted = "the run was interrupted"

// Images lists what NW-6 will pull on every node.
func Images(c *config.Config) []string {
	in := c.Inputs
	l := append([]string{}, in.Images...)
	if len(l) == 0 && in.MaterializeVersion != "" {
		reg := strings.TrimSuffix(in.Registry, "/")
		if reg == "" {
			reg = "docker.io/materialize"
		}
		for _, n := range []string{"orchestratord", "environmentd", "clusterd", "balancerd", "console"} {
			l = append(l, reg+"/"+n+":"+in.MaterializeVersion)
		}
	}
	if len(l) == 0 {
		return nil
	}
	return append(l, in.ExtraImages...)
}

func plan(c *config.Config, runID string) probe.Spec {
	sp := probe.Spec{
		RunID: runID, DBRate: evaluate.Rate(c), DBMultiple: c.Num("DB-2", "passRateMultiple"), DBHold: evaluate.DBHold(c),
		DBRun: c.Run.Database, S3Run: c.Run.ObjectStorage, S3Retries: int(c.Num("OS-7", "retries")), Swap: c.Run.Swap,
		Endpoints: c.Inputs.SourcesAndSinks, ClockCount: c.Run.ClockSamples, BandwidthS: c.Run.BandwidthSeconds, StealS: c.Run.StealSampleSeconds,
	}
	for _, h := range []string{c.Inputs.Hostnames.SQL, c.Inputs.Hostnames.Console} {
		if h != "" {
			sp.Hostnames = append(sp.Hostnames, h)
		}
	}
	var p struct {
		Ports []int `yaml:"ports"`
	}
	c.Thresholds("NW-2", &p)
	sp.Ports = p.Ports
	var s struct {
		Sysctls map[string]any `yaml:"sysctls"`
	}
	c.Thresholds("SW-7", &s)
	for k := range s.Sysctls {
		sp.Sysctls = append(sp.Sysctls, k)
	}
	sort.Strings(sp.Sysctls)
	return sp
}

func anyOn(c *config.Config, ids ...string) bool {
	for _, id := range ids {
		if c.Checks[id].Enabled {
			return true
		}
	}
	return false
}

// Run does everything and reports whether the verdict is ready.
func Run(ctx context.Context, c *config.Config, s *probe.Secrets, o Options) (bool, error) {
	red := report.NewRedactor(s.Sensitive()...)
	logf := func(f string, a ...any) {
		fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().UTC().Format("15:04:05"), red.Text(fmt.Sprintf(f, a...)))
	}
	if o.OutputDir != "" { // find out now, not after an hour of tests
		if err := os.MkdirAll(o.OutputDir, 0o755); err != nil {
			return false, err
		}
		f, err := os.CreateTemp(o.OutputDir, ".write-test-*")
		if err != nil {
			return false, fmt.Errorf("the output directory is not writable: %w", err)
		}
		f.Close()
		os.Remove(f.Name())
	}
	b := make([]byte, 4)
	rand.Read(b)
	rep := &report.Report{Tool: "mz-preflight", Version: o.Version, RunID: hex.EncodeToString(b), Mode: c.Mode, Started: time.Now(), Changed: c.Changed}
	f := &evaluate.Facts{Now: rep.Started}
	f.Has.MetadataURL, f.Has.ObjectStoreURL, f.Has.LicenseKey = s.MetadataURL != "", s.ObjectStoreURL != "", s.LicenseKey != ""
	f.Has.RestoreKeys, f.Has.CABundle, f.Has.AdminPassword = s.RestoreAccessKeyID != "" && s.RestoreSecretAccessKey != "", len(s.CABundle) > 0, s.AdminPassword != ""
	if f.Has.LicenseKey {
		l, err := license.Parse(s.LicenseKey)
		if f.License = l; err != nil {
			f.LicenseErr = err.Error()
		}
	}
	if f.Has.CABundle {
		var err error
		if f.CABundleN, f.CAExpiry, err = probe.CheckBundle(s.CABundle); err != nil {
			f.CAErr = err.Error()
		}
	}
	sp := plan(c, rep.RunID)
	secs := 0
	if f.Has.MetadataURL {
		secs += c.Run.Database.DurationSeconds + c.Run.Database.RampSeconds
	}
	if f.Has.ObjectStoreURL {
		secs += c.Run.ObjectStorage.DurationSeconds + 2*c.Run.ObjectStorage.ThroughputSeconds
	}
	logf("run %s: %s rules; allow about %d minutes, plus time to pull images", rep.RunID, c.Mode, secs/60+4)

	k, err := cluster.Connect(ctx, c, cluster.Options{Kubeconfig: o.Kubeconfig, Namespace: o.Namespace, Image: o.Image, ImagePullSecrets: o.PullSecrets, RunID: rep.RunID, Log: logf})
	if err == nil {
		func() {
			defer func() { rep.CleanupNotes = append(rep.CleanupNotes, k.Finish()...) }()
			inCluster(ctx, c, s, sp, k, f, logf)
		}()
	} else {
		f.KubeWhy = err.Error()
		logf("%s", err)
		logf("testing the database and object store from here instead; results from inside the cluster may differ")
		if f.Has.MetadataURL && ctx.Err() == nil {
			d := probe.RunDB(ctx, s, sp, logf)
			f.DB = &d
		}
		if f.Has.ObjectStoreURL && ctx.Err() == nil {
			r := probe.RunS3(ctx, s, sp, logf)
			f.S3 = &r
			if r.Reach.OK && r.Error == "" && ctx.Err() == nil {
				t := probe.RunThroughput(ctx, s, sp, 0, 1, time.Now(), logf)
				f.Throughput = []*probe.ThroughputResult{&t}
			}
		}
		rep.Environment = append(rep.Environment, report.Fact{Name: "Where tests ran", Value: "Outside the cluster. Speeds measured here do not show what Materialize would see"})
	}
	rep.Interrupted = ctx.Err() != nil
	if rep.Interrupted {
		for _, w := range []*string{&f.DBWhy, &f.S3Why, &f.ThroughputWhy, &f.KubeWhy} {
			if *w == "" {
				*w = interrupted
			}
		}
	}
	leftovers(f, rep)
	environment(c, f, rep)
	report.Finish(rep, c, evaluate.All(c, f))
	rep.Finished = time.Now()
	red.Clean(rep)
	return rep.Ready, write(rep, k, o, logf)
}

func inCluster(ctx context.Context, c *config.Config, s *probe.Secrets, sp probe.Spec, k *cluster.Client, f *evaluate.Facts, logf func(string, ...any)) {
	logf("reading the state of the cluster")
	f.Kube = k.Facts(ctx)
	for _, n := range f.Kube.Nodes {
		if n.Target {
			f.Nodes = append(f.Nodes, evaluate.Node{Name: n.Name})
		}
	}
	all := func(why string) {
		for i := range f.Nodes {
			n := &f.Nodes[i]
			n.Why, n.SwapWhy, n.PeersWhy, n.ImageWhy = why, why, why, why
		}
		f.DBWhy, f.S3Why, f.ThroughputWhy = why, why, why
	}
	if len(f.Nodes) == 0 {
		if f.Kube.NodesErr != "" {
			all(f.Kube.NodesErr)
		} else {
			all("no Ready node matches the node selector and tolerations")
		}
		return
	}
	if len(f.Nodes) > c.Run.MaxNodes {
		all(fmt.Sprintf("%d nodes match, more than run.maxNodes allows", len(f.Nodes)))
		return
	}
	if err := k.Prepare(ctx, s, sp); err != nil {
		all("test pods could not be set up: " + err.Error())
		return
	}
	if anyOn(c, "K8-6") {
		k.Certificate(ctx, f.Kube)
	}
	logf("inspecting %d node(s)", len(f.Nodes))
	k.Inspect(ctx, f.Nodes)
	if anyOn(c, "NW-2", "NW-3", "NW-4", "K8-8") {
		logf("testing the network between nodes")
		k.Network(ctx, f.Nodes)
	} else {
		for i := range f.Nodes {
			f.Nodes[i].PeersWhy = "turned off"
		}
	}
	if anyOn(c, "NW-6") {
		logf("pulling the Materialize images on every node")
		k.Images(ctx, f.Nodes, Images(c))
	}
	if c.Inputs.Swap != config.No && anyOn(c, "SW-6") {
		logf("measuring swap speed")
		k.Swap(ctx, f.Nodes)
	}
	// Load tests run one after another, so they do not disturb each other.
	node := f.Nodes[0].Name
	for _, n := range f.Nodes {
		if n.Facts != nil {
			node = n.Name
			break
		}
	}
	var err error
	if f.Has.MetadataURL && ctx.Err() == nil {
		if f.DB, err = k.Database(ctx, node); err != nil {
			f.DBWhy = err.Error()
		}
	}
	if f.Has.ObjectStoreURL && ctx.Err() == nil {
		if f.S3, err = k.ObjectStore(ctx, node); err != nil {
			f.S3Why = err.Error()
		} else if f.S3.Reach.OK && f.S3.Error == "" && anyOn(c, "OS-5", "OS-6") && ctx.Err() == nil {
			f.Throughput, f.ThroughputWhy = k.Throughput(ctx, f.Nodes)
		}
	}
}

func leftovers(f *evaluate.Facts, rep *report.Report) {
	add := func(s string) {
		if s != "" {
			rep.CleanupNotes = append(rep.CleanupNotes, strings.ToUpper(s[:1])+s[1:]+".")
		}
	}
	if f.DB != nil {
		add(f.DB.CleanupError)
	}
	if f.S3 != nil {
		add(f.S3.CleanupError)
	}
	for _, t := range f.Throughput {
		if t != nil {
			add(t.CleanupError)
		}
	}
}

func environment(c *config.Config, f *evaluate.Facts, rep *report.Report) {
	add := func(n, v string) { rep.Environment = append(rep.Environment, report.Fact{Name: n, Value: v}) }
	if f.Kube != nil {
		add("Kubernetes", f.Kube.Version)
		var names []string
		for _, n := range f.Nodes {
			names = append(names, n.Name)
		}
		add("Nodes tested", fmt.Sprintf("%d of %d: %s", len(f.Nodes), len(f.Kube.Nodes), strings.Join(names, ", ")))
	}
	if f.DB != nil && f.DB.Reach.Host != "" {
		add("Metadata database", strings.TrimSpace(f.DB.Reach.Host+":"+f.DB.Reach.Port+" "+f.DB.VersionText))
	}
	if f.S3 != nil && f.S3.Reach.Host != "" {
		add("Object store", f.S3.Reach.Host+":"+f.S3.Reach.Port)
	}
	if v := c.Inputs.MaterializeVersion; v != "" {
		add("Materialize version planned", v)
	}
	var w int64
	if f.S3 != nil {
		w += f.S3.WrittenBytes
	}
	for _, t := range f.Throughput {
		if t != nil {
			w += t.WrittenBytes
		}
	}
	if w > 0 {
		add("Test data written", fmt.Sprintf("%.1f GiB to the object store", float64(w)/(1<<30)))
	}
}

func write(rep *report.Report, k *cluster.Client, o Options, logf func(string, ...any)) error {
	var html, text bytes.Buffer
	if err := rep.HTML(&html); err != nil {
		return err
	}
	rep.Text(&text)
	js, err := rep.JSON()
	if err != nil {
		return err
	}
	files := map[string]string{"report.html": html.String(), "report.json": string(js), "report.txt": text.String()}
	os.Stdout.Write(text.Bytes())
	if o.OutputDir != "" {
		for n, b := range files {
			if err := os.WriteFile(filepath.Join(o.OutputDir, n), []byte(b), 0o644); err != nil {
				return err
			}
		}
		logf("report written to %s", o.OutputDir)
	}
	if o.ConfigMap != "" && k != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := k.SaveReport(ctx, o.ConfigMap, files); err != nil {
			return fmt.Errorf("the report could not be stored in ConfigMap %s: %w", o.ConfigMap, err)
		}
		logf("report stored in ConfigMap %s", o.ConfigMap)
	}
	return nil
}
