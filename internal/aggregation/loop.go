package aggregation

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/aitra-ai/aitra-meter/internal/export/otlp"

	measurementv1 "github.com/aitra-ai/aitra-meter/api/proto/measurement/v1"
	"github.com/aitra-ai/aitra-meter/internal/aggregation/carbon"
	"github.com/aitra-ai/aitra-meter/internal/metrics"
	"github.com/aitra-ai/aitra-meter/internal/model"
	"github.com/aitra-ai/aitra-meter/internal/storage"
)

// MeasurementRecord is a type alias for model.MeasurementRecord.
// All code in this package (including tests) may use the unqualified name.
type MeasurementRecord = model.MeasurementRecord

// NodeHardware resolves the GPU tier label for a Kubernetes node.
// The real implementation reads the node label "gpu" via client-go;
// tests use a stub.
type NodeHardware interface {
	Hardware(ctx context.Context, node string) string
}

// CarbonIntensitySource provides the latest cached carbon intensity.
type CarbonIntensitySource interface {
	Current() carbon.Reading
}

// Loop implements measurementv1.MeasurementServiceServer.
// It is the central computation hub: for each WindowReport it resolves
// attribution, computes J/token, updates the CV tracker, writes Prometheus
// metrics, and enqueues a storage record.
//
// Loop is safe for concurrent use.
type Loop struct {
	measurementv1.UnimplementedMeasurementServiceServer

	cluster     string
	resolver    *Resolver
	calibration *CalibrationTable
	hardware    NodeHardware
	writer      storage.RecordWriter

	site                  SiteParams
	carbonIntensitySource CarbonIntensitySource

	mu             sync.Mutex
	cvByKey        map[string]*CVTracker      // key: node+"\x00"+modelName
	servingByNode  map[string]*servingTracker // key: node
	lastGridSource string
	lastCO2Source  map[string]string // key: ns+"\x00"+workload+"\x00"+model+"\x00"+hw -> carbon_source
	warnNoZoneOnce sync.Once

	// OTLPExporter is optional. When non-nil, each window is also emitted
	// via OTLP to an OpenTelemetry Collector.
	OTLPExporter *otlp.Exporter
}

// NewLoop creates a Loop. All arguments must be non-nil.
func NewLoop(
	cluster string,
	resolver *Resolver,
	cal *CalibrationTable,
	hw NodeHardware,
	writer storage.RecordWriter,
	site SiteParams,
) *Loop {
	return &Loop{
		cluster:       cluster,
		resolver:      resolver,
		calibration:   cal,
		hardware:      hw,
		writer:        writer,
		site:          site,
		cvByKey:       make(map[string]*CVTracker),
		servingByNode: make(map[string]*servingTracker),
		lastCO2Source: make(map[string]string),
	}
}

// SetCarbonIntensitySource attaches the live carbon intensity cache.
// Call this before starting the aggregation service.
func (l *Loop) SetCarbonIntensitySource(source CarbonIntensitySource) {
	if source != nil && (l.site.CarbonSource == "" || l.site.CarbonSource == "manual" || l.site.CarbonSource == "static") {
		if setter, ok := source.(interface{ SetFallbackSource(string) }); ok {
			setter.SetFallbackSource(l.site.carbonSourceLabel())
		}
	}
	l.carbonIntensitySource = source
}

// ReportWindow implements measurementv1.MeasurementServiceServer.
// It accepts a window report, computes J/token, and writes metrics + record.
// Zero-output-token (idle) windows are not aggregated (accepted=false) but still
// update the per-node idle-power and serving-utilization metrics. Serving windows
// are accepted even when flagged unstable — the unstable flag is recorded in the
// storage record and the Prometheus CV gauge.
func (l *Loop) ReportWindow(
	ctx context.Context,
	w *measurementv1.WindowReport,
) (*measurementv1.WindowAck, error) {
	// --- serving / idle tracking (every window, issue #40) -----------------
	// Residual report from a per-model agent: the energy/power of GPUs not
	// allocated to any pod — the node's true idle power while models serve.
	// It must not influence the serving ratio (it is not a model window).
	if w.ModelName == model.ResidualModelName {
		if w.PowerWatts > 0 {
			metrics.IdlePowerWatts.WithLabelValues(w.Node).Set(w.PowerWatts)
			metrics.GPUPowerWatts.WithLabelValues(w.Node, "idle").Set(w.PowerWatts)
			// Per-model agents split power across series; drop the whole-node
			// series so per-node sums aren't double counted.
			metrics.GPUPowerWatts.DeleteLabelValues(w.Node, "all")
		} else {
			// Residual fell to zero — every GPU is allocated to a model. A
			// frozen stale idle reading would double-count against the
			// per-model series (seen live: a 174 W ghost after a model was
			// scaled back up), so zero it explicitly.
			metrics.IdlePowerWatts.WithLabelValues(w.Node).Set(0)
			metrics.GPUPowerWatts.DeleteLabelValues(w.Node, "idle")
		}
		l.observeGridIntensity()
		return &measurementv1.WindowAck{Accepted: false}, nil
	}

	// Update the per-node serving ratio for both serving and idle windows so the
	// serving-utilization and idle-time ratios reflect recent activity.
	// A window needs a minimum number of tokens before J/token is meaningful;
	// boundary windows (traffic just stopped/started, deep-queue overload)
	// complete a handful of tokens against a hot GPU and read absurdly high.
	// Below the floor the window is treated as quiet: efficiency reads zero,
	// power stays truthful.
	const minServingTokens = 30
	servingWindow := w.OutputTokens >= minServingTokens
	servingRatio := l.recordServing(w.Node, servingWindow)
	metrics.GPUServingUtilizationRatio.WithLabelValues(w.Node).Set(servingRatio)
	metrics.IdleTimeRatio.WithLabelValues(w.Node).Set(1 - servingRatio)

	// Idle window: record idle power and stop. Idle windows are not counted in
	// J/token; the agent sends them so idle power/time stays visible.
	if !servingWindow {
		l.observeGridIntensity()
		if w.PowerWatts > 0 {
			if w.ModelName == "" {
				// Whole node idle (single-endpoint agent, or per-model agent
				// with no model pods): all GPU power is idle power. Clear any
				// stale per-model series first, then populate the whole-node
				// series so idle-only clusters still render a power graph.
				metrics.ResetNodeGPUPower(w.Node)
				metrics.IdlePowerWatts.WithLabelValues(w.Node).Set(w.PowerWatts)
				metrics.GPUPowerWatts.WithLabelValues(w.Node, "all").Set(w.PowerWatts)
			} else {
				// A model pod with zero tokens this window (loading, or loaded
				// but quiet): keep its power visible under its own series.
				// Not idle power — the pod holds those GPUs.
				// One power series per model; dashboards sum the node's series for totals.
				metrics.GPUPowerWatts.WithLabelValues(w.Node, w.ModelName).Set(w.PowerWatts)
				metrics.GPUPowerWatts.DeleteLabelValues(w.Node, "all")
			}
		}

		// A quiet model's efficiency gauges read zero rather than freezing at
		// the last serving window's value — dashboards must reflect the
		// current state, and the boundary window when traffic stops is
		// systematically inflated (hot GPU, few tokens). The next serving
		// window restores real values. The power series above stays truthful.
		if w.ModelName != "" {
			attr := l.resolver.Resolve(ctx, w.Node, w.ModelName)
			hw := l.hardware.Hardware(ctx, w.Node)
			cal := l.calibration.Lookup(w.ModelName, hw)
			metrics.JPerToken.WithLabelValues(
				attr.Namespace, attr.Workload, w.ModelName, hw,
				attr.Precision, string(cal.Tier), string(attr.Method),
			).Set(0)
			metrics.TokensPerJoule.WithLabelValues(
				attr.Namespace, attr.Workload, w.ModelName, hw,
			).Set(0)
			metrics.GPUUtilizationEfficiency.WithLabelValues(
				attr.Namespace, attr.Workload, w.ModelName, hw,
			).Set(0)
			metrics.ModelEnergyPer1MTokens.WithLabelValues(
				attr.Namespace, w.ModelName, hw, attr.Workload,
			).Set(0)
		}
		return &measurementv1.WindowAck{Accepted: false}, nil
	}

	// --- attribution -------------------------------------------------------
	attr := l.resolver.Resolve(ctx, w.Node, w.ModelName)
	hw := l.hardware.Hardware(ctx, w.Node)

	// --- J/token + calibration ---------------------------------------------
	jpt := w.EnergyJoules / float64(w.OutputTokens)
	cal := l.calibration.Lookup(w.ModelName, hw)

	// --- CV (per node × model) ---------------------------------------------
	key := w.Node + "\x00" + w.ModelName
	l.mu.Lock()
	cv, ok := l.cvByKey[key]
	if !ok {
		cv = NewCVTracker(DefaultWindowSize)
		l.cvByKey[key] = cv
	}
	cv.Add(jpt)
	cvVal := cv.CV()
	stable := cv.Stable()
	l.mu.Unlock()

	// --- Prometheus metrics ------------------------------------------------
	method := string(attr.Method)
	tier := string(cal.Tier)

	metrics.JPerToken.WithLabelValues(
		attr.Namespace, attr.Workload, w.ModelName, hw,
		attr.Precision, tier, method,
	).Set(jpt)

	if jpt > 0 {
		metrics.TokensPerJoule.WithLabelValues(
			attr.Namespace, attr.Workload, w.ModelName, hw,
		).Set(1.0 / jpt)
	}

	if w.PowerWatts > 0 && w.OutputTokens > 0 {
		// tokens/sec per watt: token delta / window duration / power
		// WindowDuration is not in WindowReport; use a 30s default approximation.
		// Exact value set when window duration is added to the proto.
		const windowSecs = 30.0
		tokensPerSecPerWatt := (float64(w.OutputTokens) / windowSecs) / w.PowerWatts
		metrics.GPUUtilizationEfficiency.WithLabelValues(
			attr.Namespace, attr.Workload, w.ModelName, hw,
		).Set(tokensPerSecPerWatt)
	}

	metrics.NamespaceEnergyJoulesTotal.WithLabelValues(attr.Namespace, method).
		Add(w.EnergyJoules)
	metrics.NamespaceTokensTotal.WithLabelValues(attr.Namespace).
		Add(float64(w.OutputTokens))

	// Model-level efficiency primitives (issue #40). The cost/tenant/serving
	// metrics in the same family are populated by the SiteConfig-cost and
	// idle-tracking follow-up.
	metrics.ModelTokensTotal.WithLabelValues(attr.Namespace, w.ModelName, hw, attr.Workload).
		Add(float64(w.OutputTokens))
	metrics.ModelEnergyPer1MTokens.WithLabelValues(attr.Namespace, w.ModelName, hw, attr.Workload).
		Set(jpt * 1e6)

	// Cost + carbon derivation (issue #40). No-op until a site is configured.
	l.observeCostCarbon(attr, w, hw, jpt)

	metrics.MeasurementCV.WithLabelValues(w.Node, w.ModelName).Set(cvVal)
	stableF := 0.0
	if stable {
		stableF = 1.0
	}
	metrics.MeasurementWindowStable.WithLabelValues(w.Node, w.ModelName).Set(stableF)

	if cal.RefJPerToken > 0 {
		metrics.CalibrationReferenceJPerToken.WithLabelValues(w.ModelName, hw, tier).
			Set(cal.RefJPerToken)
	}

	// One power series per model; dashboards sum the node's series for totals.
	metrics.GPUPowerWatts.WithLabelValues(w.Node, w.ModelName).Set(w.PowerWatts)
	metrics.GPUPowerWatts.DeleteLabelValues(w.Node, "all")

	// --- storage record -------------------------------------------------
	ts := w.TimestampUnixMs
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}

	rec := MeasurementRecord{
		TimestampUnixMs:   ts,
		Cluster:           l.cluster,
		Node:              w.Node,
		Namespace:         attr.Namespace,
		Workload:          attr.Workload,
		Model:             w.ModelName,
		Hardware:          hw,
		Precision:         attr.Precision,
		Team:              attr.Team,
		CostCentre:        attr.CostCentre,
		EnergyJoules:      w.EnergyJoules,
		OutputTokens:      w.OutputTokens,
		JPerToken:         jpt,
		CalibrationTier:   cal.Tier,
		RefJPerToken:      cal.RefJPerToken,
		AttributionMethod: attr.Method,
		CV:                cvVal,
		Stable:            stable,
		EnergyProvider:    w.EnergyProvider,
		InferenceProvider: w.InferenceProvider,
	}
	_ = l.writer.Write(ctx, rec) // async writers never block; errors are logged by the writer

	// --- OTLP export (optional) -------------------------------------------
	if l.OTLPExporter != nil {
		idleRatioVal := 0.0
		if w.OutputTokens == 0 {
			idleRatioVal = 1.0
		}

		l.OTLPExporter.RecordWindow(ctx, otlp.WindowAttrs{
			Model:             w.ModelName,
			InferenceProvider: w.InferenceProvider,
			Node:              w.Node,
			Namespace:         attr.Namespace,
		}, jpt, w.EnergyJoules, w.PowerWatts, idleRatioVal)
	}

	return &measurementv1.WindowAck{Accepted: true}, nil
}

// joulesPerKWh is the number of joules in one kilowatt-hour.
const joulesPerKWh = 3_600_000.0

// recordServing updates the node's serving ring with one window and returns the
// serving fraction (0.0–1.0) over the recent window history.
func (l *Loop) recordServing(node string, serving bool) float64 {
	l.mu.Lock()
	defer l.mu.Unlock()

	t, ok := l.servingByNode[node]
	if !ok {
		t = newServingTracker(DefaultServingWindowSize)
		l.servingByNode[node] = t
	}

	return t.add(serving)
}

func (l *Loop) currentCarbon() (float64, string) {
	carbonIntensity := l.site.GridGCO2PerKWh
	carbonSource := l.site.carbonSourceLabel()

	if l.carbonIntensitySource != nil {
		reading := l.carbonIntensitySource.Current()
		carbonIntensity = reading.GCO2PerKWh
		carbonSource = reading.Source

		if carbonSource == "" {
			if l.site.CarbonSource == "" || l.site.CarbonSource == "manual" || l.site.CarbonSource == "static" {
				carbonSource = l.site.carbonSourceLabel()
			} else {
				carbonSource = "static"
			}
		}
	}
	return carbonIntensity, carbonSource
}

// observeGridIntensity updates aitra_grid_intensity_gco2_per_kwh and removes
// any stale carbon_source series if the source changed (e.g. static <-> live).
func (l *Loop) observeGridIntensity() (float64, string) {
	carbonIntensity, carbonSource := l.currentCarbon()

	if l.site.GridZone != "" {
		l.mu.Lock()
		if l.lastGridSource != "" && l.lastGridSource != carbonSource {
			metrics.GridIntensityGCO2PerKWh.DeleteLabelValues(l.site.GridZone, l.lastGridSource)
		}
		l.lastGridSource = carbonSource
		metrics.GridIntensityGCO2PerKWh.WithLabelValues(
			l.site.GridZone,
			carbonSource,
		).Set(carbonIntensity)
		l.mu.Unlock()
	} else if l.carbonIntensitySource != nil {
		l.warnNoZoneOnce.Do(func() {
			log.Printf("aitra_grid_intensity_gco2_per_kwh not emitted: GridZone is empty")
		})
	}

	return carbonIntensity, carbonSource
}

// observeCostCarbon derives the cost and carbon metrics for a serving window.
// A factor left at zero disables its derivation, so the metric stays absent until
// the site is configured. Cost per 1M tokens and carbon per token convert J→kWh
// via joulesPerKWh; the tenant counter accrues this window's absolute energy cost.
// When a live source is attached, it uses the cached reading instead of SiteParams.
func (l *Loop) observeCostCarbon(attr Attribution, w *measurementv1.WindowReport, hw string, jpt float64) {
	if l.site.ElectricityCostPerKWh > 0 {
		costPerM := jpt / joulesPerKWh * l.site.ElectricityCostPerKWh * 1e6

		metrics.CostPerMillionTokensUSD.WithLabelValues(
			attr.Namespace, attr.Workload, w.ModelName, hw, l.site.costSourceLabel(),
		).Set(costPerM)

		metrics.ModelCostPer1MTokensUSD.WithLabelValues(
			attr.Namespace, w.ModelName, hw, attr.Workload,
		).Set(costPerM)

		metrics.TenantCostUSDTotal.WithLabelValues(
			attr.Namespace, attr.Team, attr.CostCentre,
		).Add(w.EnergyJoules / joulesPerKWh * l.site.ElectricityCostPerKWh)
	}

	carbonIntensity, carbonSource := l.observeGridIntensity()

	// Emit CO2/token whenever a live carbon source is attached (including 0 gCO2/kWh)
	// or static GridGCO2PerKWh is configured.
	if l.carbonIntensitySource != nil || carbonIntensity > 0 {
		co2Key := attr.Namespace + "\x00" + attr.Workload + "\x00" + w.ModelName + "\x00" + hw
		l.mu.Lock()
		if prevSource, ok := l.lastCO2Source[co2Key]; ok && prevSource != carbonSource {
			metrics.CO2PerTokenGrams.DeleteLabelValues(
				attr.Namespace, attr.Workload, w.ModelName, hw, prevSource,
			)
		}
		l.lastCO2Source[co2Key] = carbonSource
		metrics.CO2PerTokenGrams.WithLabelValues(
			attr.Namespace, attr.Workload, w.ModelName, hw, carbonSource,
		).Set(jpt / joulesPerKWh * carbonIntensity)
		l.mu.Unlock()
	}
}
