package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Conduit-BTC/ACE-conduit-relay/internal/brainstorm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/config"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/contextvm"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/db"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/httpapi"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/payments"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/reconcile"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/relay"
	"github.com/Conduit-BTC/ACE-conduit-relay/internal/rules"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := config.Load()
	if !cfg.NIP42AuthEnabled {
		log.Printf("[ace-relay] SECURITY WARNING: NIP42_AUTH_ENABLED=false — WebSocket NIP-42 authentication and kind:1059 inbox protection are disabled")
	}
	if !cfg.NIP98AuthEnabled {
		log.Printf("[ace-relay] SECURITY WARNING: NIP98_AUTH_ENABLED=false — HTTP REST NIP-98 authentication is disabled")
	}

	pool, err := db.NewPool(ctx, cfg)
	if err != nil {
		log.Fatalf("[ace-relay] database initialization failed: %v", err)
	}
	defer pool.Close()

	rulesEngine := rules.NewEngine(cfg)
	reconciler := reconcile.NewReconciler(cfg, pool, rulesEngine)
	bsService := brainstorm.NewService(cfg, pool, reconciler)
	store := relay.NewPostgresStore(pool, reconciler)
	_ = rulesEngine.SyncFromSupabase(ctx, pool)

	var l402Svc *payments.L402Service
	lnBackend, err := payments.NewLightningBackend(cfg)
	if err != nil {
		log.Printf("[ace-relay] warning: Lightning backend not initialized (%v); L402 & paid ContextVM tools disabled", err)
	} else if payments.IsWeakL402Secret(cfg.L402SecretKey) {
		log.Printf("[ace-relay] SECURITY WARNING: L402_SECRET_KEY is missing or weak; L402 & paid ContextVM tools disabled until a >=32-char random secret is set")
	} else {
		l402Svc = payments.NewL402Service(cfg, pool, lnBackend)
	}

	ctxVMServer := contextvm.NewServer(cfg, pool, bsService, l402Svc)
	ctxVMServer.SetRulesEngine(rulesEngine)
	khatruRelay := relay.NewKhatruRelay(cfg, pool, store, bsService, ctxVMServer)

	// Mount REST API (`/api/v1/*`) onto Khatru's underlying HTTP ServeMux.
	// Khatru continues serving WebSocket NIP-01/42/50/59/99 & NIP-11 relay metadata at `/`.
	apiRouter := httpapi.NewRouter(httpapi.Dependencies{
		Cfg:   cfg,
		DB:    pool,
		Store: store,
		BS:    bsService,
		L402:  l402Svc,
		CtxVM: ctxVMServer,
		Rules: rulesEngine,
	})
	mux := khatruRelay.Router()
	mux.Handle("/docs/", httpapi.NewDocsHandler(cfg))
	mux.Handle("/favicon.svg", httpapi.NewFaviconHandler())
	mux.Handle("/favicon.ico", httpapi.NewFaviconHandler())
	mux.Handle("/logo.svg", httpapi.NewLogoHandler())
	mux.Handle("/", httpapi.NewBrowserIndexHandler(cfg))

	// Start Brainstorm WoT/NIP-99 sync, predefined category preloader, DB ruleset sync, and ContextVM CEP-6 announcements
	go bsService.StartBackgroundSync(ctx)
	go bsService.StartCategoryPreloader(ctx)
	go ctxVMServer.PublishAnnouncements(ctx, store.SaveEvent)
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = rulesEngine.SyncFromSupabase(ctx, pool)
			}
		}
	}()

	listenAddr := net.JoinHostPort(cfg.BindAddress, cfg.Port)
	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           httpapi.WrapRelayMux(httpapi.WithAcceptVaryMiddleware(cfg, khatruRelay), apiRouter),
		MaxHeaderBytes:    64 * 1024,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("[ace-relay] %s listening on %s (WebSocket + NIP-11 at /, REST API at /api/v1)", cfg.RelayName, listenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("[ace-relay] HTTP server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("[ace-relay] shutting down gracefully...")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	khatruRelay.DisconnectAll()
	_ = srv.Shutdown(shutdownCtx)
}
