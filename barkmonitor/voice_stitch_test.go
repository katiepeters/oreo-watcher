package barkmonitor

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

// testWAV builds a WAV holding a sine tone.
func testWAV(rate, channels, bits int, seconds, amp float64) []byte {
	n := int(float64(rate) * seconds)
	var data bytes.Buffer
	for i := 0; i < n; i++ {
		v := int16(amp * 32767 * math.Sin(2*math.Pi*220*float64(i)/float64(rate)))
		for c := 0; c < channels; c++ {
			_ = binary.Write(&data, binary.LittleEndian, v)
		}
	}
	var b bytes.Buffer
	w := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	w(uint32(36 + data.Len()))
	b.WriteString("WAVEfmt ")
	w(uint32(16))
	w(uint16(1))
	w(uint16(channels))
	w(uint32(rate))
	w(uint32(rate * channels * bits / 8))
	w(uint16(channels * bits / 8))
	w(uint16(bits))
	b.WriteString("data")
	w(uint32(data.Len()))
	b.Write(data.Bytes())
	return b.Bytes()
}

func samplesOf(pcm []byte) []float64 {
	out := make([]float64, len(pcm)/2)
	for i := range out {
		out[i] = float64(int16(binary.LittleEndian.Uint16(pcm[2*i:]))) / 32768
	}
	return out
}

func rms(s []float64) float64 {
	var sum float64
	for _, v := range s {
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(s)))
}

func TestStitchJoinsClipsWithAShortPause(t *testing.T) {
	pcm, info, err := stitchVoice([][]byte{testWAV(48000, 1, 16, 0.5, 0.3), testWAV(48000, 1, 16, 0.4, 0.3)})
	if err != nil {
		t.Fatal(err)
	}
	if info.SampleRateHz != 48000 || info.NumChannels != 1 {
		t.Fatalf("info = %+v", info)
	}
	want := int(0.5*48000) + int(stitchGapSec*48000) + int(0.4*48000)
	if got := len(pcm) / 2; got != want {
		t.Fatalf("got %d samples, want %d", got, want)
	}
	gap := samplesOf(pcm)[int(0.5*48000) : int(0.5*48000)+int(stitchGapSec*48000)]
	if rms(gap) != 0 {
		t.Fatal("the pause between clips isn't silent")
	}
}

func TestStitchEvensOutLoudAndQuietTakes(t *testing.T) {
	pcm, _, err := stitchVoice([][]byte{testWAV(16000, 1, 16, 0.5, 0.05), testWAV(16000, 1, 16, 0.5, 0.6)})
	if err != nil {
		t.Fatal(err)
	}
	s := samplesOf(pcm)
	quiet, loud := rms(s[:8000]), rms(s[len(s)-8000:])
	if math.Abs(quiet-loud)/loud > 0.05 {
		t.Fatalf("clip levels differ after stitching: %.3f vs %.3f RMS", quiet, loud)
	}
	if math.Abs(loud-stitchTargetRMS) > 0.01 {
		t.Fatalf("level %.3f, want about %.2f", loud, stitchTargetRMS)
	}
}

func TestStitchNeverExceedsThePeakLimit(t *testing.T) {
	// Quiet speech with one loud click: the loudness target alone would push the click to clipping.
	wav := testWAV(16000, 1, 16, 0.5, 0.02)
	binary.LittleEndian.PutUint16(wav[44+2*4000:], uint16(16384))
	pcm, _, err := stitchVoice([][]byte{wav})
	if err != nil {
		t.Fatal(err)
	}
	peak := 0.0
	for _, v := range samplesOf(pcm) {
		peak = math.Max(peak, math.Abs(v))
	}
	if peak > stitchPeakLimit+1e-3 || peak < stitchPeakLimit-0.01 {
		t.Fatalf("peak %.3f, want it held at the %.2f limit", peak, stitchPeakLimit)
	}
}

func TestStitchDoesNotBoostNearSilenceIntoHiss(t *testing.T) {
	pcm, _, err := stitchVoice([][]byte{testWAV(16000, 1, 16, 0.5, 0.001)})
	if err != nil {
		t.Fatal(err)
	}
	if got := rms(samplesOf(pcm)); got > 0.001*stitchMaxGain {
		t.Fatalf("near-silent clip boosted to %.4f RMS", got)
	}
}

func TestStitchResamplesToTheFirstClipsRate(t *testing.T) {
	pcm, info, err := stitchVoice([][]byte{testWAV(48000, 1, 16, 0.5, 0.3), testWAV(24000, 1, 16, 0.5, 0.3)})
	if err != nil {
		t.Fatal(err)
	}
	want := int(0.5*48000)*2 + int(stitchGapSec*48000)
	if info.SampleRateHz != 48000 || len(pcm)/2 != want {
		t.Fatalf("rate %d, %d samples; want 48000 and %d", info.SampleRateHz, len(pcm)/2, want)
	}
}

func TestStitchFadesClipEdges(t *testing.T) {
	pcm, _, err := stitchVoice([][]byte{testWAV(16000, 1, 16, 0.5, 0.5)})
	if err != nil {
		t.Fatal(err)
	}
	s := samplesOf(pcm)
	if s[0] != 0 || s[len(s)-1] != 0 {
		t.Fatalf("edges not faded: first %.3f, last %.3f", s[0], s[len(s)-1])
	}
}

func TestStitchRejectsClipsItCantJoin(t *testing.T) {
	for name, clips := range map[string][][]byte{
		"no clips":    nil,
		"stereo clip": {testWAV(16000, 2, 16, 0.2, 0.3)},
		"8-bit clip":  {testWAV(16000, 1, 8, 0.2, 0.3)},
		"not a WAV":   {[]byte("nope")},
	} {
		if _, _, err := stitchVoice(clips); err == nil {
			t.Errorf("%s: stitched without error", name)
		}
	}
}
