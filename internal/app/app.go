// Package app composes and runs IAPStack process modes.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/imariman/iapstack/dashboard"
	"github.com/imariman/iapstack/internal/auth"
	"github.com/imariman/iapstack/internal/controlplane"
	"github.com/imariman/iapstack/internal/credentials"
	"github.com/imariman/iapstack/internal/financialreports"
	"github.com/imariman/iapstack/internal/persistence"
	"github.com/imariman/iapstack/internal/persistence/postgres"
	"github.com/imariman/iapstack/internal/platform/buildinfo"
	"github.com/imariman/iapstack/internal/platform/config"
	"github.com/imariman/iapstack/internal/platform/logging"
	"github.com/imariman/iapstack/internal/platform/metrics"
	platformprotection "github.com/imariman/iapstack/internal/platform/protection"
	"github.com/imariman/iapstack/internal/platform/telemetry"
	"github.com/imariman/iapstack/internal/processing"
	"github.com/imariman/iapstack/internal/stores"
	"github.com/imariman/iapstack/internal/stores/apple"
	"github.com/imariman/iapstack/internal/stores/googleplay"
	"github.com/imariman/iapstack/internal/stores/huawei"
	"github.com/imariman/iapstack/internal/transport/httpapi"
	"github.com/imariman/iapstack/internal/transport/httpserver"
	"github.com/imariman/iapstack/internal/transport/mcp"
	"github.com/imariman/iapstack/internal/verification"
	"github.com/imariman/iapstack/internal/webhooks"
	"github.com/imariman/iapstack/internal/worker"
)

// systemClock supplies trusted UTC process time to application services.
type systemClock struct{}

var (
	// ErrUsage indicates that the process mode arguments are missing or invalid.
	ErrUsage = errors.New("usage: iapstack <server|api|worker|migrate> | iapstack admin reset-password <username>")
)

// Run starts the selected IAPStack process and blocks until it stops, or executes one operator command.
func Run(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	logOutput io.Writer,
) error {
	if len(args) > 0 && args[0] == "admin" {
		return runAdminCommand(ctx, args[1:], getenv, logOutput)
	}
	if len(args) != 1 {
		return ErrUsage
	}
	mode := args[0]
	if mode != "server" && mode != "api" && mode != "worker" && mode != "migrate" {
		return fmt.Errorf("%w: unknown mode %q", ErrUsage, mode)
	}
	cfg, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	logger := logging.New(logOutput, cfg.LogLevel)
	logger.Info("starting iapstack", "mode", mode)
	if mode == "migrate" {
		return postgres.Migrate(ctx, cfg.DatabaseURL)
	}
	if cfg.AutoMigrate {
		if mode != "server" {
			return errors.New("IAPSTACK_AUTO_MIGRATE is supported only in server mode")
		}
		if err := postgres.Migrate(ctx, cfg.DatabaseURL); err != nil {
			return fmt.Errorf("apply compact runtime migrations: %w", err)
		}
	}

	store, err := postgres.OpenStore(ctx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open runtime persistence: %w", err)
	}
	defer store.Close()
	keyring, err := platformprotection.OpenFromEnvironment(getenv)
	if err != nil {
		return fmt.Errorf("open runtime protection: %w", err)
	}
	credentialService, err := credentials.NewService(store, keyring)
	if err != nil {
		return err
	}
	huaweiAdapter, err := huawei.New(credentialService, cfg.ProviderTimeout, cfg.HuaweiAllowPrivateNetworks)
	if err != nil {
		return err
	}
	appleAdapter, err := apple.New(credentialService, cfg.ProviderTimeout)
	if err != nil {
		return err
	}
	googlePlayAdapter, err := googleplay.New(credentialService, cfg.ProviderTimeout)
	if err != nil {
		return err
	}
	metricRegistry := metrics.New()
	observedHuawei, err := stores.NewObservedAdapter(huaweiAdapter, metricRegistry)
	if err != nil {
		return err
	}
	observedApple, err := stores.NewObservedAdapter(appleAdapter, metricRegistry)
	if err != nil {
		return err
	}
	observedGooglePlay, err := stores.NewObservedAdapter(googlePlayAdapter, metricRegistry)
	if err != nil {
		return err
	}
	registry, err := stores.NewRegistry(observedHuawei, observedApple, observedGooglePlay)
	if err != nil {
		return err
	}
	verificationService, err := verification.NewService(
		store, registry, keyring, verification.NewDefaultProjector(), systemClock{},
	)
	if err != nil {
		return err
	}
	webhookService, err := webhooks.NewService(
		store,
		keyring,
		cfg.WebhookTimeout,
		cfg.WebhookAllowPrivateNetworks,
	)
	if err != nil {
		return err
	}
	telemetryProvider, err := telemetry.New(ctx, telemetry.Config{
		Endpoint: cfg.TelemetryEndpoint, Username: cfg.TelemetryUsername, Token: cfg.TelemetryToken,
		Environment: cfg.TelemetryEnvironment, Instance: mode,
		ExportInterval: cfg.TelemetryExportInterval, ExportTimeout: cfg.TelemetryExportTimeout,
	})
	if err != nil {
		return fmt.Errorf("configure runtime telemetry: %w", err)
	}
	if telemetryProvider.Enabled() {
		if err := metricRegistry.AttachOpenTelemetry(telemetryProvider.Meter()); err != nil {
			shutdownContext, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
			defer shutdownCancel()
			return errors.Join(fmt.Errorf("attach runtime telemetry: %w", err), telemetryProvider.Shutdown(shutdownContext))
		}
		logger.Info("Grafana Cloud metrics export is enabled", "environment", cfg.TelemetryEnvironment)
	}

	var runErr error
	switch mode {
	case "server":
		runErr = runComponents(ctx,
			func(componentContext context.Context) error {
				return runAPI(componentContext, cfg, store, keyring, credentialService, webhookService,
					verificationService, huaweiAdapter, appleAdapter, googlePlayAdapter, metricRegistry, logger)
			},
			func(componentContext context.Context) error {
				return runWorker(componentContext, cfg, store, keyring, webhookService,
					verificationService, appleAdapter, metricRegistry, logger)
			},
		)
	case "api":
		runErr = runAPI(ctx, cfg, store, keyring, credentialService, webhookService,
			verificationService, huaweiAdapter, appleAdapter, googlePlayAdapter, metricRegistry, logger)
	case "worker":
		runErr = runWorker(ctx, cfg, store, keyring, webhookService, verificationService, appleAdapter, metricRegistry, logger)
	default:
		panic("validated mode was not handled")
	}
	shutdownContext, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.ShutdownTimeout)
	defer shutdownCancel()
	return errors.Join(runErr, telemetryProvider.Shutdown(shutdownContext))
}

// Now returns current UTC time for provider-neutral verification receipt timestamps.
func (systemClock) Now() time.Time {
	return time.Now().UTC()
}

// runAPI composes versioned handlers with probes, metrics, and graceful HTTP lifecycle.
func runAPI(
	ctx context.Context,
	cfg config.Config,
	store *postgres.Store,
	keyring *platformprotection.Keyring,
	credentialService *credentials.Service,
	webhookService *webhooks.Service,
	verificationService *verification.Service,
	huaweiAdapter *huawei.Adapter,
	appleAdapter *apple.Adapter,
	googlePlayAdapter *googleplay.Adapter,
	metricRegistry *metrics.Registry,
	logger *slog.Logger,
) error {
	authentication, err := auth.NewService(
		store, cfg.BootstrapAdminKey, cfg.AuthMaxConcurrentDerivations,
	)
	if err != nil {
		return err
	}
	customerSessions, err := auth.NewCustomerSessions(store, keyring)
	if err != nil {
		return err
	}
	adminSessions, err := auth.NewAdminSessions(store, keyring)
	if err != nil {
		return err
	}
	var mcpOAuthService *auth.MCPOAuthService
	if cfg.MCPOAuthEnabled {
		mcpOAuthService, err = auth.NewMCPOAuthService(store, cfg.PublicURL)
		if err != nil {
			return err
		}
	}
	financialReportService, err := financialreports.NewService(
		store, logger, financialreports.DefaultByteLimit, financialreports.DefaultRowLimit,
	)
	if err != nil {
		return err
	}
	providerProcessing, err := processing.New(store, keyring, verificationService)
	if err != nil {
		return err
	}
	api, err := httpapi.New(httpapi.Dependencies{
		Store: store, Operations: store, Admin: store, Authentication: authentication,
		AdminSessions: adminSessions, CustomerSessions: customerSessions, MCPOAuth: mcpOAuthService,
		Credentials: credentialService, Webhooks: webhookService,
		Verification: verificationService, Scheduler: providerProcessing,
		Huawei: huaweiAdapter, Apple: appleAdapter, GooglePlay: googlePlayAdapter,
		Protection: keyring, FinancialReports: financialReportService, Metrics: metricRegistry,
		BodyLimit:         cfg.HTTPBodyLimit,
		OfferingDirectory: cfg.OfferingDirectory, OfferingCatalog: store,
	})
	if err != nil {
		return err
	}
	dashboardHandler, err := dashboard.New(api)
	if err != nil {
		return err
	}
	mcpHandler, mcpOAuthHandler, err := newMCPHandlers(
		cfg, store, keyring, authentication, mcpOAuthService, financialReportService, logger,
	)
	if err != nil {
		return err
	}
	server := httpserver.NewWithOptions(httpserver.Options{
		Address: cfg.HTTPAddress, ShutdownTimeout: cfg.ShutdownTimeout,
		ReadinessTimeout: cfg.ReadinessTimeout, Logger: logger,
		ReadyChecker: store, Metrics: metricRegistry, Handler: dashboardHandler,
		MetricsBearerToken: cfg.MetricsBearerToken, MCPHandler: mcpHandler,
		MCPOAuthHandler: mcpOAuthHandler,
	})
	return server.Run(ctx)
}

// newMCPHandlers builds the opt-in MCP endpoint and its optional OAuth 2.1 handler, returning nil
// handlers when disabled so /mcp and /oauth/* stay unrouted.
func newMCPHandlers(
	cfg config.Config,
	store *postgres.Store,
	keyring *platformprotection.Keyring,
	authentication *auth.Service,
	mcpOAuth *auth.MCPOAuthService,
	financialReportService *financialreports.Service,
	logger *slog.Logger,
) (http.Handler, http.Handler, error) {
	if !cfg.MCPEnabled {
		return nil, nil, nil
	}
	var oauthHandler *mcp.OAuthHandler
	var oauthAuth mcp.OAuthAuthenticator
	var resourceMetadataURL string
	if cfg.MCPOAuthEnabled {
		var err error
		oauthHandler, err = mcp.NewOAuthHandler(mcp.OAuthOptions{
			Service:   mcpOAuth,
			PublicURL: cfg.PublicURL,
			Logger:    logger,
		})
		if err != nil {
			return nil, nil, err
		}
		oauthAuth = mcpOAuth
		resourceMetadataURL = oauthHandler.ResourceMetadataURL()
		logger.Info("mcp oauth authorization enabled", "issuer", cfg.PublicURL)
	}
	handler, err := mcp.NewHandler(mcp.Options{
		Authentication:              authentication,
		OAuthAuthentication:         oauthAuth,
		OAuthResourceMetadataURL:    resourceMetadataURL,
		ControlPlane:                controlplane.New(mcpControlPlaneDependencies(cfg, store, keyring, financialReportService)),
		BodyLimit:                   cfg.HTTPBodyLimit,
		MaxConcurrentRequestsPerKey: cfg.MCPMaxConcurrentRequestsPerKey,
		Version:                     buildinfo.Current().Version, Logger: logger,
	})
	if err != nil {
		return nil, nil, err
	}
	logger.Info("mcp endpoint enabled", "path", mcp.Path)
	if oauthHandler == nil {
		return handler, nil, nil
	}
	return handler, oauthHandler, nil
}

// mcpControlPlaneDependencies assigns each dependency only when it is present. A nil pointer stored in an
// interface field is a non-nil interface, which would pass the control plane's nil checks and panic on use.
func mcpControlPlaneDependencies(
	cfg config.Config,
	store *postgres.Store,
	keyring *platformprotection.Keyring,
	financialReportService *financialreports.Service,
) controlplane.Dependencies {
	dependencies := controlplane.Dependencies{PublicURL: cfg.PublicURL}
	if store != nil {
		dependencies.Store = store
		dependencies.Operations = store
		dependencies.Admin = store
		dependencies.Setup = store
	}
	if keyring != nil {
		dependencies.Protection = keyring
	}
	if financialReportService != nil {
		dependencies.FinancialReports = financialReportService
	}
	return dependencies
}

// runWorker composes durable provider, consumption, and webhook handlers under the worker lifecycle.
func runWorker(
	ctx context.Context,
	cfg config.Config,
	store *postgres.Store,
	keyring *platformprotection.Keyring,
	webhookService *webhooks.Service,
	verificationService *verification.Service,
	appleAdapter *apple.Adapter,
	metricRegistry *metrics.Registry,
	logger *slog.Logger,
) error {
	providerProcessing, err := processing.New(store, keyring, verificationService)
	if err != nil {
		return err
	}
	providerProcessing.SetLogger(logger)
	providerProcessing.SetAppleConsumptionSender(appleAdapter)
	runner, err := worker.New(store.Pool(), store, worker.Config{
		WorkerID: cfg.WorkerID, PollInterval: cfg.WorkerPollInterval,
		JobTimeout: cfg.WorkerJobTimeout, Concurrency: cfg.WorkerConcurrency,
		ShutdownTimeout: cfg.ShutdownTimeout, MaxAttempts: cfg.WorkerMaxAttempts,
		QueueRetention: cfg.QueueRetention,
	}, map[persistence.QueueName]worker.Handler{
		persistence.QueueInbox:            worker.HandlerFunc(providerProcessing.HandleInbox),
		persistence.QueueReconciliation:   worker.HandlerFunc(providerProcessing.HandleReconciliation),
		persistence.QueueAppleConsumption: worker.HandlerFunc(providerProcessing.HandleAppleConsumption),
		persistence.QueueOutbox: worker.HandlerFunc(func(ctx context.Context, message persistence.QueueMessage) error {
			err := webhookService.Deliver(ctx, message)
			var skipped worker.SkippedError
			if errors.As(err, &skipped) && skipped.Skipped() {
				// No webhook is configured, so nothing was attempted. The worker records the
				// skip on the queue metrics; webhook attempt metrics count real attempts only.
				return err
			}
			if err != nil {
				metricRegistry.ObserveWebhook("failed")
				return err
			}
			metricRegistry.ObserveWebhook("delivered")
			return nil
		}),
	}, metricRegistry, logger)
	if err != nil {
		return err
	}
	runner.SetReconciliationScheduleRetry(providerProcessing.RetryReconciliationSchedules)
	logger.Info("worker is ready")
	server := httpserver.NewWithOptions(httpserver.Options{
		Address: cfg.WorkerHTTPAddress, ShutdownTimeout: cfg.ShutdownTimeout,
		ReadinessTimeout: cfg.ReadinessTimeout, Logger: logger,
		ReadyChecker: store, Metrics: metricRegistry,
		MetricsBearerToken: cfg.MetricsBearerToken,
	})
	return runComponents(ctx, runner.Run, server.Run)
}
