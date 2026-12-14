// Copyright OpenSearch Contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v3"
)

func parseOptions(args []string) (options, error) {
	o := options{overrides: object{}}
	f := flag.NewFlagSet("opensearch-mcp-server-go", flag.ContinueOnError)
	f.StringVar(&o.transport, "transport", "stdio", "Transport type (stdio or stream)")
	f.StringVar(&o.host, "host", "127.0.0.1", "Host to bind to (streaming only)")
	f.IntVar(&o.port, "port", 9900, "Port to listen on (streaming only)")
	f.StringVar(&o.mode, "mode", cmp.Or(env("OPENSEARCH_MODE"), "single"), "Server mode (single or multi)")
	f.StringVar(&o.profile, "profile", "", "AWS profile")
	f.StringVar(&o.file, "config", "", "Path to a YAML configuration file")
	f.BoolVar(&o.debug, "debug", false, "Enable debug logging")
	f.StringVar(&o.logFormat, "log-format", "text", "Log output format (text or json)")
	var standard []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, value, ok := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if !strings.HasPrefix(arg, "--") || f.Lookup(key) != nil || key == "help" {
			standard = append(standard, arg)
			continue
		}
		if !ok {
			i++
			if i >= len(args) {
				return o, fmt.Errorf("argument --%s: expected one argument", key)
			}
			value = args[i]
		}
		parts := strings.Split(strings.ReplaceAll(key, "-", "_"), ".")
		if len(parts) < 3 || parts[0] != "tool" || !slices.Contains([]string{"display_name", "description", "max_size_limit", "args"}, parts[2]) {
			continue
		}
		m := o.overrides
		for _, part := range parts[1 : len(parts)-1] {
			if obj(m[part]) == nil {
				m[part] = object{}
			}
			m = obj(m[part])
		}
		var v any
		if yaml.Unmarshal([]byte(value), &v) != nil || value == "" {
			v = value
		}
		m[parts[len(parts)-1]] = v
	}
	if err := f.Parse(standard); err != nil {
		return o, err
	}
	if o.mode != "single" && o.mode != "multi" {
		return o, fmt.Errorf("invalid OPENSEARCH_MODE '%s' (choose from 'single', 'multi')", o.mode)
	}
	if o.transport != "stdio" && o.transport != "stream" {
		return o, fmt.Errorf("invalid transport %q", o.transport)
	}
	if o.logFormat != "text" && o.logFormat != "json" {
		return o, fmt.Errorf("invalid log format %q", o.logFormat)
	}
	return o, nil
}

func configureLogging(o options) {
	opts := &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		switch a.Key {
		case slog.TimeKey:
			a.Key = "timestamp"
		case slog.MessageKey:
			a.Key = "message"
		}
		return a
	}}
	if o.debug {
		opts.Level = slog.LevelDebug
	}
	var h slog.Handler = slog.NewTextHandler(os.Stderr, opts)
	if o.logFormat == "json" {
		h = slog.NewJSONHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(h).With("logger", "mcp_server_opensearch"))
}

func monitor(ctx context.Context) {
	seconds := cmp.Or(integer(env("OPENSEARCH_MEMORY_MONITOR_INTERVAL")), 60)
	ticker := time.NewTicker(time.Duration(max(seconds, 1)) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rss := -1.0
			if data, err := os.ReadFile("/proc/self/statm"); err == nil {
				if f := strings.Fields(string(data)); len(f) > 1 {
					rss = number(f[1]) * float64(os.Getpagesize()) / (1024 * 1024)
				}
			}
			slog.Info("Memory snapshot", "event_type", "memory_snapshot", "memory_rss_mb", rss, "pid", os.Getpid())
		}
	}
}

func (s *app) server(headers http.Header) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "opensearch-mcp-server", Version: "0.12.0"}, &mcp.ServerOptions{Instructions: s.instructions, Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}})
	// Keep registry order and report disabled tools as MCP tool errors.
	srv.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			switch method {
			case "tools/list":
				return &mcp.ListToolsResult{Tools: s.advertised}, nil
			case "tools/call":
				p := req.GetParams().(*mcp.CallToolParamsRaw)
				h := headers
				if x := req.GetExtra(); x != nil && x.Header != nil {
					h = x.Header
				}
				return s.call(ctx, p.Name, p.Arguments, h), nil
			}
			return next(ctx, method, req)
		}
	})
	return srv
}

func (s *app) handler() http.Handler {
	mux := http.NewServeMux()
	srv := s.server(nil)
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, MaxRequestBodyBytes: -1})
	mux.Handle("/mcp", stream)
	mux.Handle("/mcp/", stream)
	sse := mcp.NewSSEHandler(func(r *http.Request) *mcp.Server { return s.server(r.Header.Clone()) }, &mcp.SSEOptions{MaxRequestBodyBytes: -1})
	mux.HandleFunc("GET /sse", func(w http.ResponseWriter, r *http.Request) { r.URL.Path = "/messages/"; sse.ServeHTTP(w, r) })
	mux.Handle("POST /messages/", sse)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "OK") })
	if s.oauth != nil {
		return s.oauth.protect(mux)
	}
	return mux
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 && args[0] == "install-hooks" {
		return installHooks(args[1:])
	}
	if len(args) > 1 && args[0] == "memory" && args[1] == "install" {
		return installMemory(args[2:])
	}
	o, err := parseOptions(args)
	if err != nil {
		return err
	}
	configureLogging(o)
	slog.Debug("Starting MCP server", "mode", o.mode, "transport", o.transport)
	s, err := loadApp(o)
	if err != nil {
		return err
	}
	if o.transport == "stream" {
		s.oauth, err = loadOAuth(o.mode)
		if err != nil {
			return err
		}
	}
	s.generate(ctx)
	if err = s.register(ctx); err != nil {
		return err
	}
	go monitor(ctx)
	if o.transport == "stdio" {
		return s.server(nil).Run(ctx, &mcp.StdioTransport{})
	}
	server := &http.Server{Addr: net.JoinHostPort(o.host, strconv.Itoa(o.port)), Handler: s.handler()}
	stopped := make(chan struct{})
	go func() {
		<-ctx.Done()
		stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		server.Shutdown(stop)
		close(stopped)
	}()
	slog.Info("Starting MCP server", "address", server.Addr)
	if err = server.ListenAndServe(); errors.Is(err, http.ErrServerClosed) {
		<-stopped
		return nil
	}
	return err
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
