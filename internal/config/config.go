// Package config loads the checker's settings. Everything that rates an
// environment lives in defaults.yaml, so a threshold can be changed with a
// configuration file and never needs a new build.
package config

import (
	_ "embed"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed defaults.yaml
var DefaultsYAML []byte

// Answer is a yes/no question that may be left blank. YAML tools disagree on
// whether a bare `yes` is a boolean, so both forms are accepted.
type Answer string

const (
	Yes Answer = "yes"
	No  Answer = "no"
)

func (a *Answer) UnmarshalYAML(n *yaml.Node) error {
	switch strings.ToLower(n.Value) {
	case "":
		*a = ""
	case "yes", "true", "on":
		*a = Yes
	case "no", "false", "off":
		*a = No
	default:
		return fmt.Errorf("line %d: %q is not yes, no or blank", n.Line, n.Value)
	}
	return nil
}

type NamedRef struct {
	Kind string `yaml:"kind" json:"kind"`
	Name string `yaml:"name" json:"name"`
}

type Toleration struct {
	Key               string `yaml:"key"`
	Operator          string `yaml:"operator"`
	Value             string `yaml:"value"`
	Effect            string `yaml:"effect"`
	TolerationSeconds *int64 `yaml:"tolerationSeconds"`
}

type PlannedCluster struct {
	Name     string `yaml:"name"`
	Size     string `yaml:"size"`
	Replicas int    `yaml:"replicas"`
}

type Endpoint struct {
	Name string `yaml:"name" json:"name"`
	Type string `yaml:"type" json:"type"`
	Host string `yaml:"host" json:"host"`
	Port int    `yaml:"port" json:"port"`
}

type Inputs struct {
	MaterializeVersion  string            `yaml:"materializeVersion"`
	EnvironmentID       string            `yaml:"environmentId"`
	ProviderType        string            `yaml:"providerType"`
	Region              string            `yaml:"region"`
	OperatorNamespace   string            `yaml:"operatorNamespace"`
	InstanceNamespace   string            `yaml:"instanceNamespace"`
	Registry            string            `yaml:"registry"`
	RegistryIsPrivate   Answer            `yaml:"registryIsPrivate"`
	ImagePullSecrets    []string          `yaml:"imagePullSecrets"`
	Images              []string          `yaml:"images"`
	ExtraImages         []string          `yaml:"extraImages"`
	NodeSelector        map[string]string `yaml:"nodeSelector"`
	Tolerations         []Toleration      `yaml:"tolerations"`
	DedicatedNodes      Answer            `yaml:"dedicatedNodes"`
	Swap                Answer            `yaml:"swap"`
	CertificateIssuer   NamedRef          `yaml:"certificateIssuer"`
	TLSSecret           string            `yaml:"tlsSecret"`
	V1CRD               Answer            `yaml:"v1CRD"`
	PrivateCertificates Answer            `yaml:"privateCertificates"`
	Hostnames           struct {
		SQL     string `yaml:"sql"`
		Console string `yaml:"console"`
	} `yaml:"hostnames"`
	ExternalUsers Answer `yaml:"externalUsers"`
	LoadBalancer  struct {
		Type         string `yaml:"type"`
		AddressRange string `yaml:"addressRange"`
	} `yaml:"loadBalancer"`
	AuthenticatorKind     string           `yaml:"authenticatorKind"`
	RolloutMethod         string           `yaml:"rolloutMethod"`
	ExpectedStoredDataGiB float64          `yaml:"expectedStoredDataGiB"`
	PlannedObjects        int              `yaml:"plannedObjects"`
	PlannedClusters       []PlannedCluster `yaml:"plannedClusters"`
	SourcesAndSinks       []Endpoint       `yaml:"sourcesAndSinks"`
	NoSourcesOrSinks      bool             `yaml:"noSourcesOrSinks"`
	Installer             struct {
		User   string   `yaml:"user"`
		Groups []string `yaml:"groups"`
	} `yaml:"installer"`
}

type Owner struct {
	Name   string `yaml:"name"`
	Backup string `yaml:"backup"`
}

type Answers struct {
	Database struct {
		ProvisionedIOPS     int     `yaml:"provisionedIOPS"`
		StorageShared       Answer  `yaml:"storageShared"`
		VCPU                float64 `yaml:"vcpu"`
		MemoryGiB           float64 `yaml:"memoryGiB"`
		DiskGiB             float64 `yaml:"diskGiB"`
		Dedicated           Answer  `yaml:"dedicated"`
		HighAvailability    string  `yaml:"highAvailability"`
		BackupMethod        string  `yaml:"backupMethod"`
		BackupRetentionDays int     `yaml:"backupRetentionDays"`
		RestoreTested       Answer  `yaml:"restoreTested"`
	} `yaml:"database"`
	ObjectStorage struct {
		Product         string  `yaml:"product"`
		Version         string  `yaml:"version"`
		Approval        string  `yaml:"approval"`
		Redundancy      string  `yaml:"redundancy"`
		FreeCapacityGiB float64 `yaml:"freeCapacityGiB"`
		SameSite        Answer  `yaml:"sameSite"`
	} `yaml:"objectStorage"`
	Kubernetes struct {
		VersionVendorSupported Answer `yaml:"versionVendorSupported"`
		RunsOtherWorkloads     Answer `yaml:"runsOtherWorkloads"`
		InstallerCanInstall    Answer `yaml:"installerCanInstall"`
		HelmVersion            string `yaml:"helmVersion"`
		SeparatePhysicalHosts  Answer `yaml:"separatePhysicalHosts"`
		MachineType            string `yaml:"machineType"`
		SwapDisk               string `yaml:"swapDisk"`
	} `yaml:"kubernetes"`
	Network struct {
		SameSiteNodes           Answer `yaml:"sameSiteNodes"`
		Disconnected            Answer `yaml:"disconnected"`
		ChartsAndImagesMirrored Answer `yaml:"chartsAndImagesMirrored"`
		TelemetryDisabled       Answer `yaml:"telemetryDisabled"`
		UserAccess              string `yaml:"userAccess"`
	} `yaml:"network"`
	People struct {
		Owners struct {
			Kubernetes    Owner `yaml:"kubernetes"`
			Database      Owner `yaml:"database"`
			ObjectStorage Owner `yaml:"objectStorage"`
			Network       Owner `yaml:"network"`
		} `yaml:"owners"`
		Experience           string `yaml:"experience"`
		VendorSupport        string `yaml:"vendorSupport"`
		InstallCallAccess    string `yaml:"installCallAccess"`
		InstallMachineTested Answer `yaml:"installMachineTested"`
		Monitoring           string `yaml:"monitoring"`
		SupportBundle        string `yaml:"supportBundle"`
		SecretSharing        string `yaml:"secretSharing"`
	} `yaml:"people"`
}

type AcceptedWarning struct {
	Check       string             `yaml:"check" json:"check"`
	Customer    string             `yaml:"customer" json:"customer"`
	Materialize string             `yaml:"materialize" json:"materialize"`
	Note        string             `yaml:"note" json:"note,omitempty"`
	Limits      map[string]float64 `yaml:"limits" json:"limits,omitempty"`
	FarTooSlow  bool               `yaml:"farTooSlow" json:"farTooSlow,omitempty"`
}

type Verdict struct {
	RequireWarningAcceptance bool              `yaml:"requireWarningAcceptance"`
	NotCheckedBlocks         bool              `yaml:"notCheckedBlocks"`
	MissingInputBlocks       bool              `yaml:"missingInputBlocks"`
	AcceptedWarnings         []AcceptedWarning `yaml:"acceptedWarnings"`
}

type DBRun struct {
	DurationSeconds int     `yaml:"durationSeconds" json:"durationSeconds"`
	RampSeconds     int     `yaml:"rampSeconds" json:"rampSeconds"`
	Connections     int     `yaml:"connections" json:"connections"`
	PayloadBytes    int     `yaml:"payloadBytes" json:"payloadBytes"`
	Isolation       string  `yaml:"isolation" json:"isolation"`
	MaxWriteGiB     float64 `yaml:"maxWriteGiB" json:"maxWriteGiB"`
}

type S3Run struct {
	DurationSeconds       int     `yaml:"durationSeconds" json:"durationSeconds"`
	Concurrency           int     `yaml:"concurrency" json:"concurrency"`
	BurstIntervalSeconds  int     `yaml:"burstIntervalSeconds" json:"burstIntervalSeconds"`
	BurstRounds           int     `yaml:"burstRounds" json:"burstRounds"`
	ObjectMiB             int     `yaml:"objectMiB" json:"objectMiB"`
	ThroughputSeconds     int     `yaml:"throughputSeconds" json:"throughputSeconds"`
	ThroughputClients     int     `yaml:"throughputClients" json:"throughputClients"`
	ThroughputConcurrency int     `yaml:"throughputConcurrency" json:"throughputConcurrency"`
	ThroughputSizesMiB    []int   `yaml:"throughputSizesMiB" json:"throughputSizesMiB"`
	MaxWriteGiB           float64 `yaml:"maxWriteGiB" json:"maxWriteGiB"`
	LeaveOldVersions      bool    `yaml:"leaveOldVersions" json:"leaveOldVersions"`
}

type SwapRun struct {
	Method          string `yaml:"method" json:"method"`
	Path            string `yaml:"path" json:"path"`
	DurationSeconds int    `yaml:"durationSeconds" json:"durationSeconds"`
	SizeMiB         int    `yaml:"sizeMiB" json:"sizeMiB"`
	Concurrency     int    `yaml:"concurrency" json:"concurrency"`
}

type Run struct {
	MaxNodes                int     `yaml:"maxNodes"`
	PodStartTimeoutSeconds  int     `yaml:"podStartTimeoutSeconds"`
	ImagePullTimeoutSeconds int     `yaml:"imagePullTimeoutSeconds"`
	ClockSamples            int     `yaml:"clockSamples"`
	BandwidthSeconds        int     `yaml:"bandwidthSeconds"`
	StealSampleSeconds      int     `yaml:"stealSampleSeconds"`
	Database                DBRun   `yaml:"database"`
	ObjectStorage           S3Run   `yaml:"objectStorage"`
	Swap                    SwapRun `yaml:"swap"`
	Probe                   struct {
		CPURequest      string `yaml:"cpuRequest"`
		CPULimit        string `yaml:"cpuLimit"`
		MemoryRequest   string `yaml:"memoryRequest"`
		MemoryLimit     string `yaml:"memoryLimit"`
		ImagePullCPU    string `yaml:"imagePullCPU"`
		ImagePullMemory string `yaml:"imagePullMemory"`
	} `yaml:"probe"`
}

type OnFail struct {
	Production string `yaml:"production"`
	Evaluation string `yaml:"evaluation"`
}

type Check struct {
	Enabled    bool      `yaml:"enabled"`
	Required   bool      `yaml:"required"`
	OnFail     OnFail    `yaml:"onFail"`
	Thresholds yaml.Node `yaml:"thresholds"`
}

type Config struct {
	Mode    string           `yaml:"mode"`
	Inputs  Inputs           `yaml:"inputs"`
	Answers Answers          `yaml:"answers"`
	Verdict Verdict          `yaml:"verdict"`
	Run     Run              `yaml:"run"`
	Checks  map[string]Check `yaml:"checks"`

	// Changed lists rating settings that differ from the shipped defaults.
	Changed []Change `yaml:"-"`
}

type Change struct {
	Setting string `json:"setting"`
	Default string `json:"default"`
	Value   string `json:"value"`
}

// openMaps are maps whose keys the user chooses.
var openMaps = map[string]bool{
	"inputs.nodeSelector":                 true,
	"checks.ND-2.thresholds.clusterSizes": true,
	"checks.SW-7.thresholds.sysctls":      true,
}

// Load applies the given files, in order, on top of the defaults.
func Load(paths ...string) (*Config, error) {
	var docs [][]byte
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		docs = append(docs, b)
	}
	return Parse(docs...)
}

func Parse(docs ...[]byte) (*Config, error) {
	var base, merged map[string]any
	if err := yaml.Unmarshal(DefaultsYAML, &base); err != nil {
		return nil, fmt.Errorf("built-in defaults: %w", err)
	}
	if err := yaml.Unmarshal(DefaultsYAML, &merged); err != nil {
		return nil, err
	}
	var errs []string
	for _, d := range docs {
		var over map[string]any
		if err := yaml.Unmarshal(d, &over); err != nil {
			return nil, fmt.Errorf("configuration is not valid YAML: %w", err)
		}
		// Helm values work too: the configuration is what sits under config.
		if in, ok := over["config"].(map[string]any); ok {
			over = in
		}
		merge(merged, over, "", &errs)
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return nil, fmt.Errorf("configuration has %d problem(s):\n  %s", len(errs), strings.Join(errs, "\n  "))
	}
	out, err := yaml.Marshal(merged)
	if err != nil {
		return nil, err
	}
	c := &Config{}
	if err := yaml.Unmarshal(out, c); err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	for _, sec := range []string{"checks", "verdict", "run"} {
		diff(base[sec], merged[sec], sec, &c.Changed)
	}
	diff(base["mode"], merged["mode"], "mode", &c.Changed)
	sort.Slice(c.Changed, func(i, j int) bool { return c.Changed[i].Setting < c.Changed[j].Setting })
	return c, c.validate()
}

func isNumber(v any) bool {
	switch v.(type) {
	case int, int64, uint64, float64:
		return true
	}
	return false
}

// severityWords are the values a policy threshold may take.
var severityWords = map[string]bool{"pass": true, "warn": true, "fail": true}

func merge(dst, src map[string]any, path string, errs *[]string) {
	for k, v := range src {
		p := strings.TrimPrefix(path+"."+k, ".")
		old, known := dst[k]
		if !known && !openMaps[path] {
			*errs = append(*errs, fmt.Sprintf("%s: unknown setting", p))
			continue
		}
		if v == nil {
			continue // an empty value keeps the default
		}
		if !known {
			// A new entry must look like the ones already there, or it would only
			// be found to be unusable once the tests are over.
			if strings.HasPrefix(p, "checks.") {
				for _, sample := range dst {
					if msg := sameShape(sample, v); msg != "" {
						*errs = append(*errs, p+": "+msg)
						known = true
					}
					break
				}
			}
			if !known {
				dst[k] = v
			}
			continue
		}
		om, oldIsMap := old.(map[string]any)
		nm, newIsMap := v.(map[string]any)
		switch {
		case oldIsMap && newIsMap:
			merge(om, nm, p, errs)
			continue
		case oldIsMap != newIsMap:
			*errs = append(*errs, fmt.Sprintf("%s: expected %s", p, kindOf(old)))
			continue
		}
		if strings.HasPrefix(p, "checks.") || strings.HasPrefix(p, "run.") || strings.HasPrefix(p, "verdict.") {
			msg := checkScalar(old, v)
			if msg == "" && !strings.HasPrefix(p, "verdict.") {
				msg = checkList(old, v)
			}
			if msg != "" {
				*errs = append(*errs, p+": "+msg)
				continue
			}
		}
		dst[k] = v
	}
}

func checkScalar(old, v any) string {
	switch {
	case isNumber(old):
		if !isNumber(v) {
			return fmt.Sprintf("expected a number, got %v", v)
		}
		if reflect.ValueOf(v).Convert(reflect.TypeOf(float64(0))).Float() < 0 {
			return "must not be negative"
		}
	case reflect.TypeOf(old) != reflect.TypeOf(v):
		return fmt.Sprintf("expected %s, got %v (put quotes around text such as versions)", kindOf(old), v)
	}
	if s, ok := old.(string); ok && severityWords[s] && !severityWords[v.(string)] {
		return fmt.Sprintf("expected pass, warn or fail, got %q", v)
	}
	return ""
}

// sameShape checks a value the user added against an existing one of its kind.
func sameShape(sample, v any) string {
	sm, ok := sample.(map[string]any)
	if !ok {
		if isNumber(sample) != isNumber(v) || !isNumber(sample) && reflect.TypeOf(sample) != reflect.TypeOf(v) {
			return fmt.Sprintf("expected %s, got %s", kindOf(sample), quote(v))
		}
		return ""
	}
	vm, ok := v.(map[string]any)
	if !ok {
		return fmt.Sprintf("expected a group of settings, got %s", quote(v))
	}
	for k, x := range vm {
		if _, ok := sm[k]; !ok {
			return "unknown setting " + k
		} else if msg := sameShape(sm[k], x); msg != "" {
			return k + ": " + msg
		}
	}
	for k := range sm {
		if _, ok := vm[k]; !ok && k != "processes" { // one process unless stated
			return k + " is missing"
		}
	}
	return ""
}

func quote(v any) string {
	if s, ok := v.(string); ok {
		return strconv.Quote(s)
	}
	return fmt.Sprint(v)
}

// checkList compares each item of a list with the first default one. An empty
// default list holds names.
func checkList(old, v any) string {
	l, ok := old.([]any)
	if !ok {
		return ""
	}
	var sample any = "text"
	if len(l) > 0 {
		sample = l[0]
	}
	for i, x := range v.([]any) {
		if msg := sameShape(sample, x); msg != "" {
			return fmt.Sprintf("item %d: %s", i+1, msg)
		}
	}
	return ""
}

func kindOf(v any) string {
	switch v.(type) {
	case map[string]any:
		return "a group of settings"
	case []any:
		return "a list"
	case bool:
		return "true or false"
	case string:
		return "text"
	}
	return "a number"
}

func diff(a, b any, path string, out *[]Change) {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok && bok {
		for k, bv := range bm {
			if path == "verdict" && k == "acceptedWarnings" {
				continue // shown in their own part of the report
			}
			diff(am[k], bv, path+"."+k, out)
		}
		return
	}
	as, bs := show(a), show(b)
	if as != bs {
		*out = append(*out, Change{Setting: path, Default: as, Value: bs})
	}
}

func show(v any) string {
	if v == nil {
		return "(not set)"
	}
	// Helm rewrites large whole numbers as 1.048576e+06, which is no change.
	if f, ok := v.(float64); ok {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	if l, ok := v.([]any); ok {
		var p []string
		for _, x := range l {
			p = append(p, show(x))
		}
		return "[" + strings.Join(p, " ") + "]"
	}
	if m, ok := v.(map[string]any); ok {
		var p []string
		for k, x := range m {
			p = append(p, k+": "+show(x))
		}
		sort.Strings(p)
		return "{" + strings.Join(p, ", ") + "}"
	}
	return fmt.Sprint(v)
}

func oneOf(errs *[]string, name, v string, allowed ...string) {
	if v == "" {
		return
	}
	for _, a := range allowed {
		if v == a {
			return
		}
	}
	*errs = append(*errs, fmt.Sprintf("%s: %q is not one of %s", name, v, strings.Join(allowed, ", ")))
}

func (c *Config) validate() error {
	var e []string
	if c.Mode != "production" && c.Mode != "evaluation" {
		e = append(e, "mode: must be production or evaluation")
	}
	a := c.Answers
	oneOf(&e, "answers.database.highAvailability", a.Database.HighAvailability, "automatic-tested", "standby-untested", "none")
	oneOf(&e, "answers.database.backupMethod", a.Database.BackupMethod, "point-in-time", "hourly-dump", "none")
	oneOf(&e, "answers.objectStorage.approval", a.ObjectStorage.Approval, "approved", "evaluation-only", "not-reviewed")
	oneOf(&e, "answers.objectStorage.redundancy", a.ObjectStorage.Redundancy, "multi-node", "single")
	oneOf(&e, "answers.kubernetes.machineType", a.Kubernetes.MachineType, "bare-metal", "vm-full-reservation", "vm-overcommitted")
	oneOf(&e, "answers.kubernetes.swapDisk", a.Kubernetes.SwapDisk, "nvme", "ssd", "network", "hdd")
	oneOf(&e, "answers.network.userAccess", a.Network.UserAccess, "load-balancer", "ingress", "port-forward", "none")
	oneOf(&e, "answers.people.experience", a.People.Experience, "own-production", "vendor-covered", "none")
	oneOf(&e, "answers.people.vendorSupport", a.People.VendorSupport, "active", "community", "pending")
	oneOf(&e, "answers.people.installCallAccess", a.People.InstallCallAccess, "on-call", "within-15-minutes", "unavailable")
	oneOf(&e, "answers.people.monitoring", a.People.Monitoring, "full", "partial", "none")
	oneOf(&e, "answers.people.supportBundle", a.People.SupportBundle, "allowed", "needs-approval", "not-allowed")
	oneOf(&e, "answers.people.secretSharing", a.People.SecretSharing, "agreed", "chat-or-email")
	oneOf(&e, "inputs.authenticatorKind", c.Inputs.AuthenticatorKind, "None", "Password", "Sasl", "Oidc")
	oneOf(&e, "inputs.rolloutMethod", c.Inputs.RolloutMethod, "zero-downtime", "downtime-accepted")
	oneOf(&e, "inputs.certificateIssuer.kind", c.Inputs.CertificateIssuer.Kind, "Issuer", "ClusterIssuer")
	oneOf(&e, "run.swap.method", c.Run.Swap.Method, "auto", "path", "off")
	oneOf(&e, "run.database.isolation", c.Run.Database.Isolation, "read committed", "serializable")
	if c.Run.Database.MaxWriteGiB <= 0 {
		e = append(e, "run.database.maxWriteGiB: must be more than 0")
	}
	if c.Run.ObjectStorage.MaxWriteGiB <= 0 {
		e = append(e, "run.objectStorage.maxWriteGiB: must be more than 0")
	}
	if c.Run.Swap.Method == "path" && !strings.HasPrefix(c.Run.Swap.Path, "/") {
		e = append(e, "run.swap.path: must be an absolute host directory when run.swap.method is path")
	}
	for _, p := range []struct {
		n string
		v int
	}{
		{"run.database.durationSeconds", c.Run.Database.DurationSeconds},
		{"run.database.rampSeconds", c.Run.Database.RampSeconds},
		{"run.database.connections", c.Run.Database.Connections},
		{"run.objectStorage.durationSeconds", c.Run.ObjectStorage.DurationSeconds},
		{"run.objectStorage.concurrency", c.Run.ObjectStorage.Concurrency},
		{"run.objectStorage.burstIntervalSeconds", c.Run.ObjectStorage.BurstIntervalSeconds},
		{"run.objectStorage.burstRounds", c.Run.ObjectStorage.BurstRounds},
		{"run.objectStorage.objectMiB", c.Run.ObjectStorage.ObjectMiB},
		{"run.objectStorage.throughputSeconds", c.Run.ObjectStorage.ThroughputSeconds},
		{"run.objectStorage.throughputClients", c.Run.ObjectStorage.ThroughputClients},
		{"run.objectStorage.throughputConcurrency", c.Run.ObjectStorage.ThroughputConcurrency},
		{"run.objectStorage.throughputSizesMiB (count)", len(c.Run.ObjectStorage.ThroughputSizesMiB)},
		{"run.swap.sizeMiB", c.Run.Swap.SizeMiB},
		{"run.swap.concurrency", c.Run.Swap.Concurrency},
		{"run.swap.durationSeconds", c.Run.Swap.DurationSeconds},
		{"run.clockSamples", c.Run.ClockSamples},
		{"run.bandwidthSeconds", c.Run.BandwidthSeconds},
		{"run.maxNodes", c.Run.MaxNodes},
	} {
		if p.v < 1 {
			e = append(e, p.n+": must be at least 1")
		}
	}
	for id, ch := range c.Checks {
		for _, v := range []string{ch.OnFail.Production, ch.OnFail.Evaluation} {
			if v != "fail" && v != "warn" {
				e = append(e, fmt.Sprintf("checks.%s.onFail: must be fail or warn", id))
			}
		}
	}
	for id, ch := range c.Checks {
		var t struct {
			TooSlow string `yaml:"tooSlow"`
		}
		if ch.Thresholds.Kind != 0 && ch.Thresholds.Decode(&t) == nil && t.TooSlow == "pass" {
			e = append(e, fmt.Sprintf("checks.%s.thresholds.tooSlow: must be fail or warn", id))
		}
	}
	for i, w := range c.Verdict.AcceptedWarnings {
		if _, ok := c.Checks[w.Check]; !ok {
			e = append(e, fmt.Sprintf("verdict.acceptedWarnings[%d]: unknown check %q", i, w.Check))
		}
		if strings.TrimSpace(w.Customer) == "" || strings.TrimSpace(w.Materialize) == "" {
			e = append(e, fmt.Sprintf("verdict.acceptedWarnings[%d]: needs a named person in both customer and materialize", i))
		}
		for k := range w.Limits {
			if _, ok := Measures[w.Check][k]; !ok {
				e = append(e, fmt.Sprintf("verdict.acceptedWarnings[%d].limits: %s has no value named %q. %s", i, w.Check, k, measureNames(w.Check)))
			}
		}
	}
	for i, p := range c.Inputs.PlannedClusters {
		if p.Size == "" || p.Replicas < 1 {
			e = append(e, fmt.Sprintf("inputs.plannedClusters[%d]: needs a size and at least 1 replica", i))
		}
	}
	for i, s := range c.Inputs.SourcesAndSinks {
		if s.Host == "" || s.Port < 1 || s.Port > 65535 {
			e = append(e, fmt.Sprintf("inputs.sourcesAndSinks[%d]: needs a host and port", i))
		}
	}
	if len(e) > 0 {
		sort.Strings(e)
		return fmt.Errorf("configuration has %d problem(s):\n  %s", len(e), strings.Join(e, "\n  "))
	}
	return nil
}

// Thresholds decodes a check's thresholds into out.
func (c *Config) Thresholds(id string, out any) {
	ch, ok := c.Checks[id]
	if !ok {
		panic("no configuration for check " + id)
	}
	if err := ch.Thresholds.Decode(out); err != nil {
		// Shapes are validated against the defaults on load, except inside
		// lists and open maps, so report rather than guess.
		panic(fmt.Sprintf("checks.%s.thresholds: %v", id, err))
	}
}

// Num returns one numeric threshold.
func (c *Config) Num(id, key string) float64 {
	m := map[string]any{}
	c.Thresholds(id, &m)
	switch v := m[key].(type) {
	case int:
		return float64(v)
	case float64:
		return v
	}
	panic(fmt.Sprintf("checks.%s.thresholds.%s is not a number", id, key))
}

// Str returns one text threshold.
func (c *Config) Str(id, key string) string {
	m := map[string]any{}
	c.Thresholds(id, &m)
	if s, ok := m[key].(string); ok {
		return s
	}
	panic(fmt.Sprintf("checks.%s.thresholds.%s is not text", id, key))
}

func (c *Config) Bool(id, key string) bool {
	m := map[string]any{}
	c.Thresholds(id, &m)
	if s, ok := m[key].(bool); ok {
		return s
	}
	panic(fmt.Sprintf("checks.%s.thresholds.%s is not true or false", id, key))
}
