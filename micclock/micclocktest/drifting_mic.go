// Package micclocktest provides a simulated microphone whose clock drifts
// from the system clock, for tests of code that reads microphones.
package micclocktest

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
	sampleRateHz = 44100
	chunkLength  = 100 * time.Millisecond
	// bufferLength is how much history the simulated microphone keeps, matching
	// viam:system-audio:microphone.
	bufferLength = 30 * time.Second
)

// DriftingMic is a microphone that, like viam:system-audio:microphone, stamps
// audio by counting samples from when its stream started and rejects requests
// for timestamps it has not reached or no longer holds.
type DriftingMic struct {
	// AudioIn is nil; it satisfies the parts of the interface tests don't use.
	audioin.AudioIn

	clock     func() time.Time
	startedAt time.Time
	slowPPM   float64

	mu           sync.Mutex
	stuck        bool
	lastStartNs  int64
	requestCount int
}

// NewDriftingMic returns a microphone whose stream starts now by clock and
// whose sample clock runs slowPPM parts per million slower than clock
// (negative for faster).
func NewDriftingMic(clock func() time.Time, slowPPM float64) *DriftingMic {
	return &DriftingMic{clock: clock, startedAt: clock(), slowPPM: slowPPM}
}

// SetStuck makes every later GetAudio fail, as a microphone that has stopped
// responding would.
func (d *DriftingMic) SetStuck(stuck bool) {
	d.mu.Lock()
	d.stuck = stuck
	d.mu.Unlock()
}

// Requests reports how many times GetAudio has been called.
func (d *DriftingMic) Requests() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.requestCount
}

// LastCaptureTime reports when, by the system clock, the first sample of the
// most recently returned audio was really captured.
func (d *DriftingMic) LastCaptureTime() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	sinceStart := time.Duration(d.lastStartNs - d.startedAt.UnixNano())
	return d.startedAt.Add(time.Duration(float64(sinceStart) / d.rate()))
}

func (d *DriftingMic) rate() float64 {
	return 1 - d.slowPPM/1e6
}

// micNow is the timestamp the microphone gives a sample captured right now.
func (d *DriftingMic) micNow() int64 {
	sinceStart := d.clock().Sub(d.startedAt)
	return d.startedAt.Add(time.Duration(float64(sinceStart) * d.rate())).UnixNano()
}

// GetAudio returns loud PCM16 audio starting at previousTimestampNs on the
// microphone's own timeline, or at its present when previousTimestampNs is 0.
func (d *DriftingMic) GetAudio(
	ctx context.Context,
	codec string,
	durationSeconds float32,
	previousTimestampNs int64,
	extra map[string]interface{},
) (chan *audioin.AudioChunk, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requestCount++
	if d.stuck {
		return nil, errors.New("audio stream not initialized")
	}

	latest := d.micNow()
	startNs := previousTimestampNs
	switch {
	case previousTimestampNs == 0:
		startNs = latest
	case previousTimestampNs > latest:
		return nil, fmt.Errorf("requested timestamp %d is in the future (latest available: %d): audio not yet captured",
			previousTimestampNs, latest)
	case previousTimestampNs < latest-int64(bufferLength):
		return nil, errors.New("requested timestamp is too old - audio has been overwritten")
	}
	d.lastStartNs = startNs

	count := int(time.Duration(float64(durationSeconds)*float64(time.Second)) / chunkLength)
	if count < 1 {
		count = 1
	}
	out := make(chan *audioin.AudioChunk, count)
	for i := 0; i < count; i++ {
		chunkStart := startNs + int64(i)*int64(chunkLength)
		out <- &audioin.AudioChunk{
			AudioData:                 loudChunk,
			AudioInfo:                 &rutils.AudioInfo{Codec: rutils.CodecPCM16, SampleRateHz: sampleRateHz, NumChannels: 1},
			Sequence:                  int32(i),
			StartTimestampNanoseconds: chunkStart,
			EndTimestampNanoseconds:   chunkStart + int64(chunkLength),
		}
	}
	close(out)
	return out, nil
}

// loudChunk is shared by every returned chunk; readers must not modify it.
var loudChunk = loudPCM16(chunkLength)

// loudPCM16 is a half-scale square wave, well above any level threshold.
func loudPCM16(length time.Duration) []byte {
	samples := int(length.Seconds() * sampleRateHz)
	data := make([]byte, samples*2)
	for i := 0; i < samples; i++ {
		// Little-endian +16384 or -16384, flipping every 50 samples.
		if (i/50)%2 == 0 {
			data[2*i+1] = 0x40
		} else {
			data[2*i+1] = 0xC0
		}
	}
	return data
}
