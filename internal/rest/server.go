package rest

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sirupsen/logrus"

	"github.com/geekychris/godns/internal/config"
	"github.com/geekychris/godns/internal/metrics"
	"github.com/geekychris/godns/plugins/memory"
)

// Server represents the REST API server interface
type Server interface {
	Start() error
	Stop() error
}

// RESTServer implements the Server interface
type RESTServer struct {
	config       *config.Config
	logger       *logrus.Logger
	memoryPlugin *memory.MemoryPlugin
	httpServer   *http.Server
	router       *mux.Router
}

// NewServer creates a new REST API server
func NewServer(cfg *config.Config, logger *logrus.Logger, memoryPlugin *memory.MemoryPlugin, m *metrics.Metrics) Server {
	logger.Debug("Creating new REST API server")

	router := mux.NewRouter()

	server := &RESTServer{
		config:       cfg,
		logger:       logger,
		memoryPlugin: memoryPlugin,
		router:       router,
	}

	// Create and register the handler
	handler := NewHandler(logger, memoryPlugin)
	handler.RegisterRoutes(router)

	// Expose Prometheus metrics
	router.Handle("/metrics", promhttp.HandlerFor(m.Registry(), promhttp.HandlerOpts{})).Methods(http.MethodGet)

	// Set up middleware
	router.Use(server.loggingMiddleware)
	router.Use(server.authMiddleware)

	if cfg.REST.AuthToken == "" {
		logger.Warn("rest.auth_token is not set: REST write requests (PUT/DELETE) will be refused; set rest.auth_token or GODNS_REST_TOKEN to enable them")
	}

	// Create HTTP server
	addr := fmt.Sprintf("%s:%d", cfg.REST.Address, cfg.REST.Port)
	server.httpServer = &http.Server{
		Addr:         addr,
		Handler:      router,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 15 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Verify memory plugin is available
	if memoryPlugin == nil {
		logger.Warn("Memory plugin is nil, REST API will have limited functionality")
	} else {
		logger.Debug("Memory plugin is available for REST API")
	}

	logger.Debugf("REST API server initialized with address: %s", addr)

	return server
}

// Start starts the REST API server
func (s *RESTServer) Start() error {
	if !s.config.REST.Enabled {
		s.logger.Info("REST API is disabled, not starting server")
		return nil
	}

	if s.httpServer == nil {
		return fmt.Errorf("HTTP server not initialized")
	}

	s.logger.Infof("Starting REST API server on %s", s.httpServer.Addr)

	// Start the server
	if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		s.logger.Errorf("Failed to start REST API server: %v", err)
		return fmt.Errorf("error starting REST API server: %v", err)
	}

	return nil
}

// Stop stops the REST API server
func (s *RESTServer) Stop() error {
	if s.httpServer != nil {
		s.logger.Info("Stopping REST API server")

		// Create a deadline to wait for current connections to complete
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		return s.httpServer.Shutdown(ctx)
	}

	return nil
}

// loggingMiddleware logs HTTP requests
func (s *RESTServer) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()

		// Call the next handler
		next.ServeHTTP(w, r)

		// Log request details
		s.logger.WithFields(logrus.Fields{
			"method":   r.Method,
			"path":     r.URL.Path,
			"remote":   r.RemoteAddr,
			"duration": time.Since(start),
		}).Debug("REST API request")
	})
}

// authMiddleware requires a valid bearer token for every method that is not
// a read (GET/HEAD/OPTIONS). It fails closed: with no token configured,
// writes are refused outright. The token is never logged.
func (s *RESTServer) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}

		want := s.config.REST.AuthToken
		if want == "" {
			s.writeAuthError(w, http.StatusForbidden, "writes are disabled: no REST auth token configured")
			return
		}

		got, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok || !tokensEqual(got, want) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="godns"`)
			s.logger.WithFields(logrus.Fields{"method": r.Method, "path": r.URL.Path, "remote": r.RemoteAddr}).
				Warn("REST API: rejected write with missing or invalid bearer token")
			s.writeAuthError(w, http.StatusUnauthorized, "missing or invalid bearer token")
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *RESTServer) writeAuthError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(ErrorResponse{Error: msg})
}

// bearerToken extracts the token from an "Authorization: Bearer <token>" header.
func bearerToken(header string) (string, bool) {
	const prefix = "bearer "
	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return "", false
	}
	return strings.TrimSpace(header[len(prefix):]), true
}

// tokensEqual compares tokens in constant time (hashing equalises length).
func tokensEqual(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}
