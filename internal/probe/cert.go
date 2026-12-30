package probe

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"time"
)

// ServingCert is what a TLS secret turned out to hold.
type ServingCert struct {
	Problem    string // it cannot be used at all
	NotBefore  time.Time
	NotAfter   time.Time // the earliest expiry in the chain
	WrongFor   []string  // hostnames it does not cover
	Unverified string    // why it does not lead to a trusted CA
}

// CheckServingCert looks at the certificate and key Materialize will present to
// its users. The key is only compared with the certificate.
func (s *Secrets) CheckServingCert(data map[string][]byte, hosts []string, now time.Time) (r ServingCert) {
	for _, key := range []string{"tls.crt", "tls.key"} {
		if len(data[key]) == 0 {
			r.Problem = "it has no " + key
			return
		}
	}
	pair, err := tls.X509KeyPair(data["tls.crt"], data["tls.key"])
	if err != nil {
		r.Problem = err.Error()
		return
	}
	var chain []*x509.Certificate
	for _, der := range pair.Certificate {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			r.Problem = err.Error()
			return
		}
		chain = append(chain, c)
	}
	leaf, between := chain[0], x509.NewCertPool()
	r.NotBefore, r.NotAfter = leaf.NotBefore, leaf.NotAfter
	for _, c := range chain[1:] {
		between.AddCert(c)
		if c.NotAfter.Before(r.NotAfter) {
			r.NotAfter = c.NotAfter
		}
	}
	for _, h := range hosts {
		if h != "" && leaf.VerifyHostname(h) != nil {
			r.WrongFor = append(r.WrongFor, h)
		}
	}
	// Dates are rated on their own, so they must not decide this too.
	at := now
	if at.Before(leaf.NotBefore) {
		at = leaf.NotBefore
	}
	if at.After(r.NotAfter) {
		at = r.NotAfter
	}
	pool, err := s.roots()
	if err == nil {
		_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: between, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	}
	if err != nil {
		var unknown x509.UnknownAuthorityError
		if r.Unverified = err.Error(); errors.As(err, &unknown) {
			r.Unverified = "it is not signed by a public CA or by one in ca-bundle.pem, or an intermediate certificate is missing"
		}
	}
	return
}
