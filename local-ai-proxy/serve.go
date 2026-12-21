package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"time"
)

func main() {
	args, configPath, ok := parseArgs(os.Args[1:])
	if !ok {
		return
	}

	cfg, logger, metrics := mustServeConfig(configPath, args)
	chained, cleanup, err := buildServeStack(cfg, logger, metrics)
	if err != nil {
		log.Fatal(err)
	}
	defer cleanup()

	servers := buildServers(cfg, chained, metrics, logger)
	runServers(servers, logger)
	logger.Info("stopped")
}

// buildServeStack wires the router, health checker, handler, and outer
// middleware. The returned cleanup closes resources that may be created
// before an error occurs.
func buildServeStack(cfg Config, logger *slog.Logger, metrics *Metrics) (http.Handler, func(), error) {
	router, source, health, userConcurrency, cleanup, err := newServeResources(cfg, logger, metrics)
	if err != nil {
		return nil, nil, err
	}

	chained, err := wireServeHandler(cfg, logger, router, source, health, metrics, userConcurrency)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return chained, cleanup, nil
}

// newServeResources builds the routing source and health checker. The
// returned cleanup closes resources that may already be running.
func newServeResources(cfg Config, logger *slog.Logger, metrics *Metrics) (Router, Source, *HealthChecker, *UserConcurrencyTable, func(), error) {
	router, source, err := buildRouter(cfg, logger)
	if err != nil {
		return nil, nil, nil, nil, nil, err
	}
	health := startHealthChecker(cfg, source, metrics, logger)
	es, etcdBacked := source.(*EtcdSource)
	var overrides *UserConcurrencyTable
	if len(cfg.UserConcurrency) > 0 || (etcdBacked && cfg.Etcd != nil) {
		overrides = NewUserConcurrencyTable(cfg.UserConcurrency)
	}
	var tracker *EtcdUserConcurrency
	cleanup := func() {
		if tracker != nil {
			_ = tracker.Close()
		}
		if source != nil {
			source.Close()
		}
		if health != nil {
			health.Close()
		}
	}
	if etcdBacked && cfg.Etcd != nil {
		prefix := userConcurrencyPrefixFor(cfg.Etcd)
		tracker = NewEtcdUserConcurrency(es.Client(), prefix, overrides, logger)
		startCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := tracker.Start(startCtx)
		cancel()
		if err != nil {
			cleanup()
			return nil, nil, nil, nil, nil, fmt.Errorf("user concurrency overrides: %w", err)
		}
		logger.Info("user concurrency overrides tracker enabled", "prefix", prefix)
	}
	return router, source, health, overrides, cleanup, nil
}

// wireServeHandler attaches health, metrics, ACLs, and load state, then
// applies the outer middleware chain.
func wireServeHandler(cfg Config, logger *slog.Logger, router Router, source Source, health *HealthChecker, metrics *Metrics, userConcurrency *UserConcurrencyTable) (http.Handler, error) {
	loadCounter := NewLoadCounter()
	configureRouter(router, health, loadCounter)

	h := NewHandler(router)
	configureHandler(h, cfg, router, source, health, metrics, loadCounter, userConcurrency)
	if h.Concurrency == nil {
		logger.Info("per-user concurrency limit disabled")
	} else {
		logger.Info("per-user concurrency limit enabled",
			"max_concurrent_per_user_model", h.Concurrency.Limit(),
			"max_queued_per_user_model", h.Concurrency.MaxQueued(),
			"user_overrides", h.Concurrency.OverrideCount())
	}

	chained := LoggingMiddleware(logger, h)
	return TrustedHeadersMiddleware(cfg.TrustedProxies, chained)
}
