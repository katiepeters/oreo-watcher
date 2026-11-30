package barkmonitor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.viam.com/rdk/app"
)

// Voice takes are lines recorded in the owner's voice from the companion app's Voice page. The
// app uploads each take to Viam data tagged voice-recording and voice-line:<id>. A line can have
// several takes; the newest few are kept as variants, so the same line doesn't always sound
// identical. voiceLibrary keeps a local copy of those variants so they can be played without a
// network round trip, and removes local copies of lines deleted in the app.
const (
	voiceTag            = "voice-recording"
	voiceLineTagPrefix  = "voice-line:"
	voiceManifestName   = "manifest.json"
	voiceSyncInterval   = 10 * time.Minute
	voiceListPageSize   = 100
	voiceListMaxPages   = 50
	voiceMaxVariants    = 3
	moduleDataEnvVar    = "VIAM_MODULE_DATA"
	voiceTakesSubdir    = "voice-takes"
	voiceFallbackParent = "/root"
)

var errVoiceUnavailable = errors.New("voice takes unavailable: bark-monitor has no Viam app connection (VIAM_API_KEY/VIAM_API_KEY_ID and the part id env var must be set)")

// Line ids come from data tags, which anyone with data access can set. Only ids of this shape
// become directory names, so a tag can never point a write outside the takes directory.
var voiceLineIDPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// voiceTakeRef is one uploaded take, without its audio.
type voiceTakeRef struct {
	ID         string
	LineID     string
	RecordedAt time.Time
}

// voiceTakeSource lists and downloads takes. dataClientVoiceSource is the real one.
type voiceTakeSource interface {
	listVoiceTakes(ctx context.Context) ([]voiceTakeRef, error)
	downloadVoiceTake(ctx context.Context, id string) ([]byte, error)
}

// voiceEntry is one variant the manifest records as held locally.
type voiceEntry struct {
	TakeID     string    `json:"take_id"`
	RecordedAt time.Time `json:"recorded_at"`
}

type voiceSyncResult struct {
	Downloaded int
	Removed    int
	Held       int      // lines with at least one variant
	Skipped    []string // takes ignored, with why
}

type voiceLibrary struct {
	dir string
	src voiceTakeSource

	syncMu   sync.Mutex // one sync at a time
	mu       sync.Mutex // guards manifest and lastSync
	manifest map[string][]voiceEntry
	lastSync time.Time
}

// voiceTakesDir is where takes are kept: the module's persistent data directory, which survives
// module updates, or /root when run outside viam-server.
func voiceTakesDir() string {
	parent := os.Getenv(moduleDataEnvVar)
	if parent == "" {
		parent = voiceFallbackParent
	}
	return filepath.Join(parent, voiceTakesSubdir)
}

func newVoiceLibrary(dir string, src voiceTakeSource) (*voiceLibrary, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating voice takes dir %q: %w", dir, err)
	}
	v := &voiceLibrary{dir: dir, src: src, manifest: map[string][]voiceEntry{}}
	raw, err := os.ReadFile(filepath.Join(dir, voiceManifestName))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("reading voice manifest: %w", err)
	default:
		// An unreadable manifest only costs a re-download, so start empty rather than fail.
		if json.Unmarshal(raw, &v.manifest) != nil {
			v.manifest = map[string][]voiceEntry{}
		}
	}
	return v, nil
}

// newestVoiceTakes keeps up to voiceMaxVariants newest takes per line, newest first, dropping
// takes whose line id can't be a directory name.
func newestVoiceTakes(refs []voiceTakeRef) (map[string][]voiceTakeRef, []string) {
	byLine := map[string][]voiceTakeRef{}
	var skipped []string
	for _, r := range refs {
		if !voiceLineIDPattern.MatchString(r.LineID) {
			skipped = append(skipped, fmt.Sprintf("%s: unusable line id %q", r.ID, r.LineID))
			continue
		}
		byLine[r.LineID] = append(byLine[r.LineID], r)
	}
	for line, takes := range byLine {
		sort.Slice(takes, func(i, j int) bool { return takes[i].RecordedAt.After(takes[j].RecordedAt) })
		if len(takes) > voiceMaxVariants {
			takes = takes[:voiceMaxVariants]
		}
		byLine[line] = takes
	}
	return byLine, skipped
}

// takeFileName derives a file name from a take id, which contains slashes and so can't be one.
func takeFileName(takeID string) string {
	sum := sha256.Sum256([]byte(takeID))
	return hex.EncodeToString(sum[:8]) + ".wav"
}

func (v *voiceLibrary) path(lineID, takeID string) string {
	return filepath.Join(v.dir, lineID, takeFileName(takeID))
}

// sync brings the local variants in line with the newest uploaded takes. A take that fails to
// download is reported and retried on the next sync; the line keeps whatever variants it has.
func (v *voiceLibrary) sync(ctx context.Context) (voiceSyncResult, error) {
	v.syncMu.Lock()
	defer v.syncMu.Unlock()

	refs, err := v.src.listVoiceTakes(ctx)
	if err != nil {
		return voiceSyncResult{}, fmt.Errorf("listing voice takes: %w", err)
	}
	wanted, skipped := newestVoiceTakes(refs)
	res := voiceSyncResult{Skipped: skipped}

	v.mu.Lock()
	held := map[string]bool{}
	for line, entries := range v.manifest {
		for _, e := range entries {
			if fileExists(v.path(line, e.TakeID)) {
				held[line+"\x00"+e.TakeID] = true
			}
		}
	}
	v.mu.Unlock()

	var failures []error
	next := map[string][]voiceEntry{}
	for line, takes := range wanted {
		for _, ref := range takes {
			if !held[line+"\x00"+ref.ID] {
				if err := v.download(ctx, line, ref.ID); err != nil {
					failures = append(failures, fmt.Errorf("%s: %w", line, err))
					continue
				}
				res.Downloaded++
			}
			next[line] = append(next[line], voiceEntry{TakeID: ref.ID, RecordedAt: ref.RecordedAt})
		}
	}

	removed, err := v.sweep(next)
	if err != nil {
		failures = append(failures, err)
	}
	res.Removed = removed
	res.Held = len(next)

	if err := v.saveManifest(next); err != nil {
		failures = append(failures, err)
	}
	v.mu.Lock()
	v.manifest = next
	v.lastSync = time.Now()
	v.mu.Unlock()
	return res, errors.Join(failures...)
}

func (v *voiceLibrary) download(ctx context.Context, line, takeID string) error {
	wav, err := v.src.downloadVoiceTake(ctx, takeID)
	if err != nil {
		return err
	}
	if !isWAV(wav) {
		return errors.New("not a WAV file")
	}
	if err := os.MkdirAll(filepath.Join(v.dir, line), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(v.path(line, takeID), wav)
}

// sweep deletes every take file not in keep, plus emptied line directories, and returns how
// many takes it removed. Anything in the directory that isn't a take is left alone.
func (v *voiceLibrary) sweep(keep map[string][]voiceEntry) (int, error) {
	wantFiles := map[string]bool{}
	for line, entries := range keep {
		for _, e := range entries {
			wantFiles[v.path(line, e.TakeID)] = true
		}
	}
	dirs, err := os.ReadDir(v.dir)
	if err != nil {
		return 0, fmt.Errorf("reading voice takes dir: %w", err)
	}
	removed := 0
	var failures []error
	for _, d := range dirs {
		if !d.IsDir() || !voiceLineIDPattern.MatchString(d.Name()) {
			continue
		}
		lineDir := filepath.Join(v.dir, d.Name())
		files, err := os.ReadDir(lineDir)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		left := 0
		for _, f := range files {
			p := filepath.Join(lineDir, f.Name())
			if wantFiles[p] || !strings.HasSuffix(f.Name(), ".wav") {
				left++
				continue
			}
			if err := os.Remove(p); err != nil {
				failures = append(failures, err)
				left++
				continue
			}
			removed++
		}
		if left == 0 {
			_ = os.Remove(lineDir)
		}
	}
	return removed, errors.Join(failures...)
}

func (v *voiceLibrary) saveManifest(m map[string][]voiceEntry) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding voice manifest: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(v.dir, voiceManifestName), raw); err != nil {
		return fmt.Errorf("writing voice manifest: %w", err)
	}
	return nil
}

// variantCounts reports how many variants each held line has.
func (v *voiceLibrary) variantCounts() map[string]int {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make(map[string]int, len(v.manifest))
	for line, entries := range v.manifest {
		if len(entries) > 0 {
			out[line] = len(entries)
		}
	}
	return out
}

// variant returns the WAV of one variant of a line, 0 being the newest.
func (v *voiceLibrary) variant(lineID string, i int) ([]byte, bool) {
	v.mu.Lock()
	entries := v.manifest[lineID]
	v.mu.Unlock()
	if i < 0 || i >= len(entries) {
		return nil, false
	}
	wav, err := os.ReadFile(v.path(lineID, entries[i].TakeID))
	if err != nil {
		return nil, false
	}
	return wav, true
}

// status describes what's held, for the voice_takes command.
func (v *voiceLibrary) status() map[string]any {
	counts := v.variantCounts()
	lines := make([]string, 0, len(counts))
	takes := 0
	for id, n := range counts {
		lines = append(lines, id)
		takes += n
	}
	sort.Strings(lines)
	out := map[string]any{"dir": v.dir, "count": len(lines), "takes": takes, "lines": toAny(lines)}
	v.mu.Lock()
	if !v.lastSync.IsZero() {
		out["last_sync"] = v.lastSync.UTC().Format(time.RFC3339)
	}
	v.mu.Unlock()
	return out
}

func toAny(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func isWAV(b []byte) bool {
	return len(b) >= 12 && bytes.Equal(b[0:4], []byte("RIFF")) && bytes.Equal(b[8:12], []byte("WAVE"))
}

// writeFileAtomic writes via a temp file and rename, so playback never reads a half-written take.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck,gosec // already failing
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// dataClientVoiceSource reads takes from Viam data, limited to this machine part's uploads.
type dataClientVoiceSource struct {
	client *app.DataClient
	partID string
}

func (d dataClientVoiceSource) listVoiceTakes(ctx context.Context) ([]voiceTakeRef, error) {
	filter := &app.Filter{
		PartID:     d.partID,
		TagsFilter: app.TagsFilter{Type: app.TagsFilterTypeMatchByOr, Tags: []string{voiceTag}},
	}
	var refs []voiceTakeRef
	last := ""
	for page := 0; page < voiceListMaxPages; page++ {
		resp, err := d.client.BinaryDataByFilter(ctx, false, &app.DataByFilterOptions{Filter: filter, Limit: voiceListPageSize, Last: last})
		if err != nil {
			return nil, err
		}
		for _, item := range resp.BinaryData {
			if ref, ok := voiceTakeFromMetadata(item.Metadata); ok {
				refs = append(refs, ref)
			}
		}
		if len(resp.BinaryData) < voiceListPageSize || resp.Last == "" {
			break
		}
		last = resp.Last
	}
	return refs, nil
}

func voiceTakeFromMetadata(m *app.BinaryMetadata) (voiceTakeRef, bool) {
	if m == nil || m.BinaryDataID == "" {
		return voiceTakeRef{}, false
	}
	var isVoice bool
	var lineID string
	for _, t := range m.CaptureMetadata.Tags {
		if t == voiceTag {
			isVoice = true
		}
		if id, ok := strings.CutPrefix(t, voiceLineTagPrefix); ok {
			lineID = id
		}
	}
	if !isVoice || lineID == "" {
		return voiceTakeRef{}, false
	}
	return voiceTakeRef{ID: m.BinaryDataID, LineID: lineID, RecordedAt: m.TimeReceived}, true
}

func (d dataClientVoiceSource) downloadVoiceTake(ctx context.Context, id string) ([]byte, error) {
	items, err := d.client.BinaryDataByIDs(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	if len(items) == 0 || len(items[0].Binary) == 0 {
		return nil, errors.New("no audio in take")
	}
	return items[0].Binary, nil
}
