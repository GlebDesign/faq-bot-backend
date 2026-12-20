package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"faqbot/backend/internal/aiclient"
	"faqbot/backend/internal/aigeneration"
	"faqbot/backend/internal/amqppub"
	"faqbot/backend/internal/authprovider"
	"faqbot/backend/internal/config"
	"faqbot/backend/internal/db"
	"faqbot/backend/internal/handlers"
	"faqbot/backend/internal/models"
	"faqbot/backend/internal/outbox"
	"faqbot/backend/internal/repository"
	"faqbot/backend/internal/resultconsumer"
	"faqbot/backend/internal/service"
	"faqbot/backend/internal/storage/postgres"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(logger); err != nil {
		logger.Error("API stopped", "error", err)
		os.Exit(1)
	}
}

func loadAIClientTLS(dir, serverName string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key"))
	if err != nil {
		return nil, errors.New("cannot load AI client credentials")
	}
	ca, err := os.ReadFile(filepath.Join(dir, "server-ca.crt"))
	if err != nil {
		return nil, errors.New("cannot load AI server CA")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid AI server CA")
	}
	return &tls.Config{ServerName: serverName, RootCAs: roots, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

func run(logger *slog.Logger) (err error) {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.AIWorkerListenAddr != "" && cfg.DocumentStorage != "postgres" {
		return errors.New("AI worker interface requires DOCUMENT_STORAGE=postgres")
	}
	if cfg.DocumentStorage == "postgres" && (cfg.DatabaseURL == "" || cfg.AMQPURL == "") {
		return errors.New("DOCUMENT_STORAGE=postgres requires DATABASE_URL and AMQP_URL")
	}
	var aiRPC *aiclient.Client
	var aiGenerator *aigeneration.Generator
	if cfg.AIAddress != "" {
		tlsConfig, err := loadAIClientTLS(cfg.AITLSDir, cfg.AIServerName)
		if err != nil {
			return err
		}
		aiRPC, err = aiclient.New(cfg.AIAddress, tlsConfig, cfg.AITimeout)
		if err != nil {
			return err
		}
		aiGenerator, err = aigeneration.New(aiRPC)
		if err != nil {
			_ = aiRPC.Close()
			return err
		}
		defer func() { err = errors.Join(err, aiRPC.Close()) }()
	}
	if !cfg.AuthEnabled && cfg.Environment != "development" {
		return errors.New("authentication configuration is required outside development")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var pool *sql.DB
	if cfg.DatabaseURL != "" {
		pool, err = db.Open(ctx, cfg.DatabaseURL)
		if err != nil {
			return err
		}
		defer func() {
			if closeErr := pool.Close(); closeErr != nil {
				err = errors.Join(err, db.WrapError("close API database", closeErr))
			}
		}()
	}
	if cfg.AMQPURL != "" {
		if pool == nil {
			return errors.New("AMQP relay requires database configuration")
		}
		pub, err := amqppub.New(amqppub.Options{URL: cfg.AMQPURL, Timeout: 5 * time.Second})
		if err != nil {
			return err
		}
		results := service.NewResults(pool, repository.NewDocumentUploads(pool), service.NewAudit(repository.NewAudit()))
		consumerCtx, stopConsumer := context.WithCancel(ctx)
		consumerDone := make(chan struct{})
		go func() {
			defer close(consumerDone)
			resultconsumer.New(cfg.AMQPURL, cfg.AMQPResultsExchangeType, cfg.AMQPDocumentJobsDLQ, results, logger).Run(consumerCtx)
		}()
		defer func() {
			stopConsumer()
			<-consumerDone
		}()
		relayCtx, stopRelay := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			outbox.New(pool, pub, logger).Run(relayCtx)
		}()
		defer func() {
			stopRelay()
			<-done
			pub.Close()
		}()
	}
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer func() { _ = listener.Close() }()
	health := &handlers.Health{}
	if pool != nil {
		health.Check = pool.PingContext
	}
	var auth *handlers.AuthHandler
	var agents *handlers.AgentHandler
	var documents *handlers.DocumentHandler
	var widgetConfigs *handlers.WidgetConfigHandler
	var widgetSessions *handlers.WidgetSessionHandler
	var widgetChat *handlers.WidgetChatHandler
	var chat *handlers.ChatHandler
	var packages *handlers.PackageHandler
	var support *handlers.SupportHandler
	var visitorContacts *handlers.VisitorContactHandler
	var auditEvents *handlers.AuditHandler
	if cfg.AuthEnabled {
		authStore := repository.NewAuthWithTrial(pool, cfg.TrialRequests, cfg.TrialDays)
		authService := service.New(authStore, authprovider.NewSupabase(cfg.SupabaseURL, cfg.SupabaseKey))
		auth = handlers.NewAuthHandler(authService, cfg.AuthOrigin, cfg.AuthAllowInsecureHTTP)
		agentStore := repository.NewAgents(pool)
		audit := service.NewAudit(repository.NewAudit())
		var originals service.DocumentStorage
		if cfg.DocumentStorage == "postgres" {
			originals = postgres.NewOriginals(pool)
		}
		documents = handlers.NewDocumentHandler(authService, service.NewDocuments(pool, repository.NewDocumentUploads(pool), originals, agentStore, audit, cfg.AgentCursorKey), cfg.AuthOrigin)
		auditEvents = handlers.NewAuditHandler(authService, service.NewAuditRead(pool, repository.NewAuditReader(pool), audit, cfg.AgentCursorKey), cfg.AuthOrigin)
		widgetConfigs = handlers.NewWidgetConfigHandler(authService, service.NewWidgetConfigs(pool, repository.NewWidgetConfigs(pool), agentStore, audit), cfg.AuthOrigin)
		quota := repository.NewQuota(pool)
		agents = handlers.NewAgentHandler(authService, service.NewAgents(pool, agentStore, audit, agentStore, cfg.AgentCursorKey), cfg.AuthOrigin)
		chatRuntime := []service.ChatRuntime(nil)
		if aiGenerator != nil {
			chatRuntime = append(chatRuntime, service.ChatRuntime{
				Generation: service.NewGeneration(quota), Timeout: cfg.AITimeout,
				Generate: aiGenerator.Generate,
			})
		}
		chatService := service.NewChat(pool, repository.NewChat(pool), cfg.AgentCursorKey, chatRuntime...)
		chat = handlers.NewChatHandler(authService, chatService, cfg.AuthOrigin)
		packages = handlers.NewPackageHandler(authService, service.NewPackages(pool, repository.NewPackages(pool), quota, audit, cfg.AgentCursorKey), cfg.AuthOrigin)
		support = handlers.NewSupportHandler(authService, service.NewSupport(pool, repository.NewSupport(pool), audit, cfg.AgentCursorKey), cfg.AuthOrigin)
		widgetStore := repository.NewWidgetSessions(pool)
		widgetService := service.NewWidgetSessions(pool, widgetStore)
		widgetSessions = handlers.NewWidgetSessionHandler(widgetService)
		widgetChat = handlers.NewWidgetChatHandler(widgetService, chatService)
		visitorContacts = handlers.NewVisitorContactHandler(authService, service.NewVisitorContacts(pool, repository.NewVisitorContacts(pool), audit, cfg.AgentCursorKey), cfg.AuthOrigin, widgetService)
		recoveryCtx, stopRecovery := context.WithCancel(ctx)
		recoveryDone := make(chan struct{})
		go func() {
			defer close(recoveryDone)
			recoverQuota(recoveryCtx, quota, widgetStore, logger)
		}()
		defer func() {
			stopRecovery()
			<-recoveryDone
		}()
	}
	server := &http.Server{
		Handler:           handlers.NewHandler(health, auth, agents, documents, widgetConfigs, chat, packages, auditEvents, support, visitorContacts, widgetSessions, widgetChat),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	var workerErr <-chan error
	if cfg.AIWorkerListenAddr != "" {
		worker, done, startErr := startWorkerServer(cfg, repository.NewDocumentUploads(pool))
		if startErr != nil {
			return startErr
		}
		workerErr = done
		defer func() {
			shutdown, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
			defer cancel()
			if shutdownErr := worker.Shutdown(shutdown); shutdownErr != nil {
				_ = worker.Close()
				err = errors.Join(err, fmt.Errorf("shutdown AI worker interface: %w", shutdownErr))
			}
		}()
	}
	serveErr := make(chan error, 1)
	health.Start()
	go func() { serveErr <- server.Serve(listener) }()
	logger.Info("API started", "address", listener.Addr().String(), "environment", cfg.Environment)
	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case err := <-workerErr:
		_ = server.Close()
		return fmt.Errorf("serve AI worker interface: %w", err)
	case <-ctx.Done():
	}
	stop()
	health.Drain()
	logger.Info("API shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
		return fmt.Errorf("shutdown: %w", err)
	}
	logger.Info("API stopped")
	return nil
}

func recoverQuota(ctx context.Context, quota *repository.Quota, widgets *repository.WidgetSessions, logger *slog.Logger) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var after *models.ReservationKey
	var horizon time.Time
	var lastPurge time.Time
	for ctx.Err() == nil {
		batchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var err error
		if horizon.IsZero() {
			horizon, err = quota.RecoveryHorizon(batchCtx)
		}
		if err == nil {
			after, err = recoverQuotaBatch(batchCtx, quota, after, horizon)
		}
		if after == nil {
			horizon = time.Time{}
		}
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.Error("quota recovery failed", "error", err)
		}
		if time.Since(lastPurge) >= time.Minute && ctx.Err() == nil {
			purgeCtx, stopPurge := context.WithTimeout(ctx, 5*time.Second)
			err := widgets.PurgeExpired(purgeCtx)
			stopPurge()
			if err != nil && ctx.Err() == nil {
				logger.Error("expired widget session cleanup failed", "error", err)
			}
			lastPurge = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func recoverQuotaBatch(ctx context.Context, quota *repository.Quota, after *models.ReservationKey, horizon time.Time) (*models.ReservationKey, error) {
	const batchSize = 32
	keys, err := quota.ExpiredReservations(ctx, batchSize, after, horizon)
	if err != nil {
		return after, err
	}
	for _, key := range keys {
		if ctx.Err() != nil {
			return after, err
		}
		err = errors.Join(err, quota.RecoverReservation(ctx, key))
		after = &key
	}
	if len(keys) < batchSize {
		after = nil
	}
	return after, err
}
