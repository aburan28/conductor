package wif

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProbeExchangeReportsStatusWithoutError(t *testing.T) {
	var gotPath, gotBeta, gotGrant, gotWorkspace string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotBeta = r.URL.Path, r.Header.Get("anthropic-beta")
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		gotGrant, _ = body["grant_type"].(string)
		gotWorkspace, _ = body["workspace_id"].(string)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"Authentication failed"}}`)
	}))
	t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
	status, body, err := ProbeExchange(context.Background(), ExchangeRequest{
		Assertion: "header.claims.signature", FederationRuleID: "fdrl_test",
		OrganizationID: "org_test", ServiceAccountID: "svac_test",
	})
	srv.Close()
	if err != nil || status != http.StatusUnauthorized {
		t.Fatalf("status %d, err %v; a refusal is the endpoint's answer, not a transport error", status, err)
	}
	if !strings.Contains(body, "Authentication failed") {
		t.Errorf("body = %q", body)
	}
	if gotPath != "/v1/oauth/token" || gotGrant != GrantTypeJWTBearer || gotWorkspace != "" {
		t.Errorf("request: path %q grant %q workspace %q", gotPath, gotGrant, gotWorkspace)
	}
	if gotBeta != exchangeBetas {
		t.Errorf("anthropic-beta = %q, want %q", gotBeta, exchangeBetas)
	}
}

func TestProbeExchangeTransportFailureIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // nothing listens any more
	t.Setenv("ANTHROPIC_BASE_URL", url)
	if _, _, err := ProbeExchange(context.Background(), ExchangeRequest{Assertion: "a.b.c"}); err == nil {
		t.Fatal("an unreachable endpoint must be reported as an error, not as a status")
	}
}

func TestAPIBaseURLDefaultsAndOverrides(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "")
	if got := APIBaseURL(); got != defaultAPIBaseURL {
		t.Errorf("default = %q", got)
	}
	t.Setenv("ANTHROPIC_BASE_URL", "https://proxy.example/")
	if got := APIBaseURL(); got != "https://proxy.example" {
		t.Errorf("override = %q, want trailing slash trimmed", got)
	}
}

func TestTokenFileRefreshWritesNewAssertion(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source")
	first := fakeToken(Audience, time.Now().Add(time.Hour))
	if err := os.WriteFile(source, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	tf, err := StartTokenFile(t.Context(), FileProvider{Path: source})
	if err != nil {
		t.Fatal(err)
	}
	defer tf.Stop()
	before, _ := os.ReadFile(tf.Path)
	second := fakeToken(Audience, time.Now().Add(2*time.Hour))
	if err := os.WriteFile(source, []byte(second), 0600); err != nil {
		t.Fatal(err)
	}
	if err := tf.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(tf.Path)
	if string(before) != first || string(after) != second {
		t.Fatalf("refresh did not rotate the assertion: before %q after %q", before, after)
	}
}

func TestWorkspaceRejected(t *testing.T) {
	for status, want := range map[int]bool{401: true, 403: true, 200: false, 400: false, 500: false} {
		if got := WorkspaceRejected(status); got != want {
			t.Errorf("WorkspaceRejected(%d) = %v, want %v", status, got, want)
		}
	}
}
