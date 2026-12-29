package auth

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAppendExtraScopes(t *testing.T) {
	base := func() []string { return []string{"chat", "search"} }
	assert.Equal(t, []string{"chat", "search"}, appendExtraScopes(base(), ""))
	assert.Equal(t, []string{"chat", "search", "models"}, appendExtraScopes(base(), "models"))
	assert.Equal(t, []string{"chat", "search", "models", "x"}, appendExtraScopes(base(), " models, chat;x models "))
}

func TestResolveScopesWithoutExtrasMatchesBase(t *testing.T) {
	t.Setenv("GLEAN_OAUTH_EXTRA_SCOPES", "")
	assert.Equal(t, resolveBaseScopes(nil), resolveScopes(nil))
	t.Setenv("GLEAN_OAUTH_EXTRA_SCOPES", "models")
	assert.Contains(t, resolveScopes(nil), "models")
}

func TestAutoScopeOnlyWhenAdvertised(t *testing.T) {
	var mu sync.Mutex
	var srvURL string
	advertise := []string{"chat", "search", "models"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_, _ = io.WriteString(w, `{"resource":"`+srvURL+`","authorization_servers":["`+srvURL+`/oauth"]}`)
		case "/.well-known/oauth-authorization-server/oauth":
			_, _ = io.WriteString(w, `{"issuer":"`+srvURL+`/oauth","scopes_supported":["`+strings.Join(advertise, `","`)+`"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	mu.Lock()
	srvURL = srv.URL
	mu.Unlock()

	t.Setenv("GLEAN_TEST_AUTO_SCOPES", "1")
	t.Setenv("GLEAN_OAUTH_NO_AUTO_SCOPES", "")
	t.Setenv("GLEAN_OAUTH_EXTRA_SCOPES", "")
	t.Setenv("GLEAN_SERVER_URL", srv.URL)
	t.Setenv("GLEAN_API_TOKEN", "tok")

	assert.Contains(t, resolveScopes(nil), "models")
	assert.NotContains(t, resolveScopes(nil), "models:read")

	mu.Lock()
	advertise = []string{"chat", "search"}
	mu.Unlock()
	assert.NotContains(t, resolveScopes(nil), "models", "never request a scope the server doesn't list")
}
