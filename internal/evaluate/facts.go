// Package evaluate turns measured facts and supplied answers into ratings.
// It does no input or output, so every rule can be tested directly.
package evaluate

import (
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/license"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
)

// Facts is everything a run found out. A nil part was not measured, and the
// matching Why says what got in the way.
type Facts struct {
	Now time.Time

	Has struct{ MetadataURL, ObjectStoreURL, LicenseKey, RestoreKeys, CABundle, AdminPassword bool }

	License    *license.Info
	LicenseErr string
	CABundleN  int
	CAExpiry   time.Time
	CAErr      string

	DB            *probe.DBResult
	DBWhy         string
	S3            *probe.S3Result
	S3Why         string
	Throughput    []*probe.ThroughputResult
	ThroughputWhy string

	Kube    *Kube
	KubeWhy string
	Nodes   []Node // the nodes Materialize will run on
	// NodesWhy says why no test pod was started on Nodes, if none was.
	NodesWhy string
}

type Node struct {
	Name     string
	Facts    *probe.NodeFacts
	Why      string
	Swap     *probe.SwapResult
	SwapWhy  string
	Peers    []probe.PeerResult
	PeersWhy string
	Images   []Image
	ImageWhy string
}

type Image struct {
	Ref   string
	OK    bool
	Error string
}

type NodeInfo struct {
	Name  string
	Ready bool
	// Selected nodes are meant for Materialize. Target ones can also take a pod
	// now; for the others, Unusable says why not.
	Selected, Target bool
	Unusable         string
	// LeftOut says why a node that matches is still not meant for Materialize.
	LeftOut string
	// OpenControlPlane is a control-plane node that nobody chose, but that
	// would accept Materialize's pods.
	OpenControlPlane bool
	Arch             string
	CPU, MemGiB      float64 // capacity
	FreeCPU, FreeMiB float64 // allocatable minus what running pods request
	Labels           map[string]string
}

// OwnPods are the pods K8-9 tries out: the operator, and what it creates.
var OwnPods = []string{"orchestratord", "environmentd", "clusterd", "balancerd", "console"}

// Admission is whether Kubernetes would accept one of Materialize's pods.
type Admission struct {
	Pod, Namespace string
	Instead        string // why it was not tried in Materialize's own namespace
	Rejected       string
	Unknown        string // why there is no answer
}

type SystemPod struct {
	Name        string
	Running     bool
	State       string
	LastRestart time.Time
}

type Kube struct {
	Version       string
	Nodes         []NodeInfo
	NodesErr      string
	PodsErr       string // free capacity is unknown when this is set
	SystemPods    []SystemPod
	SystemPodsErr string
	Created       time.Time
	CreatedErr    string
	Namespaces    map[string]bool
	NamespacesErr string

	RightsKnown   bool
	RightsMissing []string
	RightsWhy     string
	// RightsMayNotGrant is set when the installer can create cluster roles, but
	// Kubernetes may refuse the ones that hold more rights than the installer.
	RightsMayNotGrant bool

	CertManager    bool
	CertManagerWhy string
	CertIssued     bool
	CertErr        string
	CertIssuer     string             // the configured issuer that was tested, empty for a stand-in
	TLSCert        *probe.ServingCert // from inputs.tlsSecret, nil if it could not be read
	TLSSecretErr   string
	// CertUnknown is set when the checker itself was stopped from finding out,
	// for example by missing rights, as opposed to finding a problem.
	CertUnknown bool

	Admission []Admission
}

type evaluator struct {
	*config.Config
	f *Facts
}
