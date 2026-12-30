package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktest "k8s.io/client-go/testing"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/evaluate"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
)

func TestMain(m *testing.M) {
	poll = 5 * time.Millisecond
	os.Exit(m.Run())
}

// testClient is connected to a fake API that holds objs. Created pods are kept
// in the returned list, as Kubernetes would have received them.
func testClient(t *testing.T, conf string, objs ...runtime.Object) (*Client, *fake.Clientset) {
	t.Helper()
	c, err := config.Parse([]byte(conf))
	if err != nil {
		t.Fatal(err)
	}
	cs := fake.NewClientset(objs...)
	k := &Client{cfg: c, cs: cs, Options: Options{Namespace: "mzp", Image: "checker:1", RunID: "abc", Log: t.Logf}}
	k.dyn = dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{certGVR: "CertificateList", issuerGVR: "IssuerList"})
	return k, cs
}

func deny(cs *fake.Clientset, verb, res, ns string) {
	cs.PrependReactor(verb, res, func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() != ns {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: res}, "", errors.New("not allowed"))
	})
}

func node(name string, edit ...func(*corev1.Node)) *corev1.Node {
	size := corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("16"), corev1.ResourceMemory: resource.MustParse("128Gi")}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"kubernetes.io/os": "linux"}},
		Status: corev1.NodeStatus{Capacity: size, Allocatable: size, Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	for _, e := range edit {
		e(n)
	}
	return n
}

func label(k, v string) func(*corev1.Node) { return func(n *corev1.Node) { n.Labels[k] = v } }
func taint(k, v string) func(*corev1.Node) {
	return func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: k, Value: v, Effect: corev1.TaintEffectNoSchedule})
	}
}
func cordon(n *corev1.Node) {
	n.Spec.Unschedulable = true
	taint("node.kubernetes.io/unschedulable", "")(n)
}
func notReady(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse }

func TestWhichNodesCount(t *testing.T) {
	mz := label("mz", "true")
	server := func(n *corev1.Node) { // an RKE2 server: a control-plane node without a taint
		label("node-role.kubernetes.io/control-plane", "true")(n)
		label("node-role.kubernetes.io/etcd", "true")(n)
	}
	for name, c := range map[string]struct {
		conf               string
		nodes              []runtime.Object
		target, unusable   []string
		leftOut, openPlane []string
	}{
		"labelled nodes that cannot be used are not forgotten": {
			conf:     "inputs: {nodeSelector: {mz: 'true'}}",
			nodes:    []runtime.Object{node("a", mz), node("b", mz, cordon), node("c", mz, taint("team", "x")), node("d", mz, notReady), node("e")},
			target:   []string{"a"},
			unusable: []string{"b", "c", "d"},
		},
		"control-plane nodes are left out": {
			nodes:  []runtime.Object{node("s1", server), node("s2", server, taint("node-role.kubernetes.io/etcd", "true")), node("w1"), node("w2")},
			target: []string{"w1", "w2"}, leftOut: []string{"s1", "s2"}, openPlane: []string{"s1"},
		},
		"unless a selector chooses them": {
			conf:   "inputs: {nodeSelector: {node-role.kubernetes.io/control-plane: 'true'}}",
			nodes:  []runtime.Object{node("s1", server), node("w1")},
			target: []string{"s1"},
		},
		"or a toleration does": {
			conf:   "inputs: {tolerations: [{key: node-role.kubernetes.io/control-plane, operator: Exists}]}",
			nodes:  []runtime.Object{node("s1", server, taint("node-role.kubernetes.io/control-plane", "")), node("w1")},
			target: []string{"s1", "w1"},
		},
		"a broad selector does not claim a tainted control plane": {
			conf:   "inputs: {nodeSelector: {kubernetes.io/os: linux}}",
			nodes:  []runtime.Object{node("s1", server, taint("node-role.kubernetes.io/control-plane", "")), node("w1")},
			target: []string{"w1"}, leftOut: []string{"s1"},
		},
		"without a selector, nodes reserved for others do not count, cordoned ones do": {
			nodes:  []runtime.Object{node("a"), node("gpu", taint("gpu", "")), node("c", cordon)},
			target: []string{"a"}, leftOut: []string{"gpu"}, unusable: []string{"c"},
		},
	} {
		k, _ := testClient(t, c.conf, c.nodes...)
		f := k.Facts(context.Background(), &probe.Secrets{})
		got := map[string][]string{}
		for _, n := range f.Nodes {
			for what, on := range map[string]bool{"target": n.Target, "unusable": n.Unusable != "", "left out": n.LeftOut != "", "open plane": n.OpenControlPlane} {
				if on {
					got[what] = append(got[what], n.Name)
				}
			}
			if n.Selected != (n.Target || n.Unusable != "") {
				t.Errorf("%s: %+v", name, n)
			}
		}
		for what, want := range map[string][]string{"target": c.target, "unusable": c.unusable, "left out": c.leftOut, "open plane": c.openPlane} {
			slices.Sort(got[what])
			if !slices.Equal(got[what], want) {
				t.Errorf("%s: %s nodes are %v, want %v", name, what, got[what], want)
			}
		}
	}
}

func TestPodsThatCannotBeListedOnlyHideFreeCapacity(t *testing.T) {
	k, cs := testClient(t, "", node("a"), node("b"))
	deny(cs, "list", "pods", metav1.NamespaceAll)
	f := k.Facts(context.Background(), &probe.Secrets{})
	if len(f.Nodes) != 2 || !f.Nodes[0].Target || f.NodesErr != "" || !strings.Contains(f.PodsErr, "not allowed") {
		t.Errorf("%+v", f)
	}
}

func TestOldFailedPodsAreIgnored(t *testing.T) {
	pod := func(name string, phase corev1.PodPhase, owned bool) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system"}, Status: corev1.PodStatus{Phase: phase}}
		if owned {
			p.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "x", Controller: ptr(true)}}
		}
		return p
	}
	k, _ := testClient(t, "", node("a"), pod("evicted", corev1.PodFailed, true), pod("dns", corev1.PodRunning, true), pod("alone", corev1.PodFailed, false), pod("stuck", corev1.PodPending, true))
	state := map[string]bool{}
	for _, p := range k.Facts(context.Background(), &probe.Secrets{}).SystemPods {
		state[p.Name] = p.Running
	}
	if len(state) != 3 || !state["kube-system/dns"] || state["kube-system/alone"] || state["kube-system/stuck"] {
		t.Errorf("%v", state)
	}
}

func TestInstallerRights(t *testing.T) {
	for name, c := range map[string]struct {
		may     []string
		missing int
		unsure  bool
	}{
		"cluster administrator": {may: []string{"* *"}},
		"can create and grant":  {may: []string{"create customresourcedefinitions", "create clusterroles", "create clusterrolebindings", "create namespaces", "escalate clusterroles", "bind clusterroles"}},
		"can only create":       {may: []string{"create customresourcedefinitions", "create clusterroles", "create clusterrolebindings", "create namespaces"}, unsure: true},
		"nothing":               {missing: 4, unsure: true},
	} {
		k, cs := testClient(t, "inputs: {installer: {user: ana}}", node("a"))
		cs.PrependReactor("create", "subjectaccessreviews", func(a ktest.Action) (bool, runtime.Object, error) {
			r := a.(ktest.CreateAction).GetObject().(*authv1.SubjectAccessReview)
			r.Status.Allowed = slices.Contains(c.may, r.Spec.ResourceAttributes.Verb+" "+r.Spec.ResourceAttributes.Resource)
			return true, r, nil
		})
		if f := k.Facts(context.Background(), &probe.Secrets{}); !f.RightsKnown || len(f.RightsMissing) != c.missing || f.RightsMayNotGrant != c.unsure {
			t.Errorf("%s: %+v", name, f)
		}
	}
}

// play makes every created pod reach the given status and answer with a log.
func play(cs *fake.Clientset, status corev1.PodStatus, log string) (created func() []*corev1.Pod) {
	var mu sync.Mutex
	var seen []*corev1.Pod
	cs.PrependReactor("create", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
		p := a.(ktest.CreateAction).GetObject().(*corev1.Pod)
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, p.DeepCopy())
		p.Status = status
		return false, nil, nil
	})
	cs.PrependReactor("get", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		opts := a.(ktest.GenericAction).GetValue().(*corev1.PodLogOptions)
		if opts.Container != probeName {
			return true, nil, errors.New("a container name must be specified")
		}
		return true, &runtime.Unknown{Raw: []byte(log)}, nil
	})
	return func() []*corev1.Pod { mu.Lock(); defer mu.Unlock(); return seen }
}

func ended(name string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}}}
}

func running(name string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
}

var sidecar = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1", ContainerStatuses: []corev1.ContainerStatus{running("istio-proxy"), ended(probeName)}}

func TestAddedContainersDoNotGetInTheWay(t *testing.T) {
	k, cs := testClient(t, "run: {podStartTimeoutSeconds: 2}")
	play(cs, sidecar, "hello\n"+ResultPrefix+`{"memTotalKiB": 7}`+"\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	nodes := []evaluate.Node{{Name: "a"}}
	if k.Inspect(ctx, nodes); nodes[0].Facts == nil || nodes[0].Facts.MemTotalKiB != 7 {
		t.Errorf("%+v", nodes[0])
	}
	if l, _ := cs.CoreV1().Pods("mzp").List(ctx, metav1.ListOptions{}); len(l.Items) != 0 {
		t.Error("the test pod was left behind")
	}

	k, cs = testClient(t, "run: {imagePullTimeoutSeconds: 1}")
	play(cs, corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{running("istio-proxy"), {Name: "image-0", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "denied"}}}}}, "")
	nodes = []evaluate.Node{{Name: "a"}}
	if k.Images(ctx, nodes, []string{"x:1"}); len(nodes[0].Images) != 1 || nodes[0].Images[0].OK {
		t.Errorf("the proxy's state was taken for that of the image: %+v", nodes[0])
	}
}

func TestEveryPodIsShapedByTheSettings(t *testing.T) {
	k, cs := testClient(t, "run: {podStartTimeoutSeconds: 1, imagePullTimeoutSeconds: 1, probe: {cpuLimit: '2'}, bandwidthSeconds: 1}")
	k.PodLabels = map[string]string{"team": "data", runLabel: "mine"}
	k.PodAnnotations = map[string]string{"note": "x"}
	k.PullPolicy = "Always"
	k.SecretName = "mz-preflight"
	status := sidecar
	status.ContainerStatuses = append(status.ContainerStatuses, ended("image-0"))
	created := play(cs, status, ResultPrefix+"null")
	ctx := context.Background()
	if err := k.Prepare(ctx, &probe.Secrets{MetadataURL: "postgres://u:hunter2@h/d"}, probe.Spec{RunID: "abc"}); err != nil {
		t.Fatal(err)
	}
	nodes := []evaluate.Node{{Name: "a"}, {Name: "b"}}
	k.Inspect(ctx, nodes)
	k.Network(ctx, nodes)
	k.Images(ctx, nodes, []string{"x:1"})
	k.Swap(ctx, nodes)
	k.Database(ctx, "a")
	k.ObjectStore(ctx, "a")
	k.Throughput(ctx, nodes)

	if l, _ := cs.CoreV1().Secrets("mzp").List(ctx, metav1.ListOptions{}); len(l.Items) != 0 {
		t.Error("the credentials were copied although the pods can use the original")
	}
	probes := map[string]bool{}
	for _, p := range created() {
		if p.Labels["team"] != "data" || p.Labels[runLabel] != "abc" || p.Annotations["note"] != "x" {
			t.Errorf("%s: labels %v, annotations %v", p.Name, p.Labels, p.Annotations)
		}
		b, _ := json.Marshal(p)
		if strings.Contains(string(b), "hunter2") {
			t.Errorf("%s shows a credential", p.Name)
		}
		var keys []string
		for _, v := range p.Spec.Volumes {
			if v.Secret != nil {
				if len(v.Secret.Items) == 0 || v.Secret.SecretName != "mz-preflight" {
					t.Errorf("%s mounts the whole secret", p.Name)
				}
				for _, i := range v.Secret.Items {
					keys = append(keys, i.Key)
				}
			}
		}
		c := p.Spec.Containers[0]
		for _, l := range []corev1.ResourceList{c.Resources.Requests, c.Resources.Limits} {
			if l.Memory().IsZero() || l.Cpu().IsZero() {
				t.Errorf("%s: resources %v", p.Name, c.Resources)
			}
		}
		if c.Name != probeName {
			if len(keys) != 0 {
				t.Errorf("%s gets %v", p.Name, keys)
			}
			continue
		}
		probes[c.Args[1]] = true
		if c.ImagePullPolicy != "Always" || c.Env[0].Name != PlanEnv {
			t.Errorf("%s: %s %v", p.Name, c.ImagePullPolicy, c.Env)
		}
		want := map[string][]string{
			"node":         {"metadata-database-url", "object-store-url", "ca-bundle.pem"},
			"database":     {"metadata-database-url", "ca-bundle.pem"},
			"object-store": {"object-store-url", "restore-access-key-id", "restore-secret-access-key", "ca-bundle.pem"},
			"throughput":   {"object-store-url", "restore-access-key-id", "restore-secret-access-key", "ca-bundle.pem"},
		}[c.Args[1]] // serve, peers and swap get nothing
		if !slices.Equal(keys, want) {
			t.Errorf("%s gets %v, want %v", c.Args[1], keys, want)
		}
	}
	if len(probes) != 7 {
		t.Errorf("only saw %v", probes)
	}
}

func TestCredentialsAreCopiedOnlyOutsideTheCluster(t *testing.T) {
	k, cs := testClient(t, "", &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "mzp"}})
	ctx := context.Background()
	if err := k.Prepare(ctx, &probe.Secrets{MetadataURL: "a", LicenseKey: "l", AdminPassword: "p"}, probe.Spec{}); err != nil {
		t.Fatal(err)
	}
	l, _ := cs.CoreV1().Secrets("mzp").List(ctx, metav1.ListOptions{})
	if len(l.Items) != 1 || len(l.Items[0].Data) != 1 || l.Items[0].Data["metadata-database-url"] == nil {
		t.Fatalf("%+v", l.Items)
	}
	if notes := k.Finish(); len(notes) != 0 {
		t.Error(notes)
	}
	if l, _ = cs.CoreV1().Secrets("mzp").List(ctx, metav1.ListOptions{}); len(l.Items) != 0 {
		t.Error("the copy was left behind")
	}
}

func TestCertificateUsesTheConfiguredIssuer(t *testing.T) {
	for name, c := range map[string]struct {
		conf, ns, issuer string
		unknown, none    bool
	}{
		"cluster issuer":       {conf: "inputs: {certificateIssuer: {kind: ClusterIssuer, name: ca}}", ns: "mzp", issuer: "ClusterIssuer ca"},
		"issuer elsewhere":     {conf: "inputs: {instanceNamespace: mz, certificateIssuer: {kind: Issuer, name: ca}}", ns: "mz", issuer: "Issuer ca"},
		"issuer, no namespace": {conf: "inputs: {certificateIssuer: {kind: Issuer, name: ca}}", unknown: true},
		"nothing named":        {ns: "mzp"},
		"own certificate":      {conf: "inputs: {tlsSecret: x}", none: true},
	} {
		k, cs := testClient(t, c.conf)
		cs.Resources = []*metav1.APIResourceList{{GroupVersion: "cert-manager.io/v1"}}
		var ns, issuer string
		k.dyn.(*dynfake.FakeDynamicClient).PrependReactor("create", "certificates", func(a ktest.Action) (bool, runtime.Object, error) {
			u := a.(ktest.CreateAction).GetObject().(*unstructured.Unstructured)
			ns = a.GetNamespace()
			issuer, _, _ = unstructured.NestedString(u.Object, "spec", "issuerRef", "name")
			unstructured.SetNestedSlice(u.Object, []any{map[string]any{"type": "Ready", "status": "True"}}, "status", "conditions")
			return false, nil, nil
		})
		f := &evaluate.Kube{}
		k.Certificate(context.Background(), f)
		if f.CertIssued == (c.unknown || c.none) || f.CertUnknown != c.unknown || f.CertIssuer != c.issuer || ns != c.ns || !f.CertManager {
			t.Errorf("%s: in %q with %q: %+v", name, ns, issuer, f)
		}
		if left, _ := k.dyn.Resource(certGVR).List(context.Background(), metav1.ListOptions{}); len(left.Items) != 0 || len(k.notes) != 0 {
			t.Errorf("%s: left %d certificates, notes %v", name, len(left.Items), k.notes)
		}
	}
}

func TestConnect(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBECONFIG", "")
	dir := t.TempDir()
	write := func(name, server string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(`{apiVersion: v1, kind: Config, current-context: lab, contexts: [{name: lab, context: {cluster: c, user: u}}],
clusters: [{name: c, cluster: {server: "`+server+`"}}], users: [{name: u, user: {token: hunter2}}]}`), 0o600)
		return p
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"major":"1","minor":"36","gitVersion":"v1.36.0"}`))
	}))
	defer api.Close()
	var logged string
	try := func(kubeconfig string) error {
		logged = ""
		c, _ := config.Parse()
		_, err := Connect(context.Background(), c, Options{Kubeconfig: kubeconfig, Log: func(f string, a ...any) { logged += strings.TrimSpace(f) }})
		return err
	}
	if err := try(""); !errors.Is(err, ErrNone) {
		t.Errorf("no kubeconfig anywhere: %v", err)
	}
	if err := try(write("good", api.URL)); err != nil || logged == "" {
		t.Errorf("a good one: %v, logged %q", err, logged)
	}
	os.WriteFile(filepath.Join(dir, "broken"), []byte("{"), 0o600)
	os.WriteFile(filepath.Join(dir, "empty"), nil, 0o600)
	for _, name := range []string{"missing", "broken", "empty"} {
		if err := try(filepath.Join(dir, name)); err == nil || errors.Is(err, ErrNone) || !strings.Contains(err.Error(), "kubeconfig") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := try(write("gone", "http://127.0.0.1:1")); err == nil || errors.Is(err, ErrNone) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a cluster that does not answer: %v", err)
	}
	t.Setenv("KUBECONFIG", filepath.Join(dir, "missing"))
	if err := try(""); err == nil || errors.Is(err, ErrNone) {
		t.Errorf("KUBECONFIG names a missing file: %v", err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "1")
	if err := try(""); err == nil || errors.Is(err, ErrNone) {
		t.Errorf("a pod that cannot use its API: %v", err)
	}
}
