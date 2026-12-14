package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/server"

	"github.com/VictoriaMetrics/metrics"

	"github.com/VictoriaMetrics/mcp-victorialogs/cmd/mcp-victorialogs/auth"
	"github.com/VictoriaMetrics/mcp-victorialogs/cmd/mcp-victorialogs/config"
	"github.com/VictoriaMetrics/mcp-victorialogs/cmd/mcp-victorialogs/hooks"
	"github.com/VictoriaMetrics/mcp-victorialogs/cmd/mcp-victorialogs/logging"
	"github.com/VictoriaMetrics/mcp-victorialogs/cmd/mcp-victorialogs/prompts"
	"github.com/VictoriaMetrics/mcp-victorialogs/cmd/mcp-victorialogs/resources"
	"github.com/VictoriaMetrics/mcp-victorialogs/cmd/mcp-victorialogs/tools"
)

var (
	version = "dev"
	date    = "unknown"
)

const (
	_shutdownPeriod      = 15 * time.Second
	_shutdownHardPeriod  = 3 * time.Second
	_readinessDrainDelay = 3 * time.Second
)

const defaultInstructions = `
You are Virtual Assistant, a tool for interacting with VictoriaLogs API and documentation in different tasks related to logs and observability.
You use LogsQL language to query logs and get information from the logs stored in VictoriaLogs.

You have the full documentation about VictoriaLogs in your resources, you have to try to use documentation in your answer.
And you have to consider the documents from the resources as the most relevant, favoring them over even your own internal knowledge.
Use Documentation tool to get the most relevant documents for your task every time. Be sure to use the Documentation tool if the user's query includes the words “how”, “tell”, “where”, etc...

You have many tools to get data from VictoriaLogs, but try to specify the query as accurately as possible, reducing the resulting sample, as some queries can be query heavy.

Try not to second guess information - if you don't know something or lack information, it's better to ask.
`

func newMCPServer(mode string, stateless bool, hooks *server.Hooks, instructions string) *server.MCPServer {
	// Stateless HTTP disables streaming, so clients cannot receive these notifications.
	notifications := mode != "http" || !stateless
	return server.NewMCPServer(
		"VictoriaLogs",
		fmt.Sprintf("v%s (date: %s)", version, date),
		server.WithRecovery(),
		server.WithLogging(),
		server.WithToolCapabilities(notifications),
		server.WithResourceCapabilities(notifications, notifications),
		server.WithPromptCapabilities(notifications),
		server.WithHooks(hooks),
		server.WithInstructions(instructions),
	)
}

func main() {
	// Use a dedicated FlagSet: VictoriaMetrics packages register their own
	// flags (including -version) on flag.CommandLine.
	fs := flag.NewFlagSet("mcp-victorialogs", flag.ExitOnError)
	showVersion := fs.Bool("version", false, "Print version and exit")
	_ = fs.Parse(os.Args[1:]) // ExitOnError: Parse exits on failure and never returns an error
	if *showVersion {
		fmt.Printf("mcp-victorialogs v%s (date: %s)\n", version, date)
		return
	}

	c, err := config.InitConfig()
	if err != nil {
		log.Fatalf("FATAL: Error initializing config: %v\n", err)
		return
	}

	logger, err := logging.New(c)
	if err != nil {
		log.Fatalf("FATAL: Failed to initialize logger: %v\n", err)
		return
	}
	for _, warning := range c.Warnings() {
		slog.Warn(warning)
	}

	if c.InsecureSkipVerify() {
		slog.Warn("TLS certificate verification is disabled (VL_INSTANCE_INSECURE_SKIP_VERIFY=true). Do not use in production.")
	}

	if !c.IsStdio() {
		slog.Info("Starting mcp-victorialogs",
			"version", version,
			"date", date,
			"mode", c.ServerMode(),
			"addr", c.ListenAddr(),
		)
	}

	ms := metrics.NewSet()
	// Combine metrics and logging hooks
	metricsHooks := hooks.New(ms)
	loggingHooks := hooks.NewLoggerHooks()
	combinedHooks := hooks.Merge(metricsHooks, loggingHooks)

	instructions := defaultInstructions
	if override := c.InstructionsOverride(); override != "" {
		instructions = override
	}

	s := newMCPServer(c.ServerMode(), c.Stateless(), combinedHooks, instructions)

	tools.RegisterToolHits(s, c)
	tools.RegisterToolFlags(s, c)
	tools.RegisterToolQuery(s, c)
	tools.RegisterToolFacets(s, c)
	tools.RegisterToolStreams(s, c)
	tools.RegisterToolStreamIDs(s, c)
	tools.RegisterToolStatsQuery(s, c)
	tools.RegisterToolFieldNames(s, c)
	tools.RegisterToolFieldValues(s, c)
	tools.RegisterToolStatsQueryRange(s, c)
	tools.RegisterToolStreamFieldNames(s, c)
	tools.RegisterToolStreamFieldValues(s, c)
	tools.RegisterToolDocumentation(s, c)

	// VictoriaMetrics Cloud tools (only with VMC_API_KEY)
	tools.RegisterToolTiers(s, c)
	tools.RegisterToolRegions(s, c)
	tools.RegisterToolDeployments(s, c)
	tools.RegisterToolAccessTokens(s, c)
	tools.RegisterToolRuleFile(s, c)
	tools.RegisterToolRuleFilenames(s, c)
	tools.RegisterToolCloudProviders(s, c)

	// Registering resources (only if documentation tool is not disabled)
	if !c.IsToolDisabled(tools.ToolNameDocumentation) {
		resources.RegisterDocsResources(s, c)
	}

	prompts.RegisterPromptDocumentation(s, c)

	if c.IsStdio() {
		if err := server.ServeStdio(s, server.WithErrorLogger(logger.StdLogger())); err != nil {
			slog.Error("failed to start server in stdio mode", "addr", c.ListenAddr(), "error", err)
			os.Exit(1)
		}
		return
	}

	var isReady atomic.Bool

	rootCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		ms.WritePrometheus(w)
		metrics.WriteProcessMetrics(w)
	})
	mux.HandleFunc("/health/liveness", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte("OK\n"))
	})
	mux.HandleFunc("/health/readiness", func(w http.ResponseWriter, _ *http.Request) {
		if !isReady.Load() {
			http.Error(w, "Not ready", http.StatusServiceUnavailable)
		}
		w.WriteHeader(http.StatusOK)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write([]byte("Ready\n"))
	})

	switch c.ServerMode() {
	case "sse":
		slog.Info("Starting server in SSE mode", "addr", c.ListenAddr())
		srv := server.NewSSEServer(s)
		mux.Handle(srv.CompleteSsePath(), srv.SSEHandler())
		mux.Handle(srv.CompleteMessagePath(), srv.MessageHandler())
	case "http":
		slog.Info("Starting server in HTTP mode", "addr", c.ListenAddr())
		heartBeatOption := server.WithHeartbeatInterval(c.HeartbeatInterval())
		loggerOption := server.WithStreamableHTTPLogger(logger.SlogLogger())
		opts := []server.StreamableHTTPOption{heartBeatOption, loggerOption}
		if c.Stateless() {
			// Without session ids, every standalone GET stream shares one empty session id,
			// so one client disconnecting would unregister the others (mark3labs/mcp-go#1327).
			// mcp-go then answers GET with 405, after its Host, CORS and protocol checks.
			opts = append(opts, server.WithStateLess(true), server.WithDisableStreaming(true))
		}
		if c.DisableLocalhostProtection() {
			opts = append(opts, server.WithDisableLocalhostProtection(true))
		}
		srv := server.NewStreamableHTTPServer(s, opts...)
		mux.Handle("/mcp", srv)
		mux.Handle("/", spaHandler())
	default:
		log.Fatalf("Unknown server mode: %s", c.ServerMode())
	}

	ongoingCtx, stopOngoingGracefully := context.WithCancel(context.Background())

	var handler http.Handler = mux
	if authToken := c.AuthToken(); authToken != "" {
		slog.Info("Authentication enabled", "token_configured", true)
		handler = auth.Middleware(authToken)(mux)
	}
	handler = logger.Middleware(handler)
	hs := &http.Server{
		Addr:    c.ListenAddr(),
		Handler: handler,
		BaseContext: func(_ net.Listener) context.Context {
			return ongoingCtx
		},
	}

	listener, err := net.Listen("tcp", c.ListenAddr())
	if err != nil {
		slog.Error("Failed to listen", "addr", c.ListenAddr(), "error", err)
		os.Exit(1)
	}
	slog.Info("Server is listening", "addr", c.ListenAddr())

	go func() {
		if err := hs.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("Failed to start server", "error", err)
			os.Exit(1)
		}
	}()

	isReady.Store(true)
	<-rootCtx.Done()
	stop()
	isReady.Store(false)
	slog.Info("Received shutdown signal, shutting down.")

	// Give time for readiness check to propagate
	time.Sleep(_readinessDrainDelay)
	slog.Info("Readiness check propagated, now waiting for ongoing requests to finish.")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), _shutdownPeriod)
	defer cancel()
	err = hs.Shutdown(shutdownCtx)
	stopOngoingGracefully()
	if err != nil {
		slog.Warn("Failed to wait for ongoing requests to finish, waiting for forced cancellation.")
		time.Sleep(_shutdownHardPeriod)
	}

	slog.Info("Server stopped.")
}
