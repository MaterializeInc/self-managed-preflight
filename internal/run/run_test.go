package run

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/MaterializeInc/self-managed-preflight/internal/cluster"
	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
	"github.com/MaterializeInc/self-managed-preflight/internal/report"
)

// api is a Kubernetes API that knows its version and stores ConfigMaps, and
// refuses everything else.
type api struct {
	mu       sync.Mutex
	reports  []string // each report.json that was stored
	noSaving bool
	podTries atomic.Int64
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", r.Header.Get("Content-Type")) // for echoes
	body, _ := io.ReadAll(r.Body)
	if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/pods") {
		a.podTries.Add(1)
	}
	switch {
	case r.URL.Path == "/version":
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"major":"1","minor":"36","gitVersion":"v1.36.0"}`)
	case strings.Contains(r.URL.Path, "/configmaps") && !a.noSaving:
		obj, _, err := scheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
		cm, ok := obj.(*corev1.ConfigMap)
		if !ok {
			http.Error(w, fmt.Sprint(err), 400)
			return
		}
		a.mu.Lock()
		a.reports = append(a.reports, cm.Data["report.json"])
		a.mu.Unlock()
		w.Write(body)
	case strings.HasSuffix(r.URL.Path, "/namespaces/mzp"):
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"kind":"Namespace","apiVersion":"v1","metadata":{"name":"mzp"}}`)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/secrets"):
		w.Write(body)
	default:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(403)
		io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","message":"not allowed","code":403}`)
	}
}

func setup(t *testing.T, server string) (*config.Config, *probe.Secrets, Options, *atomic.Int64) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBECONFIG", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	c, err := config.Parse([]byte("run: {database: {durationSeconds: 1, rampSeconds: 1}}"))
	if err != nil {
		t.Fatal(err)
	}
	// Counts connections that would only be made by a test from this machine.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var hits atomic.Int64
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			c.Close()
		}
	}()
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	os.WriteFile(kc, []byte(`{apiVersion: v1, kind: Config, current-context: lab, contexts: [{name: lab, context: {cluster: c}}], clusters: [{name: c, cluster: {server: "`+server+`"}}]}`), 0o600)
	s := &probe.Secrets{MetadataURL: "postgres://u:hunter2@" + l.Addr().String() + "/d?sslmode=disable"}
	return c, s, Options{OutputDir: t.TempDir(), RunName: "preflight-1", Cluster: cluster.Options{Kubeconfig: kc, Namespace: "mzp", Image: "x"}}, &hits
}

func saved(t *testing.T, js string) (r report.Report) {
	t.Helper()
	if err := json.Unmarshal([]byte(js), &r); err != nil {
		t.Fatalf("%v in %q", err, js)
	}
	return
}

func TestUnusableClusterStopsTheRun(t *testing.T) {
	for name, edit := range map[string]func(*Options){
		"no answer":    func(*Options) {},
		"missing file": func(o *Options) { o.Cluster.Kubeconfig += "x" },
		"cannot save":  func(o *Options) { o.Cluster.Kubeconfig, o.ConfigMap = "", "r" },
	} {
		c, s, o, hits := setup(t, "http://127.0.0.1:1")
		edit(&o)
		if _, err := Run(context.Background(), c, s, o); err == nil || !strings.Contains(err.Error(), "nothing was tested") {
			t.Errorf("%s: %v", name, err)
		}
		if hits.Load() != 0 {
			t.Errorf("%s: the database was tested from this machine", name)
		}
	}
}

func TestReportThatCannotBeSavedStopsTheRun(t *testing.T) {
	a := &api{noSaving: true}
	srv := httptest.NewServer(a)
	defer srv.Close()
	c, s, o, _ := setup(t, srv.URL)
	o.ConfigMap = "r"
	if _, err := Run(context.Background(), c, s, o); err == nil || a.podTries.Load() != 0 {
		t.Errorf("%v, %d test pods", err, a.podTries.Load())
	}
}

// The stored report says that the run is not over until it is. Being unable to
// list nodes does not stop the load tests.
func TestReportIsMarkedUntilTheRunIsOver(t *testing.T) {
	a := &api{}
	srv := httptest.NewServer(a)
	defer srv.Close()
	c, s, o, hits := setup(t, srv.URL)
	o.ConfigMap = "r"
	os.WriteFile(filepath.Join(o.OutputDir, "report.json"), []byte(`{"verdict":"READY"}`), 0o644)
	if ready, err := Run(context.Background(), c, s, o); err != nil || ready {
		t.Fatal(ready, err)
	}
	if len(a.reports) != 2 {
		t.Fatalf("stored %d times", len(a.reports))
	}
	first, last := saved(t, a.reports[0]), saved(t, a.reports[1])
	if first.Verdict != report.InProgress || first.Ready || first.RunID != last.RunID || first.RunName != "preflight-1" {
		t.Errorf("at the start: %+v", first)
	}
	if last.Verdict != "NOT READY" || last.Finished.IsZero() || len(last.Components) == 0 {
		t.Errorf("at the end: %+v", last)
	}
	b, _ := os.ReadFile(filepath.Join(o.OutputDir, "report.json"))
	if saved(t, string(b)).RunID != last.RunID {
		t.Error("the output directory holds another report")
	}
	if a.podTries.Load() == 0 || hits.Load() != 0 {
		t.Errorf("the database test should be tried in the cluster: %d pods, %d local connections", a.podTries.Load(), hits.Load())
	}
}

func TestLocalRunOnlyWithoutAnyCluster(t *testing.T) {
	c, s, o, hits := setup(t, "")
	o.Cluster.Kubeconfig = ""
	if ready, err := Run(context.Background(), c, s, o); err != nil || ready || hits.Load() == 0 {
		t.Errorf("%v %v, %d connections", ready, err, hits.Load())
	}
}

func TestWritesIsDisclosed(t *testing.T) {
	c, _ := config.Parse()
	if w := Writes(c); !strings.Contains(w, "about 6.8 GiB of write-ahead log") || !strings.Contains(w, "40 GiB in the object store") {
		t.Error(w)
	}
}
