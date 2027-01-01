// Command coolbot-mcp is an MCP server for a CoolBot Pro controller: read
// every sensor and fault value, and (unless read-only) change settings,
// through one session with the vendor cloud.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/datariot/coolbot-client/internal/client"
	"github.com/datariot/coolbot-client/internal/metrics"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const defaultHTTPAddr = ":8096"

func main() {
	// Logs go to stderr: over stdio, stdout is the MCP transport.
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("COOLBOT_MCP_LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		logger.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	// The credentials are read once, handed to the client, and taken out of
	// the environment. They are never logged or returned by a tool.
	email, password := os.Getenv("COOLBOT_EMAIL"), os.Getenv("COOLBOT_PASSWORD")
	_ = os.Unsetenv("COOLBOT_PASSWORD")
	if email == "" || password == "" {
		logger.Error("COOLBOT_EMAIL and COOLBOT_PASSWORD are required")
		os.Exit(1)
	}
	opts := []client.Option{
		client.WithLogger(logger),
		client.WithProfileRefresh(cfg.ProfileRefresh),
		client.WithStaleAfter(cfg.StaleAfter),
	}
	if server := os.Getenv("COOLBOT_SERVER"); server != "" {
		opts = append(opts, client.WithServer(server))
	}
	cb := client.New(email, password, opts...)
	password = ""

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a := newApp(cb, cfg, logger)
	if err := a.audit.check(); err != nil {
		logger.Error("refusing to start", "error", err)
		os.Exit(1)
	}

	// Optionally publish to MQTT too, so that this process can stand in for
	// coolbot-exporter and the account has a single session with the cloud.
	var exp *metrics.Exporter
	if os.Getenv("COOLBOT_MCP_PUBLISH_MQTT") == "true" {
		broker := os.Getenv("MQTT_BROKER")
		if broker == "" {
			broker = "tcp://minis.local:1883"
		}
		clientID := os.Getenv("MQTT_CLIENT_ID")
		if clientID == "" {
			clientID = "coolbot-mcp"
		}
		publisher, err := metrics.NewPublisher(metrics.Config{
			Broker:   broker,
			ClientID: clientID,
			Username: os.Getenv("MQTT_USERNAME"),
			Password: os.Getenv("MQTT_PASSWORD"),
			Prefix:   os.Getenv("MQTT_PREFIX"),
		}, logger)
		if err != nil {
			logger.Error("failed to connect to MQTT", "error", err)
			os.Exit(1)
		}
		defer publisher.Close()
		exp = metrics.NewExporter(cb, publisher, logger)
		cb.OnUpdate(exp.OnUpdate)
		cb.OnStatusChange(exp.OnStatusChange)
		interval := 15 * time.Second
		if v := os.Getenv("COOLBOT_MCP_PUBLISH_INTERVAL"); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d < time.Second {
				logger.Error("refusing to start", "error", "COOLBOT_MCP_PUBLISH_INTERVAL is not a duration of 1s or more")
				os.Exit(1)
			}
			interval = d
		}
		go func() {
			t := time.NewTicker(interval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					exp.PublishAll()
				}
			}
		}()
		logger.Info("publishing to MQTT", "broker", broker, "interval", interval)
	}

	// One session for the life of the process, reconnecting as needed. The
	// tools answer from its state; a failed login is reported by them, not
	// by refusing to start.
	go cb.Run(ctx, func() {
		for _, dev := range cb.GetDevices() {
			logger.Info("device", "id", dev.ID, "name", dev.Name, "cloud_status", dev.CloudStatus, "online", dev.Online())
		}
		if exp != nil {
			exp.PublishAll()
		}
	})
	defer cb.Close()

	server := newServer(a)
	logger.Info("coolbot-mcp starting", "read_only", cfg.ReadOnly, "disable_enabled", cfg.AllowDisable && !cfg.ReadOnly,
		"set_point_range", []float64{cfg.SetPointMin, cfg.SetPointMax}, "confirm_timeout", cfg.ConfirmTimeout,
		"audit_file", cfg.AuditFile)

	if os.Getenv("MCP_HTTP_MODE") == "true" {
		addr := os.Getenv("MCP_HTTP_ADDR")
		if addr == "" {
			addr = defaultHTTPAddr
		}
		handler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return server }, nil)
		srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: 10 * time.Second}
		go func() {
			<-ctx.Done()
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			srv.Shutdown(shutdown)
		}()
		logger.Info("serving MCP over streamable HTTP", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("HTTP server error", "error", err)
			os.Exit(1)
		}
		return
	}

	logger.Info("serving MCP over stdio")
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
		logger.Error("server error", "error", err)
		os.Exit(1)
	}
}
