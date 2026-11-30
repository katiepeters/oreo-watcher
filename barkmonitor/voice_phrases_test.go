package barkmonitor

import (
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func testPicker(path string) *phrasePicker {
	return newPhrasePicker(path, rand.New(rand.NewPCG(1, 2)))
}

// heldLines builds a library where each line has the given number of variants.
func heldLines(variants int, lines ...string) map[string]int {
	held := map[string]int{}
	for _, l := range lines {
		held[l] = variants
	}
	return held
}

// A library like a finished Voice-page session for one dog named Oreo.
var fullLibrary = heldLines(2,
	"dog-oreo-call", "dog-oreo-neutral", "dog-oreo-end",
	"group-pup-call", "group-pup-end", "group-buddy-call", "group-buddy-end",
	"group-pups-call", "group-pups-end", "group-both-of-you-call", "group-both-of-you-end",
	"group-you-guys-call", "group-you-guys-end",
	"warn-leave-it", "warn-quiet", "warn-hush", "warn-no-barking", "warn-settle-down", "warn-ah-ah", "warn-hey",
	"firm-leave-it", "firm-quiet", "firm-thats-enough", "firm-i-said-quiet", "firm-go-to-bed",
	"talk-what-are-you-doing", "talk-who-are-you-barking-at", "talk-nothing-out-there", "talk-really",
	"praise-good-job", "mode-home", "word-and",
)

func mustPick(t *testing.T, p *phrasePicker, stage int, dogs []string, held map[string]int) phrase {
	t.Helper()
	ph, ok := p.pick(stage, dogs, held)
	if !ok {
		t.Fatalf("no phrase for stage %d, dogs %v", stage, dogs)
	}
	return ph
}

func namesIn(ph phrase) []string {
	var out []string
	for _, l := range ph.Lines {
		if strings.HasPrefix(l, "dog-") || strings.HasPrefix(l, "group-") {
			out = append(out, l)
		}
	}
	return out
}

func TestPickAddressesTheDogsWhoBarked(t *testing.T) {
	cases := []struct {
		name  string
		dogs  []string
		held  map[string]int
		allow []string // name line prefixes the phrase may use
	}{
		{"one identified dog with a recorded name", []string{"oreo"}, fullLibrary, []string{"dog-oreo-"}},
		{"label case and spacing don't matter", []string{" Oreo "}, fullLibrary, []string{"dog-oreo-"}},
		{"one dog whose name isn't recorded", []string{"bella"}, fullLibrary, []string{"group-pup-", "group-buddy-"}},
		{"no dog identified", nil, fullLibrary, []string{"group-pup-", "group-buddy-"}},
		{"two dogs", []string{"oreo", "bella"}, fullLibrary, []string{"group-pups-", "group-both-of-you-", "group-you-guys-"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := testPicker("")
			for i := 0; i < 60; i++ {
				for _, n := range namesIn(mustPick(t, p, 1+i%2, c.dogs, c.held)) {
					if !slices.ContainsFunc(c.allow, func(prefix string) bool { return strings.HasPrefix(n, prefix) }) {
						t.Fatalf("addressed the dogs as %q, want one of %v", n, c.allow)
					}
				}
			}
		})
	}
}

func TestPickUsesTheRightToneForWhereTheNameSits(t *testing.T) {
	p := testPicker("")
	for i := 0; i < 100; i++ {
		ph := mustPick(t, p, 1+i%2, []string{"oreo"}, fullLibrary)
		for j, l := range ph.Lines {
			isName := strings.HasPrefix(l, "dog-") || strings.HasPrefix(l, "group-")
			if isName && j == 0 && !strings.HasSuffix(l, "-call") {
				t.Fatalf("%v opens with %q, want a calling tone", ph.Lines, l)
			}
			if isName && j > 0 && !strings.HasSuffix(l, "-end") {
				t.Fatalf("%v ends with %q, want an end-of-sentence tone", ph.Lines, l)
			}
		}
	}
}

func TestPickEscalatesFromFirstToSecondWarning(t *testing.T) {
	p := testPicker("")
	for i := 0; i < 100; i++ {
		first := mustPick(t, p, 1, []string{"oreo"}, fullLibrary)
		if !strings.HasPrefix(first.Template, "w1-") || slices.ContainsFunc(first.Lines, func(l string) bool { return strings.HasPrefix(l, "firm-") }) {
			t.Fatalf("first warning %+v uses a firm line or second-warning template", first)
		}
		if second := mustPick(t, p, 2, []string{"oreo"}, fullLibrary); !strings.HasPrefix(second.Template, "w2-") {
			t.Fatalf("second warning used template %q", second.Template)
		}
	}
}

func TestPickNeverRepeatsAPhraseWithinTheRecentWindow(t *testing.T) {
	p := testPicker("")
	var keys []string
	for i := 0; i < 300; i++ {
		keys = append(keys, mustPick(t, p, 1, []string{"oreo"}, fullLibrary).key())
	}
	for i := range keys {
		for j := max(0, i-recentPhraseWindow+1); j < i; j++ {
			if keys[i] == keys[j] {
				t.Fatalf("phrase %q repeated after %d picks", keys[i], i-j)
			}
		}
	}
}

func TestPickSpreadsAcrossManyDifferentPhrases(t *testing.T) {
	p := testPicker("")
	phrases := map[string]bool{}
	warnLines := map[string]bool{}
	templates := map[string]bool{}
	for i := 0; i < 100; i++ {
		ph := mustPick(t, p, 1, []string{"oreo"}, fullLibrary)
		phrases[ph.key()] = true
		templates[ph.Template] = true
		for _, l := range ph.Lines {
			if strings.HasPrefix(l, "warn-") {
				warnLines[l] = true
			}
		}
	}
	possible := 0
	for _, tpl := range phraseTemplates {
		if tpl.stage == 1 {
			possible += len(candidates(tpl, nameBases([]string{"oreo"}, fullLibrary), fullLibrary))
		}
	}
	if len(phrases) < possible*9/10 || len(templates) != 4 || len(warnLines) != 7 {
		t.Fatalf("100 first warnings used %d of %d possible phrases, %d/4 templates, %d/7 warn lines",
			len(phrases), possible, len(templates), len(warnLines))
	}
}

func TestPickRarelyOpensTheSameWayTwiceInARow(t *testing.T) {
	p := testPicker("")
	prev, same := "", 0
	const n = 300
	for i := 0; i < n; i++ {
		ph := mustPick(t, p, 1, []string{"oreo"}, fullLibrary)
		if ph.Lines[0] == prev {
			same++
		}
		prev = ph.Lines[0]
	}
	// With one dog, "Oreo!" opens two of four templates, so some repeats are unavoidable.
	if same > n/4 {
		t.Fatalf("opened with the previous warning's first line %d of %d times", same, n)
	}
}

func TestPickAlternatesVariantsOfARepeatedLine(t *testing.T) {
	p := testPicker("")
	held := heldLines(2, "warn-quiet")
	prev := -1
	for i := 0; i < 20; i++ {
		ph := mustPick(t, p, 1, nil, held)
		if ph.Variants[0] == prev {
			t.Fatalf("pick %d played variant %d of warn-quiet twice in a row", i, prev)
		}
		prev = ph.Variants[0]
	}
}

func TestPickStillWorksWithOneUsableLine(t *testing.T) {
	p := testPicker("")
	for i := 0; i < 5; i++ {
		if ph := mustPick(t, p, 1, []string{"oreo"}, heldLines(1, "warn-quiet")); ph.key() != "w1-warn:warn-quiet" {
			t.Fatalf("got %q", ph.key())
		}
	}
}

func TestPickFindsNothingWithoutWarningLines(t *testing.T) {
	p := testPicker("")
	for _, held := range []map[string]int{{}, heldLines(1, "dog-oreo-call", "dog-oreo-end", "praise-good-job")} {
		if ph, ok := p.pick(1, []string{"oreo"}, held); ok {
			t.Fatalf("picked %+v from %v", ph, held)
		}
	}
	if _, ok := p.pick(2, nil, heldLines(1, "warn-quiet")); ok {
		t.Fatal("second warning picked from first-warning lines only")
	}
}

func TestPickHistorySurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), phraseHistoryName)
	p := testPicker(path)
	held := heldLines(1, "warn-quiet", "warn-hush")
	first := mustPick(t, p, 1, nil, held)
	if err := p.save(); err != nil {
		t.Fatal(err)
	}
	restarted := testPicker(path)
	if second := mustPick(t, restarted, 1, nil, held); second.key() == first.key() {
		t.Fatalf("after a restart the picker repeated %q", first.key())
	}
}

func TestVoiceSlugMatchesTheApp(t *testing.T) {
	// Same cases as slugify in the app's voiceScript.test.ts.
	for name, want := range map[string]string{"Oreo": "oreo", "Mr. Biscuit": "mr-biscuit", "Zoë": "zoe", "D'Artagnan": "d-artagnan", "!!": ""} {
		if got := voiceSlug(name); got != want {
			t.Errorf("voiceSlug(%q) = %q, want %q", name, got, want)
		}
	}
}
