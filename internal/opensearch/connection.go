// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package opensearch

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"opensearch-mcp-server-go/internal/conv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

// Config resolves the destination and authentication for each tool call.
type Config struct {
	Mode, Profile       string
	Base                conv.Object
	Clusters            map[string]conv.Object
	HeaderAuth, Dynamic bool
	OAuth               *OAuthConfig
}

var noSource = errors.New("No OpenSearch datasource is available for this request")

func HeaderSources(h http.Header) ([]string, []string, error) {
	urls, n := conv.Split(h.Get("opensearch-url")), conv.Split(h.Get("opensearch-cluster-name"))
	if len(n) == 0 && len(urls) == 1 {
		n = []string{"default"}
	}
	if len(urls) == 0 || len(n) != len(urls) {
		return nil, nil, noSource
	}
	for i, name := range n {
		if slices.Contains(n[:i], name) {
			return nil, nil, noSource
		}
	}
	return urls, n, nil
}

func headerCluster(h http.Header, name string) (conv.Object, error) {
	urls, n, err := HeaderSources(h)
	if err != nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	i := slices.Index(n, name)
	if name == "" {
		if len(n) > 1 {
			return nil, fmt.Errorf("Multiple datasources are configured; opensearch_cluster_name is required to select one. Available: %s", strings.Join(n, ", "))
		}
		i = 0
	}
	if i < 0 {
		for j, k := range n {
			if strings.EqualFold(name, k) {
				if i >= 0 {
					i = -1
					break
				}
				i = j
			}
		}
	}
	if i < 0 {
		return nil, fmt.Errorf("opensearch_cluster_name %q is not among the configured datasources: %s", name, strings.Join(n, ", "))
	}
	c := conv.Object{"opensearch_url": urls[i], "opensearch_header_auth": true}
	for _, k := range []string{"aws-region", "aws-service-name"} {
		v := conv.Split(h.Get(k))
		if len(v) == 0 {
			continue
		}
		if len(v) != len(n) {
			return nil, noSource
		}
		if k == "aws-region" {
			c["aws_region"] = v[i]
		} else {
			c["is_serverless"] = strings.EqualFold(v[i], "aoss")
		}
	}
	return c, nil
}

func (s *Config) Serverless(a conv.Object, h http.Header) bool {
	if a["aws_opensearch_serverless"] != nil {
		return conv.Bool(a["aws_opensearch_serverless"])
	}
	if s.Mode == "multi" {
		name := conv.String(a["opensearch_cluster_name"])
		c := s.Clusters[name]
		if s.HeaderAuth {
			c, _ = headerCluster(h, name)
		}
		if c["is_serverless"] != nil {
			return conv.Bool(c["is_serverless"])
		}
	}
	return conv.EnvEnabled("AWS_OPENSEARCH_SERVERLESS") || strings.Contains(strings.ToLower(cmp.Or(conv.String(a["opensearch_url"]), conv.Env("OPENSEARCH_URL"))), "aoss.amazonaws.com")
}

func publicAddress(ip netip.Addr) bool {
	ip = ip.Unmap()
	if netip.MustParsePrefix("64:ff9b::/96").Contains(ip) {
		b := ip.As16()
		ip = netip.AddrFrom4([4]byte(b[12:]))
	}
	if !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	for _, p := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "100::/64", "2001:db8::/32", "2001::/23", "3fff::/20", "64:ff9b:1::/48", "2002::/16"} {
		if netip.MustParsePrefix(p).Contains(ip) {
			return false
		}
	}
	return true
}

func guardURL(ctx context.Context, u *url.URL, tr *http.Transport) error {
	if u.Scheme != "https" {
		return fmt.Errorf("Caller-supplied URL must use https when OPENSEARCH_SSRF_GUARD is enabled: %s", u)
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil || len(addresses) == 0 {
		return fmt.Errorf("Cannot resolve caller-supplied host %q: %v", u.Hostname(), err)
	}
	for _, ip := range addresses {
		if !publicAddress(ip) {
			return fmt.Errorf("Caller-supplied URL resolves to a non-public address (%s), blocked by OPENSEARCH_SSRF_GUARD: %s", ip, u)
		}
	}
	// Dial only the validated addresses, keeping the original hostname for TLS.
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		var d net.Dialer
		for _, ip := range addresses {
			var conn net.Conn
			conn, err = d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, err
	}
	return nil
}

func tlsConfig(c conv.Object) (*tls.Config, error) {
	conf := &tls.Config{InsecureSkipVerify: c["ssl_verify"] != nil && !conv.Bool(c["ssl_verify"])}
	if !conf.InsecureSkipVerify {
		conf.VerifyConnection = verifyAuthorityKeys
	}
	ca, cert, key := conv.String(c["opensearch_ca_cert_path"]), conv.String(c["opensearch_client_cert_path"]), conv.String(c["opensearch_client_key_path"])
	if (key == "") != (cert == "") {
		return nil, errors.New("OpenSearch mTLS requires both client certificate and client key paths to be set")
	}
	if ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, fmt.Errorf("OpenSearch CA certificate file does not exist or is not a file: %s", ca)
		}
		conf.RootCAs = x509.NewCertPool()
		if !conf.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("invalid OpenSearch CA certificate")
		}
	}
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, err
		}
		conf.Certificates = []tls.Certificate{pair}
	}
	return conf, nil
}

// Python 3.13's default TLS context requires an authority key identifier
// on issued v3 certificates. Check this only after normal x509 verification.
func verifyAuthorityKeys(state tls.ConnectionState) error {
	for _, chain := range state.VerifiedChains {
		valid := true
		for i, cert := range chain {
			if i < len(chain)-1 && cert.Version == 3 && len(cert.AuthorityKeyId) == 0 {
				valid = false
				break
			}
		}
		if valid {
			return nil
		}
	}
	return errors.New("certificate verify failed: Missing Authority Key Identifier")
}

func AWSConfig(ctx context.Context, profile, region string) (aws.Config, error) {
	var opts []func(*config.LoadOptions) error
	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}
	if region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	return config.LoadDefaultConfig(ctx, opts...)
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func (s *Config) Connect(ctx context.Context, a conv.Object, h http.Header) (*Client, error) {
	var overrides []string
	for _, k := range conv.Keys(s.Base) {
		if k != "opensearch_cluster_name" && a[k] != nil {
			overrides = append(overrides, k)
		}
	}
	oauth := s.OAuth != nil && h != nil
	if oauth && len(overrides) > 0 {
		return nil, errors.New("OAuth mode does not allow per-call connection overrides")
	}
	multi := s.Mode == "multi"
	var c conv.Object
	caller := false
	profile := cmp.Or(s.Profile, conv.Env("AWS_PROFILE"))
	useHeader := s.HeaderAuth
	if multi {
		name := conv.String(a["opensearch_cluster_name"])
		c = s.Clusters[name]
		if s.HeaderAuth {
			var err error
			c, err = headerCluster(h, name)
			if err != nil {
				return nil, err
			}
			caller = true
		}
		if c == nil {
			if oauth {
				return nil, errors.New("OAuth mode requires a configured cluster name")
			}
			if name == "" {
				return nil, errors.New("In multi mode, opensearch_cluster_name must be provided")
			}
			return nil, fmt.Errorf("Cluster %q not found in configuration", name)
		}
		useHeader = conv.Bool(c["opensearch_header_auth"])
	} else {
		if !s.Dynamic && len(overrides) > 0 {
			return nil, fmt.Errorf("Per-call connection overrides are disabled but the request supplied: %s. Set OPENSEARCH_DYNAMIC_CONNECTION=true to allow them.", strings.Join(overrides, ", "))
		}
		c = conv.Object{"profile": profile, "iam_arn": conv.Env("AWS_IAM_ARN"), "is_serverless": conv.EnvEnabled("AWS_OPENSEARCH_SERVERLESS"), "timeout": conv.Env("OPENSEARCH_TIMEOUT"), "ssl_verify": !strings.EqualFold(conv.Env("OPENSEARCH_SSL_VERIFY"), "false")}
		for _, k := range []string{"opensearch_url", "opensearch_username", "opensearch_password", "aws_region", "opensearch_ca_cert_path", "opensearch_client_cert_path", "opensearch_client_key_path"} {
			c[k] = conv.Env(strings.ToUpper(k))
		}
		c["opensearch_no_auth"] = conv.EnvEnabled("OPENSEARCH_NO_AUTH")
		aliases := map[string]string{"aws_profile": "profile", "aws_iam_arn": "iam_arn", "aws_opensearch_serverless": "is_serverless", "opensearch_timeout": "timeout", "opensearch_ssl_verify": "ssl_verify"}
		for _, k := range overrides {
			dest := cmp.Or(aliases[k], k)
			if dest != "ssl_verify" || conv.Bool(a[k]) {
				c[dest] = a[k]
			}
		}
		caller = a["opensearch_url"] != nil
	}
	raw := strings.TrimSpace(conv.String(c["opensearch_url"]))
	user, password := conv.String(c["opensearch_username"]), conv.String(c["opensearch_password"])
	noAuth := conv.Bool(c["opensearch_no_auth"])
	role := conv.String(c["iam_arn"])
	profile = cmp.Or(conv.String(c["profile"]), profile)
	region := conv.String(c["aws_region"])
	serverless := conv.Bool(c["is_serverless"])
	var bearer, access, secret, session string
	headerURL := s.HeaderAuth && (multi || envHeader(h, "opensearch-url") != "")
	if s.HeaderAuth && !multi {
		if headerURL {
			raw = envHeader(h, "opensearch-url")
		}
		region = cmp.Or(envHeader(h, "aws-region"), region)
		if service := envHeader(h, "aws-service-name"); service != "" {
			serverless = strings.EqualFold(service, "aoss")
		}
	}
	caller = caller || headerURL
	ambient := conv.EnvEnabled("OPENSEARCH_ALLOW_AMBIENT_AWS_FALLBACK")
	// A request-supplied destination must not inherit the operator’s identity.
	if caller {
		c = conv.Without(c, "opensearch_client_cert_path", "opensearch_client_key_path")
		user, password = "", ""
		if !ambient {
			profile, role = "", ""
		}
		if !headerURL {
			user, password = strings.TrimSpace(conv.String(a["opensearch_username"])), conv.String(a["opensearch_password"])
			if !ambient {
				profile, role = conv.String(a["aws_profile"]), conv.String(a["aws_iam_arn"])
			}
			if !noAuth && user != "" && password == "" {
				return nil, errors.New("Incomplete Basic credential in tool arguments: password is empty.")
			}
			useHeader = false
		}
	}
	if useHeader {
		access, secret, session = envHeader(h, "aws-access-key-id"), envHeader(h, "aws-secret-access-key"), envHeader(h, "aws-session-token")
		if u, p, ok := (&http.Request{Header: h}).BasicAuth(); ok && u != "" {
			if !noAuth && p == "" {
				return nil, errors.New("Incomplete Basic credential in Authorization header: password is empty.")
			}
			if p != "" {
				user, password = u, p
			}
		}
		bearer = bearerToken(h)
	}
	if raw == "" {
		if s.HeaderAuth {
			return nil, errors.New("OPENSEARCH_URL is required. Please provide it either in request headers (opensearch-url) or via the OPENSEARCH_URL environment variable")
		}
		return nil, errors.New("OPENSEARCH_URL environment variable is required but not set")
	}
	if !multi && conv.Env("OPENSEARCH_TIMEOUT") != "" {
		if _, err := strconv.Atoi(conv.Env("OPENSEARCH_TIMEOUT")); err != nil {
			return nil, fmt.Errorf("invalid literal for int() with base 10: '%s'", conv.Env("OPENSEARCH_TIMEOUT"))
		}
	}
	if oauth {
		if err := oauthURL(raw, "OpenSearch URL"); err != nil {
			return nil, err
		}
		token, err := s.OAuth.Exchange(ctx, bearerToken(h))
		if err != nil {
			return nil, err
		}
		noAuth = false
		bearer = token
		c = conv.Pick(c, "timeout", "max_response_size", "opensearch_ca_cert_path")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("Invalid OpenSearch URL format: [unparseable URL redacted]")
	}
	if u.Port() != "" {
		if _, err := strconv.ParseUint(u.Port(), 10, 16); err != nil {
			return nil, errors.New("Invalid OpenSearch URL format: [unparseable URL redacted]")
		}
	}
	if !caller && u.User != nil && user == "" {
		user = u.User.Username()
		password, _ = u.User.Password()
	}
	if caller {
		// A final path parameter may contain a session identifier.
		last := strings.LastIndex(u.Path, "/") + 1
		if i := strings.IndexByte(u.Path[last:], ';'); i >= 0 {
			u.Path = u.Path[:last+i]
			u.RawPath = ""
		}
	}
	u.User = nil
	u.Fragment = ""
	u.RawQuery = ""
	u.ForceQuery = false
	tlsCfg, err := tlsConfig(c)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{TLSClientConfig: tlsCfg}
	timeout := conv.Int(c["timeout"])
	if timeout <= 0 {
		timeout = 30
	}
	limit := conv.Int(cmp.Or(conv.String(c["max_response_size"]), conv.Env("OPENSEARCH_MAX_RESPONSE_SIZE")))
	cl := &Client{ctx: ctx, base: strings.TrimRight(u.String(), "/"), http: &http.Client{Transport: tr, Timeout: time.Duration(timeout) * time.Second}, limit: limit, service: "es"}
	if serverless {
		cl.service = "aoss"
	}
	if caller && conv.EnvEnabled("OPENSEARCH_SSRF_GUARD") {
		if err := guardURL(ctx, u, tr); err != nil {
			return nil, err
		}
		cl.http.CheckRedirect = noRedirect
	}
	if oauth {
		cl.http.CheckRedirect = noRedirect
	}
	if noAuth {
		return cl, nil
	}
	if bearer != "" {
		cl.bearer = bearer
		return cl, nil
	}
	if access != "" && secret != "" && cmp.Or(region, conv.Env("AWS_REGION")) != "" {
		cl.creds = credentials.NewStaticCredentialsProvider(access, secret, session)
		cl.region = cmp.Or(region, conv.Env("AWS_REGION"))
		return cl, nil
	}
	if role == "" && user != "" && password != "" {
		cl.user, cl.password = strings.TrimSpace(user), password
		return cl, nil
	}
	if caller && profile == "" && !ambient {
		if role != "" {
			return nil, errors.New("No caller-supplied base credentials to assume the requested IAM role for the requested URL. Pair aws_iam_arn with aws_profile in the same call, or set OPENSEARCH_ALLOW_AMBIENT_AWS_FALLBACK=true.")
		}
		return nil, errors.New("No caller-supplied credentials for the requested URL. Provide auth in the same call (basic, AWS keys/region, IAM role, or profile) or set opensearch_no_auth. To let the server sign caller-supplied URLs with its own AWS credentials, the operator can set OPENSEARCH_ALLOW_AMBIENT_AWS_FALLBACK=true.")
	}
	cfg, err := AWSConfig(ctx, profile, region)
	if err != nil && !caller && profile != "" {
		cfg, err = AWSConfig(ctx, "", region)
	}
	if err != nil {
		// The profile failure is part of the original MCP tool's error contract.
		var missing config.SharedConfigProfileNotExistError
		if errors.As(err, &missing) {
			err = fmt.Errorf("The config profile (%s) could not be found", profile)
		}
		return nil, fmt.Errorf("Failed to create boto3 session with the requested profile '%s': %w", profile, err)
	}
	if cfg.Region == "" {
		return nil, errors.New("AWS region is required for AWS credentials authentication")
	}
	cl.region, cl.creds = cfg.Region, cfg.Credentials
	if role != "" {
		cl.role = true
		cl.creds = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), role, func(o *stscreds.AssumeRoleOptions) { o.RoleSessionName = "OpenSearchClientSession" }))
	}
	return cl, nil
}

func envHeader(h http.Header, k string) string { return strings.TrimSpace(h.Get(k)) }
func bearerToken(h http.Header) string {
	p := strings.Fields(h.Get("Authorization"))
	if len(p) == 2 && strings.EqualFold(p[0], "bearer") {
		return p[1]
	}
	return ""
}
