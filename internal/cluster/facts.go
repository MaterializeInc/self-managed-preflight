package cluster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/MaterializeInc/self-managed-preflight/internal/evaluate"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
)

// Facts reads the cluster without changing it, apart from one short-lived
// test certificate.
func (k *Client) Facts(ctx context.Context, s *probe.Secrets) *evaluate.Kube {
	f := &evaluate.Kube{Namespaces: map[string]bool{}}
	if v, err := k.cs.Discovery().ServerVersion(); err == nil {
		f.Version = v.GitVersion
	}
	k.nodes(ctx, f)
	var t struct {
		Namespaces []string `yaml:"systemNamespaces"`
	}
	k.cfg.Thresholds("K8-2", &t)
	for _, ns := range t.Namespaces {
		pods, err := k.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			f.SystemPodsErr = err.Error()
			continue
		}
		for _, p := range pods.Items {
			// A failed pod that something manages, such as an evicted one, is only
			// a record. It has been replaced, and the replacement is in this list.
			if p.Status.Phase == corev1.PodFailed && metav1.GetControllerOf(&p) != nil {
				continue
			}
			if p.Status.Phase != corev1.PodSucceeded {
				f.SystemPods = append(f.SystemPods, systemPod(&p))
			}
		}
	}
	if ns, err := k.cs.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{}); err == nil {
		f.Created = ns.CreationTimestamp.Time
	} else {
		f.CreatedErr = err.Error()
	}
	for _, n := range []string{k.cfg.Inputs.OperatorNamespace, k.cfg.Inputs.InstanceNamespace} {
		if n != "" {
			_, err := k.cs.CoreV1().Namespaces().Get(ctx, n, metav1.GetOptions{})
			f.Namespaces[n] = err == nil
			if err != nil && !apierrors.IsNotFound(err) {
				f.NamespacesErr = err.Error()
			}
		}
	}
	k.rights(ctx, f)
	if name := k.cfg.Inputs.TLSSecret; name != "" {
		if k.cfg.Inputs.InstanceNamespace == "" {
			f.TLSSecretErr, f.CertUnknown = "inputs.instanceNamespace is not set, so it is not known where to look for the TLS secret", true
			return f
		}
		sec, err := k.cs.CoreV1().Secrets(k.cfg.Inputs.InstanceNamespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			f.TLSSecretErr = err.Error()
			f.CertUnknown = !apierrors.IsNotFound(err)
			return f
		}
		h := k.cfg.Inputs.Hostnames
		cert := s.CheckServingCert(sec.Data, []string{h.SQL, h.Console}, time.Now())
		f.TLSCert = &cert
	}
	return f
}

func systemPod(p *corev1.Pod) evaluate.SystemPod {
	s := evaluate.SystemPod{Name: p.Namespace + "/" + p.Name, Running: p.Status.Phase == corev1.PodRunning, State: string(p.Status.Phase)}
	for _, c := range p.Status.ContainerStatuses {
		if !c.Ready {
			s.Running = false
			s.State = "container " + c.Name + " is not ready"
			if c.State.Waiting != nil {
				s.State += ", " + c.State.Waiting.Reason
			}
		}
		if t := c.LastTerminationState.Terminated; t != nil && t.FinishedAt.After(s.LastRestart) {
			s.LastRestart = t.FinishedAt.Time
		}
	}
	return s
}

func (k *Client) nodes(ctx context.Context, f *evaluate.Kube) {
	list, err := k.cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		f.NodesErr = "nodes could not be listed: " + err.Error()
		return
	}
	// Without the right to list pods everywhere, only free capacity is unknown.
	pods, err := k.cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		f.PodsErr = "the pods in the cluster could not be listed: " + err.Error()
		pods = &corev1.PodList{}
	}
	cpu, mem := map[string]float64{}, map[string]float64{}
	for _, p := range pods.Items {
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed || p.Labels[appLabel] == appName {
			continue
		}
		c, m := podRequest(&p)
		cpu[p.Spec.NodeName] += c
		mem[p.Spec.NodeName] += m
	}
	sel := labels.SelectorFromSet(k.cfg.Inputs.NodeSelector)
	tol := tolerations(k.cfg.Inputs.Tolerations)
	var t struct {
		ControlPlane []string `yaml:"controlPlaneLabels"`
	}
	k.cfg.Thresholds("IN-11", &t)
	chosen := len(k.cfg.Inputs.NodeSelector) > 0
	planeChosen := chosen || slices.ContainsFunc(tol, func(x corev1.Toleration) bool { return slices.Contains(t.ControlPlane, x.Key) })
	for _, n := range list.Items {
		x := evaluate.NodeInfo{Name: n.Name, Arch: n.Status.NodeInfo.Architecture, Labels: n.Labels,
			CPU: n.Status.Capacity.Cpu().AsApproximateFloat64(), MemGiB: n.Status.Capacity.Memory().AsApproximateFloat64() / (1 << 30),
			FreeCPU: n.Status.Allocatable.Cpu().AsApproximateFloat64() - cpu[n.Name],
			FreeMiB: (n.Status.Allocatable.Memory().AsApproximateFloat64() - mem[n.Name]) / (1 << 20)}
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady {
				x.Ready = c.Status == corev1.ConditionTrue
			}
		}
		if sel.Matches(labels.Set(n.Labels)) {
			plane := slices.ContainsFunc(t.ControlPlane, func(l string) bool { _, ok := n.Labels[l]; return ok })
			taint := untolerated(n.Spec.Taints, tol)
			var bad []string
			if !x.Ready {
				bad = append(bad, "it is not Ready")
			}
			if n.Spec.Unschedulable {
				bad = append(bad, "it is cordoned")
			}
			switch {
			case plane && (!planeChosen || taint != ""):
				x.LeftOut = "it is part of the control plane"
				x.OpenControlPlane = taint == "" && !n.Spec.Unschedulable
			case !chosen && taint != "":
				x.LeftOut = "it has the taint " + taint + ", which inputs.tolerations does not cover"
			default:
				if taint != "" {
					bad = append(bad, "it has the taint "+taint+", which inputs.tolerations does not cover")
				}
				x.Selected, x.Unusable = true, strings.Join(bad, " and ")
				x.Target = x.Unusable == ""
			}
		}
		f.Nodes = append(f.Nodes, x)
	}
}

func podRequest(p *corev1.Pod) (cpu, mem float64) {
	var ic, im float64
	for _, c := range p.Spec.InitContainers {
		a, b := c.Resources.Requests.Cpu().AsApproximateFloat64(), c.Resources.Requests.Memory().AsApproximateFloat64()
		if c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			cpu, mem = cpu+a, mem+b
		} else {
			ic, im = max(ic, a), max(im, b)
		}
	}
	for _, c := range p.Spec.Containers {
		cpu += c.Resources.Requests.Cpu().AsApproximateFloat64()
		mem += c.Resources.Requests.Memory().AsApproximateFloat64()
	}
	o := p.Spec.Overhead
	return max(cpu, ic) + o.Cpu().AsApproximateFloat64(), max(mem, im) + o.Memory().AsApproximateFloat64()
}

// untolerated names the first taint that keeps Materialize off a node. Taints
// that Kubernetes sets for a passing state, such as being cordoned or short of
// memory, say nothing about what the node is meant for. They are left to the
// scheduler, and Ready and cordoned are looked at separately.
func untolerated(taints []corev1.Taint, tol []corev1.Toleration) string {
	for _, t := range taints {
		if t.Effect == corev1.TaintEffectPreferNoSchedule || strings.HasPrefix(t.Key, "node.kubernetes.io/") {
			continue
		}
		if !slices.ContainsFunc(tol, func(x corev1.Toleration) bool {
			return (x.Effect == "" || x.Effect == t.Effect) &&
				(x.Key == "" && x.Operator == corev1.TolerationOpExists ||
					x.Key == t.Key && (x.Operator == corev1.TolerationOpExists || x.Value == t.Value))
		}) {
			return t.ToString()
		}
	}
	return ""
}

func (k *Client) rights(ctx context.Context, f *evaluate.Kube) {
	who := k.cfg.Inputs.Installer
	if who.User == "" && k.InCluster {
		f.RightsWhy = "the checker runs as its own account, not as the person who will run the install"
		return
	}
	may := func(verb, group, res string) (bool, error) {
		at := &authv1.ResourceAttributes{Verb: verb, Group: group, Resource: res}
		if who.User != "" {
			a, err := k.cs.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authv1.SubjectAccessReview{Spec: authv1.SubjectAccessReviewSpec{User: who.User, Groups: append([]string{"system:authenticated"}, who.Groups...), ResourceAttributes: at}}, metav1.CreateOptions{})
			return err == nil && a.Status.Allowed, err
		}
		a, err := k.cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{ResourceAttributes: at}}, metav1.CreateOptions{})
		return err == nil && a.Status.Allowed, err
	}
	const rbac = "rbac.authorization.k8s.io"
	all, err := may("*", "*", "*")
	if err != nil {
		f.RightsWhy = err.Error()
		return
	}
	if all { // a cluster administrator holds every right, and so may grant it
		f.RightsKnown = true
		return
	}
	for _, x := range []struct{ verb, group, res, name string }{
		{"create", "apiextensions.k8s.io", "customresourcedefinitions", "custom resource definitions"},
		{"create", rbac, "clusterroles", "cluster roles"},
		{"create", rbac, "clusterrolebindings", "cluster role bindings"},
		{"create", "", "namespaces", "namespaces"},
		// Kubernetes only lets someone create a role with rights they hold
		// themselves, or with these two verbs.
		{"escalate", rbac, "clusterroles", ""},
		{"bind", rbac, "clusterroles", ""},
	} {
		ok, err := may(x.verb, x.group, x.res)
		switch {
		case err != nil:
			f.RightsWhy = err.Error()
			return
		case !ok && x.name == "":
			f.RightsMayNotGrant = true
		case !ok:
			f.RightsMissing = append(f.RightsMissing, x.name)
		}
	}
	f.RightsKnown = true
}

var (
	certGVR   = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "certificates"}
	issuerGVR = schema.GroupVersionResource{Group: "cert-manager.io", Version: "v1", Resource: "issuers"}
)

// Certificate asks cert-manager for a throwaway certificate.
func (k *Client) Certificate(ctx context.Context, f *evaluate.Kube) {
	if _, err := k.cs.Discovery().ServerResourcesForGroupVersion("cert-manager.io/v1"); err != nil {
		if f.CertManagerWhy = "it is not installed"; !apierrors.IsNotFound(err) && !strings.Contains(err.Error(), "could not find") {
			f.CertManagerWhy, f.CertUnknown = err.Error(), true
		}
		return
	}
	f.CertManager = true
	in := k.cfg.Inputs.CertificateIssuer
	named := in.Name != "" && in.Kind != ""
	if !named && k.cfg.Inputs.TLSSecret != "" {
		return // there is no issuer to test
	}
	// An Issuer only works in its own namespace, so the test has to go there.
	ns := k.Namespace
	if named && in.Kind == "Issuer" {
		if ns = k.cfg.Inputs.InstanceNamespace; ns == "" {
			f.CertErr, f.CertUnknown = "an Issuer belongs to a namespace, and inputs.instanceNamespace is not set", true
			return
		}
	}
	name := probe.ScratchPrefix + k.RunID
	obj := func(kind string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cert-manager.io/v1", "kind": kind, "spec": spec}}
		u.SetName(name)
		u.SetLabels(map[string]string{appLabel: appName, runLabel: k.RunID})
		if ns == k.Namespace { // an owner must be in the same namespace
			u.SetOwnerReferences(k.owner)
		}
		return u
	}
	clean := func(what string, f func(context.Context) error) {
		c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := f(c); err != nil && !apierrors.IsNotFound(err) {
			k.notes = append(k.notes, fmt.Sprintf("%s in namespace %s could not be removed: %v", what, ns, err))
		}
	}
	ref := map[string]any{"kind": "Issuer", "name": name, "group": "cert-manager.io"}
	if named {
		ref["kind"], ref["name"] = in.Kind, in.Name
		f.CertIssuer = in.Kind + " " + in.Name
	} else {
		if _, err := k.dyn.Resource(issuerGVR).Namespace(ns).Create(ctx, obj("Issuer", map[string]any{"selfSigned": map[string]any{}}), metav1.CreateOptions{}); err != nil {
			f.CertErr, f.CertUnknown = err.Error(), apierrors.IsForbidden(err)
			return
		}
		defer clean("Issuer "+name, func(c context.Context) error {
			return k.dyn.Resource(issuerGVR).Namespace(ns).Delete(c, name, metav1.DeleteOptions{})
		})
	}
	secret := CertSecret
	host := k.cfg.Inputs.Hostnames.SQL
	if host == "" {
		host = "mz-preflight." + k.Namespace + ".svc"
	}
	certs := k.dyn.Resource(certGVR).Namespace(ns)
	secrets := k.cs.CoreV1().Secrets(ns)
	// One left by a run that was killed must not pass for a new one.
	if err := secrets.Delete(ctx, secret, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		f.CertErr, f.CertUnknown = err.Error(), true
		return
	}
	if _, err := certs.Create(ctx, obj("Certificate", map[string]any{"secretName": secret, "dnsNames": []any{host}, "issuerRef": ref}), metav1.CreateOptions{}); err != nil {
		f.CertErr, f.CertUnknown = err.Error(), apierrors.IsForbidden(err)
		return
	}
	defer clean("Certificate "+name+" or Secret "+secret, func(c context.Context) error {
		if err := certs.Delete(c, name, metav1.DeleteOptions{}); err != nil {
			return err
		}
		return secrets.Delete(c, secret, metav1.DeleteOptions{})
	})
	f.CertErr = "it was not issued within 2 minutes"
	for i := 0; i < 120 && ctx.Err() == nil; i++ {
		time.Sleep(poll)
		u, err := certs.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		cs, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		for _, c := range cs {
			m, _ := c.(map[string]any)
			if m["type"] != "Ready" {
				continue
			}
			if m["status"] == "True" {
				f.CertIssued, f.CertErr = true, ""
				return
			}
			f.CertErr = fmt.Sprint(m["message"])
		}
	}
}
