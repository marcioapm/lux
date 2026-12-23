package awsconfig

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/processcreds"
	"github.com/aws/aws-sdk-go-v2/credentials/ssocreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/marcioapm/lux/internal/awsconfig/awsconfigtest"
)

func load(t *testing.T, optFns ...func(*config.LoadOptions) error) aws.Config {
	t.Helper()
	cfg, err := Load(t.Context(), append([]func(*config.LoadOptions) error{config.WithRegion("eu-west-1")}, optFns...)...)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestUnreadableCredentialProcess(t *testing.T) {
	awsconfigtest.CredentialProcess(t)
	raw, err := config.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Credentials.Retrieve(t.Context()); err == nil || !strings.Contains(err.Error(), awsconfigtest.Secret) {
		t.Fatalf("the SDK's error does not quote the output: %v", err)
	}
	cfg := load(t)
	_, err = cfg.Credentials.Retrieve(t.Context())
	awsconfigtest.RequireHidden(t, err)
	if pe := (*processcreds.ProviderError)(nil); errors.As(err, &pe) {
		t.Error("wraps the SDK's error")
	}
	_, err = sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), nil)
	awsconfigtest.RequireHidden(t, err)
}

// The role's source credentials are retrieved inside the provider, where
// the error is wrapped by the AssumeRole call's.
func TestUnreadableCredentialProcessOfASourceProfile(t *testing.T) {
	awsconfigtest.CredentialProcess(t)
	f, err := os.OpenFile(os.Getenv("AWS_CONFIG_FILE"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(f, "[profile role]\nrole_arn = arn:aws:iam::123456789012:role/r\nsource_profile = default\n")
	f.Close()
	_, err = load(t, config.WithSharedConfigProfile("role")).Credentials.Retrieve(t.Context())
	awsconfigtest.RequireHidden(t, err)
}

func TestContainerEndpointError(t *testing.T) {
	for name, contentType := range map[string]string{"text": "text/plain", "json": "application/json"} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `{"code": "SENTINEL-code", "message": "SENTINEL-message"}`)
			}))
			defer srv.Close()
			awsconfigtest.Profile(t, "")
			t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", srv.URL)
			_, err := load(t).Credentials.Retrieve(t.Context())
			if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "SENTINEL") {
				t.Fatalf("error %v: want the status, not the answer", err)
			}
			// What the SDK's retryer reads.
			var status interface{ HTTPStatusCode() int }
			if !errors.As(err, &status) || status.HTTPStatusCode() != http.StatusForbidden {
				t.Errorf("no HTTPStatusCode in %v", err)
			}
			if api := smithy.APIError(nil); errors.As(err, &api) {
				t.Error("wraps the SDK's error")
			}
		})
	}
}

// SSO's answer, its roleCredentials not the object the SDK expects.
func TestUnreadableSSOAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"roleCredentials": %q}`, awsconfigtest.Secret)
	}))
	defer srv.Close()
	const startURL = "https://sso.example"
	awsconfigtest.Profile(t, "sso_start_url = "+startURL+"\nsso_region = eu-west-1\nsso_account_id = 123456789012\nsso_role_name = r")
	t.Setenv("AWS_ENDPOINT_URL_SSO", srv.URL)
	t.Setenv("HOME", t.TempDir())
	token, err := ssocreds.StandardCachedTokenFilepath(startURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(token), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(token, []byte(`{"accessToken": "token", "expiresAt": "`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := config.LoadDefaultConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Credentials.Retrieve(t.Context()); err == nil || !strings.Contains(err.Error(), awsconfigtest.Secret) {
		t.Fatalf("the SDK's error does not quote the answer: %v", err)
	}
	cfg := load(t)
	_, retrieve := cfg.Credentials.Retrieve(t.Context())
	_, call := sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), nil)
	for _, err := range []error{retrieve, call} {
		if err == nil || !strings.Contains(err.Error(), "could not be read (it is not shown)") || strings.Contains(err.Error(), "SENTINEL") {
			t.Errorf("error %v: want it to say the answer is not shown, and not show it", err)
		}
		if de := (*smithy.DeserializationError)(nil); errors.As(err, &de) {
			t.Error("wraps the SDK's error")
		}
	}
}

// AWS's own refusals, and the chain's, stay in full.
func TestOtherErrorsStay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<ErrorResponse><Error><Code>AccessDenied</Code><Message>not authorized to assume r</Message></Error></ErrorResponse>`)
	}))
	defer srv.Close()
	awsconfigtest.Profile(t, "aws_access_key_id = AKIDTEST\naws_secret_access_key = secret\n"+
		"[profile role]\nrole_arn = arn:aws:iam::123456789012:role/r\nsource_profile = default\n"+
		"[profile sso]\nsso_start_url = https://sso.example\nsso_region = eu-west-1\nsso_account_id = 123456789012\nsso_role_name = r")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AWS_ENDPOINT_URL_STS", srv.URL)
	for profile, want := range map[string]string{"role": "api error AccessDenied: not authorized to assume r", "sso": "SSO"} {
		opt := config.WithSharedConfigProfile(profile)
		raw, err := config.LoadDefaultConfig(t.Context(), config.WithRegion("eu-west-1"), opt)
		if err != nil {
			t.Fatal(err)
		}
		_, sdk := raw.Credentials.Retrieve(t.Context())
		_, err = load(t, opt).Credentials.Retrieve(t.Context())
		if sdk == nil || err == nil || !strings.Contains(err.Error(), want) || fmt.Sprintf("%T", err) != fmt.Sprintf("%T", sdk) {
			t.Errorf("%s: %v, want as the SDK's %v", profile, err, sdk)
		}
	}
	os.Unsetenv("AWS_ENDPOINT_URL_STS")
	cfg, err := Load(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sts.NewFromConfig(cfg).GetCallerIdentity(t.Context(), nil); err == nil || !strings.Contains(strings.ToLower(err.Error()), "region") {
		t.Errorf("no region: %v", err)
	}
}

// Credentials that do not expire are retrieved once, expired ones again.
func TestCaching(t *testing.T) {
	dir := t.TempDir()
	runs := filepath.Join(dir, "runs")
	script := filepath.Join(dir, "process")
	for expiration, want := range map[string]int{
		"":                     1,
		"2001-01-01T00:00:00Z": 3,
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339): 1,
	} {
		field := ""
		if expiration != "" {
			field = `, "Expiration": "` + expiration + `"`
		}
		if err := os.WriteFile(script, []byte("echo run >> "+runs+"\n"+
			`echo '{"Version": 1, "AccessKeyId": "AKIDTEST", "SecretAccessKey": "secret"`+field+"}'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		os.Remove(runs)
		awsconfigtest.Profile(t, "credential_process = sh "+script)
		cfg := load(t)
		for range 3 {
			if c, err := cfg.Credentials.Retrieve(t.Context()); err != nil || c.AccessKeyID != "AKIDTEST" || c.CanExpire != (expiration != "") {
				t.Fatalf("%+v %v", c, err)
			}
		}
		b, _ := os.ReadFile(runs)
		if got := strings.Count(string(b), "run"); got != want {
			t.Errorf("expiration %q: the process ran %d times, want %d", expiration, got, want)
		}
	}
}

// What the SDK asks of a provider beyond Retrieve, and cancellation.
func TestProviderBehavesAsTheSDKs(t *testing.T) {
	awsconfigtest.Profile(t, "credential_process = sleep 10")
	cfg := load(t)
	if src := cfg.Credentials.(aws.CredentialProviderSource).ProviderSources(); len(src) == 0 {
		t.Error("no credential sources")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := cfg.Credentials.Retrieve(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("ended context: %v after %s", err, time.Since(start))
	}

	static := load(t, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("AKIDSTATIC", "secret", "")))
	if c, err := static.Credentials.Retrieve(t.Context()); err != nil || c.AccessKeyID != "AKIDSTATIC" {
		t.Errorf("static credentials: %+v %v", c, err)
	}
	anonymous := load(t, config.WithCredentialsProvider(aws.AnonymousCredentials{}))
	for name, c := range map[string]struct {
		cfg  aws.Config
		want bool
	}{"anonymous": {anonymous, true}, "static": {static, false}} {
		if got := aws.IsCredentialsProvider(c.cfg.Credentials, (*aws.AnonymousCredentials)(nil)); got != c.want {
			t.Errorf("%s: anonymous %v", name, got)
		}
	}
}
