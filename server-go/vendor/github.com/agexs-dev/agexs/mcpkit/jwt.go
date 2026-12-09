package mcpkit

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// jwk is one key of a JWKS document (RSA or EC P-256/P-384).
type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// keySet fetches and caches the issuer's signing keys. An unknown kid triggers a refetch, at most once per minRefresh.
type keySet struct {
	url        string
	client     *http.Client
	minRefresh time.Duration

	mu      sync.Mutex
	keys    map[string]crypto.PublicKey
	fetched time.Time
}

func newKeySet(url string, client *http.Client) *keySet {
	return &keySet{url: url, client: client, minRefresh: time.Minute, keys: map[string]crypto.PublicKey{}}
}

func (ks *keySet) key(ctx context.Context, kid string) (crypto.PublicKey, error) {
	ks.mu.Lock()
	defer ks.mu.Unlock()
	if k, ok := ks.lookup(kid); ok {
		return k, nil
	}
	if !ks.fetched.IsZero() && time.Since(ks.fetched) < ks.minRefresh {
		return nil, fmt.Errorf("unknown signing key %q", kid)
	}
	if err := ks.fetch(ctx); err != nil {
		return nil, err
	}
	if k, ok := ks.lookup(kid); ok {
		return k, nil
	}
	return nil, fmt.Errorf("unknown signing key %q", kid)
}

// lookup finds a key by kid; a token without kid matches when the set has exactly one key.
func (ks *keySet) lookup(kid string) (crypto.PublicKey, bool) {
	if kid != "" {
		k, ok := ks.keys[kid]
		return k, ok
	}
	if len(ks.keys) == 1 {
		for _, k := range ks.keys {
			return k, true
		}
	}
	return nil, false
}

func (ks *keySet) fetch(ctx context.Context) error {
	ks.fetched = time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ks.url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	res, err := ks.client.Do(req)
	if err != nil {
		return fmt.Errorf("fetch jwks: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("fetch jwks: HTTP %d", res.StatusCode)
	}
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&doc); err != nil {
		return fmt.Errorf("decode jwks: %w", err)
	}
	keys := map[string]crypto.PublicKey{}
	for _, k := range doc.Keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		pub, err := k.publicKey()
		if err != nil {
			continue
		}
		keys[k.Kid] = pub
	}
	if len(keys) == 0 {
		return errors.New("jwks has no usable signing keys")
	}
	ks.keys = keys
	return nil
}

func b64int(s string) (*big.Int, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(b), nil
}

func (k jwk) publicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err := b64int(k.N)
		if err != nil {
			return nil, err
		}
		e, err := b64int(k.E)
		if err != nil {
			return nil, err
		}
		if n.BitLen() < 2048 || !e.IsInt64() {
			return nil, errors.New("weak or invalid rsa key")
		}
		return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
	case "EC":
		var curve elliptic.Curve
		switch k.Crv {
		case "P-256":
			curve = elliptic.P256()
		case "P-384":
			curve = elliptic.P384()
		default:
			return nil, fmt.Errorf("unsupported curve %q", k.Crv)
		}
		x, err := b64int(k.X)
		if err != nil {
			return nil, err
		}
		y, err := b64int(k.Y)
		if err != nil {
			return nil, err
		}
		return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil
	}
	return nil, fmt.Errorf("unsupported key type %q", k.Kty)
}

// claims are the access token claims mcpkit reads (RFC 9068).
type claims struct {
	Iss      string   `json:"iss"`
	Sub      string   `json:"sub"`
	Aud      audience `json:"aud"`
	Exp      int64    `json:"exp"`
	Nbf      int64    `json:"nbf"`
	ClientID string   `json:"client_id"`
	Scope    string   `json:"scope"`
	Email    string   `json:"email"`
	Name     string   `json:"name"`
	Groups   []string `json:"groups"`
}

// audience accepts the aud claim as a string or a list.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = []string{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return err
	}
	*a = many
	return nil
}

// verifyJWT checks the signature of a compact JWS with the issuer's keys and returns its claims.
// Only asymmetric algorithms are accepted (never "none" or HMAC).
func verifyJWT(ctx context.Context, token string, ks *keySet) (*claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("not a jwt")
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("bad jwt header")
	}
	var head struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(hb, &head); err != nil {
		return nil, errors.New("bad jwt header")
	}
	var h func() hash.Hash
	var ch crypto.Hash
	switch head.Alg {
	case "RS256", "PS256", "ES256":
		h, ch = sha256.New, crypto.SHA256
	case "RS384", "PS384", "ES384":
		h, ch = sha512.New384, crypto.SHA384
	case "RS512", "PS512":
		h, ch = sha512.New, crypto.SHA512
	default:
		return nil, fmt.Errorf("unsupported jwt alg %q", head.Alg)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, errors.New("bad jwt signature")
	}
	key, err := ks.key(ctx, head.Kid)
	if err != nil {
		return nil, err
	}
	d := h()
	d.Write([]byte(parts[0] + "." + parts[1]))
	sum := d.Sum(nil)
	switch pub := key.(type) {
	case *rsa.PublicKey:
		switch head.Alg[:2] {
		case "RS":
			err = rsa.VerifyPKCS1v15(pub, ch, sum, sig)
		case "PS":
			err = rsa.VerifyPSS(pub, ch, sum, sig, nil)
		default:
			err = errors.New("alg does not match key")
		}
	case *ecdsa.PublicKey:
		if head.Alg[:2] != "ES" {
			return nil, errors.New("alg does not match key")
		}
		size := (pub.Curve.Params().BitSize + 7) / 8
		if len(sig) != 2*size {
			return nil, errors.New("bad ecdsa signature")
		}
		r, s := new(big.Int).SetBytes(sig[:size]), new(big.Int).SetBytes(sig[size:])
		if !ecdsa.Verify(pub, sum, r, s) {
			err = errors.New("bad signature")
		}
	default:
		err = errors.New("unsupported key")
	}
	if err != nil {
		return nil, errors.New("bad jwt signature")
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("bad jwt payload")
	}
	var c claims
	if err := json.Unmarshal(pb, &c); err != nil {
		return nil, errors.New("bad jwt payload")
	}
	return &c, nil
}
