package carbon

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"math"
	"math/big"
	"sync"
	"time"
)

// Reading represents the currently available grid carbon intensity.
type Reading struct {
	GCO2PerKWh float64
	Source     string
	UpdatedAt  time.Time
}

// Manager maintains a thread-safe carbon intensity cache.
type Manager struct {
	provider       Provider
	fallback       float64
	fallbackSource string
	interval       time.Duration
	retryInterval  time.Duration
	staleLimit     time.Duration
	jitter         time.Duration
	now            func() time.Time

	mu       sync.RWMutex
	reading  Reading
	lastGood Reading
}

// NewManager creates a carbon intensity manager.
// The initial cached value uses the static fallback.
func NewManager(
	provider Provider,
	fallback float64,
	interval time.Duration,
	jitter time.Duration,
) *Manager {
	return NewManagerWithClock(provider, fallback, interval, jitter, time.Now)
}

// NewManagerWithClock creates a carbon intensity manager using the supplied
// clock function (defaults to time.Now if nil).
func NewManagerWithClock(
	provider Provider,
	fallback float64,
	interval time.Duration,
	jitter time.Duration,
	nowFn func() time.Time,
) *Manager {
	if math.IsNaN(fallback) || math.IsInf(fallback, 0) || fallback < 0 {
		fallback = 0
	}

	if interval <= 0 {
		interval = time.Hour
	}

	if jitter < 0 {
		jitter = 0
	}

	if nowFn == nil {
		nowFn = time.Now
	}

	retryInterval := 5 * time.Minute
	if interval > 0 && interval < retryInterval {
		retryInterval = interval
	}

	return &Manager{
		provider:       provider,
		fallback:       fallback,
		fallbackSource: "static",
		interval:       interval,
		retryInterval:  retryInterval,
		staleLimit:     3 * time.Hour,
		jitter:         jitter,
		now:            nowFn,
		reading: Reading{
			GCO2PerKWh: fallback,
			Source:     "static",
			UpdatedAt:  nowFn(),
		},
	}
}

// SetFallbackSource overrides the carbon_source label reported for initial and
// stale fallback readings (defaults to "static").
func (m *Manager) SetFallbackSource(source string) {
	if source == "" {
		return
	}
	m.mu.Lock()
	prev := m.fallbackSource
	if prev == "" {
		prev = "static"
	}
	m.fallbackSource = source
	if m.reading.Source == prev || m.reading.Source == "static" {
		m.reading.Source = source
	}
	m.mu.Unlock()
}

func (m *Manager) fallbackSourceLabel() string {
	if m.fallbackSource != "" {
		return m.fallbackSource
	}
	return "static"
}

// Current returns a copy of the latest cached reading, falling back to the
// configured fallback reading if the cached value has exceeded staleLimit.
func (m *Manager) Current() Reading {
	nowFn := m.now
	if nowFn == nil {
		nowFn = time.Now
	}

	m.mu.RLock()
	r := m.reading
	fallbackLabel := m.fallbackSourceLabel()
	staleLimit := m.staleLimit
	fallback := m.fallback
	m.mu.RUnlock()

	if r.Source != fallbackLabel && r.Source != "static" && staleLimit > 0 && !r.UpdatedAt.IsZero() && nowFn().Sub(r.UpdatedAt) > staleLimit {
		return Reading{
			GCO2PerKWh: fallback,
			Source:     fallbackLabel,
			UpdatedAt:  r.UpdatedAt,
		}
	}
	return r
}

// Refresh fetches a new reading and updates the cache.
// On failure, it keeps the last good reading as "last_known" until staleLimit
// expires, then falls back to the configured static value.
func (m *Manager) Refresh(ctx context.Context) error {
	if m.provider == nil {
		err := fmt.Errorf("carbon intensity provider is not configured")
		m.setFallback()
		return err
	}

	value, err := m.provider.Fetch(ctx)
	if err != nil {
		m.setFallback()
		return err
	}

	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		m.setFallback()
		return fmt.Errorf("provider returned invalid carbon intensity: %v", value)
	}

	source := m.provider.Source()
	if source == "" {
		source = "live"
	}

	nowFn := m.now
	if nowFn == nil {
		nowFn = time.Now
	}
	r := Reading{
		GCO2PerKWh: value,
		Source:     source,
		UpdatedAt:  nowFn(),
	}

	m.mu.Lock()
	m.reading = r
	m.lastGood = r
	m.mu.Unlock()

	return nil
}

// setFallback preserves the last good reading as "last_known" if it is within
// staleLimit; otherwise it updates the cache to use the static fallback.
func (m *Manager) setFallback() {
	nowFn := m.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn()

	m.mu.Lock()
	if !m.lastGood.UpdatedAt.IsZero() && m.staleLimit > 0 && now.Sub(m.lastGood.UpdatedAt) <= m.staleLimit {
		m.reading = Reading{
			GCO2PerKWh: m.lastGood.GCO2PerKWh,
			Source:     "last_known",
			UpdatedAt:  m.lastGood.UpdatedAt,
		}
	} else {
		m.reading = Reading{
			GCO2PerKWh: m.fallback,
			Source:     m.fallbackSourceLabel(),
			UpdatedAt:  now,
		}
	}
	m.mu.Unlock()
}

// Start runs the polling process until the context is cancelled.
// The cache is already pre-populated with the static fallback value from
// NewManager, so the service answers Kubernetes health checks immediately.
// The first live API request is made asynchronously in the background — it
// does NOT block Start's caller.
func (m *Manager) Start(ctx context.Context) {
	// Kick off the first poll asynchronously so the service starts up and
	// passes /readyz before the first external API round-trip completes.
	retrySignal := make(chan struct{}, 1)
	go func() {
		if err := m.Refresh(ctx); err != nil && ctx.Err() == nil {
			log.Printf("carbon intensity initial refresh failed; using fallback: %v", err)
			select {
			case retrySignal <- struct{}{}:
			default:
			}
		}
	}()

	nextDelay := m.interval
	for {
		delay := nextDelay
		if m.jitter > 0 {
			maxJitter := m.jitter
			if delay > 0 && maxJitter > delay {
				maxJitter = delay
			}
			if n, err := rand.Int(rand.Reader, big.NewInt(int64(maxJitter)+1)); err == nil {
				delay += time.Duration(n.Int64())
			}
		}

		timer := time.NewTimer(delay)

		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return

		case <-retrySignal:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			if m.retryInterval > 0 {
				nextDelay = m.retryInterval
			}

		case <-timer.C:
			if err := m.Refresh(ctx); err != nil && ctx.Err() == nil {
				log.Printf("carbon intensity refresh failed; using fallback: %v", err)
				if m.retryInterval > 0 {
					nextDelay = m.retryInterval
				}
			} else {
				nextDelay = m.interval
			}
		}
	}
}
