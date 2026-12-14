# Agents Guide

Read the implementation and tests for a similar tool before making changes. Keep the root entry point compatible with `go run .` and `go build .`.

## Key files

- [internal/server/registry.json](internal/server/registry.json) holds static tool definitions, input schemas, categories and the Serverless allowlist.
- [internal/server/registry.go](internal/server/registry.go) embeds the catalog, applies configuration, filters tools and validates calls.
- [internal/server/openapi.go](internal/server/openapi.go) generates the additional tools from the OpenSearch API specifications.
- [internal/server/tools.go](internal/server/tools.go) dispatches calls, formats MCP results and records failures.
- [internal/opensearch](internal/opensearch) resolves the cluster and credentials for each call and sends HTTP requests.
- [internal/analytics](internal/analytics), [internal/memory](internal/memory) and [internal/relevance](internal/relevance) implement their respective tool groups.
- [integration_tests](integration_tests) exercises the built binary against a development cluster. See [Integration tests](DEVELOPER_GUIDE.md#integration-tests) for the build tag and credentials.

## Contracts

- Return errors to `app.call`. Its deferred handler sets `IsError` and records the tool outcome. Returning an error as ordinary success text breaks monitoring.
- Use the request-scoped client supplied by the dispatcher. Preserve isolation between callers and clusters.
- Register static tools in the embedded catalog and assign a category. The default selection includes `core_tools`. Saved memory tools require `MEMORY_TOOLS_ENABLED=true`. `ListClustersTool` is specific to multi mode.
- Keep stdout reserved for MCP messages when using stdio.

## Adding tools

See [Adding Custom Tools](DEVELOPER_GUIDE.md#adding-custom-tools). The Search Relevance implementation demonstrates category-based dispatch. Update request fixtures and run `go test ./...` and `go vet ./...` after changes.
