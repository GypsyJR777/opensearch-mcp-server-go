// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package relevance

import (
	"testing"

	"opensearch-mcp-server-go/internal/conv"
)

func TestInvalidExperiments(t *testing.T) {
	for _, kind := range []string{"PAIRWISE_COMPARISON", "POINTWISE_EVALUATION", "HYBRID_OPTIMIZER"} {
		if _, err := experiment(conv.Object{"experiment_type": kind, "search_configuration_ids": "[\"one\"]"}); err == nil {
			t.Error(kind)
		}
	}
}
