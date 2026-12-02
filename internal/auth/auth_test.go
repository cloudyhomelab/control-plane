package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

type issuer struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newIssuer(t *testing.T) *issuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
	srv := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		json.NewEncoder(writer).Encode(jwks)
	}))
	t.Cleanup(srv.Close)
	return &issuer{srv: srv, key: key}
}

func (testIssuer *issuer) sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(claims)
	jws, err := signer.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	token, _ := jws.CompactSerialize()
	return token
}

func TestOIDC(t *testing.T) {
	iss := newIssuer(t)
	verifier := NewOIDC(context.Background(), "https://issuer.test", iss.srv.URL, "cp", []string{"cloudyhomelab", "some-user"})
	now := time.Now()
	good := func() map[string]any {
		return map[string]any{
			"iss":              "https://issuer.test",
			"aud":              "cp",
			"sub":              "repo:cloudyhomelab/infra:ref:refs/heads/main",
			"iat":              now.Unix(),
			"exp":              now.Add(5 * time.Minute).Unix(),
			"repository":       "cloudyhomelab/infra",
			"repository_owner": "cloudyhomelab",
			"ref":              "refs/heads/main",
			"run_id":           "42",
		}
	}

	claims, err := verifier.Verify(context.Background(), iss.sign(t, iss.key, good()))
	if err != nil {
		t.Fatal(err)
	}
	if claims["repository"] != "cloudyhomelab/infra" || claims["run_id"] != "42" {
		t.Errorf("claims = %v", claims)
	}
	personal := with(with(good(), "repository_owner", "some-user"), "repository", "some-user/dotfiles")
	if _, err := verifier.Verify(context.Background(), iss.sign(t, iss.key, personal)); err != nil {
		t.Errorf("second owner: %v", err)
	}

	otherKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	cases := map[string]string{
		"wrong audience": iss.sign(t, iss.key, with(good(), "aud", "other")),
		"wrong issuer":   iss.sign(t, iss.key, with(good(), "iss", "https://evil.test")),
		"expired":        iss.sign(t, iss.key, with(good(), "exp", now.Add(-time.Minute).Unix())),
		"wrong org":      iss.sign(t, iss.key, with(with(good(), "repository_owner", "evil"), "repository", "evil/infra")),
		"org mismatch":   iss.sign(t, iss.key, with(good(), "repository", "evil/infra")),
		"owner mismatch": iss.sign(t, iss.key, with(good(), "repository", "some-user/infra")),
		"bad signature":  iss.sign(t, otherKey, good()),
		"garbage":        "not.a.jwt",
	}
	for name, tok := range cases {
		if _, err := verifier.Verify(context.Background(), tok); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func with(claims map[string]any, key string, value any) map[string]any {
	claims[key] = value
	return claims
}

func TestDev(t *testing.T) {
	dev := Dev{Owners: []string{"cloudyhomelab", "some-user"}}
	for _, owner := range dev.Owners {
		token := DevToken(map[string]string{"repository": owner + "/x", "repository_owner": owner})
		claims, err := dev.Verify(context.Background(), token)
		if err != nil || claims["repository"] != owner+"/x" {
			t.Fatalf("%v %v", claims, err)
		}
	}
	if _, err := dev.Verify(context.Background(), DevToken(map[string]string{"repository": "evil/x", "repository_owner": "evil"})); err == nil {
		t.Error("expected org rejection")
	}
}
