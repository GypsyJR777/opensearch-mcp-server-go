// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"strings"
	"testing"
)

func (s suite) connectionErrors(t *testing.T) {
	for _, tc := range []struct{ name, url string }{
		{"dns_failure", "https://nonexistent-cluster.invalid"},
		{"unreachable_host", "https://127.0.0.1:1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.start(t, env{"OPENSEARCH_URL": tc.url, "OPENSEARCH_USERNAME": "admin", "OPENSEARCH_PASSWORD": "invalid"}).connect(t, nil)
			call(t, c, "ClusterHealthTool", nil, true)
		})
	}
	const (
		nonPublic  = "resolves to a non-public address"
		disabled   = "Per-call connection overrides are disabled"
		noCreds    = "No caller-supplied credentials for the requested URL"
		noBase     = "No caller-supplied base credentials to assume the requested IAM role"
		badProfile = "Failed to create boto3 session with the requested profile"
		target     = "https://unreachable.invalid:9200"
	)
	base := env{"OPENSEARCH_URL": "https://server.invalid", "OPENSEARCH_DYNAMIC_CONNECTION": "true"}
	basic := env{"OPENSEARCH_USERNAME": "server-admin", "OPENSEARCH_PASSWORD": "server-secret"}
	aws := env{"AWS_REGION": "us-east-1", "AWS_ACCESS_KEY_ID": "test-access", "AWS_SECRET_ACCESS_KEY": "test-secret"}
	headers := env{"OPENSEARCH_HEADER_AUTH": "true"}
	ambient := env{"OPENSEARCH_ALLOW_AMBIENT_AWS_FALLBACK": "true"}
	off := env{"OPENSEARCH_DYNAMIC_CONNECTION": "false"}
	guard := env{"OPENSEARCH_SSRF_GUARD": "true"}
	urlOnly := object{"opensearch_url": target}
	headerURL := env{"opensearch-url": target}
	anonymous := func(url string) object { return object{"opensearch_url": url, "opensearch_no_auth": true} }

	for _, tc := range []struct {
		name          string
		vars          env
		args          object
		headers       env
		want, exclude []string
	}{
		{"refuses_loopback_address", guard, anonymous("https://127.0.0.1:9200"), nil, []string{nonPublic, "127.0.0.1"}, nil},
		{"refuses_private_address", guard, anonymous("https://10.0.0.5:9200"), nil, []string{nonPublic}, nil},
		{"refuses_link_local_address", guard, anonymous("https://169.254.1.1:9200"), nil, []string{nonPublic}, nil},
		{"refuses_plain_http", guard, anonymous("http://198.51.100.7:9200"), nil, []string{"must use https when OPENSEARCH_SSRF_GUARD is enabled"}, nil},
		{"guard_off_by_default_does_not_block_private_address", env{"AWS_REGION": "us-east-1"}, object{"opensearch_url": "https://127.0.0.1:9200"}, nil, []string{noCreds}, []string{nonPublic, "ssrf"}},
		{"refuses_url_override", off, urlOnly, nil, []string{disabled, "opensearch_url"}, nil},
		{"names_every_supplied_override_field", off, object{"opensearch_url": target, "opensearch_username": "caller", "opensearch_password": "caller-secret", "aws_region": "us-east-1"}, nil, []string{disabled, "aws_region", "opensearch_password", "opensearch_url", "opensearch_username"}, nil},
		{"refuses_auth_override_without_url", off, object{"aws_profile": "some-profile"}, nil, []string{disabled, "aws_profile"}, nil},
		{"refuses_header_url_with_no_header_credentials", merge(headers, basic), nil, headerURL, []string{noCreds}, nil},
		{"refuses_header_url_when_server_has_env_aws_keys", merge(headers, aws), nil, headerURL, []string{noCreds}, nil},
		{"header_url_with_header_credentials_is_not_refused", merge(headers, basic), nil, merge(headerURL, env{"aws-region": "us-east-1", "aws-access-key-id": "test-access", "aws-secret-access-key": "test-secret"}), nil, []string{noCreds}},
		{"refuses_when_server_has_env_basic_auth", basic, urlOnly, nil, []string{noCreds}, nil},
		{"refuses_when_server_has_env_aws_credentials", aws, urlOnly, nil, []string{noCreds}, nil},
		{"refuses_iam_role_without_caller_profile", aws, object{"opensearch_url": target, "aws_iam_arn": "arn:aws:iam::123456789012:role/SomeRole", "aws_region": "us-east-1"}, nil, []string{noBase}, nil},
		{"named_profile_that_fails_to_build_is_fatal", env{"AWS_REGION": "us-east-1"}, object{"opensearch_url": target, "aws_profile": "missing-profile", "aws_region": "us-east-1"}, nil, []string{badProfile}, nil},
		{"caller_with_own_credentials_is_not_refused", basic, anonymous(target), nil, nil, []string{noCreds, noBase, badProfile}},
		{"enabled_accepts_caller_url_without_credentials", merge(ambient, aws), urlOnly, nil, nil, []string{noCreds}},
		{"enabled_never_shares_basic_auth", merge(ambient, basic), urlOnly, nil, []string{"AWS credentials"}, nil},
		{"disabled_by_default", aws, urlOnly, nil, []string{noCreds}, nil},
		{"non_true_value_does_not_enable", merge(aws, env{"OPENSEARCH_ALLOW_AMBIENT_AWS_FALLBACK": "yes"}), urlOnly, nil, []string{noCreds}, nil},
		{"enabled_keeps_failed_profile_fatal", merge(ambient, env{"AWS_REGION": "us-east-1", "AWS_PROFILE": "missing-profile"}), urlOnly, nil, []string{badProfile}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := s.start(t, merge(base, tc.vars)).connect(t, tc.headers)
			text := call(t, c, "ListIndexTool", tc.args, true, tc.want...)
			for _, part := range append(tc.exclude, "server-admin", "server-secret", "caller-secret", "test-secret") {
				if strings.Contains(strings.ToLower(text), strings.ToLower(part)) {
					t.Errorf("unexpected %q in refusal", part)
				}
			}
		})
	}
}
