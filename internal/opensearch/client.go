// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package opensearch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"opensearch-mcp-server-go/internal/conv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

type Client struct {
	role                                          bool
	ctx                                           context.Context
	http                                          *http.Client
	base, user, password, bearer, region, service string
	creds                                         aws.CredentialsProvider
	limit                                         int
}

type ResponseError struct {
	Status int
	Detail any
	raw    string
}

func (e *ResponseError) Error() string {
	kind := map[int]string{400: "RequestError", 401: "AuthenticationException", 403: "AuthorizationException", 404: "NotFoundError", 409: "ConflictError"}[e.Status]
	if kind == "" {
		kind = "TransportError"
	}
	return fmt.Sprintf("%s(%d, %s)", kind, e.Status, conv.Repr(e.raw))
}

func (c *Client) Close() { c.http.CloseIdleConnections() }
func (c *Client) Version() string {
	v, _ := c.Request("GET", "/", nil, nil)
	return conv.String(conv.Get(v, "version", "number"))
}

func (c *Client) Request(method, path string, q conv.Object, body any) (any, error) {
	return c.Send(method, path, q, body, nil, nil)
}

// Distinguish failures of the HTTP exchange from OpenSearch responses and
// local errors (signing, size limits, etc.). Only the former use fallback.
type exchangeError struct {
	cause    error
	received int
	expected int64
}

func (e *exchangeError) Unwrap() error { return e.cause }

func (e *exchangeError) timeout() bool {
	var network net.Error
	return errors.As(e.cause, &network) && network.Timeout()
}

func (e *exchangeError) disconnected() bool {
	return errors.Is(e.cause, io.EOF) || errors.Is(e.cause, syscall.ECONNRESET) || errors.Is(e.cause, syscall.EPIPE)
}

func (e *exchangeError) Error() string {
	switch {
	case e.timeout():
		return "ConnectionTimeout caused by - TimeoutError()"
	case e.disconnected():
		return "ConnectionError(Server disconnected) caused by: ServerDisconnectedError(Server disconnected)"
	case errors.Is(e.cause, io.ErrUnexpectedEOF) && e.expected > 0:
		msg := fmt.Sprintf("Response payload is not completed: <ContentLengthError: 400, message='Not enough data to satisfy content length header (received %d of %d bytes).'>", e.received, e.expected)
		return fmt.Sprintf("ConnectionError(%s) caused by: ClientPayloadError(%s)", msg, msg)
	}
	return e.cause.Error()
}

func (c *Client) Send(method, path string, q conv.Object, body any, headers conv.Object, raw *json.RawMessage) (any, error) {
	// Each OpenSearch transport attempt first uses the streaming connection.
	// Its fallback is disabled for guarded destinations and OAuth.
	once := func() (any, error) {
		result, err := c.attempt(method, path, q, body, headers, raw)
		var failure *exchangeError
		if errors.As(err, &failure) && failure.disconnected() && c.ctx.Err() == nil {
			// aiohttp retries one disconnect before headers for idempotent methods.
			switch method {
			case "GET", "HEAD", "OPTIONS", "TRACE", "PUT", "DELETE":
				return c.attempt(method, path, q, body, headers, raw)
			}
		}
		return result, err
	}
	for attempt := 0; ; attempt++ {
		result, err := once()
		var failure *exchangeError
		if errors.As(err, &failure) && c.ctx.Err() == nil {
			if c.http.CheckRedirect != nil {
				return nil, err
			}
			result, err = once()
		}
		if err == nil || attempt >= 3 || c.ctx.Err() != nil {
			return result, err
		}
		var status *ResponseError
		transient := errors.As(err, &status) && (status.Status == 502 || status.Status == 503 || status.Status == 504)
		if !transient && !(errors.As(err, &failure) && !failure.timeout()) {
			return nil, err
		}
	}
}

func (c *Client) attempt(method, path string, q conv.Object, body any, headers conv.Object, raw *json.RawMessage) (result any, err error) {
	start := time.Now()
	status, size := 0, 0
	defer func() {
		level, state := slog.LevelInfo, "success"
		if err != nil {
			level, state = slog.LevelError, "error"
		}
		slog.Log(c.ctx, level, "OpenSearch request", "event_type", "opensearch_request", "http_method", method, "endpoint", path, "status_code", status, "duration_ms", elapsed(start), "response_size", size, "status", state)
	}()
	slog.Debug("Making size-limited request", "method", method, "endpoint", path, "max_size", c.limit)
	target := c.base + path
	params := url.Values{}
	for k, v := range q {
		if v != nil {
			params.Set(k, conv.String(v))
		}
	}
	if len(params) > 0 {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + params.Encode()
	}
	data := ""
	if body != nil && method != "HEAD" {
		data = conv.Display(body)
	}
	req, err := http.NewRequestWithContext(c.ctx, method, target, strings.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "opensearch-mcp-server-go/0.12.0")
	for k, v := range headers {
		req.Header.Set(k, conv.String(v))
	}
	switch {
	case c.user != "":
		req.SetBasicAuth(c.user, c.password)
	case c.bearer != "":
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	case c.creds != nil:
		cred, err := c.creds.Retrieve(c.ctx)
		if err != nil {
			method, source := "aws_creds", "aos"
			if c.service == "aoss" {
				source = "aoss"
			}
			if c.role {
				method = "iam_auth"
			}
			slog.Error("Datasource connection failed", "event_type", "datasource_connection", "auth_method", method, "datasource_type", source, "status", "error", "opensearch_url", c.base, "error", err.Error())
			return nil, fmt.Errorf("Failed to authenticate with AWS credentials: %w", err)
		}
		hash := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
		req.Header.Set("X-Amz-Content-Sha256", hash)
		if err = v4.NewSigner().SignHTTP(c.ctx, cred, req, hash, c.service, c.region, time.Now()); err != nil {
			return nil, err
		}
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, &exchangeError{cause: err}
	}
	defer res.Body.Close()
	status = res.StatusCode
	if method == "HEAD" && (status == 404 || status/100 == 2) {
		return status != 404, nil
	}
	var r io.Reader = res.Body
	if c.limit > 0 {
		r = io.LimitReader(r, int64(c.limit)+1)
	}
	buf, err := io.ReadAll(r)
	size = len(buf)
	if err != nil {
		return nil, &exchangeError{cause: err, received: size, expected: res.ContentLength}
	}
	if c.limit > 0 && size > c.limit {
		return nil, fmt.Errorf("Response size exceeded limit of %d bytes. Stopped reading at %d bytes to prevent memory exhaustion. Consider increasing max_response_size or refining your query to return less data.", c.limit, c.limit/8192*8192)
	}
	if len(buf) > 0 {
		dec := json.NewDecoder(bytes.NewReader(buf))
		dec.UseNumber()
		if !json.Valid(buf) || dec.Decode(&result) != nil {
			result = string(buf)
		}
	}
	if status/100 != 2 {
		return nil, &ResponseError{Status: status, Detail: result, raw: string(buf)}
	}
	if raw != nil {
		*raw = buf
	}
	return result, nil
}

func elapsed(start time.Time) float64 { return float64(time.Since(start).Microseconds()/10) / 100 }

func pathPart(v string) string {
	return strings.NewReplacer("%2A", "*", "%2C", ",").Replace(url.PathEscape(v))
}

func Segment(v string) string {
	if v == "" {
		return ""
	}
	return "/" + pathPart(v)
}

func (c *Client) Endpoint() string   { return c.base }
func (c *Client) IsServerless() bool { return c.service == "aoss" }
