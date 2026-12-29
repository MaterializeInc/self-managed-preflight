package cluster

import (
	"context"
	"fmt"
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
func (k *Client) Facts(ctx context.Context) *evaluate.Kube {
	f := &evaluate.Kube{Namespaces: map[string]bool{}}
	if v, err := k.cs.Discovery().ServerVersion(); err == nil {
		f.Version = v.GitVersion
	}
	k.nodes(ctx, f)
	var t struct {
		Namespaces []string `yaml:"systemNamespaces"`
		AllNodes   bool     `yaml:"allNodes"`
	}
	k.cfg.Thresholds("K8-2", &t)
	for _, ns := range t.Namespaces {
		pods, err := k.cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{})
		if err != nil {
			f.SystemPodsErr = err.Error()
			continue
		}
		for _, p := range pods.Items {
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
	if s := k.cfg.Inputs.TLSSecret; s != "" {
		_, err := k.cs.CoreV1().Secrets(k.cfg.Inputs.InstanceNamespace).Get(ctx, s, metav1.GetOptions{})
		if f.TLSSecretFound = err == nil; err != nil {
			f.TLSSecretErr = err.Error()
			f.CertUnknown = !apierrors.IsNotFound(err)
		}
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
	pods, err := k.cs.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if err != nil {
		f.NodesErr = "pods could not be listed: " + err.Error()
		return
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
		x.Target = x.Ready && !n.Spec.Unschedulable && sel.Matches(labels.Set(n.Labels)) && tolerated(n.Spec.Taints, tol)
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

func tolerated(taints []corev1.Taint, tol []corev1.Toleration) bool {
	for _, t := range taints {
		if t.Effect == corev1.TaintEffectPreferNoSchedule {
			continue
		}
		ok := false
		for _, x := range tol {
			ok = ok || (x.Effect == "" || x.Effect == t.Effect) &&
				(x.Key == "" && x.Operator == corev1.TolerationOpExists ||
					x.Key == t.Key && (x.Operator == corev1.TolerationOpExists || x.Value == t.Value))
		}
		if !ok {
			return false
		}
	}
	return true
}

func (k *Client) rights(ctx context.Context, f *evaluate.Kube) {
	who := k.cfg.Inputs.Installer
	if who.User == "" && k.InCluster {
		f.RightsWhy = "the checker runs as its own account, not as the person who will run the install"
		return
	}
	for _, x := range []struct{ group, res, name string }{
		{"apiextensions.k8s.io", "customresourcedefinitions", "custom resource definitions"},
		{"rbac.authorization.k8s.io", "clusterroles", "cluster roles"},
		{"rbac.authorization.k8s.io", "clusterrolebindings", "cluster role bindings"},
		{"", "namespaces", "namespaces"},
	} {
		at := &authv1.ResourceAttributes{Verb: "create", Group: x.group, Resource: x.res}
		var allowed bool
		var err error
		if who.User != "" {
			var a *authv1.SubjectAccessReview
			a, err = k.cs.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authv1.SubjectAccessReview{Spec: authv1.SubjectAccessReviewSpec{User: who.User, Groups: append([]string{"system:authenticated"}, who.Groups...), ResourceAttributes: at}}, metav1.CreateOptions{})
			if err == nil {
				allowed = a.Status.Allowed
			}
		} else {
			var a *authv1.SelfSubjectAccessReview
			a, err = k.cs.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{ResourceAttributes: at}}, metav1.CreateOptions{})
			if err == nil {
				allowed = a.Status.Allowed
			}
		}
		if err != nil {
			f.RightsWhy = err.Error()
			return
		}
		if !allowed {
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
	name := probe.ScratchPrefix + k.RunID
	obj := func(kind string, spec map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "cert-manager.io/v1", "kind": kind, "spec": spec}}
		u.SetName(name)
		u.SetLabels(map[string]string{appLabel: appName, runLabel: k.RunID})
		u.SetOwnerReferences(k.owner)
		return u
	}
	clean := func(f func(context.Context) error) {
		c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := f(c); err != nil && !apierrors.IsNotFound(err) {
			k.Log("cleanup: %v", err)
		}
	}
	ref := map[string]any{"kind": "Issuer", "name": name, "group": "cert-manager.io"}
	if in := k.cfg.Inputs.CertificateIssuer; in.Name != "" && (in.Kind == "ClusterIssuer" || k.Namespace == k.cfg.Inputs.InstanceNamespace) {
		ref["kind"], ref["name"] = in.Kind, in.Name
	} else {
		if _, err := k.dyn.Resource(issuerGVR).Namespace(k.Namespace).Create(ctx, obj("Issuer", map[string]any{"selfSigned": map[string]any{}}), metav1.CreateOptions{}); err != nil {
			f.CertErr, f.CertUnknown = err.Error(), apierrors.IsForbidden(err)
			return
		}
		defer clean(func(c context.Context) error {
			return k.dyn.Resource(issuerGVR).Namespace(k.Namespace).Delete(c, name, metav1.DeleteOptions{})
		})
	}
	secret := name + "-cert"
	host := k.cfg.Inputs.Hostnames.SQL
	if host == "" {
		host = "mz-preflight." + k.Namespace + ".svc"
	}
	certs := k.dyn.Resource(certGVR).Namespace(k.Namespace)
	if _, err := certs.Create(ctx, obj("Certificate", map[string]any{"secretName": secret, "dnsNames": []any{host}, "issuerRef": ref}), metav1.CreateOptions{}); err != nil {
		f.CertErr, f.CertUnknown = err.Error(), apierrors.IsForbidden(err)
		return
	}
	defer clean(func(c context.Context) error {
		if err := certs.Delete(c, name, metav1.DeleteOptions{}); err != nil {
			return err
		}
		return k.cs.CoreV1().Secrets(k.Namespace).Delete(c, secret, metav1.DeleteOptions{})
	})
	f.CertErr = "it was not issued within 2 minutes"
	for i := 0; i < 120 && ctx.Err() == nil; i++ {
		time.Sleep(time.Second)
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
