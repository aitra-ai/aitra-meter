package carbon

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"
)

type mockProvider struct {
	value  float64
	err    error
	source string
}

// Source returns p.source verbatim, including "".
// Use source:"" in a test to exercise the manager's own "live" safety fallback.
func (p *mockProvider) Source() string { return p.source }

func (p *mockProvider) Fetch(ctx context.Context) (float64, error) {
	if p.err != nil {
		return 0, p.err
	}
	return p.value, nil
}

func TestManagerInitialFallback(t *testing.T) {
	manager := NewManager(
		&mockProvider{value: 200},
		400,
		time.Hour,
		0,
	)

	reading := manager.Current()

	if reading.GCO2PerKWh != 400 {
		t.Errorf("expected fallback 400, got %v", reading.GCO2PerKWh)
	}
	if reading.Source != "static" {
		t.Errorf("expected source static, got %q", reading.Source)
	}
	if reading.UpdatedAt.IsZero() {
		t.Error("expected initial update timestamp")
	}
}

func TestManagerSuccessfulRefresh(t *testing.T) {
	manager := NewManager(
		&mockProvider{value: 245.6, source: "electricitymaps"},
		400,
		time.Hour,
		0,
	)

	err := manager.Refresh(context.Background())
	if err != nil {
		t.Fatalf("Refresh() returned error: %v", err)
	}

	reading := manager.Current()

	if reading.GCO2PerKWh != 245.6 {
		t.Errorf("expected intensity 245.6, got %v", reading.GCO2PerKWh)
	}
	if reading.Source != "electricitymaps" {
		t.Errorf("expected source electricitymaps, got %q", reading.Source)
	}
}

func TestManagerFallbackOnProviderError(t *testing.T) {
	manager := NewManager(
		&mockProvider{err: errors.New("API unavailable")},
		400,
		time.Hour,
		0,
	)

	err := manager.Refresh(context.Background())
	if err == nil {
		t.Fatal("expected provider error")
	}

	reading := manager.Current()

	if reading.GCO2PerKWh != 400 {
		t.Errorf("expected fallback 400, got %v", reading.GCO2PerKWh)
	}
	if reading.Source != "static" {
		t.Errorf("expected source static, got %q", reading.Source)
	}
}

func TestManagerFallbackOnInvalidValue(t *testing.T) {
	values := []float64{-1, math.NaN(), math.Inf(1)}

	for _, value := range values {
		manager := NewManager(
			&mockProvider{value: value},
			400,
			time.Hour,
			0,
		)

		if err := manager.Refresh(context.Background()); err == nil {
			t.Errorf("expected error for invalid value %v", value)
		}

		reading := manager.Current()
		if reading.Source != "static" || reading.GCO2PerKWh != 400 {
			t.Errorf("expected static fallback, got %+v", reading)
		}
	}
}

func TestManagerNilProvider(t *testing.T) {
	manager := NewManager(nil, 400, time.Hour, 0)

	if err := manager.Refresh(context.Background()); err == nil {
		t.Fatal("expected error for nil provider")
	}

	reading := manager.Current()
	if reading.Source != "static" || reading.GCO2PerKWh != 400 {
		t.Errorf("expected static fallback, got %+v", reading)
	}
}

func TestManagerSourceLabelFromProvider(t *testing.T) {
	tests := []struct {
		name       string
		source     string
		wantSource string
	}{
		{"electricitymaps provider", "electricitymaps", "electricitymaps"},
		{"watttime provider", "watttime", "watttime"},
		{"empty source falls back to live", "", "live"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := NewManager(
				&mockProvider{value: 300, source: tt.source},
				400,
				time.Hour,
				0,
			)

			if err := manager.Refresh(context.Background()); err != nil {
				t.Fatalf("Refresh() unexpected error: %v", err)
			}

			reading := manager.Current()
			if reading.Source != tt.wantSource {
				t.Errorf("Source = %q, want %q", reading.Source, tt.wantSource)
			}
		})
	}
}

func TestManagerConcurrentAccess(t *testing.T) {
	manager := NewManager(
		&mockProvider{value: 250, source: "electricitymaps"},
		400,
		time.Hour,
		0,
	)

	var wg sync.WaitGroup

	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			for j := 0; j < 100; j++ {
				_ = manager.Current()
				_ = manager.Refresh(context.Background())
			}
		}()
	}

	wg.Wait()
}

// TestManagerStartDoesNotBlock verifies that Start() does not block cache
// reads while the initial live API call is in flight, and transitions cleanly
// from the static fallback to the live reading once Fetch completes.
func TestManagerStartDoesNotBlock(t *testing.T) {
	gate := make(chan struct{})
	startedFetch := make(chan struct{})
	slow := &gatedProvider{
		gate:         gate,
		startedFetch: startedFetch,
		value:        300,
		source:       "electricitymaps",
	}

	manager := NewManager(slow, 400, time.Hour, 0)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Start(ctx)
	}()

	// Wait until the background Fetch is actually in flight and blocked.
	select {
	case <-startedFetch:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial background Fetch to start")
	}

	// While Fetch is blocked, Current() must immediately return the static fallback.
	reading := manager.Current()
	if reading.GCO2PerKWh != 400 || reading.Source != "static" {
		t.Errorf("expected static fallback while Fetch is blocked, got %+v", reading)
	}

	// Unblock Fetch and verify Current() transitions to the live reading.
	close(gate)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		reading = manager.Current()
		if reading.GCO2PerKWh == 300 && reading.Source == "electricitymaps" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reading.GCO2PerKWh != 300 || reading.Source != "electricitymaps" {
		t.Errorf("expected live reading after Fetch unblocked, got %+v", reading)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Start() to exit after cancel")
	}
}

type gatedProvider struct {
	gate         <-chan struct{}
	startedFetch chan<- struct{}
	value        float64
	source       string
}

func (p *gatedProvider) Source() string { return p.source }
func (p *gatedProvider) Fetch(ctx context.Context) (float64, error) {
	close(p.startedFetch)
	select {
	case <-p.gate:
		return p.value, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

type flakyProvider struct {
	mu     sync.Mutex
	calls  int
	fail   bool
	value  float64
	source string
}

func (p *flakyProvider) Source() string { return p.source }

func (p *flakyProvider) Fetch(ctx context.Context) (float64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.fail {
		return 0, errors.New("upstream 503")
	}
	return p.value, nil
}

func TestManagerLastKnownOnErrorWithinStaleLimit(t *testing.T) {
	provider := &flakyProvider{value: 210, source: "electricitymaps"}
	manager := NewManager(provider, 400, time.Hour, 0)

	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }

	if err := manager.Refresh(context.Background()); err != nil {
		t.Fatalf("initial Refresh() unexpected error: %v", err)
	}

	// Simulate an API failure 2 hours later (within 3h staleLimit).
	provider.mu.Lock()
	provider.fail = true
	provider.mu.Unlock()
	now = now.Add(2 * time.Hour)

	if err := manager.Refresh(context.Background()); err == nil {
		t.Fatal("expected Refresh() error when provider fails")
	}

	reading := manager.Current()
	if reading.GCO2PerKWh != 210 || reading.Source != "last_known" {
		t.Errorf("expected last_known (210), got %+v", reading)
	}

	// Advance past the 3h staleLimit and verify fallback transitions to static.
	now = now.Add(2 * time.Hour)
	if err := manager.Refresh(context.Background()); err == nil {
		t.Fatal("expected Refresh() error when provider still fails")
	}

	reading = manager.Current()
	if reading.GCO2PerKWh != 400 || reading.Source != "static" {
		t.Errorf("expected static fallback (400) after staleLimit, got %+v", reading)
	}
}

func TestManagerStartRetriesSoonerOnFailure(t *testing.T) {
	provider := &flakyProvider{fail: true, value: 275, source: "electricitymaps"}
	manager := NewManager(provider, 400, time.Hour, 0)
	manager.retryInterval = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		manager.Start(ctx)
	}()

	// Wait for the initial failed fetch, then allow the retry to succeed.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		provider.mu.Lock()
		calls := provider.calls
		provider.mu.Unlock()
		if calls >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	provider.mu.Lock()
	provider.fail = false
	provider.mu.Unlock()

	deadline = time.Now().Add(time.Second)
	var reading Reading
	for time.Now().Before(deadline) {
		reading = manager.Current()
		if reading.GCO2PerKWh == 275 && reading.Source == "electricitymaps" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reading.GCO2PerKWh != 275 || reading.Source != "electricitymaps" {
		t.Errorf("expected retry to recover live reading (275), got %+v", reading)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for Start() to exit")
	}
}

func TestManagerSetFallbackSource(t *testing.T) {
	provider := &flakyProvider{fail: true, value: 250, source: "watttime"}
	manager := NewManager(provider, 400, time.Hour, 0)
	manager.SetFallbackSource("manual")

	if got := manager.Current().Source; got != "manual" {
		t.Fatalf("initial Source = %q, want %q", got, "manual")
	}

	if err := manager.Refresh(context.Background()); err == nil {
		t.Fatal("expected Refresh() error when provider fails")
	}
	if got := manager.Current().Source; got != "manual" {
		t.Fatalf("fallback Source = %q, want %q", got, "manual")
	}
}

func TestManagerCurrentChecksStaleLimitOnRead(t *testing.T) {
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	provider := &flakyProvider{value: 225, source: "electricitymaps"}
	manager := NewManagerWithClock(provider, 400, time.Hour, 0, func() time.Time { return now })

	if got := manager.Current().UpdatedAt; !got.Equal(now) {
		t.Fatalf("initial UpdatedAt = %v, want %v", got, now)
	}

	if err := manager.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh() unexpected error: %v", err)
	}

	// Advance past staleLimit (3h) without calling Refresh().
	now = now.Add(4 * time.Hour)
	reading := manager.Current()
	if reading.GCO2PerKWh != 400 || reading.Source != "static" {
		t.Errorf("expected Current() to fall back to static (400) after staleLimit, got %+v", reading)
	}
}
