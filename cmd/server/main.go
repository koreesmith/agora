package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"strconv"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/go-chi/httprate"

	"github.com/agora-social/agora/internal/admin"
	"github.com/agora-social/agora/internal/albums"
	"github.com/agora-social/agora/internal/atproto"
	"github.com/agora-social/agora/internal/auth"
	"github.com/agora-social/agora/internal/blocks"
	"github.com/agora-social/agora/internal/hidden"
	"github.com/agora-social/agora/internal/config"
	"github.com/agora-social/agora/internal/customfeeds"
	"github.com/agora-social/agora/internal/dm"
	"github.com/agora-social/agora/internal/domains"
	"github.com/agora-social/agora/internal/feed"
	"github.com/agora-social/agora/internal/federation"
	"github.com/agora-social/agora/internal/friends"
	"github.com/agora-social/agora/internal/groups"
	"github.com/agora-social/agora/internal/media"
	"github.com/agora-social/agora/internal/interactions"
	"github.com/agora-social/agora/internal/linkpreview"
	"github.com/agora-social/agora/internal/moderation"
	"github.com/agora-social/agora/internal/notifications"
	"github.com/agora-social/agora/internal/pages"
	"github.com/agora-social/agora/internal/postimport"
	"github.com/agora-social/agora/internal/search"
	"github.com/agora-social/agora/internal/store"
	"github.com/agora-social/agora/internal/users"
)

func main() {
	cfg := config.Load()
	log.Printf("agora: starting on %s (env: %s)", cfg.HTTPAddr, cfg.Environment)

	// ── Database ──────────────────────────────────────────────────────────
	db, err := store.Open(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("store: %v", err)
	}
	defer db.Close()

	if err := db.Migrate(); err != nil {
		log.Fatalf("migrate: %v", err)
	}

	// ── Services ──────────────────────────────────────────────────────────
	emailSvc  := notifications.NewEmailService(db, cfg)
	notifSvc  := notifications.NewService(db, emailSvc)
	mediaSvc  := media.NewService(db, cfg.UploadDir)
	userSvc   := users.NewService(db, mediaSvc)
	authSvc   := auth.NewService(db, cfg, notifSvc)
	friendSvc := friends.NewService(db, notifSvc)
	feedSvc   := feed.NewService(db, notifSvc, mediaSvc)
	postImportSvc := postimport.NewService(db, mediaSvc, feedSvc, "")
	groupSvc  := groups.NewService(db, notifSvc)
	albumsSvc := albums.NewService(db, mediaSvc)
	feedSvc.SetAlbums(albumsSvc)
	searchSvc := search.NewService(db)
	modSvc    := moderation.NewService(db, notifSvc)
	adminSvc  := admin.NewService(db, cfg, notifSvc, mediaSvc)
	fedSvc    := federation.NewService(db, cfg, notifSvc)
	dmSvc          := dm.New(db, cfg.AllowedOrigins)
	blocksSvc      := blocks.New(db)
	hiddenSvc      := hidden.New(db)   // AGORA-309
	customFeedsSvc  := customfeeds.NewService(db)
	pagesSvc        := pages.NewService(db, notifSvc)
	interactionsSvc := interactions.NewService(db)
	atprotoSvc      := atproto.NewService(db, cfg, notifSvc)
	domainsSvc      := domains.NewService(db, cfg, notifSvc)

	// Wire federation into services that need to broadcast activities
	friendSvc.SetFed(fedSvc)
	feedSvc.SetFed(fedSvc)
	userSvc.SetFed(fedSvc)
	pagesSvc.SetFed(fedSvc)
	// AGORA-324: the admin Add Instance flow resolves a remote instance through
	// federation's SSRF-safe client rather than reaching out on its own.
	adminSvc.SetFed(fedSvc)
	// AGORA-323: the DM service was the one federating service that never had a
	// fedSender, which is why messages stopped at the instance boundary.
	dmSvc.SetFed(fedSvc)
	fedSvc.SetDM(dmSvc)
	// AGORA-425: a message to a phone whose app is closed gets a push.
	dmSvc.SetPusher(notifSvc)
	// AGORA-416: a Bluesky handle typed into search resolves to a profile too.
	fedSvc.SetBluesky(atprotoSvc)
	userSvc.SetAtproto(atprotoSvc)
	feedSvc.SetAtproto(atprotoSvc)
	// AGORA-278: internal/domains owns the claim/verify/approve workflow and
	// internal/atproto owns what a verified domain means for identity. Wired
	// rather than imported — internal/atproto reads custom_domains directly,
	// so a direct import back would be a cycle.
	domainsSvc.SetAtproto(atprotoSvc)

	// ── Router ────────────────────────────────────────────────────────────
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(func(next http.Handler) http.Handler {
		timeout := middleware.Timeout(60 * time.Second)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Skip timeout for WebSocket connections and video uploads (transcode can take minutes)
			if r.Header.Get("Upgrade") == "websocket" || r.URL.Path == "/api/media/upload" && r.URL.Query().Get("category") == "videos" {
				next.ServeHTTP(w, r)
				return
			}
			timeout(next).ServeHTTP(w, r)
		})
	})
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   cfg.AllowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-Request-ID"},
		ExposedHeaders:   []string{"Link", "X-Total-Count"},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	// Static uploads
	r.Mount("/uploads", mediaSvc.FileServer())

	// Developer documentation — use explicit routes instead of Mount to avoid
	// chi's trailing-slash redirect quirk returning 404 for /docs
	docsHandler := http.StripPrefix("/docs", http.FileServer(http.Dir("./docs")))
	r.Get("/docs", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/docs/", http.StatusMovedPermanently)
	})
	r.Handle("/docs/*", docsHandler)

	// ── API routes ────────────────────────────────────────────────────────
	r.Route("/api", func(r chi.Router) {
		// Prevent browsers from caching API responses — critical for multi-user
		// scenarios where the same browser switches between accounts
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate, private")
				w.Header().Set("Pragma", "no-cache")
				next.ServeHTTP(w, r)
			})
		})
		// Public (includes /setup, /instance, and /auth/*)
		auth.RegisterPublicRoutes(r, authSvc)
		r.Get("/auth/verify-email-change", authSvc.VerifyEmailChange)
		auth.RegisterInstanceRoute(r, authSvc)
		// Public one-click unsubscribe (no auth required — linked from emails)
		r.Post("/notifications/unsubscribe", notifSvc.OneClickUnsubscribe)
		r.Get("/notifications/unsubscribe",  notifSvc.UnsubscribePage)

		// Public reads (guests welcome) — optional auth still personalizes results
		r.Group(func(r chi.Router) {
			r.Use(authSvc.OptionalMiddleware)
			feed.RegisterPublicRoutes(r, feedSvc)
			users.RegisterPublicRoutes(r, userSvc)
		})

		// Authenticated
		r.Group(func(r chi.Router) {
			r.Use(authSvc.Middleware)
			r.Post("/auth/change-password",       authSvc.ChangePassword)
			r.Post("/auth/request-email-change",  authSvc.RequestEmailChange)
			// AGORA-141: each invite sends an outbound email — throttle both by
			// IP and by the inviting account (userID is already in context by
			// here, set by authSvc.Middleware above) so one compromised/abusive
			// account can't email-bomb via a botnet of IPs, nor a single IP churn
			// through many accounts.
			r.With(
				httprate.LimitByIP(20, time.Hour),
				httprate.Limit(5, time.Hour, httprate.WithKeyFuncs(func(r *http.Request) (string, error) {
					return auth.UserIDFromCtx(r.Context()), nil
				})),
			).Post("/invites/send", authSvc.SendUserInvite)
			users.RegisterRoutes(r, userSvc)
			// AGORA-470: its working files stay out of the uploads folder, which is
			// served publicly.
			postimport.RegisterRoutes(r, postImportSvc)
			friends.RegisterRoutes(r, friendSvc)
			feed.RegisterRoutes(r, feedSvc)
			groups.RegisterRoutes(r, groupSvc)
			notifications.RegisterRoutes(r, notifSvc)
			search.RegisterRoutes(r, searchSvc)
			moderation.RegisterRoutes(r, modSvc)
			media.RegisterRoutes(r, mediaSvc)
			albums.RegisterRoutes(r, albumsSvc)
			dm.RegisterRoutes(r, dmSvc)
			blocks.RegisterRoutes(r, blocksSvc)
			hidden.RegisterRoutes(r, hiddenSvc)
			customfeeds.RegisterRoutes(r, customFeedsSvc)
			pages.RegisterRoutes(r, pagesSvc)
			interactions.RegisterRoutes(r, interactionsSvc)
			// Only ever called by Agora's own authenticated frontend (SearchPage,
			// FediversePage) — must live under /api like every other frontend
			// call, not at the bare /federation/... path used by remote
			// fediverse servers dereferencing our public actor/WebFinger URLs.
			federation.RegisterAuthedRoutes(r, fedSvc)
			atproto.RegisterAuthedRoutes(r, atprotoSvc)
			// AGORA-284: claiming/verifying your own domain as a handle. Its
			// own rate limits are applied inside RegisterRoutes, keyed by
			// account rather than IP (AGORA-290).
			domains.RegisterRoutes(r, domainsSvc)
		})

		// WebSocket upgrade — browsers can't set an Authorization header on
		// the handshake, so this route alone accepts a ?token= query param
		// (AGORA-207); every other route above requires the header.
		r.Group(func(r chi.Router) {
			r.Use(authSvc.WebSocketMiddleware)
			dm.RegisterWebSocketRoute(r, dmSvc)
		})

		// Moderator or admin — content moderation actions
		r.Group(func(r chi.Router) {
			r.Use(authSvc.Middleware)
			r.Use(authSvc.RequireModerator)
			moderation.RegisterModeratorRoutes(r, modSvc)
		})

		// Admin only
		r.Group(func(r chi.Router) {
			r.Use(authSvc.Middleware)
			r.Use(authSvc.RequireAdmin)
			admin.RegisterRoutes(r, adminSvc)
			pages.RegisterAdminRoutes(r, pagesSvc)
			// AGORA-220: relay management needs the instance actor's signing
			// key (AGORA-219), which only exists in the federation package.
			federation.RegisterAdminRoutes(r, fedSvc)
			// AGORA-270 follow-up: published_at backfill needs the AppView
			// client, which only exists in the atproto package.
			atproto.RegisterAdminRoutes(r, atprotoSvc)
			// AGORA-286: the custom domain approval queue.
			domains.RegisterAdminRoutes(r, domainsSvc)
		})
	})

	// Federation endpoints — public, unprefixed: WebFinger/host-meta/actor
	// docs/inbox are dereferenced directly by remote fediverse servers at
	// well-known paths, not through /api.
	federation.RegisterRoutes(r, fedSvc)

	// AT Proto identity endpoints (AGORA-187) — same public, unprefixed
	// shape as federation's well-known paths, dereferenced directly by AT
	// Proto clients/relays rather than through /api.
	atproto.RegisterRoutes(r, atprotoSvc)

	// AGORA-412: post and profile pages with their link preview tags filled
	// in. nginx routes /post/ and /profile/ page loads here and falls back to
	// the frontend if this answers with an error.
	linkpreview.RegisterRoutes(r, linkpreview.NewService(db, cfg))

	// Health check
	// AGORA-458: answers only if the database does, within a few seconds, and
	// reports the connection pool, so a server that is up but stuck waiting for
	// the database shows as unhealthy instead of "ok".
	r.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		h := db.Health(3 * time.Second)
		w.Header().Set("Content-Type", "application/json")
		if !h.OK {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		json.NewEncoder(w).Encode(h)
	})

	// ── Background jobs ───────────────────────────────────────────────────
	go fedSvc.StartBackgroundSync(context.Background())
	go userSvc.StartDeletionCleanup(context.Background())
	go postImportSvc.Resume() // AGORA-470: carry on an import a restart interrupted
	go feedSvc.StartDraftCleanup(context.Background()) // AGORA-431
	// AGORA-458: log when the database pool is starved, and (if HEALTH_WATCHDOG
	// is set to a number of failed checks) exit so Docker restarts a wedged server.
	go db.MonitorPool(context.Background())
	if n, _ := strconv.Atoi(os.Getenv("HEALTH_WATCHDOG")); n > 0 {
		log.Printf("watchdog on: exiting after %d failed database checks in a row", n)
		go db.Watchdog(context.Background(), n, 15*time.Second, os.Exit)
	}
	go interactionsSvc.StartPruner(context.Background())
	go atprotoSvc.StartRelayCrawl(context.Background())
	go atprotoSvc.StartBlueskyIngestion(context.Background())
	// AGORA-313: a Bluesky follow is never delivered to us, so noticing one
	// means asking the AppView who follows each local account.
	go atprotoSvc.StartBlueskyFollowerPolling(context.Background())
	// AGORA-289: re-checks verified custom domains so a removed DNS record or
	// a lapsed registration takes the handle out of service on its own.
	go domainsSvc.StartReverification(context.Background())

	// ── HTTP server with graceful shutdown ────────────────────────────────
	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           r,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
		// ReadTimeout and WriteTimeout are intentionally unset — chi's Timeout
		// middleware handles per-request deadlines (60s for normal routes, none
		// for video uploads which can take minutes to transcode).
	}

	done := make(chan os.Signal, 1)
	signal.Notify(done, os.Interrupt, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		log.Printf("agora: listening on %s", cfg.HTTPAddr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	<-done
	log.Println("agora: shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Fatalf("shutdown: %v", err)
	}
	log.Println("agora: stopped")
}
