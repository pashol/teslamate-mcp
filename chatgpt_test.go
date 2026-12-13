package main

import (
	"crypto/rand"
	"crypto/rsa"
	"github.com/go-jose/go-jose/v3"
	"net/url"
	"testing"
	"time"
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

func configureChatGPTKey(t *testing.T, f *flow, key *rsa.PrivateKey) {
	f.b.keys.set = &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "key1", Use: "sig", Algorithm: "RS256"}}}
	f.b.keys.until = time.Now().Add(time.Minute)
}
