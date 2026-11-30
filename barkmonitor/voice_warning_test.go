package barkmonitor

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.viam.com/rdk/logging"
)

// voiceMonitor builds a bark monitor whose voice library holds the given lines, each a short tone.
func voiceMonitor(t *testing.T, lines map[string][]byte) *barkMonitor {
	t.Helper()
	src := &fakeVoiceSource{audio: map[string][]byte{}}
	for line, wav := range lines {
		id := "take-" + line
		src.refs = append(src.refs, voiceTakeRef{ID: id, LineID: line, RecordedAt: t0})
		src.audio[id] = wav
	}
	dir := filepath.Join(t.TempDir(), "voice-takes")
	lib, err := newVoiceLibrary(dir, src)
	if err != nil {
		t.Fatal(err)
	}
	mustSync(t, lib)
	return &barkMonitor{
		logger:  logging.NewTestLogger(t),
		voice:   lib,
		phrases: testPicker(filepath.Join(dir, phraseHistoryName)),
	}
}

func tone() []byte { return testWAV(16000, 1, 16, 0.4, 0.3) }

func TestWarningPlaysLeaveItWithoutVoiceTakes(t *testing.T) {
	b := &barkMonitor{logger: logging.NewTestLogger(t)}
	if w := b.prepareWarning([]string{"oreo"}, 1); w.label != "leave_it" || w.phrase != "" || len(w.pcm) == 0 {
		t.Fatalf("got label %q, phrase %q, %d bytes", w.label, w.phrase, len(w.pcm))
	}
}

func TestWarningSpeaksInTheOwnersVoice(t *testing.T) {
	b := voiceMonitor(t, map[string][]byte{"warn-quiet": tone(), "dog-oreo-call": tone()})
	w := b.prepareWarning([]string{"oreo"}, 1)
	if w.label != "voice" || !strings.HasPrefix(w.phrase, "w1-") || !strings.Contains(w.phrase, "warn-quiet") {
		t.Fatalf("got label %q, phrase %q", w.label, w.phrase)
	}
	if pcmDuration(w.pcm, w.info) < 300*time.Millisecond {
		t.Fatal("voice warning has no audio")
	}
}

func TestSecondWarningUsesFirmerLines(t *testing.T) {
	b := voiceMonitor(t, map[string][]byte{"warn-quiet": tone(), "firm-thats-enough": tone(), "dog-oreo-call": tone()})
	for i := 0; i < 10; i++ {
		w := b.prepareWarning([]string{"oreo"}, 2)
		if w.label != "voice" || !strings.Contains(w.phrase, "firm-thats-enough") {
			t.Fatalf("second warning: label %q, phrase %q", w.label, w.phrase)
		}
	}
}

func TestWarningFallsBackWhenNoPhraseFitsTheStage(t *testing.T) {
	b := voiceMonitor(t, map[string][]byte{"firm-quiet": tone(), "praise-good-job": tone()})
	if w := b.prepareWarning(nil, 1); w.label != "leave_it" {
		t.Fatalf("first warning with only firm lines played %q", w.label)
	}
}

func TestWarningFallsBackWhenATakeCantBeStitched(t *testing.T) {
	b := voiceMonitor(t, map[string][]byte{"warn-quiet": testWAV(16000, 2, 16, 0.4, 0.3)})
	if w := b.prepareWarning(nil, 1); w.label != "leave_it" || len(w.pcm) == 0 {
		t.Fatalf("stereo take: played %q with %d bytes", w.label, len(w.pcm))
	}
}

func TestConfiguredWarningSoundStillWins(t *testing.T) {
	b := voiceMonitor(t, map[string][]byte{"warn-quiet": tone()})
	b.defaultWarnSound = tone()
	if w := b.prepareWarning(nil, 1); w.label != "custom" {
		t.Fatalf("configured sound lost to %q", w.label)
	}
}

func TestVoiceWarningHistoryIsSavedAfterEachPick(t *testing.T) {
	b := voiceMonitor(t, map[string][]byte{"warn-quiet": tone(), "warn-hush": tone()})
	first := b.prepareWarning(nil, 1)
	restarted := &barkMonitor{logger: b.logger, voice: b.voice, phrases: testPicker(b.phrases.path)}
	if second := restarted.prepareWarning(nil, 1); second.phrase == first.phrase {
		t.Fatalf("after a restart the next warning repeated %q", first.phrase)
	}
}

func TestSessionReadingRecordsEachWarningsPhrase(t *testing.T) {
	s := &completedSession{Warn1Fired: true, Warn2Fired: true, WarningSound: "voice", Warn1Phrase: "w1-warn:warn-quiet", Warn2Phrase: "w2-firm:firm-quiet"}
	r := sessionReading(s)
	if r["warning_sound"] != "voice" || r["warn1_phrase"] != "w1-warn:warn-quiet" || r["warn2_phrase"] != "w2-firm:firm-quiet" {
		t.Fatalf("reading = %v", r)
	}
	if _, ok := sessionReading(&completedSession{WarningSound: "leave_it"})["warn1_phrase"]; ok {
		t.Fatal("reading names a phrase for a non-voice warning")
	}
}
