// Package license checks a Materialize license key offline, the same way the
// product does. The key itself is never returned or logged.
package license

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Public keys from the public Materialize repository (src/license-keys).
//
//go:embed production.pub
var productionPub []byte

//go:embed intermediate_root.pub
var intermediatePub []byte

const issuer = "Materialize, Inc."

type Info struct {
	EnvironmentID     string
	Expires           time.Time
	NotBefore         time.Time
	SignatureVerified bool
	SignatureProblem  string
	// CreditLimited is true when the key caps usage, as community keys do.
	CreditLimited bool
}

type claims struct {
	Exp           int64   `json:"exp"`
	Nbf           int64   `json:"nbf"`
	Iss           string  `json:"iss"`
	Aud           string  `json:"aud"`
	Version       int     `json:"version"`
	MaxRate       float64 `json:"max_credit_consumption_rate"`
	AllowOverride bool    `json:"allow_credit_consumption_override"`
	PublicKey     string  `json:"public_key"`
}

type header struct {
	Alg          string `json:"alg"`
	Typ          string `json:"typ"`
	Intermediate string `json:"mz_intermediate"`
}

func decode(tok string) (h header, c claims, err error) {
	p := strings.Split(tok, ".")
	if len(p) != 3 {
		return h, c, errors.New("not in the expected format (three parts separated by dots)")
	}
	for i, out := range []any{&h, &c} {
		b, err := base64.RawURLEncoding.DecodeString(p[i])
		if err != nil {
			return h, c, errors.New("not in the expected format (bad encoding)")
		}
		if json.Unmarshal(b, out) != nil {
			return h, c, errors.New("not in the expected format (bad contents)")
		}
	}
	return h, c, nil
}

func verify(tok string, pubPEM []byte) error {
	blk, _ := pem.Decode(pubPEM)
	if blk == nil {
		return errors.New("bad public key")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return err
	}
	rk, ok := k.(*rsa.PublicKey)
	if !ok {
		return errors.New("public key is not RSA")
	}
	i := strings.LastIndex(tok, ".")
	sig, err := base64.RawURLEncoding.DecodeString(tok[i+1:])
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(tok[:i]))
	return rsa.VerifyPSS(rk, crypto.SHA256, sum[:], sig, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthAuto})
}

func Parse(key string) (*Info, error) {
	return parse(key, [][]byte{productionPub, intermediatePub})
}

func parse(key string, roots [][]byte) (*Info, error) {
	key = strings.TrimSpace(key)
	h, c, err := decode(key)
	if err != nil {
		return nil, err
	}
	if c.Iss != issuer || c.Version != 1 || c.Exp == 0 {
		return nil, errors.New("not a Materialize license key")
	}
	in := &Info{
		EnvironmentID: c.Aud, Expires: time.Unix(c.Exp, 0).UTC(), NotBefore: time.Unix(c.Nbf, 0).UTC(),
		CreditLimited: !c.AllowOverride,
	}
	if h.Alg != "PS256" || h.Typ != "JWT" {
		in.SignatureProblem = "unexpected signing method"
		return in, nil
	}
	for _, r := range roots {
		if verify(key, r) == nil {
			in.SignatureVerified = true
			return in, nil
		}
	}
	in.SignatureProblem = "the signature does not match a known Materialize signing key"
	if h.Intermediate != "" {
		ih, ic, err := decode(h.Intermediate)
		if err == nil && ih.Typ == "mz-intermediate+jwt" && ih.Alg == "PS256" {
			for _, r := range roots {
				if verify(h.Intermediate, r) == nil && verify(key, []byte(ic.PublicKey)) == nil {
					in.SignatureVerified, in.SignatureProblem = true, ""
					if e := time.Unix(ic.Exp, 0).UTC(); e.Before(in.Expires) {
						in.Expires = e
					}
					return in, nil
				}
			}
		}
	}
	return in, nil
}

func (i *Info) String() string {
	return fmt.Sprintf("expires %s", i.Expires.Format("2006-01-02"))
}
