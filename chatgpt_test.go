package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/url"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v3"
)

func TestChatGPTReconnect(t *testing.T) {
	f := setupFlow(t)
	f.id = "https://chatgpt.com/oauth/abc_X12-34/client.json"
	p := f.authorizeWith("https://chatgpt.com/connector/oauth/abc_X12-34", "openid https://www.googleapis.com/auth/userinfo.email")
	f.request("POST", "/token", p.Encode(), 400)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	configureChatGPTKey(t, f, key)
	assertion := func(v url.Values, aud string) {
		now := time.Now()
		v.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
		v.Set("client_assertion", signed(t, key, map[string]any{"iss": f.id, "sub": f.id, "aud": aud, "jti": rand.Text(), "iat": now.Unix(), "exp": now.Add(2 * time.Minute).Unix()}))
	}
	assertion(p, "https://wrong.example/token")
	f.request("POST", "/token", p.Encode(), 400)
	assertion(p, publicBase+"/token")
	code := p.Get("code")
	p.Set("code", "invalid-code")
	f.request("POST", "/token", p.Encode(), 400)
	p.Set("code", code)
	f.request("POST", "/token", p.Encode(), 400)
	assertion(p, publicBase+"/token")
	access, refresh := f.exchange(p)
	f.list(access, 200)
	refresh.Set("client_assertion_type", p.Get("client_assertion_type"))
	refresh.Set("client_assertion", p.Get("client_assertion"))
	f.request("POST", "/token", refresh.Encode(), 400)
	assertion(refresh, publicBase+"/token")
	refresh.Del("client_id")
	access, _ = f.exchange(refresh)
	f.list(access, 200)
}

// ChatGPT signs assertions on its own servers; a sub-second clock skew
// against this host must not fail the nbf/iat checks (2026-12-14 incident:
// fosite's MapClaims.Valid accounting has no skew tolerance at all).
func TestChatGPTAssertionClockSkew(t *testing.T) {
	f := setupFlow(t)
	f.id = "https://chatgpt.com/oauth/abc_X12-34/client.json"
	p := f.authorizeWith("https://chatgpt.com/connector/oauth/abc_X12-34", "openid https://www.googleapis.com/auth/userinfo.email")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	configureChatGPTKey(t, f, key)
	skewed := func(v url.Values) {
		now := time.Now()
		v.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
		v.Set("client_assertion", signed(t, key, map[string]any{"iss": f.id, "sub": f.id, "aud": publicBase + "/token", "jti": rand.Text(), "iat": now.Add(10 * time.Second).Unix(), "nbf": now.Add(10 * time.Second).Unix(), "exp": now.Add(70 * time.Second).Unix()}))
	}
	skewed(p)
	access, refresh := f.exchange(p)
	f.list(access, 200)
	skewed(refresh)
	access, _ = f.exchange(refresh)
	f.list(access, 200)
}

// A rotated refresh token presented again within the grace window (parallel
// ChatGPT workers racing one rotation) gets the same pair back instead of
// revoking the whole family. After the grace window the same presentation
// is treated as theft: invalid_grant and the family dies.
func TestRefreshReuseGrace(t *testing.T) {
	f := setupFlow(t)
	_, refresh := f.exchange(f.authorize())
	access2, refresh2 := f.exchange(refresh)
	w := f.request("POST", "/token", refresh.Encode(), 200)
	var grant struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if json.Unmarshal(w.Body.Bytes(), &grant) != nil {
		t.Fatal("replay response")
	}
	if grant.Access != access2 || grant.Refresh != refresh2.Get("refresh_token") {
		t.Fatal("replay must return the rotated pair")
	}
	f.list(grant.Access, 200)
	_, refresh3 := f.exchange(refresh2)
	// Expire the grace window for the token refresh2 just spent, then
	// present it again: theft path revokes the family.
	sig := f.b.strategy.RefreshTokenSignature(context.Background(), refresh2.Get("refresh_token"))
	err := f.b.update(context.Background(), func(ctx context.Context) error {
		var rec map[string]any
		if err := f.b.read(txFrom(ctx), "spent", sig, &rec); err != nil {
			return err
		}
		rec["ReplayUntil"] = 0
		rec["Access"] = ""
		return f.b.put(txFrom(ctx), "spent", sig, rec, refreshLife)
	})
	if err != nil {
		t.Fatal(err)
	}
	f.request("POST", "/token", refresh2.Encode(), 400)
	f.request("POST", "/token", refresh3.Encode(), 400)
}

func configureChatGPTKey(t *testing.T, f *flow, key *rsa.PrivateKey) {
	f.b.keys.set = &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "key1", Use: "sig", Algorithm: "RS256"}}}
	f.b.keys.until = time.Now().Add(time.Minute)
}
