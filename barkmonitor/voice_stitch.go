package barkmonitor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	rutils "go.viam.com/rdk/utils"
)

// Stitching joins a phrase's clips into one sound. Each clip was recorded on its own, possibly
// at a different distance from the mic, so clips are matched in loudness before joining.
const (
	stitchGapSec     = 0.15 // pause between clips, like the pause after "Oreo!"
	stitchFadeSec    = 0.01 // smooths each clip's edges so joins don't click
	stitchTargetRMS  = 0.1  // about -20 dBFS: clear speech level
	stitchPeakLimit  = 0.9  // never louder than this, whatever the RMS target asks for
	stitchMaxGain    = 8.0  // don't amplify a near-silent take into hiss
	wavBitsOffset    = 34
	wavPCM16BitDepth = 16
)

// decodeVoiceClip reads a mono 16-bit WAV as samples in [-1, 1].
func decodeVoiceClip(wav []byte) ([]float64, int, error) {
	pcm, info, err := wavToPCM(wav)
	if err != nil {
		return nil, 0, err
	}
	if info.NumChannels != 1 {
		return nil, 0, fmt.Errorf("want mono, got %d channels", info.NumChannels)
	}
	if bits := binary.LittleEndian.Uint16(wav[wavBitsOffset:]); bits != wavPCM16BitDepth {
		return nil, 0, fmt.Errorf("want 16-bit samples, got %d-bit", bits)
	}
	if info.SampleRateHz <= 0 {
		return nil, 0, errors.New("invalid sample rate")
	}
	out := make([]float64, len(pcm)/2)
	for i := range out {
		out[i] = float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768
	}
	return out, int(info.SampleRateHz), nil
}

func resampleLinear(in []float64, from, to int) []float64 {
	if from == to || len(in) == 0 {
		return in
	}
	n := int(math.Round(float64(len(in)) * float64(to) / float64(from)))
	out := make([]float64, n)
	ratio := float64(from) / float64(to)
	for i := range out {
		pos := float64(i) * ratio
		j := int(pos)
		if j >= len(in)-1 {
			out[i] = in[len(in)-1]
			continue
		}
		frac := pos - float64(j)
		out[i] = in[j]*(1-frac) + in[j+1]*frac
	}
	return out
}

// levelClip scales a clip toward the target loudness without exceeding the peak limit.
func levelClip(s []float64) {
	var sum, peak float64
	for _, v := range s {
		sum += v * v
		peak = math.Max(peak, math.Abs(v))
	}
	if peak == 0 {
		return
	}
	rms := math.Sqrt(sum / float64(len(s)))
	gain := math.Min(stitchTargetRMS/rms, stitchPeakLimit/peak)
	gain = math.Min(gain, stitchMaxGain)
	for i := range s {
		s[i] *= gain
	}
}

func fadeEdges(s []float64, rate int) {
	n := min(int(stitchFadeSec*float64(rate)), len(s)/2)
	for i := 0; i < n; i++ {
		g := float64(i) / float64(n)
		s[i] *= g
		s[len(s)-1-i] *= g
	}
}

// stitchVoice joins clips into one mono 16-bit PCM sound at the first clip's sample rate.
func stitchVoice(wavs [][]byte) ([]byte, *rutils.AudioInfo, error) {
	if len(wavs) == 0 {
		return nil, nil, errors.New("no clips to stitch")
	}
	var out []float64
	rate := 0
	for i, wav := range wavs {
		s, r, err := decodeVoiceClip(wav)
		if err != nil {
			return nil, nil, fmt.Errorf("clip %d: %w", i, err)
		}
		if rate == 0 {
			rate = r
		}
		s = resampleLinear(s, r, rate)
		levelClip(s)
		fadeEdges(s, rate)
		if i > 0 {
			out = append(out, make([]float64, int(stitchGapSec*float64(rate)))...)
		}
		out = append(out, s...)
	}
	pcm := make([]byte, 2*len(out))
	for i, v := range out {
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(math.Round(math.Max(-1, math.Min(1, v))*32767))))
	}
	return pcm, &rutils.AudioInfo{Codec: rutils.CodecPCM16, SampleRateHz: int32(rate), NumChannels: 1}, nil
}
