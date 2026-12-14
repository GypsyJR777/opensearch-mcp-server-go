// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"
)

const requests = 5

func (s suite) concurrent(t *testing.T) {
	if !s.aws() && !s.basic() {
		t.Skip("requires header credentials")
	}
	srv := s.start(t, env{"OPENSEARCH_HEADER_AUTH": "true"})
	headers := s.headers()
	session := srv.connect(t, headers)
	for range 2 {
		call(t, session, "ListIndexTool", nil, false)
	}
	single := func(ctx context.Context) error {
		_, err := invoke(ctx, session, "ListIndexTool", nil, false)
		return err
	}
	// Include MCP session setup and teardown in the multi-client measurement.
	multi := func(ctx context.Context) error {
		tr := &http.Transport{}
		defer tr.CloseIdleConnections()
		c, err := openSession(ctx, srv.transport(tr, headers))
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = invoke(ctx, c, "ListIndexTool", nil, false)
		return err
	}
	for _, mode := range []string{"single_client", "multi_client"} {
		t.Run(mode+"/concurrent_faster_than_sequential", func(t *testing.T) {
			worker := single
			if mode == "multi_client" {
				worker = multi
			}
			// Keep the 90% threshold and take the median to reduce scheduling noise.
			var ratios []float64
			for range 3 {
				sequential, seqErrors := batch(t, single, 1)
				parallel, parErrors := batch(t, worker, requests)
				if seqErrors+parErrors != 0 {
					t.Fatal("failed requests in timing comparison")
				}
				t.Logf("sequential=%s parallel=%s", sequential, parallel)
				ratios = append(ratios, float64(parallel)/float64(sequential))
			}
			slices.Sort(ratios)
			if ratios[1] >= 0.9 {
				t.Errorf("median parallel time %.1f%% of sequential, want <90%%", 100*ratios[1])
			}
		})
	}
	for _, limit := range []int{1, 2, 4} {
		t.Run(fmt.Sprintf("ramp/%d", limit), func(t *testing.T) {
			elapsed, failures := batch(t, multi, limit)
			rate := float64(failures) / requests
			t.Logf("%d requests in %s, error rate %.1f%%", requests, elapsed, 100*rate)
			if rate > 0.1 {
				t.Error("error rate exceeds 10%")
			}
		})
	}
}

func batch(t *testing.T, worker func(context.Context) error, limit int) (time.Duration, int) {
	slots := make(chan struct{}, limit)
	results := make(chan error, requests)
	start := time.Now()
	for range requests {
		go func() {
			slots <- struct{}{}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			err := worker(ctx)
			<-slots
			results <- err
		}()
	}
	failures := 0
	for range requests {
		if err := <-results; err != nil {
			failures++
			t.Log(err)
		}
	}
	return time.Since(start), failures
}
