// Package probe holds the measurements. They run inside pods on the nodes
// Materialize will use, and report plain facts. Rating them happens elsewhere.
package probe

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/MaterializeInc/self-managed-preflight/internal/config"
)

// ScratchPrefix starts the name of everything a run creates.
const ScratchPrefix = "mz-preflight-"

// SchemaPrefix is the same for database schemas.
const SchemaPrefix = "mz_preflight_"

// Secrets are the credentials a run needs. They are passed as files or
// environment variables and never appear in output.
type Secrets struct {
	MetadataURL, ObjectStoreURL, LicenseKey    string
	RestoreAccessKeyID, RestoreSecretAccessKey string
	AdminPassword                              string
	CABundle                                   []byte
}

// SecretFiles maps the file name (and Kubernetes Secret key) of each secret.
var SecretFiles = []string{
	"metadata-database-url", "object-store-url", "license-key",
	"restore-access-key-id", "restore-secret-access-key", "admin-password", "ca-bundle.pem",
}

func (s *Secrets) field(name string) (get func() string, set func(string)) {
	str := func(p *string) (func() string, func(string)) {
		return func() string { return *p }, func(v string) { *p = strings.TrimSpace(v) }
	}
	switch name {
	case "metadata-database-url":
		return str(&s.MetadataURL)
	case "object-store-url":
		return str(&s.ObjectStoreURL)
	case "license-key":
		return str(&s.LicenseKey)
	case "restore-access-key-id":
		return str(&s.RestoreAccessKeyID)
	case "restore-secret-access-key":
		return str(&s.RestoreSecretAccessKey)
	case "admin-password":
		return str(&s.AdminPassword)
	}
	return func() string { return string(s.CABundle) }, func(v string) { s.CABundle = []byte(v) }
}

// LoadSecrets reads dir/<name>, then MZ_PREFLIGHT_<NAME> from the environment.
func LoadSecrets(dir string) (*Secrets, error) {
	s := &Secrets{}
	for _, name := range SecretFiles {
		_, set := s.field(name)
		if dir != "" {
			b, err := os.ReadFile(dir + "/" + name)
			if err == nil {
				set(string(b))
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("reading secret %s: %w", name, err)
			}
		}
		env := "MZ_PREFLIGHT_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name))
		if v := os.Getenv(env); v != "" {
			set(v)
		}
	}
	return s, nil
}

// Needs lists the secrets each probe gets. A probe that is not named here gets
// none. The license key and admin password are only looked at by the
// coordinator.
var Needs = map[string][]string{
	"node":         {"metadata-database-url", "object-store-url", "ca-bundle.pem"},
	"database":     {"metadata-database-url", "ca-bundle.pem"},
	"object-store": {"object-store-url", "restore-access-key-id", "restore-secret-access-key", "ca-bundle.pem"},
	"throughput":   {"object-store-url", "restore-access-key-id", "restore-secret-access-key", "ca-bundle.pem"},
}

// ForProbes returns the secrets that at least one probe needs, by file name.
func (s *Secrets) ForProbes() map[string][]byte {
	m := map[string][]byte{}
	for _, name := range []string{"metadata-database-url", "object-store-url", "restore-access-key-id", "restore-secret-access-key", "ca-bundle.pem"} {
		get, _ := s.field(name)
		if v := get(); v != "" {
			m[name] = []byte(v)
		}
	}
	return m
}

// Sensitive lists every value that must never be shown.
func (s *Secrets) Sensitive() []string {
	out := []string{s.MetadataURL, s.ObjectStoreURL, s.LicenseKey, s.RestoreSecretAccessKey, s.AdminPassword}
	// An access key ID is only a name. Generated ones are masked anyway, but
	// masking one like "materialize" would blank that word all over the report.
	id := func(v string) {
		if len(v) >= 16 {
			out = append(out, v)
		}
	}
	id(s.RestoreAccessKeyID)
	for _, raw := range []string{s.MetadataURL, s.ObjectStoreURL} {
		// Userinfo is taken apart by hand too, so that a malformed URL cannot
		// leak through the parser's own error message.
		if i := strings.Index(raw, "://"); i >= 0 {
			if j := strings.LastIndex(raw, "@"); j > i {
				ui := raw[i+3 : j]
				out = append(out, ui)
				if _, p, ok := strings.Cut(ui, ":"); ok {
					out = append(out, p)
				}
			}
		}
		if u, err := url.Parse(raw); err == nil {
			if u.User != nil {
				if p, ok := u.User.Password(); ok {
					out = append(out, p)
				}
			}
			if p := u.Query().Get("password"); p != "" {
				out = append(out, p)
			}
		}
	}
	if s3, err := ParseS3URL(s.ObjectStoreURL); err == nil {
		id(s3.AccessKey)
		out = append(out, s3.SecretKey)
	}
	return out
}

func (s *Secrets) roots() (*x509.CertPool, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		pool = x509.NewCertPool()
	}
	if len(s.CABundle) > 0 && !pool.AppendCertsFromPEM(s.CABundle) {
		return nil, errors.New("the CA bundle holds no readable PEM certificates")
	}
	return pool, nil
}

// Target is a host and port with what we learned about reaching it.
type Reach struct {
	Host       string    `json:"host"`
	Port       string    `json:"port"`
	OK         bool      `json:"ok"`
	Stage      string    `json:"stage,omitempty"` // dns, tcp, tls or login
	Error      string    `json:"error,omitempty"`
	TLS        bool      `json:"tls"`
	Verified   bool      `json:"verified"`
	CertExpiry time.Time `json:"certExpiry,omitzero"`
	CertIssuer string    `json:"certIssuer,omitempty"`
}

func (r *Reach) fail(stage string, err error) { r.OK, r.Stage, r.Error = false, stage, err.Error() }

func (r *Reach) cert(cs *tls.ConnectionState) {
	r.TLS = true
	for i, c := range cs.PeerCertificates {
		if i == 0 {
			r.CertIssuer = c.Issuer.CommonName
		}
		if r.CertExpiry.IsZero() || c.NotAfter.Before(r.CertExpiry) {
			r.CertExpiry = c.NotAfter
		}
	}
}

// dial does name lookup and TCP connect as separate steps, so that a failure
// says which one broke.
func dial(host, port string) (net.Conn, string, error) {
	if net.ParseIP(host) == nil {
		if _, err := net.LookupHost(host); err != nil {
			return nil, "dns", err
		}
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 10*time.Second)
	if err != nil {
		return nil, "tcp", err
	}
	return c, "", nil
}

// Spec is everything a probe pod is told. It holds no credentials.
type Spec struct {
	RunID      string            `json:"runId"`
	DBRate     float64           `json:"dbRate"`
	DBMultiple float64           `json:"dbMultiple"`
	DBHold     Hold              `json:"dbHold"`
	DBRun      config.DBRun      `json:"dbRun"`
	S3Run      config.S3Run      `json:"s3Run"`
	S3Retries  int               `json:"s3Retries"`
	Swap       config.SwapRun    `json:"swap"`
	Endpoints  []config.Endpoint `json:"endpoints"`
	Hostnames  []string          `json:"hostnames"`
	Ports      []int             `json:"ports"`
	ClockCount int               `json:"clockCount"`
	BandwidthS int               `json:"bandwidthSeconds"`
	StealS     int               `json:"stealSeconds"`
	Sysctls    []string          `json:"sysctls"`
}

// Hold is the line a database must stay within for a rate to count.
type Hold struct {
	P50Ms    float64 `json:"p50Ms"`
	P99Ms    float64 `json:"p99Ms"`
	MaxMs    float64 `json:"maxMs"`
	Achieved float64 `json:"achieved"`
}
