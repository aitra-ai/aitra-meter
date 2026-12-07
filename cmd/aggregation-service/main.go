package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	measurementv1 "github.com/aitra-ai/aitra-meter/api/proto/measurement/v1"
	"github.com/aitra-ai/aitra-meter/internal/aggregation"
	"github.com/aitra-ai/aitra-meter/internal/aggregation/carbon"
	"github.com/aitra-ai/aitra-meter/internal/export/otlp"
	k8slookup "github.com/aitra-ai/aitra-meter/internal/k8s"
	"github.com/aitra-ai/aitra-meter/internal/storage"

	// storage backends — blank imports trigger init() registration.
	// sqlite backend added in feat(storage): SQLite backend PR.
	_ "github.com/aitra-ai/aitra-meter/internal/storage/memory"
	_ "github.com/aitra-ai/aitra-meter/internal/storage/sqlite"
)

func main() {
	metricsAddr := flag.String("metrics-addr", ":8080", "Prometheus metrics and API listen address")
	grpcAddr := flag.String("grpc-addr", ":9091", "gRPC listen address for measurement agents")
	clusterName := flag.String("cluster", "", "Cluster name (required)")
	kubeconfig := flag.String("kubeconfig", "", "Path to kubeconfig (empty = in-cluster)")
	logLevel := flag.String("log-level", "info", "Log level: debug | info | warn | error")
	otlpEndpoint := flag.String("otlp-endpoint", envStr("OTLP_ENDPOINT", ""), "OTLP gRPC endpoint (host:port, no scheme) for gen_ai.infrastructure.energy.* metric export (empty = off)")
	otlpInsecure := flag.Bool("otlp-insecure", envBool("OTLP_INSECURE", false), "Disable TLS on the OTLP connection (for in-cluster collectors without TLS)")

	costPerKWh := flag.Float64("electricity-cost-per-kwh", envFloat("ELECTRICITY_COST_PER_KWH", 0), "Electricity cost USD/kWh for cost derivation (0 = off)")
	gridGCO2 := flag.Float64("grid-gco2-per-kwh", envFloat("GRID_GCO2_PER_KWH", 0), "Grid carbon intensity gCO2/kWh for carbon derivation (0 = off)")
	carbonSource := flag.String("carbon-source", envStr("CARBON_SOURCE", "manual"), "carbon_source metric label")
	costSource := flag.String("cost-source", envStr("COST_SOURCE", "manual"), "cost_source metric label")
	gridZone := envStr("GRID_ZONE", "")
	electricityMapsZoneFlag := flag.String("electricity-maps-zone", envStr("ELECTRICITY_MAPS_ZONE", gridZone), "ElectricityMaps grid zone identifier (e.g. US-CAL-CISO, IN-KA; defaults to GRID_ZONE)")
	flag.Parse()

	carbonCfg := resolveCarbonConfig(
		*carbonSource,
		gridZone,
		*electricityMapsZoneFlag,
		os.Getenv("WATTTIME_REGION"),
		os.Getenv("ELECTRICITY_MAPS_API_TOKEN"),
		os.Getenv("WATTTIME_USERNAME"),
		os.Getenv("WATTTIME_PASSWORD"),
	)

	if *clusterName == "" {
		*clusterName = os.Getenv("CLUSTER_NAME")
	}

	log := newLogger(*logLevel)
	defer log.Sync() //nolint:errcheck

	log.Info("starting aggregation service",
		zap.String("cluster", *clusterName),
		zap.String("metrics_addr", *metricsAddr),
		zap.String("grpc_addr", *grpcAddr),
	)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// --- storage backend ---------------------------------------------------
	// Default is "sqlite" once the SQLite backend is implemented.
	// Until then, "memory" is used — data is not persisted across restarts.
	backendName := os.Getenv("STORAGE_BACKEND")
	if backendName == "" {
		backendName = "memory"
	}
	backend, err := storage.New(backendName, map[string]string{
		"path": os.Getenv("SQLITE_PATH"),
	})
	if err != nil {
		log.Warn("storage backend init failed — falling back to memory (no persistence)",
			zap.String("backend", backendName),
			zap.Error(err),
		)
		backend, _ = storage.New("memory", nil)
	} else {
		log.Info("storage backend ready", zap.String("backend", backendName))
	}
	defer backend.Close() //nolint:errcheck

	// --- Kubernetes client -------------------------------------------------
	k8sClient, err := buildK8sClient(*kubeconfig)
	if err != nil {
		log.Fatal("kubernetes client init failed", zap.Error(err))
	}

	// --- aggregation loop --------------------------------------------------
	loop := aggregation.NewLoop(
		*clusterName,
		aggregation.NewResolver(k8slookup.NewPodMetaLookup(k8sClient), aggregation.PolicyConfig{}),
		aggregation.NewCalibrationTableFromMap(nil),
		k8slookup.NewNodeHardwareLookup(k8sClient),
		backend,
		aggregation.SiteParams{
			ElectricityCostPerKWh: *costPerKWh,
			GridGCO2PerKWh:        *gridGCO2,
			CarbonSource:          carbonCfg.effectiveCarbonSource,
			CostSource:            *costSource,
			GridZone:              carbonCfg.effectiveZone,
		},
	)

	// --- Live grid carbon intensity ---------------------------------------
	switch {
	case carbonCfg.pollerEnabled && carbonCfg.provider == "electricitymaps":
		provider := carbon.NewElectricityMapsClient(carbonCfg.electricityMapsZone, carbonCfg.electricityMapsToken, nil)
		carbonManager := carbon.NewManager(provider, *gridGCO2, time.Hour, 5*time.Minute)
		loop.SetCarbonIntensitySource(carbonManager)
		go carbonManager.Start(ctx)
		log.Info("live grid carbon intensity poller enabled",
			zap.String("provider", "electricitymaps"),
			zap.String("grid_zone", carbonCfg.electricityMapsZone),
		)
	case carbonCfg.pollerEnabled && carbonCfg.provider == "watttime":
		provider := carbon.NewWattTimeClient(carbonCfg.wattTimeUsername, carbonCfg.wattTimePassword, carbonCfg.wattTimeRegion, nil)
		carbonManager := carbon.NewManager(provider, *gridGCO2, time.Hour, 5*time.Minute)
		loop.SetCarbonIntensitySource(carbonManager)
		go carbonManager.Start(ctx)
		log.Info("live grid carbon intensity poller enabled",
			zap.String("provider", "watttime"),
			zap.String("region", carbonCfg.wattTimeRegion),
		)
	case carbonCfg.incompleteReason == "incomplete_electricitymaps":
		log.Warn("electricitymaps carbon source enabled with incomplete config; skipping live poller and using static fallback",
			zap.Bool("has_zone", carbonCfg.electricityMapsZone != ""),
			zap.Bool("has_token", carbonCfg.electricityMapsToken != ""),
		)
	case carbonCfg.incompleteReason == "incomplete_watttime":
		log.Warn("watttime carbon source enabled with incomplete config; skipping live poller and using static fallback",
			zap.Bool("has_username", carbonCfg.wattTimeUsername != ""),
			zap.Bool("has_password", carbonCfg.wattTimePassword != ""),
			zap.Bool("has_region", carbonCfg.wattTimeRegion != ""),
		)
	case carbonCfg.incompleteReason == "unrecognized":
		log.Warn("unrecognized --carbon-source; using static fallback",
			zap.String("carbon_source", *carbonSource),
		)
	}

	// --- OTLP export (optional) --------------------------------------------
	if err := attachOTLP(ctx, loop, otlp.Config{
		Endpoint:    *otlpEndpoint,
		ClusterName: *clusterName,
		Insecure:    *otlpInsecure,
	}, log); err != nil {
		log.Fatal("OTLP exporter init failed", zap.String("endpoint", *otlpEndpoint), zap.Error(err))
	}

	// --- gRPC server -------------------------------------------------------
	lis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		log.Fatal("gRPC listen failed", zap.String("addr", *grpcAddr), zap.Error(err))
	}
	grpcSrv := grpc.NewServer()
	measurementv1.RegisterMeasurementServiceServer(grpcSrv, loop)
	go func() {
		log.Info("gRPC server listening", zap.String("addr", *grpcAddr))
		if err := grpcSrv.Serve(lis); err != nil {
			log.Error("gRPC server stopped", zap.Error(err))
		}
	}()

	// --- HTTP server (metrics + health + API) ------------------------------
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})

	// GET /api/v1/namespaces?from=<RFC3339>&to=<RFC3339>&pue=<float>
	mux.HandleFunc("/api/v1/namespaces", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		from, err := time.Parse(time.RFC3339, q.Get("from"))
		if err != nil {
			from = time.Now().AddDate(0, 0, -30)
		}
		to, err := time.Parse(time.RFC3339, q.Get("to"))
		if err != nil {
			to = time.Now()
		}
		pue, err := strconv.ParseFloat(q.Get("pue"), 64)
		if err != nil || pue <= 0 {
			pue = 1.0
		}

		charges, err := backend.QueryChargeback(r.Context(), storage.ChargebackQuery{
			Cluster: *clusterName,
			From:    from,
			To:      to,
			PUE:     pue,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"namespaces": charges})
	})

	httpSrv := &http.Server{Addr: *metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Info("metrics server listening", zap.String("addr", *metricsAddr))
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal("metrics server error", zap.Error(err))
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	grpcSrv.GracefulStop()
	_ = httpSrv.Shutdown(context.Background())
	if loop.OTLPExporter != nil {
		// Bounded so an unreachable collector cannot hang shutdown.
		flushCtx, flushCancel := context.WithTimeout(context.Background(), otlpShutdownTimeout)
		defer flushCancel()
		if err := loop.OTLPExporter.Shutdown(flushCtx); err != nil {
			log.Warn("OTLP exporter shutdown failed — last metrics may not have been flushed", zap.Error(err))
		}
	}
}

// otlpShutdownTimeout bounds the final OTLP flush on shutdown.
const otlpShutdownTimeout = 5 * time.Second

// attachOTLP sets loop.OTLPExporter when cfg.Endpoint is non-empty, and is a
// no-op otherwise. A malformed endpoint is an error: the OTLP client connects
// lazily, so it would otherwise start cleanly and never export. The caller
// shuts the exporter down.
func attachOTLP(ctx context.Context, loop *aggregation.Loop, cfg otlp.Config, log *zap.Logger) error {
	if cfg.Endpoint == "" {
		return nil
	}
	if err := validateOTLPEndpoint(cfg.Endpoint); err != nil {
		return err
	}
	exp, err := otlp.New(ctx, cfg)
	if err != nil {
		return err
	}
	loop.OTLPExporter = exp
	log.Info("OTLP export enabled",
		zap.String("endpoint", cfg.Endpoint),
		zap.Bool("insecure", cfg.Insecure),
	)
	return nil
}

// validateOTLPEndpoint checks that endpoint is a host:port pair, the form the
// OTLP gRPC client expects. It rejects URLs such as http://collector:4317 and
// ports that are not a number in 1-65535. Resolving the host is left to gRPC.
func validateOTLPEndpoint(endpoint string) error {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return fmt.Errorf("otlp endpoint %q: want host:port without a scheme: %w", endpoint, err)
	}
	// A URL without a port, such as http://collector, splits into host "http"
	// and port "//collector", so the port check is what rejects it.
	portNum, err := strconv.ParseUint(port, 10, 16)
	if host == "" || err != nil || portNum == 0 {
		return fmt.Errorf("otlp endpoint %q: want host:port with a numeric port and no scheme", endpoint)
	}
	return nil
}

func newLogger(level string) *zap.Logger {
	cfg := zap.NewProductionConfig()
	_ = cfg.Level.UnmarshalText([]byte(level))
	l, _ := cfg.Build()
	return l
}

// envStr returns the environment variable value or def when unset/empty.
func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envFloat parses a float environment variable, returning def when unset or invalid.
func envFloat(key string, def float64) float64 {
	if v := os.Getenv(key); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

// envBool parses a boolean environment variable, returning def when unset or invalid.
func envBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return def
}

func buildK8sClient(kubeconfigPath string) (kubernetes.Interface, error) {
	var restCfg *rest.Config
	var err error
	if kubeconfigPath != "" {
		restCfg, err = clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	} else {
		restCfg, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("kubernetes config: %w", err)
	}
	return kubernetes.NewForConfig(restCfg)
}

type carbonRuntimeConfig struct {
	effectiveZone         string
	effectiveCarbonSource string
	pollerEnabled         bool
	provider              string
	electricityMapsZone   string
	electricityMapsToken  string
	wattTimeUsername      string
	wattTimePassword      string
	wattTimeRegion        string
	incompleteReason      string
}

func resolveCarbonConfig(
	requestedSource, gridZone, electricityMapsZoneFlag, wattTimeRegionEnv,
	electricityMapsToken, wattTimeUsername, wattTimePassword string,
) carbonRuntimeConfig {
	emZone := electricityMapsZoneFlag
	if emZone == "" {
		emZone = gridZone
	}
	wtRegion := wattTimeRegionEnv
	if wtRegion == "" {
		wtRegion = gridZone
	}

	cfg := carbonRuntimeConfig{
		effectiveZone:         gridZone,
		effectiveCarbonSource: requestedSource,
		electricityMapsZone:   emZone,
		electricityMapsToken:  electricityMapsToken,
		wattTimeUsername:      wattTimeUsername,
		wattTimePassword:      wattTimePassword,
		wattTimeRegion:        wtRegion,
	}

	switch requestedSource {
	case "electricitymaps":
		cfg.effectiveZone = emZone
		if emZone == "" || electricityMapsToken == "" {
			cfg.effectiveCarbonSource = "static"
			cfg.incompleteReason = "incomplete_electricitymaps"
			return cfg
		}
		cfg.pollerEnabled = true
		cfg.provider = "electricitymaps"
	case "watttime":
		cfg.effectiveZone = wtRegion
		if wtRegion == "" || wattTimeUsername == "" || wattTimePassword == "" {
			cfg.effectiveCarbonSource = "static"
			cfg.incompleteReason = "incomplete_watttime"
			return cfg
		}
		cfg.pollerEnabled = true
		cfg.provider = "watttime"
	case "static", "manual", "":
		// Static/manual fallback configured via --grid-gco2-per-kwh.
	default:
		cfg.effectiveCarbonSource = "static"
		cfg.incompleteReason = "unrecognized"
	}
	return cfg
}
