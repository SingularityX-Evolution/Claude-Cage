package main

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Lee-xeo/Claude-Cage/internal/host"
)

const maxProfileEnvBytes = 32 << 10

func allowedProfileEnvKey(key string) bool {
	if key == "CAGE_CONTROL_PORT" {
		return true
	}
	for _, prefix := range []string{
		"CAGE_SSO_",
		"LOCAL_MAIL_WATCH_",
		"CAGE_TAILCAT_",
		"CAGE_MAIL_",
	} {
		if strings.HasPrefix(key, prefix) && len(key) > len(prefix) {
			return true
		}
	}
	return false
}

// loadProfileEnv loads allowlisted Cage runtime settings from a 0600
// cage.env (or desktop.env) file inside the active profile directory.
// Existing process environment variables always take precedence.
func loadProfileEnv(profileDir string) {
	if profileDir == "" {
		return
	}
	for _, name := range []string{"cage.env", "desktop.env"} {
		envPath := filepath.Join(profileDir, name)
		if err := host.CheckPrivateFile(envPath); err != nil {
			continue
		}
		info, err := os.Lstat(envPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxProfileEnvBytes {
			continue
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			continue
		}
		data, err := os.ReadFile(envPath)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(strings.NewReader(string(data)))
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "export ")
			key, val, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			key = strings.TrimSpace(key)
			if !allowedProfileEnvKey(key) {
				continue
			}
			val = strings.TrimSpace(val)
			if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
				val = val[1 : len(val)-1]
			}
			if _, exists := os.LookupEnv(key); !exists {
				_ = os.Setenv(key, val)
			}
		}
		return
	}
}
