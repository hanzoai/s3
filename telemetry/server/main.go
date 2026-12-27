package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"hanzo.ai/s3/telemetry/server/api"
	"hanzo.ai/s3/telemetry/server/dashboard"
	"hanzo.ai/s3/telemetry/server/storage"
)

var (
	port            = flag.Int("port", 8080, "HTTP server port")
	zapPort         = flag.Int("zap-port", 0, "Pure-PQ mTLS 1.3 ZAP server port for HanzoTelemetry (0 disables)")
	zapCert         = flag.String("zap-cert", "", "Path to ML-DSA-65 server certificate for ZAP listener (defaults to /etc/hanzo/pq-zap-tls/tls.crt)")
	zapKey          = flag.String("zap-key", "", "Path to ML-DSA-65 server private key for ZAP listener (defaults to /etc/hanzo/pq-zap-tls/tls.key)")
	zapCA           = flag.String("zap-ca", "", "Path to ML-DSA-65/87 CA bundle for ZAP mTLS (defaults to /etc/hanzo/pq-zap-tls/ca.crt)")
	enableCORS      = flag.Bool("cors", true, "Enable CORS for dashboard")
	logRequests     = flag.Bool("log", true, "Log incoming requests")
	enableDashboard = flag.Bool("dashboard", true, "Enable built-in dashboard (optional when using Grafana)")
	cleanupInterval = flag.Duration("cleanup", 24*time.Hour, "Cleanup interval for old instances")
	maxInstanceAge  = flag.Duration("max-age", 30*24*time.Hour, "Maximum age for instances before cleanup")
)

func main() {
	flag.Parse()

	// Create Prometheus storage instance
	store := storage.NewPrometheusStorage()

	// Start cleanup routine
	go func() {
		ticker := time.NewTicker(*cleanupInterval)
		defer ticker.Stop()
		for range ticker.C {
			store.CleanupOldInstances(*maxInstanceAge)
		}
	}()

	// Setup HTTP handlers
	mux := http.NewServeMux()

	// Prometheus metrics endpoint
	mux.Handle("/metrics", promhttp.Handler())

	// API endpoints
	apiHandler := api.NewHandler(store)
	mux.HandleFunc("/v1/collect", corsMiddleware(logMiddleware(apiHandler.CollectTelemetry)))
	mux.HandleFunc("/v1/stats", corsMiddleware(logMiddleware(apiHandler.GetStats)))
	mux.HandleFunc("/v1/instances", corsMiddleware(logMiddleware(apiHandler.GetInstances)))
	mux.HandleFunc("/v1/metrics", corsMiddleware(logMiddleware(apiHandler.GetMetrics)))

	// Optional Pure-PQ mTLS 1.3 ZAP listener for internal cluster telemetry
	if *zapPort > 0 {
		tlsCfg, err := api.LoadPurePQServerTLSConfig(*zapCert, *zapKey, *zapCA)
		if err != nil {
			log.Fatalf("Pure-PQ ZAP telemetry listener refused (fail-closed): %v", err)
		}
		zapAddr := fmt.Sprintf(":%d", *zapPort)
		zapSrv, err := api.ServeZAPPurePQ(zapAddr, apiHandler, tlsCfg)
		if err != nil {
			log.Fatalf("Pure-PQ ZAP telemetry listener failed on %s: %v", zapAddr, err)
		}
		defer zapSrv.Close()
		log.Printf("Serving HanzoTelemetry over Pure-PQ mTLS 1.3 (MLKEM1024 + ML-DSA-65) ZAP on %s", zapAddr)
	}

	// Dashboard (optional)
	if *enableDashboard {
		dashboardHandler := dashboard.NewHandler()
		mux.HandleFunc("/", corsMiddleware(dashboardHandler.ServeIndex))
		mux.HandleFunc("/dashboard", corsMiddleware(dashboardHandler.ServeIndex))
		mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.Dir("./static"))))
	}

	// Health check
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"status": "ok",
			"time":   time.Now().UTC().Format(time.RFC3339),
		})
	})

	addr := fmt.Sprintf(":%d", *port)
	log.Printf("Starting telemetry server on %s", addr)
	log.Printf("Prometheus metrics: http://localhost%s/metrics", addr)
	if *enableDashboard {
		log.Printf("Dashboard: http://localhost%s/dashboard", addr)
	}
	log.Printf("Cleanup interval: %v, Max instance age: %v", *cleanupInterval, *maxInstanceAge)

	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

func corsMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if *enableCORS {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		}

		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusOK)
			return
		}

		next(w, r)
	}
}

func logMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if *logRequests {
			start := time.Now()
			next(w, r)
			log.Printf("%s %s %s %v", r.Method, r.URL.Path, r.RemoteAddr, time.Since(start))
		} else {
			next(w, r)
		}
	}
}
