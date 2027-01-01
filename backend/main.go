package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/enterprisewebservice/agent-office/backend/bootstrap"
	"github.com/enterprisewebservice/agent-office/backend/handlers"
	"github.com/enterprisewebservice/agent-office/backend/k8s"
	"github.com/enterprisewebservice/agent-office/backend/scaffolder"
)

func main() {
	log.Println("starting agent-office backend")

	// Initialize Kubernetes clients
	clients, err := k8s.InitClient()
	if err != nil {
		log.Fatalf("failed to initialize k8s client: %v", err)
	}
	log.Println("kubernetes client initialized")

	namespace := k8s.GetNamespace()
	log.Printf("operating in namespace: %s", namespace)

	// Create agent cache and start watcher goroutine
	cache := k8s.NewAgentCache()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go k8s.WatchAgentWorkstations(ctx, clients, namespace, cache)
	log.Println("started agentworkstation watcher")

	// Initialize scaffolder client and bootstrap default agent
	sc := scaffolder.NewClient()
	go bootstrap.EnsureOnboardingAgent(sc, namespace)

	// Initialize handlers
	agentHandlers := handlers.NewAgentHandlers(clients, namespace, cache)
	chatHandler := handlers.NewChatHandler(namespace, clients)
	claudeHandler := handlers.NewClaudeHandler(namespace, clients)
	codexHandler := handlers.NewCodexHandler(namespace, clients, cache)
	ttsHandler := handlers.NewTTSHandler(namespace, clients)

	// Daily test turn per Codex gateway (codex_turn.go): first ten minutes
	// after a start, then every 24h. Results feed the Dev Hub card and the
	// metrics port below, which the CodexGatewayTurnFailing alert watches.
	codexHandler.StartTurnProbes(ctx, 10*time.Minute, 24*time.Hour)

	// Metrics on their own port, never behind the public Route.
	metricsMux := http.NewServeMux()
	metricsMux.HandleFunc("GET /metrics", codexHandler.Metrics)
	go func() {
		addr := os.Getenv("METRICS_ADDR")
		if addr == "" {
			addr = ":9090"
		}
		log.Printf("metrics listening on %s", addr)
		if err := http.ListenAndServe(addr, metricsMux); err != nil {
			log.Printf("metrics server error: %v", err)
		}
	}()

	// Set up routes using Go 1.22 path patterns
	mux := http.NewServeMux()

	// Health check
	mux.HandleFunc("GET /healthz", handlers.HealthHandler)

	// Agent CRUD
	mux.HandleFunc("GET /api/agents", agentHandlers.ListAgents)
	mux.HandleFunc("GET /api/agents/{name}", agentHandlers.GetAgent)
	mux.HandleFunc("POST /api/agents", agentHandlers.CreateAgent)
	mux.HandleFunc("DELETE /api/agents/{name}", agentHandlers.DeleteAgent)

	// WebSocket chat
	mux.HandleFunc("GET /api/agents/{name}/chat", chatHandler.HandleChat)
	mux.HandleFunc("GET /api/agents/{name}/session", chatHandler.HandleSessionState)
	mux.HandleFunc("POST /api/agents/{name}/session/fresh", chatHandler.HandleFreshSession)
	mux.HandleFunc("POST /api/agents/{name}/session/reset", chatHandler.HandleResetSessions)

	// Claude subscription
	mux.HandleFunc("GET /api/claude/status", claudeHandler.GetStatus)
	mux.HandleFunc("POST /api/claude/credentials", claudeHandler.UpdateCredentials)
	mux.HandleFunc("POST /api/claude/auth/start", claudeHandler.StartAuth)
	mux.HandleFunc("POST /api/claude/auth/exchange", claudeHandler.ExchangeCode)

	// OpenAI Codex subscription
	mux.HandleFunc("GET /api/codex/status", codexHandler.GetStatus)
	mux.HandleFunc("POST /api/codex/credentials", codexHandler.UpdateCredentials)

	// Codex auth health — live-verified status (JWT expiry, refresh-token
	// probe, per-gateway agent auth). /codex-auth/status is the path the
	// RHDH codex-reauth-ui proxy entry rewrites to; the /api alias is for
	// direct use.
	mux.HandleFunc("GET /codex-auth/status", codexHandler.GetAuthHealth)
	mux.HandleFunc("GET /api/codex/health", codexHandler.GetAuthHealth)
	// Re-authenticate for gateways that keep their own sign-ins
	// (codex_signin.go). Reached through Dev Hub's proxy, which asks for a
	// signed-in user; the NetworkPolicy agent-office-server keeps every other
	// caller out.
	mux.HandleFunc("POST /codex-auth/gateways/{gateway}/signin", codexHandler.StartGatewaySignIn)
	mux.HandleFunc("GET /codex-auth/gateways/{gateway}/signin/{id}", codexHandler.GatewaySignInState)

	// OpenAI voice output
	mux.HandleFunc("POST /api/tts", ttsHandler.Synthesize)

	// Routers
	mux.HandleFunc("GET /api/routers", agentHandlers.ListRouters)

	// Governance map — enriched per-agent view used by the Map page.
	// Includes pod image / digest, gitops repo URL, and the catalog-info
	// "Open in Dev Spaces" link so operators can update agents without
	// leaving the UI.
	mux.HandleFunc("GET /api/governance/agents", agentHandlers.GetGovernanceAgents)

	// Serve static frontend files with SPA fallback
	staticDir := "/app/static/"
	if dir := os.Getenv("STATIC_DIR"); dir != "" {
		staticDir = dir
	}
	mux.Handle("/", spaHandler(staticDir))

	// Wrap with CORS middleware
	handler := corsMiddleware(mux)

	server := &http.Server{
		Addr:         ":8080",
		Handler:      handler,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 120 * time.Second, // Long timeout for chat/websocket
		IdleTimeout:  60 * time.Second,
	}

	// Graceful shutdown
	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		log.Println("received shutdown signal")
		cancel()

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()

		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("server shutdown error: %v", err)
		}
	}()

	log.Printf("server listening on :8080")
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("server error: %v", err)
	}

	log.Println("server stopped")
}

// spaHandler serves static files and falls back to index.html for SPA routing.
func spaHandler(staticDir string) http.Handler {
	fs := http.Dir(staticDir)
	fileServer := http.FileServer(fs)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Try to serve the file directly
		f, err := fs.Open(r.URL.Path)
		if err != nil {
			// File not found — serve index.html for SPA client-side routing
			http.ServeFile(w, r, staticDir+"index.html")
			return
		}
		f.Close()
		fileServer.ServeHTTP(w, r)
	})
}

// corsMiddleware adds CORS headers for development use.
func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}
