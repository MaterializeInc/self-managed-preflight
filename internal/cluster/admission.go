package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/MaterializeInc/self-managed-preflight/internal/evaluate"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
)

// Admission asks Kubernetes, in a server-side dry run, whether it would accept
// pods built like Materialize's own. Policies, quotas and admission webhooks
// all have their say, and nothing is created.
func (k *Client) Admission(ctx context.Context, f *evaluate.Kube, images []string) {
	var t struct {
		Pods map[string]struct {
			CPURequest    string `yaml:"cpuRequest"`
			CPULimit      string `yaml:"cpuLimit"`
			MemoryRequest string `yaml:"memoryRequest"`
			MemoryLimit   string `yaml:"memoryLimit"`
		} `yaml:"pods"`
	}
	k.cfg.Thresholds("K8-9", &t)
	where := map[string][2]string{} // namespace to test in, and why it is not the real one
	for _, name := range evaluate.OwnPods {
		in, setting := k.cfg.Inputs.InstanceNamespace, "inputs.instanceNamespace"
		if name == "orchestratord" {
			in, setting = k.cfg.Inputs.OperatorNamespace, "inputs.operatorNamespace"
		}
		w, seen := where[in]
		if !seen || in == "" {
			if w = [2]string{in, ""}; in != k.Namespace {
				if why := k.cannotTry(ctx, in, setting, f); why != "" {
					w = [2]string{k.Namespace, why}
				}
			}
			where[in] = w
		}
		a := evaluate.Admission{Pod: name, Namespace: w[0], Instead: w[1]}
		res := corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}
		p := t.Pods[name]
		if cpu, mem := evaluate.LargestProcess(k.cfg); name == "clusterd" && cpu > 0 {
			p.CPURequest, p.MemoryRequest = fmt.Sprintf("%.0fm", cpu*1000), fmt.Sprintf("%.0fMi", mem)
			p.CPULimit, p.MemoryLimit = p.CPURequest, p.MemoryRequest
		}
		for _, x := range []struct {
			l corev1.ResourceList
			n corev1.ResourceName
			v string
		}{{res.Requests, corev1.ResourceCPU, p.CPURequest}, {res.Requests, corev1.ResourceMemory, p.MemoryRequest},
			{res.Limits, corev1.ResourceCPU, p.CPULimit}, {res.Limits, corev1.ResourceMemory, p.MemoryLimit}} {
			if x.v == "" {
				continue
			}
			q, err := resource.ParseQuantity(x.v)
			if err != nil {
				a.Unknown = fmt.Sprintf("checks.K8-9.thresholds.pods.%s: %q is not a Kubernetes quantity", name, x.v)
			}
			x.l[x.n] = q
		}
		if a.Unknown == "" {
			_, err := k.cs.CoreV1().Pods(a.Namespace).Create(ctx, k.likeMaterialize(name, a.Namespace, image(name, images, k.Image), res),
				metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
			a.Rejected, a.Unknown = verdict(err)
		}
		f.Admission = append(f.Admission, a)
	}
}

// cannotTry says why pods cannot be tried in a namespace, if they cannot.
func (k *Client) cannotTry(ctx context.Context, ns, setting string, f *evaluate.Kube) string {
	if ns == "" {
		return setting + " is not set"
	}
	if there, known := f.Namespaces[ns]; known && !there && f.NamespacesErr == "" {
		return "namespace " + ns + " does not exist yet"
	}
	// Ask first, because a missing right and a policy give the same error.
	a, err := k.cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authv1.ResourceAttributes{Namespace: ns, Verb: "create", Resource: "pods"}}}, metav1.CreateOptions{})
	if err != nil {
		return "the checker's rights in namespace " + ns + " could not be read: " + err.Error()
	}
	if !a.Status.Allowed {
		return "the checker may not create pods in namespace " + ns
	}
	return ""
}

// verdict tells a refusal from a failure to ask.
func verdict(err error) (rejected, unknown string) {
	if err == nil {
		return "", ""
	}
	msg := err.Error()
	var st apierrors.APIStatus
	if !errors.As(err, &st) || strings.Contains(msg, "does not support dry run") {
		return "", msg
	}
	// A webhook that must answer and does not keeps every pod out.
	if strings.Contains(msg, "failed calling webhook") {
		return msg, ""
	}
	switch code := st.Status().Code; code {
	case 401, 404, 408, 409, 429:
		return "", msg
	default:
		if code >= 400 && code < 500 {
			return msg, ""
		}
		return "", msg
	}
}

func image(name string, images []string, other string) string {
	for _, i := range images {
		if strings.Contains(i, "/"+name+":") || strings.Contains(i, "/"+name+"@") {
			return i
		}
	}
	return other
}

// likeMaterialize copies what policies look at from the pods that Materialize's
// operator and its chart make by default.
func (k *Client) likeMaterialize(name, ns, img string, res corev1.ResourceRequirements) *corev1.Pod {
	c := locked()
	c.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
	sc := &corev1.PodSecurityContext{FSGroup: ptr(int64(999)), RunAsUser: ptr(int64(999)), RunAsGroup: ptr(int64(999))}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: probe.ScratchPrefix + k.RunID + "-" + name, Namespace: ns, Labels: map[string]string{
			"app": name, "app.kubernetes.io/name": name, "app.kubernetes.io/part-of": "materialize", "app.kubernetes.io/managed-by": "materialize-operator"}},
		Spec: corev1.PodSpec{
			SecurityContext: sc,
			Containers:      []corev1.Container{{Name: name, Image: img, Resources: res, SecurityContext: c}},
			NodeSelector:    k.cfg.Inputs.NodeSelector, Tolerations: tolerations(k.cfg.Inputs.Tolerations),
		},
	}
	switch name {
	case "orchestratord":
		sc.FSGroup, sc.RunAsUser, sc.RunAsGroup, sc.RunAsNonRoot = ptr(int64(65532)), ptr(int64(65532)), ptr(int64(65532)), ptr(true)
		c.Privileged, c.ReadOnlyRootFilesystem = ptr(false), nil
		p.Spec.ShareProcessNamespace = ptr(true)
	case "clusterd":
		c.Privileged = ptr(false)
		sc.Sysctls = []corev1.Sysctl{{Name: "net.ipv4.tcp_keepalive_time", Value: "300"}, {Name: "net.ipv4.tcp_keepalive_intvl", Value: "30"}, {Name: "net.ipv4.tcp_keepalive_probes", Value: "3"}}
	case "console":
		sc.FSGroup, sc.RunAsUser, sc.RunAsGroup = ptr(int64(101)), nil, nil
	}
	if name == "environmentd" || name == "clusterd" {
		p.Spec.TerminationGracePeriodSeconds = ptr(int64(0))
		p.Spec.Volumes = []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
		p.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "tmp", MountPath: "/tmp"}}
	}
	return p
}
