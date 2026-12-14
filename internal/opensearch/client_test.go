// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package opensearch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
)

type testRoundTrip func(*http.Request) (*http.Response, error)

func (f testRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportFallback(t *testing.T) {
	// Attempt counts measured against the Python buffered connection.
	for _, tc := range []struct {
		name, method       string
		cause              error
		failures, attempts int
		guarded, success   bool
	}{
		{"timeout recovers", "GET", context.DeadlineExceeded, 1, 2, false, true},
		{"timeout exhausted", "GET", context.DeadlineExceeded, 5, 2, false, false},
		{"guard skips fallback", "GET", context.DeadlineExceeded, 1, 1, true, false},
		{"disconnect recovers", "GET", io.EOF, 5, 6, false, true},
		{"disconnect exhausted", "GET", io.EOF, 20, 16, false, false},
		{"post disconnect", "POST", io.EOF, 20, 8, false, false},
		{"truncated response", "GET", io.ErrUnexpectedEOF, 20, 8, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			transport := testRoundTrip(func(r *http.Request) (*http.Response, error) {
				n++
				res := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}
				if n <= tc.failures {
					if tc.cause == io.ErrUnexpectedEOF {
						res.Body = io.NopCloser(iotest.ErrReader(tc.cause))
						res.ContentLength = 10
						return res, nil
					}
					return nil, tc.cause
				}
				return res, nil
			})
			c := &Client{ctx: t.Context(), base: "http://test.invalid", http: &http.Client{Transport: transport}}
			if tc.guarded {
				c.http.CheckRedirect = noRedirect
			}
			_, err := c.Request(tc.method, "/_search", nil, nil)
			if (err == nil) != tc.success || n != tc.attempts {
				t.Fatalf("got %d attempts, err=%v", n, err)
			}
			if !tc.success && !errors.Is(err, tc.cause) {
				t.Fatalf("missing cause: %v", err)
			}
		})
	}
}

func TestResponseError(t *testing.T) {
	err := ResponseError{Status: 404, raw: `{"error":{"type":"missing","reason":"no 'index'"},"status":404}`}
	if err.Error() != `NotFoundError(404, '{"error":{"type":"missing","reason":"no \'index\'"},"status":404}')` {
		t.Fatal(err.Error())
	}
}
