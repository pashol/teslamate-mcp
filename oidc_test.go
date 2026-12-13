package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"github.com/coreos/go-oidc/v3/oidc"
	"net/url"
	"strings"
	"testing"
	"time"
)

const publicBase = "https://mcp.example.org"

func googleEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{"MCP_ALLOWED_ORIGINS": publicBase, "MCP_OAUTH_BASE_URL": publicBase, "MCP_OAUTH_SIGNING_KEY": strings.Repeat("s", 40), "MCP_OAUTH_STORAGE_KEY": base64.URLEncoding.EncodeToString(make([]byte, 32)), "MCP_OAUTH_STORAGE_DIR": t.TempDir(), "MCP_GOOGLE_CLIENT_ID": "client", "MCP_GOOGLE_CLIENT_SECRET": "secret", "MCP_GOOGLE_ALLOWED_EMAILS": "User@example.org"} {
		t.Setenv(k, v)
	}
}
func TestProviderConfig(t *testing.T) {
	if c, err := loadProvider(); err != nil || c != nil {
		t.Fatal("bearer default")
	}
	googleEnv(t)
	check := func(issuer string) {
		t.Helper()
		c, err := loadProvider()
		if err != nil || c.issuer != issuer {
			t.Fatal(issuer, err)
		}
		u, _ := url.Parse(c.authURL("state", "nonce", "verifier"))
		if u.Query().Get("scope") != "openid email" || u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("redirect_uri") != publicBase+"/auth/callback" {
			t.Fatal("upstream authorization parameters")
		}
	}
	check("https://accounts.google.com")
	for k, v := range map[string]string{"MCP_GOOGLE_CLIENT_SECRET": "", "MCP_OAUTH_STORAGE_KEY": "bad", "MCP_GOOGLE_ALLOWED_EMAILS": "", "MCP_OAUTH_BASE_URL": "http://unsafe", "MCP_OAUTH_PROVIDER": "invalid", "MCP_OAUTH_SIGNING_KEY": "short"} {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, v)
			if _, err := loadProvider(); err == nil {
				t.Fatal("accepted", k)
			}
		})
	}
	t.Setenv("MCP_OAUTH_PROVIDER", "infomaniak")
	if _, err := loadProvider(); err == nil {
		t.Fatal("reused Google credentials")
	}
	t.Setenv("MCP_OIDC_CLIENT_ID", "client2")
	t.Setenv("MCP_OIDC_CLIENT_SECRET", "secret2")
	t.Setenv("MCP_OIDC_ALLOWED_EMAILS", "user@example.org")
	check("https://login.infomaniak.com")
	t.Setenv("MCP_OAUTH_PROVIDER", "oidc")
	t.Setenv("MCP_OIDC_ISSUER", "http://bad")
	if _, err := loadProvider(); err == nil {
		t.Fatal("accepted insecure issuer")
	}
	t.Setenv("MCP_OIDC_ISSUER", "https://id.example.org/tenant/")
	check("https://id.example.org/tenant/")
}

func signed(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	b, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	msg := enc([]byte(`{"alg":"RS256","kid":"key1"}`)) + "." + enc(b)
	hash := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	return msg + "." + enc(sig)
}
func claims(issuer, nonce string) map[string]any {
	return map[string]any{"iss": issuer, "aud": "client", "sub": "123", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce, "email": "user@example.org", "email_verified": true}
}
func TestVerifiedIdentity(t *testing.T) {
	googleEnv(t)
	c, err := loadProvider()
	if err != nil {
		t.Fatal(err)
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	c.verifier = oidc.NewVerifier(c.issuer, &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, &oidc.Config{ClientID: c.id})
	for k, v := range map[string]any{"valid": true, "iss": "other", "aud": "other", "azp": "other", "nonce": "other", "sub": "", "email_verified": false, "missing": nil, "email": "other@example.org", "exp": 1, "signature": nil} {
		x := claims(c.issuer, "expected")
		x[k] = v
		if k == "missing" {
			delete(x, "email_verified")
		}
		raw := signed(t, key, x)
		if k == "signature" {
			raw += "X"
		}
		_, err := c.verifyIdentity(context.Background(), raw, "expected")
		if (err == nil) != (k == "valid") {
			t.Fatal(k, err)
		}
	}
}
