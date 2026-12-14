// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package opensearch

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"opensearch-mcp-server-go/internal/conv"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

// Authentication failures are deliberately rate limited and never include tokens.
type logGate struct{ next atomic.Int64 }

func (g *logGate) allow() bool {
	now := time.Now().Unix()
	next := g.next.Load()
	return now >= next && g.next.CompareAndSwap(next, now+60)
}

type OAuthConfig struct {
	rejected, failed                                                      logGate
	issuer, resource, jwks, tokenURL, id, secret, target, scope, audience string
	algorithms, scopes                                                    []string
	mu                                                                    sync.Mutex
	keys                                                                  jose.JSONWebKeySet
	expires                                                               time.Time
}

func oauthURL(raw, name string) error {
	u, err := url.Parse(raw)
	if err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
		loop := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
		if port := u.Port(); port != "" {
			_, err = strconv.ParseUint(port, 10, 16)
		}
		if err == nil && (u.Scheme == "https" || u.Scheme == "http" && loop) {
			return nil
		}
	}
	return fmt.Errorf("%s must be an HTTPS URL (HTTP is allowed only on loopback), without credentials, query, or fragment", name)
}

func scopes(s string) []string { return strings.Fields(strings.ReplaceAll(s, ",", " ")) }
func LoadOAuth(mode string) (*OAuthConfig, error) {
	switch strings.ToLower(conv.Env("MCP_OAUTH_ENABLED")) {
	case "", "false", "0", "off", "no":
		return nil, nil
	case "true", "1", "on", "yes":
	default:
		return nil, errors.New("MCP_OAUTH_ENABLED must be true or false (also accepts 1/0, yes/no, on/off)")
	}
	if conv.EnvEnabled("OPENSEARCH_HEADER_AUTH") {
		return nil, errors.New("OAuth token exchange cannot be combined with OPENSEARCH_HEADER_AUTH")
	}
	if conv.Bool(conv.Env("OPENSEARCH_DYNAMIC_CONNECTION")) {
		return nil, errors.New("OAuth token exchange cannot be combined with OPENSEARCH_DYNAMIC_CONNECTION")
	}
	for _, key := range []string{"ISSUER_URL", "RESOURCE_URL", "JWKS_URL", "TOKEN_URL", "CLIENT_ID", "CLIENT_SECRET", "OPENSEARCH_AUDIENCE"} {
		k := "MCP_OAUTH_" + key
		if conv.Env(k) == "" {
			return nil, fmt.Errorf("%s must be set when MCP_OAUTH_ENABLED=true", k)
		}
		if strings.HasSuffix(k, "_URL") {
			if err := oauthURL(conv.Env(k), k); err != nil {
				return nil, err
			}
		}
	}
	if mode == "single" {
		if err := oauthURL(conv.Env("OPENSEARCH_URL"), "OPENSEARCH_URL"); err != nil {
			return nil, err
		}
	}
	o := &OAuthConfig{
		issuer:   conv.Env("MCP_OAUTH_ISSUER_URL"),
		resource: conv.Env("MCP_OAUTH_RESOURCE_URL"),
		jwks:     conv.Env("MCP_OAUTH_JWKS_URL"),
		tokenURL: conv.Env("MCP_OAUTH_TOKEN_URL"),
		id:       conv.Env("MCP_OAUTH_CLIENT_ID"),
		secret:   conv.Env("MCP_OAUTH_CLIENT_SECRET"),
		target:   conv.Env("MCP_OAUTH_OPENSEARCH_AUDIENCE"),
		scope:    conv.Env("MCP_OAUTH_OPENSEARCH_SCOPES"),
		scopes:   scopes(conv.Env("MCP_OAUTH_REQUIRED_SCOPES")),
	}
	o.audience = cmp.Or(conv.Env("MCP_OAUTH_AUDIENCE"), o.resource)
	if strings.TrimRight(o.target, "/") == strings.TrimRight(o.audience, "/") {
		return nil, errors.New("MCP and OpenSearch must have distinct token audiences")
	}
	algs, set := os.LookupEnv("MCP_OAUTH_ALGORITHMS")
	if !set {
		algs = "RS256"
	}
	o.algorithms = scopes(algs)
	allowed := strings.Fields("RS256 RS384 RS512 PS256 PS384 PS512 ES256 ES384 ES512 EdDSA")
	if len(o.algorithms) == 0 || slices.ContainsFunc(o.algorithms, func(v string) bool { return !slices.Contains(allowed, v) }) {
		return nil, errors.New("MCP_OAUTH_ALGORITHMS must contain supported asymmetric JWT algorithms")
	}
	return o, nil
}

var oauthHTTP = &http.Client{Timeout: 10 * time.Second, CheckRedirect: noRedirect}

func (o *OAuthConfig) Exchange(ctx context.Context, token string) (result string, failure error) {
	status, category := 0, "request_error"
	defer func() {
		if failure != nil && o.failed.allow() {
			slog.Warn("OpenSearch token exchange failed", "http_status", status, "category", category)
		}
	}()
	const access = "urn:ietf:params:oauth:token-type:access_token"
	failed := errors.New("OpenSearch token exchange failed; no fallback credentials were used")
	if token == "" {
		return "", failed
	}
	form := url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:token-exchange"}, "subject_token": {token}, "subject_token_type": {access}, "requested_token_type": {access}, "audience": {o.target}}
	if o.scope != "" {
		form.Set("scope", o.scope)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", o.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", failed
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(o.id), url.QueryEscape(o.secret))
	res, err := oauthHTTP.Do(req)
	if err != nil {
		return "", failed
	}
	defer res.Body.Close()
	status = res.StatusCode
	if status != 200 {
		category = "http_error"
		return "", failed
	}
	category = "invalid_response"
	var p conv.Object
	if json.NewDecoder(res.Body).Decode(&p) != nil {
		return "", failed
	}
	v, _ := p["access_token"].(string)
	if v == "" || v == token || strings.IndexFunc(v, func(r rune) bool { return r <= 32 || r > 126 }) >= 0 || !strings.EqualFold(conv.String(p["token_type"]), "bearer") || p["issued_token_type"] != access {
		return "", failed
	}
	if expires, ok := p["expires_in"]; ok {
		x := conv.Number(expires)
		if x <= 0 || math.IsInf(x, 0) || math.IsNaN(x) {
			return "", failed
		}
	}
	return v, nil
}

func (o *OAuthConfig) key(ctx context.Context, kid string) (any, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if time.Now().After(o.expires) || len(o.keys.Key(kid)) == 0 {
		req, err := http.NewRequestWithContext(ctx, "GET", o.jwks, nil)
		if err != nil {
			return nil, err
		}
		res, err := oauthHTTP.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		var set jose.JSONWebKeySet
		if res.StatusCode != 200 || json.NewDecoder(res.Body).Decode(&set) != nil {
			return nil, errors.New("invalid JWKS")
		}
		o.keys = set
		o.expires = time.Now().Add(5 * time.Minute)
	}
	for _, k := range o.keys.Key(kid) {
		if k.IsPublic() && (k.Use == "" || k.Use == "sig") {
			return k.Key, nil
		}
	}
	return nil, errors.New("no matching signing key")
}

func (o *OAuthConfig) verify(ctx context.Context, raw string) int {
	aud := []string{o.audience}
	if o.resource == o.audience {
		base := strings.TrimRight(o.resource, "/")
		aud = []string{base, base + "/"}
	}
	claims := jwt.MapClaims{}
	token, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) { return o.key(ctx, conv.String(t.Header["kid"])) },
		jwt.WithValidMethods(o.algorithms), jwt.WithExpirationRequired(),
		jwt.WithIssuer(o.issuer), jwt.WithAudience(aud...), jwt.WithIssuedAt())
	if err != nil || !token.Valid {
		if raw != "" && o.rejected.allow() {
			slog.Info("Bearer token rejected")
		}
		return 401
	}
	scope := claims["scope"]
	if scope == nil {
		scope = claims["scp"]
	}
	have := conv.Names(scope)
	if v, ok := scope.(string); ok {
		have = scopes(v)
	} else if scope == nil {
		have = conv.Names(claims["scopes"])
	}
	for _, v := range o.scopes {
		if !slices.Contains(have, v) {
			return 403
		}
	}
	return 200
}

func (o *OAuthConfig) Protect(next http.Handler) http.Handler {
	u, _ := url.Parse(o.resource)
	path := "/.well-known/oauth-protected-resource" + strings.TrimRight(u.Path, "/")
	metadata := u.Scheme + "://" + u.Host + path
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == path && r.Method == "GET" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Access-Control-Allow-Origin", "*")
			json.NewEncoder(w).Encode(conv.Object{"resource": o.resource, "authorization_servers": []string{o.issuer}, "scopes_supported": o.scopes, "resource_name": "OpenSearch MCP Server", "bearer_methods_supported": []string{"header"}})
			return
		}
		status := o.verify(r.Context(), bearerToken(r.Header))
		if status != 200 {
			code := "invalid_token"
			if status == 403 {
				code = "insufficient_scope"
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer error=%q, resource_metadata=%q", code, metadata))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(conv.Object{"error": code})
			return
		}
		next.ServeHTTP(w, r)
	})
}
