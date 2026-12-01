package main

import (
	"context"
	"github.com/jamshidtulaganov/agora/server/internal/config"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/jamshidtulaganov/agora/server/internal/analytics"
	"github.com/jamshidtulaganov/agora/server/internal/auth"
	"github.com/jamshidtulaganov/agora/server/internal/cloudruntime"
	"github.com/jamshidtulaganov/agora/server/internal/daemonws"
	"github.com/jamshidtulaganov/agora/server/internal/events"
	"github.com/jamshidtulaganov/agora/server/internal/handler"
	"github.com/jamshidtulaganov/agora/server/internal/integrations/lark"
	obsmetrics "github.com/jamshidtulaganov/agora/server/internal/metrics"
	"github.com/jamshidtulaganov/agora/server/internal/middleware"
	"github.com/jamshidtulaganov/agora/server/internal/realtime"
	"github.com/jamshidtulaganov/agora/server/internal/service"
	"github.com/jamshidtulaganov/agora/server/internal/storage"
	"github.com/jamshidtulaganov/agora/server/internal/util"
	"github.com/jamshidtulaganov/agora/server/internal/util/secretbox"
	db "github.com/jamshidtulaganov/agora/server/pkg/db/generated"
)

var defaultOrigins = []string{
	"http://localhost:3000", // Next.js dev
	"http://localhost:5173", // electron-vite dev
	"http://localhost:5174", // electron-vite dev (fallback port)
	// Loopback-IP mirrors: browsers treat http://127.0.0.1:3000 and
	// http://localhost:3000 as distinct origins, so a self-host user who
	// navigates to the 127.0.0.1 host would otherwise get their WebSocket
	// upgrade rejected (no live issue/task updates) even though the page loads.
	"http://127.0.0.1:3000",
	"http://127.0.0.1:5173",
	"http://127.0.0.1:5174",
}

func allowedOrigins() []string {
	raw := strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("FRONTEND_ORIGIN"))
	}
	if raw == "" {
		return defaultOrigins
	}

	parts := strings.Split(raw, ",")
	origins := make([]string, 0, len(parts))
	for _, part := range parts {
		origin := strings.TrimSpace(part)
		if origin != "" {
			origins = append(origins, origin)
		}
	}
	if len(origins) == 0 {
		return defaultOrigins
	}
	return origins
}

// parseTrustedProxies parses a comma-separated list of CIDR prefixes from the
// AGORA_TRUSTED_PROXIES env var. Invalid entries are dropped with a single
// warn-line per entry rather than crashing the server — a typo in one CIDR
// shouldn't take the whole API down. Returns nil for empty input, which the
// rate limiter treats as "trust no proxy headers, use RemoteAddr only".
func parseTrustedProxies(raw string) []netip.Prefix {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil {
			slog.Warn("AGORA_TRUSTED_PROXIES: ignoring invalid CIDR",
				"value", s, "error", err)
			continue
		}
		out = append(out, p)
	}
	return out
}

// NewRouter creates the fully-configured Chi router with all middleware and routes.
// rdb is optional: when non-nil the runtime local-skill request stores are
// swapped for Redis-backed implementations so multiple API nodes share the
// same pending queue (required for multi-node prod). This should be a request
// path Redis client, not the realtime relay's blocking read client. A nil rdb
// keeps the default in-memory stores which are fine for single-node dev and
// tests.
func NewRouter(pool *pgxpool.Pool, hub *realtime.Hub, bus *events.Bus, analyticsClient analytics.Client, rdb *redis.Client) chi.Router {
	r, _ := NewRouterWithOptions(pool, hub, bus, analyticsClient, rdb, RouterOptions{})
	return r
}

type RouterOptions struct {
	HTTPMetrics     *obsmetrics.HTTPMetrics
	BusinessMetrics *obsmetrics.BusinessMetrics
	DaemonHub       *daemonws.Hub
	DaemonWakeup    service.TaskWakeupNotifier
	// HeartbeatScheduler, when non-nil, replaces the default synchronous
	// passthrough scheduler on the constructed Handler. main.go injects a
	// BatchedHeartbeatScheduler here so the caller can also drive Run/Stop;
	// tests leave this nil and get the legacy synchronous behavior.
	HeartbeatScheduler handler.HeartbeatScheduler
}

// NewRouterWithOptions builds the fully-configured Chi router and
// returns the *handler.Handler it was constructed from. Callers that
// need to drive background lifecycle on services attached to the
// handler (e.g. starting the Lark inbound Hub under a long-running
// context, calling Wait on shutdown) use the returned handler;
// callers that only need the HTTP handler (tests, the simple
// NewRouter shim) discard the second value.
func NewRouterWithOptions(pool *pgxpool.Pool, hub *realtime.Hub, bus *events.Bus, analyticsClient analytics.Client, rdb *redis.Client, opts RouterOptions) (chi.Router, *handler.Handler) {
	queries := db.New(pool)
	emailSvc := service.NewEmailService()
	daemonHub := opts.DaemonHub
	if daemonHub == nil {
		daemonHub = daemonws.NewHub()
	}

	// Initialize storage with S3 as primary, fallback to local
	var store storage.Storage
	s3 := storage.NewS3StorageFromEnv()
	if s3 != nil {
		store = s3
	} else {
		local := storage.NewLocalStorageFromEnv()
		if local != nil {
			store = local
		}
	}

	cfSigner := auth.NewCloudFrontSignerFromEnv()

	signupConfig := handler.Config{
		AllowSignup:              config.String("ALLOW_SIGNUP") != "false",
		AllowedEmails:            splitAndTrim(os.Getenv("ALLOWED_EMAILS")),
		AllowedEmailDomains:      splitAndTrim(os.Getenv("ALLOWED_EMAIL_DOMAINS")),
		DisableWorkspaceCreation: config.Bool("DISABLE_WORKSPACE_CREATION"),
		PublicURL:                strings.TrimRight(strings.TrimSpace(os.Getenv("AGORA_PUBLIC_URL")), "/"),
		TrustedProxies:           parseTrustedProxies(os.Getenv("AGORA_TRUSTED_PROXIES")),
		CloudRuntimeFleetURL:     cloudRuntimeFleetURLFromEnv(),
		CloudRuntimeFleetTimeout: envDuration("AGORA_CLOUD_FLEET_TIMEOUT", 35*time.Second),
		AttachmentDownloadMode:   os.Getenv("ATTACHMENT_DOWNLOAD_MODE"),
		AttachmentDownloadURLTTL: envDuration("ATTACHMENT_DOWNLOAD_URL_TTL", 30*time.Minute),
	}
	h := handler.New(queries, pool, hub, bus, emailSvc, store, cfSigner, analyticsClient, signupConfig, daemonHub)
	mcpVersion := os.Getenv("RENDER_GIT_COMMIT")
	if mcpVersion == "" {
		mcpVersion = "dev"
	}
	assistantMCP := h.AssistantMCP(mcpVersion)
	h.Metrics = opts.BusinessMetrics
	h.TaskService.Metrics = opts.BusinessMetrics
	h.IssueService.Metrics = opts.BusinessMetrics
	if opts.BusinessMetrics != nil {
		// Wire the BusinessMetrics receiver into the cloud runtime client
		// so every outbound Fleet/Gateway request feeds the
		// agora_cloudruntime_request_* histograms.
		if client, ok := h.CloudRuntime.(*cloudruntime.Client); ok {
			client.SetRecorder(opts.BusinessMetrics)
		}
	}
	if opts.DaemonWakeup != nil {
		h.TaskService.Wakeup = opts.DaemonWakeup
	}
	if rdb != nil {
		h.UpdateStore = handler.NewRedisUpdateStore(rdb)
		h.ModelListStore = handler.NewRedisModelListStore(rdb)
		h.LocalSkillListStore = handler.NewRedisLocalSkillListStore(rdb)
		h.LocalSkillImportStore = handler.NewRedisLocalSkillImportStore(rdb)
		h.LivenessStore = handler.NewRedisLivenessStore(rdb)
		h.WebhookRateLimiter = handler.NewRedisWebhookRateLimiter(rdb, handler.DefaultWebhookRateLimit())
		h.WebhookIPRateLimiter = handler.NewRedisWebhookIPRateLimiter(rdb, handler.DefaultWebhookIPRateLimit())
	}

	// Lark integration. Only wired when AGORA_LARK_SECRET_KEY is set:
	// the InstallationService refuses to fall back to plaintext storage
	// for app_secret, and the BindingTokenService cannot mint usable
	// tokens without it either. When the key is absent the Lark
	// handlers return 503 with a clear message; the rest of the server
	// continues to start so self-host deployments that have not opted
	// in to Lark are unaffected.
	if larkKey, err := secretbox.LoadKey("AGORA_LARK_SECRET_KEY"); err == nil {
		box, err := secretbox.New(larkKey)
		if err != nil {
			slog.Error("lark: secretbox.New failed; lark integration disabled", "error", err)
		} else {
			installSvc, err := lark.NewInstallationService(queries, box)
			if err != nil {
				slog.Error("lark: InstallationService init failed; lark integration disabled", "error", err)
			} else {
				h.LarkInstallations = installSvc
				h.LarkBindingTokens = lark.NewBindingTokenService(queries, pool)
				slog.Info("lark integration enabled")

				// APIClient: wire the real Lark Open Platform HTTP client
				// (IM v1 send/patch + binding-prompt + bot info). Setting
				// AGORA_LARK_SECRET_KEY is the operator's opt-in for
				// the integration as a whole; we don't expose a separate
				// "HTTP enabled" knob because the inbound dispatcher
				// without outbound replies is not a useful production
				// state, and CI / integration tests that want to avoid
				// real Lark traffic can point AGORA_LARK_HTTP_BASE_URL
				// at a mock server.
				//
				// AGORA_LARK_HTTP_BASE_URL is an OPTIONAL deployment-wide
				// override. Normal operation leaves it empty: each call then
				// resolves its open-platform host from the installation's
				// region (open.feishu.cn vs open.larksuite.com), so one
				// deployment serves both clouds. Set it only to force every
				// installation onto one host — a proxy, a mock for tests, or
				// a single-cloud staging setup.
				larkClient := lark.NewHTTPAPIClient(lark.HTTPClientConfig{
					BaseURL: strings.TrimSpace(os.Getenv("AGORA_LARK_HTTP_BASE_URL")),
					Logger:  slog.Default(),
				})
				h.LarkAPIClient = larkClient
				patcher := lark.NewPatcher(queries, installSvc, larkClient, lark.PatcherConfig{})
				patcher.Register(bus)

				// Typing indicator: shows a "processing" reaction on the user's
				// message while the agent is working, then removes it before the
				// reply is sent. Best-effort; failures are logged only.
				typingIndicator := lark.NewTypingIndicatorManager(larkClient, installSvc, queries, slog.Default())
				patcher.SetTypingIndicatorManager(typingIndicator)

				// Inbound pipeline: lark_inbound_audit logger,
				// channel-aware ChatSessionService, and the
				// Dispatcher that orders identity / dedup / append /
				// /issue / enqueue per §4.3. The Dispatcher depends
				// on the same IssueService + TaskService that back
				// HTTP, so /issue-created issues share counter, dup
				// guard, project boundary, broadcast, analytics and
				// agent-enqueue with the rest of the product.
				auditLogger := lark.NewAuditLogger(queries)
				chatSvc := lark.NewChatSessionService(queries, pool)
				dispatcher := &lark.Dispatcher{
					Queries:      queries,
					Chat:         chatSvc,
					Audit:        auditLogger,
					IssueService: h.IssueService,
					TaskService:  h.TaskService,
					Logger:       slog.Default(),
				}
				// Debounce the per-session run trigger so a burst of
				// messages (e.g. "forward a transcript, then type a note")
				// collapses into one agent run instead of one per message.
				// MUL-2968.
				dispatcher.EnableRunBatching(lark.DefaultChatRunBatchWindow)

				// WS Hub: lease + supervisor goroutines per installation.
				// The WSLongConnConnector talks Lark's long-conn protocol
				// over gorilla/websocket. The connector wraps every read
				// with a ctx-cancel watchdog so lease loss / shutdown
				// breaks the blocking ReadMessage in bounded time — the
				// invariant §4.4 leans on. If the endpoint fetcher fails
				// to initialize (bad AGORA_LARK_CALLBACK_BASE_URL or
				// similar config error), buildLarkConnectorFactory logs
				// and falls back to the NoopConnector so the lease /
				// supervisor lifecycle still runs against real DB rows —
				// inbound messages will be silently dropped until the
				// config is fixed, with the boot log labelling the mode
				// "noop" so operators can spot it.
				connectorFactory, connectorLabel := buildLarkConnectorFactory(installSvc, larkClient, queries, h)
				h.LarkHub = lark.NewHub(queries, connectorFactory, dispatcher, lark.HubConfig{})
				h.LarkHub.SetTypingIndicatorManager(typingIndicator)

				// OutcomeReplier wires the outbound side of the
				// EventEmitter contract: NeedsBinding / AgentOffline /
				// AgentArchived translate to a Lark-side reply card.
				// Requires the real APIClient (the stub returns
				// ErrAPIClientNotConfigured on every send) and the
				// binding token service. When either is missing, the
				// Hub falls back to the noop replier and the outcomes
				// get logged but not delivered — clearly visible in
				// boot output so operators understand the gap.
				replier := lark.NewLarkOutcomeReplier(lark.OutcomeReplierConfig{
					APIClient:   larkClient,
					BindingSvc:  h.LarkBindingTokens,
					Credentials: installSvc,
					Queries:     queries,
					PublicURL:   signupConfig.PublicURL,
					Logger:      slog.Default(),
				})
				h.LarkHub.SetOutcomeReplier(replier)
				// The agent-offline / agent-archived notice is now decided
				// at debounce-flush time rather than synchronously from
				// Handle, so the dispatcher drives that reply itself through
				// the same replier. MUL-2968.
				dispatcher.FlushReply = replier.Reply
				slog.Info("lark inbound pipeline wired", "connector", connectorLabel)

				// One-shot union_id backfill for installations created
				// before migration 112 added bot_union_id. Runs off the
				// hot startup path so a slow Lark round-trip cannot block
				// HTTP listener boot. New installs already write
				// bot_union_id during the device-flow finalize, so this
				// is bridge code — it will simply find no rows to update
				// on a fresh deployment and exit. MUL-2671.
				// Some router-only tests intentionally construct the handler with
				// a nil pool. db.New(nil) is sufficient for routes that never hit
				// storage, but startup goroutines must not dereference that pool.
				// Production always supplies a pool from main.
				if pool != nil {
					go lark.BackfillBotUnionIDs(context.Background(), queries, larkClient, installSvc, slog.Default())
				}

				// Upgrade repair for deployments that ran the whole
				// integration against Lark international via the deployment-
				// wide base-URL override before per-installation region
				// existed: migration 116 backfilled their rows to 'feishu',
				// so relabel them to 'lark' (their true cloud) before the
				// operator clears the override. No-op on mainland / fresh
				// deployments. Off the hot startup path like the union_id
				// backfill. MUL-3083.
				if pool != nil {
					go lark.BackfillRegionFromLegacyOverride(context.Background(), queries,
						strings.TrimSpace(os.Getenv("AGORA_LARK_HTTP_BASE_URL")),
						strings.TrimSpace(os.Getenv("AGORA_LARK_CALLBACK_BASE_URL")),
						slog.Default())
				}

				// Device-flow registration service: end-to-end install
				// pipeline that talks to accounts.feishu.cn (RFC 8628)
				// for the QR-scan handshake and then commits the
				// resulting Bot credentials + the installer's
				// lark_user_binding in one DB transaction. The optional
				// AGORA_LARK_REGISTRATION_DOMAIN / _LARK_DOMAIN env
				// vars override the protocol hosts for staging / dev.
				regCfg := lark.RegistrationConfig{
					Domain:     strings.TrimSpace(os.Getenv("AGORA_LARK_REGISTRATION_DOMAIN")),
					LarkDomain: strings.TrimSpace(os.Getenv("AGORA_LARK_REGISTRATION_LARK_DOMAIN")),
				}
				regClient := lark.NewRegistrationClient(regCfg)
				regSvc, rerr := lark.NewRegistrationService(
					lark.RegistrationServiceConfig{Logger: slog.Default()},
					regClient,
					larkClient,
					queries,
					pool,
					installSvc,
					h.LarkBindingTokens,
				)
				if rerr != nil {
					slog.Error("lark: RegistrationService init failed; install disabled", "error", rerr)
				} else {
					// Publish lark_installation:created at row-commit time so the
					// connection badge refreshes on every workspace client, not just
					// the tab that polls the install status to success.
					regSvc.SetEventBus(bus)
					h.LarkRegistration = regSvc
					slog.Info("lark device-flow install enabled")
				}
			}
		}
	} else {
		slog.Info("lark integration disabled (AGORA_LARK_SECRET_KEY not set)")
	}
	if opts.HeartbeatScheduler != nil {
		h.HeartbeatScheduler = opts.HeartbeatScheduler
	}
	// Auth caches: PAT cache is shared between the regular Auth middleware,
	// the DaemonAuth fallback (mul_) path, and the revoke handler
	// (invalidate). DaemonTokenCache backs the DaemonAuth mdt_ path. Both
	// constructors return nil when rdb is nil — every consumer handles that
	// as "no cache, always hit DB".
	patCache := auth.NewPATCache(rdb)
	daemonTokenCache := auth.NewDaemonTokenCache(rdb)
	h.PATCache = patCache
	h.DaemonTokenCache = daemonTokenCache
	h.MembershipCache = auth.NewMembershipCache(rdb)

	// Cloud PAT verifier: validates mcn_ tokens against Agora Cloud
	// Fleet. Returns nil when no Fleet URL is configured — the Auth /
	// DaemonAuth middlewares treat nil as "mcn_ not supported" and
	// reject with 401, instead of falling through to mul_/JWT paths.
	// Reuses AGORA_CLOUD_FLEET_URL (the same URL the cloud-runtime
	// proxy uses) so a deployment doesn't need a second config knob.
	cloudPATVerifier := auth.NewCloudPATVerifier(auth.CloudPATVerifierConfig{
		FleetBaseURL: signupConfig.CloudRuntimeFleetURL,
		Redis:        rdb,
	})

	// Empty-claim cache: lets the daemon poll path skip a Postgres
	// scan when a recent check confirmed the runtime had no queued
	// task. Returns nil when rdb is nil — TaskService treats that
	// as "no cache, always hit DB" (existing behavior).
	h.TaskService.EmptyClaim = service.NewEmptyClaimCache(rdb)

	// Wire WS heartbeat after stores are finalized so the WS path uses the
	// same (possibly Redis-backed) stores as the HTTP path.
	daemonHub.SetHeartbeatHandler(h.HandleDaemonWSHeartbeat)
	health := newServerHealth(pool)

	r := chi.NewRouter()

	// Global middleware
	r.Use(chimw.RequestID)
	r.Use(middleware.ClientMetadata)
	r.Use(middleware.RequestLogger)
	if opts.HTTPMetrics != nil {
		r.Use(opts.HTTPMetrics.Middleware)
	}
	r.Use(chimw.Recoverer)
	r.Use(middleware.ContentSecurityPolicy)
	origins := allowedOrigins()

	// Share allowed origins with WebSocket origin checker.
	realtime.SetAllowedOrigins(origins)

	// Share the same trusted-proxy CIDRs (AGORA_TRUSTED_PROXIES) so the
	// WebSocket origin check honors X-Forwarded-Host only from trusted proxies,
	// using one config source instead of a parallel one.
	realtime.SetTrustedProxies(signupConfig.TrustedProxies)

	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   origins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Accept", "Authorization", "Content-Type", "X-Workspace-ID", "X-Workspace-Slug", "X-Request-ID", "X-Agent-ID", "X-Task-ID", "X-CSRF-Token", "X-Client-Platform", "X-Client-Version", "X-Client-OS"},
		AllowCredentials: true,
		MaxAge:           300,
	}))

	// Health / readiness checks
	r.Get("/health", health.liveHandler)
	r.Get("/readyz", health.readyHandler)
	r.Get("/healthz", health.readyHandler)

	// Realtime subsystem metrics — connection counts, slow-client evictions,
	// and per-event-type send QPS counters. Exposed as JSON so it can be
	// scraped by ops or surfaced in the admin UI without adding a Prometheus
	// dependency. See MUL-1138 (Phase 0).
	//
	// Access is restricted (MUL-1342): when REALTIME_METRICS_TOKEN is set,
	// callers must present it via Authorization: Bearer <token>. When the
	// env var is unset the handler only serves loopback callers so local
	// dev keeps working without exposing the metrics on a public listener.
	r.Get("/health/realtime", realtimeMetricsHandler(os.Getenv("REALTIME_METRICS_TOKEN")))

	// WebSocket
	mc := &membershipChecker{queries: queries}
	pr := &patResolver{queries: queries, cache: patCache}
	slugResolver := realtime.SlugResolver(func(ctx context.Context, slug string) (string, error) {
		ws, err := queries.GetWorkspaceBySlug(ctx, slug)
		if err != nil {
			return "", err
		}
		return util.UUIDToString(ws.ID), nil
	})
	r.Get("/ws", func(w http.ResponseWriter, r *http.Request) {
		realtime.HandleWebSocket(hub, mc, pr, slugResolver, w, r)
	})

	// Local file serving (when using local storage)
	if local, ok := store.(*storage.LocalStorage); ok {
		r.Get("/uploads/*", func(w http.ResponseWriter, r *http.Request) {
			file := strings.TrimPrefix(r.URL.Path, "/uploads/")
			local.ServeFile(w, r, file)
		})
	}

	// Auth (public) — per-IP rate limiting.
	if rdb == nil {
		slog.Warn("rate limiting disabled: REDIS_URL not configured")
	}
	trustedProxies := middleware.ParseTrustedProxies(os.Getenv("RATE_LIMIT_TRUSTED_PROXIES"))
	authRL := middleware.RateLimit(rdb, envPositiveInt("RATE_LIMIT_AUTH", 5), time.Minute, trustedProxies)
	authVerifyRL := middleware.RateLimit(rdb, envPositiveInt("RATE_LIMIT_AUTH_VERIFY", 20), time.Minute, trustedProxies)
	contactSalesRL := middleware.RateLimit(rdb, envPositiveInt("RATE_LIMIT_CONTACT_SALES", 5), time.Hour, trustedProxies)
	r.With(authRL).Post("/auth/send-code", h.SendCode)
	r.With(authVerifyRL).Post("/auth/verify-code", h.VerifyCode)
	r.With(authRL).Get("/auth/invitations/{id}", h.GetInvitationAuthInfo)
	r.With(authRL).Post("/auth/google", h.GoogleLogin)
	r.With(authRL).Get("/auth/google/desktop/start", h.GoogleDesktopStart)
	r.With(authVerifyRL).Get("/auth/google/desktop/callback", h.GoogleDesktopCallback)
	// Telegram bot-OTP login (PM bot DMs a 6-digit code). start mints the
	// nonce/deep-link (authRL, same as send-code/google); verify exchanges
	// nonce+code for a session (authVerifyRL, same per-IP budget as
	// /auth/verify-code).
	r.With(authRL).Post("/auth/telegram/start", h.TelegramStart)
	r.With(authVerifyRL).Post("/auth/telegram/verify", h.TelegramVerify)
	// Mini App initData login: exchanges a signed window.Telegram.WebApp.initData
	// for a session (authVerifyRL, same credential-exchange budget as verify).
	r.With(authVerifyRL).Post("/auth/telegram/miniapp", h.TelegramMiniAppLogin)
	r.Post("/auth/logout", h.Logout)

	// Public API
	r.Get("/api/config", h.GetConfig)
	r.With(contactSalesRL).Post("/api/contact-sales", h.CreateContactSales)

	// Webhook ingress for autopilots. Outside the authenticated group on
	// purpose: the bearer token in the URL path IS the credential. Workspace
	// context is derived from the trigger row, never from request headers.
	// Bitrix24 inbound task webhook (no Agora auth — an optional shared
	// secret is checked in the handler via ?secret= / X-Bitrix-Secret).
	// Always responds 200 so Bitrix never retry-storms.
	r.With(h.BitrixWebhookRateLimit).Post("/bitrix/webhook", h.BitrixWebhook)
	r.Post("/api/webhooks/autopilots/{token}", h.HandleAutopilotWebhook)
	// GitHub App webhook (no Agora auth — requests are authenticated via
	// HMAC-SHA256 signature in the handler) and post-install setup callback.
	r.Post("/api/webhooks/github", h.HandleGitHubWebhook)
	r.Get("/api/github/setup", h.GitHubSetupCallback)
	// Zoho consent-screen redirect (no Agora auth — the single-use state
	// issued by POST /api/me/zoho/connect ties the grant to its person).
	r.Get("/api/integrations/zoho/callback", h.ZohoOAuthCallback)
	// Stripe webhook (no Agora auth — Stripe signs the raw body
	// with a shared secret, the agora-cloud upstream verifies. We
	// only forward the bytes + the Stripe-Signature header; see
	// HandleCloudBillingStripeWebhook for the rationale).
	r.Post("/api/webhooks/stripe", h.HandleCloudBillingStripeWebhook)
	// Telegram bot webhook (no Agora auth). Authenticated only by the
	// optional X-Telegram-Bot-Api-Secret-Token header compared to
	// TELEGRAM_WEBHOOK_SECRET inside the handler; always returns 200 to
	// suppress Telegram retries.
	r.Post("/telegram/webhook", h.TelegramWebhook)
	// Slack app ingress (no Agora auth). Both surfaces carry their own proof:
	// /slack/events is authenticated by Slack's HMAC-SHA256 signature over the
	// RAW body (5-minute replay window, verified inside the handler), and
	// /slack/oauth/callback by the secretbox-sealed `state` the begin endpoint
	// minted — the browser arrives from slack.com with no Agora session
	// guaranteed, so neither can sit behind middleware.Auth. Distinct from the
	// Slack Incoming Webhook release connector, which is outbound only and has
	// no ingress route at all.
	r.Post("/slack/events", h.SlackEvents)
	r.Get("/slack/oauth/callback", h.SlackOAuthCallback)

	// Daemon API routes (require daemon token or valid user token)
	r.Route("/api/daemon", func(r chi.Router) {
		r.Use(middleware.DaemonAuth(queries, patCache, daemonTokenCache, cloudPATVerifier))

		r.Post("/register", h.DaemonRegister)
		r.Post("/deregister", h.DaemonDeregister)
		r.Post("/heartbeat", h.DaemonHeartbeat)
		r.Get("/ws", h.DaemonWebSocket)
		r.Get("/workspaces/{workspaceId}/repos", h.GetDaemonWorkspaceRepos)

		r.Post("/runtimes/{runtimeId}/tasks/claim", h.ClaimTaskByRuntime)
		r.Get("/runtimes/{runtimeId}/tasks/pending", h.ListPendingTasksByRuntime)
		r.Post("/runtimes/{runtimeId}/update/{updateId}/result", h.ReportUpdateResult)
		r.Post("/runtimes/{runtimeId}/models/{requestId}/result", h.ReportModelListResult)
		r.Post("/runtimes/{runtimeId}/local-skills/{requestId}/result", h.ReportLocalSkillListResult)
		r.Post("/runtimes/{runtimeId}/local-skills/import/{requestId}/result", h.ReportLocalSkillImportResult)

		r.Get("/tasks/{taskId}/status", h.GetTaskStatus)
		r.Post("/tasks/{taskId}/start", h.StartTask)
		r.Post("/tasks/{taskId}/wait-local-directory", h.MarkTaskWaitingLocalDirectory)
		r.Post("/tasks/{taskId}/orchestration-base", h.PinOrchestrationRunBase)
		r.Post("/tasks/{taskId}/progress", h.ReportTaskProgress)
		r.Post("/tasks/{taskId}/complete", h.CompleteTask)
		r.Post("/tasks/{taskId}/fail", h.FailTask)
		r.Post("/tasks/{taskId}/usage", h.ReportTaskUsage)
		r.Post("/tasks/{taskId}/messages", h.ReportTaskMessages)
		r.Get("/tasks/{taskId}/messages", h.ListTaskMessages)

		r.Get("/issues/{issueId}/gc-check", h.GetIssueGCCheck)
		r.Get("/chat-sessions/{sessionId}/gc-check", h.GetChatSessionGCCheck)
		r.Get("/autopilot-runs/{runId}/gc-check", h.GetAutopilotRunGCCheck)
		r.Get("/tasks/{taskId}/gc-check", h.GetTaskGCCheck)

		r.Post("/runtimes/{runtimeId}/recover-orphans", h.RecoverOrphanedTasks)
		r.Post("/tasks/{taskId}/session", h.PinTaskSession)
		r.Post("/artifact-capabilities/verify", h.VerifyArtifactCapability)
	})

	// Protected API routes
	r.Group(func(r chi.Router) {
		r.Use(middleware.Auth(queries, patCache, cloudPATVerifier))
		r.Use(middleware.TouchUserActivity(queries))
		r.Use(middleware.RefreshCloudFrontCookies(cfSigner))

		// --- User-scoped routes (no workspace context required) ---
		r.Get("/api/me", h.GetMe)
		r.Patch("/api/me", h.UpdateMe)
		// First-touch marketing attribution, posted once by the browser right
		// after sign-up. Write-once; humans only.
		r.With(handler.RequireHumanActor).Post("/api/me/attribution", h.PostMyAttribution)
		// Permanent and credential-revoking: never allow an agent/task token to
		// delete the human account it is acting on behalf of.
		r.With(handler.RequireHumanActor).Delete("/api/me", h.DeleteMe)
		// The person's own Zoho account — connected once, read-only, used for
		// every Zoho read made for them. The handlers refuse agent tokens.
		r.Get("/api/me/zoho", h.GetMyZohoAccount)
		r.Post("/api/me/zoho/connect", h.ConnectMyZohoAccount)
		r.Delete("/api/me/zoho", h.DisconnectMyZohoAccount)
		// Agora-hosted Zoho MCP server (Streamable HTTP). Agents reach it
		// with their task-scoped mat_ token — the handler enforces
		// X-Actor-Source=task_token and resolves the acting Zoho identity
		// server-side; no workspace header needed (the token carries it).
		r.HandleFunc("/mcp/zoho", h.ZohoMcpProxy)
		// Agora Assistant — the product's own system-level AI. Deliberately
		// USER-scoped (no X-Workspace-ID): one conversation spans every
		// workspace the person belongs to, and workspace scoping happens per
		// tool call inside the executor. Sending a message is human-only:
		// agents have their own runtime and must not burn assistant runs.
		r.Post("/api/assistant/sessions", h.CreateAssistantSession)
		r.Get("/api/assistant/sessions", h.ListAssistantSessions)
		r.Get("/api/assistant/sessions/{id}", h.GetAssistantSession)
		r.Patch("/api/assistant/sessions/{id}", h.PatchAssistantSession)
		r.Delete("/api/assistant/sessions/{id}", h.DeleteAssistantSession)
		r.With(handler.RequireHumanActor).Post("/api/assistant/sessions/{id}/messages", h.SendAssistantMessage)
		r.Get("/api/assistant/sessions/{id}/messages", h.ListAssistantMessages)
		r.Get("/api/assistant/sessions/{id}/runs", h.ListAssistantRuns)
		r.Get("/api/assistant/runs/{id}", h.GetAssistantRun)
		r.Post("/api/assistant/runs/{id}/cancel", h.CancelAssistantRun)
		r.Get("/api/assistant/availability", h.GetAssistantAvailability)
		// The Assistant's tools over MCP for Claude / ChatGPT (via the agora-mcp
		// connector, authenticated with the member's connector token). Human-only:
		// it acts with the member's full role, like the Assistant itself.
		r.With(handler.RequireHumanActor).Handle("/api/mcp", assistantMCP)
		// Confirmation binding (docs/agora-assistant-final-plan.md §3). A
		// destructive tool call parks a pending operation and returns
		// needs_confirmation; THIS request — an authenticated one from the
		// session's owner, pressing a button in the transcript — is the
		// authorization that executes it. RequireHumanActor because the whole
		// point is that a machine credential (a task token, a cloud node, and
		// therefore any agent the assistant itself talks to) can never supply
		// the human half of a two-gesture delete.
		r.Get("/api/assistant/operations/{id}", h.GetAssistantOperation)
		r.Get("/api/assistant/sessions/{id}/operations", h.ListAssistantSessionOperations)
		r.With(handler.RequireHumanActor).Post("/api/assistant/operations/{id}/confirm", h.ConfirmAssistantOperation)
		r.With(handler.RequireHumanActor).Post("/api/assistant/operations/{id}/reject", h.RejectAssistantOperation)
		// Assistant artifacts — the rich outputs (chart / table / report /
		// html) a run produced. Owner-only through the session that made
		// them, so they stay user-scoped like everything else here: an
		// artifact may aggregate data from several workspaces at once and has
		// no single workspace to be scoped by.
		r.Get("/api/assistant/artifacts", h.ListMyAssistantArtifacts)
		r.Get("/api/assistant/artifacts/{id}", h.GetAssistantArtifact)
		r.Get("/api/assistant/sessions/{id}/artifacts", h.ListAssistantSessionArtifacts)
		// Immutable revision history behind the workbench's version picker
		// (docs/agora-assistant-final-plan.md §4 Phase 4). Same owner-only
		// chain: both resolve the ARTIFACT first, so a revision is reachable
		// only by someone who may read the artifact it belongs to.
		r.Get("/api/assistant/artifacts/{id}/revisions", h.ListAssistantArtifactRevisions)
		r.Get("/api/assistant/artifacts/{id}/revisions/{version}", h.GetAssistantArtifactRevision)
		// Pinned reports (docs/assistant-domain-plan.md §Phase 2a). Pinning
		// PUBLISHES a user-owned artifact to a project, so these two stay on
		// the user-scoped side: the workspace is derived from the target
		// project inside the handler, never from the caller's active
		// workspace header. RequireHumanActor because the publish decision —
		// "everyone in that workspace may now read this" — is the one gesture
		// the assistant deliberately has no tool for; an agent token must not
		// be able to disclose its owner's report.
		r.With(handler.RequireHumanActor).Post("/api/assistant/artifacts/{id}/pins", h.PinAssistantArtifact)
		r.With(handler.RequireHumanActor).Delete("/api/assistant/artifacts/{id}/pins/{pinId}", h.UnpinAssistantArtifact)
		// The published report's standing refresh cadence (Phase 2b). Owner-only
		// — stricter than unpin, which a workspace admin may also do: a cadence
		// spends the OWNER's model budget and rewrites the OWNER's artifact.
		// RequireHumanActor for the same reason the pin has it, doubled: a
		// schedule is standing spend as well as standing disclosure, so it is
		// exactly the kind of thing a machine credential must not be able to
		// leave behind.
		r.With(handler.RequireHumanActor).Put("/api/assistant/artifacts/{id}/pins/{pinId}/schedule", h.PutAssistantReportSchedule)
		r.With(handler.RequireHumanActor).Delete("/api/assistant/artifacts/{id}/pins/{pinId}/schedule", h.DeleteAssistantReportSchedule)
		// Reading a published report is gated on membership of the PIN's
		// workspace, resolved from the pin itself — same reasoning as
		// /api/issues/{id}/locate below: a link to a report must open from
		// wherever the reader happens to be, not only from the workspace
		// their last request named.
		r.Get("/api/reports/{pinId}", h.GetReport)

		// Resolve an issue UUID to its workspace across the caller's memberships,
		// WITHOUT the X-Workspace header needing to match first — lets a deep
		// link opened in the wrong/last workspace switch to the right one.
		r.Get("/api/issues/{id}/locate", h.LocateIssue)
		// Playwright trace-viewer reverse-proxy (Slice 3 of QA observability):
		// /trace/proxy/{token}/* streams (HTTP + WebSocket) to the
		// `playwright show-trace` viewer the backend launched on the daemon that
		// holds the trace .zip. Uses an authed-session + capability-token model.
		r.HandleFunc("/trace/proxy/{token}/*", h.ProxyTrace)
		// Live QA browser reverse-proxy (cloud mode): /browser/proxy/{token}/
		// editor/browser/* streams the daemon's CDP screencast (HTTP + WebSocket)
		// so the Live-testing bay works when the daemon is remote — the reviewer
		// watches the QA agent drive the SAME shared Chromium. Only the
		// /editor/browser/* subtree of the daemon is reachable through a token.
		r.HandleFunc("/browser/proxy/{token}/*", h.ProxyBrowser)
		// Launch a trace viewer for one QA test_run and return its proxied URL.
		// Authorizes off the run's resolved issue/workspace (no header needed),
		// mirroring GET /api/issues/:id/editor.
		r.Get("/api/qa/trace/{testRunId}", h.LaunchTrace)
		// SD: external-identity mapping (e.g. Bitrix RESPONSIBLE_ID -> member).
		r.Get("/api/me/links", h.ListMyLinks)
		r.Post("/api/me/links/bitrix", h.LinkBitrixIdentity)
		// Link Telegram to the current account for inbox DMs (Settings →
		// Notifications). Distinct from /auth/telegram/* which issues a session.
		r.With(handler.RequireHumanActor).Post("/api/me/links/telegram/start", h.StartTelegramLink)
		r.With(handler.RequireHumanActor).Post("/api/me/links/telegram/verify", h.VerifyTelegramLink)
		r.With(handler.RequireHumanActor).Delete("/api/me/links/telegram", h.UnlinkTelegramIdentity)
		// Link Slack to the current account (Settings → Notifications, and the
		// destination of an unfurl's "connect your account" prompt). Human-only
		// for the same reason every identity link is: an agent must never bind
		// a Slack id to the account it runs as. The consent screen this mints
		// asks for user scope ONLY — it cannot install the app.
		r.With(handler.RequireHumanActor).Post("/api/me/links/slack/begin", h.BeginSlackUserLink)
		// Instance configuration (Settings → Configs). Owner-only (enforced in
		// the handler); mutations are human-only so an agent's task token can
		// never flip a global feature flag.
		r.Get("/api/instance-config", h.GetInstanceConfig)
		r.With(handler.RequireHumanActor).Put("/api/instance-config/{key}", h.SetInstanceConfig)
		r.With(handler.RequireHumanActor).Delete("/api/instance-config/{key}", h.ResetInstanceConfig)
		r.Patch("/api/me/onboarding", h.PatchOnboarding)
		r.Post("/api/me/onboarding/complete", h.CompleteOnboarding)
		r.Post("/api/me/onboarding/cloud-waitlist", h.JoinCloudWaitlist)
		// DEPRECATED — shim routes for desktop < v3 during the rollout
		// window. v3 frontend creates the Helper agent + starter issue
		// via generic CreateAgent / CreateIssue and only calls /complete
		// here. Remove once X-Client-Version telemetry confirms zero
		// pre-v3 desktops are still calling these. Handlers live in
		// server/internal/handler/onboarding_shim.go.
		r.Post("/api/me/onboarding/runtime-bootstrap", h.BootstrapOnboardingRuntime)
		r.Post("/api/me/onboarding/no-runtime-bootstrap", h.BootstrapOnboardingNoRuntime)
		// Human-only. IssueCliToken mints a full-scope owner JWT (valid across
		// EVERY workspace the owner belongs to, ~30d) — far broader than a
		// task token's task+workspace scope. Without this guard a mat_ task
		// token injected into an agent could be POSTed here to escalate into a
		// durable owner credential (MUL-2600 escape). Same guard as
		// /api/tokens + /api/cloud-billing.
		r.Group(func(r chi.Router) {
			r.Use(handler.RequireHumanActor)
			r.Post("/api/cli-token", h.IssueCliToken)
		})
		r.Post("/api/upload-file", h.UploadFile)
		r.Post("/api/feedback", h.CreateFeedback)

		// SD: Bitrix import browser. Login-gated but NOT workspace-scoped —
		// each task's destination workspace is decided by the routing config
		// (BITRIX_GROUP_MAP / default slug / tag slugs), the same logic the
		// inbound /bitrix/webhook uses. List groups + their routed workspace,
		// list a group's tasks with already-synced state, and bulk-import.
		r.Get("/api/bitrix/groups", h.ListBitrixGroups)
		r.Get("/api/bitrix/users", h.ListBitrixUsers)
		r.Get("/api/bitrix/tasks", h.ListBitrixTasks)
		// Read-only task detail + discussion. No POST/PUT counterpart exists
		// by design: a Bitrix task is a company-wide record, and an agent
		// writing into one is not an action that can be quietly undone.
		// The portal's own field catalogue. Custom fields are named
		// UF_AUTO_<digits> and mean nothing without their titles, so this is
		// how a caller discovers that "RICE" is UF_AUTO_809721135658 rather
		// than working from a list that goes stale the next time someone adds
		// a field in the admin UI.
		r.Get("/api/bitrix/fields", h.ListBitrixFields)
		// Which workgroup is the current sprint, decided by activity rather
		// than by name — the names are inconsistent enough that matching them
		// would quietly report on last month.
		r.Get("/api/bitrix/sprints", h.ListBitrixSprints)
		// The tasks behind a number, with links. Same filters as the rollup, so
		// a caller cannot list a different set than it counted.
		r.Get("/api/bitrix/task-list", h.ListBitrixTaskDetails)
		r.Get("/api/bitrix/tasks/{id}", h.GetBitrixTask)
		r.Get("/api/bitrix/tasks/{id}/comments", h.ListBitrixTaskComments)
		// Portal-wide task rollup for a date window (defaults to year-to-date).
		r.Get("/api/bitrix/analytics", h.GetBitrixAnalytics)
		r.Post("/api/bitrix/import", h.ImportBitrixTasks)
		// Self-scoped import: any logged-in member pulls ONLY their own Bitrix
		// tasks (RESPONSIBLE = their linked id). No operator role, no way to
		// import another user's task. Requires a linked Bitrix account (412 else).
		r.Post("/api/bitrix/import/mine", h.ImportMyBitrixTasks)
		r.Get("/api/bitrix/import/progress", h.GetBitrixImportProgress)
		// Stop the in-flight import. Already-imported tasks stay; this halts the
		// remaining queue so a mistargeted 500-task run isn't a 20-minute wait.
		r.Post("/api/bitrix/import/cancel", h.CancelBitrixImport)
		// Operator one-shot: delete Bitrix-mirrored issues already in done/cancelled.
		r.Post("/api/bitrix/cleanup-done", h.CleanupBitrixDoneIssues)
		// Backfill: rewrite portal-relative links already stored in imported
		// descriptions/comments onto the portal origin. ?dry_run=1 counts only.
		r.Post("/api/bitrix/relink", h.RelinkBitrixPortalLinks)
		r.Post("/api/bitrix/register-webhook", h.RegisterBitrixWebhook)

		// SD: Zoho Projects importer (Phase 1, one-way Zoho -> Agora). Unlike
		// the Bitrix browser these are workspace-scoped + role-gated: the
		// destination workspace comes from the X-Workspace-ID/Slug header and
		// the caller must be owner/admin. Listing the portal's projects is
		// login-gated only (useful before picking a destination). Each handler
		// 400s "Zoho Projects not configured" when the OAuth env is unset.
		r.Get("/api/zoho-projects/projects", h.ListZohoProjects)
		r.Post("/api/zoho-projects/sync", h.SyncZohoProjects)
		r.Post("/api/zoho-projects/import", h.ImportZohoProjects)
		r.Post("/api/zoho-projects/migrate-workspaces", h.MigrateZohoWorkspaces)
		r.Post("/api/zoho-projects/welcome-emails", h.SendZohoWelcomeEmails)

		// SD: Zoho Sprints importer (separate product from Zoho Projects;
		// Team -> Project -> Sprint -> Item). Imports each Sprints project into its
		// own "<name> (Sprints)" Agora project. Same workspace-scoped + role-gated
		// model; 400s "Zoho Sprints not configured" when the OAuth env is unset.
		r.Get("/api/zoho-sprints/projects", h.ListZohoSprintsProjects)
		r.Post("/api/zoho-sprints/import", h.ImportZohoSprintsProjects)

		// Attachment download — user-scoped (auth-only), NOT
		// workspace-scoped. The handler self-resolves the workspace
		// from the attachment row and enforces membership inside, so
		// this route is callable as a native browser <img>/<video>
		// src that cannot attach X-Workspace-Slug / X-Workspace-ID
		// headers. Persisting `/api/attachments/<id>/download` into
		// comment markdown depends on this — see MUL-3130. The
		// metadata / delete endpoints below stay workspace-scoped
		// because they are JSON-API consumers that always have
		// workspace context.
		r.Get("/api/attachments/{id}/download", h.DownloadAttachment)

		// Platform admin (/admin page): the operator of this instance, set by
		// AGORA_PLATFORM_ADMIN_EMAILS. Everyone else gets 404.
		r.Route("/api/admin", func(r chi.Router) {
			r.Use(h.RequirePlatformAdmin)
			r.Get("/overview", h.GetAdminOverview)
			r.Get("/growth", h.GetAdminGrowth)
			r.Put("/workspaces/{id}/subscription", h.SetAdminWorkspaceSubscription)
		})

		r.Route("/api/workspaces", func(r chi.Router) {
			r.Get("/", h.ListWorkspaces)
			r.Post("/", h.CreateWorkspace)
			r.Route("/{id}", func(r chi.Router) {
				// Member-level access
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceMemberFromURL(queries, "id"))
					r.Get("/", h.GetWorkspace)
					r.Get("/members", h.ListMembersWithUser)
					r.Get("/actor-directory", h.ListActorDirectory)
					r.Post("/leave", h.LeaveWorkspace)
					r.Get("/invitations", h.ListWorkspaceInvitations)
					// Listing GitHub installations is member-visible so the
					// integrations tab no longer renders blank for non-admins;
					// the handler strips the management handle and adds a
					// can_manage hint so the UI can gate connect/disconnect.
					r.Get("/github/installations", h.ListGitHubInstallations)
					// Figma credential status is member-visible for the same
					// reason; it never returns token material (last4 only).
					r.Get("/figma-credential", h.GetFigmaCredentialStatus)
					// Approved and pending Design context revisions are member-visible;
					// mutations live in the owner/admin group below.
					r.Get("/design-context", h.GetWorkspaceDesignContext)
					// Zoho connection status is member-visible likewise; it
					// never returns secret material (dc / client_id / probe).
					r.Get("/zoho-connection", h.GetZohoConnectionStatus)
					// Release integrations listing is member-visible (same
					// rationale as figma/lark: the Integrations tab must render
					// for non-admins). The query never selects the sealed
					// webhook URL — has_secret is a computed boolean.
					r.Get("/release-integrations", h.ListReleaseIntegrations)
					// Remote-MCP credential status is member-visible so the MCP
					// servers panel can render the "sealed auth" badge for
					// non-admins. The query never selects secret_encrypted —
					// has_secret + last4 only, never the token.
					r.Get("/mcp-credentials", h.ListMcpCredentials)
					// Plan, trial and usage for the billing page. Read-only:
					// no tenant-facing endpoint ever writes a plan.
					r.Get("/subscription", h.GetWorkspaceSubscription)
				})
				// Admin-level access
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Put("/", h.UpdateWorkspace)
					r.Patch("/", h.UpdateWorkspace)
					// Workspace-default MCP servers (merged into every agent's
					// mcp_config at claim time). Secret-bearing — deliberately a
					// dedicated resource, never part of the generic workspace
					// response; handlers additionally reject agent actors.
					r.Get("/default-mcp-config", h.GetWorkspaceDefaultMcpConfig)
					r.Put("/default-mcp-config", h.UpdateWorkspaceDefaultMcpConfig)
					// Department setup (docs/workspace-knowledge-plan.md §9):
					// the team's default sidebar and the one-time setup state,
					// both key-scoped workspace.settings writes. Handlers
					// additionally reject agent actors.
					r.Put("/team-sidebar", h.PutTeamSidebar)
					r.Post("/department-setup", h.PostDepartmentSetup)
					// Dynamic Zoho integration: sealed per-workspace OAuth
					// connection + runtime module/field discovery
					// (docs/zoho-dynamic-integration.md). Handlers additionally
					// reject agent actors.
					r.Put("/zoho-connection", h.PutZohoConnection)
					r.Delete("/zoho-connection", h.DeleteZohoConnection)
					r.Get("/zoho/crm/modules", h.ListZohoCRMModules)
					r.Get("/zoho/crm/fields", h.ListZohoCRMFields)
					// Per-module sync configs for the dynamic engine (D2):
					// which CRM modules sync, where, and with what field /
					// status maps. Same contract as the connection endpoints
					// (agent actors rejected, mutations audited).
					r.Get("/zoho/sync-configs", h.ListZohoSyncConfigs)
					r.Post("/zoho/sync-configs", h.CreateZohoSyncConfig)
					r.Put("/zoho/sync-configs/{configId}", h.UpdateZohoSyncConfig)
					r.Delete("/zoho/sync-configs/{configId}", h.DeleteZohoSyncConfig)
					r.Post("/members", h.CreateInvitation)
					r.Route("/members/{memberId}", func(r chi.Router) {
						r.Patch("/", h.UpdateMember)
						r.Delete("/", h.DeleteMember)
					})
					r.Delete("/invitations/{invitationId}", h.RevokeInvitation)
				})
				// Owner-only access
				r.With(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner")).Delete("/", h.DeleteWorkspace)

				// GitHub integration — connect / disconnect remain admin-only;
				// the read-only list endpoint lives in the member-level group
				// above so non-admins can see the workspace's connection state.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Get("/github/connect", h.GitHubConnect)
					r.Delete("/github/installations/{installationId}", h.DeleteGitHubInstallation)
				})

				// Git credentials — per-workspace PATs so the daemon can clone
				// private repos across several git accounts (e.g. two companies /
				// two GitHub accounts). Admin-only; the sealed token is never
				// returned by the list endpoint.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Get("/git-credentials", h.ListGitCredentials)
					r.Post("/git-credentials", h.CreateGitCredential)
					r.Delete("/git-credentials/{credId}", h.DeleteGitCredential)
				})

				// Figma credential — one PAT per workspace so agents can read
				// Figma designs referenced by issues. Writes are admin-only;
				// the member-visible status endpoint lives in the member group
				// above. The token is sealed at rest and never echoed back.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Put("/figma-credential", h.PutFigmaCredential)
					r.Delete("/figma-credential", h.DeleteFigmaCredential)
					// Design context is a reviewed cache. A write creates a proposal;
					// a separate human action activates or rejects it.
					r.With(handler.RequireHumanActor).Put("/design-context", h.ProposeWorkspaceDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-context/approve", h.ApproveWorkspaceDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-context/reject", h.RejectWorkspaceDesignContext)
					// Legacy route kept at the installed-desktop API boundary. It now
					// creates a proposal and never activates unreviewed content.
					r.With(handler.RequireHumanActor).Put("/design-manifest", h.ProposeWorkspaceDesignContext)
				})

				// Remote-MCP credentials: sealed auth (bearer tokens) for
				// remote http/sse MCP servers, keyed by server name and
				// merged into the entry's headers server-side at dispatch.
				// Writes are admin-only; the handlers additionally reject
				// agent actors (a remote MCP with a stolen token exfiltrates
				// data). The member-visible status endpoint lives above. The
				// token is sealed at rest and never echoed back.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Put("/mcp-credentials/{serverName}", h.PutMcpCredential)
					r.Delete("/mcp-credentials/{serverName}", h.DeleteMcpCredential)
				})

				// Release integrations — per-workspace outbound connectors that
				// fire on release-lifecycle events (Phase 2: signed webhook).
				// Writes are admin-only; the member-visible listing lives in the
				// member group above. The sealed webhook URL is never returned,
				// and the handlers additionally reject agent actors (a webhook
				// URL exfiltrates release data).
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Post("/release-integrations", h.CreateReleaseIntegration)
					r.Put("/release-integrations/{integrationId}", h.UpdateReleaseIntegration)
					r.Delete("/release-integrations/{integrationId}", h.DeleteReleaseIntegration)
				})

				// Lark integration. Listing is member-visible (same
				// rationale as GitHub: the Integrations tab must
				// render for non-admins so they see "wired up by whom").
				// Install / revoke require admin to prevent a non-admin
				// from binding a Bot to a workspace agent or yanking
				// an installation out from under one.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceMemberFromURL(queries, "id"))
					r.Get("/lark/installations", h.ListLarkInstallations)
					// Workspace-wide view of the per-agent Telegram bots. The
					// write routes stay on /agents/{id}/telegram — this is the
					// read side the Settings tab renders.
					r.Get("/telegram/installations", h.ListWorkspaceTelegramInstallations)
				})
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.With(handler.RequireHumanActor).Post("/telegram/test-fixtures/delete", h.DeleteTelegramFixtureMessages)
				})
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Delete("/lark/installations/{installationId}", h.RevokeLarkInstallation)
					// Device-flow scan-to-install. Begin opens a new
					// registration session against Lark and returns
					// the QR-code URL; the frontend dialog then polls
					// /install/{sessionId}/status until success or
					// terminal failure.
					r.Post("/lark/install/begin", h.BeginLarkInstall)
					r.Get("/lark/install/{sessionId}/status", h.GetLarkInstallStatus)
				})

				// Slack app. Listing is member-visible for the same reason
				// as Lark and GitHub — the Integrations tab must render for
				// non-admins, and the response carries no credential.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceMemberFromURL(queries, "id"))
					r.Get("/slack/installations", h.ListSlackInstallations)
				})
				// Install / revoke are owner-admin AND human-only: the
				// consent screen an install produces grants a bot token for
				// the whole Slack workspace, and a revoke silences every
				// channel route hanging off it. Neither is something an
				// agent token should be able to do on a human's behalf.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.With(handler.RequireHumanActor).Post("/slack/install/begin", h.BeginSlackInstall)
					r.With(handler.RequireHumanActor).Delete("/slack/installations/{installationId}", h.RevokeSlackInstallation)

					// Channel routing. Reads are owner/admin too (unlike the
					// installation list): a route names the channels a team
					// reports into, which is configuration, not the "who
					// wired this up" fact the Integrations tab renders for
					// everyone. The channel picker proxies conversations.list
					// with the installation's own token, so the browser never
					// holds a Slack credential.
					r.Get("/slack/channels", h.ListSlackChannels)
					r.Get("/slack/routes", h.ListSlackChannelRoutes)
					r.With(handler.RequireHumanActor).Put("/slack/routes", h.PutSlackChannelRoute)
					r.With(handler.RequireHumanActor).Put("/slack/routes/{routeId}", h.PutSlackChannelRoute)
					r.With(handler.RequireHumanActor).Delete("/slack/routes/{routeId}", h.DeleteSlackChannelRoute)
				})

				// Tracker import — Linear (docs/importers-plan.md §6).
				// Owner/admin throughout, not member-visible like the other
				// integrations: a connection names the tracker a team is
				// leaving, and a dry run spends the customer's source rate
				// limit. Every write is additionally RequireHumanActor —
				// storing a credential, spending it, importing thousands of
				// rows into a workspace and cancelling a run are all things a
				// human decides, never an agent token acting on their behalf.
				// The sealed token is never echoed by any of these.
				r.Group(func(r chi.Router) {
					r.Use(middleware.RequireWorkspaceRoleFromURL(queries, "id", "owner", "admin"))
					r.Get("/import/connections", h.ListImportConnections)
					r.With(handler.RequireHumanActor).Post("/import/connections", h.CreateImportConnection)
					r.With(handler.RequireHumanActor).Post("/import/connections/{cid}/probe", h.ProbeImportConnection)
					r.With(handler.RequireHumanActor).Delete("/import/connections/{cid}", h.DeleteImportConnection)
					// Cheap "what is in there?" for the scope picker, long
					// before anyone pays for a full walk.
					r.Get("/import/connections/{cid}/containers", h.ListImportContainers)
					// The survey. Writes a job row and a plan — no workspace
					// rows at all — and answers 202 + a job id when the walk
					// outlasts the request window.
					r.With(handler.RequireHumanActor).Post("/import/dry-run", h.DryRunImport)
					// The confirm. This is the gesture that writes.
					r.With(handler.RequireHumanActor).Post("/import/jobs", h.CreateImportJob)
					r.Get("/import/jobs", h.ListImportJobs)
					r.Get("/import/jobs/{jid}", h.GetImportJob)
					r.With(handler.RequireHumanActor).Post("/import/jobs/{jid}/cancel", h.CancelImportJob)
				})
			})
		})

		// Lark binding-token redemption. NOT workspace-scoped because
		// the redeemer hits this BEFORE they have any workspace
		// context — the redemption itself is what mints their
		// lark_user_binding row. Identity comes from the session;
		// the token only proves "this open_id requested binding," and
		// is combined with the logged-in user to create the mapping.
		r.Post("/api/lark/binding/redeem", h.RedeemLarkBindingToken)

		// User-scoped invitation routes (no workspace context required)
		r.Get("/api/invitations", h.ListMyInvitations)
		r.Get("/api/invitations/{id}", h.GetMyInvitation)
		r.Post("/api/invitations/{id}/accept", h.AcceptInvitation)
		r.Post("/api/invitations/{id}/decline", h.DeclineInvitation)

		r.Route("/api/tokens", func(r chi.Router) {
			// Human-only. These mint/manage durable 90-day PATs — far broader
			// than a task token's task+workspace scope. The Auth middleware
			// turns an mat_ task token into a normal X-User-ID stamp, so without
			// this guard a compromised/prompt-injected agent could trade its
			// scoped token for a durable owner credential (MUL-2600 escape).
			// RequireHumanActor 403s any task-token/cloud-pat actor — same guard
			// as /api/cloud-billing below. See actor_guards.go.
			r.Use(handler.RequireHumanActor)

			r.Get("/", h.ListPersonalAccessTokens)
			r.Post("/", h.CreatePersonalAccessToken)
			r.Post("/current/renew", h.RenewCurrentPersonalAccessToken)
			r.Delete("/{id}", h.RevokePersonalAccessToken)
		})

		// "Connect Claude / ChatGPT" consent (Agora's /oauth/connect page).
		// Human-only for the same reason as /api/tokens: approving mints a
		// 90-day personal access token for the signed-in member.
		r.Route("/api/connector-consent", func(r chi.Router) {
			r.Use(handler.RequireHumanActor)
			r.Get("/", h.GetConnectorConsent)
			r.Post("/", h.ApproveConnectorConsent)
		})

		// Cloud Billing proxy. Same upstream service / port as
		// cloud-runtime — agora-cloud's Fleet and Billing share
		// :8080 and the same chi router. All routes here forward
		// to /api/v1/billing/* with X-User-ID stamped from the
		// authenticated context.
		//
		// User-scoped (account-level), NOT workspace-scoped — sits
		// outside the RequireWorkspaceMember group so a user can
		// inspect their balance, top up, and open the Billing Portal
		// without an active workspace selected. The upstream owner
		// model is single-user; X-Workspace-ID would be ignored even
		// if we sent it. The Stripe webhook is the public outlier
		// and lives outside the entire Auth group (see above).
		//
		// IMPORTANT — task-token actors are blocked here. The Auth
		// middleware happily turns an mat_ task token into a normal
		// X-User-ID stamp (so agents can comment, claim issues, etc.
		// as their owner), but billing is account-level and a running
		// agent reading its owner's balance / opening a checkout
		// session is the kind of lateral-movement we're explicitly
		// trying to prevent. handler.RequireHumanActor checks the
		// authoritative server-set X-Actor-Source header and 403s
		// any task-token request. See actor_guards.go for the full
		// rationale.
		r.Route("/api/cloud-billing", func(r chi.Router) {
			r.Use(handler.RequireHumanActor)

			r.Get("/balance", h.GetCloudBillingBalance)
			r.Get("/transactions", h.ListCloudBillingTransactions)
			r.Get("/batches", h.ListCloudBillingBatches)
			r.Get("/topups", h.ListCloudBillingTopups)
			r.Get("/price-tiers", h.ListCloudBillingPriceTiers)
			r.Post("/checkout-sessions", h.CreateCloudBillingCheckoutSession)
			r.Get("/checkout-sessions/{sessionId}", h.GetCloudBillingCheckoutSession)
			r.Post("/portal-sessions", h.CreateCloudBillingPortalSession)
		})

		// --- Workspace-scoped routes (all require workspace membership) ---
		r.Group(func(r chi.Router) {
			r.Use(middleware.RequireWorkspaceMember(queries))

			// Assignee frequency
			r.Get("/api/assignee-frequency", h.GetAssigneeFrequency)

			// Fine-tuning dataset export (run traces -> training examples)
			r.Get("/api/datasets/runs", h.ExportRunDataset)

			// Issues
			r.Route("/api/issues", func(r chi.Router) {
				r.Get("/search", h.SearchIssues)
				r.Get("/child-progress", h.ChildIssueProgress)
				r.Get("/children", h.ListChildrenByParents)
				r.Get("/grouped", h.ListGroupedIssues)
				// Living truth (Tier 2): which issues look like their status
				// has stopped being true. READ-ONLY and deliberately its own
				// endpoint — the frontend fetches it BESIDE the list and
				// merges client-side, so the board's hot path is untouched.
				r.Get("/staleness", h.ListStaleIssues)
				// The ranked decision queue (docs/orchestration-upgrade-plan.md
				// §A2): everything in this workspace waiting on a HUMAN —
				// escalations, changes awaiting approval, red verdicts nobody
				// acted on, approved-but-unmerged pull requests — as one list
				// ranked by blast radius × kind × age. A SIBLING of /staleness
				// for the same reason: computed on read, its own query, never a
				// join into the board's hot path.
				r.Get("/decision-queue", h.ListDecisionQueue)
				r.Get("/", h.ListIssues)
				r.Post("/", h.CreateIssue)
				r.Post("/quick-create", h.QuickCreateIssue)
				r.Post("/batch-update", h.BatchUpdateIssues)
				r.Post("/batch-delete", h.BatchDeleteIssues)
				r.Post("/batch-sprint", h.BatchSetIssueSprint)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetIssue)
					r.Put("/", h.UpdateIssue)
					r.Delete("/", h.DeleteIssue)
					// Reversible alternative to DELETE: hides the issue from
					// lists/boards, restored with {"archived": false}.
					r.Post("/archive", h.ArchiveIssue)
					r.Post("/comments/trigger-preview", h.PreviewCommentTriggers)
					r.Post("/comments", h.CreateComment)
					r.Post("/comments/summarize", h.SummarizeComments)
					r.Post("/slice-actions", h.CreateSliceAction)
					r.Post("/design-review", h.CreateDesignReview)
					// Post an agent's final summary (branch, bug causes) to the
					// linked Bitrix task. RequireHumanActor-gated: an agent can
					// never self-post — a human reviews and approves the outbound
					// write.
					r.With(handler.RequireHumanActor).Post("/bitrix-summary", h.PostBitrixSummary)
					// Apply a design-audit finding: create a codemod issue that
					// adopts a token or extracts a shared component.
					r.Post("/design-apply", h.ApplyDesignAudit)
					r.Get("/qa-evidence", h.GetIssueQAEvidence)
					// Human QA override with provenance — evidence row (source=
					// human) + reason + timeline comment. RequireHumanActor: a
					// machine credential can never override a QA verdict.
					r.With(handler.RequireHumanActor).Post("/qa-override", h.OverrideQAVerdict)
					r.Get("/test-cases", h.GetIssueTestCases)
					r.Post("/test-cases", h.CreateIssueTestCase)
					r.Get("/deploy-events", h.GetIssueDeployEvents)
					r.Get("/comments", h.ListComments)
					r.Get("/timeline", h.ListTimeline)
					r.Get("/subscribers", h.ListIssueSubscribers)
					r.Post("/subscribe", h.SubscribeToIssue)
					r.Post("/unsubscribe", h.UnsubscribeFromIssue)
					r.Get("/active-task", h.GetActiveTaskForIssue)
					r.Post("/tasks/{taskId}/cancel", h.CancelTask)
					r.Post("/rerun", h.RerunIssue)
					r.Post("/steer", h.SteerIssue)
					r.Post("/video-frames", h.ExtractIssueVideoFrames)
					r.Get("/merge-readiness", h.MergeReadiness)
					// Latest run_review verdict (parsed ```review-result```
					// block of the newest agent comment carrying one).
					r.Get("/review-verdict", h.GetIssueReviewVerdict)
					// Human Approve & merge / Request changes (Review stage
					// v2). RequireHumanActor: an agent can never approve a
					// merge or reject a review on the human's behalf.
					r.With(handler.RequireHumanActor).Post("/review-decision", h.CreateReviewDecision)
					// Escalations — the agent's "I am stuck" hatch
					// (docs/orchestration-upgrade-plan.md §B1). RAISE is
					// agent-only (gated inside the handler, which needs the
					// resolved actor, not a route-level middleware); the read
					// is open to anyone who can see the issue. Resolve/cancel
					// live under /api/escalations below, human-gated.
					r.Post("/escalations", h.RaiseEscalation)
					r.Get("/escalations", h.ListIssueEscalations)
					r.Get("/task-runs", h.ListTasksByIssue)
					r.Get("/orchestration", h.GetIssueOrchestration)
					r.Get("/artifact", h.GetIssueArtifact)
					r.With(handler.RequireHumanActor).Post("/orchestration", h.CreateIssueOrchestration)
					r.With(handler.RequireHumanActor).Patch("/orchestration", h.EditIssueOrchestration)
					r.With(handler.RequireHumanActor).Post("/orchestration/start", h.StartIssueOrchestration)
					r.With(handler.RequireHumanActor).Post("/orchestration/steps/{stepId}/approve", h.ApproveOrchestrationStep)
					r.With(handler.RequireHumanActor).Post("/orchestration/steps/{stepId}/retry", h.RetryOrchestrationStep)
					r.With(handler.RequireHumanActor).Post("/orchestration/steps/{stepId}/respond", h.RespondToOrchestrationStep)
					r.With(handler.RequireHumanActor).Post("/orchestration/steps/{stepId}/cancel-branch", h.CancelOrchestrationBranch)
					r.Get("/browser", h.GetIssueBrowser)
					r.Get("/qa-preview-url", h.GetIssueQAPreviewURL)
					r.Get("/usage", h.GetIssueUsage)
					r.Post("/reactions", h.AddIssueReaction)
					r.Delete("/reactions", h.RemoveIssueReaction)
					r.Get("/attachments", h.ListAttachments)
					r.Get("/children", h.ListChildIssues)
					r.Get("/labels", h.ListLabelsForIssue)
					r.Post("/labels", h.AttachLabel)
					r.Delete("/labels/{labelId}", h.DetachLabel)
					r.Get("/metadata", h.ListIssueMetadata)
					r.Put("/metadata/{key}", h.SetIssueMetadataKey)
					r.Delete("/metadata/{key}", h.DeleteIssueMetadataKey)
					r.Get("/pull-requests", h.ListPullRequestsForIssue)
					// In-app Changes view: which files each linked PR touches,
					// and one file's unified diff on demand. Both resolve
					// through loadIssueForUser, so the workspace scope and the
					// non-owner visibility gate apply exactly as they do on the
					// issue detail itself.
					r.Get("/changes", h.GetIssueChanges)
					r.Get("/changes/patch", h.GetIssueChangePatch)
					r.Post("/run-regression", h.RunIssueSprintRegression)
					// Sprint assignment (an issue belongs to at most one sprint).
					r.Get("/sprint", h.GetIssueSprint)
					r.Put("/sprint", h.SetIssueSprint)
					r.Delete("/sprint", h.RemoveIssueSprint)
				})
			})

			// Task messages (user-facing, not daemon auth)
			r.Get("/api/tasks/{taskId}/messages", h.ListTaskMessagesByUser)

			// Workspace knowledge base — members read and search; the
			// handlers restrict changes to human owners/admins.
			r.Route("/api/knowledge", func(r chi.Router) {
				r.Get("/", h.ListKnowledge)
				r.Post("/", h.CreateKnowledge)
				r.Get("/search", h.SearchKnowledge)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetKnowledge)
					r.Patch("/", h.UpdateKnowledge)
					r.Delete("/", h.DeleteKnowledge)
					r.Post("/reprocess", h.ReprocessKnowledge)
				})
			})

			// Labels
			r.Route("/api/labels", func(r chi.Router) {
				r.Get("/", h.ListLabels)
				r.Post("/", h.CreateLabel)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetLabel)
					r.Put("/", h.UpdateLabel)
					r.Delete("/", h.DeleteLabel)
				})
			})

			// Projects
			r.Route("/api/projects", func(r chi.Router) {
				r.Get("/search", h.SearchProjects)
				r.Get("/", h.ListProjects)
				r.Post("/", h.CreateProject)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetProject)
					r.Put("/", h.UpdateProject)
					r.Delete("/", h.DeleteProject)
					// Reports published to this project (pinned assistant
					// artifacts). Member read, workspace-scoped like the
					// project detail above; bodies come from
					// /api/reports/{pinId}.
					r.Get("/reports", h.ListProjectReports)
					r.Get("/resources", h.ListProjectResources)
					r.Post("/resources", h.CreateProjectResource)
					r.Put("/resources/{resourceId}", h.UpdateProjectResource)
					r.Delete("/resources/{resourceId}", h.DeleteProjectResource)
					r.Post("/knowledge/build", h.BuildProjectKnowledge)
					// Knowledge items — the structured KB review queue (the
					// KB flywheel). POST is RequireHumanActor-gated like the
					// PATCH/DELETE below: agent task-tokens and PATs
					// authenticate through this same member group (MUL-2600
					// rationale), and an agent-minted immediately-active item
					// would void the knowledge review gate.
					r.Get("/knowledge/items", h.ListKnowledgeItems)
					r.With(handler.RequireHumanActor).Post("/knowledge/items", h.CreateKnowledgeItem)
					r.Post("/base-suite/build", h.BuildProjectBaseSuite)
					r.Get("/autonomy-report", h.ProjectAutonomyReport)
					// QA manifest — the app's known navigation map injected into
					// every QA run. Built by the lead agent in the background
					// (project create / first repo attach) or re-derived on
					// demand; PUT is the agent's persistence endpoint
					// (CLI: agora project qa-manifest set).
					r.Post("/qa-manifest/build", h.BuildProjectQAManifest)
					r.Put("/qa-manifest", h.SetProjectQAManifest)
					// Risk map — the module/blast-radius tiering the server now
					// glob-matches a pull request's changed files against
					// (docs/orchestration-upgrade-plan.md §A1.2). Read = any
					// member (it is the policy their changes are judged by);
					// write = owner/admin AND human-only, because the map
					// decides what an agent may merge without a person, and an
					// agent that can rewrite it can grant itself permission.
					r.Get("/risk-map", h.GetProjectRiskMap)
					r.With(handler.RequireHumanActor).Put("/risk-map", h.SetProjectRiskMap)
					// Design context is generated and reviewed, never edited as a
					// project settings blob. Only approved revisions reach runtime.
					r.Get("/design-context", h.GetProjectDesignContext)
					r.With(handler.RequireHumanActor).Put("/design-context", h.ProposeProjectDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-context/approve", h.ApproveProjectDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-context/reject", h.RejectProjectDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-context/sync", h.SyncProjectDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-context/audit", h.SyncProjectDesignAudit)
					// Installed-client aliases preserve the old transport contract but
					// inherit the new proposal/approval semantics.
					r.With(handler.RequireHumanActor).Put("/design-manifest", h.ProposeProjectDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-manifest/sync", h.SyncProjectDesignContext)
					r.With(handler.RequireHumanActor).Post("/design-audit", h.SyncProjectDesignAudit)
					// Per-project pipeline config — override the QA / sprint /
					// review / automation flags for THIS project's issues. Read =
					// any member; write = owner/admin, human-only (an agent must
					// not flip its own project's behavior mid-run).
					r.Get("/config", h.GetProjectConfig)
					// Per-project statuses (custom statuses on top of the
					// built-ins + Blocked/Cancelled visibility). Read = any
					// member; write = owner/admin, human-only.
					r.Get("/statuses", h.ListProjectStatuses)
					r.With(handler.RequireHumanActor).Post("/statuses", h.CreateProjectStatus)
					r.With(handler.RequireHumanActor).Put("/statuses/visibility", h.SetProjectStatusVisibility)
					r.With(handler.RequireHumanActor).Patch("/statuses/{statusId}", h.UpdateProjectStatus)
					r.With(handler.RequireHumanActor).Delete("/statuses/{statusId}", h.DeleteProjectStatus)
					r.With(handler.RequireHumanActor).Put("/config/{key}", h.SetProjectConfig)
					r.With(handler.RequireHumanActor).Delete("/config/{key}", h.ResetProjectConfig)
					// Per-developer standing dev servers ("preview per project →
					// per user"). Read = any member (the UI lists teammates'
					// boxes); write = SELF-only, human-only (an agent must not
					// repoint a developer's QA target mid-run).
					r.Get("/dev-servers", h.ListProjectDevServers)
					r.With(handler.RequireHumanActor).Put("/dev-servers/me", h.SetMyProjectDevServer)
					r.With(handler.RequireHumanActor).Delete("/dev-servers/me", h.DeleteMyProjectDevServer)
					// QA base scripts — the project's STANDING regression suite
					// (test cases with issue_id NULL, injected into every
					// run_qa / run_test_cases on the project's issues).
					r.Get("/test-cases", h.GetProjectTestCases)
					r.Post("/test-cases", h.CreateProjectTestCase)
					// Sprints — a cycle layer under a project.
					r.Get("/sprints", h.ListSprints)
					r.Post("/sprints", h.CreateSprint)
					// On-demand Bitrix re-sync for a Bitrix-linked project (pulls
					// new + changed tasks; stamps project.settings.bitrix_synced_at).
					r.Post("/bitrix/sync", h.SyncBitrixProject)
				})
			})

			// Settings → Labs: workspace-level experimental flags (QA-env
			// routing — the daemon-per-dev qa_dev_runtimes toggle).
			r.Get("/api/workspace-labs", h.GetWorkspaceLabs)
			r.Put("/api/workspace-labs", h.UpdateWorkspaceLabs)

			// Sprints — direct access by id (the project-scoped list/create
			// lives under /api/projects/{id}/sprints above).
			r.Route("/api/sprints", func(r chi.Router) {
				r.Get("/", h.ListWorkspaceSprints)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetSprintByID)
					r.Put("/", h.UpdateSprint)
					r.Delete("/", h.DeleteSprint)
					r.Get("/issues", h.ListSprintIssues)
					r.Post("/run-regression", h.RunSprintRegression)
				})
			})

			// Policy Agent — fleet watchdog (agent speed + stalled/failed/looping).
			r.Get("/api/policy/fleet-health", h.GetPolicyFleetHealth)

			// QA speed / regression metrics (the QA Metrics page).
			r.Get("/api/qa/metrics", h.GetQAMetrics)
			// Freshest qa_evidence verdict per in_review issue — the cockpit
			// rows' reason/provenance/age data (one call, keyed by issue id).
			r.Get("/api/qa/verdicts", h.ListQAVerdicts)
			// Sprint QA-readiness — per-active-sprint mergeable rollup + rows.
			r.Get("/api/qa/sprint-readiness", h.GetSprintReadiness)

			// Knowledge items — edit / approve / archive / delete by item id
			// (list/create are project-scoped above). Human-only mutations:
			// approving a proposed item IS the prompt-injection review gate,
			// so no agent may approve, edit, or purge items — including its
			// own proposals — via PAT or task token.
			r.Route("/api/knowledge-items/{itemId}", func(r chi.Router) {
				r.With(handler.RequireHumanActor).Patch("/", h.UpdateKnowledgeItem)
				r.With(handler.RequireHumanActor).Delete("/", h.DeleteKnowledgeItem)
			})

			// QA test cases — run + archive by case id (list/create are
			// issue-scoped, or project-scoped for standing base scripts).
			r.Route("/api/test-cases/{id}", func(r chi.Router) {
				// Run history (Phase 3) — the case's recent runs with their
				// identity (sha, session, timing, source).
				r.Get("/runs", h.GetTestCaseRuns)
				r.Post("/runs", h.CreateTestCaseRun)
				r.Post("/archive", h.ArchiveTestCaseHandler)
				r.With(handler.RequireHumanActor).Patch("/", h.UpdateTestCaseHandler)
			})

			// Squads
			r.Route("/api/squads", func(r chi.Router) {
				r.Get("/", h.ListSquads)
				r.With(handler.RequireHumanActor).Post("/", h.CreateSquad)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetSquad)
					r.With(handler.RequireHumanActor).Put("/", h.UpdateSquad)
					r.With(handler.RequireHumanActor).Delete("/", h.DeleteSquad)
					r.Get("/members", h.ListSquadMembers)
					r.Get("/members/status", h.ListSquadMemberStatus)
					r.With(handler.RequireHumanActor).Post("/members", h.AddSquadMember)
					r.With(handler.RequireHumanActor).Delete("/members", h.RemoveSquadMember)
					r.With(handler.RequireHumanActor).Patch("/members/role", h.UpdateSquadMemberRole)
					// Tailor: return a roster-aware orchestrator brief for the
					// squad's Instructions field (does not persist; the frontend
					// fills the editable textarea with it).
					r.Post("/suggest-instructions", h.SuggestSquadInstructions)
				})
			})

			// Squad leader evaluation (writes to activity_log)
			r.Post("/api/issues/{id}/squad-evaluated", h.RecordSquadLeaderEvaluation)

			// Autopilots
			// Automations: user-defined task-management flows (WHEN trigger IF
			// conditions THEN steps). The catalog + recipes routes sit BEFORE
			// /{id} so "catalog" and "recipes" are never parsed as an id.
			r.Route("/api/automations", func(r chi.Router) {
				r.Get("/", h.ListAutomations)
				// Writes are human-only (same reasoning as project config): an
				// agent must not author or flip a rule that dispatches agents,
				// moves statuses or reassigns issues — that would let a run
				// rewrite its own pipeline mid-flight. Reads stay open so agents
				// can inspect the rules that route them.
				r.With(handler.RequireHumanActor).Post("/", h.CreateAutomation)
				r.Get("/catalog", h.GetAutomationCatalog)
				r.Get("/recipes", h.ListAutomationRecipes)
				r.With(handler.RequireHumanActor).Post("/recipes/{key}/install", h.InstallAutomationRecipe)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetAutomation)
					r.With(handler.RequireHumanActor).Patch("/", h.UpdateAutomation)
					r.With(handler.RequireHumanActor).Delete("/", h.DeleteAutomation)
					r.With(handler.RequireHumanActor).Post("/enabled", h.SetAutomationEnabled)
					r.Get("/runs", h.ListAutomationRuns)
					r.With(handler.RequireHumanActor).Post("/runs/{runId}/rerun", h.RerunAutomationRun)
				})
			})

			r.Route("/api/autopilots", func(r chi.Router) {
				r.Get("/", h.ListAutopilots)
				r.Post("/", h.CreateAutopilot)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetAutopilot)
					r.Patch("/", h.UpdateAutopilot)
					r.Delete("/", h.DeleteAutopilot)
					r.Post("/trigger", h.TriggerAutopilot)
					// Where this autopilot's report will land. Resolved
					// server-side so the dialog and the sender cannot drift.
					r.Get("/telegram-destination", h.GetAutopilotTelegramDestination)
					r.Get("/runs", h.ListAutopilotRuns)
					r.Get("/runs/{runId}", h.GetAutopilotRun)
					r.Get("/deliveries", h.ListAutopilotDeliveries)
					r.Get("/deliveries/{deliveryId}", h.GetAutopilotDelivery)
					r.Post("/deliveries/{deliveryId}/replay", h.ReplayAutopilotDelivery)
					r.Post("/triggers", h.CreateAutopilotTrigger)
					r.Route("/triggers/{triggerId}", func(r chi.Router) {
						r.Patch("/", h.UpdateAutopilotTrigger)
						r.Delete("/", h.DeleteAutopilotTrigger)
						r.Post("/rotate-webhook-token", h.RotateAutopilotTriggerWebhookToken)
						r.Put("/signing-secret", h.SetAutopilotTriggerSigningSecret)
					})
				})
			})

			// Pins
			r.Route("/api/pins", func(r chi.Router) {
				r.Get("/", h.ListPins)
				r.Post("/", h.CreatePin)
				r.Put("/reorder", h.ReorderPins)
				r.Delete("/{itemType}/{itemId}", h.DeletePin)
			})

			// Attachments
			r.Get("/api/attachments/{id}", h.GetAttachmentByID)
			// /api/attachments/{id}/download is registered in the
			// outer Auth-only group above so it can be loaded as a
			// native <img>/<video> src without workspace headers
			// (MUL-3130). The handler self-resolves the workspace
			// from the attachment row.
			r.Get("/api/attachments/{id}/content", h.GetAttachmentContent)
			r.Delete("/api/attachments/{id}", h.DeleteAttachment)

			// Comments
			r.Route("/api/comments/{commentId}", func(r chi.Router) {
				r.Put("/", h.UpdateComment)
				r.Delete("/", h.DeleteComment)
				r.Post("/resolve", h.ResolveComment)
				r.Delete("/resolve", h.UnresolveComment)
				r.Post("/reactions", h.AddReaction)
				r.Delete("/reactions", h.RemoveReaction)
			})

			// Agents
			// What a RUNNING agent may do with its own bot. Deliberately under
			// /me: the acting agent is resolved from its task token, so an
			// agent cannot name a different agent's bot.
			r.Route("/api/agents/me/telegram", func(r chi.Router) {
				r.Get("/chats", h.ListAgentTelegramChats)
				r.Post("/send", h.SendAgentTelegramMessage)
				// Ask the room a question and poll for the answer. Split
				// rather than blocking: a decision takes minutes, and a held
				// request lets a proxy timeout decide the outcome.
				r.Post("/ask", h.AskAgentTelegramQuestion)
				r.Get("/questions/{id}", h.GetAgentTelegramQuestion)
			})

			r.Route("/api/agents", func(r chi.Router) {
				r.Get("/", h.ListAgents)
				r.Post("/", h.CreateAgent)
				// Agent templates: pre-configured instructions + skill refs.
				// Picking a template imports the referenced skills into the
				// workspace (find-or-create by name) and creates the agent
				// with the template's instructions in one transaction.
				r.Post("/from-template", h.CreateAgentFromTemplate)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetAgent)
					r.Put("/", h.UpdateAgent)
					r.Post("/archive", h.ArchiveAgent)
					r.Post("/restore", h.RestoreAgent)
					r.Post("/cancel-tasks", h.CancelAgentTasks)
					r.Get("/tasks", h.ListAgentTasks)
					r.Get("/skills", h.ListAgentSkills)
					r.Put("/skills", h.SetAgentSkills)
					// Per-agent Telegram bot, so the agent can speak in a group
					// under its own identity (see telegram_installation.go).
					r.Get("/telegram", h.GetAgentTelegramBot)
					r.With(handler.RequireHumanActor).Put("/telegram", h.InstallAgentTelegramBot)
					r.With(handler.RequireHumanActor).Delete("/telegram", h.DeleteAgentTelegramBot)
					r.With(handler.RequireHumanActor).Put("/telegram/access", h.SetAgentTelegramAccess)
					r.With(handler.RequireHumanActor).Post("/telegram/bind-link", h.CreateAgentTelegramBindLink)
					r.Post("/skills/add", h.AddAgentSkills)
					// Dedicated env-management endpoint. Owner/admin only;
					// agent actors are denied. Every reveal / write is
					// audited to activity_log. See MUL-2600 and
					// internal/handler/agent_env.go.
					r.Get("/env", h.GetAgentEnv)
					r.Put("/env", h.UpdateAgentEnv)
				})
			})

			// Agent templates catalog (browse + detail). The Create flow
			// lives under /api/agents/from-template above; this route is for
			// the picker UI to list available templates.
			r.Route("/api/agent-templates", func(r chi.Router) {
				r.Get("/", h.ListAgentTemplates)
				r.Get("/{slug}", h.GetAgentTemplate)
			})

			// Skills
			r.Route("/api/skills", func(r chi.Router) {
				r.Get("/", h.ListSkills)
				r.Post("/", h.CreateSkill)
				r.Get("/search", h.SearchSkills)
				r.Post("/import", h.ImportSkill)
				r.Route("/{id}", func(r chi.Router) {
					r.Get("/", h.GetSkill)
					r.Put("/", h.UpdateSkill)
					r.Delete("/", h.DeleteSkill)
					r.Get("/files", h.ListSkillFiles)
					r.Put("/files", h.UpsertSkillFile)
					r.Delete("/files/{fileId}", h.DeleteSkillFile)
				})
			})

			// Plugins — a plugin bundles skills + MCP connectors and installs
			// them onto agents as a unit (see internal/handler/plugin.go).
			r.Route("/api/plugins", func(r chi.Router) {
				r.Get("/", h.ListPlugins)
				r.Post("/", h.CreatePlugin)
				r.Route("/{id}", func(r chi.Router) {
					r.Delete("/", h.DeletePlugin)
					r.Post("/install", h.InstallPlugin)
					r.Post("/uninstall", h.UninstallPlugin)
				})
			})

			// Dashboard — workspace-wide token + run-time rollups for the
			// "/{slug}/dashboard" page. Optional ?project_id filter scopes
			// the rollup to a single project.
			r.Route("/api/dashboard", func(r chi.Router) {
				r.Get("/usage/daily", h.GetDashboardUsageDaily)
				r.Get("/usage/by-agent", h.GetDashboardUsageByAgent)
				r.Get("/agent-runtime", h.GetDashboardAgentRunTime)
				r.Get("/runtime/daily", h.GetDashboardRunTimeDaily)
			})

			// Runtimes
			r.Route("/api/runtimes", func(r chi.Router) {
				r.Get("/", h.ListAgentRuntimes)
				// Addressed by daemon_id (the machine), not runtimeId: one
				// daemon carries a runtime row per provider, and the web
				// folder picker targets the box. Returns the base its
				// /editor/fs/list listings go through.
				r.Get("/by-daemon/{daemonId}/browse", h.GetDaemonBrowseTarget)
				r.Route("/{runtimeId}", func(r chi.Router) {
					r.Patch("/", h.UpdateAgentRuntime)
					r.Get("/usage", h.GetRuntimeUsage)
					r.Get("/usage/by-agent", h.GetRuntimeUsageByAgent)
					r.Get("/usage/by-hour", h.GetRuntimeUsageByHour)
					r.Get("/activity", h.GetRuntimeTaskActivity)
					r.Post("/update", h.InitiateUpdate)
					r.Get("/update/{updateId}", h.GetUpdate)
					r.Post("/models", h.InitiateListModels)
					r.Get("/models/{requestId}", h.GetModelListRequest)
					r.Post("/local-skills", h.InitiateListLocalSkills)
					r.Get("/local-skills/{requestId}", h.GetLocalSkillListRequest)
					r.Post("/local-skills/import", h.InitiateImportLocalSkill)
					r.Get("/local-skills/import/{requestId}", h.GetLocalSkillImportRequest)
					r.Delete("/", h.DeleteAgentRuntime)
					// Cascade variant of DELETE: archive every active agent
					// bound to this runtime, cancel their tasks, then delete
					// the runtime — all in one transaction. Used by the
					// DeleteRuntimeDialog when the strict DELETE refused with
					// `runtime_has_active_agents` and the user confirmed the
					// cascade plan.
					r.Post("/archive-agents-and-delete", h.ArchiveAgentsAndDeleteRuntime)
				})
			})

			// Cloud Runtime fleet proxy. The remote service URL is configured
			// on SaaS API nodes only; self-hosted deployments return 503.
			r.Route("/api/cloud-runtime", func(r chi.Router) {
				r.Get("/", h.GetCloudRuntimeService)
				r.Get("/healthz", h.GetCloudRuntimeHealth)
				r.Get("/readyz", h.GetCloudRuntimeReady)
				r.Get("/nodes", h.ListCloudRuntimeNodes)
				r.Post("/nodes", h.CreateCloudRuntimeNode)
				r.Delete("/nodes", h.DeleteCloudRuntimeNode)
				r.Post("/nodes/start", h.StartCloudRuntimeNode)
				r.Post("/nodes/stop", h.StopCloudRuntimeNode)
				r.Post("/nodes/reboot", h.RebootCloudRuntimeNode)
				r.Post("/nodes/status", h.GetCloudRuntimeNodeStatus)
				r.Post("/nodes/exec", h.ExecCloudRuntimeNode)
			})

			// Tasks (user-facing, with ownership check)
			r.Post("/api/tasks/{taskId}/cancel", h.CancelTaskByUser)

			// Workspace-wide agent task snapshot for presence derivation:
			// every active task + each agent's most recent terminal task.
			r.Get("/api/agent-task-snapshot", h.ListWorkspaceAgentTaskSnapshot)

			// Workspace-wide daily agent activity (last 30d, anchored on
			// completed_at). Backs the Agents-list sparkline (trailing 7d
			// slice) AND the agent detail "Last 30 days" panel.
			r.Get("/api/agent-activity-30d", h.GetWorkspaceAgentActivity30d)

			// Workspace-wide 30-day run counts per agent for the Agents-list RUNS column.
			r.Get("/api/agent-run-counts", h.GetWorkspaceAgentRunCounts)

			r.Route("/api/chat/sessions", func(r chi.Router) {
				r.Post("/", h.CreateChatSession)
				r.Get("/", h.ListChatSessions)
				r.Route("/{sessionId}", func(r chi.Router) {
					r.Get("/", h.GetChatSession)
					r.Patch("/", h.UpdateChatSession)
					r.Delete("/", h.DeleteChatSession)
					r.Post("/messages", h.SendChatMessage)
					r.Get("/messages", h.ListChatMessages)
					r.Get("/messages/page", h.ListChatMessagesPage)
					r.Get("/pending-task", h.GetPendingChatTask)
					r.Post("/read", h.MarkChatSessionRead)
				})
			})
			r.Get("/api/chat/pending-tasks", h.ListPendingChatTasks)

			// Escalations — the human half of the decision queue. Reads are
			// workspace-scoped; resolve and cancel are RequireHumanActor for
			// the same reason review-decision is: a machine credential must
			// never answer a question that exists BECAUSE a machine could not
			// answer it, and an agent clearing its own escalation is just a
			// slower way of guessing.
			r.Route("/api/escalations", func(r chi.Router) {
				r.Get("/", h.ListWorkspaceEscalations)
				r.With(handler.RequireHumanActor).Post("/{escalationId}/resolve", h.ResolveEscalation)
				r.With(handler.RequireHumanActor).Post("/{escalationId}/cancel", h.CancelEscalation)
			})

			// Inbox
			r.Route("/api/inbox", func(r chi.Router) {
				r.Get("/", h.ListInbox)
				r.Get("/unread-count", h.CountUnreadInbox)
				r.Post("/mark-all-read", h.MarkAllInboxRead)
				r.Post("/archive-all", h.ArchiveAllInbox)
				r.Post("/archive-all-read", h.ArchiveAllReadInbox)
				r.Post("/archive-completed", h.ArchiveCompletedInbox)
				r.Post("/{id}/read", h.MarkInboxRead)
				r.Post("/{id}/archive", h.ArchiveInboxItem)
			})

			// Notification preferences
			r.Route("/api/notification-preferences", func(r chi.Router) {
				r.Get("/", h.GetNotificationPreferences)
				r.Put("/", h.UpdateNotificationPreferences)
			})
		})
	})

	return r, h
}

// buildLarkConnectorFactory wires the real WS long-conn connector
// that talks to /callback/ws/endpoint directly with app_id/app_secret.
// The connector wraps every read with a ctx-cancel watchdog so lease
// loss / shutdown breaks the blocking ReadMessage in bounded time —
// the invariant §4.4 leans on.
//
// If the endpoint fetcher fails to initialize (typically a malformed
// AGORA_LARK_CALLBACK_BASE_URL), we log and fall back to the
// NoopConnector so the lease / supervisor lifecycle still exercises
// against real DB rows. Inbound messages are silently dropped until
// the config is fixed; the boot log labels the mode "noop" so the
// degraded state is visible.
//
// Returns the factory plus a short label for the boot log: "ws" in
// the healthy case, "noop" in the fallback case.
func buildLarkConnectorFactory(installSvc *lark.InstallationService, apiClient lark.APIClient, queries *db.Queries, updater lark.IssueCardActions) (lark.ConnectorFactory, string) {
	endpointFetcher, err := lark.NewHTTPConnectionTokenFetcher(lark.HTTPConnectionTokenConfig{
		BaseURL: strings.TrimSpace(os.Getenv("AGORA_LARK_CALLBACK_BASE_URL")),
		Logger:  slog.Default(),
	})
	if err != nil {
		slog.Error("lark ws: endpoint fetcher init failed; falling back to noop", "error", err)
		return lark.NoopConnectorFactory(slog.Default()), "noop"
	}
	decoder := lark.NewLarkJSONFrameDecoder()
	dialer := lark.NewGorillaDialer()
	credsProvider := lark.CredentialsProviderFunc(func(ctx context.Context, inst db.LarkInstallation) (lark.InstallationCredentials, error) {
		secret, err := installSvc.DecryptAppSecret(inst)
		if err != nil {
			return lark.InstallationCredentials{}, err
		}
		creds := lark.InstallationCredentials{
			AppID:     inst.AppID,
			AppSecret: secret,
			Region:    lark.RegionOrDefault(inst.Region),
		}
		if inst.TenantKey.Valid {
			creds.TenantKey = inst.TenantKey.String
		}
		return creds, nil
	})
	// Inbound enricher: expands quoted replies / forwarded bundles AND
	// prefetches a window of surrounding group history (MUL-3084) into the
	// agent's body via the IM API before dispatch. It shares the
	// connector's resolved credentials and runs under the connector's
	// EnrichTimeout so it cannot overrun the Lark long-conn ACK budget.
	enricher := lark.NewInboundEnricher(apiClient, lark.InboundEnricherConfig{
		RecentContextSize: lark.DefaultRecentContextSize,
		Logger:            slog.Default(),
	})
	// Card actions: the production handler resolves the bound member, applies
	// the requested issue mutation (status change), and patches the card.
	// Optional — nil would drop card frames. The status change publishes the
	// canonical EventIssueUpdated so notify-out / Bitrix / WS all fire.
	cardActions := lark.NewIssueCardActionHandler(queries, updater, apiClient, credsProvider, slog.Default())
	conn, err := lark.NewWSLongConnConnector(lark.WSConnectorConfig{
		Dialer:              dialer,
		EndpointFetcher:     endpointFetcher,
		FrameDecoder:        decoder,
		Enricher:            enricher,
		CredentialsProvider: credsProvider,
		CardActions:         cardActions,
		Logger:              slog.Default(),
	})
	if err != nil {
		slog.Error("lark ws: connector init failed; falling back to noop", "error", err)
		return lark.NoopConnectorFactory(slog.Default()), "noop"
	}
	return func(_ db.LarkInstallation) (lark.EventConnector, error) {
		return conn, nil
	}, "ws-long-conn"
}

// membershipChecker implements realtime.MembershipChecker using database queries.
type membershipChecker struct {
	queries *db.Queries
}

func (mc *membershipChecker) IsMember(ctx context.Context, userID, workspaceID string) bool {
	_, err := mc.queries.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{
		UserID:      parseUUID(userID),
		WorkspaceID: parseUUID(workspaceID),
	})
	return err == nil
}

// patResolver implements realtime.PATResolver using database queries.
// patCache is shared with the Auth and DaemonAuth middlewares so a token
// revoke through any path invalidates the cache for all of them. Nil
// cache is supported and degrades to direct DB lookups.
type patResolver struct {
	queries *db.Queries
	cache   *auth.PATCache
}

func (pr *patResolver) ResolveToken(ctx context.Context, token string) (string, bool) {
	hash := auth.HashToken(token)

	if userID, ok := pr.cache.Get(ctx, hash); ok {
		return userID, true
	}

	pat, err := pr.queries.GetPersonalAccessTokenByHash(ctx, hash)
	if err != nil {
		return "", false
	}

	userID := util.UUIDToString(pat.UserID)

	var expiresAt time.Time
	if pat.ExpiresAt.Valid {
		expiresAt = pat.ExpiresAt.Time
	}
	pr.cache.Set(ctx, hash, userID, auth.TTLForExpiry(time.Now(), expiresAt))

	// Cache miss = first WS auth in this TTL window. Refresh last_used_at;
	// subsequent connects within the window skip the write.
	go pr.queries.UpdatePersonalAccessTokenLastUsed(context.Background(), pat.ID)

	return userID, true
}

// parseUUID is a thin alias for util.MustParseUUID. Call sites here are all
// internal round-trips of DB-sourced UUIDs (e.g. issue.ID, e.ActorID), so an
// invalid value indicates a programming error and should panic loudly.
func parseUUID(s string) pgtype.UUID {
	return util.MustParseUUID(s)
}

// optionalUUID returns a NULL pgtype.UUID for an empty string and otherwise
// behaves like parseUUID. Use this for actor IDs on events where the producer
// may legitimately be a "system" actor with no member/agent attribution
// (e.g. GitHub webhook auto-status sync) — the activity_log and inbox_item
// tables both allow actor_id to be NULL.
func optionalUUID(s string) pgtype.UUID {
	if s == "" {
		return pgtype.UUID{}
	}
	return util.MustParseUUID(s)
}

func splitAndTrim(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	res := make([]string, 0, len(parts))
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			res = append(res, trimmed)
		}
	}
	return res
}

func cloudRuntimeFleetURLFromEnv() string {
	if url := strings.TrimSpace(os.Getenv("AGORA_CLOUD_FLEET_URL")); url != "" {
		return url
	}
	return strings.TrimSpace(os.Getenv("AGORA_FLEET_URL"))
}
