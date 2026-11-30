package barkmonitor

import (
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.viam.com/rdk/app"
	"go.viam.com/rdk/components/audioin"
	"go.viam.com/rdk/components/audioout"
	"go.viam.com/rdk/components/sensor"
	"go.viam.com/rdk/data"
	"go.viam.com/rdk/logging"
	"go.viam.com/rdk/resource"
	"go.viam.com/rdk/services/video"
	"go.viam.com/rdk/services/vision"
	rutils "go.viam.com/rdk/utils"

	filteredmic "github.com/katie-viam/oreo-watcher/filteredmic"
	"github.com/katie-viam/oreo-watcher/inferencetiming"
	"github.com/katie-viam/oreo-watcher/micclock"
	"github.com/katie-viam/oreo-watcher/modestate"
	spectrogramcam "github.com/katie-viam/oreo-watcher/spectrogramcam"
)

//go:embed sounds/leave_it.wav
var leaveItSound []byte

//go:embed sounds/good_job.wav
var goodJobSound []byte

// Model is the model triple for the bark-monitor sensor component.
var Model = resource.NewModel("katie-viam", "oreo-watcher", "bark-monitor")

func init() {
	resource.RegisterComponent(sensor.API, Model, resource.Registration[sensor.Sensor, *Config]{
		Constructor: newBarkMonitor,
	})
}

const recordingDir = "/root/bark-recordings"

// Candidate-upload data is attributed to these fixed component names rather
// than this sensor's own name — matching learningmode's convention, so
// candidate uploads from either detection backend land under the same
// filter-mic/spectro-cam grouping in the Data tab.
const (
	uploadComponentNameAudio       = "filter-mic"
	uploadComponentNameSpectrogram = "spectro-cam"
)

type namedVideoSvc struct {
	name string
	svc  video.Service
}

// Config holds the component configuration.
type Config struct {
	FilteredMic        string   `json:"filtered_mic"`
	VisionService      string   `json:"vision_service"`
	ClassifierCamera   string   `json:"classifier_camera"`    // spectrogram-cam-classifier
	GapSeconds         float64  `json:"gap_seconds"`          // gap without bark that ends a session (default 10)
	SecondWarnSeconds  float64  `json:"second_warn_seconds"`  // seconds from session start for 2nd warning (default 30)
	ThirdActionSeconds float64  `json:"third_action_seconds"` // seconds from session start for 3rd action (default 60)
	RecordingMic       string   `json:"recording_mic"`        // optional: raw mic for continuous session recording
	VideoServices      []string `json:"video_services"`       // optional: video service names to clip during sessions
	Speaker            string   `json:"speaker"`              // optional: audio_out component for playing warning sounds
	ClipPadSeconds     float64  `json:"clip_pad_seconds"`     // seconds to include before/after session in clips (default 3)
	// StoreVideoClips controls whether video_services are actually recorded and
	// muxed into stored clips during a session. Real cameras remain viewable
	// live either way (standard Viam camera streaming, unrelated to this flag) —
	// this only gates persisting recordings to disk. Defaults to false
	// (live-view-only), since this deploys in other people's homes; set true on
	// a machine where storing footage is acceptable (e.g. your own).
	StoreVideoClips bool `json:"store_video_clips"`

	// Custom sounds: a configured static WAV file always takes precedence — a
	// per-dog file only applies when exactly one dog was identified (a single
	// static clip can't represent multiple dogs barking together), then the
	// generic default path. With nothing configured, warnings come from the
	// rotation in warning_sounds.go and the session-end sound is the built-in
	// "good job" recording.
	WarningSoundPath string            `json:"warning_sound_path"`  // optional: filesystem path to default warning WAV
	GoodJobSoundPath string            `json:"good_job_sound_path"` // optional: filesystem path to default good-job WAV
	DogWarningSounds map[string]string `json:"dog_warning_sounds"`  // dog name -> WAV path
	DogGoodJobSounds map[string]string `json:"dog_good_job_sounds"` // dog name -> WAV path
}

// Validate ensures the config is valid and returns required dependencies.
func (c *Config) Validate(path string) ([]string, []string, error) {
	if c.FilteredMic == "" {
		return nil, nil, fmt.Errorf("filtered_mic is required")
	}
	if c.VisionService == "" {
		return nil, nil, fmt.Errorf("vision_service is required")
	}
	if c.ClassifierCamera == "" {
		return nil, nil, fmt.Errorf("classifier_camera is required")
	}
	required := []string{c.FilteredMic, c.VisionService}
	if c.RecordingMic != "" {
		required = append(required, c.RecordingMic)
	}
	if c.Speaker != "" {
		required = append(required, c.Speaker)
	}
	return required, c.VideoServices, nil
}

type completedSession struct {
	Start             time.Time
	End               time.Time
	BarkCount         int
	MinDB             float64
	MaxDB             float64
	Warn1Fired        bool
	Warn2Fired        bool
	SecsAfterLastWarn float64 // seconds from last warning to session end; small = warning was effective
	ClassifyErrors    int     // classification failures during the session
	// WarningSound is what the session's first warning played: "voice" for a
	// phrase in the owner's voice, "custom" for a configured override file, or
	// "leave_it" for the built-in recording.
	WarningSound string
	// Warn1/Warn2Phrase identify the voice phrase each warning played
	// (template and lines), so effectiveness can be compared per phrase.
	// Empty when that warning wasn't a voice phrase.
	Warn1Phrase string
	Warn2Phrase string
	// WarningsCancelled is true if someone cancelled the session's warnings,
	// so its timing says nothing about how well the warning sound worked.
	WarningsCancelled bool
}

type barkMonitor struct {
	resource.Named
	resource.AlwaysRebuild

	audioCache       filteredmic.AudioCapture
	visSvc           vision.Service
	classifierCamera string
	recordingDir     string
	recordingMic     *micclock.Mic     // raw mic for continuous session recording; nil if not configured
	speaker          audioout.AudioOut // audio_out component for playing sounds; nil if not configured
	videoServices    []namedVideoSvc   // video services to clip during sessions
	// sessionCamerasAllowed records whether cameras were allowed when the
	// current session started. A clip spans the whole session, so footage is
	// only kept if cameras were allowed at both the start and the end.
	sessionCamerasAllowed bool
	// camerasAllowed is modestate.CameraCaptureAllowed outside tests.
	camerasAllowed func() bool
	clipPad        time.Duration // extra time to include before/after session in clips
	name           resource.Name
	logger         logging.Logger

	// dataClient/partID feed classified spectrograms back into the same
	// review queue Learning Mode uses (tagged <dog>-bark-candidate /
	// no-bark-candidate). dataClient is nil if it couldn't be constructed
	// (e.g. VIAM_API_KEY/VIAM_API_KEY_ID unset) — this is a soft failure,
	// since core bark detection/warnings don't depend on it.
	dataClient *app.DataClient
	partID     string

	// Static sounds loaded once at construction from configured filesystem
	// paths, if any. nil/empty when not configured — see prepareWarning
	// and goodJobSoundFor for how these combine with the built-in sounds.
	defaultWarnSound    []byte
	defaultGoodJobSound []byte
	dogWarnSounds       map[string][]byte
	dogGoodJobSounds    map[string][]byte

	gapDur    time.Duration
	warnDur   time.Duration
	actionDur time.Duration

	mu sync.Mutex

	// Active session state.
	inSession      bool
	sessionStart   time.Time
	lastBarkTime   time.Time
	lastWarnTime   time.Time
	minDB          float64
	maxDB          float64
	barkCount      int
	warn1Played    bool
	warn2Played    bool
	classifyErrors int
	// warningsCancelled is set by the cancel_warning command: the rest of the
	// session (and its good-job sound) stays silent. Reset when a new session
	// starts.
	warningsCancelled bool
	// sessionDogs holds the most recently detected dog name(s) for the
	// active (or just-ended) session, used to pick per-dog sounds. Not
	// cleared on session end, so onGoodJob (which fires shortly after) still
	// picks the right dog's sound.
	sessionDogs []string
	// warningSound and the phrases record what each warning actually played,
	// for the session reading.
	warningSound string
	warn1Phrase  string
	warn2Phrase  string

	// Continuous recording state (nil when not in a session).
	recordCancel   context.CancelFunc
	recordDone     chan struct{}
	recordedChunks []*audioin.AudioChunk

	// Timers (all stopped/replaced under mu).
	endTimer     *time.Timer
	warn2Timer   *time.Timer
	actionTimer  *time.Timer
	goodJobTimer *time.Timer // fires at gapDur after last bark to play the good-job sound

	// Cancel func and token for an in-progress good-job playback; nil/0 when not playing.
	goodJobCancel context.CancelFunc
	goodJobToken  int

	// Completed session waiting to be consumed by Readings().
	pending   *completedSession
	closed    chan struct{}
	closeOnce sync.Once

	// voice holds the owner's recorded voice takes locally; nil when the cloud client isn't available.
	voice *voiceLibrary
	// phrases picks which voice phrase each warning plays; its history persists next to the takes.
	phrases *phrasePicker
}

func newBarkMonitor(ctx context.Context, deps resource.Dependencies, conf resource.Config, logger logging.Logger) (sensor.Sensor, error) {
	cfg, err := resource.NativeConfig[*Config](conf)
	if err != nil {
		return nil, err
	}

	dep, ok := deps[audioin.Named(cfg.FilteredMic)]
	if !ok {
		return nil, fmt.Errorf("filtered_mic %q not found in dependencies", cfg.FilteredMic)
	}
	cache, ok := dep.(filteredmic.AudioCapture)
	if !ok {
		return nil, fmt.Errorf("dependency %q does not implement AudioCapture; make sure it is a filtered-mic component", cfg.FilteredMic)
	}

	depRaw, ok := deps[vision.Named(cfg.VisionService)]
	if !ok {
		return nil, fmt.Errorf("vision service %q not found in dependencies", cfg.VisionService)
	}
	visSvc, ok := depRaw.(vision.Service)
	if !ok {
		return nil, fmt.Errorf("dependency %q is not a vision service", cfg.VisionService)
	}

	var recordingMic *micclock.Mic
	if cfg.RecordingMic != "" {
		micDep, ok := deps[audioin.Named(cfg.RecordingMic)]
		if !ok {
			return nil, fmt.Errorf("recording_mic %q not found in dependencies", cfg.RecordingMic)
		}
		rawMic, ok := micDep.(audioin.AudioIn)
		if !ok {
			return nil, fmt.Errorf("dependency %q is not an audio_in component", cfg.RecordingMic)
		}
		recordingMic = micclock.New(rawMic)
	}

	var speaker audioout.AudioOut
	if cfg.Speaker != "" {
		spDep, ok := deps[audioout.Named(cfg.Speaker)]
		if !ok {
			return nil, fmt.Errorf("speaker %q not found in dependencies", cfg.Speaker)
		}
		speaker, ok = spDep.(audioout.AudioOut)
		if !ok {
			return nil, fmt.Errorf("dependency %q is not an audio_out component", cfg.Speaker)
		}
		logTTSEngine(logger)
	}

	var videoServices []namedVideoSvc
	if cfg.StoreVideoClips {
		for _, svcName := range cfg.VideoServices {
			d, ok := deps[video.Named(svcName)]
			if !ok {
				logger.Warnw("video service not available, skipping", "service", svcName)
				continue
			}
			svc, ok := d.(video.Service)
			if !ok {
				logger.Warnw("dependency is not a video service, skipping", "service", svcName)
				continue
			}
			videoServices = append(videoServices, namedVideoSvc{name: svcName, svc: svc})
		}
	} else if len(cfg.VideoServices) > 0 {
		logger.Infof("store_video_clips is false: configured video_services %v will remain live-viewable only, not recorded", cfg.VideoServices)
	}

	gapSec := cfg.GapSeconds
	if gapSec <= 0 {
		gapSec = 10
	}
	warnSec := cfg.SecondWarnSeconds
	if warnSec <= 0 {
		warnSec = 30
	}
	actionSec := cfg.ThirdActionSeconds
	if actionSec <= 0 {
		actionSec = 60
	}
	clipPadSec := cfg.ClipPadSeconds
	if clipPadSec <= 0 {
		clipPadSec = 3
	}

	if cfg.RecordingMic != "" || len(videoServices) > 0 {
		if err := os.MkdirAll(recordingDir, 0o755); err != nil {
			return nil, fmt.Errorf("creating recording dir %q: %w", recordingDir, err)
		}
	}

	var dataClient *app.DataClient
	var partID string
	if viamClient, err := app.CreateViamClientFromEnvVars(ctx, nil, logger); err != nil {
		logger.Warnw("could not connect to Viam app API; classified spectrograms will not be uploaded for review",
			"error", err)
	} else {
		dataClient = viamClient.DataClient()
		partID = os.Getenv(rutils.MachinePartIDEnvVar)
		if partID == "" {
			logger.Warnw("env var not set; classified spectrograms will not be uploaded for review",
				"env_var", rutils.MachinePartIDEnvVar)
			dataClient = nil
		}
	}

	// Static sounds are optional — nothing configured just means
	// prepareWarning/goodJobSoundFor use the built-in sounds.
	// A configured path that fails to load is a soft failure (logged, not
	// fatal), same reasoning as the dataClient setup above.
	var defaultWarnSound, defaultGoodJobSound []byte
	if cfg.WarningSoundPath != "" {
		if snd, err := loadSound(cfg.WarningSoundPath, nil); err != nil {
			logger.Warnw("failed to load warning_sound_path, will fall back to the built-in sound",
				"path", cfg.WarningSoundPath, "error", err)
		} else {
			defaultWarnSound = snd
		}
	}
	if cfg.GoodJobSoundPath != "" {
		if snd, err := loadSound(cfg.GoodJobSoundPath, nil); err != nil {
			logger.Warnw("failed to load good_job_sound_path, will fall back to the built-in sound",
				"path", cfg.GoodJobSoundPath, "error", err)
		} else {
			defaultGoodJobSound = snd
		}
	}
	dogWarnSounds := make(map[string][]byte, len(cfg.DogWarningSounds))
	for dog, path := range cfg.DogWarningSounds {
		snd, err := loadSound(path, nil)
		if err != nil {
			logger.Warnw("failed to load dog_warning_sounds entry, will fall back to the default sound", "dog", dog, "path", path, "error", err)
			continue
		}
		dogWarnSounds[dog] = snd
	}
	dogGoodJobSounds := make(map[string][]byte, len(cfg.DogGoodJobSounds))
	for dog, path := range cfg.DogGoodJobSounds {
		snd, err := loadSound(path, nil)
		if err != nil {
			logger.Warnw("failed to load dog_good_job_sounds entry, will fall back to the default sound", "dog", dog, "path", path, "error", err)
			continue
		}
		dogGoodJobSounds[dog] = snd
	}

	name := conf.ResourceName()
	cache.RegisterConsumer(name)

	b := &barkMonitor{
		Named:               name.AsNamed(),
		dataClient:          dataClient,
		partID:              partID,
		audioCache:          cache,
		visSvc:              visSvc,
		classifierCamera:    cfg.ClassifierCamera,
		recordingDir:        recordingDir,
		recordingMic:        recordingMic,
		speaker:             speaker,
		videoServices:       videoServices,
		camerasAllowed:      modestate.CameraCaptureAllowed,
		name:                name,
		logger:              logger,
		defaultWarnSound:    defaultWarnSound,
		defaultGoodJobSound: defaultGoodJobSound,
		dogWarnSounds:       dogWarnSounds,
		dogGoodJobSounds:    dogGoodJobSounds,
		gapDur:              time.Duration(float64(time.Second) * gapSec),
		warnDur:             time.Duration(float64(time.Second) * warnSec),
		actionDur:           time.Duration(float64(time.Second) * actionSec),
		clipPad:             time.Duration(float64(time.Second) * clipPadSec),
		closed:              make(chan struct{}),
	}

	if dataClient != nil {
		lib, err := newVoiceLibrary(voiceTakesDir(), dataClientVoiceSource{client: dataClient, partID: partID})
		if err != nil {
			logger.Warnw("voice takes unavailable", "error", err)
		} else {
			b.voice = lib
			b.phrases = newPhrasePicker(filepath.Join(lib.dir, phraseHistoryName), rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 0)))
			go b.runVoiceSync()
		}
	}
	return b, nil
}

// runVoiceSync keeps the local voice takes current until Close: once at startup, then on an
// interval. The app also requests a sync after each recording session through sync_voice.
func (b *barkMonitor) runVoiceSync() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-b.closed
		cancel()
	}()
	ticker := time.NewTicker(voiceSyncInterval)
	defer ticker.Stop()
	for {
		if res, err := b.voice.sync(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			b.logger.Warnw("voice take sync incomplete", "error", err, "held", res.Held)
		} else if res.Downloaded > 0 || res.Removed > 0 {
			b.logger.Infow("voice takes synced", "downloaded", res.Downloaded, "removed", res.Removed, "held", res.Held)
		}
		select {
		case <-b.closed:
			return
		case <-ticker.C:
		}
	}
}

// loadSound returns the WAV bytes at path, or fallback if path is empty.
func loadSound(path string, fallback []byte) ([]byte, error) {
	if path == "" {
		return fallback, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("loading sound %q: %w", path, err)
	}
	return b, nil
}

// Readings classifies the latest spectrogram, updates session state, and returns
// a reading when a session completes.
func (b *barkMonitor) Readings(ctx context.Context, extra map[string]interface{}) (map[string]interface{}, error) {
	// Check for a completed session BEFORE calling ClassificationsFromCamera.
	// The data manager context can expire during that slow call; if we checked
	// pending only afterward the reading would be silently discarded.
	b.mu.Lock()
	if b.pending != nil {
		s := b.pending
		b.pending = nil
		b.mu.Unlock()
		return sessionReading(s), nil
	}
	b.mu.Unlock()

	// Trained Mode only runs when it's the active detection mode — Learning Mode
	// handles classification/tagging otherwise. Only one mode is ever active.
	//
	// Still pop (and discard) our own capture slot even when it's not our
	// turn — filtered-mic broadcasts each capture to every registered
	// consumer's own slot regardless of mode, and a slot that's never popped
	// just sits there holding the latest capture indefinitely. If we
	// returned early without popping, whatever capture was sitting here from
	// while we were inactive would get picked up and reprocessed the moment
	// the mode switches to us — even though the other mode may have already
	// handled that exact same capture. Draining it here instead means once
	// we do become active, we only ever see captures that arrived after that.
	if mode, err := modestate.GetDetectionMode(); err != nil {
		b.logger.Warnw("failed to read detection mode, defaulting to inactive", "error", err)
		b.audioCache.PopCapture(b.name)
		return nil, data.ErrNoCaptureToStore
	} else if mode != modestate.DetectionModeTrained {
		b.audioCache.PopCapture(b.name)
		return nil, data.ErrNoCaptureToStore
	}

	capture := b.audioCache.PopCapture(b.name)

	// n=0 requests all results, not just the top one — the vision service's
	// own default_minimum_confidence (0.65) already filters to labels that
	// cleared threshold. Some models are multi-label (each positive label is
	// a dog's name, so more than one dog can be flagged on the same clip);
	// others (e.g. the current single-class model) just return "bark"/
	// "no-bark"/"not-bark" with no dog identity at all. Handle both: "bark"
	// sets isBark but is never treated as a dog name, so it doesn't end up
	// as a bogus tag like "bark-bark-candidate" or a TTS line like "bark,
	// bark detected" — and any spelling of the negative label is matched
	// explicitly, rather than falling through to "must be a dog name" by
	// default, so an unexpected label string can't silently misfire the
	// same way (this is exactly how "not-bark" briefly became
	// "not-bark-bark-candidate" before this list included it).
	classifyStart := time.Now()
	classifications, classifyErr := b.visSvc.ClassificationsFromCamera(ctx, b.classifierCamera, 0, nil)
	// Only record real inference calls. When spectrogram-cam has nothing new
	// in its own capture slot, it returns ErrNoCaptureToStore immediately
	// without ever reaching the model — timing that would just measure how
	// fast a no-op errors out, not inference latency.
	if classifyErr == nil {
		inferencetiming.Record(classifyStart, time.Since(classifyStart))
	}
	if classifyErr == nil && len(classifications) > 0 {
		var detectedDogs []string
		isBark := false
		for _, c := range classifications {
			b.logger.Debugf("classification: %s %.3f", c.Label(), c.Score())
			switch c.Label() {
			case "no-bark", "not-bark":
				// not a bark
			case "bark":
				isBark = true // generic single-class model; no specific dog identified
			default:
				// Per-dog positive labels are "<dog>-bark" (e.g. "Oreo-bark"),
				// not a bare dog name — strip the suffix so downstream tags
				// read "Oreo-bark-candidate", not "Oreo-bark-bark-candidate".
				// TrimSuffix is a no-op for a model that already returns bare
				// names, so this stays compatible with that case too.
				detectedDogs = append(detectedDogs, strings.TrimSuffix(c.Label(), "-bark"))
				isBark = true
			}
		}
		if capture != nil {
			b.uploadCandidate(ctx, capture, isBark, detectedDogs)
		}
		if isBark {
			db := 0.0
			var barkStart time.Time
			if capture != nil {
				db = capture.DB
				if len(capture.Chunks) > 0 {
					barkStart = ChunkStartTime(capture.Chunks[0])
				}
			}
			b.onBarkDetected(db, barkStart, detectedDogs)
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if classifyErr != nil && b.inSession {
		b.classifyErrors++
	}

	// Check again: a session may have ended while classification was running.
	if b.pending != nil {
		s := b.pending
		b.pending = nil
		return sessionReading(s), nil
	}

	return nil, data.ErrNoCaptureToStore
}

func sessionReading(s *completedSession) map[string]interface{} {
	r := map[string]interface{}{
		"start_time":           s.Start.Format(time.RFC3339Nano),
		"end_time":             s.End.Format(time.RFC3339Nano),
		"duration_s":           math.Round(s.End.Sub(s.Start).Seconds()*10) / 10,
		"bark_count":           s.BarkCount,
		"min_db":               math.Round(s.MinDB*10) / 10,
		"max_db":               math.Round(s.MaxDB*10) / 10,
		"warn1_fired":          s.Warn1Fired,
		"warn2_fired":          s.Warn2Fired,
		"secs_after_last_warn": math.Round(s.SecsAfterLastWarn*10) / 10,
		"classify_errors":      s.ClassifyErrors,
		"warning_sound":        s.WarningSound,
		"warnings_cancelled":   s.WarningsCancelled,
	}
	if s.Warn1Phrase != "" {
		r["warn1_phrase"] = s.Warn1Phrase
	}
	if s.Warn2Phrase != "" {
		r["warn2_phrase"] = s.Warn2Phrase
	}
	return r
}

// uploadCandidate renders a spectrogram from capture (the same underlying
// audio the vision service just classified — filtered-mic broadcasts each
// capture to every registered consumer's own slot, so this is equivalent to
// what the classifier camera saw) and uploads it, plus the raw audio, tagged
// for human review. This feeds Trained Mode's own classifications back into
// the same tagging queue Learning Mode uses. detectedDogs holds each
// classification label that isn't "bark"/"no-bark" — for multi-label models,
// each positive label is a dog's name, so more than one dog can come back for
// the same clip; each gets its own "<dog>-bark-candidate" tag. Whenever
// isBark is true, a plain "bark-candidate" tag is always included alongside
// any per-dog tags, so the web app has one reliable tag to filter on
// regardless of which model (single-class or multi-label) is deployed. A
// no-op if dataClient couldn't be constructed (e.g. missing API key env
// vars) — core detection/warnings don't depend on this.
func (b *barkMonitor) uploadCandidate(ctx context.Context, capture *filteredmic.CapturedAudio, isBark bool, detectedDogs []string) {
	if b.dataClient == nil || len(capture.Chunks) == 0 {
		return
	}
	var tags []string
	if !isBark {
		tags = []string{"no-bark-candidate"}
	} else {
		tags = []string{"bark-candidate"}
		if len(detectedDogs) == 0 {
			// TODO: temporary hardcode until the deployed model identifies
			// dogs by name — this machine only has Oreo on it for now.
			tags = append(tags, "Oreo-bark-candidate")
		}
		for _, dog := range detectedDogs {
			tags = append(tags, fmt.Sprintf("%s-bark-candidate", dog))
		}
	}

	sampleRate := 44100
	if capture.Chunks[0].AudioInfo != nil && capture.Chunks[0].AudioInfo.SampleRateHz > 0 {
		sampleRate = int(capture.Chunks[0].AudioInfo.SampleRateHz)
	}
	startNs := capture.Chunks[0].StartTimestampNanoseconds
	endNs := capture.Chunks[len(capture.Chunks)-1].EndTimestampNanoseconds
	imgBytes, err := spectrogramcam.RenderChunks(capture.Chunks, sampleRate, capture.CapturedAt, startNs, endNs, capture.DB)
	if err != nil {
		b.logger.Warnw("rendering candidate spectrogram failed", "error", err)
		return
	}
	audioBytes, err := WAVBytesFromChunks(capture.Chunks)
	if err != nil {
		b.logger.Warnw("encoding candidate audio failed", "error", err)
		return
	}

	// Both uploads share the exact same capture timestamp, so the paired
	// spectrogram can later be found by an exact-match lookup against the
	// audio clip, without needing a dedicated correlation tag.
	uploadTimes := &[2]time.Time{capture.CapturedAt, capture.CapturedAt}

	if _, err := b.dataClient.BinaryDataCaptureUpload(ctx, audioBytes, b.partID,
		"rdk:component:audio_in", uploadComponentNameAudio, "GetAudio", "wav",
		&app.BinaryDataCaptureUploadOptions{Tags: tags, DataRequestTimes: uploadTimes}); err != nil {
		b.logger.Warnw("uploading candidate audio failed", "error", err)
		return
	}
	if _, err := b.dataClient.BinaryDataCaptureUpload(ctx, imgBytes, b.partID,
		"rdk:component:camera", uploadComponentNameSpectrogram, "GetImage", "png",
		&app.BinaryDataCaptureUploadOptions{Tags: tags, DataRequestTimes: uploadTimes}); err != nil {
		b.logger.Warnw("uploading candidate spectrogram failed", "error", err)
	}
}

func (b *barkMonitor) onBarkDetected(db float64, barkStart time.Time, detectedDogs []string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now()
	b.sessionDogs = detectedDogs

	if !b.inSession {
		b.inSession = true
		if !barkStart.IsZero() {
			b.sessionStart = barkStart
		} else {
			b.sessionStart = now
		}
		b.lastBarkTime = now
		b.lastWarnTime = now
		b.barkCount = 1
		b.minDB = db
		b.maxDB = db
		b.warn1Played = true
		b.warn2Played = false
		b.warningsCancelled = false
		b.classifyErrors = 0
		b.warningSound = ""
		b.warn1Phrase = ""
		b.warn2Phrase = ""
		sessionStart := b.sessionStart
		b.sessionCamerasAllowed = b.camerasAllowed()
		b.startRecording()

		b.endTimer = time.AfterFunc(b.gapDur/2, b.onSessionEnd)
		if b.goodJobTimer != nil {
			b.goodJobTimer.Stop()
			b.goodJobTimer = nil
		}
		if b.goodJobCancel != nil {
			b.goodJobCancel()
			b.goodJobCancel = nil
		}
		go func() {
			w := b.prepareWarning(detectedDogs, 1)
			b.mu.Lock()
			if b.inSession && b.sessionStart.Equal(sessionStart) {
				b.warningSound = w.label
				b.warn1Phrase = w.phrase
			}
			b.mu.Unlock()
			b.logger.Infow("warning 1 sound", "sound", w.label, "phrase", w.phrase)
			b.playPCM(context.Background(), w.pcm, w.info)
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.inSession && !b.warningsCancelled {
				b.warn2Timer = time.AfterFunc(b.warnDur, b.onSecondWarn)
			}
		}()

		b.logger.Infof("bark session started — warning 1 emitted")
		return
	}

	b.lastBarkTime = now
	b.barkCount++
	if db < b.minDB {
		b.minDB = db
	}
	if db > b.maxDB {
		b.maxDB = db
	}

	if b.endTimer != nil {
		b.endTimer.Stop()
	}
	b.endTimer = time.AfterFunc(b.gapDur, b.onSessionEnd)
}

func (b *barkMonitor) onSecondWarn() {
	select {
	case <-b.closed:
		return
	default:
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.inSession || b.warningsCancelled {
		return
	}
	if time.Since(b.lastBarkTime) > b.gapDur/2 {
		// Oreo has been quiet long enough that the session is ending — skip warning 2.
		return
	}
	b.warn2Played = true
	b.lastWarnTime = time.Now()
	b.logger.Infof("bark session warning 2 emitted (%.0fs elapsed)", time.Since(b.sessionStart).Seconds())
	dogs := b.sessionDogs // snapshot while holding b.mu; slice header copy is safe to read after unlock
	sessionStart := b.sessionStart
	go func() {
		w := b.prepareWarning(dogs, 2)
		b.mu.Lock()
		if b.inSession && b.sessionStart.Equal(sessionStart) {
			b.warn2Phrase = w.phrase
		}
		b.mu.Unlock()
		b.logger.Infow("warning 2 sound", "sound", w.label, "phrase", w.phrase)
		b.playPCM(context.Background(), w.pcm, w.info)
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.inSession && !b.warningsCancelled {
			b.actionTimer = time.AfterFunc(b.actionDur, b.onThirdAction)
		}
	}()
}

func (b *barkMonitor) onThirdAction() {
	select {
	case <-b.closed:
		return
	default:
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.inSession || b.warningsCancelled {
		return
	}
	b.logger.Infof("bark session third-action threshold reached (%.0fs elapsed) — not yet implemented", time.Since(b.sessionStart).Seconds())
	// TODO: implement third action
}

func (b *barkMonitor) onSessionEnd() {
	select {
	case <-b.closed:
		return
	default:
	}
	b.mu.Lock()

	if !b.inSession {
		b.mu.Unlock()
		return
	}
	if time.Since(b.lastBarkTime) < b.gapDur/2 {
		b.mu.Unlock()
		return
	}

	endTime := b.lastBarkTime.Add(b.gapDur / 2)
	session := &completedSession{
		Start:             b.sessionStart,
		End:               endTime,
		BarkCount:         b.barkCount,
		MinDB:             b.minDB,
		MaxDB:             b.maxDB,
		Warn1Fired:        b.warn1Played,
		Warn2Fired:        b.warn2Played,
		SecsAfterLastWarn: endTime.Sub(b.lastWarnTime).Seconds(),
		ClassifyErrors:    b.classifyErrors,

		WarningSound:      b.warningSound,
		Warn1Phrase:       b.warn1Phrase,
		Warn2Phrase:       b.warn2Phrase,
		WarningsCancelled: b.warningsCancelled,
	}

	// Stop the continuous recorder after clipPad seconds of post-roll.
	cancel := b.recordCancel
	b.recordCancel = nil
	recordDone := b.recordDone
	b.recordDone = nil
	if cancel != nil {
		time.AfterFunc(b.clipPad, cancel)
	}

	b.classifyErrors = 0
	b.inSession = false
	scheduleGoodJob := b.warn1Played && !b.warningsCancelled
	startedWithCameras := b.sessionCamerasAllowed
	b.sessionCamerasAllowed = false

	if b.warn2Timer != nil {
		b.warn2Timer.Stop()
	}
	if b.actionTimer != nil {
		b.actionTimer.Stop()
	}

	b.logger.Infof("bark session ended: duration=%.1fs barks=%d warn2=%v secs_after_warn=%.1f",
		endTime.Sub(b.sessionStart).Seconds(), b.barkCount, b.warn2Played, session.SecsAfterLastWarn)

	// Set pending while still holding b.mu (acquired at the top of this function).
	b.pending = session
	if scheduleGoodJob {
		if b.goodJobTimer != nil {
			b.goodJobTimer.Stop()
		}
		b.goodJobTimer = time.AfterFunc(b.gapDur/2, b.onGoodJob)
	}
	b.mu.Unlock()

	clipStart := session.Start.Add(-b.clipPad)
	clipEnd := session.End.Add(b.clipPad)
	baseFilename := fmt.Sprintf("bark_%s_%ds", session.Start.Format("2006-01-02_15-04-05"), int(session.End.Sub(session.Start).Seconds()))

	// Save WAV and video clips in the background — slow I/O should not block the reading.
	// Video fetch is delayed by clipPad so that clipEnd is in the past before we request it.
	go func() {
		// Wait for post-roll to elapse so the full clip range is recorded before requesting.
		time.Sleep(b.clipPad)

		videoServices := b.videoServicesForClip(startedWithCameras)

		// Fetch video clips in parallel with the audio post-roll.
		type videoResult struct {
			path string
			name string
		}
		videoCh := make(chan videoResult, len(videoServices))
		for _, vsvc := range videoServices {
			vsvc := vsvc
			go func() {
				tmpPath, err := b.saveVideoClip(vsvc, clipStart, clipEnd, baseFilename, "/tmp")
				if err != nil {
					b.logger.Warnw("failed to fetch video clip", "service", vsvc.name, "error", err)
					videoCh <- videoResult{}
					return
				}
				b.logger.Infof("video clip fetched: %s", tmpPath)
				videoCh <- videoResult{path: tmpPath, name: vsvc.name}
			}()
		}

		// Wait for audio post-roll to finish, then write WAV.
		var audio []*audioin.AudioChunk
		if recordDone != nil {
			<-recordDone
			b.mu.Lock()
			audio = b.recordedChunks
			b.recordedChunks = nil
			b.mu.Unlock()
		}

		b.logger.Infof("recorder collected %d chunks", len(audio))

		var tmpWavPath string
		var audioOffsetSec float64
		if len(audio) > 0 {
			audioOffsetSec = chunkAudioOffset(audio[0], clipStart)
			b.logger.Infof("audio offset vs clip start: %.3fs (negative = audio starts before clip)", audioOffsetSec)
			path, err := writeSessionWAV("/tmp", session.Start, session.End, audio)
			if err != nil {
				b.logger.Warnw("failed to write session WAV", "error", err)
			} else {
				tmpWavPath = path
				b.logger.Infof("session WAV written: %s", tmpWavPath)
			}
		}

		// Collect video results and mux in audio.
		for range videoServices {
			res := <-videoCh
			if res.path == "" {
				continue
			}
			if tmpWavPath != "" {
				if err := muxAudioIntoVideo(res.path, tmpWavPath, audioOffsetSec); err != nil {
					b.logger.Warnw("failed to mux audio into video", "service", res.name, "error", err)
				} else {
					b.logger.Infof("audio muxed into %s", res.path)
				}
			}
			finalPath := filepath.Join(b.recordingDir, filepath.Base(res.path))
			if err := os.Rename(res.path, finalPath); err != nil {
				b.logger.Warnw("failed to move video to sync dir", "service", res.name, "error", err)
			} else {
				b.logger.Infof("video ready for upload: %s", finalPath)
			}
		}

		// Move WAV to sync dir after all muxing is done.
		if tmpWavPath != "" {
			finalPath := filepath.Join(b.recordingDir, filepath.Base(tmpWavPath))
			if err := os.Rename(tmpWavPath, finalPath); err != nil {
				b.logger.Warnw("failed to move WAV to sync dir", "error", err)
			} else {
				b.logger.Infof("WAV ready for upload: %s", finalPath)
			}
		}
	}()
}

// onGoodJob fires gapDur after the last bark. It plays the good-job sound confirming the dog
// stopped barking for a full gap period. Cancelled (goodJobTimer stopped) if barking resumes.
func (b *barkMonitor) onGoodJob() {
	select {
	case <-b.closed:
		return
	default:
	}
	b.mu.Lock()
	if b.inSession {
		b.mu.Unlock()
		return
	}
	b.goodJobTimer = nil
	goodJobCtx, goodJobCancel := context.WithCancel(context.Background())
	b.goodJobToken++
	myToken := b.goodJobToken
	b.goodJobCancel = goodJobCancel
	dogs := b.sessionDogs // snapshot while holding b.mu; slice header copy is safe to read after unlock
	b.mu.Unlock()

	go func() {
		defer func() {
			goodJobCancel()
			b.mu.Lock()
			if b.goodJobToken == myToken {
				b.goodJobCancel = nil
			}
			b.mu.Unlock()
		}()
		sound := b.goodJobSoundFor(dogs)
		b.playSound(goodJobCtx, sound)
	}()
}

// preparedWarning is a decoded warning ready to play, plus what to record
// about it in the session reading.
type preparedWarning struct {
	pcm    []byte
	info   *rutils.AudioInfo
	label  string // recorded as warning_sound: "custom", "voice", "leave_it", or a test clip name
	phrase string // the voice phrase played, when label is "voice"
	offset float64
}

// prepareWarning resolves the sound for a session's first (stage 1) or
// second (stage 2) warning. Preference order: a configured per-dog static
// file (only when exactly one dog was identified — a single static clip
// can't represent multiple dogs barking together), then a configured generic
// default file, then a phrase in the owner's voice, then the built-in
// "leave it" recording.
func (b *barkMonitor) prepareWarning(detectedDogs []string, stage int) preparedWarning {
	var custom []byte
	if len(detectedDogs) == 1 {
		custom = b.dogWarnSounds[detectedDogs[0]]
	}
	if custom == nil {
		custom = b.defaultWarnSound
	}
	if custom != nil {
		if pcm, info, err := wavToPCM(custom); err == nil {
			return preparedWarning{pcm: pcm, info: info, label: "custom"}
		} else {
			b.logger.Warnw("failed to parse configured warning WAV, falling back", "error", err)
		}
	}

	if w, ok := b.voiceWarning(detectedDogs, stage); ok {
		return w
	}

	pcm, info, err := wavToPCM(leaveItSound)
	if err != nil {
		b.logger.Warnw("failed to parse built-in leave-it WAV", "error", err)
	}
	return preparedWarning{pcm: pcm, info: info, label: "leave_it"}
}

// voiceWarning assembles a phrase from the owner's voice takes. It reports
// false when there's no voice library, no phrase can be made from what's
// recorded, or a clip can't be read.
func (b *barkMonitor) voiceWarning(detectedDogs []string, stage int) (preparedWarning, bool) {
	if b.voice == nil || b.phrases == nil {
		return preparedWarning{}, false
	}
	ph, ok := b.phrases.pick(stage, detectedDogs, b.voice.variantCounts())
	if !ok {
		return preparedWarning{}, false
	}
	if err := b.phrases.save(); err != nil {
		b.logger.Debugw("could not save phrase history", "error", err)
	}
	clips := make([][]byte, len(ph.Lines))
	for i, line := range ph.Lines {
		wav, ok := b.voice.variant(line, ph.Variants[i])
		if !ok {
			b.logger.Warnw("voice take missing, using built-in warning", "line", line)
			return preparedWarning{}, false
		}
		clips[i] = wav
	}
	pcm, info, err := stitchVoice(clips)
	if err != nil {
		b.logger.Warnw("could not assemble voice warning, using built-in warning", "phrase", ph.key(), "error", err)
		return preparedWarning{}, false
	}
	return preparedWarning{pcm: pcm, info: info, label: "voice", phrase: ph.key()}, true
}

// dogsArg reads an optional "dogs" list of strings from a command.
func dogsArg(cmd map[string]interface{}) ([]string, error) {
	raw, given := cmd["dogs"]
	if !given {
		return nil, nil
	}
	list, ok := raw.([]interface{})
	if !ok {
		return nil, fmt.Errorf("dogs must be a list of names, got %v", raw)
	}
	dogs := make([]string, 0, len(list))
	for _, d := range list {
		name, ok := d.(string)
		if !ok {
			return nil, fmt.Errorf("dogs must be a list of names, got %v", raw)
		}
		dogs = append(dogs, name)
	}
	return dogs, nil
}

// prepareClip decodes one of the built-in test clips by name, for the play_bark_detected command.
func (b *barkMonitor) prepareClip(clip warningClip) (preparedWarning, error) {
	switch {
	case clip.wav != nil:
		pcm, info, err := wavToPCM(clip.wav)
		return preparedWarning{pcm: pcm, info: info, label: clip.name}, err
	case clip.mp3 != nil:
		pcm, info, offset, err := clip.segment(maxWarningClipDur)
		return preparedWarning{pcm: pcm, info: info, label: clip.name, offset: offset}, err
	}
	return preparedWarning{}, fmt.Errorf("clip %q has no audio", clip.name)
}

// goodJobSoundFor resolves the session-end sound: a configured per-dog file
// (only when exactly one dog was identified), then the configured default
// file, then the built-in "good job" recording. It is always a recording,
// never synthesized speech: the dog is trained on that specific sound.
func (b *barkMonitor) goodJobSoundFor(detectedDogs []string) []byte {
	if len(detectedDogs) == 1 {
		if snd, ok := b.dogGoodJobSounds[detectedDogs[0]]; ok {
			return snd
		}
	}
	if b.defaultGoodJobSound != nil {
		return b.defaultGoodJobSound
	}
	return goodJobSound
}

// playSound plays WAV bytes via the configured speaker component. Blocks until playback completes.
// Must NOT be called with b.mu held — callers should launch a goroutine.
func (b *barkMonitor) playSound(ctx context.Context, wav []byte) {
	if len(wav) == 0 {
		b.logger.Warnw("playSound called with empty audio data")
		return
	}
	pcm, info, err := wavToPCM(wav)
	if err != nil {
		b.logger.Warnw("failed to parse WAV for playback", "error", err)
		return
	}
	b.playPCM(ctx, pcm, info)
}

// playPCM plays raw PCM via the configured speaker component. Blocks until playback completes.
// Must NOT be called with b.mu held — callers should launch a goroutine.
func (b *barkMonitor) playPCM(ctx context.Context, pcm []byte, info *rutils.AudioInfo) {
	if len(pcm) == 0 || info == nil {
		b.logger.Warnw("playPCM called with empty audio data")
		return
	}
	if b.speaker == nil {
		b.logger.Warnw("playPCM: no speaker component configured")
		return
	}
	select {
	case <-b.closed:
		return
	default:
	}
	// Mute the mic for the duration of playback plus a cooldown so it doesn't
	// pick up this sound through speaker/room bleed and misclassify it as a
	// bark, re-triggering a new session.
	//
	// TODO: remove this workaround once the bark classifier is retrained to
	// not mistake the warning/good-job clips themselves for a bark.
	b.audioCache.Mute(pcmDuration(pcm, info) + micMuteCooldown)
	if err := b.speaker.Play(ctx, pcm, info, nil); err != nil && ctx.Err() == nil {
		b.logger.Warnw("speaker play error", "error", err)
	}
}

// cancelWarning silences the current bark session: it stops whatever is
// playing, and no further warning or good-job sound plays until a new session
// starts. Detection and recording carry on. It reports whether there was
// anything to cancel.
func (b *barkMonitor) cancelWarning(ctx context.Context) bool {
	b.mu.Lock()
	active := b.inSession || b.goodJobTimer != nil || b.goodJobCancel != nil
	b.warningsCancelled = true
	for _, timer := range []*time.Timer{b.warn2Timer, b.actionTimer, b.goodJobTimer} {
		if timer != nil {
			timer.Stop()
		}
	}
	b.goodJobTimer = nil
	if b.goodJobCancel != nil {
		b.goodJobCancel()
		b.goodJobCancel = nil
	}
	b.mu.Unlock()

	if b.speaker != nil {
		// Cancelling the context of an in-flight Play doesn't stop audio the
		// speaker has already buffered; its own stop command does.
		if _, err := b.speaker.DoCommand(ctx, map[string]interface{}{"stop": true}); err != nil {
			b.logger.Warnw("could not stop the speaker; the current sound will play out", "error", err)
		}
	}
	if active {
		b.logger.Info("bark warnings cancelled for this session")
	}
	return active
}

// micMuteCooldown is added after a sound's own duration when muting the mic,
// to cover room echo/reverberation tail after playback ends.
const micMuteCooldown = 1500 * time.Millisecond

// pcmDuration returns the playback duration of raw PCM audio given its format info.
func pcmDuration(pcm []byte, info *rutils.AudioInfo) time.Duration {
	if info == nil || info.SampleRateHz == 0 || info.NumChannels == 0 {
		return 0
	}
	bytesPerSample := 2 // pcm16 default
	if info.Codec == rutils.CodecPCM32Float {
		bytesPerSample = 4
	}
	blockAlign := int(info.NumChannels) * bytesPerSample
	if blockAlign == 0 {
		return 0
	}
	frames := len(pcm) / blockAlign
	return time.Duration(frames) * time.Second / time.Duration(info.SampleRateHz)
}

// wavToPCM extracts raw PCM samples and audio info from a WAV byte slice.
func wavToPCM(wav []byte) ([]byte, *rutils.AudioInfo, error) {
	if len(wav) < 36 {
		return nil, nil, fmt.Errorf("WAV too short")
	}
	numChannels := uint32(binary.LittleEndian.Uint16(wav[22:]))
	sampleRate := binary.LittleEndian.Uint32(wav[24:])
	pcm, err := wavDataChunk(wav)
	if err != nil {
		return nil, nil, err
	}
	return pcm, &rutils.AudioInfo{
		Codec:        rutils.CodecPCM16,
		SampleRateHz: int32(sampleRate),
		NumChannels:  int32(numChannels),
	}, nil
}

// DoCommand supports manual testing of sounds via the Viam control panel or API.
// Supported commands:
//
//	{"command": "play_bark_detected"} — play what a session's first warning would play now
//	{"command": "play_bark_detected", "stage": 2, "dogs": ["oreo"]} — audition a second warning for given dogs
//	{"command": "play_bark_detected", "sound": "bugle"} — play a section of a built-in test clip
//	{"command": "play_barking_stopped"} — play the session-end line
//	{"command": "cancel_warning"} — stop the sound that is playing and keep the rest of this bark session, including its good-job sound, silent
//	{"command": "say", "text": "...", "volume": 0.5} — play a chime, then speak text; volume (0-1] is optional; returns once playback finishes
//	{"command": "sync_voice"} — fetch new and re-recorded voice takes now, and drop deleted ones; returns what changed and what's held
//	{"command": "voice_takes"} — list the voice take lines held on this machine, without syncing
func (b *barkMonitor) DoCommand(ctx context.Context, cmd map[string]interface{}) (map[string]interface{}, error) {
	command, _ := cmd["command"].(string)
	switch command {
	case "play_bark_detected":
		if name, _ := cmd["sound"].(string); name != "" {
			clip, ok := warningClipByName(name)
			if !ok {
				return nil, fmt.Errorf("unknown sound %q; available: %v", name, warningClipNames())
			}
			w, err := b.prepareClip(clip)
			if err != nil {
				return nil, err
			}
			go b.playPCM(context.Background(), w.pcm, w.info)
			return map[string]interface{}{"ok": true, "sound": w.label, "clip_offset_s": math.Round(w.offset*10) / 10}, nil
		}
		stage := 1
		if v, given := cmd["stage"]; given {
			if f, ok := v.(float64); !ok || (f != 1 && f != 2) {
				return nil, fmt.Errorf("stage must be 1 or 2, got %v", v)
			}
			stage = int(cmd["stage"].(float64))
		}
		dogs, err := dogsArg(cmd)
		if err != nil {
			return nil, err
		}
		if dogs == nil {
			b.mu.Lock()
			dogs = b.sessionDogs
			b.mu.Unlock()
		}
		w := b.prepareWarning(dogs, stage)
		go b.playPCM(context.Background(), w.pcm, w.info)
		out := map[string]interface{}{"ok": true, "sound": w.label}
		if w.phrase != "" {
			out["phrase"] = w.phrase
		}
		return out, nil
	case "play_barking_stopped":
		b.mu.Lock()
		dogs := b.sessionDogs
		b.mu.Unlock()
		go func() {
			sound := b.goodJobSoundFor(dogs)
			b.playSound(context.Background(), sound)
		}()
		return map[string]interface{}{"ok": true}, nil
	case "cancel_warning":
		return map[string]interface{}{"cancelled": b.cancelWarning(ctx)}, nil
	case "say":
		text, _ := cmd["text"].(string)
		if text == "" {
			return nil, fmt.Errorf("say requires a non-empty \"text\"")
		}
		if b.speaker == nil {
			return nil, fmt.Errorf("say: no speaker component configured")
		}
		volume := 1.0
		if v, given := cmd["volume"]; given {
			var ok bool
			if volume, ok = v.(float64); !ok || volume <= 0 || volume > 1 {
				return nil, fmt.Errorf("say: volume must be a number above 0 and at most 1, got %v", v)
			}
		}
		wav, err := synthesizeSpeech(text)
		if err != nil {
			return nil, fmt.Errorf("synthesizing speech: %w", err)
		}
		pcm, info, err := wavToPCM(wav)
		if err != nil {
			return nil, fmt.Errorf("reading synthesized speech: %w", err)
		}
		b.playPCM(ctx, announcement(pcm, info, volume), info)
		return map[string]interface{}{"ok": true}, nil
	case "sync_voice":
		if b.voice == nil {
			return nil, errVoiceUnavailable
		}
		res, err := b.voice.sync(ctx)
		out := b.voice.status()
		out["downloaded"] = res.Downloaded
		out["removed"] = res.Removed
		if len(res.Skipped) > 0 {
			out["skipped"] = toAny(res.Skipped)
		}
		if err != nil {
			out["error"] = err.Error()
		}
		return out, nil
	case "voice_takes":
		if b.voice == nil {
			return nil, errVoiceUnavailable
		}
		return b.voice.status(), nil
	default:
		return nil, fmt.Errorf("unknown command %q; supported: play_bark_detected, play_barking_stopped, cancel_warning, say, sync_voice, voice_takes", command)
	}
}

// Close stops all timers, cancels any in-progress recording, and prevents further sound playback.
func (b *barkMonitor) Close(ctx context.Context) error {
	b.closeOnce.Do(func() { close(b.closed) })
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, t := range []*time.Timer{b.endTimer, b.warn2Timer, b.actionTimer, b.goodJobTimer} {
		if t != nil {
			t.Stop()
		}
	}
	if b.recordCancel != nil {
		b.recordCancel()
		b.recordCancel = nil
	}
	return nil
}

// startRecording begins a continuous GetAudio loop on the raw mic for the duration of the session.
// Must be called with b.mu held.
func (b *barkMonitor) startRecording() {
	if b.recordingMic == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	b.recordCancel = cancel
	b.recordDone = done
	b.recordedChunks = nil
	go b.runRecorder(ctx, done, b.sessionStart)
}

// runRecorder streams audio from the raw mic until ctx is cancelled, accumulating chunks under mu.
func (b *barkMonitor) runRecorder(ctx context.Context, done chan struct{}, sessionStart time.Time) {
	defer close(done)
	const chunkDur = 2.0
	var lastTimestamp int64
outer:
	for ctx.Err() == nil {
		if lastTimestamp == 0 {
			// Start from clipPad before session start to capture pre-roll audio.
			lastTimestamp = sessionStart.Add(-b.clipPad).UnixNano() - int64(chunkDur*float64(time.Second))
		}
		audioChan, err := b.recordingMic.GetAudio(ctx, "pcm16", chunkDur, lastTimestamp, nil)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			b.logger.Warnw("recorder GetAudio error", "error", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		for {
			select {
			case chunk, ok := <-audioChan:
				if !ok {
					continue outer
				}
				if chunk != nil {
					lastTimestamp = chunk.EndTimestampNanoseconds
					b.mu.Lock()
					b.recordedChunks = append(b.recordedChunks, chunk)
					b.mu.Unlock()
				}
			case <-ctx.Done():
				return
			}
		}
	}
}

// videoServicesForClip returns the video services to clip for a session that
// is ending, or nil if cameras weren't allowed when it started or aren't
// allowed now. Every path that fetches video must go through this.
func (b *barkMonitor) videoServicesForClip(startedWithCameras bool) []namedVideoSvc {
	if len(b.videoServices) == 0 {
		return nil
	}
	if !startedWithCameras || !b.camerasAllowed() {
		b.logger.Infow("cameras are off in the current operating mode; not saving video clips for this session",
			"video_services", len(b.videoServices))
		return nil
	}
	return b.videoServices
}

// saveVideoClip fetches a video clip for the session time range and writes it as an MP4 in dir.
func (b *barkMonitor) saveVideoClip(vsvc namedVideoSvc, start, end time.Time, baseFilename, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	ch, err := vsvc.svc.GetVideo(ctx, start, end, "", "mp4", nil)
	if err != nil {
		return "", fmt.Errorf("GetVideo: %w", err)
	}

	path := filepath.Join(dir, baseFilename+"_"+vsvc.name+".mp4")
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	for {
		select {
		case chunk, ok := <-ch:
			if !ok {
				return path, nil
			}
			if chunk != nil && len(chunk.Data) > 0 {
				if _, err := f.Write(chunk.Data); err != nil {
					return "", err
				}
			}
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// ChunkStartTime returns the wall-clock time of the first sample in the chunk,
// derived from EndTimestampNanoseconds and the chunk's PCM frame count.
// Returns zero time if the chunk lacks the necessary metadata.
func ChunkStartTime(c *audioin.AudioChunk) time.Time {
	if c == nil || c.AudioInfo == nil || c.AudioInfo.SampleRateHz == 0 || len(c.AudioData) == 0 {
		return time.Time{}
	}
	ch := int64(c.AudioInfo.NumChannels)
	if ch == 0 {
		ch = 1
	}
	var bytesPerSample int64 = 2 // pcm16 default
	if c.AudioInfo.Codec == rutils.CodecPCM32Float {
		bytesPerSample = 4
	}
	numFrames := int64(len(c.AudioData)) / (ch * bytesPerSample)
	if numFrames == 0 {
		return time.Time{}
	}
	durationNs := numFrames * int64(time.Second) / int64(c.AudioInfo.SampleRateHz)
	return time.Unix(0, c.EndTimestampNanoseconds-durationNs)
}

// chunkAudioOffset returns how many seconds the chunk's first sample is offset
// from referenceTime. Negative = audio starts before reference; positive = after.
func chunkAudioOffset(c *audioin.AudioChunk, referenceTime time.Time) float64 {
	t := ChunkStartTime(c)
	if t.IsZero() {
		return 0
	}
	return float64(t.UnixNano()-referenceTime.UnixNano()) / float64(time.Second)
}

// muxAudioIntoVideo runs ffmpeg to mix audioPath into videoPath in place.
// audioOffsetSec is the offset of the audio's first sample relative to the
// video's requested start: negative = audio starts before video (trim audio),
// positive = audio starts after video (delay audio).
func muxAudioIntoVideo(videoPath, audioPath string, audioOffsetSec float64) error {
	tmp := videoPath + ".tmp.mp4"
	var args []string
	args = append(args, "-y")

	const threshold = 0.05 // ignore sub-50ms offsets
	switch {
	case audioOffsetSec < -threshold:
		// Audio starts before video: skip the leading audio so both align at session start.
		args = append(args,
			"-ss", fmt.Sprintf("%.3f", -audioOffsetSec),
			"-i", audioPath,
			"-i", videoPath,
			"-c:v", "copy", "-c:a", "aac",
			"-map", "1:v:0", "-map", "0:a:0", "-shortest", tmp)
	case audioOffsetSec > threshold:
		// Audio starts after video: delay the audio stream by the gap.
		args = append(args,
			"-i", videoPath,
			"-itsoffset", fmt.Sprintf("%.3f", audioOffsetSec),
			"-i", audioPath,
			"-c:v", "copy", "-c:a", "aac",
			"-map", "0:v:0", "-map", "1:a:0", "-shortest", tmp)
	default:
		args = append(args,
			"-i", videoPath, "-i", audioPath,
			"-c:v", "copy", "-c:a", "aac",
			"-map", "0:v:0", "-map", "1:a:0", "-shortest", tmp)
	}

	cmd := exec.Command("ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("%w\n%s", err, out)
	}
	return os.Rename(tmp, videoPath)
}

// writeSessionWAV assembles AudioChunks into a WAV file in dir and returns the path.
func writeSessionWAV(dir string, start, end time.Time, chunks []*audioin.AudioChunk) (string, error) {
	wavBytes, err := WAVBytesFromChunks(chunks)
	if err != nil {
		return "", err
	}

	dur := int(end.Sub(start).Seconds())
	filename := fmt.Sprintf("bark_%s_%ds.wav", start.Format("2006-01-02_15-04-05"), dur)
	path := filepath.Join(dir, filename)

	if err := os.WriteFile(path, wavBytes, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// WAVBytesFromChunks encodes a sequence of AudioChunks as an in-memory RIFF/WAVE
// file, concatenating their PCM data in order. Exported so other components
// (e.g. learningmode) can produce WAV bytes for upload without writing a file.
func WAVBytesFromChunks(chunks []*audioin.AudioChunk) ([]byte, error) {
	// Find first chunk with valid audio info.
	var info *rutils.AudioInfo
	for _, c := range chunks {
		if c != nil && c.AudioInfo != nil {
			info = c.AudioInfo
			break
		}
	}
	if info == nil {
		return nil, fmt.Errorf("no AudioInfo found in chunks")
	}

	sampleRate := int(info.SampleRateHz)
	if sampleRate == 0 {
		sampleRate = 44100
	}
	numChannels := int(info.NumChannels)
	if numChannels == 0 {
		numChannels = 1
	}

	var audioFormat, bitsPerSample int
	switch info.Codec {
	case rutils.CodecPCM32Float:
		audioFormat = 3
		bitsPerSample = 32
	default: // PCM16
		audioFormat = 1
		bitsPerSample = 16
	}

	blockAlign := numChannels * bitsPerSample / 8
	byteRate := sampleRate * blockAlign

	// Concatenate all PCM data.
	var totalDataSize int
	for _, c := range chunks {
		if c != nil {
			totalDataSize += len(c.AudioData)
		}
	}

	buf := make([]byte, 44, 44+totalDataSize)
	copy(buf[0:], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:], uint32(36+totalDataSize))
	copy(buf[8:], "WAVE")
	copy(buf[12:], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:], 16)
	binary.LittleEndian.PutUint16(buf[20:], uint16(audioFormat))
	binary.LittleEndian.PutUint16(buf[22:], uint16(numChannels))
	binary.LittleEndian.PutUint32(buf[24:], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:], uint32(byteRate))
	binary.LittleEndian.PutUint16(buf[32:], uint16(blockAlign))
	binary.LittleEndian.PutUint16(buf[34:], uint16(bitsPerSample))
	copy(buf[36:], "data")
	binary.LittleEndian.PutUint32(buf[40:], uint32(totalDataSize))

	for _, c := range chunks {
		if c != nil && len(c.AudioData) > 0 {
			buf = append(buf, c.AudioData...)
		}
	}

	return buf, nil
}

// pulseWAV trims a WAV to totalDur and applies a pulsing gate: audio alternates
// between onDur of sound (looping the source if shorter) and offDur of silence.
func pulseWAV(src []byte, totalDur, onDur, offDur time.Duration) ([]byte, error) {
	if len(src) < 12 || string(src[0:4]) != "RIFF" || string(src[8:12]) != "WAVE" {
		return nil, fmt.Errorf("not a valid WAV file")
	}

	sampleRate := int(binary.LittleEndian.Uint32(src[24:]))
	numChannels := int(binary.LittleEndian.Uint16(src[22:]))
	bitsPerSample := int(binary.LittleEndian.Uint16(src[34:]))
	blockAlign := numChannels * (bitsPerSample / 8)

	pcm, err := wavDataChunk(src)
	if err != nil {
		return nil, err
	}
	srcFrames := len(pcm) / blockAlign
	if srcFrames == 0 {
		return nil, fmt.Errorf("WAV has no audio data")
	}

	totalFrames := int(totalDur.Seconds() * float64(sampleRate))
	onFrames := int(onDur.Seconds() * float64(sampleRate))
	offFrames := int(offDur.Seconds() * float64(sampleRate))

	out := make([]byte, totalFrames*blockAlign) // zero-filled = silence

	dst := 0
	for dst < totalFrames {
		for i := 0; i < onFrames && dst < totalFrames; i++ {
			srcOff := (dst % srcFrames) * blockAlign
			dstOff := dst * blockAlign
			copy(out[dstOff:dstOff+blockAlign], pcm[srcOff:srcOff+blockAlign])
			dst++
		}
		dst += offFrames
	}

	dataSize := len(out)
	result := make([]byte, 44+dataSize)
	copy(result[0:], "RIFF")
	binary.LittleEndian.PutUint32(result[4:], uint32(36+dataSize))
	copy(result[8:], "WAVE")
	copy(result[12:], "fmt ")
	binary.LittleEndian.PutUint32(result[16:], 16)
	binary.LittleEndian.PutUint16(result[20:], 1) // PCM
	binary.LittleEndian.PutUint16(result[22:], uint16(numChannels))
	binary.LittleEndian.PutUint32(result[24:], uint32(sampleRate))
	binary.LittleEndian.PutUint32(result[28:], uint32(sampleRate*numChannels*bitsPerSample/8))
	binary.LittleEndian.PutUint16(result[32:], uint16(blockAlign))
	binary.LittleEndian.PutUint16(result[34:], uint16(bitsPerSample))
	copy(result[36:], "data")
	binary.LittleEndian.PutUint32(result[40:], uint32(dataSize))
	copy(result[44:], out)
	return result, nil
}

// wavDataChunk scans a WAV file for the "data" chunk and returns its PCM bytes.
func wavDataChunk(wav []byte) ([]byte, error) {
	pos := 12
	for pos+8 <= len(wav) {
		id := string(wav[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(wav[pos+4:]))
		pos += 8
		if id == "data" {
			end := pos + size
			if end > len(wav) {
				end = len(wav)
			}
			return wav[pos:end], nil
		}
		pos += size
		if size%2 != 0 {
			pos++
		}
	}
	return nil, fmt.Errorf("no data chunk found in WAV")
}
