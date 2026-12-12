package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLoadProfileEnvEnforcesPermissionsAndAllowlist(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "cage.env")
	content := "# comment\n" +
		"CAGE_SSO_ENABLED=1\n" +
		"CAGE_SSO_ISSUER=\"https://sso.singularity-x.ai\"\n" +
		"LOCAL_MAIL_WATCH_BASE_URL=http://mailwatch.mini.tailcat\n" +
		"CAGE_TAILCAT_MAIL_HOST=mailwatch.mini.tailcat\n" +
		"CAGE_MAIL_TEST_ENTRY=0\n" +
		"CAGE_CONTROL_PORT=17779\n" +
		"HTTP_PROXY=http://127.0.0.1:9999\n" +
		"UNRELATED_SECRET=nope\n"

	// Reject world-readable 0644 file on Unix.
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(envFile, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CAGE_SSO_ENABLED", "")
		os.Unsetenv("CAGE_SSO_ENABLED")
		loadProfileEnv(dir)
		if got := os.Getenv("CAGE_SSO_ENABLED"); got != "" {
			t.Fatalf("0644 cage.env was loaded: %q", got)
		}
	}

	if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(envFile, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"CAGE_SSO_ENABLED", "CAGE_SSO_ISSUER", "LOCAL_MAIL_WATCH_BASE_URL", "CAGE_TAILCAT_MAIL_HOST", "CAGE_MAIL_TEST_ENTRY", "CAGE_CONTROL_PORT", "UNRELATED_SECRET"} {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}
	// Existing caller env must take precedence.
	t.Setenv("CAGE_CONTROL_PORT", "18888")

	loadProfileEnv(dir)

	if os.Getenv("CAGE_SSO_ENABLED") != "1" ||
		os.Getenv("CAGE_SSO_ISSUER") != "https://sso.singularity-x.ai" ||
		os.Getenv("LOCAL_MAIL_WATCH_BASE_URL") != "http://mailwatch.mini.tailcat" ||
		os.Getenv("CAGE_TAILCAT_MAIL_HOST") != "mailwatch.mini.tailcat" ||
		os.Getenv("CAGE_MAIL_TEST_ENTRY") != "0" {
		t.Fatal("allowlisted 0600 cage.env values were not loaded")
	}
	if os.Getenv("CAGE_CONTROL_PORT") != "18888" {
		t.Fatalf("caller env overridden: %q", os.Getenv("CAGE_CONTROL_PORT"))
	}
	if os.Getenv("UNRELATED_SECRET") != "" {
		t.Fatalf("disallowed key loaded: %q", os.Getenv("UNRELATED_SECRET"))
	}
}
