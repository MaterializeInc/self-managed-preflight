package probe

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"
)

type issued struct {
	cert     *x509.Certificate
	key      *ecdsa.PrivateKey
	crt, pem []byte
}

func issue(t *testing.T, by *issued, ca bool, from, to time.Time, names ...string) *issued {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: from, NotAfter: to, DNSNames: names, IsCA: ca, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
	parent, signer := tpl, key
	if by != nil {
		parent, signer = by.cert, by.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := x509.ParseCertificate(der)
	k, _ := x509.MarshalPKCS8PrivateKey(key)
	return &issued{c, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k})}
}

func TestCheckServingCert(t *testing.T) {
	now := time.Now()
	from, to := now.AddDate(0, -1, 0), now.AddDate(1, 0, 0)
	root := issue(t, nil, true, from, to)
	mid := issue(t, root, true, from, now.AddDate(0, 6, 0))
	leaf := issue(t, mid, false, from, to, "sql.example.com", "*.apps.example.com")
	old := issue(t, root, false, from, now.AddDate(0, 0, -1), "sql.example.com")
	s := &Secrets{CABundle: root.crt}
	full := slices.Concat(leaf.crt, mid.crt)
	hosts := []string{"sql.example.com", "console.apps.example.com", ""}
	check := func(s *Secrets, crt, key []byte, hosts ...string) ServingCert {
		return s.CheckServingCert(map[string][]byte{"tls.crt": crt, "tls.key": key}, hosts, now)
	}
	if r := check(s, full, leaf.pem, hosts...); r.Problem != "" || r.Unverified != "" || len(r.WrongFor) != 0 || !r.NotAfter.Equal(mid.cert.NotAfter) {
		t.Errorf("a good one: %+v", r)
	}
	if r := check(s, full, leaf.pem, "other.example.com"); len(r.WrongFor) != 1 {
		t.Errorf("another name: %+v", r)
	}
	if r := check(s, leaf.crt, leaf.pem); r.Unverified == "" || r.Problem != "" {
		t.Errorf("no intermediate: %+v", r)
	}
	if r := check(&Secrets{}, full, leaf.pem); r.Unverified == "" {
		t.Errorf("unknown CA: %+v", r)
	}
	if r := check(s, old.crt, old.pem); r.Problem != "" || r.Unverified != "" || r.NotAfter.After(now) {
		t.Errorf("an expired one is only expired: %+v", r)
	}
	for name, r := range map[string]ServingCert{
		"no key": check(s, full, nil), "no certificate": check(s, nil, leaf.pem), "another key": check(s, full, root.pem),
		"nonsense": check(s, []byte("x"), []byte("hunter2")),
	} {
		if r.Problem == "" || strings.Contains(r.Problem, "hunter2") {
			t.Errorf("%s: %+v", name, r)
		}
	}
}
