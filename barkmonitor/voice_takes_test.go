package barkmonitor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"go.viam.com/rdk/app"
)

type fakeVoiceSource struct {
	refs      []voiceTakeRef
	audio     map[string][]byte
	downloads []string
	listErr   error
}

func (f *fakeVoiceSource) listVoiceTakes(context.Context) ([]voiceTakeRef, error) {
	return f.refs, f.listErr
}

func (f *fakeVoiceSource) downloadVoiceTake(_ context.Context, id string) ([]byte, error) {
	f.downloads = append(f.downloads, id)
	wav, ok := f.audio[id]
	if !ok {
		return nil, errors.New("not found")
	}
	return wav, nil
}

func fakeWAV(tag string) []byte {
	return append([]byte("RIFF\x00\x00\x00\x00WAVE"), tag...)
}

var t0 = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

func newTestLibrary(t *testing.T, src voiceTakeSource) (*voiceLibrary, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "voice-takes")
	v, err := newVoiceLibrary(dir, src)
	if err != nil {
		t.Fatal(err)
	}
	return v, dir
}

func mustSync(t *testing.T, v *voiceLibrary) voiceSyncResult {
	t.Helper()
	res, err := v.sync(context.Background())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	return res
}

func TestVoiceSyncKeepsUpToThreeNewestTakesPerLineAsVariants(t *testing.T) {
	src := &fakeVoiceSource{audio: map[string][]byte{}}
	for i, id := range []string{"t1", "t2", "t3", "t4"} {
		src.refs = append(src.refs, voiceTakeRef{ID: id, LineID: "warn-quiet", RecordedAt: t0.Add(time.Duration(i) * time.Minute)})
		src.audio[id] = fakeWAV(id)
	}
	src.refs = append(src.refs, voiceTakeRef{ID: "oreo", LineID: "dog-oreo-call", RecordedAt: t0})
	src.audio["oreo"] = fakeWAV("oreo")
	v, _ := newTestLibrary(t, src)

	res := mustSync(t, v)
	if res.Downloaded != 4 || res.Held != 2 {
		t.Fatalf("result = %+v, want 4 downloaded (3 variants + 1), 2 lines held", res)
	}
	if got := v.variantCounts(); got["warn-quiet"] != 3 || got["dog-oreo-call"] != 1 {
		t.Fatalf("variant counts = %v", got)
	}
	for i, want := range []string{"t4", "t3", "t2"} {
		if wav, _ := v.variant("warn-quiet", i); string(wav) != string(fakeWAV(want)) {
			t.Fatalf("variant %d = %q, want %s (newest first)", i, wav, want)
		}
	}
	if slices.Contains(src.downloads, "t1") {
		t.Fatalf("downloaded the fourth-newest take: %v", src.downloads)
	}
}

func TestVoiceSyncSkipsTakesAlreadyHeld(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": fakeWAV("a")},
	}
	v, _ := newTestLibrary(t, src)
	mustSync(t, v)
	res := mustSync(t, v)
	if res.Downloaded != 0 || len(src.downloads) != 1 {
		t.Fatalf("second sync downloaded again: result %+v, downloads %v", res, src.downloads)
	}
}

func TestVoiceSyncAddsARerecordingAsTheNewestVariant(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": fakeWAV("a"), "b": fakeWAV("b")},
	}
	v, _ := newTestLibrary(t, src)
	mustSync(t, v)

	src.refs = append(src.refs, voiceTakeRef{ID: "b", LineID: "warn-quiet", RecordedAt: t0.Add(time.Hour)})
	res := mustSync(t, v)
	if res.Downloaded != 1 {
		t.Fatalf("re-recording downloaded %d takes, want only the new one", res.Downloaded)
	}
	newest, _ := v.variant("warn-quiet", 0)
	older, _ := v.variant("warn-quiet", 1)
	if string(newest) != string(fakeWAV("b")) || string(older) != string(fakeWAV("a")) {
		t.Fatalf("variants = %q, %q; want b then a", newest, older)
	}
}

func TestVoiceSyncDropsVariantsPushedOutByNewerTakes(t *testing.T) {
	src := &fakeVoiceSource{audio: map[string][]byte{}}
	add := func(id string, at time.Duration) {
		src.refs = append(src.refs, voiceTakeRef{ID: id, LineID: "warn-quiet", RecordedAt: t0.Add(at)})
		src.audio[id] = fakeWAV(id)
	}
	add("a", 0)
	add("b", time.Minute)
	add("c", 2*time.Minute)
	v, dir := newTestLibrary(t, src)
	mustSync(t, v)

	add("d", 3*time.Minute)
	res := mustSync(t, v)
	if res.Removed != 1 || v.variantCounts()["warn-quiet"] != 3 {
		t.Fatalf("result = %+v, counts %v; want the oldest variant removed", res, v.variantCounts())
	}
	if fileExists(filepath.Join(dir, "warn-quiet", takeFileName("a"))) {
		t.Fatal("pushed-out variant still on disk")
	}
}

func TestVoiceSyncRemovesLinesDeletedInTheApp(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": fakeWAV("a")},
	}
	v, dir := newTestLibrary(t, src)
	mustSync(t, v)

	src.refs = nil
	res := mustSync(t, v)
	if res.Removed != 1 || res.Held != 0 {
		t.Fatalf("result = %+v, want 1 removed, 0 held", res)
	}
	if _, err := os.Stat(filepath.Join(dir, "warn-quiet")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted line's directory still on disk: %v", err)
	}
	if _, ok := v.variant("warn-quiet", 0); ok {
		t.Fatal("deleted line still playable")
	}
}

func TestVoiceSyncNeverWritesOutsideItsDirectory(t *testing.T) {
	src := &fakeVoiceSource{
		refs: []voiceTakeRef{
			{ID: "x", LineID: "../../etc/evil", RecordedAt: t0},
			{ID: "y", LineID: "Warn Quiet", RecordedAt: t0},
		},
		audio: map[string][]byte{"x": fakeWAV("x"), "y": fakeWAV("y")},
	}
	v, dir := newTestLibrary(t, src)
	res := mustSync(t, v)
	if res.Held != 0 || len(res.Skipped) != 2 || len(src.downloads) != 0 {
		t.Fatalf("result = %+v, downloads %v; want both takes skipped without downloading", res, src.downloads)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != voiceManifestName {
			t.Fatalf("unexpected file %q in takes dir", e.Name())
		}
	}
}

func TestVoiceSyncKeepsThePreviousTakeWhenADownloadFails(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": fakeWAV("a")},
	}
	v, _ := newTestLibrary(t, src)
	mustSync(t, v)

	src.refs = append(src.refs, voiceTakeRef{ID: "missing", LineID: "warn-quiet", RecordedAt: t0.Add(time.Hour)})
	if _, err := v.sync(context.Background()); err == nil {
		t.Fatal("sync hid a failed download")
	}
	if wav, ok := v.variant("warn-quiet", 0); !ok || string(wav) != string(fakeWAV("a")) {
		t.Fatalf("warn-quiet = %q, want the previous take kept", wav)
	}
}

func TestVoiceSyncRejectsNonWAVDownloads(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": []byte("<html>error</html>")},
	}
	v, _ := newTestLibrary(t, src)
	if _, err := v.sync(context.Background()); err == nil {
		t.Fatal("sync accepted a non-WAV take")
	}
	if _, ok := v.variant("warn-quiet", 0); ok {
		t.Fatal("non-WAV take is playable")
	}
}

func TestVoiceSyncListFailureChangesNothing(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": fakeWAV("a")},
	}
	v, _ := newTestLibrary(t, src)
	mustSync(t, v)

	src.refs, src.listErr = nil, errors.New("offline")
	if _, err := v.sync(context.Background()); err == nil {
		t.Fatal("sync hid a list failure")
	}
	if _, ok := v.variant("warn-quiet", 0); !ok {
		t.Fatal("an offline sync deleted a held take")
	}
}

func TestVoiceLibraryRemembersTakesAcrossRestarts(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": fakeWAV("a")},
	}
	v, dir := newTestLibrary(t, src)
	mustSync(t, v)

	restarted, err := newVoiceLibrary(dir, src)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := restarted.variant("warn-quiet", 0); !ok {
		t.Fatal("take not playable after restart, before any sync")
	}
	if res := mustSync(t, restarted); res.Downloaded != 0 {
		t.Fatalf("restart re-downloaded held takes: %+v", res)
	}
}

func TestVoiceTakeFromMetadata(t *testing.T) {
	m := &app.BinaryMetadata{
		BinaryDataID:    "org/loc/abc",
		TimeReceived:    t0,
		CaptureMetadata: app.CaptureMetadata{Tags: []string{"voice-dog:Oreo", "voice-line:dog-oreo-call", "voice-recording"}},
	}
	ref, ok := voiceTakeFromMetadata(m)
	if !ok || ref != (voiceTakeRef{ID: "org/loc/abc", LineID: "dog-oreo-call", RecordedAt: t0}) {
		t.Fatalf("got %+v, %v", ref, ok)
	}
	for _, tags := range [][]string{{"voice-line:warn-quiet"}, {"voice-recording"}, {"unconfirmed-bark"}} {
		if _, ok := voiceTakeFromMetadata(&app.BinaryMetadata{BinaryDataID: "x", CaptureMetadata: app.CaptureMetadata{Tags: tags}}); ok {
			t.Fatalf("tags %v read as a voice take", tags)
		}
	}
}

func TestVoiceStatusListsHeldLines(t *testing.T) {
	src := &fakeVoiceSource{
		refs: []voiceTakeRef{
			{ID: "a", LineID: "warn-quiet", RecordedAt: t0},
			{ID: "b", LineID: "dog-oreo-call", RecordedAt: t0},
		},
		audio: map[string][]byte{"a": fakeWAV("a"), "b": fakeWAV("b")},
	}
	v, _ := newTestLibrary(t, src)
	mustSync(t, v)
	st := v.status()
	var lines []string
	for _, l := range st["lines"].([]any) {
		lines = append(lines, l.(string))
	}
	if !sort.StringsAreSorted(lines) || len(lines) != 2 || st["count"] != 2 || st["takes"] != 2 || st["last_sync"] == nil {
		t.Fatalf("status = %v", st)
	}
}

func TestVoiceSyncReplacesAnUnreadableManifestByRedownloading(t *testing.T) {
	src := &fakeVoiceSource{
		refs:  []voiceTakeRef{{ID: "a", LineID: "warn-quiet", RecordedAt: t0}},
		audio: map[string][]byte{"a": fakeWAV("a")},
	}
	dir := filepath.Join(t.TempDir(), "voice-takes")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, voiceManifestName), []byte(`{"warn-quiet":{"take_id":"old"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	v, err := newVoiceLibrary(dir, src)
	if err != nil {
		t.Fatal(err)
	}
	if res := mustSync(t, v); res.Downloaded != 1 {
		t.Fatalf("result = %+v, want the take re-downloaded", res)
	}
}
