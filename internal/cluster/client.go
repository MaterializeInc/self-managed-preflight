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
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
)

const (
	runLabel = "preflight.materialize.com/run"
	appLabel = "app.kubernetes.io/name"
	appName  = "mz-preflight"
	// ResultPrefix marks the one line of a pod's log that holds its result.
	ResultPrefix = "MZ-PREFLIGHT-RESULT "
	// MountDir is where a test pod finds the credentials it needs, and PlanEnv
	// holds what it has to do.
	MountDir = "/etc/mz-preflight"
	PlanEnv  = "PREFLIGHT_PLAN"
	// CertSecret holds the test certificate for as long as K8-6 takes. The name
	// is fixed, so that the chart can limit the right to delete it to this one.
	CertSecret = "mz-preflight-test-cert"
	probeName  = "probe"
	nsFile     = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

type Options struct {
	Kubeconfig, Namespace, Image string
	ImagePullSecrets             []string
	PullPolicy                   string            // for Image
	PodLabels, PodAnnotations    map[string]string // added to every test pod
	// SecretName is the Kubernetes Secret in Namespace that already holds the
	// credentials. Without it, they are copied into one for the length of the run.
	SecretName string
	RunID      string
	Log        func(string, ...any)
}

type Client struct {
	Options
	InCluster bool
	Where     string // which cluster this is, for people
	cs        kubernetes.Interface
	dyn       dynamic.Interface
	cfg       *config.Config
	owner     []metav1.OwnerReference
	madeNS    bool
	secret    string
	plan      string
	notes     []string
}

// ErrNone means that there is no cluster to connect to: this is not a pod, and
// no kubeconfig was given or found.
var ErrNone = errors.New("no cluster connection: not running in a pod, and there is no kubeconfig")

// poll is how often to look at a pod.
var poll = time.Second

// Connect finds a cluster: the one this pod runs in, or a kubeconfig. Any error
// but ErrNone means that a cluster was meant to be tested and could not be.
func Connect(ctx context.Context, c *config.Config, o Options) (*Client, error) {
	k := &Client{Options: o, cfg: c}
	var rc *rest.Config
	var err error
	if o.Kubeconfig == "" {
		if rc, err = rest.InClusterConfig(); err == nil {
			k.InCluster, k.Where = true, "the cluster this pod runs in"
		} else if !errors.Is(err, rest.ErrNotInCluster) {
			return nil, err
		}
	}
	if rc == nil {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		rules.ExplicitPath = o.Kubeconfig
		cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil)
		raw, err := cc.RawConfig()
		if err == nil && clientcmdapi.IsConfigEmpty(&raw) {
			if o.Kubeconfig == "" && os.Getenv(clientcmd.RecommendedConfigPathEnvVar) == "" {
				return nil, ErrNone
			}
			err = errors.New("it is empty or does not exist")
		}
		if err == nil {
			rc, err = cc.ClientConfig()
		}
		if errors.Is(err, os.ErrPermission) {
			err = fmt.Errorf("%w. This program runs as user %d, which must be able to read the file", err, os.Getuid())
		}
		if err != nil {
			return nil, fmt.Errorf("the kubeconfig cannot be used: %w", err)
		}
		k.Where = fmt.Sprintf("context %q of the kubeconfig, at %s", raw.CurrentContext, rc.Host)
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
	k.Log("using %s, namespace %s", k.Where, k.Namespace)
	if _, err := k.cs.Discovery().ServerVersion(); err != nil {
		return nil, fmt.Errorf("the Kubernetes API could not be reached: %w", err)
	}
	return k, nil
}

// Prepare creates what the test pods need: outside the cluster that is a
// namespace if it is missing, and a short-lived secret with the credentials.
// Inside it, the pods use the secret that this pod got its own from.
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
		// Test objects belong to this pod, so they go when it is deleted. If it
		// only dies, they stay until then, which is why none holds credentials.
		if p, err := k.cs.CoreV1().Pods(k.Namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
			k.owner = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: p.Name, UID: p.UID}}
		}
	}
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	k.plan = string(b)
	if k.SecretName != "" {
		return nil
	}
	data := s.ForProbes()
	if len(data) == 0 {
		return nil
	}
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
	notes := k.notes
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
	}{{req, corev1.ResourceCPU, pr.CPURequest, "cpuRequest"}, {req, corev1.ResourceMemory, o.memRequest, "memoryRequest"},
		{lim, corev1.ResourceMemory, o.memLimit, "memoryLimit"}, {lim, corev1.ResourceCPU, pr.CPULimit, "cpuLimit"}} {
		if x.v == "" {
			continue
		}
		q, err := resource.ParseQuantity(x.v)
		if err != nil {
			return nil, fmt.Errorf("run.probe.%s: %q is not a Kubernetes quantity", x.s, x.v)
		}
		x.l[x.n] = q
	}
	c := corev1.Container{
		Name: probeName, Image: k.Image, Args: append([]string{"probe"}, o.args...), ImagePullPolicy: corev1.PullPolicy(k.PullPolicy),
		Env:             []corev1.EnvVar{{Name: PlanEnv, Value: k.plan}},
		Resources:       corev1.ResourceRequirements{Requests: req, Limits: lim},
		SecurityContext: locked(),
		VolumeMounts:    []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}},
	}
	p := k.basePod(o.name, o.node, []corev1.Container{c})
	p.Spec.Volumes = []corev1.Volume{
		{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
	}
	name := k.SecretName
	if name == "" {
		name = k.secret
	}
	if needs := probe.Needs[o.args[0]]; name != "" && len(needs) > 0 {
		// Only the keys this probe uses. Any that were not supplied are skipped.
		src := &corev1.SecretVolumeSource{SecretName: name, Optional: ptr(true)}
		for _, key := range needs {
			src.Items = append(src.Items, corev1.KeyToPath{Key: key, Path: key})
		}
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "credentials", VolumeSource: corev1.VolumeSource{Secret: src}})
		p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: "credentials", MountPath: MountDir, ReadOnly: true})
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
	p.Annotations = k.PodAnnotations
	for key, v := range k.PodLabels {
		if _, ours := p.Labels[key]; !ours { // cleanup depends on these
			p.Labels[key] = v
		}
	}
	p.Spec = corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever, AutomountServiceAccountToken: ptr(false),
		EnableServiceLinks: ptr(false), TerminationGracePeriodSeconds: ptr(int64(150)),
		SecurityContext: &corev1.PodSecurityContext{SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers:      cs, Tolerations: tolerations(k.cfg.Inputs.Tolerations), NodeSelector: k.cfg.Inputs.NodeSelector,
	}
	if node != "" { // ask the scheduler for it, so that taints and free capacity count
		p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}}}}}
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

// container finds the state of the one container that matters. A cluster may
// add others to every pod, such as a service mesh's proxy.
func container(p *corev1.Pod, name string) *corev1.ContainerState {
	for i := range p.Status.ContainerStatuses {
		if s := &p.Status.ContainerStatuses[i]; s.Name == name {
			return &s.State
		}
	}
	return nil
}

func hasStarted(p *corev1.Pod) bool {
	if s := container(p, probeName); s != nil && p.Status.Phase == corev1.PodRunning {
		return s.Running != nil || s.Terminated != nil
	}
	return p.Status.Phase != corev1.PodPending
}

// hasEnded does not wait for the pod: an added container may run forever.
func hasEnded(p *corev1.Pod) bool {
	if s := container(p, probeName); s != nil && s.Terminated != nil {
		return true
	}
	return p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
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
			if last = cur; hasStarted(cur) {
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
		time.Sleep(poll)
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
		time.Sleep(poll)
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
	for !hasEnded(started) {
		time.Sleep(poll)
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
	b, err := k.cs.CoreV1().Pods(k.Namespace).GetLogs(p.Name, &corev1.PodLogOptions{Container: probeName}).DoRaw(ctx)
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
	if s := container(started, probeName); s != nil && s.Terminated != nil {
		why = fmt.Sprintf("%s, exit code %d", s.Terminated.Reason, s.Terminated.ExitCode)
	}
	return fmt.Errorf("a test pod ended without a result (%s)", why)
}

func (k *Client) follow(ctx context.Context, pod string) {
	s, err := k.cs.CoreV1().Pods(k.Namespace).GetLogs(pod, &corev1.PodLogOptions{Container: probeName, Follow: true}).Stream(ctx)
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
