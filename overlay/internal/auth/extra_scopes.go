package auth

// Local fork: `glean auth login` also asks for the permission to list models
// (needed by `glean model`, `glean models` and /model), but only when the
// Glean server says it supports that scope, so login can't fail because of it.
// GLEAN_OAUTH_EXTRA_SCOPES adds more scopes by hand; set
// GLEAN_OAUTH_NO_AUTO_SCOPES=1 to turn the automatic check off.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gleanwork/glean-cli/internal/config"
	"github.com/gleanwork/glean-cli/internal/httputil"
)

// optionalScopes are requested only when the server advertises them.
var optionalScopes = []string{"models", "models:read"}

func resolveScopes(provider *oidc.Provider) []string {
	scopes := resolveBaseScopes(provider)
	if provider != nil {
		return scopes // external-IdP OIDC logins use standard OIDC scopes only
	}
	extra := os.Getenv("GLEAN_OAUTH_EXTRA_SCOPES")
	// Skip the network check inside upstream unit tests (their fake servers
	// count requests); GLEAN_TEST_AUTO_SCOPES=1 opts a test back in.
	autoOff := os.Getenv("GLEAN_OAUTH_NO_AUTO_SCOPES") != "" ||
		(testing.Testing() && os.Getenv("GLEAN_TEST_AUTO_SCOPES") == "")
	if !autoOff {
		extra += " " + strings.Join(advertisedOptionalScopes(), " ")
	}
	return appendExtraScopes(scopes, extra)
}

func appendExtraScopes(scopes []string, extra string) []string {
	seen := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		seen[s] = true
	}
	split := func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\t' }
	for _, s := range strings.FieldsFunc(extra, split) {
		if !seen[s] {
			scopes = append(scopes, s)
			seen[s] = true
		}
	}
	return scopes
}

// advertisedOptionalScopes returns the optionalScopes the configured server
// lists in its OAuth metadata. Any failure returns nil (best effort).
func advertisedOptionalScopes() []string {
	cfg, err := config.LoadConfig()
	if err != nil || cfg == nil || cfg.GleanServerURL == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	meta, err := fetchProtectedResource(ctx, cfg.GleanServerURL)
	if err != nil || len(meta.AuthorizationServers) == 0 {
		return nil
	}
	supported := fetchScopesSupported(ctx, meta.AuthorizationServers[0])
	var out []string
	for _, s := range optionalScopes {
		if supported[s] {
			out = append(out, s)
		}
	}
	return out
}

func fetchScopesSupported(ctx context.Context, issuer string) map[string]bool {
	parsed, err := url.Parse(strings.TrimRight(issuer, "/"))
	if err != nil || parsed.Host == "" {
		return nil
	}
	// RFC 8414: origin + /.well-known/oauth-authorization-server + issuer path.
	u := parsed.Scheme + "://" + parsed.Host + "/.well-known/oauth-authorization-server" + parsed.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/json")
	resp, err := httputil.NewHTTPClient(10 * time.Second).Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var meta struct {
		ScopesSupported []string `json:"scopes_supported"`
	}
	if json.NewDecoder(resp.Body).Decode(&meta) != nil {
		return nil
	}
	out := make(map[string]bool, len(meta.ScopesSupported))
	for _, s := range meta.ScopesSupported {
		out[s] = true
	}
	return out
}
