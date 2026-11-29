package wif

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
)

// GrantTypeJWTBearer is the RFC 7523 grant the Anthropic token endpoint
// takes for a federated assertion.
const GrantTypeJWTBearer = "urn:ietf:params:oauth:grant-type:jwt-bearer"

// exchangeBetas are the anthropic-beta values the official SDKs send on a
// jwt-bearer exchange: the first unlocks the oauth/token family, the second
// routes the exchange to the federation service.
const exchangeBetas = "oauth-2025-04-20,oidc-federation-2026-04-01"

// defaultAPIBaseURL is where the token endpoint lives.
const defaultAPIBaseURL = "https://api.anthropic.com"

// ExchangeRequest is the jwt-bearer body of a workload-identity exchange.
// WorkspaceID is omitted when empty, which is exactly the case a
// workspace-scoped federation rule rejects.
type ExchangeRequest struct {
	GrantType        string `json:"grant_type"`
	Assertion        string `json:"assertion"`
	FederationRuleID string `json:"federation_rule_id"`
	OrganizationID   string `json:"organization_id"`
	ServiceAccountID string `json:"service_account_id,omitempty"`
	WorkspaceID      string `json:"workspace_id,omitempty"`
}

// APIBaseURL is the API root the token endpoint hangs off; ANTHROPIC_BASE_URL
// overrides it, as it does for the workloads themselves.
func APIBaseURL() string {
	if v := strings.TrimRight(os.Getenv("ANTHROPIC_BASE_URL"), "/"); v != "" {
		return v
	}
	return defaultAPIBaseURL
}

// ProbeExchange sends one jwt-bearer exchange and reports the endpoint's
// answer. A non-2xx status is the answer, not an error: only a failure to
// reach the endpoint is. The assertion is spent either way, because Anthropic
// identity tokens are single-use.
func ProbeExchange(ctx context.Context, req ExchangeRequest) (status int, body string, err error) {
	if req.GrantType == "" {
		req.GrantType = GrantTypeJWTBearer
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return 0, "", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, APIBaseURL()+"/v1/oauth/token", bytes.NewReader(raw))
	if err != nil {
		return 0, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("anthropic-beta", exchangeBetas)
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<12))
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, strings.TrimSpace(string(b)), nil
}

// WorkspaceRejected reports whether an exchange that carried no workspace was
// refused for that reason: the endpoint answered 401 or 403.
func WorkspaceRejected(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

// Truncate shortens an error body for a one-line message.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// ErrWorkspaceRequired is returned when the rule rejects a workspace-less
// exchange. The caller adds the rule and identity details.
var ErrWorkspaceRequired = errors.New("federation rule rejected a token exchange without a workspace")
