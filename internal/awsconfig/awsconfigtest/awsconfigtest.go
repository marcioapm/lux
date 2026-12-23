// Package awsconfigtest sets up the AWS default credentials chain for tests.
package awsconfigtest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Secret is the key CredentialProcess's command prints.
const Secret = "SENTINEL-secret"

// Profile makes the default chain see only a config file whose default
// profile is lines, and no other source: no network.
func Profile(t *testing.T, lines string) {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "AWS_") {
			t.Setenv(k, "") // restored when the test ends
			os.Unsetenv(k)
		}
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "config")
	if err := os.WriteFile(file, []byte("[default]\n"+lines+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", file)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(dir, "none"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

// CredentialProcess is Profile with a credential_process that prints a
// warning before its JSON, which the SDK cannot read.
func CredentialProcess(t *testing.T) {
	t.Helper()
	script := filepath.Join(t.TempDir(), "process")
	if err := os.WriteFile(script, []byte(`echo 'warning: old version'
echo '{"Version": 1, "AccessKeyId": "AKIDTEST", "SecretAccessKey": "`+Secret+`"}'
`), 0o600); err != nil {
		t.Fatal(err)
	}
	Profile(t, "credential_process = sh "+script)
}

// RequireHidden fails unless err is the failure of CredentialProcess's
// command, without the key.
func RequireHidden(t *testing.T, err error) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "credential_process") || strings.Contains(err.Error(), "SENTINEL") {
		t.Errorf("error %v: want the credential_process named, its output not", err)
	}
}
