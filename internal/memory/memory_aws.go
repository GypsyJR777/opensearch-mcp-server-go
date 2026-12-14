// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"

	"opensearch-mcp-server-go/internal/conv"
	"opensearch-mcp-server-go/internal/opensearch"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsos "github.com/aws/aws-sdk-go-v2/service/opensearch"
	osdoc "github.com/aws/aws-sdk-go-v2/service/opensearch/document"
	aoss "github.com/aws/aws-sdk-go-v2/service/opensearchserverless"
	"github.com/aws/aws-sdk-go-v2/service/opensearchserverless/document"
	"github.com/aws/aws-sdk-go-v2/service/opensearchserverless/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

func memorySchema() conv.Object {
	p := conv.Object{"memory_text": conv.Object{"type": "text", "semantic_enrichment": conv.Object{"status": "ENABLED", "language_options": "english"}}}
	for _, k := range []string{"user_id", "agent_id", "session_id", "tags"} {
		p[k] = conv.Object{"type": "keyword"}
	}
	for _, k := range []string{"created_at", "updated_at"} {
		p[k] = conv.Object{"type": "date"}
	}
	return conv.Object{"mappings": conv.Object{"properties": p}}
}

func createMemoryIndex(ctx context.Context, c *opensearch.Client, profile string, a conv.Object, index string) error {
	u, _ := url.Parse(c.Endpoint())
	host := u.Hostname()
	prefix, _, _ := strings.Cut(host, ".")
	cfg, err := opensearch.AWSConfig(ctx, cmp.Or(conv.String(a["aws_profile"]), profile, conv.Env("AWS_PROFILE")), cmp.Or(conv.String(a["aws_region"]), conv.Env("AWS_REGION")))
	if err != nil {
		return err
	}
	cfg.Region = cmp.Or(cfg.Region, "us-east-1")
	if strings.HasSuffix(host, ".aoss.amazonaws.com") || c.IsServerless() {
		id := conv.Env("AWS_OPENSEARCH_COLLECTION_ID")
		if id == "" && strings.HasSuffix(host, ".aoss.amazonaws.com") {
			id = prefix
		}
		if id == "" {
			return errors.New("Cannot determine AOSS collection ID from OPENSEARCH_URL. Set AWS_OPENSEARCH_COLLECTION_ID environment variable.")
		}
		api := aoss.NewFromConfig(cfg)
		if err := ensurePolicy(ctx, cfg, api, id, index); err != nil {
			return err
		}
		_, err = api.CreateIndex(ctx, &aoss.CreateIndexInput{Id: &id, IndexName: &index, IndexSchema: document.NewLazyDocument(memorySchema())})
	} else {
		domain := conv.Env("AWS_OPENSEARCH_DOMAIN_NAME")
		if domain == "" && strings.HasSuffix(host, ".es.amazonaws.com") {
			domain = strings.TrimPrefix(prefix, "search-")
			if i := strings.LastIndex(domain, "-"); i >= 0 && len(domain)-i > 10 {
				domain = domain[:i]
			}
		}
		if domain == "" {
			return errors.New("Cannot determine OpenSearch domain name from OPENSEARCH_URL. Set AWS_OPENSEARCH_DOMAIN_NAME environment variable.")
		}
		_, err = awsos.NewFromConfig(cfg).CreateIndex(ctx, &awsos.CreateIndexInput{DomainName: &domain, IndexName: &index, IndexSchema: osdoc.NewLazyDocument(conv.JSON(memorySchema()))})
	}
	if err != nil && (strings.Contains(err.Error(), "ConflictException") || strings.Contains(err.Error(), "ResourceAlreadyExistsException") || strings.Contains(strings.ToLower(err.Error()), "already exists")) {
		return nil
	}
	return err
}

func ensurePolicy(ctx context.Context, cfg aws.Config, api *aoss.Client, id, index string) error {
	identity, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return err
	}
	principal := aws.ToString(identity.Arn)
	if strings.Contains(principal, ":assumed-role/") {
		principal = "arn:aws:iam::" + aws.ToString(identity.Account) + ":role/" + strings.Split(principal, "/")[1]
	}
	collections, err := api.BatchGetCollection(ctx, &aoss.BatchGetCollectionInput{Ids: []string{id}})
	if err != nil {
		return err
	}
	if len(collections.CollectionDetails) == 0 {
		return fmt.Errorf("AOSS collection %s not found", id)
	}
	collection := aws.ToString(collections.CollectionDetails[0].Name)
	name := "mcp-memory-access"
	policy, err := api.GetAccessPolicy(ctx, &aoss.GetAccessPolicyInput{Name: &name, Type: "data"})
	if err == nil {
		detail := policy.AccessPolicyDetail
		var rules []conv.Object
		if err := detail.Policy.UnmarshalSmithyDocument(&rules); err != nil {
			return err
		}
		for _, rule := range rules {
			principals := conv.Names(rule["Principal"])
			if slices.Contains(principals, principal) {
				return nil
			}
			rule["Principal"] = append(principals, principal)
		}
		_, err = api.UpdateAccessPolicy(ctx, &aoss.UpdateAccessPolicyInput{Name: &name, Type: "data", PolicyVersion: detail.PolicyVersion, Policy: aws.String(conv.JSON(rules))})
	} else {
		var missing *types.ResourceNotFoundException
		if errors.As(err, &missing) {
			rules := []conv.Object{
				{"Resource": []string{"collection/" + collection}, "Permission": []string{"aoss:CreateCollectionItems", "aoss:DescribeCollectionItems"}, "ResourceType": "collection"},
				{"Resource": []string{"index/" + collection + "/" + index}, "Permission": []string{"aoss:CreateIndex", "aoss:ReadDocument", "aoss:WriteDocument", "aoss:UpdateIndex", "aoss:DescribeIndex", "aoss:DeleteDocument"}, "ResourceType": "index"},
			}
			doc := []conv.Object{{"Rules": rules, "Principal": []string{principal}, "Description": "Auto-created by OpenSearch MCP server for agentic memory index"}}
			_, err = api.CreateAccessPolicy(ctx, &aoss.CreateAccessPolicyInput{Name: &name, Type: "data", Policy: aws.String(conv.JSON(doc)), Description: aws.String("Data access policy for MCP agentic memory tools")})
		}
	}
	if err != nil {
		slog.Warn("Error configuring AOSS data access policy", "error", err)
	}
	return nil
}
