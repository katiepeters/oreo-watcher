package micclock_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/katie-viam/oreo-watcher/micclock"
	"github.com/katie-viam/oreo-watcher/micclock/micclocktest"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)}
}

// A microphone that is off by a few hundred parts per million is ordinary
// hardware. Over a day, a request for recent audio by the system clock must
// keep working, and what comes back must be stamped with when it was captured.
func TestRecentAudioStaysReadableAndCorrectlyStampedForADay(t *testing.T) {
	const lookBack = 2 * time.Second
	for _, slowPPM := range []float64{0, 135, 500, -135, -500} {
		t.Run(fmt.Sprintf("%+.0fppm", slowPPM), func(t *testing.T) {
			clock := newFakeClock()
			raw := micclocktest.NewDriftingMic(clock.now, slowPPM)
			mic := micclock.NewWithClock(raw, clock.now)

			// Between measurements the microphone drifts by at most this much.
			tolerance := 400 * time.Millisecond

			for elapsed := time.Duration(0); elapsed < 24*time.Hour; elapsed += time.Second {
				clock.t = clock.t.Add(time.Second)
				wanted := clock.t.Add(-lookBack)
				chunks, err := mic.GetAudio(context.Background(), "pcm16", 1, wanted.UnixNano(), nil)
				if err != nil {
					t.Fatalf("after %v: %v", elapsed, err)
				}
				first := <-chunks
				stamped := time.Unix(0, first.StartTimestampNanoseconds)
				captured := raw.LastCaptureTime()
				if off := stamped.Sub(captured).Abs(); off > tolerance {
					t.Fatalf("after %v: audio captured at %v is stamped %v, off by %v", elapsed, captured, stamped, off)
				}
				if off := captured.Sub(wanted).Abs(); off > tolerance {
					t.Fatalf("after %v: asked for audio from %v, got audio captured at %v, off by %v", elapsed, wanted, captured, off)
				}
			}
		})
	}
}

// The simulated microphone has to fail the way the real one does, or the test
// above proves nothing.
func TestSimulatedMicRejectsSystemClockRequestsOnceItHasDrifted(t *testing.T) {
	clock := newFakeClock()
	raw := micclocktest.NewDriftingMic(clock.now, 135)

	var failedAfter time.Duration
	for elapsed := time.Duration(0); elapsed < 24*time.Hour; elapsed += time.Second {
		clock.t = clock.t.Add(time.Second)
		_, err := raw.GetAudio(context.Background(), "pcm16", 1, clock.t.Add(-2*time.Second).UnixNano(), nil)
		if err != nil {
			if !strings.Contains(err.Error(), "is in the future") {
				t.Fatalf("unexpected error: %v", err)
			}
			failedAfter = elapsed
			break
		}
	}
	if failedAfter < 4*time.Hour || failedAfter > 4*time.Hour+15*time.Minute {
		t.Fatalf("a 135 ppm slow microphone should reject system-clock requests after about 4.1 hours, got %v", failedAfter)
	}
}

func TestLiveRequestIsPassedThroughAndStampedWithSystemTime(t *testing.T) {
	clock := newFakeClock()
	raw := micclocktest.NewDriftingMic(clock.now, 135)
	mic := micclock.NewWithClock(raw, clock.now)
	clock.t = clock.t.Add(8 * time.Hour)

	chunks, err := mic.GetAudio(context.Background(), "pcm16", 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	first := <-chunks
	if off := time.Unix(0, first.StartTimestampNanoseconds).Sub(clock.t).Abs(); off > time.Millisecond {
		t.Fatalf("live audio stamped %v from the system clock", off)
	}
}

func TestFailedReadTriggersANewMeasurement(t *testing.T) {
	clock := newFakeClock()
	raw := micclocktest.NewDriftingMic(clock.now, 135)
	mic := micclock.NewWithClock(raw, clock.now)

	read := func() error {
		_, err := mic.GetAudio(context.Background(), "pcm16", 1, clock.t.Add(-2*time.Second).UnixNano(), nil)
		return err
	}
	clock.t = clock.t.Add(time.Minute)
	if err := read(); err != nil {
		t.Fatal(err)
	}
	measureAndRead := raw.Requests()

	raw.SetStuck(true)
	if err := read(); err == nil {
		t.Fatal("expected the stuck microphone's error to be returned")
	}
	raw.SetStuck(false)
	before := raw.Requests()
	if err := read(); err != nil {
		t.Fatal(err)
	}
	if got := raw.Requests() - before; got != measureAndRead {
		t.Fatalf("read after a failure made %d microphone requests, want %d (measurement plus read)", got, measureAndRead)
	}
}
