package evaluate

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/license"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
	"github.com/MaterializeInc/self-managed-preflight/internal/report"
	"github.com/MaterializeInc/self-managed-preflight/internal/stats"
)

const goodConfig = `
inputs:
  materializeVersion: v26.56.0
  providerType: generic
  region: dc1
  operatorNamespace: materialize
  instanceNamespace: materialize-environment
  dedicatedNodes: "no"
  swap: "on"
  certificateIssuer: {kind: ClusterIssuer, name: ca}
  privateCertificates: "no"
  hostnames: {sql: sql.example.com, console: console.example.com}
  externalUsers: "yes"
  loadBalancer: {type: MetalLB, addressRange: 192.0.2.0/28}
  authenticatorKind: Password
  rolloutMethod: zero-downtime
  expectedStoredDataGiB: 100
  plannedObjects: 1000
  plannedClusters: [{name: a, size: 100cc, replicas: 2}]
  sourcesAndSinks: [{name: pg, type: postgres, host: pg.example.com, port: 5432}]
answers:
  database: {provisionedIOPS: 5000, storageShared: "no", vcpu: 4, memoryGiB: 32, diskGiB: 200, dedicated: "yes", highAvailability: automatic-tested, backupMethod: point-in-time, backupRetentionDays: 14, restoreTested: "yes"}
  objectStorage: {product: Store, version: "1", approval: approved, redundancy: multi-node, freeCapacityGiB: 400, sameSite: "yes"}
  kubernetes: {runsOtherWorkloads: "yes", helmVersion: v3.19.0, separatePhysicalHosts: "yes", machineType: bare-metal}
  network: {sameSiteNodes: "yes", disconnected: "no", userAccess: load-balancer}
  people:
    owners: {kubernetes: {name: a, backup: b}, database: {name: a, backup: b}, objectStorage: {name: a, backup: b}, network: {name: a, backup: b}}
    experience: own-production
    vendorSupport: active
    installCallAccess: on-call
    installMachineTested: "yes"
    monitoring: full
    supportBundle: allowed
    secretSharing: agreed
`

func good() *Facts {
	now := time.Now()
	later := now.AddDate(1, 0, 0)
	f := &Facts{Now: now}
	f.Has.MetadataURL, f.Has.ObjectStoreURL, f.Has.LicenseKey, f.Has.RestoreKeys, f.Has.AdminPassword = true, true, true, true, true
	f.License = &license.Info{EnvironmentID: "x", Expires: later, SignatureVerified: true}
	reach := probe.Reach{Host: "h", Port: "1", OK: true, TLS: true, Verified: true, CertExpiry: later}
	lat := stats.Summary{Count: 1000, P50: 2, P99: 8, Max: 30}
	f.DB = &probe.DBResult{Reach: reach, SSLMode: "verify-full", Version: 160004, VersionText: "16.4", MaxConnections: 600, Reserved: 3, Fsync: "on", SyncCommit: "on", CanCreate: true, UserLimit: -1, DatabaseLimit: -1,
		RTT: stats.Summary{Count: 1, P50: .4, P99: 1}, Steps: []probe.DBStep{
			{TargetRate: 1000, AchievedRate: 1000, Seconds: 900, Latency: lat, Complete: true}, {TargetRate: 2000, AchievedRate: 1999, Seconds: 120, Latency: lat, Complete: true}}}
	f.S3 = &probe.S3Result{Reach: reach, Steps: []probe.S3Step{{Name: "x", OK: true}}, VersioningStatus: "Enabled", RestoreTested: true, LifecycleRead: true,
		Lifecycle: []probe.LifecycleRule{{NoncurrentDays: 21, AbortUploadDays: 1}}, RTT: stats.Summary{Count: 1, P50: .5}, Put: lat, Get: lat, Delete: lat, Calls: 1000, Seconds: 900, Complete: true}
	for range 3 {
		f.Throughput = append(f.Throughput, &probe.ThroughputResult{WriteMiBps: 100, ReadMiBps: 200, WriteSeconds: 30, WriteCalls: 100, ReadCalls: 900, Complete: true})
	}
	f.Kube = &Kube{Version: "v1.36.1+x", SystemPods: []SystemPod{{Name: "dns", Running: true}}, Created: now.AddDate(0, -3, 0),
		Namespaces: map[string]bool{"materialize": true, "materialize-environment": true}, RightsKnown: true, CertManager: true, CertIssued: true, CertIssuer: "ClusterIssuer ca"}
	for _, p := range OwnPods {
		f.Kube.Admission = append(f.Kube.Admission, Admission{Pod: p, Namespace: "materialize-environment"})
	}
	names := []string{"n1", "n2", "n3"}
	for i, n := range names {
		f.Kube.Nodes = append(f.Kube.Nodes, NodeInfo{Name: n, Ready: true, Selected: true, Target: true, Arch: "amd64", CPU: 16, MemGiB: 125, FreeCPU: 15, FreeMiB: 120000,
			Labels: map[string]string{"topology.kubernetes.io/zone": "z", "materialize.cloud/swap": "true"}})
		nd := Node{Name: n, Swap: &probe.SwapResult{IOPS: 90000, Latency: stats.Summary{P99: 1}}, Images: []Image{{Ref: "i", OK: true}},
			Facts: &probe.NodeFacts{DB: reach, S3: reach, MemTotalKiB: 1 << 27, Swap: []probe.SwapDevice{{SizeKiB: 1 << 28, Kind: "nvme", Why: "x"}}, SwapRead: true, CgroupV2: true, SwapMax: "104857600", StealRead: true,
				Sysctls: map[string]string{"vm.swappiness": "100", "vm.min_free_kbytes": "1048576", "vm.watermark_scale_factor": "100"}, Endpoints: []probe.Reach{{Host: "pg", OK: true}}}}
		for j, p := range names {
			if i != j {
				r := probe.PeerResult{Node: p, RTT: stats.Summary{Count: 1, P99: .3}}
				if j == (i+1)%3 {
					r.Gbps = 20
				}
				nd.Peers = append(nd.Peers, r)
			}
		}
		f.Nodes = append(f.Nodes, nd)
	}
	return f
}

func rate(t *testing.T, f *Facts, extra ...string) (*report.Report, map[string]report.Result) {
	t.Helper()
	docs := [][]byte{[]byte(goodConfig)}
	for _, e := range extra {
		docs = append(docs, []byte(e))
	}
	c, err := config.Parse(docs...)
	if err != nil {
		t.Fatal(err)
	}
	rep := &report.Report{Mode: c.Mode, Changed: c.Changed}
	raw := All(c, f)
	report.Finish(rep, c, raw)
	m := map[string]report.Result{}
	for _, co := range rep.Components {
		for _, x := range co.Results {
			if _, dup := m[x.ID]; dup {
				t.Errorf("%s rated twice", x.ID)
			}
			if x.Measured == "" || x.Title == x.ID {
				t.Errorf("%s has no finding", x.ID)
			}
			m[x.ID] = x
		}
	}
	if len(raw) != len(c.Checks) {
		t.Errorf("%d results for %d checks", len(raw), len(c.Checks))
	}
	return rep, m
}

func TestHealthyEnvironmentIsReady(t *testing.T) {
	rep, m := rate(t, good())
	if !rep.Ready {
		for id, x := range m {
			if x.Status != report.Pass && x.Status != report.NotApplicable {
				t.Logf("%s %s: %s", id, x.Status, x.Measured)
			}
		}
		t.Fatal(rep.Blockers)
	}
}

// With nothing measured and nothing answered, nothing may pass.
func TestNothingKnownNeverPasses(t *testing.T) {
	c, _ := config.Parse()
	f := &Facts{Now: time.Now(), KubeWhy: "no cluster", DBWhy: "no cluster", S3Why: "no cluster"}
	rep := &report.Report{Mode: c.Mode}
	report.Finish(rep, c, All(c, f))
	for _, co := range rep.Components {
		for _, x := range co.Results {
			if (x.Status == report.Pass || x.Status == report.NotApplicable) && x.ID != "IN-8" { // the public registry is the default
				t.Errorf("%s is %s with no evidence: %s", x.ID, x.Status, x.Measured)
			}
		}
	}
	if rep.Ready || rep.InputsReady {
		t.Error("must not be ready")
	}
}

// Every measured part that goes missing must show, and must block.
func TestMissingEvidenceBlocks(t *testing.T) {
	for name, cut := range map[string]func(*Facts){
		"database":   func(f *Facts) { f.DB, f.DBWhy = nil, "pod died" },
		"db load":    func(f *Facts) { f.DB.Steps = nil },
		"db cut":     func(f *Facts) { f.DB.Steps[0].Complete = false },
		"store":      func(f *Facts) { f.S3, f.S3Why = nil, "pod died" },
		"store load": func(f *Facts) { f.S3.Complete = false },
		"throughput": func(f *Facts) { f.Throughput = nil },
		"one client": func(f *Facts) { f.Throughput[1] = nil },
		"cluster":    func(f *Facts) { f.Kube, f.Nodes, f.KubeWhy = nil, nil, "no access" },
		"one node":   func(f *Facts) { f.Nodes[1].Facts, f.Nodes[1].Why = nil, "unschedulable" },
		"one swap":   func(f *Facts) { f.Nodes[1].Swap = nil },
		"peers":      func(f *Facts) { f.Nodes[1].Peers, f.Nodes[1].PeersWhy = nil, "x" },
		"images":     func(f *Facts) { f.Nodes[1].Images = nil },
		"rights":     func(f *Facts) { f.Kube.RightsKnown = false },
		"admission":  func(f *Facts) { f.Kube.Admission = nil },
		"versions":   func(f *Facts) { f.S3.RestoreTested, f.S3.VersioningStatus = false, "" },
	} {
		f := good()
		cut(f)
		if rep, _ := rate(t, f); rep.Ready {
			t.Errorf("%s: ready without evidence", name)
		}
	}
}

func cert(f *Facts) *probe.ServingCert {
	return &probe.ServingCert{NotBefore: f.Now.AddDate(0, -1, 0), NotAfter: f.Now.AddDate(1, 0, 0)}
}

func TestRatings(t *testing.T) {
	type tc struct {
		id   string
		edit func(*Facts)
		conf string
		want report.Status
	}
	lat := func(p50, p99, mx float64) stats.Summary {
		return stats.Summary{Count: 1000, P50: p50, P99: p99, Max: mx}
	}
	for i, c := range []tc{
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Latency = lat(5, 20, 900) }, "", report.Pass},
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Latency = lat(5, 21, 900) }, "", report.Warn},
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Latency = lat(5, 21, 900) }, "checks: {DB-1: {thresholds: {p99PassMs: 25}}}", report.Pass},
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Seconds = 60 }, "", report.Warn},
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Errors = 1 }, "", report.Fail},
		{"DB-2", func(f *Facts) { f.DB.Steps[1].AchievedRate = 1500 }, "", report.Warn},
		{"DB-2", func(f *Facts) { f.DB.Steps[1].Latency = lat(6, 30, 40) }, "", report.Warn},
		{"DB-3", func(f *Facts) { f.DB.RTT.P50 = 2.1 }, "", report.Warn},
		{"DB-4", nil, "answers: {database: {storageShared: true}}", report.Warn},
		{"DB-4", nil, "answers: {database: {provisionedIOPS: 2999}}", report.Fail},
		{"DB-4", nil, "inputs: {plannedObjects: 4501}", report.Fail},
		{"DB-4", nil, "inputs: {plannedObjects: 20000}", report.Warn},
		{"DB-5", nil, "answers: {database: {vcpu: 4, memoryGiB: 16}}", report.Warn},
		{"DB-6", nil, "answers: {database: {diskGiB: 150}}", report.Warn},
		{"DB-7", func(f *Facts) { f.DB.MaxConnections = 100 }, "", report.Fail},
		{"DB-7", nil, "inputs: {plannedClusters: [{size: 25cc, replicas: 8}]}", report.Warn},
		{"DB-8", func(f *Facts) { f.DB.SyncCommit = "off" }, "", report.Fail},
		{"DB-9", func(f *Facts) { f.DB.CanCreate, f.DB.CreateError = false, "denied" }, "", report.Fail},
		{"DB-9", func(f *Facts) { f.DB.Reach = probe.Reach{Stage: "login", Error: "x"} }, "", report.Fail},
		{"DB-10", func(f *Facts) { f.DB.IsStandby = true }, "", report.Fail},
		{"DB-11", func(f *Facts) { f.DB.Version = 140001 }, "", report.Warn},
		{"DB-11", func(f *Facts) { f.DB.Version = 130001 }, "", report.Fail},
		{"DB-12", func(f *Facts) { f.DB.OtherDatabases = []string{"postgres"} }, "", report.Pass},
		{"DB-12", func(f *Facts) { f.DB.OtherDatabases = []string{"crm"} }, "", report.Fail},
		{"DB-7", func(f *Facts) { f.DB.UserLimit, f.DB.UserConns = 20, 3 }, "", report.Fail},
		{"DB-7", func(f *Facts) { f.DB.DatabaseLimit = 300 }, "", report.Warn},
		{"DB-12", func(f *Facts) { f.DB.OtherUsers = []string{"exporter"} }, "", report.Fail},
		{"DB-12", func(f *Facts) { f.DB.OtherUsers = []string{"exporter"} }, "checks: {DB-12: {thresholds: {ignoreUsers: [exporter]}}}", report.Pass},
		{"DB-12", func(f *Facts) { f.DB.OtherUsers = []string{"exporter", "crm"} }, "checks: {DB-12: {thresholds: {ignoreUsers: [exporter]}}}", report.Fail},
		{"DB-14", nil, "answers: {database: {backupRetentionDays: 3, restoreTested: ''}}", report.NotChecked},
		{"DB-12", func(f *Facts) { f.DB.OtherDatabases = []string{"crm"} }, "mode: evaluation", report.Warn},
		{"DB-13", nil, "answers: {database: {highAvailability: none}}", report.Fail},
		{"DB-13", nil, "answers: {database: {highAvailability: none}}\nchecks: {DB-13: {onFail: {production: warn}}}", report.Warn},
		{"DB-13", nil, "answers: {database: {highAvailability: none}}\nchecks: {DB-13: {thresholds: {none: pass}}}", report.Pass},
		{"OS-1", func(f *Facts) { f.S3.Steps[0].OK = false }, "", report.Fail},
		{"OS-1", func(f *Facts) { f.S3.PartsCountMissing = true }, "", report.Warn},
		{"OS-2", func(f *Facts) { f.S3.VersioningStatus = "Off" }, "", report.Fail},
		{"OS-2", func(f *Facts) { f.S3.VersioningStatus = "Off" }, "mode: evaluation", report.Warn},
		{"OS-3", func(f *Facts) { f.S3.Lifecycle = nil }, "", report.Warn},
		{"OS-3", func(f *Facts) { f.S3.Lifecycle[0].NoncurrentDays = 20 }, "", report.Warn},
		{"OS-3", func(f *Facts) { f.S3.Lifecycle[0].ExpiresCurrent = true }, "", report.Fail},
		{"OS-3", func(f *Facts) {
			f.S3.Lifecycle = append(f.S3.Lifecycle, probe.LifecycleRule{AbortUploadDays: 7})
		}, "", report.Pass}, // the earlier of the two rules applies
		{"OS-3", func(f *Facts) { f.S3.Lifecycle[0].AbortUploadDays = 7 }, "", report.Warn},
		{"OS-5", func(f *Facts) { f.Throughput[0].ReadErrors = 500 }, "", report.Fail},
		{"OS-6", func(f *Facts) { f.Throughput[0].WriteErrors = 50 }, "", report.Fail},
		{"OS-6", func(f *Facts) { f.Throughput[0].ReadErrors = 500 }, "", report.Pass}, // OS-5 and OS-7 show it
		{"OS-7", func(f *Facts) { f.Throughput[0].WriteErrors = 50 }, "", report.Fail},
		{"OS-4", func(f *Facts) { f.S3.Delete = lat(90, 251, 300) }, "", report.Warn},
		{"OS-4", func(f *Facts) { f.S3.Get = lat(1, 2, 10001) }, "", report.Fail},
		{"OS-5", func(f *Facts) { f.Throughput[0].ReadMiBps = 10 }, "", report.Warn},
		{"OS-7", func(f *Facts) { f.S3.FailedAttempts = 1 }, "", report.Warn},
		{"OS-7", func(f *Facts) { f.S3.FailedAttempts = 2 }, "", report.Fail},
		{"OS-8", nil, "answers: {objectStorage: {redundancy: single}}", report.Fail},
		{"OS-10", nil, "answers: {objectStorage: {freeCapacityGiB: 250}}", report.Warn},
		{"OS-11", func(f *Facts) { f.S3.HeldKeys = 1 }, "", report.Fail},
		{"OS-12", nil, "answers: {objectStorage: {sameSite: no}}", report.Fail},
		{"K8-1", func(f *Facts) { f.Kube.Version = "v1.38.9" }, "", report.Pass},
		{"K8-1", func(f *Facts) { f.Kube.Version = "v1.39.0" }, "", report.Warn},
		{"K8-1", func(f *Facts) { f.Kube.Version = "v1.31.4" }, "", report.Warn},
		{"K8-1", func(f *Facts) { f.Kube.Version = "v1.31.4" }, "answers: {kubernetes: {versionVendorSupported: yes}}", report.Pass},
		{"K8-1", func(f *Facts) { f.Kube.Version = "v1.30.9" }, "answers: {kubernetes: {versionVendorSupported: yes}}", report.Fail},
		{"K8-2", func(f *Facts) { f.Kube.SystemPods[0].LastRestart = f.Now.Add(-time.Hour) }, "", report.Warn},
		{"K8-2", func(f *Facts) { f.Kube.Nodes[0].Ready = false }, "", report.Fail},
		{"K8-2", func(f *Facts) {
			f.Kube.Nodes = append(f.Kube.Nodes, NodeInfo{Name: "other"})
		}, "", report.Fail},
		{"K8-2", func(f *Facts) {
			f.Kube.Nodes = append(f.Kube.Nodes, NodeInfo{Name: "other"})
		}, "checks: {K8-2: {thresholds: {allNodes: false}}}", report.Pass},
		{"K8-2", func(f *Facts) { f.Kube.Nodes[0].Ready = false }, "checks: {K8-2: {thresholds: {allNodes: false}}}", report.Fail},
		{"K8-4", func(f *Facts) { f.Kube.RightsMayNotGrant = true }, "", report.Warn},
		{"K8-6", func(f *Facts) { f.Kube.CertIssuer = "" }, "", report.NotChecked},
		{"K8-6", func(f *Facts) {
			f.Kube.CertManager, f.Kube.CertIssued, f.Kube.TLSCert = false, false, cert(f)
		}, "inputs: {tlsSecret: x}", report.Pass},
		{"K8-6", func(f *Facts) { f.Kube.TLSCert = &probe.ServingCert{Problem: "no key"} }, "inputs: {tlsSecret: x}", report.Fail},
		{"K8-6", func(f *Facts) { f.Kube.TLSCert = cert(f); f.Kube.TLSCert.NotAfter = f.Now.Add(-time.Hour) }, "inputs: {tlsSecret: x}", report.Fail},
		{"K8-6", func(f *Facts) { f.Kube.TLSCert = cert(f); f.Kube.TLSCert.NotBefore = f.Now.Add(time.Hour) }, "inputs: {tlsSecret: x}", report.Fail},
		{"K8-6", func(f *Facts) { f.Kube.TLSCert = cert(f); f.Kube.TLSCert.NotAfter = f.Now.AddDate(0, 0, 9) }, "inputs: {tlsSecret: x}", report.Warn},
		{"K8-6", func(f *Facts) { f.Kube.TLSCert = cert(f); f.Kube.TLSCert.WrongFor = []string{"sql"} }, "inputs: {tlsSecret: x}", report.Warn},
		{"K8-6", func(f *Facts) { f.Kube.TLSCert = cert(f); f.Kube.TLSCert.Unverified = "x" }, "inputs: {tlsSecret: x}", report.Warn},
		{"K8-6", func(f *Facts) { f.Kube.TLSCert = cert(f); f.Kube.TLSCert.Unverified = "x" }, "{inputs: {tlsSecret: x}, checks: {K8-6: {thresholds: {unverified: fail}}}}", report.Fail},
		{"K8-6", func(f *Facts) { f.Kube.CertIssued, f.Kube.TLSSecretErr, f.Kube.CertUnknown = false, "forbidden", true }, "inputs: {tlsSecret: x}", report.NotChecked},
		{"K8-9", func(f *Facts) { f.Kube.Admission = nil }, "", report.NotChecked},
		{"K8-9", func(f *Facts) { f.Kube.Admission[1].Rejected = "denied" }, "", report.Fail},
		{"K8-9", func(f *Facts) { f.Kube.Admission[1].Unknown = "timeout" }, "", report.NotChecked},
		{"K8-9", func(f *Facts) { f.Kube.Admission[1].Instead = "no such namespace" }, "", report.Warn},
		{"K8-9", func(f *Facts) {
			f.Kube.Admission[1].Instead, f.Kube.Admission[1].Rejected = "no such namespace", "denied"
		}, "", report.NotChecked},
		{"K8-6", func(f *Facts) {
			f.Kube.CertManager, f.Kube.CertIssued, f.Kube.TLSCert = false, false, cert(f)
		}, "inputs: {tlsSecret: x, v1CRD: yes}", report.Warn},
		{"IN-11", func(f *Facts) {
			f.Kube.Nodes = append(f.Kube.Nodes, NodeInfo{Name: "n4", Ready: true, Selected: true, Unusable: "it is cordoned"})
		}, "", report.Fail},
		{"IN-11", func(f *Facts) {
			f.Kube.Nodes = append(f.Kube.Nodes, NodeInfo{Name: "n4", Ready: true, Selected: true, Unusable: "it is cordoned"})
		}, "checks: {IN-11: {thresholds: {unusableNode: warn}}}", report.Warn},
		{"IN-11", func(f *Facts) {
			f.Kube.Nodes = append(f.Kube.Nodes, NodeInfo{Name: "n4", Ready: true, LeftOut: "it is part of the control plane"})
		}, "", report.Pass},
		{"IN-11", func(f *Facts) {
			f.Kube.Nodes = append(f.Kube.Nodes, NodeInfo{Name: "n4", Ready: true, LeftOut: "it is part of the control plane", OpenControlPlane: true})
		}, "", report.Warn},
		{"IN-11", func(f *Facts) {
			f.NodesWhy = "too many nodes"
			for i := range f.Nodes {
				f.Nodes[i].Facts = nil
			}
		}, "", report.NotChecked},
		{"ND-2", func(f *Facts) { f.Kube.PodsErr = "forbidden" }, "", report.NotChecked},
		{"ND-3", func(f *Facts) { f.Kube.PodsErr = "forbidden" }, "", report.NotChecked},
		{"ND-1", func(f *Facts) { f.Kube.PodsErr = "forbidden" }, "", report.Pass},
		{"K8-3", func(f *Facts) { f.Kube.Created = f.Now }, "answers: {kubernetes: {runsOtherWorkloads: no}}", report.Warn},
		{"K8-4", func(f *Facts) { f.Kube.RightsMissing = []string{"namespaces"} }, "", report.Fail},
		{"K8-5", nil, "answers: {kubernetes: {helmVersion: 3.1.9}}", report.Fail},
		{"K8-6", func(f *Facts) { f.Kube.CertIssued, f.Kube.CertErr = false, "the issuer is not ready" }, "", report.Fail},
		{"K8-6", func(f *Facts) { f.Kube.CertIssued, f.Kube.CertErr, f.Kube.CertUnknown = false, "forbidden", true }, "", report.NotChecked},
		{"IN-10", func(f *Facts) { f.Kube.NamespacesErr = "forbidden" }, "", report.NotChecked},
		{"IN-11", func(f *Facts) { f.Nodes, f.Kube.NodesErr = nil, "forbidden" }, "", report.NotChecked},
		{"K8-7", func(f *Facts) { f.Kube.Nodes[0].Labels = nil }, "", report.Warn},
		{"K8-8", func(f *Facts) { f.Nodes[0].Peers[0].OffsetMs = -150 }, "", report.Warn},
		{"K8-8", func(f *Facts) {
			for i := range f.Nodes {
				for j := range f.Nodes[i].Peers {
					f.Nodes[i].Peers[j].OffsetMs, f.Nodes[i].Peers[j].OffsetErrMs = 0.01, 0.1
				}
			}
		}, "", report.Pass},
		{"K8-8", func(f *Facts) { f.Nodes[0].Peers[0].OffsetMs = 1500 }, "", report.Fail},
		{"ND-1", func(f *Facts) { f.Kube.Nodes[1].MemGiB = 55 }, "", report.Fail},
		{"ND-1", func(f *Facts) { f.Kube.Nodes[1].MemGiB = 62.8 }, "", report.Warn}, // sold as 64 GiB
		{"ND-1", func(f *Facts) { f.Kube.Nodes[1].MemGiB = 62.8 }, "checks: {ND-1: {thresholds: {failGiBPerVCPU: 4}}}", report.Fail},
		{"ND-1", func(f *Facts) { f.Kube.Nodes[1].MemGiB = 80 }, "", report.Warn},
		{"ND-2", nil, "inputs: {plannedClusters: [{size: 1600cc, replicas: 1}]}", report.Fail},
		{"ND-3", nil, "inputs: {plannedClusters: [{size: 400cc, replicas: 4}]}", report.Fail},
		{"ND-3", nil, "inputs: {rolloutMethod: downtime-accepted, plannedClusters: [{size: 400cc, replicas: 4}]}", report.Warn},
		{"ND-4", nil, "answers: {kubernetes: {separatePhysicalHosts: no}}", report.Warn},
		{"ND-5", func(f *Facts) { f.Nodes[2].Facts.StealPercent = 3 }, "", report.Warn},
		{"ND-5", nil, "answers: {kubernetes: {machineType: vm-overcommitted}}", report.Fail},
		{"ND-6", func(f *Facts) { f.Kube.Nodes[0].Arch = "arm64" }, "", report.Warn},
		{"SW-1", func(f *Facts) { f.Nodes[1].Facts.Swap[0].Kind = "network" }, "", report.Fail},
		{"SW-1", func(f *Facts) { f.Nodes[1].Facts.Swap[0].Kind = "unknown" }, "", report.NotChecked},
		{"SW-1", func(f *Facts) { f.Nodes[1].Facts.Swap[0].Kind = "unknown" }, "answers: {kubernetes: {swapDisk: nvme}}", report.Pass},
		{"SW-1", nil, "answers: {kubernetes: {swapDisk: network}}", report.Fail},
		{"SW-2", func(f *Facts) { f.Nodes[1].Facts.Swap[0].SizeKiB = 1 << 27 }, "", report.Warn},
		{"SW-2", func(f *Facts) { f.Nodes[1].Facts.Swap = nil }, "", report.Fail},
		{"SW-3", func(f *Facts) { f.Nodes[1].Facts.SwapMax = "0" }, "", report.Fail},
		{"SW-4", func(f *Facts) { f.Kube.Version = "v1.33.1" }, "", report.Warn},
		{"SW-5", func(f *Facts) { f.Kube.Nodes[0].Labels = nil }, "", report.Warn},
		{"SW-6", func(f *Facts) { f.Nodes[2].Swap.Latency.P99 = 5 }, "", report.Warn},
		{"SW-7", func(f *Facts) { f.Nodes[2].Facts.Sysctls["vm.swappiness"] = "60" }, "", report.Warn},
		{"SW-3", func(f *Facts) { f.Nodes[1].Facts.SwapMax = "0" }, "inputs: {swap: off}", report.NotApplicable},
		{"IN-12", nil, "inputs: {swap: off}", report.Warn},
		{"NW-1", func(f *Facts) { f.Nodes[1].Facts.S3 = probe.Reach{Stage: "tcp", Error: "refused"} }, "", report.Fail},
		{"NW-2", func(f *Facts) { f.Nodes[0].Peers[1].BlockedPorts = []int{2100} }, "", report.Fail},
		{"NW-3", func(f *Facts) { f.Nodes[0].Peers[0].Gbps = 6 }, "", report.Warn},
		{"NW-5", func(f *Facts) { f.S3.Reach.CertExpiry = f.Now.AddDate(0, 0, 20) }, "", report.Warn},
		{"NW-5", func(f *Facts) { f.DB.Reach = probe.Reach{Stage: "tls", Error: "unknown authority"} }, "", report.Fail},
		{"NW-5", func(f *Facts) { f.DB.SSLMode, f.DB.Reach.Verified = "prefer", false }, "", report.Warn},
		{"NW-5", func(f *Facts) { f.DB.SSLMode, f.DB.Reach.Verified = "require", false }, "checks: {NW-5: {thresholds: {unverified: fail}}}", report.Fail},
		{"NW-6", func(f *Facts) { f.Nodes[0].Images[0].OK = false }, "", report.Fail},
		{"NW-7", nil, "answers: {network: {disconnected: yes, chartsAndImagesMirrored: yes, telemetryDisabled: no}}", report.Warn},
		{"NW-8", nil, "answers: {network: {userAccess: port-forward}}", report.Warn},
		{"NW-9", func(f *Facts) { f.Nodes[0].Facts.Endpoints[0].OK = false }, "", report.Warn},
		{"OP-1", nil, "answers: {people: {owners: {network: {name: ' '}}}}", report.Fail},
		{"OP-1", nil, "answers: {people: {owners: {network: {backup: ' '}}}}", report.Warn},
		{"IN-1", func(f *Facts) { f.License.Expires = f.Now.Add(-time.Hour) }, "", report.Fail},
		{"IN-1", func(f *Facts) { f.License.SignatureVerified = false }, "", report.Fail},
		{"IN-5", func(f *Facts) { f.Has.RestoreKeys = false }, "", report.Missing},
		{"IN-16", nil, "inputs: {authenticatorKind: None}", report.Fail},
		{"IN-17", func(f *Facts) { f.Has.AdminPassword = false }, "", report.Missing},
		{"DB-1", nil, "checks: {DB-1: {enabled: false}}", report.NotChecked},
	} {
		f := good()
		if c.edit != nil {
			c.edit(f)
		}
		rep, m := rate(t, f, c.conf)
		if got := m[c.id]; got.Status != c.want {
			t.Errorf("case %d %s: got %s (%s), want %s", i, c.id, got.Status, got.Measured, c.want)
		}
		if blocked := c.want != report.Pass && c.want != report.NotApplicable; blocked && rep.Ready {
			t.Errorf("case %d %s: ready despite %s", i, c.id, c.want)
		}
	}
}

func TestVerdictPolicy(t *testing.T) {
	f := good()
	f.DB.Steps[0].Latency.P99 = 50
	accept := "verdict: {acceptedWarnings: [{check: DB-1, customer: Ana, materialize: Bo, limits: {p99Ms: 50}}]}"
	if rep, m := rate(t, f, accept); !rep.Ready || m["DB-1"].AcceptedBy != "Ana and Bo" {
		t.Error("an accepted warning must not block", rep.Blockers)
	}
	f.DB.Steps[0].Errors = 1
	if rep, _ := rate(t, f, accept); rep.Ready {
		t.Error("accepting a warning must not excuse a failure")
	}
	if rep, _ := rate(t, f, "checks: {DB-1: {required: false}, DB-2: {required: false}}"); !rep.Ready {
		t.Error("optional checks must not block", rep.Blockers)
	}
	f = good()
	f.Has.RestoreKeys = false
	if rep, _ := rate(t, f, "verdict: {missingInputBlocks: false}"); !rep.Ready {
		t.Error(rep.Blockers)
	}
}

func TestJSONReportExplainsItself(t *testing.T) {
	f := good()
	f.DB = nil
	rep, m := rate(t, f, "checks: {DB-1: {thresholds: {p99PassMs: 30}}}")
	if x := m["DB-1"]; !x.Blocks || fmt.Sprint(x.Thresholds["p99PassMs"]) != "30" || len(x.Changed) != 1 {
		t.Errorf("DB-1: %+v", x)
	}
	if x := m["OS-5"]; x.Blocks || len(x.Changed) != 0 || x.Thresholds["passMiBps"] == nil {
		t.Errorf("OS-5: %+v", x)
	}
	if !strings.Contains(rep.Caveat(), "1 setting was changed") {
		t.Error(rep.Caveat())
	}
	if _, err := rep.JSON(); err != nil {
		t.Error(err)
	}
}

func TestRedaction(t *testing.T) {
	f := good()
	f.DB.Reach = probe.Reach{Stage: "login", Error: `password "s3/cr+t" rejected at postgres://u:s3%2Fcr%2Bt@h`}
	rep, _ := rate(t, f)
	report.NewRedactor("s3/cr+t").Clean(rep)
	var b strings.Builder
	rep.Text(&b)
	js, _ := rep.JSON()
	if err := rep.HTML(&b); err != nil {
		t.Fatal(err)
	}
	if s := b.String() + string(js); strings.Contains(s, "cr+t") || strings.Contains(s, "cr%2Bt") || !strings.Contains(s, "[hidden]") {
		t.Error("the report shows a secret")
	}
}

func TestShortLoadTestsCannotPass(t *testing.T) {
	g := good()
	g.DB.Steps[1].Seconds = 5
	_, m := rate(t, g, "run: {database: {rampSeconds: 5}, objectStorage: {throughputSeconds: 3}}")
	for _, id := range []string{"DB-2", "OS-5", "OS-6"} {
		if m[id].Status != report.Warn {
			t.Errorf("%s: %s", id, m[id].Status)
		}
	}
	f := good()
	f.DB.Steps[0].Seconds, f.S3.Seconds = 10, 10
	_, m = rate(t, f)
	for _, id := range []string{"DB-1", "OS-4", "OS-7"} {
		if m[id].Status != report.Warn {
			t.Errorf("%s: %s", id, m[id].Status)
		}
	}
}

// A low cap on written data ends a test early, which must count as short. A
// fast store that reaches a generous cap has shown enough.
func TestWriteCapIsNoWayAroundTheLength(t *testing.T) {
	f := good()
	for _, x := range f.Throughput {
		x.WriteCapped, x.WriteSeconds, x.WriteMiBps = true, 2, 400
	}
	if _, m := rate(t, f); m["OS-6"].Status != report.Warn || m["OS-5"].Status != report.Pass {
		t.Errorf("a 2-second write test: %+v", m["OS-6"])
	}
	for _, x := range f.Throughput {
		x.WriteSeconds = 20
	}
	if _, m := rate(t, f); m["OS-6"].Status != report.Pass {
		t.Errorf("a fast store with 24 GB written: %+v", m["OS-6"])
	}
	f = good()
	f.DB.Steps, f.DB.Steps[0].Capped, f.DB.Steps[0].Seconds = f.DB.Steps[:1], true, 40
	f.S3.Capped, f.S3.Seconds = true, 30
	_, m := rate(t, f)
	for _, id := range []string{"DB-1", "DB-2", "OS-4", "OS-7"} {
		if m[id].Status != report.Warn || !strings.Contains(strings.Join(m[id].Notes, " "), "maxWriteGiB") {
			t.Errorf("%s: %+v", id, m[id])
		}
	}
}

func TestAcceptanceCoversOnlyWhatWasAccepted(t *testing.T) {
	slow := func(p99 float64) *Facts {
		f := good()
		f.DB.Steps[0].Latency.P99 = p99
		return f
	}
	entry := func(id, more string) string {
		return "verdict: {acceptedWarnings: [{check: " + id + ", customer: A, materialize: B" + more + "}]}"
	}
	both := func(id, a, b string) string {
		return "verdict: {acceptedWarnings: [{check: " + id + ", customer: A, materialize: B" + a + "}, {check: " + id + ", customer: C, materialize: D" + b + "}]}"
	}
	cert := func(days int, verified bool) *Facts {
		f := good()
		f.S3.Reach.CertExpiry, f.DB.Reach.Verified = f.Now.AddDate(0, 0, days), verified
		return f
	}
	for i, c := range []struct {
		f    *Facts
		id   string
		conf string
		want bool
	}{
		{slow(21), "DB-1", entry("DB-1", ", limits: {p99Ms: 21}"), true},
		{slow(20.5), "DB-1", entry("DB-1", ", limits: {p99Ms: 21}"), true},
		{slow(21.1), "DB-1", entry("DB-1", ", limits: {p99Ms: 21}"), false},
		{slow(4000), "DB-1", entry("DB-1", ", limits: {p99Ms: 21}, farTooSlow: true"), false},
		{slow(4000), "DB-1", entry("DB-1", ", limits: {p99Ms: 5000}"), false},
		{slow(4000), "DB-1", entry("DB-1", ", limits: {p99Ms: 5000}, farTooSlow: true"), true},
		{slow(21), "DB-1", entry("DB-1", ", note: seen"), false}, // no limit was agreed
		{slow(21), "DB-1", entry("DB-1", ", limits: {p50Ms: 21}"), false},
		{cert(20, true), "NW-5", entry("NW-5", ", limits: {daysLeft: 19}"), true},
		{cert(10, true), "NW-5", entry("NW-5", ", limits: {daysLeft: 19}"), false},
		// A second cause needs its own acceptance.
		{cert(20, false), "NW-5", entry("NW-5", ", limits: {daysLeft: 19}"), false},
		{cert(20, false), "NW-5", entry("NW-5", ""), false},
		{cert(20, false), "NW-5", both("NW-5", ", limits: {daysLeft: 19}", ""), true},
		{cert(400, false), "NW-5", entry("NW-5", ", limits: {daysLeft: 19}"), false},
		{cert(400, false), "NW-5", entry("NW-5", ""), true},
	} {
		rep, m := rate(t, c.f, c.conf)
		x := m[c.id]
		if (x.AcceptedBy != "") != c.want || x.Blocks == c.want {
			t.Errorf("case %d: accepted by %q, blocks %v, notes %v", i, x.AcceptedBy, x.Blocks, x.Notes)
		}
		if !c.want && (rep.Ready || !strings.Contains(strings.Join(x.Notes, " "), "does not cover this result")) {
			t.Errorf("case %d: the report does not say why the acceptance is not enough: %v", i, x.Notes)
		}
	}
}

func TestBlank(t *testing.T) {
	c, _ := config.Parse()
	if in, an := Blank(c); len(in) < 10 || len(an) < 30 {
		t.Error("an empty configuration has many blanks", in, an)
	}
	c, err := config.Parse([]byte(goodConfig))
	if err != nil {
		t.Fatal(err)
	}
	if in, an := Blank(c); len(in) > 1 || len(an) > 2 {
		t.Error("a full configuration only lacks the environment ID, the installer and the swap disk, which a run may find by itself", in, an)
	}
	// The same settings in Helm values mean the same thing.
	h, err := config.Parse([]byte("image: {tag: x}\nconfig: {mode: evaluation}"))
	if err != nil || h.Mode != "evaluation" {
		t.Error(err)
	}
}

// Our own speed limits warn by default, can be set to fail, and stand out both
// ways. Anything else wrong in the same checks still fails.
func TestFarTooSlow(t *testing.T) {
	lat := func(p50, p99, mx float64) stats.Summary {
		return stats.Summary{Count: 1000, P50: p50, P99: p99, Max: mx}
	}
	seen := map[string]bool{}
	for i, c := range []struct {
		id   string
		edit func(*Facts)
	}{
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Latency = lat(5, 101, 900) }},
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Latency = lat(1, 2, 1001) }},
		{"DB-2", func(f *Facts) { f.DB.Steps[0].AchievedRate = 700; f.DB.Steps = f.DB.Steps[:1] }},
		{"DB-3", func(f *Facts) { f.DB.RTT.P50 = 10.1 }},
		{"OS-4", func(f *Facts) { f.S3.Get = lat(251, 252, 300) }},
		{"OS-5", func(f *Facts) { f.Throughput = f.Throughput[:1]; f.Throughput[0].ReadMiBps = 199 }},
		{"OS-6", func(f *Facts) { f.Throughput = f.Throughput[:1]; f.Throughput[0].WriteMiBps = 99 }},
		{"OS-12", func(f *Facts) { f.S3.RTT.P50 = 10.1 }},
		{"SW-6", func(f *Facts) { f.Nodes[0].Swap.IOPS, f.Nodes[2].Swap.IOPS = 40000, 19999 }},
		{"NW-3", func(f *Facts) { f.Nodes[0].Peers[0].Gbps = 4.9 }},
		{"NW-4", func(f *Facts) { f.Nodes[0].Peers[0].RTT.P99 = 5.1 }},
	} {
		seen[c.id] = true
		for conf, want := range map[string]report.Status{
			"": report.Warn,
			"checks: {" + c.id + ": {thresholds: {tooSlow: fail}}}": report.Fail,
			"accept": report.Warn,
		} {
			f := good()
			c.edit(f)
			accepting := conf == "accept"
			if accepting { // with exactly what the report says an acceptance needs
				_, m := rate(t, f)
				conf = "verdict: {acceptedWarnings: [{check: " + c.id + ", customer: A, materialize: B, " + m[c.id].AcceptWith + "}]}"
			}
			rep, m := rate(t, f, conf)
			x := m[c.id]
			if accepting != (x.AcceptedBy != "") {
				t.Errorf("case %d %s with %q: accepted by %q, notes %v", i, c.id, conf, x.AcceptedBy, x.Notes)
			}
			if x.Status != want || !x.FarTooSlow || !slices.Contains(rep.FarTooSlow, c.id) {
				t.Errorf("case %d %s with %q: got %s, far too slow %v %v, want %s", i, c.id, conf, x.Status, x.FarTooSlow, rep.FarTooSlow, want)
			}
			if x.Blocks != (x.AcceptedBy == "") {
				t.Errorf("case %d %s with %q: blocks is %v", i, c.id, conf, x.Blocks)
			}
			var text, html strings.Builder
			rep.Text(&text)
			if err := rep.HTML(&html); err != nil {
				t.Fatal(err)
			}
			for _, out := range []string{text.String(), html.String()} {
				if !strings.Contains(out, "Far slower than recommended: ") || !strings.Contains(out, "review this before you install") {
					t.Errorf("case %d %s: the report does not say to have this reviewed", i, c.id)
				}
			}
			if c.id == "SW-6" && !strings.Contains(x.Measured, "19999") {
				t.Errorf("SW-6 must show the slowest node: %s", x.Measured)
			}
		}
	}
	conf, _ := config.Parse()
	for id := range conf.Checks {
		var th map[string]any
		conf.Thresholds(id, &th)
		if _, ok := th["tooSlow"]; ok != seen[id] {
			t.Errorf("%s: has a tooSlow setting: %v, tested here: %v", id, ok, seen[id])
		}
	}
	if rep, _ := rate(t, good(), ""); rep.Review() != "" {
		t.Errorf("nothing is slow, yet: %s", rep.Review())
	}

	for i, c := range []struct {
		id   string
		edit func(*Facts)
		conf string
		want report.Status
	}{
		{"DB-1", func(f *Facts) { f.DB.Steps[0].Latency, f.DB.Steps[0].Errors = lat(5, 101, 900), 1 }, "", report.Fail},
		{"DB-2", func(f *Facts) { f.DB.Steps[0].Errors = 1; f.DB.Steps = f.DB.Steps[:1] }, "", report.Fail},
		{"OS-4", func(f *Facts) { f.S3.Get = lat(1, 2, 10001) }, "", report.Fail},
		{"OS-4", func(f *Facts) { f.S3.Get = stats.Summary{} }, "", report.Fail},
		{"OS-5", func(f *Facts) {
			for _, x := range f.Throughput {
				x.ReadMiBps = 0
			}
		}, "", report.Fail},
		{"OS-6", func(f *Facts) {
			for _, x := range f.Throughput {
				x.WriteMiBps = 0
			}
		}, "", report.Fail},
		// A far too slow result must not hide that something was not measured.
		{"OS-12", func(f *Facts) { f.S3.RTT.P50 = 10.1 }, "answers: {objectStorage: {sameSite: ''}}", report.NotChecked},
		{"SW-6", func(f *Facts) { f.Nodes[0].Swap.IOPS = 1; f.Nodes[1].Swap = &probe.SwapResult{Error: "x"} }, "", report.NotChecked},
	} {
		f := good()
		c.edit(f)
		rep, m := rate(t, f, c.conf)
		if m[c.id].Status != c.want || rep.Ready {
			t.Errorf("hard case %d %s: got %s (%s), want %s", i, c.id, m[c.id].Status, m[c.id].Measured, c.want)
		}
	}
}
