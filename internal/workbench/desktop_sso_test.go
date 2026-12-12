package workbench

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDesktopEntrySSOReturnsWorkloadOrigin(t *testing.T) {
	profile := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/sso/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"enabled":true,"authenticated":false}`))
	}))
	defer srv.Close()

	parsed, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	control := controlFile{
		Port:       port,
		Token:      strings.Repeat("a", 64),
		PID:        os.Getpid(),
		Controller: ControllerIdentity{PID: os.Getpid(), Protocol: 1},
	}
	if err := writePrivate(filepath.Join(profile, "control.json"), control); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CAGE_SSO_ENABLED", "1")
	t.Setenv("CAGE_SSO_ISSUER", "https://sso.singularity-x.ai")
	t.Setenv("CAGE_SSO_CLIENT_ID", "test-client")
	t.Setenv("CAGE_SSO_REDIRECT_URL", fmt.Sprintf("http://localhost:%d/api/sso/callback", port))

	result, err := DesktopEntry(filepath.Join(profile, "config.json"), DesktopOptions{})
	if err != nil {
		t.Fatalf("DesktopEntry SSO failed: %v", err)
	}
	wantURL := fmt.Sprintf("http://localhost:%d/", port)
	if result.Status != "ready" || !result.SSO || result.URL != wantURL {
		t.Fatalf("unexpected SSO DesktopResult: %+v (want url=%s)", result, wantURL)
	}
}
