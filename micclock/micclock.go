// Package micclock reads a microphone on the system clock's timeline.
//
// A microphone component stamps audio by counting samples from the moment its
// stream started, so its timestamps drift away from the system clock at the
// rate the capture hardware's clock differs from the computer's. Asking such a
// microphone for "the audio from two seconds ago" by the system clock
// eventually asks for audio it believes is in the future, and the timestamps
// on what it returns stop lining up with video.
package micclock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.viam.com/rdk/components/audioin"
	rutils "go.viam.com/rdk/utils"
)

const (
	// remeasureEvery bounds how far the microphone can drift between
	// measurements. A cheap capture device is off by a few hundred parts per
	// million, which is a few tenths of a second over this interval.
	remeasureEvery = 10 * time.Minute
	// probeSeconds is how much live audio a measurement asks for. Only the
	// first chunk's timestamp is used.
	probeSeconds = 0.1
	probeTimeout = 5 * time.Second
)

// Mic wraps a microphone so that callers work entirely in system-clock time:
// request timestamps are translated onto the microphone's timeline and chunk
// timestamps are translated back.
type Mic struct {
	mic audioin.AudioIn
	now func() time.Time

	mu         sync.Mutex
	lag        time.Duration // system clock minus microphone clock
	measuredAt time.Time     // zero when lag needs measuring
}

// New wraps mic.
func New(mic audioin.AudioIn) *Mic {
	return NewWithClock(mic, time.Now)
}

// NewWithClock wraps mic, reading the system clock through now. It exists so
// tests can simulate hours of drift without waiting for them.
func NewWithClock(mic audioin.AudioIn, now func() time.Time) *Mic {
	return &Mic{mic: mic, now: now}
}

// GetAudio behaves like the wrapped microphone's GetAudio, except that
// previousTimestampNs and the timestamps on the returned chunks are
// system-clock times.
func (m *Mic) GetAudio(
	ctx context.Context,
	codec string,
	durationSeconds float32,
	previousTimestampNs int64,
	extra map[string]interface{},
) (chan *audioin.AudioChunk, error) {
	lag, err := m.currentLag(ctx)
	if err != nil {
		return nil, err
	}
	micTimestampNs := previousTimestampNs
	// Zero means "start from live audio" rather than a point in time.
	if previousTimestampNs != 0 {
		micTimestampNs -= int64(lag)
	}
	chunks, err := m.mic.GetAudio(ctx, codec, durationSeconds, micTimestampNs, extra)
	if err != nil {
		// The measurement may be what made the request invalid, so the next
		// call takes a new one.
		m.forgetLag()
		return nil, err
	}

	out := make(chan *audioin.AudioChunk, 1)
	go func() {
		defer close(out)
		for chunk := range chunks {
			if chunk != nil {
				chunk.StartTimestampNanoseconds += int64(lag)
				chunk.EndTimestampNanoseconds += int64(lag)
			}
			select {
			case out <- chunk:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, nil
}

// Properties returns the wrapped microphone's properties.
func (m *Mic) Properties(ctx context.Context, extra map[string]interface{}) (rutils.Properties, error) {
	return m.mic.Properties(ctx, extra)
}

func (m *Mic) currentLag(ctx context.Context) (time.Duration, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.measuredAt.IsZero() && m.now().Sub(m.measuredAt) < remeasureEvery {
		return m.lag, nil
	}
	lag, err := m.measureLag(ctx)
	if err != nil {
		return 0, fmt.Errorf("measuring how far the microphone's clock is from the system clock: %w", err)
	}
	m.lag, m.measuredAt = lag, m.now()
	return lag, nil
}

func (m *Mic) forgetLag() {
	m.mu.Lock()
	m.measuredAt = time.Time{}
	m.mu.Unlock()
}

// measureLag asks for live audio, which the microphone stamps with its own
// idea of the present, and compares that stamp with the system clock.
func (m *Mic) measureLag(ctx context.Context) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	asked := m.now()
	chunks, err := m.mic.GetAudio(ctx, rutils.CodecPCM16, probeSeconds, 0, nil)
	if err != nil {
		return 0, err
	}
	for {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				return 0, errors.New("microphone returned no live audio")
			}
			if chunk == nil {
				continue
			}
			return asked.Sub(time.Unix(0, chunk.StartTimestampNanoseconds)), nil
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
}
