package main

import (
	"context"
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type identity struct{ Subject, Email string }
type providerConfig struct {
	base, issuer, id, secret, dir, signing, name string
	key                                          []byte
	allowed                                      map[string]bool
	oauth                                        oauth2.Config
	verifier                                     *oidc.IDTokenVerifier
}

func loadProvider() (*providerConfig, error) {
	get := os.Getenv
	mode := get("MCP_OAUTH_PROVIDER")
	if mode == "" {
		for _, key := range []string{"MCP_GOOGLE_CLIENT_ID", "MCP_GOOGLE_CLIENT_SECRET", "MCP_GOOGLE_ALLOWED_EMAILS", "MCP_OAUTH_BASE_URL", "MCP_OAUTH_SIGNING_KEY", "MCP_OAUTH_STORAGE_KEY", "MCP_OAUTH_STORAGE_DIR", "MCP_OIDC_CLIENT_ID", "MCP_OIDC_CLIENT_SECRET", "MCP_OIDC_ALLOWED_EMAILS", "MCP_OIDC_ISSUER"} {
			if get(key) != "" {
				mode = "google"
				break
			}
		}
		if mode == "" {
			return nil, nil
		}
	}
	c := &providerConfig{base: strings.TrimSuffix(get("MCP_OAUTH_BASE_URL"), "/"), dir: get("MCP_OAUTH_STORAGE_DIR"), signing: get("MCP_OAUTH_SIGNING_KEY"), allowed: map[string]bool{}}
	prefix := "MCP_OIDC_"
	switch mode {
	case "google":
		c.issuer, c.name = "https://accounts.google.com", "Google"
		if get(prefix+"CLIENT_ID") == "" && get(prefix+"CLIENT_SECRET") == "" && get(prefix+"ALLOWED_EMAILS") == "" {
			prefix = "MCP_GOOGLE_"
		}
	case "infomaniak":
		c.issuer, c.name = "https://login.infomaniak.com", "Infomaniak"
	case "oidc":
		c.issuer = get("MCP_OIDC_ISSUER")
	default:
		return nil, errors.New("invalid MCP_OAUTH_PROVIDER")
	}
	if mode != "oidc" && get("MCP_OIDC_ISSUER") != "" {
		return nil, errors.New("custom issuer requires MCP_OAUTH_PROVIDER=oidc")
	}
	c.id, c.secret = get(prefix+"CLIENT_ID"), get(prefix+"CLIENT_SECRET")
	u, err := url.Parse(c.issuer)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(c.issuer, "?#") {
		return nil, errors.New("invalid HTTPS OIDC issuer")
	}
	if c.name == "" {
		c.name = u.Host
	}
	allowedBase := false
	for _, v := range strings.Split(get("MCP_ALLOWED_ORIGINS"), ",") {
		if strings.TrimSpace(v) == c.base {
			allowedBase = true
		}
	}
	if _, err := origin(c.base); err != nil || !strings.HasPrefix(c.base, "https://") || !allowedBase {
		return nil, errors.New("OAuth base must be an allowed HTTPS origin")
	}
	for _, v := range strings.Split(get(prefix+"ALLOWED_EMAILS"), ",") {
		email := strings.ToLower(strings.TrimSpace(v))
		local, domain, ok := strings.Cut(email, "@")
		if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || strings.IndexFunc(email, unicode.IsSpace) >= 0 {
			return nil, errors.New("explicit allowed email addresses required")
		}
		c.allowed[email] = true
	}
	c.key, err = base64.URLEncoding.DecodeString(get("MCP_OAUTH_STORAGE_KEY"))
	if err != nil || len(c.key) != 32 || len(c.signing) < 32 || strings.IndexFunc(c.signing, unicode.IsSpace) >= 0 || !filepath.IsAbs(c.dir) || strings.TrimSpace(c.id) == "" || strings.TrimSpace(c.secret) == "" {
		return nil, errors.New("invalid OAuth credentials, keys or storage directory")
	}
	c.oauth = oauth2.Config{ClientID: c.id, ClientSecret: c.secret, RedirectURL: c.base + "/auth/callback", Scopes: []string{"openid", "email"}}
	return c, nil
}

// Discover lazily so an unavailable identity provider never blocks health or bearer access.
func (c *providerConfig) discover(ctx context.Context) (*providerConfig, error) {
	p, err := oidc.NewProvider(ctx, c.issuer)
	if err != nil {
		return nil, err
	}
	copy := *c
	copy.oauth.Endpoint = p.Endpoint()
	var meta struct {
		Keys string `json:"jwks_uri"`
	}
	if err := p.Claims(&meta); err != nil {
		return nil, err
	}
	for _, s := range []string{copy.oauth.Endpoint.AuthURL, copy.oauth.Endpoint.TokenURL, meta.Keys} {
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
			return nil, errors.New("invalid OIDC endpoint")
		}
	}
	copy.verifier = p.VerifierContext(ctx, &oidc.Config{ClientID: c.id})
	return &copy, nil
}
func (c *providerConfig) authURL(state, nonce, verifier string) string {
	return c.oauth.AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))
}
func (c *providerConfig) verifyIdentity(ctx context.Context, raw, nonce string) (identity, error) {
	token, err := c.verifier.Verify(ctx, raw)
	var claims struct {
		Email    string `json:"email"`
		Verified bool   `json:"email_verified"`
		Party    string `json:"azp"`
	}
	if err != nil || nonce == "" || token.Nonce != nonce || strings.TrimSpace(token.Subject) == "" || token.Claims(&claims) != nil || !claims.Verified || !c.allowed[strings.ToLower(claims.Email)] || ((claims.Party != "" || len(token.Audience) > 1) && claims.Party != c.id) {
		return identity{}, errors.New("identity rejected")
	}
	return identity{token.Subject, strings.ToLower(claims.Email)}, nil
}
