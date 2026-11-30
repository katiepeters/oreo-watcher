package barkmonitor

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Warnings in the owner's voice are assembled from recorded lines, chosen for novelty: a dog
// stops reacting to a sound it hears too often, so the picker steers away from whatever played
// recently. The line ids here are the ones the app's Voice page records (src/lib/voiceScript.ts).

type phraseSlot string

const (
	slotNameCall phraseSlot = "name-call" // "Oreo!" opening a sentence
	slotNameEnd  phraseSlot = "name-end"  // "…, Oreo." closing one
	slotWarn     phraseSlot = "warn"      // first warnings: "Quiet."
	slotFirm     phraseSlot = "firm"      // firmer: "That's enough."
	slotTalk     phraseSlot = "talk"      // conversational: "What do you think you're doing?"
)

var slotLinePrefix = map[phraseSlot]string{slotWarn: "warn-", slotFirm: "firm-", slotTalk: "talk-"}

type phraseTemplate struct {
	id    string // recorded in session readings; keep stable once data is collected under it
	stage int    // 1 for the first warning, 2 for the second
	slots []phraseSlot
}

var phraseTemplates = []phraseTemplate{
	{"w1-name-warn", 1, []phraseSlot{slotNameCall, slotWarn}},
	{"w1-warn", 1, []phraseSlot{slotWarn}},
	{"w1-warn-name", 1, []phraseSlot{slotWarn, slotNameEnd}},
	{"w1-name-talk", 1, []phraseSlot{slotNameCall, slotTalk}},
	{"w2-name-firm", 2, []phraseSlot{slotNameCall, slotFirm}},
	{"w2-firm", 2, []phraseSlot{slotFirm}},
	{"w2-firm-name", 2, []phraseSlot{slotFirm, slotNameEnd}},
	{"w2-talk-name", 2, []phraseSlot{slotTalk, slotNameEnd}},
	{"w2-name-warn-firm", 2, []phraseSlot{slotNameCall, slotWarn, slotFirm}},
}

// Ways to address dogs without a name, matching the app's group words.
var (
	oneUnknownDogBases = []string{"group-pup", "group-buddy"}
	severalDogsBases   = []string{"group-pups", "group-both-of-you", "group-you-guys"}
)

const (
	// noveltyDecay sets how fast something recovers after playing: its weight is
	// 1 - noveltyDecay^(picks since it played), so 0.3 right after, ~0.8 four picks later.
	noveltyDecay = 0.7
	// recentPhraseWindow is how many picks must pass before the exact same phrase can repeat.
	recentPhraseWindow = 10
	// sameOpeningPenalty discourages starting with the line the previous warning started with.
	sameOpeningPenalty = 0.2
	phraseHistoryLimit = 100
	phraseHistoryName  = "phrase-history.json"
)

// phrase is one assembled warning: lines in order, and which variant of each to play.
type phrase struct {
	Template string   `json:"template"`
	Lines    []string `json:"lines"`
	Variants []int    `json:"variants"`
}

// key identifies the words of a phrase, ignoring which variants played.
func (p phrase) key() string {
	return p.Template + ":" + strings.Join(p.Lines, "+")
}

type phraseRecord struct {
	phrase
	At time.Time `json:"at"`
}

type phrasePicker struct {
	mu      sync.Mutex
	rng     *rand.Rand
	path    string // where history persists across restarts; empty to keep it in memory only
	history []phraseRecord
}

func newPhrasePicker(path string, rng *rand.Rand) *phrasePicker {
	p := &phrasePicker{rng: rng, path: path}
	if path == "" {
		return p
	}
	if raw, err := os.ReadFile(path); err == nil {
		// A lost history only costs a little novelty, so a bad file is ignored.
		_ = json.Unmarshal(raw, &p.history)
	}
	return p
}

// voiceSlug matches the app's slugify, so a classifier label finds the name lines recorded for it.
func voiceSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range norm.NFKD.String(strings.ToLower(name)) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(r)
		default:
			dash = true
		}
	}
	return b.String()
}

// nameBases picks how to address the barking dogs: the dog's own name when exactly one dog was
// identified and its name is recorded, a group word for several dogs, otherwise a word for one
// dog whose name isn't known.
func nameBases(dogs []string, held map[string]int) []string {
	slugs := map[string]bool{}
	for _, d := range dogs {
		if s := voiceSlug(strings.TrimSpace(d)); s != "" {
			slugs[s] = true
		}
	}
	switch {
	case len(slugs) >= 2:
		return severalDogsBases
	case len(slugs) == 1:
		for s := range slugs {
			base := "dog-" + s
			if held[base+"-call"] > 0 || held[base+"-end"] > 0 {
				return []string{base}
			}
		}
	}
	return oneUnknownDogBases
}

func slotOptions(slot phraseSlot, bases []string, held map[string]int) []string {
	var opts []string
	switch slot {
	case slotNameCall, slotNameEnd:
		tone := "-call"
		if slot == slotNameEnd {
			tone = "-end"
		}
		for _, b := range bases {
			if held[b+tone] > 0 {
				opts = append(opts, b+tone)
			}
		}
	default:
		prefix := slotLinePrefix[slot]
		for line, n := range held {
			if n > 0 && strings.HasPrefix(line, prefix) {
				opts = append(opts, line)
			}
		}
	}
	return opts
}

// candidates lists every phrase a template can make from the held lines, in a stable order.
func candidates(t phraseTemplate, bases []string, held map[string]int) [][]string {
	combos := [][]string{nil}
	for _, slot := range t.slots {
		opts := slotOptions(slot, bases, held)
		slices.Sort(opts)
		var next [][]string
		for _, c := range combos {
			for _, o := range opts {
				next = append(next, append(append([]string(nil), c...), o))
			}
		}
		combos = next
	}
	return combos
}

// picksSince counts picks back to the most recent one matching, 1 being the latest pick;
// 0 means it never played within the remembered history.
func (p *phrasePicker) picksSince(match func(phraseRecord) bool) int {
	for i := len(p.history) - 1; i >= 0; i-- {
		if match(p.history[i]) {
			return len(p.history) - i
		}
	}
	return 0
}

func novelty(picksAgo int) float64 {
	if picksAgo == 0 {
		return 1
	}
	return 1 - math.Pow(noveltyDecay, float64(picksAgo))
}

func weightedIndex(rng *rand.Rand, weights []float64) int {
	total := 0.0
	for _, w := range weights {
		total += w
	}
	if total <= 0 {
		return rng.IntN(len(weights))
	}
	x := rng.Float64() * total
	for i, w := range weights {
		if x < w {
			return i
		}
		x -= w
	}
	return len(weights) - 1
}

// pick chooses a warning for a stage from the held lines and records it. It returns false when
// no template can be filled, so the caller falls back to the built-in sound.
func (p *phrasePicker) pick(stage int, dogs []string, held map[string]int) (phrase, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	bases := nameBases(dogs, held)
	recent := map[string]bool{}
	for i := max(0, len(p.history)-recentPhraseWindow); i < len(p.history); i++ {
		recent[p.history[i].key()] = true
	}

	// Each template keeps only its phrases that haven't played recently. Templates left with
	// none sit out, unless every template is in that state.
	type option struct {
		t      phraseTemplate
		combos [][]string
	}
	var fresh, all []option
	for _, t := range phraseTemplates {
		if t.stage != stage {
			continue
		}
		combos := candidates(t, bases, held)
		if len(combos) == 0 {
			continue
		}
		all = append(all, option{t, combos})
		var f [][]string
		for _, c := range combos {
			if !recent[phrase{Template: t.id, Lines: c}.key()] {
				f = append(f, c)
			}
		}
		if len(f) > 0 {
			fresh = append(fresh, option{t, f})
		}
	}
	opts := fresh
	if len(opts) == 0 {
		opts = all
	}
	if len(opts) == 0 {
		return phrase{}, false
	}

	tWeights := make([]float64, len(opts))
	for i, o := range opts {
		id := o.t.id
		tWeights[i] = novelty(p.picksSince(func(r phraseRecord) bool { return r.Template == id }))
	}
	chosen := opts[weightedIndex(p.rng, tWeights)]

	lastOpening := ""
	if n := len(p.history); n > 0 && len(p.history[n-1].Lines) > 0 {
		lastOpening = p.history[n-1].Lines[0]
	}
	weights := make([]float64, len(chosen.combos))
	for i, lines := range chosen.combos {
		w := 1.0
		for _, l := range lines {
			line := l
			w *= novelty(p.picksSince(func(r phraseRecord) bool { return slices.Contains(r.Lines, line) }))
		}
		if lines[0] == lastOpening {
			w *= sameOpeningPenalty
		}
		weights[i] = math.Max(w, 1e-6)
	}
	lines := chosen.combos[weightedIndex(p.rng, weights)]

	ph := phrase{Template: chosen.t.id, Lines: lines, Variants: make([]int, len(lines))}
	for i, l := range lines {
		ph.Variants[i] = p.pickVariant(l, held[l])
	}
	p.history = append(p.history, phraseRecord{phrase: ph, At: time.Now()})
	if len(p.history) > phraseHistoryLimit {
		p.history = p.history[len(p.history)-phraseHistoryLimit:]
	}
	return ph, true
}

// pickVariant avoids repeating the variant a line used the last time it played.
func (p *phrasePicker) pickVariant(line string, count int) int {
	if count <= 1 {
		return 0
	}
	last := -1
	for i := len(p.history) - 1; i >= 0 && last < 0; i-- {
		for j, l := range p.history[i].Lines {
			if l == line && j < len(p.history[i].Variants) {
				last = p.history[i].Variants[j]
				break
			}
		}
	}
	v := p.rng.IntN(count - 1)
	if last < 0 || last >= count {
		return p.rng.IntN(count)
	}
	if v >= last {
		v++
	}
	return v
}

// save persists the history so novelty survives restarts.
func (p *phrasePicker) save() error {
	if p.path == "" {
		return nil
	}
	p.mu.Lock()
	raw, err := json.Marshal(p.history)
	p.mu.Unlock()
	if err != nil {
		return err
	}
	return writeFileAtomic(p.path, raw)
}
