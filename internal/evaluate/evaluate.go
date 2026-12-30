package evaluate

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
	"github.com/MaterializeInc/self-managed-preflight/internal/probe"
	"github.com/MaterializeInc/self-managed-preflight/internal/report"
)

const (
	pass    = report.Pass
	warn    = report.Warn
	fail    = report.Fail
	missing = report.Missing
	unknown = report.NotChecked
	na      = report.NotApplicable
)

type res = report.Result

// All rates every check.
func All(c *config.Config, f *Facts) []res {
	e := evaluator{c, f}
	var out []res
	out = append(out, e.inputs()...)
	out = append(out, e.database()...)
	out = append(out, e.objectStore()...)
	out = append(out, e.kubernetes()...)
	out = append(out, e.capacity()...)
	out = append(out, e.swap()...)
	out = append(out, e.network()...)
	out = append(out, e.people()...)
	return out
}

func r(id, title string, s report.Status, measured, need, fix string, notes ...string) res {
	return res{ID: id, Title: title, Status: s, Measured: measured, Requirement: need, Fix: fix, Notes: notes}
}

func worst(ss ...report.Status) report.Status {
	order := map[report.Status]int{na: 0, pass: 1, warn: 2, unknown: 3, missing: 4, fail: 5}
	w := na
	for _, s := range ss {
		if order[s] > order[w] {
			w = s
		}
	}
	return w
}

// n prints a number without needless decimals.
func n(v float64) string {
	if v == math.Trunc(v) {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	if math.Abs(v) < 1 {
		return strconv.FormatFloat(v, 'g', 2, 64)
	}
	return strconv.FormatFloat(v, 'f', 1, 64)
}

// lowGood rates a value where lower is better.
func lowGood(v, passAt, failAbove float64) report.Status {
	switch {
	case v <= passAt:
		return pass
	case v > failAbove:
		return fail
	}
	return warn
}

// highGood rates a value where higher is better.
func highGood(v, passAt, failBelow float64) report.Status {
	switch {
	case v >= passAt:
		return pass
	case v < failBelow:
		return fail
	}
	return warn
}

func (e evaluator) policy(id, key string) report.Status { return report.Status(e.Str(id, key)) }

const blank = "No answer given"

// choice rates an answer picked from a list. opts pairs an answer with the
// threshold that says how it counts.
func (e evaluator) choice(id, title, answer, need, fix, setting string, opts map[string]string) res {
	if answer == "" {
		return r(id, title, unknown, blank, need, "Fill in "+setting+".")
	}
	return r(id, title, e.policy(id, opts[answer]), "Answered: "+strings.ReplaceAll(answer, "-", " "), need, fix)
}

func (e evaluator) processes() (count int, cpu, memMiB, maxCPU, maxMem float64, bad []string) {
	var t struct {
		ClusterSizes map[string]struct {
			CPU       float64 `yaml:"cpu"`
			MemoryMiB float64 `yaml:"memoryMiB"`
			Processes int     `yaml:"processes"`
		} `yaml:"clusterSizes"`
	}
	e.Thresholds("ND-2", &t)
	for _, p := range e.Inputs.PlannedClusters {
		s, ok := t.ClusterSizes[p.Size]
		if !ok {
			bad = append(bad, p.Size)
			continue
		}
		k := p.Replicas * max(1, s.Processes)
		count += k
		cpu += float64(k) * s.CPU
		memMiB += float64(k) * s.MemoryMiB
		maxCPU, maxMem = max(maxCPU, s.CPU), max(maxMem, s.MemoryMiB)
	}
	return
}

func (e evaluator) objects() (float64, bool) {
	if e.Inputs.PlannedObjects > 0 {
		return float64(e.Inputs.PlannedObjects), true
	}
	return e.Num("DB-2", "defaultObjects"), false
}

// Rate is the commit rate the database test should run at.
func Rate(c *config.Config) float64 {
	o, _ := evaluator{c, nil}.objects()
	return o * c.Num("DB-2", "commitsPerObjectPerSecond")
}

// DBHold is the line within which a commit rate counts as supported.
func DBHold(c *config.Config) probe.Hold {
	return probe.Hold{P50Ms: 1e9, P99Ms: c.Num("DB-1", "p99FailMs"), MaxMs: c.Num("DB-1", "maxFailMs"), Achieved: c.Num("DB-2", "achievedFraction")}
}

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
var versionRE = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)(-[0-9A-Za-z.-]+)?$`)

func (e evaluator) inputs() []res {
	in, f := e.Inputs, e.f
	var out []res
	add := func(x res) { out = append(out, x) }
	simple := func(id, title string, ok bool, found, need, setting string) {
		if ok {
			add(r(id, title, pass, found, need, ""))
		} else {
			add(r(id, title, missing, "Not supplied", need, "Fill in "+setting+"."))
		}
	}

	// IN-1 license key
	{
		need := "A license key from Materialize that has not expired"
		switch {
		case !f.Has.LicenseKey:
			add(r("IN-1", "License key", missing, "Not supplied", need, "Get a key from Materialize and add it to the secret as license-key."))
		case f.LicenseErr != "":
			add(r("IN-1", "License key", fail, "The key could not be read: "+f.LicenseErr, need, "Check that the whole key was copied, with no line breaks."))
		default:
			l := f.License
			x := r("IN-1", "License key", pass, "Present, "+l.String(), need, "")
			days := l.Expires.Sub(f.Now).Hours() / 24
			switch {
			case days <= 0:
				x.Status, x.Fix = fail, "Ask Materialize for a new key."
			case l.NotBefore.After(f.Now):
				x.Status, x.Fix = fail, "The key is not valid yet. Check the clock, or ask Materialize for a new key."
			case !l.SignatureVerified && e.Bool("IN-1", "requireValidSignature"):
				x.Status, x.Fix = fail, "Check that the key was copied exactly as Materialize sent it."
				x.Notes = append(x.Notes, "Problem: "+l.SignatureProblem+".")
			case days < e.Num("IN-1", "expiryWarnDays"):
				x.Status, x.Fix = warn, "Ask Materialize for a new key before this one runs out."
			}
			e.val(&x, "daysLeft", days, e.Num("IN-1", "expiryWarnDays"))
			x.OtherCause = l.NotBefore.After(f.Now) || !l.SignatureVerified && e.Bool("IN-1", "requireValidSignature")
			if _, _, mem, _, _, _ := e.processes(); l.CreditLimited && mem/1024 > e.Num("IN-1", "communityMemoryGiB") {
				x.Status, x.OtherCause = worst(x.Status, warn), true
				x.Notes = append(x.Notes, fmt.Sprintf("This key has a usage limit. The planned clusters need %s GiB of memory and the community license allows %s GiB, so confirm the limit with Materialize.", n(math.Ceil(mem/1024)), n(e.Num("IN-1", "communityMemoryGiB"))))
			}
			add(x)
		}
	}
	// IN-2 environment ID
	switch {
	case in.EnvironmentID != "" && !uuidRE.MatchString(in.EnvironmentID):
		add(r("IN-2", "Environment ID", fail, "Not a valid UUID", "A UUID, unless the license key carries one", "Correct inputs.environmentId."))
	case in.EnvironmentID != "":
		add(r("IN-2", "Environment ID", pass, in.EnvironmentID, "A UUID, unless the license key carries one", "", "Keep a copy of this ID outside the cluster."))
	case f.License != nil && f.License.EnvironmentID != "":
		add(r("IN-2", "Environment ID", pass, "Carried by the license key", "A UUID, unless the license key carries one", ""))
	default:
		add(r("IN-2", "Environment ID", missing, "Not supplied, and no license key carries one", "A UUID, unless the license key carries one", "Generate a UUID, set inputs.environmentId, and keep a copy outside the cluster."))
	}
	conn := func(id, title string, has bool, reach *probe.Reach, why, need, key string) {
		switch {
		case !has:
			add(r(id, title, missing, "Not supplied", need, "Add it to the secret as "+key+"."))
		case reach == nil:
			add(r(id, title, unknown, "Supplied, but not tested: "+why, need, "Fix what stopped the test and run again."))
		case reach.Stage == "url":
			add(r(id, title, fail, reach.Error, need, "Correct "+key+" in the secret."))
		case !reach.OK:
			add(r(id, title, fail, "Supplied, but it does not work: "+stage(reach), need, stageFix(reach)))
		default:
			add(r(id, title, pass, "Present and working, "+reach.Host+":"+reach.Port, need, ""))
		}
	}
	var dbr, s3r *probe.Reach
	if f.DB != nil {
		dbr = &f.DB.Reach
	}
	if f.S3 != nil {
		s3r = &f.S3.Reach
	}
	conn("IN-3", "Metadata database URL", f.Has.MetadataURL, dbr, f.DBWhy, "postgres://user:password@host:5432/database?sslmode=verify-full", "metadata-database-url")
	conn("IN-4", "Object store URL", f.Has.ObjectStoreURL, s3r, f.S3Why, "s3://key:secret@bucket/prefix?endpoint=...&region=..., with the endpoint URL-encoded", "object-store-url")
	// IN-5 restore credentials
	{
		need := "A separate key that can list and delete object versions"
		switch {
		case !f.Has.RestoreKeys:
			add(r("IN-5", "Object store restore credentials", missing, "Not supplied", need, "Create the key and add restore-access-key-id and restore-secret-access-key to the secret."))
		case f.S3 == nil || !f.S3.Reach.OK:
			add(r("IN-5", "Object store restore credentials", unknown, "Supplied, but not tested because the object store could not be tested", need, "Fix the object store connection and run again."))
		case f.S3.RestoreTested:
			add(r("IN-5", "Object store restore credentials", pass, "Restored a deleted test object", need, ""))
		default:
			add(r("IN-5", "Object store restore credentials", fail, "The restore test failed: "+f.S3.RestoreError, need, "Check that versioning is on and that this key may list and delete object versions."))
		}
	}
	// IN-6 CA bundle
	{
		id, title, need := "IN-6", "Private CA bundle", "A PEM file, if any certificate is signed by a private CA"
		worked := dbr != nil && dbr.OK && s3r != nil && s3r.OK
		switch {
		case f.Has.CABundle && f.CAErr != "":
			add(r(id, title, fail, f.CAErr, need, "Supply the CA certificates in PEM form as ca-bundle.pem."))
		case f.Has.CABundle && f.CAExpiry.Before(f.Now):
			add(r(id, title, fail, "A certificate in the bundle expired on "+f.CAExpiry.Format("2006-01-02"), need, "Supply a current CA bundle."))
		case f.Has.CABundle:
			add(r(id, title, pass, fmt.Sprintf("Present, %d certificate(s), first expiry %s", f.CABundleN, f.CAExpiry.Format("2006-01-02")), need, ""))
		case in.PrivateCertificates == config.Yes:
			add(r(id, title, missing, "Private certificates are in use but no bundle was supplied", need, "Add ca-bundle.pem to the secret."))
		case in.PrivateCertificates == config.No:
			add(r(id, title, na, "No private certificates in use", need, ""))
		case worked:
			add(r(id, title, na, "The database and object store connections worked without one", need, ""))
		default:
			add(r(id, title, missing, "Not stated whether a private CA is used", need, "Set inputs.privateCertificates to yes or no."))
		}
	}
	// IN-7 version
	{
		need := fmt.Sprintf("A version such as v26.56.0, v%s or later", n(e.Num("IN-7", "minimumMajor")))
		m := versionRE.FindStringSubmatch(in.MaterializeVersion)
		switch {
		case in.MaterializeVersion == "":
			add(r("IN-7", "Materialize version", missing, "Not supplied", need, "Set inputs.materializeVersion."))
		case m == nil:
			add(r("IN-7", "Materialize version", fail, fmt.Sprintf("%q is not a version", in.MaterializeVersion), need, "Correct inputs.materializeVersion."))
		default:
			major, _ := strconv.Atoi(m[1])
			s := pass
			if float64(major) < e.Num("IN-7", "minimumMajor") {
				s = fail
			}
			add(r("IN-7", "Materialize version", s, in.MaterializeVersion, need, "Choose a current release."))
		}
	}
	// IN-8 registry
	{
		reg := in.Registry
		if reg == "" {
			reg = "docker.io/materialize"
		}
		need := "The registry address, and a pull secret if it is private"
		switch {
		case in.RegistryIsPrivate == config.Yes && len(in.ImagePullSecrets) == 0:
			add(r("IN-8", "Registry and pull secret", missing, reg+" is private but no pull secret is named", need, "Create the pull secret and list it in inputs.imagePullSecrets."))
		case in.RegistryIsPrivate == "" && len(in.ImagePullSecrets) == 0 && in.Registry != "":
			add(r("IN-8", "Registry and pull secret", missing, reg+", not stated whether it is private", need, "Set inputs.registryIsPrivate to yes or no."))
		default:
			add(r("IN-8", "Registry and pull secret", pass, reg, need, ""))
		}
	}
	// IN-9 provider
	{
		want := e.Str("IN-9", "recommendedProvider")
		need := "Provider type " + want + ", plus a region name"
		switch {
		case in.ProviderType == "" || in.Region == "":
			add(r("IN-9", "Provider type and region", missing, fmt.Sprintf("Provider type %q, region %q", in.ProviderType, in.Region), need, "Set inputs.providerType and inputs.region, and the same values in the operator chart.", "The operator chart defaults to local, which does not spread replicas across zones."))
		case in.ProviderType != want:
			add(r("IN-9", "Provider type and region", e.policy("IN-9", "otherProvider"), in.ProviderType+", "+in.Region, need, "Use "+want+" for an on-prem install."))
		default:
			add(r("IN-9", "Provider type and region", pass, in.ProviderType+", "+in.Region, need, ""))
		}
	}
	// IN-10 namespaces
	{
		need := "Namespaces for the operator and the Materialize instance, existing or creatable"
		var gone []string
		if f.Kube != nil {
			for _, ns := range []string{in.OperatorNamespace, in.InstanceNamespace} {
				if ns != "" && !f.Kube.Namespaces[ns] {
					gone = append(gone, ns)
				}
			}
		}
		names := in.OperatorNamespace + " and " + in.InstanceNamespace
		canCreate := f.Kube != nil && f.Kube.RightsKnown && !contains(f.Kube.RightsMissing, "namespaces") || f.Kube != nil && !f.Kube.RightsKnown && e.Answers.Kubernetes.InstallerCanInstall == config.Yes
		switch {
		case in.OperatorNamespace == "" || in.InstanceNamespace == "":
			add(r("IN-10", "Namespaces", missing, "Not both supplied", need, "Set inputs.operatorNamespace and inputs.instanceNamespace."))
		case f.Kube == nil:
			add(r("IN-10", "Namespaces", unknown, names+", not looked up: "+f.KubeWhy, need, ""))
		case f.Kube.NamespacesErr != "":
			add(r("IN-10", "Namespaces", unknown, names+", could not be looked up: "+f.Kube.NamespacesErr, need, "Give the checker its rights (rbac.create) and run again."))
		case len(gone) == 0:
			add(r("IN-10", "Namespaces", pass, names+" exist", need, ""))
		case canCreate:
			add(r("IN-10", "Namespaces", pass, strings.Join(gone, " and ")+" can be created by the installer", need, ""))
		default:
			add(r("IN-10", "Namespaces", fail, strings.Join(gone, " and ")+" not found, and the installer is not known to be able to create it", need, "Create the namespaces, or give the installer the right to."))
		}
	}
	// IN-11 placement
	{
		need := "Labels and tolerations, if the Materialize nodes are tainted or dedicated"
		have := len(in.NodeSelector) > 0 || len(in.Tolerations) > 0
		ran := 0
		for _, x := range f.Nodes {
			if x.Facts != nil {
				ran++
			}
		}
		switch {
		case in.DedicatedNodes == "" && !have:
			add(r("IN-11", "Node selector and tolerations", missing, "Not stated whether nodes are dedicated", need, "Set inputs.dedicatedNodes to yes or no."))
		case in.DedicatedNodes == config.Yes && !have:
			add(r("IN-11", "Node selector and tolerations", missing, "Nodes are dedicated but no selector or toleration is given", need, "Set inputs.nodeSelector and inputs.tolerations."))
		case f.Kube == nil:
			add(r("IN-11", "Node selector and tolerations", unknown, "Not tested: "+f.KubeWhy, need, ""))
		case f.Kube.NodesErr != "":
			add(r("IN-11", "Node selector and tolerations", unknown, "Not tested: "+f.Kube.NodesErr, need, "Give the checker its rights (rbac.create) and run again."))
		default:
			add(e.placement(ran, need))
		}
	}
	// IN-12 swap choice
	switch in.Swap {
	case "":
		add(r("IN-12", "Swap choice", missing, "Not supplied", "On or off, decided before the install", "Set inputs.swap to on or off."))
	case config.No:
		add(r("IN-12", "Swap choice", e.policy("IN-12", "swapOff"), "Swap will not be used", "Swap on local NVMe is recommended", "Set operator.clusters.swap_enabled: false in the operator chart, and size every cluster to fit entirely in memory."))
	default:
		add(r("IN-12", "Swap choice", pass, "Swap will be used", "On or off, decided before the install", ""))
	}
	// IN-13 certificate issuer
	if in.CertificateIssuer.Name != "" && in.CertificateIssuer.Kind != "" {
		add(r("IN-13", "Certificate issuer", pass, in.CertificateIssuer.Kind+" "+in.CertificateIssuer.Name, "A cert-manager issuer or a TLS secret", "", "K8-6 shows whether it works."))
	} else if in.TLSSecret != "" {
		add(r("IN-13", "Certificate issuer", pass, "TLS secret "+in.TLSSecret, "A cert-manager issuer or a TLS secret", "", "K8-6 shows whether it can be used."))
	} else {
		add(r("IN-13", "Certificate issuer", missing, "Not supplied", "A cert-manager issuer or a TLS secret", "Set inputs.certificateIssuer or inputs.tlsSecret."))
	}
	// IN-14 hostnames
	{
		need := "SQL and console names that resolve in DNS"
		switch {
		case in.ExternalUsers == config.No:
			add(r("IN-14", "External hostnames", na, "No users connect from outside the cluster", need, ""))
		case in.Hostnames.SQL == "" || in.Hostnames.Console == "":
			add(r("IN-14", "External hostnames", missing, "Not both supplied", need, "Set inputs.hostnames.sql and inputs.hostnames.console."))
		default:
			var bad []string
			tested := false
			for _, x := range f.Nodes {
				if x.Facts == nil {
					continue
				}
				tested = true
				for _, h := range x.Facts.Hostnames {
					if !h.OK && !contains(bad, h.Host) {
						bad = append(bad, h.Host)
					}
				}
			}
			names := in.Hostnames.SQL + " and " + in.Hostnames.Console
			note := "Whether the certificate matches these names can only be seen once Materialize is installed."
			if in.TLSSecret != "" {
				note = "K8-6 shows whether the certificate covers these names."
			}
			switch {
			case !tested:
				add(r("IN-14", "External hostnames", unknown, names+", not looked up", need, ""))
			case len(bad) > 0:
				add(r("IN-14", "External hostnames", fail, "Do not resolve: "+strings.Join(bad, ", "), need, "Add DNS records for them.", note))
			default:
				add(r("IN-14", "External hostnames", pass, names+" resolve", need, "", note))
			}
		}
	}
	// IN-15 load balancer
	switch {
	case in.ExternalUsers == "":
		add(r("IN-15", "Load balancer or ingress", missing, "Not stated whether users connect from outside", "The type and address range, if users connect from outside", "Set inputs.externalUsers to yes or no."))
	case in.ExternalUsers == config.No:
		add(r("IN-15", "Load balancer or ingress", na, "No users connect from outside the cluster", "", ""))
	default:
		simple("IN-15", "Load balancer or ingress", in.LoadBalancer.Type != "" && in.LoadBalancer.AddressRange != "", in.LoadBalancer.Type+", "+in.LoadBalancer.AddressRange, "The type and address range, if users connect from outside", "inputs.loadBalancer")
	}
	// IN-16, IN-17 sign-in
	switch in.AuthenticatorKind {
	case "":
		add(r("IN-16", "Sign-in method", missing, "Not supplied", "Password, SASL or OIDC", "Set inputs.authenticatorKind."))
		add(r("IN-17", "Administrator password", missing, "Cannot tell whether it is needed until the sign-in method is chosen", "Present when users sign in with a password, SASL or OIDC", "Set inputs.authenticatorKind."))
	case "None":
		add(r("IN-16", "Sign-in method", e.policy("IN-16", "none"), "None: anyone who can connect is trusted", "Password, SASL or OIDC", "Choose Password, Sasl or Oidc."))
		add(r("IN-17", "Administrator password", na, "Not needed when sign-in is off", "", ""))
	default:
		add(r("IN-16", "Sign-in method", pass, in.AuthenticatorKind, "Password, SASL or OIDC", ""))
		if f.Has.AdminPassword {
			add(r("IN-17", "Administrator password", pass, "Present", "A password for the mz_system user", ""))
		} else {
			add(r("IN-17", "Administrator password", missing, "Not supplied", "A password for the mz_system user", "Add it to the secret as admin-password."))
		}
	}
	// IN-18 plan
	{
		need := "The number of objects, and each cluster's size and replicas"
		_, _, _, _, _, bad := e.processes()
		switch {
		case in.PlannedObjects == 0 || len(in.PlannedClusters) == 0:
			add(r("IN-18", "Planned objects and clusters", missing, fmt.Sprintf("%d objects and %d clusters given", in.PlannedObjects, len(in.PlannedClusters)), need, "Set inputs.plannedObjects and inputs.plannedClusters."))
		case len(bad) > 0:
			add(r("IN-18", "Planned objects and clusters", fail, "Unknown cluster size: "+strings.Join(bad, ", "), need, "Use a size from the operator chart, or add yours under checks.ND-2.thresholds.clusterSizes."))
		default:
			add(r("IN-18", "Planned objects and clusters", pass, fmt.Sprintf("%d objects, %d cluster(s)", in.PlannedObjects, len(in.PlannedClusters)), need, ""))
		}
	}
	simple("IN-19", "Expected stored data", in.ExpectedStoredDataGiB > 0, n(in.ExpectedStoredDataGiB)+" GiB", "A size in GiB", "inputs.expectedStoredDataGiB")
	switch {
	case len(in.SourcesAndSinks) > 0:
		add(r("IN-20", "Sources and sinks", pass, fmt.Sprintf("%d listed", len(in.SourcesAndSinks)), "Type, host and port of each, before go-live", ""))
	case in.NoSourcesOrSinks:
		add(r("IN-20", "Sources and sinks", na, "None to check yet", "Type, host and port of each, before go-live", ""))
	default:
		add(r("IN-20", "Sources and sinks", e.policy("IN-20", "missing"), "None listed", "Type, host and port of each, before go-live", "List them in inputs.sourcesAndSinks, or set inputs.noSourcesOrSinks to true."))
	}
	simple("IN-21", "Rollout method", in.RolloutMethod != "", strings.ReplaceAll(in.RolloutMethod, "-", " "), "Zero downtime, or downtime accepted", "inputs.rolloutMethod")
	return out
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func stage(x *probe.Reach) string {
	what := map[string]string{"dns": "the name does not resolve", "tcp": "no connection could be opened", "tls": "the certificate or TLS setup was rejected", "login": "the login was refused", "url": "the URL is not valid"}[x.Stage]
	return what + " (" + x.Error + ")"
}

func stageFix(x *probe.Reach) string {
	return map[string]string{
		"dns":   "Add " + x.Host + " to the DNS that cluster pods use.",
		"tcp":   "Open the firewall from the Materialize nodes to " + x.Host + ":" + x.Port + ", and check the service is running.",
		"tls":   "Supply the private CA as ca-bundle.pem, and check that the certificate names this host and has not expired.",
		"login": "Check the user, password or keys, and the database or bucket name.",
		"url":   "Correct the URL in the secret.",
	}[x.Stage]
}

func (e evaluator) database() []res {
	f, a := e.f, e.Answers.Database
	d := f.DB
	why := f.DBWhy
	if !f.Has.MetadataURL {
		why = "no metadata database URL was supplied"
	}
	if d != nil && !d.Reach.OK {
		why = "the database could not be used: " + stage(&d.Reach) + ". See DB-9"
	} else if d != nil && d.Error != "" {
		why = d.Error
	}
	facts := d != nil && d.Reach.OK && d.Version > 0
	unk := func(id, title, need string) res {
		return r(id, title, unknown, "Not measured: "+why, need, "Fix that and run again.")
	}
	var out []res
	add := func(x res) { out = append(out, x) }

	// DB-1, DB-2
	num := func(k string) float64 { return e.Num("DB-1", k) }
	need1 := fmt.Sprintf("p50 at most %s ms and p99 at most %s ms. %s above a p99 of %s ms, or if any commit takes over %s ms", n(num("p50PassMs")), n(num("p99PassMs")), e.beyond("DB-1"), n(num("p99FailMs")), n(num("maxFailMs")))
	passM, failM := e.Num("DB-2", "passRateMultiple"), e.Num("DB-2", "failRateMultiple")
	objs, given := e.objects()
	need2 := fmt.Sprintf("At least %s times the planned load of %s commits per second", n(passM), n(Rate(e.Config)))
	capped := func(x *res) {
		if slices.ContainsFunc(d.Steps, func(s probe.DBStep) bool { return s.Capped }) {
			x.Notes = append(x.Notes, fmt.Sprintf("The test stopped early, because the database had written the %s GiB of write-ahead log that run.database.maxWriteGiB allows.", n(e.Run.Database.MaxWriteGiB)))
		}
	}
	slow := "Put the write-ahead log on fast local SSD or NVMe storage, close to the cluster, and check that nothing else uses the disk."
	if d == nil || len(d.Steps) == 0 || !d.Steps[0].Complete {
		if d != nil && d.Reach.OK && why == f.DBWhy {
			if why = "the commit test did not finish"; d.CreateError != "" {
				why = d.CreateError
			}
		}
		add(unk("DB-1", "Commit latency", need1))
		add(unk("DB-2", "Commit rate", need2))
	} else {
		s := d.Steps[0]
		st := pass
		if s.Latency.P50 > num("p50PassMs") || s.Latency.P99 > num("p99PassMs") {
			st = warn
		}
		if s.Latency.P99 > num("p99FailMs") || s.Latency.Max > num("maxFailMs") {
			st = fail
		}
		x := r("DB-1", "Commit latency", st, fmt.Sprintf("p50 %s ms, p99 %s ms, slowest %s ms, worst minute p99 %s ms, over %s minutes at %s commits per second",
			n(s.Latency.P50), n(s.Latency.P99), n(s.Latency.Max), n(s.WorstMinuteP99), n(s.Seconds/60), n(math.Round(s.AchievedRate))), need1, slow)
		e.speed(&x)
		e.val(&x, "p50Ms", s.Latency.P50, num("p50PassMs"))
		e.val(&x, "p99Ms", s.Latency.P99, num("p99PassMs"))
		e.val(&x, "maxMs", s.Latency.Max, num("maxFailMs"))
		if s.Errors > 0 {
			x.Status, x.OtherCause = fail, true
			x.Notes = append(x.Notes, fmt.Sprintf("%d commits failed. The first error was: %s", s.Errors, s.FirstError))
		}
		e.short(&x, s.Seconds)
		capped(&x)
		add(x)

		hold := DBHold(e.Config)
		tight := probe.Hold{P50Ms: num("p50PassMs"), P99Ms: num("p99PassMs"), MaxMs: num("maxFailMs"), Achieved: hold.Achieved}
		planned := Rate(e.Config)
		best := 0.0
		var top probe.DBStep
		st = fail
		for _, s := range d.Steps {
			if s.Within(hold) {
				if s.TargetRate > best {
					best, top = s.TargetRate, s
				}
				if m := s.TargetRate / planned; m >= failM*0.999 {
					st = pickBetter(st, warn)
					if m >= passM*0.999 && s.Within(tight) {
						st = pass
					}
				}
			}
		}
		per := e.Num("DB-2", "commitsPerObjectPerSecond")
		m := fmt.Sprintf("Kept up at %s commits per second, enough for about %s objects", n(best), n(math.Floor(best/per)))
		if best == 0 {
			m = "Did not keep up at any rate tried"
		}
		x = r("DB-2", "Commit rate", st, m, need2, slow)
		e.speed(&x)
		e.val(&x, "commitsPerSecond", best, passM*planned*0.999)
		if best > 0 {
			e.val(&x, "p50Ms", top.Latency.P50, tight.P50Ms)
			e.val(&x, "p99Ms", top.Latency.P99, tight.P99Ms)
		}
		if x.FarTooSlow && slices.ContainsFunc(d.Steps, func(s probe.DBStep) bool { return s.Errors > 0 }) {
			x.Status, x.OtherCause = fail, true // commits that fail are not a matter of speed
			x.Notes = append(x.Notes, "Some commits failed during this test.")
		}
		for _, s := range d.Steps {
			x.Notes = append(x.Notes, fmt.Sprintf("Asked for %s per second: reached %s, p50 %s ms, p99 %s ms, slowest %s ms.", n(s.TargetRate), n(math.Round(s.AchievedRate)), n(s.Latency.P50), n(s.Latency.P99), n(s.Latency.Max)))
		}
		e.short(&x, d.Steps[len(d.Steps)-1].Seconds)
		capped(&x)
		if !given {
			x.Notes = append(x.Notes, fmt.Sprintf("No object count was given, so %s was assumed.", n(objs)))
		}
		add(x)
	}

	need := fmt.Sprintf("p50 at most %s ms. %s above %s ms", n(e.Num("DB-3", "p50PassMs")), e.beyond("DB-3"), n(e.Num("DB-3", "p50FailMs")))
	if facts && d.RTT.Count > 0 {
		x := r("DB-3", "Round trip to the database", lowGood(d.RTT.P50, e.Num("DB-3", "p50PassMs"), e.Num("DB-3", "p50FailMs")), fmt.Sprintf("p50 %s ms, p99 %s ms", n(d.RTT.P50), n(d.RTT.P99)), need, "Move the database to the same site as the cluster.")
		e.speed(&x)
		e.val(&x, "p50Ms", d.RTT.P50, e.Num("DB-3", "p50PassMs"))
		add(x)
	} else {
		add(unk("DB-3", "Round trip to the database", need))
	}

	// DB-4, DB-5
	size := func(id string) (iops, cpu, mem, top float64, found bool) {
		var t struct {
			Sizes []map[string]float64 `yaml:"sizes"`
		}
		e.Thresholds(id, &t)
		for _, s := range t.Sizes {
			top = max(top, s["maxObjects"])
			if !found && objs <= s["maxObjects"] {
				iops, cpu, mem, found = s["iops"], s["vcpu"], s["memoryGiB"], true
			}
		}
		return
	}
	iops, _, _, top, ok := size("DB-4")
	need = fmt.Sprintf("At least %s write IOPS for %s objects, on storage nothing else uses", n(iops), n(objs))
	beyond := func(id, title string) res {
		return r(id, title, warn, fmt.Sprintf("%s objects is more than the largest documented size, %s", n(objs), n(top)), "A size agreed with Materialize", "Ask Materialize to size the database.")
	}
	switch {
	case !ok:
		add(beyond("DB-4", "Provisioned write IOPS"))
	case a.ProvisionedIOPS == 0:
		add(r("DB-4", "Provisioned write IOPS", unknown, blank, need, "Set answers.database.provisionedIOPS."))
	case float64(a.ProvisionedIOPS) < iops:
		add(r("DB-4", "Provisioned write IOPS", fail, fmt.Sprintf("Answered: %d", a.ProvisionedIOPS), need, "Provision faster storage."))
	case a.StorageShared == "":
		add(r("DB-4", "Provisioned write IOPS", unknown, fmt.Sprintf("Answered: %d, but not whether the storage is shared", a.ProvisionedIOPS), need, "Set answers.database.storageShared."))
	case a.StorageShared == config.Yes:
		add(r("DB-4", "Provisioned write IOPS", e.policy("DB-4", "sharedStorage"), fmt.Sprintf("Answered: %d, on shared storage", a.ProvisionedIOPS), need, "Give the database its own storage."))
	default:
		add(r("DB-4", "Provisioned write IOPS", pass, fmt.Sprintf("Answered: %d, not shared", a.ProvisionedIOPS), need, ""))
	}
	_, cpu, mem, top, ok := size("DB-5")
	need = fmt.Sprintf("At least %s vCPU and %s GiB for %s objects", n(cpu), n(mem), n(objs))
	got := fmt.Sprintf("Answered: %s vCPU and %s GiB", n(a.VCPU), n(a.MemoryGiB))
	switch {
	case !ok:
		add(beyond("DB-5", "Database CPU and memory"))
	case a.VCPU == 0 || a.MemoryGiB == 0:
		add(r("DB-5", "Database CPU and memory", unknown, blank, need, "Set answers.database.vcpu and answers.database.memoryGiB."))
	case a.VCPU < cpu:
		add(r("DB-5", "Database CPU and memory", fail, got, need, "Use a larger database server."))
	case a.MemoryGiB < mem:
		add(r("DB-5", "Database CPU and memory", fail, got, need, "Give the database server more memory."))
	case a.MemoryGiB/a.VCPU < mem/cpu:
		add(r("DB-5", "Database CPU and memory", warn, got, need, "", fmt.Sprintf("That is less than %s GiB for each vCPU.", n(mem/cpu))))
	default:
		add(r("DB-5", "Database CPU and memory", pass, got, need, ""))
	}
	need = fmt.Sprintf("At least %s GiB. Fails below %s GiB", n(e.Num("DB-6", "passGiB")), n(e.Num("DB-6", "failGiB")))
	if a.DiskGiB == 0 {
		add(r("DB-6", "Database disk", unknown, blank, need, "Set answers.database.diskGiB."))
	} else {
		x := r("DB-6", "Database disk", highGood(a.DiskGiB, e.Num("DB-6", "passGiB"), e.Num("DB-6", "failGiB")), "Answered: "+n(a.DiskGiB)+" GiB", need, "Give the database a larger disk.")
		e.val(&x, "diskGiB", a.DiskGiB, e.Num("DB-6", "passGiB"))
		add(x)
	}

	// DB-7
	procs, _, _, _, _, _ := e.processes()
	want := max(e.Num("DB-7", "passConnections"), e.Num("DB-7", "connectionsPerProcess")*float64(procs+1))
	need = fmt.Sprintf("At least %s connections free. Fails below %s", n(want), n(e.Num("DB-7", "failConnections")))
	if facts {
		free := d.Free()
		m := fmt.Sprintf("%d free: max_connections is %d, %d reserved, %d in use", free, d.MaxConnections, d.Reserved, d.OtherConns)
		var fix []string
		if float64(d.MaxConnections-d.Reserved-d.OtherConns) < want {
			fix = append(fix, fmt.Sprintf("Raise max_connections to about %s and restart the database.", n(want+float64(d.Reserved+d.OtherConns))))
		}
		if d.UserLimit >= 0 {
			m += fmt.Sprintf(". This user may open %d and has %d open", d.UserLimit, d.UserConns)
			if float64(d.UserLimit-d.UserConns) < want {
				fix = append(fix, "Raise or remove this user's own connection limit (ALTER ROLE ... CONNECTION LIMIT).")
			}
		}
		if d.DatabaseLimit >= 0 {
			m += fmt.Sprintf(". This database allows %d and has %d open", d.DatabaseLimit, d.DatabaseConns)
			if float64(d.DatabaseLimit-d.DatabaseConns) < want {
				fix = append(fix, "Raise or remove this database's own connection limit (ALTER DATABASE ... CONNECTION LIMIT).")
			}
		}
		x := r("DB-7", "Free database connections", highGood(float64(free), want, e.Num("DB-7", "failConnections")), m, need, strings.Join(fix, " "))
		e.val(&x, "freeConnections", float64(free), want)
		add(x)
		s := pass
		if d.Fsync != "on" && e.Bool("DB-8", "requireFsync") || d.SyncCommit == "off" && e.Bool("DB-8", "requireSynchronousCommit") {
			s = fail
		}
		add(r("DB-8", "Durability settings", s, "fsync is "+d.Fsync+", synchronous_commit is "+d.SyncCommit, "fsync on, and synchronous_commit not off", "Turn both on. Without them a crash can lose metadata that Materialize was told is safe."))
	} else {
		add(unk("DB-7", "Free database connections", need))
		add(unk("DB-8", "Durability settings", "fsync on, and synchronous_commit not off"))
	}

	// DB-9
	need = "Logs in with the planned TLS mode and can create schemas and tables"
	switch {
	case d == nil || !f.Has.MetadataURL:
		add(unk("DB-9", "Login and rights", need))
	case !d.Reach.OK:
		add(r("DB-9", "Login and rights", fail, "Could not log in: "+stage(&d.Reach), need, stageFix(&d.Reach)))
	case !facts:
		add(unk("DB-9", "Login and rights", need))
	case !d.CanCreate && d.CreateError == "":
		add(r("DB-9", "Login and rights", unknown, "Logged in, but the rights test did not finish", need, "Run again."))
	case !d.CanCreate:
		add(r("DB-9", "Login and rights", fail, "Logged in, but could not create a schema and table: "+d.CreateError, need, "Grant the user CREATE on the database."))
	default:
		add(r("DB-9", "Login and rights", pass, "Logged in with sslmode="+d.SSLMode+", created and removed a test schema", need, ""))
	}
	if facts {
		s, m := pass, "A writable primary"
		if d.IsStandby {
			s, m = fail, "A read-only standby"
		}
		add(r("DB-10", "Connected to the primary", s, m, "The writable primary", "Point the URL at the primary, or at an address that follows it after a failover."))
		major := float64(d.Version / 10000)
		s = highGood(major, e.Num("DB-11", "passMajor"), e.Num("DB-11", "failBelowMajor"))
		x := r("DB-11", "PostgreSQL version", s, d.VersionText, "Version "+n(e.Num("DB-11", "passMajor"))+" or later", "Upgrade PostgreSQL before the install.")
		if major > e.Num("DB-11", "newestKnownMajor") {
			x.Status, x.Notes = worst(s, warn), []string{"This is newer than the versions this checker knows. Ask Materialize whether it has been tried."}
		}
		add(x)
	} else {
		add(unk("DB-10", "Connected to the primary", "The writable primary"))
		add(unk("DB-11", "PostgreSQL version", "Version "+n(e.Num("DB-11", "passMajor"))+" or later"))
	}

	// DB-12
	need = "No other databases, users or applications"
	var others []string
	if facts {
		var t struct {
			Ignore      []string `yaml:"ignoreDatabases"`
			IgnoreUsers []string `yaml:"ignoreUsers"`
		}
		e.Thresholds("DB-12", &t)
		for _, x := range d.OtherDatabases {
			if !contains(t.Ignore, x) {
				others = append(others, "database "+x)
			}
		}
		for _, x := range d.OtherUsers {
			if !contains(t.IgnoreUsers, x) {
				others = append(others, "user "+x)
			}
		}
	}
	switch {
	case len(others) > 0:
		add(r("DB-12", "Dedicated to Materialize", fail, "Also found "+strings.Join(others, ", "), need, "Use a separate database server for Materialize. If these only do maintenance or monitoring, list them in checks.DB-12.thresholds.ignoreDatabases or ignoreUsers."))
	case a.Dedicated == config.No:
		add(r("DB-12", "Dedicated to Materialize", fail, "Answered: shared with another workload", need, "Use a separate database server for Materialize."))
	case a.Dedicated == "":
		add(r("DB-12", "Dedicated to Materialize", unknown, blank, need, "Set answers.database.dedicated."))
	case !facts:
		add(unk("DB-12", "Dedicated to Materialize", need))
	default:
		add(r("DB-12", "Dedicated to Materialize", pass, "Answered yes, and no other databases or users were seen", need, ""))
	}
	if facts && len(d.Existing) > 0 {
		out[len(out)-1].Notes = append(out[len(out)-1].Notes, "Schemas from an earlier Materialize install were found: "+strings.Join(d.Existing, ", ")+". Use an empty database for a new install.")
	}
	add(e.choice("DB-13", "Database high availability", a.HighAvailability, "Automatic failover that has been tested", "Set up automatic failover and test it.", "answers.database.highAvailability", map[string]string{"automatic-tested": "automaticTested", "standby-untested": "standbyUntested", "none": "none"}))

	// DB-14
	need = fmt.Sprintf("Point-in-time recovery kept for %s days or more, or hourly dumps, with a restore tested", n(e.Num("DB-14", "minRetentionDays")))
	switch {
	case a.BackupMethod == "":
		add(r("DB-14", "Database backups", unknown, blank, need, "Set answers.database.backupMethod."))
	case a.BackupMethod == "none":
		add(r("DB-14", "Database backups", fail, "Answered: none", need, "Set up backups before the install."))
	case a.BackupMethod == "point-in-time" && a.BackupRetentionDays == 0:
		add(r("DB-14", "Database backups", unknown, "Point-in-time recovery, but no retention given", need, "Set answers.database.backupRetentionDays."))
	case a.BackupMethod == "point-in-time" && float64(a.BackupRetentionDays) < e.Num("DB-14", "minRetentionDays"):
		x := r("DB-14", "Database backups", warn, fmt.Sprintf("Kept for %d days", a.BackupRetentionDays), need, "Keep them for longer.")
		e.val(&x, "retentionDays", float64(a.BackupRetentionDays), e.Num("DB-14", "minRetentionDays"))
		if a.RestoreTested != config.Yes { // the retention must not hide this
			x.Status, x.OtherCause = worst(warn, e.policy("DB-14", "untestedRestore")), true
			x.Fix += " Restore one backup to prove it works."
			x.Measured += ", and restoring one is not known to have been tested"
			if a.RestoreTested == "" {
				x.Status = worst(x.Status, unknown)
				x.Fix = "Keep them for longer, and set answers.database.restoreTested."
			}
		}
		add(x)
	case a.RestoreTested == "":
		add(r("DB-14", "Database backups", unknown, "Backups exist, but not stated whether a restore was tested", need, "Set answers.database.restoreTested."))
	case a.RestoreTested == config.No:
		add(r("DB-14", "Database backups", e.policy("DB-14", "untestedRestore"), "Backups exist, restore never tested", need, "Restore one backup to prove it works."))
	default:
		add(r("DB-14", "Database backups", pass, "Answered: "+strings.ReplaceAll(a.BackupMethod, "-", " ")+", restore tested", need, ""))
	}
	return out
}

func pickBetter(a, b report.Status) report.Status {
	if a == fail {
		return b
	}
	return a
}

func (e evaluator) objectStore() []res {
	f, a := e.f, e.Answers.ObjectStorage
	d := f.S3
	why := f.S3Why
	if !f.Has.ObjectStoreURL {
		why = "no object store URL was supplied"
	}
	ok := d != nil && d.Reach.OK
	if d != nil && !d.Reach.OK {
		why = "the object store could not be used: " + stage(&d.Reach)
	} else if d != nil && d.Error != "" {
		why = d.Error
	}
	unk := func(id, title, need string) res {
		return r(id, title, unknown, "Not measured: "+why, need, "Fix that and run again.")
	}
	var out []res
	add := func(x res) { out = append(out, x) }

	need := "Every call Materialize makes works, and data reads back unchanged"
	if ok && len(d.Steps) > 0 {
		x := r("OS-1", "S3 calls behave correctly", pass, fmt.Sprintf("All %d groups of calls worked", len(d.Steps)), need, "")
		bad := 0
		for _, s := range d.Steps {
			if !s.OK {
				bad++
				x.Notes = append(x.Notes, "Failed: "+s.Name+". "+s.Error)
			}
		}
		if bad > 0 {
			x.Status, x.Measured, x.Fix = fail, fmt.Sprintf("%d of %d groups of calls failed", bad, len(d.Steps)), "Send these errors to the storage vendor, and ask Materialize which versions of the product work."
		} else if d.PartsCountMissing {
			x.Status = e.policy("OS-1", "missingPartsCount")
			x.Notes = append(x.Notes, "Reads by part number leave out the x-amz-mp-parts-count header. Recent Materialize versions work around this; confirm that your version does.")
			x.Fix = "Confirm the version with Materialize, or upgrade the object store."
		}
		add(x)
	} else {
		add(unk("OS-1", "S3 calls behave correctly", need))
	}

	need = "On, with old versions that can be listed and restored"
	switch {
	case !ok:
		add(unk("OS-2", "Object versioning", need))
	case d.VersioningStatus != "" && d.VersioningStatus != "Enabled":
		add(r("OS-2", "Object versioning", fail, "Versioning is "+strings.ToLower(d.VersioningStatus), need, "Turn versioning on before Materialize first starts."))
	case d.RestoreTested:
		add(r("OS-2", "Object versioning", pass, "On, and a deleted test object was restored", need, ""))
	case d.VersioningStatus == "":
		add(r("OS-2", "Object versioning", unknown, "Could not read the setting: "+d.VersioningError, need, "Let one of the keys read the bucket's versioning setting, or supply restore credentials."))
	case d.RestoreError != "":
		add(r("OS-2", "Object versioning", fail, "On, but the restore test failed: "+d.RestoreError, need, "Check the restore key's rights, then the store's version support."))
	default:
		add(r("OS-2", "Object versioning", unknown, "On, but restoring was not tested because there are no restore credentials", need, "Supply restore credentials."))
	}

	// OS-3
	keep := float64(e.Answers.Database.BackupRetentionDays) + e.Num("OS-3", "extraDaysAfterBackup")
	abort := e.Num("OS-3", "abortIncompleteUploadDays")
	need = fmt.Sprintf("Old versions expire after %s days or more, incomplete uploads after %s day(s), and no rule touches current objects", n(keep), n(abort))
	switch {
	case !ok:
		add(unk("OS-3", "Lifecycle rules", need))
	case !d.LifecycleRead:
		add(r("OS-3", "Lifecycle rules", e.policy("OS-3", "rulesMissing"), "Could not read the rules: "+d.LifecycleError, need, "Let one of the keys read the lifecycle rules, or confirm them by hand."))
	default:
		x := r("OS-3", "Lifecycle rules", pass, fmt.Sprintf("%d rule(s) apply to this path", len(d.Lifecycle)), need, "Set the lifecycle rules as described.")
		noncur, ab := 0, 0
		for _, ru := range d.Lifecycle {
			if ru.ExpiresCurrent || ru.MovesCurrent {
				x.Status = fail
				x.Notes = append(x.Notes, fmt.Sprintf("Rule %q expires or moves current objects. Materialize would lose data.", ru.ID))
				x.Fix = "Remove that rule before the install."
			}
			if ru.NoncurrentDays > 0 && (noncur == 0 || ru.NoncurrentDays < noncur) {
				noncur = ru.NoncurrentDays
			}
			if ru.AbortUploadDays > 0 && (ab == 0 || ru.AbortUploadDays < ab) { // the earliest rule wins
				ab = ru.AbortUploadDays
			}
		}
		gap := func(s string) {
			x.Status = worst(x.Status, e.policy("OS-3", "rulesMissing"))
			x.Notes = append(x.Notes, s)
		}
		if noncur == 0 {
			gap("No rule removes old versions, so storage use will keep growing.")
		} else if float64(noncur) < keep {
			gap(fmt.Sprintf("Old versions are removed after %d days, sooner than database backups need them.", noncur))
		}
		if ab == 0 {
			gap("No rule removes incomplete uploads. Some stores, MinIO among them, ignore such a rule and have their own setting for it; if yours does, check that setting, and record that both sides accept this warning.")
		} else if float64(ab) > abort {
			gap(fmt.Sprintf("Incomplete uploads are kept for %d days.", ab))
		}
		add(x)
	}

	// OS-4, OS-7
	num := func(k string) float64 { return e.Num("OS-4", k) }
	need = fmt.Sprintf("p50 at most %s ms and p99 at most %s ms. %s above a p50 of %s ms or a p99 of %s ms. Fails if any call takes over %s seconds", n(num("p50PassMs")), n(num("p99PassMs")), e.beyond("OS-4"), n(num("p50FailMs")), n(num("p99FailMs")), n(num("maxFailMs")/1000))
	need7 := fmt.Sprintf("Errors on at most %s%% of calls, over %s minutes. Fails above %s%%, or if a call still fails after retries", n(e.Num("OS-7", "passErrorPercent")), n(e.Num("OS-7", "minDurationSeconds")/60), n(e.Num("OS-7", "failErrorPercent")))
	if ok && d.Complete && d.Calls > 0 {
		st, stuck, p50, p99 := pass, false, 0.0, 0.0
		var parts []string
		for _, p := range []struct {
			n string
			s struct{ P50, P99, Max float64 }
		}{{"write", struct{ P50, P99, Max float64 }{d.Put.P50, d.Put.P99, d.Put.Max}}, {"read", struct{ P50, P99, Max float64 }{d.Get.P50, d.Get.P99, d.Get.Max}}, {"delete", struct{ P50, P99, Max float64 }{d.Delete.P50, d.Delete.P99, d.Delete.Max}}} {
			st = worst(st, lowGood(p.s.P50, num("p50PassMs"), num("p50FailMs")), lowGood(p.s.P99, num("p99PassMs"), num("p99FailMs")))
			stuck = stuck || p.s.Max > num("maxFailMs")
			p50, p99 = max(p50, p.s.P50), max(p99, p.s.P99)
			parts = append(parts, fmt.Sprintf("%s p50 %s ms, p99 %s ms, slowest %s ms", p.n, n(p.s.P50), n(p.s.P99), n(p.s.Max)))
		}
		x := r("OS-4", "Latency of small calls", st, strings.Join(parts, "; "), need, "Look for slow disks or an overloaded gateway, and check the store's chunk size: 10 MiB or more suits Materialize better than 1 or 4 MiB.", fmt.Sprintf("%d MiB objects, %d calls at a time.", e.Run.ObjectStorage.ObjectMiB, e.Run.ObjectStorage.Concurrency))
		e.speed(&x)
		e.val(&x, "p50Ms", p50, num("p50PassMs"))
		e.val(&x, "p99Ms", p99, num("p99PassMs"))
		capped := func(x *res) {
			if d.Capped {
				x.Notes = append(x.Notes, fmt.Sprintf("The test stopped early, because it had written its share of the %s GiB that run.objectStorage.maxWriteGiB allows.", n(e.Run.ObjectStorage.MaxWriteGiB)))
			}
		}
		if stuck {
			x.Status, x.OtherCause = fail, true
			x.Notes = append(x.Notes, fmt.Sprintf("A call took over %s seconds. Materialize gives up on reads that take too long, so this fails whatever tooSlow is set to.", n(num("maxFailMs")/1000)))
		}
		if d.Get.Count == 0 {
			x.Status, x.Measured, x.OtherCause = fail, "No object could be read back", true
		}
		e.short(&x, d.Seconds)
		capped(&x)
		add(x)
		var big, bigBad uint64
		first := d.FirstFailure
		for _, t := range f.Throughput { // the large transfers count too
			if t != nil {
				big, bigBad = big+t.WriteCalls+t.ReadCalls, bigBad+t.WriteErrors+t.ReadErrors
				if first == "" {
					first = t.FirstError
				}
			}
		}
		// The worse of the two tests decides, so that neither hides the other.
		pct := 100 * float64(d.FailedAttempts) / float64(d.Calls)
		if big > 0 {
			pct = max(pct, 100*float64(bigBad)/float64(big))
		}
		st = lowGood(pct, e.Num("OS-7", "passErrorPercent"), e.Num("OS-7", "failErrorPercent"))
		if d.FailedCalls > 0 {
			st = fail
		}
		found := fmt.Sprintf("%d errors in %d small calls over %s minutes, %d still failing after retries", d.FailedAttempts, d.Calls, n(d.Seconds/60), d.FailedCalls)
		if big > 0 {
			found += fmt.Sprintf(". %d errors in %d large transfers", bigBad, big)
		}
		x = r("OS-7", "Errors and throttling", st, found, need7, "Look in the object store's logs for throttling or overload.")
		e.val(&x, "errorPercent", pct, e.Num("OS-7", "passErrorPercent"))
		x.OtherCause = d.FailedCalls > 0
		if first != "" {
			x.Notes = append(x.Notes, "First error: "+first)
		}
		e.short(&x, d.Seconds)
		capped(&x)
		add(x)
	} else {
		if ok && why == "" {
			why = "the latency test did not finish"
		}
		add(unk("OS-4", "Latency of small calls", need))
		add(unk("OS-7", "Errors and throttling", need7))
	}

	// OS-5, OS-6
	needR := fmt.Sprintf("At least %s MiB/s from several nodes at once. %s below %s", n(e.Num("OS-5", "passMiBps")), e.beyond("OS-5"), n(e.Num("OS-5", "failMiBps")))
	needW := fmt.Sprintf("At least %s MiB/s from several nodes at once. %s below %s", n(e.Num("OS-6", "passMiBps")), e.beyond("OS-6"), n(e.Num("OS-6", "failMiBps")))
	var rd, wr, written float64
	wrSecs := math.MaxFloat64
	good, tputWhy := len(f.Throughput) > 0, f.ThroughputWhy
	var notes []string
	var rdCalls, rdBad, wrCalls, wrBad uint64
	cut := false
	for _, t := range f.Throughput {
		if t == nil || t.Error != "" || !t.Complete {
			good = false
			if t != nil && t.Error != "" {
				tputWhy = t.Error
			}
			continue
		}
		rd, wr, written = rd+t.ReadMiBps, wr+t.WriteMiBps, written+t.WriteMiBps*t.WriteSeconds
		rdCalls, rdBad, wrCalls, wrBad = rdCalls+t.ReadCalls, rdBad+t.ReadErrors, wrCalls+t.WriteCalls, wrBad+t.WriteErrors
		wrSecs, cut = min(wrSecs, t.WriteSeconds), cut || t.WriteCapped
		if t.FirstError != "" && len(notes) == 0 {
			notes = append(notes, "Some calls failed. First error: "+t.FirstError)
		}
		if t.Late && len(f.Throughput) > 1 {
			notes = append(notes, "One node started late, so the total may be a little low.")
		}
	}
	if good {
		c := fmt.Sprintf(" MiB/s in total from %d node(s)", len(f.Throughput))
		if want := e.Run.ObjectStorage.ThroughputClients; len(f.Throughput) < want {
			notes = append(notes, fmt.Sprintf("Only %d node(s) were available for a test planned with %d.", len(f.Throughput), want))
		}
		fix := "Add storage nodes or faster disks, raise the store's chunk size to 10 MiB or more, and check the network between the cluster and the store."
		secs := float64(e.Run.ObjectStorage.ThroughputSeconds)
		// A rate made of what happened to get through is no good when calls
		// keep failing, so the limit for errors applies here as well.
		failing := func(x *res, bad, calls uint64) {
			if calls == 0 || bad == 0 {
				return
			}
			pct := 100 * float64(bad) / float64(calls)
			x.Notes = append(x.Notes, fmt.Sprintf("%d of %d transfers failed.", bad, calls))
			if lim := e.Num("OS-7", "failErrorPercent"); pct > lim {
				x.Status, x.OtherCause = fail, true
				x.Fix = "Look in the object store's logs for throttling or overload."
				x.Notes = append(x.Notes, fmt.Sprintf("That is more than the %s%% that OS-7 allows, so the speed says little.", n(lim)))
			}
		}
		x := r("OS-5", "Read throughput", highGood(rd, e.Num("OS-5", "passMiBps"), e.Num("OS-5", "failMiBps")), n(math.Round(rd))+c, needR, fix, append(append([]string{}, notes...), "Reads may have been served from the store's memory, so disks could be slower.")...)
		e.speed(&x)
		e.val(&x, "MiBps", rd, e.Num("OS-5", "passMiBps"))
		if rd == 0 { // nothing worked, which is not a matter of speed
			x.Status, x.OtherCause = fail, true
		}
		failing(&x, rdBad, rdCalls)
		e.short(&x, secs)
		add(x)
		x = r("OS-6", "Write throughput", highGood(wr, e.Num("OS-6", "passMiBps"), e.Num("OS-6", "failMiBps")), n(math.Round(wr))+c, needW, fix, notes...)
		e.speed(&x)
		e.val(&x, "MiBps", wr, e.Num("OS-6", "passMiBps"))
		if wr == 0 {
			x.Status, x.OtherCause = fail, true
		}
		failing(&x, wrBad, wrCalls)
		// A fast store reaches the cap on written data before the time is up.
		// That still counts as a full test if it took in as much as a full one
		// at the passing speed.
		if cut {
			x.Notes = append(x.Notes, fmt.Sprintf("Writing stopped at the share of data that run.objectStorage.maxWriteGiB (%s) allows.", n(e.Run.ObjectStorage.MaxWriteGiB)))
			if written < e.Num("OS-6", "passMiBps")*e.Num("OS-6", "minDurationSeconds") {
				secs = min(secs, wrSecs)
			}
		}
		e.short(&x, secs)
		add(x)
	} else {
		if why == "" || ok && d.Error == "" {
			why = tputWhy
		}
		if why == "" {
			why = "the throughput test did not finish"
		}
		add(unk("OS-5", "Read throughput", needR))
		add(unk("OS-6", "Write throughput", needW))
	}

	add(e.choice("OS-8", "Survives losing one storage node", a.Redundancy, "Several nodes with replication or erasure coding", "Run the object store on several nodes.", "answers.objectStorage.redundancy", map[string]string{"multi-node": "multiNode", "single": "single"}))
	x := e.choice("OS-9", "Product and version reviewed", a.Approval, "Accepted in writing by Materialize for this install", "Tell Materialize the product and version, and wait for written confirmation.", "answers.objectStorage.approval", map[string]string{"approved": "approved", "evaluation-only": "evaluationOnly", "not-reviewed": "notReviewed"})
	if a.Product == "" || a.Version == "" {
		x.Status, x.Fix = worst(x.Status, unknown), "Set answers.objectStorage.product, version and approval."
		x.Measured = "The product and version are not both given"
	} else {
		x.Measured = a.Product + " " + a.Version + ". " + x.Measured
	}
	add(x)

	exp := e.Inputs.ExpectedStoredDataGiB
	pm, fm := e.Num("OS-10", "passMultiple"), e.Num("OS-10", "failMultiple")
	need = fmt.Sprintf("At least %s times the expected data. Fails below %s times", n(pm), n(fm))
	if exp == 0 || a.FreeCapacityGiB == 0 {
		var set []string
		if exp == 0 {
			set = append(set, "inputs.expectedStoredDataGiB")
		}
		if a.FreeCapacityGiB == 0 {
			set = append(set, "answers.objectStorage.freeCapacityGiB")
		}
		add(r("OS-10", "Free capacity", unknown, blank, need, "Set "+strings.Join(set, " and ")+"."))
	} else {
		x := r("OS-10", "Free capacity", highGood(a.FreeCapacityGiB/exp, pm, fm), fmt.Sprintf("Answered: %s GiB free for %s GiB of data, %s times", n(a.FreeCapacityGiB), n(exp), n(a.FreeCapacityGiB/exp)), need, "Add capacity. Old versions are kept for about two weeks, so storage use is higher than the data size.")
		e.val(&x, "timesExpectedData", a.FreeCapacityGiB/exp, pm)
		add(x)
	}
	switch {
	case !ok || d.ListError != "":
		if ok {
			why = d.ListError
		}
		add(unk("OS-11", "Bucket or path is unused", "Empty"))
	case d.HeldKeys > 0:
		add(r("OS-11", "Bucket or path is unused", fail, "Holds other data, for example "+d.ExampleKey, "Empty", "Give Materialize an empty bucket or its own path."))
	default:
		add(r("OS-11", "Bucket or path is unused", pass, "Empty", "Empty", ""))
	}
	need = fmt.Sprintf("Same site, with a p50 round trip of at most %s ms. %s above %s ms", n(e.Num("OS-12", "p50PassMs")), e.beyond("OS-12"), n(e.Num("OS-12", "p50FailMs")))
	switch {
	case a.SameSite == config.No:
		add(r("OS-12", "Object store location", e.policy("OS-12", "otherSite"), "Answered: another site", need, "Use an object store in the same site as the cluster."))
	case !ok || d.RTT.Count == 0:
		if ok {
			why = "no connection could be timed"
		}
		add(unk("OS-12", "Object store location", need))
	default:
		s := lowGood(d.RTT.P50, e.Num("OS-12", "p50PassMs"), e.Num("OS-12", "p50FailMs"))
		x := r("OS-12", "Object store location", s, fmt.Sprintf("Round trip p50 %s ms, p99 %s ms", n(d.RTT.P50), n(d.RTT.P99)), need, "Use an object store in the same site as the cluster.")
		e.speed(&x)
		e.val(&x, "p50Ms", d.RTT.P50, e.Num("OS-12", "p50PassMs"))
		if a.SameSite == "" && x.Status != fail {
			x.Status, x.Fix = unknown, "Set answers.objectStorage.sameSite."
			x.Measured += ", but not stated whether it is in the same site"
		}
		add(x)
	}
	return out
}

func parseVer(s string) (v [3]int, ok bool) {
	p := strings.SplitN(strings.TrimPrefix(strings.TrimSpace(s), "v"), ".", 3)
	if len(p) < 2 {
		return v, false
	}
	for i, x := range p {
		x = strings.TrimRight(regexp.MustCompile(`^\d*`).FindString(x), "")
		k, err := strconv.Atoi(x)
		if err != nil {
			return v, false
		}
		v[i] = k
	}
	return v, true
}

func less(a, b string) bool {
	x, _ := parseVer(a)
	y, _ := parseVer(b)
	for i := range x {
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return false
}

// minor drops the patch part, so 1.38.2 counts as 1.38.
func minor(s string) string {
	v, _ := parseVer(s)
	return fmt.Sprintf("%d.%d", v[0], v[1])
}

func (e evaluator) kubernetes() []res {
	k, a := e.f.Kube, e.Answers.Kubernetes
	var out []res
	add := func(x res) { out = append(out, x) }
	unk := func(id, title, need string) {
		add(r(id, title, unknown, "Not measured: "+e.f.KubeWhy, need, "Fix that and run again."))
	}
	lo, from, to := e.Str("K8-1", "minimum"), e.Str("K8-1", "supportedFrom"), e.Str("K8-1", "supportedTo")
	need := fmt.Sprintf("%s to %s, or an older one your vendor still supports. Fails below %s", from, to, lo)
	switch {
	case k == nil:
		unk("K8-1", "Kubernetes version", need)
	default:
		m := minor(k.Version)
		x := r("K8-1", "Kubernetes version", pass, k.Version, need, "Upgrade Kubernetes.")
		switch {
		case less(m, lo):
			x.Status = fail
		case less(m, from) && a.VersionVendorSupported == config.Yes:
			x.Measured += ", still supported by your vendor"
		case less(m, from):
			x.Status = warn
			x.Fix = "Upgrade Kubernetes, or set answers.kubernetes.versionVendorSupported to yes if your vendor still supports this version."
		case less(to, m):
			x.Status = warn
			x.Fix = "This is newer than the versions this checker knows. Ask Materialize whether it has been tried."
		}
		add(x)
	}

	// K8-2
	hours := e.Num("K8-2", "restartWindowHours")
	need = fmt.Sprintf("Every node Ready, and system pods running with no restart in the last %s hours", n(hours))
	if k == nil {
		unk("K8-2", "Node and system pod health", need)
	} else {
		looked := 0
		x := r("K8-2", "Node and system pod health", pass, "", need, "Fix the cluster before the install.")
		for _, nd := range k.Nodes {
			if !e.Bool("K8-2", "allNodes") && !nd.Selected {
				continue
			}
			looked++
			if !nd.Ready {
				x.Status = fail
				x.Notes = append(x.Notes, "Node "+nd.Name+" is not Ready.")
			}
		}
		for _, p := range k.SystemPods {
			switch {
			case !p.Running:
				x.Status = fail
				x.Notes = append(x.Notes, "Pod "+p.Name+" is not running: "+p.State+".")
			case e.f.Now.Sub(p.LastRestart).Hours() < hours:
				x.Status = worst(x.Status, warn)
				x.Notes = append(x.Notes, "Pod "+p.Name+" restarted at "+p.LastRestart.UTC().Format("2006-01-02 15:04 UTC")+".")
			}
		}
		if k.NodesErr != "" || k.SystemPodsErr != "" || len(k.SystemPods) == 0 {
			x.Status = worst(x.Status, unknown)
			x.Notes = append(x.Notes, "Could not see everything: "+join("; ", k.NodesErr, k.SystemPodsErr)+".")
			if len(k.SystemPods) == 0 {
				x.Notes = append(x.Notes, "No system pods were found. Check checks.K8-2.thresholds.systemNamespaces.")
			}
		}
		x.Measured = fmt.Sprintf("%d node(s) Ready, %d system pods running", looked, len(k.SystemPods))
		if x.Status != pass {
			x.Measured = "Problems found"
			if x.Status == unknown {
				x.Measured = "Not fully checked"
			}
		}
		add(x)
	}

	// K8-3
	need = "Runs other production workloads, or stable for " + n(e.Num("K8-3", "passAgeDays")) + " days"
	switch {
	case a.RunsOtherWorkloads == config.Yes:
		add(r("K8-3", "Cluster age and use", pass, "Answered: runs other workloads", need, ""))
	case k == nil:
		unk("K8-3", "Cluster age and use", need)
	case k.Created.IsZero():
		add(r("K8-3", "Cluster age and use", unknown, "Not measured: "+k.CreatedErr, need, "Fix that and run again."))
	default:
		days := e.f.Now.Sub(k.Created).Hours() / 24
		s := pass
		if days < e.Num("K8-3", "passAgeDays") {
			s = warn
		}
		add(r("K8-3", "Cluster age and use", s, n(math.Floor(days))+" days old", need, "Run other workloads on it first, or plan extra time for cluster problems."))
	}

	// K8-4
	need = "Can create custom resource definitions, cluster roles, bindings and namespaces"
	switch {
	case k != nil && k.RightsKnown && len(k.RightsMissing) == 0 && k.RightsMayNotGrant:
		add(r("K8-4", "Installer's rights", e.policy("K8-4", "mayNotGrant"), "Can create all of them, but may not be allowed to hand out the rights in the operator's cluster role", need,
			"Run the install as a cluster administrator, or give the installer the verbs escalate and bind on cluster roles.",
			"Kubernetes refuses a new cluster role that holds rights its creator does not have. To find out, send the operator chart's output through kubectl apply --dry-run=server as the installer."))
	case k != nil && k.RightsKnown && len(k.RightsMissing) == 0:
		add(r("K8-4", "Installer's rights", pass, "All present", need, ""))
	case k != nil && k.RightsKnown:
		add(r("K8-4", "Installer's rights", fail, "Cannot create "+strings.Join(k.RightsMissing, ", "), need, "Run the install as a cluster administrator."))
	case a.InstallerCanInstall == config.Yes:
		add(r("K8-4", "Installer's rights", pass, "Answered: yes. Not measured", need, ""))
	case a.InstallerCanInstall == config.No:
		add(r("K8-4", "Installer's rights", fail, "Answered: no", need, "Run the install as a cluster administrator."))
	default:
		w := e.f.KubeWhy
		if k != nil {
			w = k.RightsWhy
		}
		add(r("K8-4", "Installer's rights", unknown, "Not measured: "+w, need, "Set inputs.installer.user to the person or account that will run the install, or answers.kubernetes.installerCanInstall."))
	}

	need = "Helm " + e.Str("K8-5", "minimum") + " or later on the install machine"
	if _, ok := parseVer(a.HelmVersion); a.HelmVersion == "" {
		add(r("K8-5", "Helm version", unknown, blank, need, "Run helm version on the install machine and set answers.kubernetes.helmVersion."))
	} else if !ok {
		add(r("K8-5", "Helm version", unknown, fmt.Sprintf("%q is not a version", a.HelmVersion), need, "Set answers.kubernetes.helmVersion, for example 3.19.0."))
	} else {
		s := pass
		if less(a.HelmVersion, e.Str("K8-5", "minimum")) {
			s = fail
		}
		add(r("K8-5", "Helm version", s, "Answered: "+a.HelmVersion, need, "Upgrade Helm."))
	}

	// K8-6
	need = "cert-manager running and able to issue a test certificate, or a usable certificate of your own"
	switch {
	case k == nil:
		unk("K8-6", "Certificates", need)
	case e.Inputs.TLSSecret != "" && k.TLSCert != nil:
		add(e.ownCert(k))
	case k.CertUnknown && !k.CertIssued:
		add(r("K8-6", "Certificates", unknown, "Not checked: "+join("; ", k.TLSSecretErr, k.CertManagerWhy, k.CertErr), need, "Fix that and run again."))
	case !k.CertIssued && k.TLSSecretErr+k.CertManagerWhy+k.CertErr == "":
		add(r("K8-6", "Certificates", unknown, "Not checked, because the test pods could not be set up", need, "Fix that and run again."))
	case e.Inputs.TLSSecret != "" && !k.CertIssued:
		add(r("K8-6", "Certificates", fail, "TLS secret "+e.Inputs.TLSSecret+" could not be used: "+k.TLSSecretErr, need, "Create the secret in the instance namespace."))
	case k.CertIssued && k.CertIssuer == "":
		add(r("K8-6", "Certificates", unknown, "cert-manager works, but your issuer was not tested, because none is named", need, "Set inputs.certificateIssuer.", "The test certificate came from a temporary self-signed issuer."))
	case k.CertIssued:
		add(r("K8-6", "Certificates", pass, "cert-manager issued a test certificate from "+k.CertIssuer, need, ""))
	case !k.CertManager:
		add(r("K8-6", "Certificates", fail, "cert-manager is not usable: "+k.CertManagerWhy, need, "Install cert-manager, or name your own certificate in inputs.tlsSecret."))
	default:
		add(r("K8-6", "Certificates", fail, "cert-manager did not issue a test certificate: "+k.CertErr, need, "Check the cert-manager logs and the issuer."))
	}

	// K8-7
	label := e.Str("K8-7", "label")
	need = "Label " + label + " on every Materialize node"
	if k == nil || len(e.targets()) == 0 {
		w := "no node matches the node selector"
		if k == nil {
			w = e.f.KubeWhy
		}
		add(r("K8-7", "Zone labels", unknown, "Not measured: "+w, need, "Fix that and run again."))
	} else {
		var no []string
		zones := map[string]bool{}
		for _, x := range e.targets() {
			zones[x.Labels[label]] = true
			if x.Labels[label] == "" {
				no = append(no, x.Name)
			}
		}
		if len(no) > 0 {
			add(r("K8-7", "Zone labels", e.policy("K8-7", "missing"), "Missing on "+some(no), need, "Label each node with its rack or room. If there is only one, give every node the same value."))
		} else {
			add(r("K8-7", "Zone labels", pass, fmt.Sprintf("Present on every Materialize node, %d zone(s)", len(zones)), need, ""))
		}
	}

	// K8-8
	pm, fm := e.Num("K8-8", "passMs"), e.Num("K8-8", "failMs")
	need = fmt.Sprintf("Within %s ms. Fails above %s ms", n(pm), n(fm))
	pairs, gaps, w := e.pairs()
	switch {
	case w != "" && pairs == nil:
		add(r("K8-8", "Clock agreement between nodes", unknown, "Not measured: "+w, need, "Fix that and run again."))
	case len(pairs) == 0 && w == "":
		add(r("K8-8", "Clock agreement between nodes", na, "Only one Materialize node", need, ""))
	default:
		worstMs, who := 0.0, ""
		for _, p := range pairs {
			// A difference smaller than the measurement error counts as none.
			if v := max(0, math.Abs(p.OffsetMs)-p.OffsetErrMs); p.RTT.Count > 0 && v >= worstMs {
				worstMs, who = v, p.from+" and "+p.Node
			}
		}
		x := r("K8-8", "Clock agreement between nodes", lowGood(worstMs, pm, fm), fmt.Sprintf("Largest difference %s ms, between %s", n(worstMs), who), need, "Point every node at the same time servers and check that time sync is running.")
		e.val(&x, "differenceMs", worstMs, pm)
		if gaps || who == "" {
			x.Status, x.Notes = worst(x.Status, unknown), []string{"Some pairs of nodes could not be compared."}
		}
		add(x)
	}

	add(e.admission())
	return out
}

// join joins the parts that are not empty.
func join(sep string, parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), sep)
}

// LargestProcess is the size of the biggest process of the planned clusters.
func LargestProcess(c *config.Config) (cpu, memMiB float64) {
	_, _, _, cpu, memMiB, _ = evaluator{c, nil}.processes()
	return
}

// ownCert rates the certificate in inputs.tlsSecret.
func (e evaluator) ownCert(k *Kube) res {
	c, days := k.TLSCert, e.Num("K8-6", "warnExpiryDays")
	secret := "TLS secret " + e.Inputs.TLSSecret
	x := r("K8-6", "Certificates", pass, "", "A certificate with its key that covers your hostnames, leads to a trusted CA and lasts more than "+n(days)+" days", "")
	left := c.NotAfter.Sub(e.f.Now).Hours() / 24
	switch {
	case c.Problem != "":
		x.Status, x.Measured = fail, secret+" cannot be used: "+c.Problem
		x.Fix = "Store the certificate as tls.crt, followed by any intermediate ones, and its unencrypted key as tls.key."
		return x
	case left <= 0:
		x.Status, x.Measured, x.Fix = fail, "The certificate in "+secret+" expired on "+c.NotAfter.Format("2006-01-02"), "Renew it."
		return x
	case e.f.Now.Before(c.NotBefore):
		x.Status, x.Measured, x.Fix = fail, "The certificate in "+secret+" is not valid until "+c.NotBefore.Format("2006-01-02 15:04 MST"), "Wait until then, or have a new one issued."
		return x
	}
	x.Measured = secret + ": valid until " + c.NotAfter.Format("2006-01-02")
	var fixes []string
	if e.val(&x, "daysLeft", left, days); left < days {
		x.Status = warn
		fixes = append(fixes, "Renew the certificate before the install.")
	}
	other := func(s report.Status, found, fix string, notes ...string) {
		x.Measured += ". " + found
		if s != pass {
			x.Status, x.OtherCause = worst(x.Status, s), true
			fixes = append(fixes, fix)
		}
		x.Notes = append(x.Notes, notes...)
	}
	if len(c.WrongFor) > 0 {
		other(e.policy("K8-6", "wrongHostname"), "It does not cover "+strings.Join(c.WrongFor, " or "), "Have a certificate issued for every name in inputs.hostnames.")
	}
	if e.Inputs.Hostnames.SQL == "" && e.Inputs.Hostnames.Console == "" {
		x.Notes = append(x.Notes, "It was not compared with any hostname, because inputs.hostnames is blank.")
	}
	if c.Unverified != "" {
		other(e.policy("K8-6", "unverified"), "It could not be traced to a trusted CA: "+c.Unverified, "Add the missing intermediate certificates to tls.crt, or put your private CA in ca-bundle.pem.",
			"Clients that check certificates will refuse it, unless they trust its CA.")
	}
	if e.Inputs.V1CRD == config.Yes && !k.CertManager {
		other(e.policy("K8-6", "v1CRDWithoutCertManager"), "cert-manager is not usable: "+k.CertManagerWhy, "Install cert-manager, or give the operator chart a certificate of its own for its webhook.",
			"The v1 custom resource comes with a webhook, and by default the operator chart gets that certificate from cert-manager.")
	}
	x.Fix = strings.Join(fixes, " ")
	return x
}

// admission rates whether Kubernetes would let Materialize's own pods in.
func (e evaluator) admission() res {
	x := r("K8-9", "Materialize's pods are allowed", pass, "", "Policies, quotas and webhooks accept the pods Materialize will create", "")
	k := e.f.Kube
	if k == nil || len(k.Admission) == 0 {
		w := join("; ", e.f.KubeWhy, e.f.NodesWhy)
		if w == "" {
			w = "the test did not run"
		}
		x.Status, x.Measured, x.Fix = unknown, "Not measured: "+w, "Fix that and run again."
		return x
	}
	var no, maybe, ok []string
	instead := map[string]bool{}
	for _, a := range k.Admission {
		switch {
		case a.Unknown != "":
			maybe = append(maybe, a.Pod)
			x.Notes = append(x.Notes, "No answer for "+a.Pod+": "+a.Unknown)
		case a.Rejected != "" && a.Instead != "":
			maybe = append(maybe, a.Pod)
			x.Notes = append(x.Notes, "Refused for "+a.Pod+", but only in the checker's own namespace: "+a.Rejected)
		case a.Rejected != "":
			no = append(no, a.Pod)
			x.Notes = append(x.Notes, "Refused for "+a.Pod+" in "+a.Namespace+": "+a.Rejected)
		default:
			ok = append(ok, a.Pod)
		}
		if a.Instead != "" && !instead[a.Instead] {
			instead[a.Instead] = true
			x.Notes = append(x.Notes, "Tried in "+a.Namespace+" instead, because "+a.Instead+".")
		}
	}
	const real = "Create Materialize's namespaces with their policies, name them in the inputs, and let the checker create pods there. With Helm, set rbac.podAdmission to true."
	switch {
	case len(no) > 0:
		x.Status, x.Measured = fail, "Refused: "+strings.Join(no, ", ")
		x.Fix = "Change the policy or quota in the notes, or exempt Materialize's namespaces from it."
		x.Notes = append(x.Notes, "These were single test pods in a dry run. If a policy only objects to pods without an owner, it will not stop Materialize.")
	case len(maybe) > 0:
		x.Status, x.Measured, x.Fix = unknown, "No clear answer for "+strings.Join(maybe, ", "), "Fix what the notes say and run again."
		if len(instead) > 0 {
			x.Fix = real
		}
	case len(instead) > 0:
		x.Status, x.Measured, x.Fix = e.policy("K8-9", "otherNamespace"), "Accepted, but not all were tried in Materialize's own namespaces", real
	default:
		x.Measured = "Accepted in a dry run: " + strings.Join(ok, ", ")
	}
	return x
}

// speed applies the tooSlow policy to a result that was only rated on speed.
// Those limits are recommendations, so by default a miss is a warning, but one
// that stands out in the report.
func (e evaluator) speed(x *res) {
	if x.Status == fail {
		x.Status, x.FarTooSlow = e.policy(x.ID, "tooSlow"), true
	}
}

// beyond names what happens past a speed limit.
func (e evaluator) beyond(id string) string {
	if e.policy(id, "tooSlow") == fail {
		return "Fails"
	}
	return "Far too slow"
}

// val records a number the check was rated on, and whether it misses the
// passing limit. An accepted warning is tied to these numbers.
func (e evaluator) val(x *res, name string, v, passAt float64) {
	better, ok := config.Measures[x.ID][name]
	if !ok {
		panic("config.Measures lacks " + x.ID + " " + name)
	}
	if math.IsNaN(v) || math.IsInf(v, 0) { // not a number anyone can accept
		x.OtherCause = true
		return
	}
	out := v > passAt
	if better == config.HigherIsBetter {
		out = v < passAt
	}
	x.Values = append(x.Values, report.Value{Name: name, Value: v, Outside: out})
}

// placement rates whether the nodes meant for Materialize can take its pods.
func (e evaluator) placement(ran int, need string) res {
	f := e.f
	x := r("IN-11", "Node selector and tolerations", pass, "", need, "")
	selected, open := 0, false
	for _, nd := range f.Kube.Nodes {
		if nd.Selected {
			selected++
		}
		if nd.Unusable != "" {
			x.Status = worst(x.Status, e.policy(x.ID, "unusableNode"))
			x.Fix = "Make these nodes usable, or correct inputs.nodeSelector and inputs.tolerations so that they no longer count."
			x.Notes = append(x.Notes, "Not tested: "+nd.Name+", "+nd.Unusable+".")
		}
		open = open || nd.OpenControlPlane
	}
	for _, nd := range f.Kube.Nodes {
		if nd.LeftOut != "" {
			x.Notes = append(x.Notes, "Not counted as a Materialize node: "+nd.Name+", "+nd.LeftOut+".")
		}
	}
	x.Measured = fmt.Sprintf("A test pod ran on %d of %d nodes meant for Materialize", ran, selected)
	if open && e.policy(x.ID, "openControlPlane") != pass {
		x.Status = worst(x.Status, e.policy(x.ID, "openControlPlane"))
		x.Measured += ". Its pods could also land on the control plane"
		x.Fix = strings.TrimSpace(x.Fix + " Set inputs.nodeSelector, and the same selector in the operator chart and for the instance, or taint the control-plane nodes. If Materialize is meant to share them, name them with inputs.nodeSelector.")
	}
	switch {
	case selected == 0:
		x.Status, x.Fix = fail, "Check the node labels, the taints and the tolerations. To run Materialize on control-plane nodes, name them with inputs.nodeSelector."
	case f.NodesWhy != "":
		x.Status, x.Fix = worst(x.Status, unknown), "Fix that and run again."
		x.Notes = append([]string{"No test pod was started: " + f.NodesWhy + "."}, x.Notes...)
	case ran < len(f.Nodes):
		x.Status, x.Fix = fail, "Check the node labels, the taints and the tolerations."
	}
	return x
}

// short keeps a load test that ran for less than its minimum from passing.
func (e evaluator) short(x *res, seconds float64) {
	if need := e.Num(x.ID, "minDurationSeconds"); seconds < need*0.99 {
		e.val(x, "seconds", seconds, need*0.99)
		if x.Status == pass {
			x.Status, x.Fix = warn, "Run the test at its full length. Nothing else is wrong so far."
		}
		x.Notes = append(x.Notes, fmt.Sprintf("The test was shortened to %s seconds. A pass needs %s, because stalls come and go.", n(math.Round(seconds)), n(need)))
	}
}

func some(s []string) string {
	if len(s) > 5 {
		return strings.Join(s[:5], ", ") + fmt.Sprintf(" and %d more", len(s)-5)
	}
	return strings.Join(s, ", ")
}

func (e evaluator) targets() (out []NodeInfo) {
	if e.f.Kube == nil {
		return nil
	}
	for _, x := range e.f.Kube.Nodes {
		if x.Target {
			out = append(out, x)
		}
	}
	return
}

type pair struct {
	probe.PeerResult
	from string
}

// pairs lists every measured pair of nodes. gaps is true when some pairs
// could not be measured.
func (e evaluator) pairs() (out []pair, gaps bool, why string) {
	if e.f.Kube == nil {
		return nil, true, e.f.KubeWhy
	}
	if len(e.f.Nodes) == 0 {
		return nil, true, "no node matches the node selector"
	}
	out = []pair{}
	for _, x := range e.f.Nodes {
		if x.PeersWhy != "" {
			gaps, why = true, x.Name+": "+x.PeersWhy
			continue
		}
		for _, p := range x.Peers {
			out = append(out, pair{p, x.Name})
			if p.Error != "" {
				gaps = true
			}
		}
		if len(x.Peers) < len(e.f.Nodes)-1 {
			gaps, why = true, "not every node could be reached"
		}
	}
	if len(out) == 0 && why != "" {
		out = nil
	}
	return
}

func (e evaluator) capacity() []res {
	f := e.f
	t := e.targets()
	var out []res
	add := func(x res) { out = append(out, x) }
	why := f.KubeWhy
	if f.Kube != nil {
		why = "no node matches the node selector"
		if f.Kube.NodesErr != "" {
			why = f.Kube.NodesErr
		}
	}
	unk := func(id, title, need string) {
		add(r(id, title, unknown, "Not measured: "+why, need, "Fix that and run again."))
	}
	_, cpu, mem, maxCPU, maxMem, _ := e.processes()
	noPlan := "Set inputs.plannedClusters."
	pg, fg := e.Num("ND-1", "passGiBPerVCPU"), e.Num("ND-1", "failGiBPerVCPU")
	n1 := fmt.Sprintf("About 8 GiB for each vCPU, at least %s. Fails below %s", n(pg), n(fg))
	n2 := "The largest planned cluster process fits in the free CPU and memory of one node"
	pm, fm := e.Num("ND-3", "passMultiple"), e.Num("ND-3", "failMultiple")
	n3 := fmt.Sprintf("Free capacity of at least %s times the plan. Fails below %s times", n(pm), n(fm))
	n4 := fmt.Sprintf("%s or more nodes on separate physical hosts", n(e.Num("ND-4", "passNodes")))
	n6 := "ARM or x86, with one type across all Materialize nodes"
	if len(t) == 0 {
		unk("ND-1", "Memory for each vCPU", n1)
		unk("ND-2", "Largest cluster fits on one node", n2)
		unk("ND-3", "Room for an upgrade", n3)
		unk("ND-4", "Number of nodes", n4)
	} else {
		low, who := math.MaxFloat64, ""
		var freeCPU, freeMem float64
		fits := false
		archs := map[string]int{}
		for _, x := range t {
			if v := x.MemGiB / x.CPU; v < low {
				low, who = v, x.Name
			}
			freeCPU += max(0, x.FreeCPU)
			freeMem += max(0, x.FreeMiB)
			fits = fits || x.FreeCPU >= maxCPU && x.FreeMiB >= maxMem
			archs[x.Arch]++
		}
		x := r("ND-1", "Memory for each vCPU", highGood(low, pg, fg), fmt.Sprintf("Lowest is %s GiB for each vCPU, on %s", n(low), who), n1, "Use nodes with more memory for each vCPU.")
		e.val(&x, "GiBPerVCPU", low, pg)
		add(x)
		if f.Kube.PodsErr != "" {
			why = "free capacity is unknown, because " + f.Kube.PodsErr
			unk("ND-2", "Largest cluster fits on one node", n2)
			unk("ND-3", "Room for an upgrade", n3)
		} else if maxCPU == 0 {
			add(r("ND-2", "Largest cluster fits on one node", unknown, "No planned clusters given", n2, noPlan))
			add(r("ND-3", "Room for an upgrade", unknown, "No planned clusters given", n3, noPlan))
		} else {
			s, m := pass, "Fits"
			if !fits {
				s, m = fail, "Does not fit on any node"
			}
			add(r("ND-2", "Largest cluster fits on one node", s, fmt.Sprintf("%s: it needs %s CPUs and %s GiB", m, n(maxCPU), n(math.Ceil(maxMem/1024))), n2, "Add a larger node, free up capacity, or plan a smaller cluster size."))
			cpu += e.Num("ND-3", "baseCPU")
			mem += e.Num("ND-3", "baseMemoryMiB")
			m2 := min(freeCPU/cpu, freeMem/mem)
			s = highGood(m2, pm, fm)
			x := r("ND-3", "Room for an upgrade", s, fmt.Sprintf("%s times: %s CPUs and %s GiB free, for a plan of %s CPUs and %s GiB", n(m2), n(math.Floor(freeCPU)), n(math.Floor(freeMem/1024)), n(cpu), n(math.Ceil(mem/1024))), n3, "Add nodes. An upgrade without downtime runs two copies for a short time.")
			e.val(&x, "timesPlan", m2, pm)
			if s == warn && e.Inputs.RolloutMethod == "zero-downtime" {
				x.Status = fail
				x.Notes = append(x.Notes, "The planned rollout method is zero downtime, which needs the full amount.")
			}
			add(x)
		}
		// ND-4
		cnt := float64(len(t))
		s := highGood(cnt, e.Num("ND-4", "passNodes"), e.Num("ND-4", "warnNodes"))
		x = r("ND-4", "Number of nodes", s, fmt.Sprintf("%d node(s)", len(t)), n4, "Add nodes on separate physical hosts.")
		e.val(&x, "nodes", cnt, e.Num("ND-4", "passNodes"))
		switch e.Answers.Kubernetes.SeparatePhysicalHosts {
		case config.No:
			x.Status = worst(x.Status, e.policy("ND-4", "sharedPhysicalHost"))
			x.OtherCause = true
			x.Measured += ", some on the same physical host"
		case "":
			if len(t) > 1 {
				x.Status = worst(x.Status, unknown)
				x.Measured += ", not stated whether they are on separate physical hosts"
				x.Fix = "Set answers.kubernetes.separatePhysicalHosts."
			}
		default:
			x.Measured += ", answered: separate physical hosts"
		}
		add(x)
	}

	// ND-5
	ps, fs := e.Num("ND-5", "passStealPercent"), e.Num("ND-5", "failStealPercent")
	n5 := fmt.Sprintf("Bare metal, or virtual machines with full reservations, and CPU steal below %s%%. Fails above %s%%", n(ps), n(fs))
	steal, read, virtual, gaps := 0.0, 0, false, ""
	for _, x := range f.Nodes {
		if x.Facts == nil || !x.Facts.StealRead {
			gaps = x.Name
			continue
		}
		read++
		steal, virtual = max(steal, x.Facts.StealPercent), virtual || x.Facts.Virtual
	}
	mt := e.Answers.Kubernetes.MachineType
	switch {
	case mt == "vm-overcommitted":
		add(r("ND-5", "Real CPU and memory", e.policy("ND-5", "overcommitted"), "Answered: virtual machines with overcommitted CPU or memory", n5, "Reserve all CPU and memory for these machines in the hypervisor."))
	case read == 0:
		w := f.KubeWhy
		if f.Kube != nil {
			w = "no node could be inspected"
		}
		add(r("ND-5", "Real CPU and memory", unknown, "Not measured: "+w, n5, "Fix that and run again."))
	default:
		x := r("ND-5", "Real CPU and memory", lowGood(steal, ps, fs), fmt.Sprintf("Highest CPU steal %s%%", n(math.Round(steal*100)/100)), n5, "Reserve all CPU and memory for these machines in the hypervisor.")
		e.val(&x, "stealPercent", steal, ps)
		kind := map[string]string{"bare-metal": "answered: bare metal", "vm-full-reservation": "answered: virtual machines with full reservations"}[mt]
		if mt == "" && !virtual {
			kind = "no sign of virtualization"
		}
		if mt == "bare-metal" && virtual {
			x.Notes = append(x.Notes, "The answer says bare metal, but at least one node looks like a virtual machine.")
			x.Status, x.OtherCause = worst(x.Status, warn), true
		}
		if kind == "" {
			x.Status, kind = worst(x.Status, unknown), "virtual machines, not stated whether CPU and memory are reserved"
			x.Fix = "Set answers.kubernetes.machineType."
		}
		if gaps != "" {
			x.Status = worst(x.Status, unknown)
			x.Notes = append(x.Notes, "Not measured on "+gaps+".")
		}
		x.Measured += ", " + kind
		add(x)
	}

	if len(t) == 0 {
		unk("ND-6", "CPU type", n6)
	} else {
		var th struct {
			Supported []string `yaml:"supported"`
		}
		e.Thresholds("ND-6", &th)
		set := map[string]bool{}
		s := pass
		for _, x := range t {
			set[x.Arch] = true
			if !contains(th.Supported, x.Arch) {
				s = fail
			}
		}
		var l []string
		for a := range set {
			l = append(l, a)
		}
		sort.Strings(l)
		if len(l) > 1 {
			s = worst(s, e.policy("ND-6", "mixed"))
		}
		add(r("ND-6", "CPU type", s, strings.Join(l, " and "), n6, "Use one supported CPU type for all Materialize nodes."))
	}
	return out
}

func (e evaluator) swap() []res {
	titles := []string{"Disk used for swap", "Swap size", "Pods can use swap", "Kubernetes swap setup", "Swap node label", "Swap disk speed", "Kernel settings"}
	id := func(i int) string { return fmt.Sprintf("SW-%d", i) }
	var out []res
	if e.Inputs.Swap == config.No {
		for i, t := range titles {
			out = append(out, r(id(i+1), t, na, "Swap will not be used. See IN-12", "", ""))
		}
		return out
	}
	pr, fr := e.Num("SW-2", "passMultipleOfRAM"), e.Num("SW-2", "failMultipleOfRAM")
	stable := e.Str("SW-4", "stableSwapVersion")
	label, value := e.Str("SW-5", "label"), e.Str("SW-5", "value")
	num := func(k string) float64 { return e.Num("SW-6", k) }
	needs := []string{
		"NVMe disks attached to the node itself. Network storage is not supported",
		fmt.Sprintf("At least %s times the node's memory. Fails below %s times", n(pr), n(fr)),
		"A pod with a memory request below its limit is allowed to use swap",
		"failSwapOn: false, LimitedSwap and cgroup v2, on Kubernetes " + stable + " or later",
		label + "=" + value + " on every Materialize node",
		fmt.Sprintf("At least %s IOPS of 4 KiB and a p99 of at most %s ms. %s below %s IOPS or above %s ms", n(num("passIOPS")), n(num("p99PassMs")), e.beyond("SW-6"), n(num("failIOPS")), n(num("p99FailMs"))),
		"",
	}
	var th struct {
		Sysctls map[string]float64 `yaml:"sysctls"`
	}
	e.Thresholds("SW-7", &th)
	var keys []string
	for k := range th.Sysctls {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i > 0 {
			needs[6] += ", "
		}
		needs[6] += k + "=" + n(th.Sysctls[k])
	}

	why := e.f.KubeWhy
	if e.f.Kube != nil {
		why = "no node could be inspected"
	}
	// Each check is rated on every node, and the worst node decides.
	acc := make([]res, 7)
	for i := range acc {
		acc[i] = r(id(i+1), titles[i], na, "", needs[i], "")
	}
	put := func(i int, s report.Status, node, m, fix string) {
		x := &acc[i-1]
		if x.Measured == "" || worst(s, x.Status) != x.Status {
			x.Status, x.Measured, x.Fix = worst(s, x.Status), node+": "+m, fix
		}
	}
	lowTimes, lowIOPS, highP99 := math.MaxFloat64, math.MaxFloat64, -1.0
	swapFix := "Set up swap on a local NVMe disk on each Materialize node, and let the kubelet use it."
	for _, x := range e.f.Nodes {
		if x.Facts == nil {
			for _, i := range []int{1, 2, 3, 4, 6, 7} {
				put(i, unknown, x.Name, "not measured, "+x.Why, "Fix that and run again.")
			}
			continue
		}
		d := x.Facts
		var total int64
		for _, s := range d.Swap {
			total += s.SizeKiB
		}
		switch {
		case !d.SwapRead:
			put(1, unknown, x.Name, "swap could not be read", "")
			put(2, unknown, x.Name, "swap could not be read", "")
		case total == 0:
			put(1, fail, x.Name, "no swap is set up", swapFix)
			put(2, fail, x.Name, "no swap is set up", swapFix)
			lowTimes = 0
		default:
			for _, s := range d.Swap {
				kind, w := s.Kind, s.Why
				ans := e.Answers.Kubernetes.SwapDisk
				st := unknown
				if kind != "unknown" {
					st = e.policy("SW-1", kind)
				} else if ans != "" {
					st = e.policy("SW-1", ans)
					w += ". Answered: " + ans
				}
				if kind != "unknown" && ans != "" {
					if st2 := e.policy("SW-1", ans); worst(st, st2) != st {
						st, w = st2, w+". Answered: "+ans
					}
				}
				fix := "Move swap to an NVMe disk attached to the node itself."
				if st == unknown {
					fix = "Find out what is under this disk and set answers.kubernetes.swapDisk."
				}
				put(1, st, x.Name, w, fix)
			}
			m := float64(total) / float64(d.MemTotalKiB)
			lowTimes = min(lowTimes, m)
			put(2, highGood(m, pr, fr), x.Name, fmt.Sprintf("%s GiB of swap for %s GiB of memory, %s times", n(math.Round(float64(total)/(1<<20)*10)/10), n(math.Round(float64(d.MemTotalKiB)/(1<<20)*10)/10), n(math.Round(m*100)/100)), "Add swap on each node.")
		}
		can := d.SwapMax != "" && d.SwapMax != "0"
		kubeletFix := "On each node, use cgroup v2 and set failSwapOn: false and swapBehavior: LimitedSwap in the kubelet configuration. Changing the cgroup version is an operating system setting and needs a reboot, so do one node at a time."
		switch {
		case !d.CgroupV2:
			put(3, fail, x.Name, "the node uses cgroup v1, where pods cannot use swap", kubeletFix)
			put(4, fail, x.Name, "the node uses cgroup v1", kubeletFix)
		case d.SwapMax == "":
			put(3, unknown, x.Name, "the pod's swap limit could not be read", kubeletFix)
			put(4, unknown, x.Name, "the pod's swap limit could not be read", kubeletFix)
		case !can:
			put(3, fail, x.Name, "a test pod may not use swap", kubeletFix)
			put(4, fail, x.Name, "swap is not enabled for pods", kubeletFix)
		default:
			lim := "without a limit"
			if v, err := strconv.ParseFloat(d.SwapMax, 64); err == nil {
				lim = "up to " + n(math.Round(v/(1<<20))) + " MiB"
			}
			put(3, pass, x.Name, "a test pod may use swap, "+lim, "")
			if total == 0 {
				put(4, fail, x.Name, "pods may use swap but the node has none", swapFix)
			} else if e.f.Kube != nil && less(minor(e.f.Kube.Version), stable) {
				put(4, e.policy("SW-4", "betaSwap"), x.Name, "set up correctly, but swap is still beta in Kubernetes "+minor(e.f.Kube.Version), "Upgrade to Kubernetes "+stable+" or later.")
			} else {
				put(4, pass, x.Name, "set up correctly", "")
			}
		}
		switch s := x.Swap; {
		case s == nil:
			w := x.SwapWhy
			if w == "" {
				w = "the test did not run"
			}
			put(6, unknown, x.Name, "not measured, "+w, "Fix that and run again.")
		case s.Error != "":
			put(6, unknown, x.Name, "the test failed, "+s.Error, "Fix that and run again.")
		case s.Skipped != "":
			put(6, unknown, x.Name, "not measured, "+s.Skipped, "Fix swap first (SW-2 to SW-4) and run again, or set run.swap.method to path.")
		default:
			st := worst(highGood(s.IOPS, num("passIOPS"), num("failIOPS")), lowGood(s.Latency.P99, num("p99PassMs"), num("p99FailMs")))
			lowIOPS, highP99 = min(lowIOPS, s.IOPS), max(highP99, s.Latency.P99)
			m := fmt.Sprintf("%s IOPS, and p99 %s ms with %d threads", n(math.Round(s.IOPS)), n(s.Latency.P99), s.Threads)
			if a := &acc[5]; st == fail {
				st = e.policy("SW-6", "tooSlow")
				if !a.FarTooSlow && a.Status == st {
					a.Measured = "" // show this node, not one that is only a little slow
				}
				a.FarTooSlow = true
				a.Notes = append(a.Notes, "Far too slow on "+x.Name+": "+m+".")
			}
			put(6, st, x.Name, m, "Use a faster local NVMe disk for swap, and check that nothing else uses it.")
		}
		var diffs []string
		st := pass
		for _, k := range keys {
			got := d.Sysctls[k]
			if got == "" {
				st = worst(st, unknown)
				diffs = append(diffs, k+" could not be read")
			} else if got != n(th.Sysctls[k]) {
				st = worst(st, e.policy("SW-7", "differs"))
				diffs = append(diffs, k+"="+got)
			}
		}
		m := "as recommended"
		if len(diffs) > 0 {
			m = strings.Join(diffs, ", ")
		}
		put(7, st, x.Name, m, "Set these on every Materialize node with sysctl, and make them survive a reboot.")
	}
	if lowTimes != math.MaxFloat64 {
		e.val(&acc[1], "timesMemory", lowTimes, pr)
	}
	if highP99 >= 0 {
		e.val(&acc[5], "IOPS", lowIOPS, num("passIOPS"))
		e.val(&acc[5], "p99Ms", highP99, num("p99PassMs"))
	}
	t := e.targets()
	with := 0
	for _, x := range t {
		if x.Labels[label] == value {
			with++
		}
	}
	x := &acc[4]
	x.Fix = "Run kubectl label node NAME " + label + "=" + value + " for each Materialize node, once swap is set up."
	x.Measured = fmt.Sprintf("On %d of %d Materialize nodes", with, len(t))
	switch {
	case len(t) == 0:
		x.Measured = ""
	case with == 0:
		x.Status = fail
	case with < len(t):
		x.Status = e.policy("SW-5", "onSomeNodes")
	default:
		x.Status = pass
	}
	for i := range acc {
		if acc[i].Measured == "" {
			acc[i].Status, acc[i].Measured, acc[i].Fix = unknown, "Not measured: "+why, "Fix that and run again."
		} else if len(e.f.Nodes) > 1 && i != 4 {
			how := "Worst of %d nodes, "
			if acc[i].Status == pass {
				how = "Good on all %d nodes, for example "
			}
			acc[i].Measured = fmt.Sprintf(how, len(e.f.Nodes)) + acc[i].Measured
		}
	}
	return acc
}

func (e evaluator) network() []res {
	f, a := e.f, e.Answers.Network
	var out []res
	add := func(x res) { out = append(out, x) }
	noNode := f.KubeWhy
	if f.Kube != nil {
		noNode = "no node could be inspected"
	}

	// NW-1
	need := "Name lookup, connection, TLS and login work from every node, for both"
	x := r("NW-1", "Database and object store reachable from every node", pass, "", need, "Fix that and run again.")
	okN := 0
	for _, nd := range f.Nodes {
		if nd.Facts == nil {
			x.Status = worst(x.Status, unknown)
			x.Notes = append(x.Notes, nd.Name+" was not tested: "+nd.Why)
			continue
		}
		good := true
		for _, p := range []struct {
			has  bool
			what string
			r    *probe.Reach
		}{{f.Has.MetadataURL, "database", &nd.Facts.DB}, {f.Has.ObjectStoreURL, "object store", &nd.Facts.S3}} {
			if !p.has {
				good = false
				x.Status = worst(x.Status, unknown)
				x.Fix = "Supply both URLs."
			} else if !p.r.OK {
				good = false
				x.Status, x.Fix = fail, stageFix(p.r)
				x.Notes = append(x.Notes, fmt.Sprintf("From %s, the %s: %s", nd.Name, p.what, stage(p.r)))
			}
		}
		if good {
			okN++
		}
	}
	x.Measured = fmt.Sprintf("Both worked from %d of %d nodes", okN, len(f.Nodes))
	if len(f.Nodes) == 0 {
		x.Status, x.Measured = unknown, "Not measured: "+noNode
	}
	add(x)

	// NW-2, NW-3, NW-4
	pairs, gaps, why := e.pairs()
	var t2 struct {
		Ports []int `yaml:"ports"`
	}
	e.Thresholds("NW-2", &t2)
	need2 := fmt.Sprintf("Ports %s open between every pair of nodes", portList(t2.Ports))
	pb, fb := e.Num("NW-3", "passGbps"), e.Num("NW-3", "failGbps")
	need3 := fmt.Sprintf("At least %s Gbit/s. %s below %s", n(pb), e.beyond("NW-3"), n(fb))
	pl, fl := e.Num("NW-4", "p99PassMs"), e.Num("NW-4", "p99FailMs")
	need4 := fmt.Sprintf("p99 of at most %s ms, with all nodes in one site. %s above %s ms", n(pl), e.beyond("NW-4"), n(fl))
	otherSite := a.SameSiteNodes == config.No
	switch {
	case pairs == nil:
		add(r("NW-2", "Nodes reach each other", unknown, "Not measured: "+why, need2, "Fix that and run again."))
		add(r("NW-3", "Bandwidth between nodes", unknown, "Not measured: "+why, need3, "Fix that and run again."))
		if otherSite {
			add(r("NW-4", "Round trip between nodes", e.policy("NW-4", "otherSite"), "Answered: nodes are in different sites", need4, "Keep all Materialize nodes in one site."))
		} else {
			add(r("NW-4", "Round trip between nodes", unknown, "Not measured: "+why, need4, "Fix that and run again."))
		}
	case len(pairs) == 0:
		add(r("NW-2", "Nodes reach each other", na, "Only one Materialize node", need2, ""))
		add(r("NW-3", "Bandwidth between nodes", na, "Only one Materialize node", need3, ""))
		add(r("NW-4", "Round trip between nodes", na, "Only one Materialize node", need4, ""))
	default:
		x := r("NW-2", "Nodes reach each other", pass, fmt.Sprintf("All ports open across %d pairs", len(pairs)), need2, "Open these ports between the nodes, in firewalls and in any network policy.")
		blocked := 0
		low, lowPair := math.MaxFloat64, ""
		high, highPair, high50 := 0.0, "", 0.0
		for _, p := range pairs {
			if len(p.BlockedPorts) > 0 {
				blocked++
				x.Notes = append(x.Notes, fmt.Sprintf("From %s to %s, blocked: %s.", p.from, p.Node, portList(p.BlockedPorts)))
			}
			if p.Gbps > 0 && p.Gbps < low {
				low, lowPair = p.Gbps, p.from+" to "+p.Node
			}
			if p.RTT.Count > 0 && p.RTT.P99 > high {
				high, high50, highPair = p.RTT.P99, p.RTT.P50, p.from+" to "+p.Node
			}
		}
		if blocked > 0 {
			x.Status, x.Measured = fail, fmt.Sprintf("Ports blocked in %d of %d pairs", blocked, len(pairs))
		} else if gaps {
			x.Status, x.Measured = unknown, "Some pairs of nodes could not be tested"
		}
		add(x)
		if lowPair == "" {
			add(r("NW-3", "Bandwidth between nodes", unknown, "Not measured: no transfer finished", need3, "Fix NW-2 first."))
		} else {
			x := r("NW-3", "Bandwidth between nodes", highGood(low, pb, fb), fmt.Sprintf("Lowest %s Gbit/s, %s", n(low), lowPair), need3, "Use a faster network between the nodes, and check link speeds and network plugin settings.", "Each node was tested against one other node. OS-5 and OS-6 cover speed to the object store.")
			e.speed(&x)
			e.val(&x, "Gbps", low, pb)
			if gaps {
				x.Status = worst(x.Status, unknown)
			}
			add(x)
		}
		switch {
		case otherSite:
			add(r("NW-4", "Round trip between nodes", e.policy("NW-4", "otherSite"), "Answered: nodes are in different sites", need4, "Keep all Materialize nodes in one site."))
		case highPair == "":
			add(r("NW-4", "Round trip between nodes", unknown, "Not measured: no pair could be timed", need4, "Fix NW-2 first."))
		default:
			s := lowGood(high, pl, fl)
			x := r("NW-4", "Round trip between nodes", s, fmt.Sprintf("Slowest p99 %s ms, p50 %s ms, %s", n(high), n(high50), highPair), need4, "Keep all Materialize nodes in one site, on the same network.")
			e.speed(&x)
			e.val(&x, "p99Ms", high, pl)
			if a.SameSiteNodes == "" && x.Status != fail {
				x.Status, x.Fix = unknown, "Set answers.network.sameSiteNodes."
				x.Measured += ", but not stated whether all nodes are in one site"
			}
			if gaps {
				x.Status = worst(x.Status, unknown)
			}
			add(x)
		}
	}

	// NW-5
	days := e.Num("NW-5", "warnExpiryDays")
	need = fmt.Sprintf("Both certificates validate and last more than %s days", n(days))
	x = r("NW-5", "Certificates", pass, "", need, "")
	var parts []string
	fewest := math.MaxFloat64
	cert := func(what string, has bool, rc *probe.Reach, mode string) {
		switch {
		case !has || rc == nil:
			x.Status = worst(x.Status, unknown)
			parts = append(parts, what+": not tested")
			x.Fix = "Fix the connection and run again."
		case rc.Stage == "tls":
			x.Status = fail
			parts = append(parts, what+": "+stage(rc))
			x.Fix = stageFix(rc)
		case !rc.OK && !rc.TLS:
			x.Status = worst(x.Status, unknown)
			parts = append(parts, what+": not reached")
			x.Fix = "Fix the connection and run again."
		case !rc.TLS:
			x.Status, x.OtherCause = worst(x.Status, e.policy("NW-5", "plaintext")), true
			parts = append(parts, what+": the connection is not encrypted")
			x.Fix = "Turn on TLS."
		default:
			left := rc.CertExpiry.Sub(f.Now).Hours() / 24
			fewest = min(fewest, left)
			p := what + ": valid until " + rc.CertExpiry.Format("2006-01-02")
			if left < days {
				x.Status = worst(x.Status, warn)
				x.Fix = "Renew the certificate before the install."
			}
			if !rc.Verified {
				p = what + ": encrypted, but sslmode=" + mode + " does not check the certificate"
				if s := e.policy("NW-5", "unverified"); s != pass {
					x.Status, x.OtherCause = worst(x.Status, s), true
					x.Fix = strings.TrimSpace(x.Fix + " Use sslmode=verify-full, with your CA in ca-bundle.pem if it is private.")
				}
				x.Notes = append(x.Notes, "Nobody knows yet whether this certificate would be accepted. sslmode=verify-full also proves that the database is the right one.")
			}
			parts = append(parts, p)
		}
	}
	var dbr, s3r *probe.Reach
	mode := ""
	if f.DB != nil {
		dbr, mode = &f.DB.Reach, f.DB.SSLMode
	}
	if f.S3 != nil {
		s3r = &f.S3.Reach
	}
	cert("Database", f.Has.MetadataURL, dbr, mode)
	cert("Object store", f.Has.ObjectStoreURL, s3r, "")
	if fewest != math.MaxFloat64 {
		e.val(&x, "daysLeft", fewest, days)
	}
	x.Measured = strings.Join(parts, ". ")
	if f.Has.CABundle && strings.HasPrefix(mode, "verify-") {
		x.Notes = append(x.Notes, "The CA bundle was used for the database too. Confirm with Materialize how your version is told to trust a private CA for the metadata database.")
	}
	add(x)

	// NW-6
	need = "Every image pulls on every node"
	x = r("NW-6", "Images can be pulled", pass, "", need, "Check the registry address, that the image was mirrored, and the pull secret.")
	total, bad := 0, 0
	for _, nd := range f.Nodes {
		if nd.Images == nil {
			x.Status = worst(x.Status, unknown)
			w := nd.ImageWhy
			if w == "" {
				w = "the test did not run"
			}
			x.Notes = append(x.Notes, nd.Name+" was not tested: "+w)
			x.Fix = "Fix that and run again."
		}
		for _, im := range nd.Images {
			total++
			if !im.OK {
				bad++
				x.Notes = append(x.Notes, fmt.Sprintf("%s on %s: %s", im.Ref, nd.Name, im.Error))
			}
		}
	}
	x.Measured = fmt.Sprintf("%d of %d pulls worked across %d node(s)", total-bad, total, len(f.Nodes))
	if bad > 0 {
		x.Status, x.Fix = fail, "Check the registry address, that the image was mirrored, and the pull secret."
	}
	if len(f.Nodes) == 0 {
		x.Status, x.Measured = unknown, "Not measured: "+noNode
	}
	add(x)

	// NW-7
	need = "If the site is cut off: charts and images mirrored, and telemetry turned off"
	switch {
	case a.Disconnected == "":
		add(r("NW-7", "Disconnected site", unknown, blank, need, "Set answers.network.disconnected."))
	case a.Disconnected == config.No:
		add(r("NW-7", "Disconnected site", na, "Answered: the site has internet access", need, ""))
	case a.ChartsAndImagesMirrored == "" || a.TelemetryDisabled == "":
		add(r("NW-7", "Disconnected site", unknown, "Disconnected, but the follow-up answers are blank", need, "Set answers.network.chartsAndImagesMirrored and answers.network.telemetryDisabled."))
	default:
		s, m := pass, "Mirrored, telemetry off"
		fix := ""
		if a.TelemetryDisabled == config.No {
			s, m, fix = e.policy("NW-7", "telemetryOn"), "Telemetry is still on and will fail to send", "Set telemetry.enabled: false in the operator chart."
		}
		if a.ChartsAndImagesMirrored == config.No {
			s, m, fix = worst(s, e.policy("NW-7", "notMirrored")), "Charts or images are not mirrored", "Mirror the operator chart, the Materialize images and cert-manager."
		}
		add(r("NW-7", "Disconnected site", s, m, need, fix))
	}
	add(e.choice("NW-8", "Users can reach Materialize", a.UserAccess, "A load balancer or ingress for ports 6875, 6876 and 8080", "Agree a load balancer or ingress with the network owner.", "answers.network.userAccess", map[string]string{"load-balancer": "loadBalancer", "ingress": "ingress", "port-forward": "portForward", "none": "none"}))

	// NW-9
	need = "The cluster can reach each planned source and sink"
	switch {
	case len(e.Inputs.SourcesAndSinks) == 0:
		s, m, fix := unknown, "None listed", "List them in inputs.sourcesAndSinks, or set inputs.noSourcesOrSinks to true."
		if e.Inputs.NoSourcesOrSinks {
			s, m, fix = na, "None to check yet", ""
		}
		add(r("NW-9", "Sources and sinks reachable", s, m, need, fix))
	default:
		x := r("NW-9", "Sources and sinks reachable", pass, fmt.Sprintf("All %d reachable", len(e.Inputs.SourcesAndSinks)), need, "Open the firewall from the Materialize nodes. This is needed before go-live, not before the install.", "Tests the connection only, not the login.")
		tested, bad := false, map[string]bool{}
		for _, nd := range f.Nodes {
			if nd.Facts == nil {
				continue
			}
			tested = true
			for _, ep := range nd.Facts.Endpoints {
				if !ep.OK {
					k := ep.Host + ":" + ep.Port
					if !bad[k] {
						x.Notes = append(x.Notes, fmt.Sprintf("%s from %s: %s", k, nd.Name, stage(&ep)))
					}
					bad[k] = true
				}
			}
		}
		if len(bad) > 0 {
			x.Status, x.Measured = e.policy("NW-9", "unreachable"), fmt.Sprintf("%d of %d not reachable", len(bad), len(e.Inputs.SourcesAndSinks))
		}
		if !tested {
			x.Status, x.Measured = unknown, "Not measured: "+noNode
		}
		add(x)
	}
	return out
}

func portList(p []int) string {
	p = append([]int{}, p...)
	sort.Ints(p)
	var out []string
	for i := 0; i < len(p); {
		j := i
		for j+1 < len(p) && p[j+1] == p[j]+1 {
			j++
		}
		if j > i {
			out = append(out, fmt.Sprintf("%d-%d", p[i], p[j]))
		} else {
			out = append(out, strconv.Itoa(p[i]))
		}
		i = j + 1
	}
	return strings.Join(out, ", ")
}

func (e evaluator) people() []res {
	p := e.Answers.People
	var out []res
	o := p.Owners
	var noOwner, noBackup []string
	any := false
	for _, x := range []struct {
		n string
		o config.Owner
	}{{"Kubernetes", o.Kubernetes}, {"database", o.Database}, {"object storage", o.ObjectStorage}, {"network", o.Network}} {
		if strings.TrimSpace(x.o.Name) == "" {
			noOwner = append(noOwner, x.n)
		} else {
			any = true
			if strings.TrimSpace(x.o.Backup) == "" {
				noBackup = append(noBackup, x.n)
			}
		}
	}
	need := "A named person and a backup for Kubernetes, database, object storage and network"
	switch {
	case !any:
		out = append(out, r("OP-1", "Named owners", unknown, blank, need, "Fill in answers.people.owners."))
	case len(noOwner) > 0:
		out = append(out, r("OP-1", "Named owners", e.policy("OP-1", "missingOwner"), "No owner for "+strings.Join(noOwner, ", "), need, "Name someone for each layer."))
	case len(noBackup) > 0:
		out = append(out, r("OP-1", "Named owners", e.policy("OP-1", "missingBackup"), "No backup person for "+strings.Join(noBackup, ", "), need, "Name a backup for each layer."))
	default:
		out = append(out, r("OP-1", "Named owners", pass, "All named, with backups", need, ""))
	}
	out = append(out,
		e.choice("OP-2", "Hands-on experience", p.Experience, "Each owner has run that technology in production", "Get help from a vendor or partner, or practice a restore and a failover first.", "answers.people.experience", map[string]string{"own-production": "ownProduction", "vendor-covered": "vendorCovered", "none": "none"}),
		e.choice("OP-3", "Vendor support", p.VendorSupport, "Support contracts for the object store, Kubernetes and PostgreSQL", "Finish the purchase before the install.", "answers.people.vendorSupport", map[string]string{"active": "active", "community": "community", "pending": "pending"}),
		e.choice("OP-4", "People on the install call", p.InstallCallAccess, "Someone with cluster, database, storage and firewall rights", "Arrange for them to join, or to be reachable.", "answers.people.installCallAccess", map[string]string{"on-call": "onCall", "within-15-minutes": "within15Minutes", "unavailable": "unavailable"}),
		e.choice("OP-5", "Working install machine", string(p.InstallMachineTested), "kubectl, helm and git tested against the cluster", "Test all three on the install machine.", "answers.people.installMachineTested", map[string]string{"yes": "tested", "no": "notTested"}),
		e.choice("OP-6", "Monitoring", p.Monitoring, "Metrics and logs kept 30 days, with alerts on the database and object store", "Set up monitoring before go-live.", "answers.people.monitoring", map[string]string{"full": "full", "partial": "partial", "none": "none"}),
		e.choice("OP-7", "Support bundle", p.SupportBundle, "mz-debug can be run and its output shared with Materialize", "Agree in advance what can be shared.", "answers.people.supportBundle", map[string]string{"allowed": "allowed", "needs-approval": "needsApproval", "not-allowed": "notAllowed"}),
		e.choice("OP-8", "Sharing secrets", p.SecretSharing, "An agreed, secure way to share credentials", "Agree on a secure way, such as a password manager.", "answers.people.secretSharing", map[string]string{"agreed": "agreed", "chat-or-email": "chatOrEmail"}),
	)
	return out
}
