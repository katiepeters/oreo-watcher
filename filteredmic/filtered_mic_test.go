package filteredmic

import (
	"context"
	"sync"
	"testing"
	"time"

	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"

	"github.com/katie-viam/oreo-watcher/micclock"
	"github.com/katie-viam/oreo-watcher/micclock/micclocktest"
)

// fakeClock is read by the goroutine that forwards audio as well as by the test.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type harness struct {
	mic      *filteredMic
	raw      *micclocktest.DriftingMic
	clock    *fakeClock
	restarts int
}

func newHarness(t *testing.T, slowPPM float64) *harness {
	t.Helper()
	h := &harness{clock: &fakeClock{t: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}}
	now := h.clock.now
	h.raw = micclocktest.NewDriftingMic(now, slowPPM)
	h.mic = &filteredMic{
		underlyingMic:        micclock.NewWithClock(h.raw, now),
		minDB:                -40,
		maxConsecutiveErrors: 30,
		logger:               logging.NewBlankLogger("filter-mic"),
		now:                  now,
		restartServer:        func() { h.restarts++ },
		slots:                make(map[resource.Name]*CapturedAudio),
	}
	return h
}

// poll makes the once-a-second read the data manager makes, and reports
// whether it produced audio.
func (h *harness) poll(t *testing.T) bool {
	t.Helper()
	h.clock.advance(time.Second)
	chunks, err := h.mic.GetAudio(context.Background(), "pcm16", 1, 0, nil)
	if err != nil {
		return false
	}
	for range chunks {
	}
	return true
}

// The microphone on the real machine runs about 135 ppm slow, which used to
// make every read fail after 4.1 hours and viam-server restart.
func TestDriftingMicNeverFailsAReadOrRestartsTheServer(t *testing.T) {
	for _, slowPPM := range []float64{135, -135} {
		h := newHarness(t, slowPPM)
		for second := 0; second < 24*60*60; second++ {
			if !h.poll(t) {
				t.Fatalf("%+.0f ppm: read failed after %v", slowPPM, time.Duration(second)*time.Second)
			}
		}
		if h.restarts != 0 {
			t.Fatalf("%+.0f ppm: viam-server was restarted %d times", slowPPM, h.restarts)
		}
	}
}

func TestStuckMicStillRestartsTheServer(t *testing.T) {
	h := newHarness(t, 135)
	if !h.poll(t) {
		t.Fatal("first read failed")
	}
	h.raw.SetStuck(true)
	for i := 1; i < h.mic.maxConsecutiveErrors; i++ {
		h.poll(t)
		if h.restarts != 0 {
			t.Fatalf("restarted after only %d failed reads", i)
		}
	}
	h.poll(t)
	if h.restarts != 1 {
		t.Fatalf("restarts after %d failed reads = %d, want 1", h.mic.maxConsecutiveErrors, h.restarts)
	}
}

func TestARecoveredMicResetsTheFailureCount(t *testing.T) {
	h := newHarness(t, 135)
	h.raw.SetStuck(true)
	for i := 0; i < h.mic.maxConsecutiveErrors-1; i++ {
		h.poll(t)
	}
	h.raw.SetStuck(false)
	if !h.poll(t) {
		t.Fatal("read failed after the microphone recovered")
	}
	h.raw.SetStuck(true)
	h.poll(t)
	if h.restarts != 0 {
		t.Fatalf("viam-server was restarted %d times; failures either side of a good read must not add up", h.restarts)
	}
}
