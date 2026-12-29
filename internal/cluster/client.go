// Package cluster reads the state of a Kubernetes cluster and runs
// short-lived test pods in it.
package cluster

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
)

const (
	runLabel = "preflight.materialize.com/run"
	appLabel = "app.kubernetes.io/name"
	appName  = "mz-preflight"
	// ResultPrefix marks the one line of a pod's log that holds its result.
	ResultPrefix = "MZ-PREFLIGHT-RESULT "
	mountDir     = "/etc/mz-preflight"
	nsFile       = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

type Options struct {
	Kubeconfig, Namespace, Image string
	ImagePullSecrets             []string
	RunID                        string
	Log                          func(string, ...any)
}

type Client struct {
	Options
	InCluster bool
	cs        kubernetes.Interface
	dyn       dynamic.Interface
	cfg       *config.Config
	owner     []metav1.OwnerReference
	madeNS    bool
	secret    string
}

// Connect finds a cluster: the one this pod runs in, or a kubeconfig.
func Connect(ctx context.Context, c *config.Config, o Options) (*Client, error) {
	k := &Client{Options: o, cfg: c}
	var rc *rest.Config
	var err error
	if o.Kubeconfig == "" {
		if rc, err = rest.InClusterConfig(); err == nil {
			k.InCluster = true
		} else if !errors.Is(err, rest.ErrNotInCluster) {
			return nil, err
		}
	}
	if rc == nil {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		rules.ExplicitPath = o.Kubeconfig
		rc, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
		if err != nil {
			return nil, errors.New("no cluster connection: not running in a pod, and no usable kubeconfig was given")
		}
	}
	rc.QPS, rc.Burst = 50, 100
	if k.cs, err = kubernetes.NewForConfig(rc); err != nil {
		return nil, err
	}
	if k.dyn, err = dynamic.NewForConfig(rc); err != nil {
		return nil, err
	}
	if k.Namespace == "" && k.InCluster {
		b, err := os.ReadFile(nsFile)
		if err != nil {
			return nil, err
		}
		k.Namespace = strings.TrimSpace(string(b))
	}
	if k.Namespace == "" {
		k.Namespace = "mz-preflight"
	}
	if _, err := k.cs.Discovery().ServerVersion(); err != nil {
		return nil, fmt.Errorf("the Kubernetes API could not be reached: %w", err)
	}
	return k, nil
}

// Prepare creates what the test pods need: a namespace if it is missing, and
// a short-lived secret with the credentials and the test plan.
func (k *Client) Prepare(ctx context.Context, s *probe.Secrets, spec probe.Spec) error {
	if !k.InCluster {
		_, err := k.cs.CoreV1().Namespaces().Get(ctx, k.Namespace, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			_, err = k.cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: k.Namespace, Labels: map[string]string{appLabel: appName}}}, metav1.CreateOptions{})
			k.madeNS = err == nil
		}
		if err != nil {
			return err
		}
	} else if name, err := os.Hostname(); err == nil {
		// Test objects belong to this pod, so Kubernetes removes them if it dies.
		if p, err := k.cs.CoreV1().Pods(k.Namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
			k.owner = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: p.Name, UID: p.UID}}
		}
	}
	data := s.ForProbe()
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	data["spec.json"] = b
	name := probe.ScratchPrefix + k.RunID
	_, err = k.cs.CoreV1().Secrets(k.Namespace).Create(ctx, &corev1.Secret{ObjectMeta: k.meta(name), Data: data}, metav1.CreateOptions{})
	if err == nil {
		k.secret = name
	}
	return err
}

// Finish removes everything this run made in the cluster.
func (k *Client) Finish() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var notes []string
	note := func(what string, err error) {
		if err != nil && !apierrors.IsNotFound(err) {
			notes = append(notes, fmt.Sprintf("%s in namespace %s could not be removed: %v", what, k.Namespace, err))
		}
	}
	sel := metav1.ListOptions{LabelSelector: runLabel + "=" + k.RunID}
	if l, err := k.cs.CoreV1().Pods(k.Namespace).List(ctx, sel); err != nil {
		note("Test pods", err)
	} else {
		for _, p := range l.Items {
			note("Pod "+p.Name, k.cs.CoreV1().Pods(k.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{}))
		}
	}
	if k.secret != "" {
		note("Secret "+k.secret, k.cs.CoreV1().Secrets(k.Namespace).Delete(ctx, k.secret, metav1.DeleteOptions{}))
	}
	if k.madeNS {
		note("Namespace "+k.Namespace, k.cs.CoreV1().Namespaces().Delete(ctx, k.Namespace, metav1.DeleteOptions{}))
	}
	return notes
}

func (k *Client) meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, OwnerReferences: k.owner, Labels: map[string]string{appLabel: appName, runLabel: k.RunID}}
}

// SaveReport stores the finished report in a ConfigMap, so it can be fetched
// after the job is done.
func (k *Client) SaveReport(ctx context.Context, name string, files map[string]string) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{appLabel: appName}}, Data: files}
	_, err := k.cs.CoreV1().ConfigMaps(k.Namespace).Update(ctx, cm, metav1.UpdateOptions{})
	if apierrors.IsNotFound(err) {
		_, err = k.cs.CoreV1().ConfigMaps(k.Namespace).Create(ctx, cm, metav1.CreateOptions{})
	}
	return err
}

type podOpts struct {
	name       string
	node       string
	args       []string
	deadline   time.Duration
	memRequest string
	memLimit   string
	hostPath   string
	noSecrets  bool
}

func (k *Client) pod(o podOpts) (*corev1.Pod, error) {
	pr := k.cfg.Run.Probe
	if o.memRequest == "" {
		o.memRequest, o.memLimit = pr.MemoryRequest, pr.MemoryLimit
	}
	req := corev1.ResourceList{}
	lim := corev1.ResourceList{}
	for _, x := range []struct {
		l    corev1.ResourceList
		n    corev1.ResourceName
		v, s string
	}{{req, corev1.ResourceCPU, pr.CPURequest, "cpuRequest"}, {req, corev1.ResourceMemory, o.memRequest, "memoryRequest"}, {lim, corev1.ResourceMemory, o.memLimit, "memoryLimit"}} {
		q, err := resource.ParseQuantity(x.v)
		if err != nil {
			return nil, fmt.Errorf("run.probe.%s: %q is not a Kubernetes quantity", x.s, x.v)
		}
		x.l[x.n] = q
	}
	c := corev1.Container{
		Name: "probe", Image: k.Image, Args: append([]string{"probe"}, o.args...),
		Resources:       corev1.ResourceRequirements{Requests: req, Limits: lim},
		SecurityContext: locked(),
		VolumeMounts:    []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}, {Name: "plan", MountPath: mountDir, ReadOnly: true}},
	}
	p := k.basePod(o.name, o.node, []corev1.Container{c})
	p.Spec.Volumes = []corev1.Volume{
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		{Name: "plan", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: k.secret}}},
	}
	if o.hostPath != "" {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "swapdisk", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: o.hostPath}}})
		p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "swapdisk", MountPath: "/swapdisk"})
	}
	secs := int64(o.deadline.Seconds())
	p.Spec.ActiveDeadlineSeconds = &secs
	return p, nil
}

func ptr[T any](v T) *T { return &v }

func locked() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false), ReadOnlyRootFilesystem: ptr(true), RunAsNonRoot: ptr(true),
		Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

func (k *Client) basePod(name, node string, cs []corev1.Container) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: k.meta(probe.ScratchPrefix + k.RunID + "-" + name)}
	p.Spec = corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: ptr(false),
		EnableServiceLinks: ptr(false), TerminationGracePeriodSeconds: ptr(int64(150)),
		SecurityContext: &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers:      cs, Tolerations: tolerations(k.cfg.Inputs.Tolerations), NodeSelector: k.cfg.Inputs.NodeSelector,
		// Ask the scheduler for the node, so that taints and free capacity count.
		Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}}}}},
	}
	for _, s := range append(append([]string{}, k.ImagePullSecrets...), k.cfg.Inputs.ImagePullSecrets...) {
		p.Spec.ImagePullSecrets = append(p.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: s})
	}
	return p
}

func tolerations(in []config.Toleration) (out []corev1.Toleration) {
	for _, t := range in {
		out = append(out, corev1.Toleration{Key: t.Key, Operator: corev1.TolerationOperator(t.Operator), Value: t.Value, Effect: corev1.TaintEffect(t.Effect), TolerationSeconds: t.TolerationSeconds})
	}
	return
}

// problem explains why a pod is not running yet.
func problem(p *corev1.Pod) string {
	for _, s := range p.Status.ContainerStatuses {
		if w := s.State.Waiting; w != nil && w.Reason != "ContainerCreating" && w.Reason != "PodInitializing" {
			return strings.TrimSpace(w.Reason + " " + w.Message)
		}
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return "it could not be scheduled: " + c.Message
		}
	}
	return "it did not start in time"
}

// start creates a pod and waits until it runs or has finished.
func (k *Client) start(ctx context.Context, p *corev1.Pod) (*corev1.Pod, error) {
	if k.Image == "" {
		return nil, errors.New("no image was given for the test pods")
	}
	if _, err := k.cs.CoreV1().Pods(k.Namespace).Create(ctx, p, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("a test pod could not be created: %w", err)
	}
	limit := time.Now().Add(time.Duration(k.cfg.Run.PodStartTimeoutSeconds) * time.Second)
	var last *corev1.Pod
	for {
		cur, err := k.cs.CoreV1().Pods(k.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
		if ctx.Err() != nil {
			return last, ctx.Err()
		}
		if err == nil {
			if last = cur; cur.Status.Phase != corev1.PodPending {
				return cur, nil
			}
		} else if apierrors.IsNotFound(err) {
			return last, errors.New("the test pod was removed by something else")
		}
		if time.Now().After(limit) {
			if last == nil {
				return nil, err
			}
			return last, errors.New("a test pod did not start: " + problem(last))
		}
		time.Sleep(time.Second)
	}
}

func (k *Client) remove(p *corev1.Pod, wait bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 170*time.Second)
	defer cancel()
	k.cs.CoreV1().Pods(k.Namespace).Delete(ctx, p.Name, metav1.DeleteOptions{})
	for wait && ctx.Err() == nil {
		if _, err := k.cs.CoreV1().Pods(k.Namespace).Get(ctx, p.Name, metav1.GetOptions{}); apierrors.IsNotFound(err) {
			return
		}
		time.Sleep(time.Second)
	}
}

// run executes one probe to the end and decodes its result into out.
func (k *Client) run(ctx context.Context, o podOpts, out any) error {
	p, err := k.pod(o)
	if err != nil {
		return err
	}
	started, err := k.start(ctx, p)
	if err != nil {
		k.remove(p, ctx.Err() != nil)
		return err
	}
	// Follow the log for progress only. The result is read once it is done.
	fctx, stop := context.WithCancel(ctx)
	defer stop()
	go k.follow(fctx, p.Name)
	misses := 0
	for started.Status.Phase == corev1.PodRunning {
		time.Sleep(time.Second)
		cur, err := k.cs.CoreV1().Pods(k.Namespace).Get(ctx, p.Name, metav1.GetOptions{})
		if ctx.Err() != nil {
			k.remove(p, true) // waits, so the probe can remove its test data
			return ctx.Err()
		}
		if err != nil {
			if misses++; apierrors.IsNotFound(err) || misses > 120 {
				return fmt.Errorf("lost track of a test pod: %w", err)
			}
			continue
		}
		misses, started = 0, cur
	}
	defer k.remove(p, false)
	b, err := k.cs.CoreV1().Pods(k.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{}).DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("a test pod's result could not be read: %w", err)
	}
	lines := strings.Split(string(b), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s, ok := strings.CutPrefix(lines[i], ResultPrefix); ok {
			return json.Unmarshal([]byte(s), out)
		}
	}
	why := string(started.Status.Reason)
	for _, s := range started.Status.ContainerStatuses {
		if t := s.State.Terminated; t != nil {
			why = fmt.Sprintf("%s, exit code %d", t.Reason, t.ExitCode)
		}
	}
	return fmt.Errorf("a test pod ended without a result (%s)", why)
}

func (k *Client) follow(ctx context.Context, pod string) {
	s, err := k.cs.CoreV1().Pods(k.Namespace).GetLogs(pod, &corev1.PodLogOptions{Follow: true}).Stream(ctx)
	if err != nil {
		return
	}
	defer s.Close()
	sc := bufio.NewScanner(s)
	sc.Buffer(nil, 8<<20)
	for sc.Scan() {
		if !strings.HasPrefix(sc.Text(), ResultPrefix) {
			k.Log("%s", sc.Text())
		}
	}
}
