package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aburan28/conductor/internal/wif"
)

// A workspace-scoped rule refuses an exchange that names no workspace. wif
// exec must say so before starting the workload instead of letting it fail
// its first exchange with an opaque 401.
func TestWIFExecFailsFastWhenRuleNeedsWorkspace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test shim uses a POSIX shell")
	}
	exchanges := 0
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		exchanges++
		if r.URL.Path != "/v1/oauth/token" {
			t.Errorf("unexpected probe path %q", r.URL.Path)
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"Authentication failed"}}`)
	}))
	defer probe.Close()
	t.Setenv("ANTHROPIC_BASE_URL", probe.URL)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "issuer.pem")
	if _, err := wif.CreateLocalKey(keyPath); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "workload-ran")
	shim := filepath.Join(dir, "delphi")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\ntouch \""+marker+"\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	err := cmdWIFExec(context.Background(), []string{
		"--provider", "local", "--key-file", keyPath,
		"--issuer", "https://laptop.example.test/issuer", "--subject", "conductor:laptop:test",
		"--rule-id", "fdrl_test", "--organization-id", "org-test",
		"--service-account-id", "svac_test", "--", "delphi", "run",
	})
	if err == nil {
		t.Fatal("a workspace-scoped rule was not reported")
	}
	for _, want := range []string{"--workspace-id", "fdrl_test", "https://laptop.example.test/issuer", "conductor:laptop:test", "401"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if !errors.Is(err, wif.ErrWorkspaceRequired) {
		t.Errorf("error does not wrap ErrWorkspaceRequired: %v", err)
	}
	if exchanges != 1 {
		t.Errorf("probe exchanges = %d, want 1", exchanges)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("the workload started although the rule needs a workspace")
	}
}

// When the endpoint cannot be reached the probe must not block the run.
func TestWIFExecContinuesWhenProbeUnreachable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test shim uses a POSIX shell")
	}
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := closed.URL
	closed.Close()
	t.Setenv("ANTHROPIC_BASE_URL", url)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "issuer.pem")
	if _, err := wif.CreateLocalKey(keyPath); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "workload-ran")
	shim := filepath.Join(dir, "delphi")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\ntouch \""+marker+"\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := cmdWIFExec(context.Background(), []string{
		"--provider", "local", "--key-file", keyPath,
		"--issuer", "https://laptop.example.test/issuer", "--subject", "conductor:laptop:test",
		"--rule-id", "fdrl_test", "--organization-id", "org-test",
		"--service-account-id", "svac_test", "--", "delphi", "run",
	}); err != nil {
		t.Fatalf("an unreachable endpoint must fail open: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("the workload did not start")
	}
}

func TestWIFChildEnvOverridesCredentials(t *testing.T) {
	got := wifChildEnv([]string{
		"PATH=/bin", "ANTHROPIC_API_KEY=old", "ANTHROPIC_AUTH_TOKEN=old",
		"CLAUDE_CODE_OAUTH_TOKEN=old",
		"ANTHROPIC_PROFILE=old", "ANTHROPIC_CUSTOM_HEADERS=X-Api-Key: old",
		"ANTHROPIC_BASE_URL=https://other.example",
		"CLAUDE_CODE_USE_BEDROCK=1", "ANTHROPIC_FEDERATION_RULE_ID=old",
	}, map[string]string{
		"ANTHROPIC_FEDERATION_RULE_ID":  "fdrl_new",
		"ANTHROPIC_IDENTITY_TOKEN_FILE": "/tmp/token",
	})
	s := strings.Join(got, "\n")
	for _, forbidden := range []string{"ANTHROPIC_API_KEY=", "ANTHROPIC_AUTH_TOKEN=",
		"CLAUDE_CODE_OAUTH_TOKEN=",
		"ANTHROPIC_PROFILE=", "ANTHROPIC_CUSTOM_HEADERS=", "ANTHROPIC_BASE_URL=", "CLAUDE_CODE_USE_BEDROCK=", "fdrl_old"} {
		if strings.Contains(s, forbidden) {
			t.Fatalf("conflicting credential leaked into child: %s", s)
		}
	}
	for _, required := range []string{"PATH=/bin", "ANTHROPIC_FEDERATION_RULE_ID=fdrl_new",
		"ANTHROPIC_IDENTITY_TOKEN_FILE=/tmp/token"} {
		if !strings.Contains(s, required) {
			t.Fatalf("missing child setting %q: %s", required, s)
		}
	}
}

func TestWIFExecPassesFileTokenToClaude(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test shim uses a POSIX shell")
	}
	dir := t.TempDir()
	claims, err := json.Marshal(map[string]any{
		"iss": "https://issuer.example", "sub": "runner", "aud": "https://api.anthropic.com",
		"iat": time.Now().Add(-time.Minute).Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	token := "eyJhbGciOiJSUzI1NiIsImtpZCI6ImsxIn0." + base64.RawURLEncoding.EncodeToString(claims) + ".c2ln"
	tokenPath := filepath.Join(dir, "identity")
	if err := os.WriteFile(tokenPath, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "received")
	shim := filepath.Join(dir, "claude")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nprintf '%s\\n%s\\n%s\\n' \"$ANTHROPIC_FEDERATION_RULE_ID\" \"$ANTHROPIC_IDENTITY_TOKEN_FILE\" \"$ANTHROPIC_API_KEY\" > \"$WIF_TEST_OUTPUT\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WIF_TEST_OUTPUT", output)
	t.Setenv("ANTHROPIC_API_KEY", "must-be-removed")
	if err := cmdWIFExec(context.Background(), []string{
		"--provider", "file", "--identity-token-file", tokenPath,
		"--rule-id", "fdrl_test", "--organization-id", "org-test",
		"--service-account-id", "svac_test", "--", "claude",
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw); got != "fdrl_test\n"+tokenPath+"\n\n" {
		t.Fatalf("Claude received unexpected federation environment: %q", got)
	}
}

func TestWIFExecMintsLocalAssertionForSupportedClients(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test shim uses a POSIX shell")
	}
	// Without --workspace-id, wif exec probes the rule with one exchange and
	// then rotates the assertion. Point the probe at a stub that accepts it
	// and records what it saw, so the test neither reaches Anthropic nor
	// hands the workload the spent assertion.
	var probed string
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		probed, _ = body["assertion"].(string)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"access_token":"stub","token_type":"Bearer","expires_in":600}`)
	}))
	defer probe.Close()
	t.Setenv("ANTHROPIC_BASE_URL", probe.URL)
	for _, executable := range []string{"claude", "delphi", "conductord"} {
		t.Run(executable, func(t *testing.T) {
			if executable == "conductord" {
				t.Setenv("CONDUCTOR_DELPHI_WIF_PROJECT_ID", "project-test-id")
			}
			dir := t.TempDir()
			keyPath := filepath.Join(dir, "issuer.pem")
			if _, err := wif.CreateLocalKey(keyPath); err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, "received-token")
			shim := filepath.Join(dir, executable)
			if err := os.WriteFile(shim, []byte("#!/bin/sh\nif [ -n \"$ANTHROPIC_API_KEY\" ]; then exit 3; fi\ncp \"$ANTHROPIC_IDENTITY_TOKEN_FILE\" \"$WIF_TEST_OUTPUT\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("WIF_TEST_OUTPUT", output)
			t.Setenv("ANTHROPIC_API_KEY", "must-be-removed")
			probed = ""
			if err := cmdWIFExec(context.Background(), []string{
				"--provider", "local", "--key-file", keyPath,
				"--issuer", "https://laptop.example.test/issuer", "--subject", "conductor:laptop:test",
				"--rule-id", "fdrl_test", "--organization-id", "org-test",
				"--service-account-id", "svac_test", "--", executable,
			}); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			received := strings.TrimSpace(string(raw))
			if probed == "" || probed == received {
				t.Fatalf("workload must receive an assertion other than the one the probe spent: probed %q received %q", probed, received)
			}
			parts := strings.Split(received, ".")
			if len(parts) != 3 {
				t.Fatal("workload did not receive a JWT assertion")
			}
			claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				t.Fatal(err)
			}
			var claims struct{ Iss, Sub, Aud string }
			if err := json.Unmarshal(claimsRaw, &claims); err != nil ||
				claims.Iss != "https://laptop.example.test/issuer" ||
				claims.Sub != "conductor:laptop:test" || claims.Aud != wif.Audience {
				t.Fatalf("unexpected local assertion claims: %+v, %v", claims, err)
			}
		})
	}
}

func TestWIFExecDoesNotWrapHostedDelphi(t *testing.T) {
	err := cmdWIFExec(context.Background(), []string{
		"--provider", "local", "--rule-id", "fdrl_test", "--organization-id", "org-test",
		"--service-account-id", "svac_test", "--", "conductor", "delphi", "ask",
	})
	if err == nil || !strings.Contains(err.Error(), "accepts only claude, delphi, project-scoped conductord, or conductor wrap claude") {
		t.Fatalf("unexpected hosted Delphi result: %v", err)
	}
}

func TestWIFExecConductordRequiresProject(t *testing.T) {
	err := cmdWIFExec(context.Background(), []string{
		"--provider", "local", "--rule-id", "fdrl_test", "--organization-id", "org-test",
		"--service-account-id", "svac_test", "--", "conductord",
	})
	if err == nil || !strings.Contains(err.Error(), "CONDUCTOR_DELPHI_WIF_PROJECT_ID") {
		t.Fatalf("unscoped server unexpectedly accepted: %v", err)
	}
}
