package license

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"testing"
	"time"
)

func sign(k *rsa.PrivateKey, h, c map[string]any) string {
	e := base64.RawURLEncoding.EncodeToString
	a, _ := json.Marshal(h)
	b, _ := json.Marshal(c)
	m := e(a) + "." + e(b)
	s := sha256.Sum256([]byte(m))
	sig, _ := rsa.SignPSS(rand.Reader, k, crypto.SHA256, s[:], &rsa.PSSOptions{SaltLength: 32})
	return m + "." + e(sig)
}

func pub(k *rsa.PrivateKey) []byte {
	b, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: b})
}

func TestParse(t *testing.T) {
	root, _ := rsa.GenerateKey(rand.Reader, 2048)
	mid, _ := rsa.GenerateKey(rand.Reader, 2048)
	exp := time.Now().Add(time.Hour).Unix()
	c := map[string]any{"iss": issuer, "aud": "env", "exp": exp, "nbf": 1, "version": 1}
	h := map[string]any{"alg": "PS256", "typ": "JWT"}
	roots := [][]byte{pub(root)}

	in, err := parse(sign(root, h, c), roots)
	if err != nil || !in.SignatureVerified || in.EnvironmentID != "env" || in.Expires.Unix() != exp {
		t.Fatalf("%+v %v", in, err)
	}
	if in, _ := parse(sign(mid, h, c), roots); in.SignatureVerified {
		t.Error("accepted a key signed by a stranger")
	}
	im := sign(root, map[string]any{"alg": "PS256", "typ": "mz-intermediate+jwt"}, map[string]any{"iss": issuer, "exp": exp - 60, "version": 1, "public_key": string(pub(mid))})
	in, _ = parse(sign(mid, map[string]any{"alg": "PS256", "typ": "JWT", "mz_intermediate": im}, c), roots)
	if !in.SignatureVerified || in.Expires.Unix() != exp-60 {
		t.Errorf("intermediate: %+v", in)
	}
	for _, bad := range []string{"", "abc", "a.b.c"} {
		if _, err := parse(bad, roots); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
