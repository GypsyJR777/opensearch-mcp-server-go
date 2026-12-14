# OpenSearch MCP Server Go Developer Guide

- [Development setup](#development-setup)
- [Project structure](#project-structure)
- [Running the server](#running-the-server)
- [Development configuration](#development-configuration)
- [Managing dependencies](#managing-dependencies)
- [Adding custom tools](#adding-custom-tools)
- [Testing](#testing)

## Development setup

Install Git and Go 1.25 or later. Run the following commands to get the source and build the server.

```bash
git clone https://github.com/GypsyJR777/opensearch-mcp-server-go.git
cd opensearch-mcp-server-go
go mod download
go build -o opensearch-mcp-server-go .
./opensearch-mcp-server-go --help
```

Run the remaining commands from the module root. The executable includes the static tool catalog. Rebuild after changing Go code or the embedded [registry](internal/server/registry.json). The server reads YAML configuration at startup.

## Project structure

[main.go](main.go) handles process signals and exit status. It calls `server.Run` with the command-line arguments. All other Go packages are internal to this module.

| Package | Responsibility |
| --- | --- |
| [server](internal/server) | CLI options, logging, MCP transports, tool registration, validation, routing, core tools and CSV output |
| [opensearch](internal/opensearch) | Cluster selection, authentication, TLS, OAuth, request signing, HTTP requests, retries and response limits |
| [analytics](internal/analytics) | Time windows, data distributions, log patterns, trace clustering and metric changes |
| [memory](internal/memory) | Agentic memory, saved memories and AWS index creation |
| [relevance](internal/relevance) | Query sets, search configurations, experiments and judgments |
| [installer](internal/installer) | `install-hooks` and `memory install` |
| [conv](internal/conv) | JSON values, numeric conversion, formatting and environment parsing |

The server loads the registry and applies configuration before exposing tools to MCP clients. [openapi.go](internal/server/openapi.go) downloads the OpenSearch specifications for four generated tools. If GitHub is unreachable, check stderr for warnings about missing tools. Tests use a [local specification](internal/server/testdata/openapi.yml).

## Running the server

Set the connection variables for your cluster. The following example assumes a local development cluster listening on port 9200 with authentication disabled.

```bash
export OPENSEARCH_URL=http://127.0.0.1:9200
export OPENSEARCH_NO_AUTH=true
go run .
```

The default transport uses stdin and stdout for MCP messages. Logs go to stderr. For interactive testing, run the streaming server and check its health from a second terminal.

```bash
go run . --transport stream --host 127.0.0.1 --port 9900 --debug
```

```bash
curl -fsS http://127.0.0.1:9900/health
```

Connect an MCP client to `http://127.0.0.1:9900/mcp` for Streamable HTTP or `http://127.0.0.1:9900/sse` for SSE. The health endpoint checks the server process. Call a tool such as `ListIndexTool` to check the cluster connection.

For multiple clusters, copy [example_config.yml](example_config.yml) to a private location and replace the example values. Set `opensearch_cluster_name` on tool calls. See the [user guide](USER_GUIDE.md#multi-mode-cluster-configuration) for configuration details.

```bash
go run . --mode multi --config /path/to/clusters.yml --transport stream
```

For an AWS profile, see [Authentication](USER_GUIDE.md#authentication) and run `go run . --profile my-profile`.

## Development configuration

To test a checkout with Q Developer CLI or Claude Desktop, use the following `mcpServers` entry in the client configuration. Replace the checkout path and cluster URL with your own values. The client must be able to find `go` on its `PATH`.

```json
{
  "mcpServers": {
    "opensearch": {
      "command": "go",
      "args": ["-C", "/path/to/opensearch-mcp-server-go", "run", "."],
      "env": {
        "OPENSEARCH_URL": "http://127.0.0.1:9200",
        "OPENSEARCH_NO_AUTH": "true"
      }
    }
  }
}
```

Restart the client after editing its configuration. To test a built executable, set `command` to its absolute path and `args` to an empty array. See [Quick Start](USER_GUIDE.md#quick-start) for client-specific configuration paths.

## Managing dependencies

Use `go get module/path@version` to add or update a dependency. Run `go mod tidy` and review changes to [go.mod](go.mod) and [go.sum](go.sum) together. Use `go mod verify` to check the downloaded modules.

## Adding Custom Tools

Follow an existing tool in the same category from the registry through dispatch and a request test. `GetIndexInfoTool` illustrates a core request. `CreateQuerySetTool` illustrates a Search Relevance request.

1. Add the tool to the `tools` array in [registry.json](internal/server/registry.json). Set the key, display name, description, input schema, HTTP methods, operation label, annotations and supported versions. Tools that use cluster connections inherit fields from `base`.
2. Add the key to its category under `categories`. Include the key in `serverless` only if the endpoint supports OpenSearch Serverless. Review the write filter when setting HTTP methods.
3. Check how [registry.go](internal/server/registry.go) applies schema defaults and validates arguments. Add any cross-field checks to the appropriate domain package. Keep the public schema consistent with runtime validation.
4. Implement the operation in its package. Use the existing `opensearch.Client` from the dispatcher so the connection, authentication and response limits apply to the call.
5. Check the dispatch in [tools.go](internal/server/tools.go). Existing groups already route by category. Return the result text and an error to the dispatcher. Its deferred handler sets the MCP error flag and records the outcome.
6. Extend [calls.json](internal/server/testdata/calls.json) with expected request paths, body and output prefix. Update the tool count in `TestToolRequests` and add focused tests for failures, optional fields and version restrictions.
7. Update [README.md](README.md) and [USER_GUIDE.md](USER_GUIDE.md) with the public contract and configuration.

Use the existing source header in new Go files.

```go
// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0
```

## Testing

```bash
go fmt ./...
go vet ./...
go test ./...
go test -race -coverpkg=./... -coverprofile=coverage.out ./...
go tool cover -func=coverage.out
```

The tests use temporary directories, local HTTP servers and fixtures. They need permission to open loopback ports. No running cluster or AWS account is required for the Go test suite.

Run targeted checks while developing.

```bash
go test ./internal/server -run 'TestToolRequests|TestTransports|TestConcurrentClusterRouting'
go test ./internal/opensearch -run 'TestConnectionIsolation|TestTransportFallback'
go test ./internal/analytics
```

For an end-to-end check, build the binary, start it from another directory and use an MCP client to initialize a session, list tools and issue a read-only request against a development cluster. In multi mode, check `ListClustersTool` and repeat the request for each configured cluster. Keep credentials and local config files outside the repository.

See [CONTRIBUTING.md](CONTRIBUTING.md) for the contribution process.
