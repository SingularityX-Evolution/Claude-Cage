package workbench

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestSSOPreviewHarness serves the built frontend with just enough canned
// workbench API for the real SSO entry, employee bar and logout to render. It
// is used for the non-interactive browser verification recorded in
// docs/sso-e2e/ and is skipped in normal test runs.
func TestSSOPreviewHarness(t *testing.T) {
	if os.Getenv("CAGE_SSO_PREVIEW") != "1" {
		t.Skip("set CAGE_SSO_PREVIEW=1 to start the browser preview harness")
	}
	s := testServer(t)
	writeSSOIdentityFile(t, s.profile)

	mux := http.NewServeMux()
	mux.HandleFunc("/api/sso/status", s.ssoStatus)
	mux.HandleFunc("/api/sso/login", s.ssoLogin)
	mux.HandleFunc("/api/sso/callback", s.ssoCallback)
	mux.HandleFunc("/api/sso/logout", s.ssoLogout)
	mux.HandleFunc("/api/account", func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{
			"exists": true, "unlocked": true, "username": "Preview", "device_binding": "preview",
			"recovery_ready": false, "require_authentication": false, "background_running": false,
		})
	})
	mux.HandleFunc("/api/client/context", func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{
			"mode": "local", "desktop_gateway": false, "client_only": false,
			"connection_id": "preview", "connection": map[string]any{"state": "connected"},
		})
	})
	mux.HandleFunc("/api/client/language", func(w http.ResponseWriter, r *http.Request) {
		jsonReply(w, map[string]any{"language": "system", "active": "zh-CN", "system": "zh-CN"})
	})
	mux.HandleFunc("/api/environment/initialization", func(w http.ResponseWriter, r *http.Request) {
		// Keep the workbench shell in its loading frame so the employee bar is
		// the visible signed-in surface during the screenshot.
		<-r.Context().Done()
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { jsonReply(w, map[string]any{}) })
	mux.Handle("/", http.FileServer(http.Dir("web")))

	app := httptest.NewServer(mux)
	t.Cleanup(app.Close)
	s.origin = app.URL
	idp := newFakeSSOIdP(t, "cage-preview-client", app.URL+"/api/sso/callback")
	idp.setUserinfo(map[string]any{
		"sub": "subject-alice", "email": "alice@singularity-x.ai", "displayName": "Preview Employee",
	})
	env := map[string]string{
		"CAGE_SSO_ENABLED":         "1",
		"CAGE_SSO_ISSUER":          idp.url(),
		"CAGE_SSO_CLIENT_ID":       "cage-preview-client",
		"CAGE_SSO_REDIRECT_URL":    app.URL + "/api/sso/callback",
		"CAGE_SSO_ALLOWED_DOMAINS": "singularity-x.ai",
	}
	s.envLookup = mapEnv(env)

	urlFile := filepath.Join("..", "..", ".cache", "sso-preview-url")
	_ = os.MkdirAll(filepath.Dir(urlFile), 0o755)
	if err := os.WriteFile(urlFile, []byte(app.URL), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("SSO preview harness ready at %s", app.URL)
	deadline := time.Now().Add(30 * time.Minute)
	for time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
	}
}
