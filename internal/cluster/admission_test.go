package cluster

import (
	"context"
	"errors"
	"testing"

	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ktest "k8s.io/client-go/testing"

	"github.com/MaterializeInc/self-managed-preflight/internal/evaluate"
)

func TestAdmission(t *testing.T) {
	const both = "inputs: {operatorNamespace: op, instanceNamespace: mz, plannedClusters: [{size: 200cc, replicas: 1}]}"
	pods := schema.GroupResource{Resource: "pods"}
	for name, c := range map[string]struct {
		conf              string
		missing           bool // the namespaces do not exist
		noRight           bool
		err               error
		instead           bool
		rejected, unknown bool
	}{
		"accepted":              {conf: both},
		"no namespaces named":   {instead: true},
		"namespaces to come":    {conf: both, missing: true, instead: true},
		"no right":              {conf: both, noRight: true, instead: true},
		"policy":                {conf: both, err: apierrors.NewForbidden(pods, "x", errors.New("violates PodSecurity")), rejected: true},
		"broken webhook":        {conf: both, err: apierrors.NewInternalError(errors.New(`failed calling webhook "x"`)), rejected: true},
		"webhook without tests": {conf: both, err: apierrors.NewBadRequest(`admission webhook "x" does not support dry run`), unknown: true},
		"server trouble":        {conf: both, err: apierrors.NewInternalError(errors.New("etcd")), unknown: true},
		"no answer":             {conf: both, err: errors.New("connection refused"), unknown: true},
	} {
		k, cs := testClient(t, c.conf)
		cs.PrependReactor("create", "selfsubjectaccessreviews", func(ktest.Action) (bool, runtime.Object, error) {
			return true, &authv1.SelfSubjectAccessReview{Status: authv1.SubjectAccessReviewStatus{Allowed: !c.noRight}}, nil
		})
		tried := map[string]*corev1.Pod{}
		cs.PrependReactor("create", "pods", func(a ktest.Action) (bool, runtime.Object, error) {
			if o := a.(ktest.CreateActionImpl).CreateOptions; len(o.DryRun) != 1 || o.DryRun[0] != "All" {
				t.Fatalf("%s: a pod would really be created", name)
			}
			p := a.(ktest.CreateAction).GetObject().(*corev1.Pod)
			tried[p.Spec.Containers[0].Name] = p
			return true, p, c.err
		})
		f := &evaluate.Kube{Namespaces: map[string]bool{"op": !c.missing, "mz": !c.missing}}
		k.Admission(context.Background(), f, []string{"r.example.com/materialize/clusterd:v1"})
		if len(f.Admission) != 5 || len(tried) != 5 {
			t.Fatalf("%s: %+v", name, f.Admission)
		}
		for _, a := range f.Admission {
			want := map[bool]string{true: "op", false: "mz"}[a.Pod == "orchestratord"]
			if c.instead {
				want = "mzp"
			}
			if a.Namespace != want || (a.Instead != "") != c.instead || (a.Rejected != "") != c.rejected || (a.Unknown != "") != c.unknown {
				t.Errorf("%s: %+v", name, a)
			}
		}
		if p := tried["clusterd"].Spec; c.conf == both && (p.Containers[0].Image != "r.example.com/materialize/clusterd:v1" || p.Containers[0].Resources.Limits.Cpu().String() != "4" || len(p.SecurityContext.Sysctls) != 3) {
			t.Errorf("%s: %+v", name, p)
		}
	}
}
