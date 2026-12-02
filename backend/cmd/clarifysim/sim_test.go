package main

import (
	"bytes"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/harshilc/cinematch-backend/assistant"
)

var uniform = assistant.ClarifyPolicy{Version: "uniform"}

// mixedPool builds n titles that share genre, year and runtime, with films
// and series alternating, so media type is the question worth asking. With
// korean set, every other pair is Korean and the rest English.
func mixedPool(n int, korean bool, target int) episode {
	ep := episode{ID: "mixed"}
	for i := range n {
		lang := "en"
		if korean && i%4 < 2 {
			lang = "ko"
		}
		ep.Candidates = append(ep.Candidates, episodeTitle{
			ID: fmt.Sprintf("c%02d", i), MediaType: []string{"movie", "tv"}[i%2],
			Genres: []string{"Drama"}, ReleaseYear: 2015, OriginalLanguage: lang, Runtime: 100,
		})
	}
	ep.Target = ep.Candidates[target]
	return ep
}

func TestReplayPlaysEveryEligibleAction(t *testing.T) {
	miss, asked, hitAfterAsking := outcome{}, outcome{Asked: 1}, outcome{Hit: 1, Asked: 1}
	tests := []struct {
		name string
		ep   episode
		who  person
		want map[string]outcome
	}{
		{
			// Recommend shows c00 to c05. The answer filters the whole pool
			// to series, whose sixth is the target. The slate shows c00 and
			// c01, then the other series.
			name: "a series past the shown ten", ep: mixedPool(12, false, 11),
			want: map[string]outcome{assistant.ActionRecommend: miss, assistant.ActionAsk: hitAfterAsking, assistant.ActionSlate: hitAfterAsking},
		},
		{
			name: "a series shown but past the picks", ep: mixedPool(12, false, 7),
			want: map[string]outcome{assistant.ActionRecommend: miss, assistant.ActionAsk: hitAfterAsking, assistant.ActionSlate: hitAfterAsking},
		},
		{
			// Six series come back after the answer, one short of the
			// target. After a slate, the series already shown make room.
			name: "the seventh series", ep: mixedPool(14, false, 13),
			want: map[string]outcome{assistant.ActionRecommend: miss, assistant.ActionAsk: asked, assistant.ActionSlate: hitAfterAsking},
		},
		{
			name: "a slate title", ep: mixedPool(12, false, 1),
			want: map[string]outcome{assistant.ActionRecommend: {Hit: 1}, assistant.ActionAsk: hitAfterAsking, assistant.ActionSlate: {Hit: 1}},
		},
		{
			// The person answers films, so only films come back.
			name: "answers wrong", ep: mixedPool(12, false, 11), who: person{answersWrong: true},
			want: map[string]outcome{assistant.ActionRecommend: miss, assistant.ActionAsk: asked, assistant.ActionSlate: asked},
		},
		{
			// A wrong answer cannot lose a title recommend would have shown
			// only because the slate already holds it.
			name: "answers wrong about a slate title", ep: mixedPool(12, false, 1), who: person{answersWrong: true},
			want: map[string]outcome{assistant.ActionRecommend: {Hit: 1}, assistant.ActionAsk: asked, assistant.ActionSlate: {Hit: 1}},
		},
		{
			name: "says either is fine", ep: mixedPool(12, false, 11), who: person{saysEither: true},
			want: map[string]outcome{assistant.ActionRecommend: miss, assistant.ActionAsk: asked, assistant.ActionSlate: asked},
		},
		{
			// The six series are the candidates, and nothing is left to ask.
			name: "asked for series up front", ep: mixedPool(12, false, 11),
			who:  person{revealed: []revealedFacet{{"media_type", "tv"}}},
			want: map[string]outcome{assistant.ActionRecommend: {Hit: 1}},
		},
		{
			// Korean series are c01, c05, c09, c13, c17 and c21. Dropping
			// the stated language after the answer would bring c03 and c07
			// instead.
			name: "answers within the stated language", ep: mixedPool(24, true, 21),
			who:  person{revealed: []revealedFacet{{"language", "ko"}}},
			want: map[string]outcome{assistant.ActionRecommend: miss, assistant.ActionAsk: hitAfterAsking, assistant.ActionSlate: hitAfterAsking},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec, ok := replay(tc.ep, tc.who, uniform, defaultConfig)
			if !ok {
				t.Fatal("policy did not run")
			}
			if !reflect.DeepEqual(rec.Oracle, tc.want) {
				t.Fatalf("oracle %v, want %v", rec.Oracle, tc.want)
			}
			if rec.Outcome != rec.Oracle[rec.Action] || !rec.TargetInPool {
				t.Fatalf("logged %s %+v, oracle %v", rec.Action, rec.Outcome, rec.Oracle)
			}
			if got := rec.Features["constrained_facets"]; got != float64(len(tc.who.revealed)) {
				t.Fatalf("constrained_facets %v with %d stated facets", got, len(tc.who.revealed))
			}
		})
	}
}

// A comedy drama fits both genre options; the person's pick decides which
// titles come back.
func TestReplayAnswerFollowsThePick(t *testing.T) {
	ep := mixedPool(12, false, 11)
	for i := range ep.Candidates {
		ep.Candidates[i].MediaType = "movie"
		ep.Candidates[i].Genres = []string{[]string{"Comedy", "Drama"}[i%2]}
	}
	ep.Candidates[11].Genres = []string{"Drama", "Comedy"}
	ep.Target = ep.Candidates[11]
	for _, tc := range []struct {
		pick float64
		hit  int
	}{{0, 0}, {0.9, 1}} {
		rec, ok := replay(ep, person{pick: tc.pick}, uniform, defaultConfig)
		if !ok || rec.Facet != "genre" {
			t.Fatalf("pick %v: ok %v facet %q", tc.pick, ok, rec.Facet)
		}
		if got := rec.Oracle[assistant.ActionAsk]; got != (outcome{Hit: tc.hit, Asked: 1}) {
			t.Errorf("pick %v: ask %+v, want hit %d", tc.pick, got, tc.hit)
		}
	}
}

func TestDrawPersonFollowsTheConfig(t *testing.T) {
	ep := mixedPool(12, false, 11)
	for _, chance := range []float64{0, 0.15, 1} {
		cfg := defaultConfig
		cfg.NoPreference, cfg.WrongAnswer = chance, 1-chance
		either, wrong := 0, 0
		const n = 4000
		for i := range n {
			cfg.Salt = fmt.Sprint(i)
			who := drawPerson(ep, cfg)
			if who.saysEither {
				either++
			}
			if who.answersWrong {
				wrong++
			}
		}
		if got := float64(either) / n; math.Abs(got-chance) > 0.02 {
			t.Errorf("says either %.3f of the time, want %.2f", got, chance)
		}
		if got := float64(wrong) / n; math.Abs(got-(1-chance)) > 0.02 {
			t.Errorf("answers wrong %.3f of the time, want %.2f", got, 1-chance)
		}
	}
}

func TestReplaySkipsWhatProductionSkips(t *testing.T) {
	if _, ok := replay(mixedPool(12, false, 11), person{revealed: []revealedFacet{{"language", "ko"}}}, uniform, defaultConfig); ok {
		t.Fatal("ran with no candidate passing the filter")
	}
	if _, ok := replay(mixedPool(5, false, 4), person{}, uniform, defaultConfig); ok {
		t.Fatal("ran over five candidates")
	}
}

func TestReplayWithTheTargetOutsideThePool(t *testing.T) {
	ep := mixedPool(12, false, 0)
	ep.Target = episodeTitle{ID: "elsewhere", MediaType: "tv"}
	rec, ok := replay(ep, person{}, uniform, defaultConfig)
	if !ok || rec.TargetInPool {
		t.Fatalf("ok %v, in pool %v", ok, rec.TargetInPool)
	}
	for action, o := range rec.Oracle {
		if o.Hit != 0 {
			t.Errorf("%s hit a title that is not in the pool", action)
		}
	}
}

// The person reveals only the target's own values, and the same episode and
// salt always draw the same person and action.
func TestSimulateIsReproducible(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "episodes.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	episodes, err := readEpisodes(f)
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range episodes {
		for salt := range 20 {
			cfg := defaultConfig
			cfg.Salt = fmt.Sprint(salt)
			who := drawPerson(ep, cfg)
			for _, r := range who.revealed {
				if !slices.Contains(assistant.FacetValues(r.facet, ep.Target.movie()), r.value) {
					t.Fatalf("revealed %s=%s, not a value of the target", r.facet, r.value)
				}
			}
			a, okA := simulate(ep, uniform, cfg)
			b, okB := simulate(ep, uniform, cfg)
			if okA != okB || !reflect.DeepEqual(a, b) {
				t.Fatalf("episode %s salt %d gave two different records", ep.ID, salt)
			}
		}
	}
}

// randomEpisode draws a pool of 30 over a small catalog, so targets are
// sometimes outside the pool and facets vary in how informative they are.
func randomEpisode(rng *rand.Rand, i int) episode {
	genres := [][]string{{"Drama"}, {"Comedy"}, {"Horror"}, {"Drama", "Crime"}, {"Animation"}}
	catalog := make([]episodeTitle, 60)
	for j := range catalog {
		catalog[j] = episodeTitle{
			ID: fmt.Sprintf("m%02d", j), MediaType: []string{"movie", "movie", "tv"}[rng.IntN(3)],
			Genres: genres[rng.IntN(len(genres))], ReleaseYear: 1965 + rng.IntN(60),
			OriginalLanguage: []string{"en", "en", "ko", "fr"}[rng.IntN(4)], Runtime: 80 + rng.IntN(90),
		}
	}
	rng.Shuffle(len(catalog), func(a, b int) { catalog[a], catalog[b] = catalog[b], catalog[a] })
	return episode{ID: fmt.Sprintf("r%05d", i), Target: catalog[rng.IntN(len(catalog))], Candidates: catalog[:30]}
}

// The log is only useful if inverse propensity weighting of its logged
// outcomes recovers another policy's value. Here the value of the embedded
// policy is known exactly from the oracle, so the estimate can be checked.
func TestUniformLogsGiveUnbiasedEstimates(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))
	target := assistant.DefaultClarifyPolicy()
	const lambda = 0.1
	var terms []float64
	truth := 0.0
	for i := range 6000 {
		rec, ok := simulate(randomEpisode(rng, i), uniform, defaultConfig)
		if !ok {
			continue
		}
		total := 0.0
		for _, p := range rec.Logging {
			total += p
		}
		if math.Abs(total-1) > 1e-9 || math.Abs(rec.Propensity-1/float64(len(rec.Eligible))) > 1e-12 {
			t.Fatalf("uniform logging %v drew %s at %v", rec.Logging, rec.Action, rec.Propensity)
		}
		eligible := map[string]bool{}
		for _, a := range rec.Eligible {
			eligible[a] = true
		}
		probs := target.Probabilities(rec.Features, eligible)
		terms = append(terms, probs[rec.Action]/rec.Propensity*rec.Outcome.reward(lambda))
		for action, p := range probs {
			if p > 0 {
				truth += p * rec.Oracle[action].reward(lambda)
			}
		}
	}
	n := float64(len(terms))
	if n < 3000 {
		t.Fatalf("only %v of 6000 episodes decided", n)
	}
	mean, sq := 0.0, 0.0
	for _, x := range terms {
		mean += x / n
	}
	for _, x := range terms {
		sq += (x - mean) * (x - mean)
	}
	stderr := math.Sqrt(sq / (n - 1) / n)
	if want := truth / n; math.Abs(mean-want) > 4*stderr {
		t.Fatalf("IPS estimate %.4f, oracle value %.4f, standard error %.4f over %v decisions", mean, want, stderr, n)
	}
}

func TestReadEpisodesRejectsBadLines(t *testing.T) {
	good := `{"episode":"e1","target":{"id":"a"},"candidates":[{"id":"a"},{"id":"b"}]}`
	if eps, err := readEpisodes(strings.NewReader(good + "\n\n")); err != nil || len(eps) != 1 {
		t.Fatalf("good line: %v, %d episodes", err, len(eps))
	}
	for name, line := range map[string]string{
		"unknown field":    `{"episode":"e1","target":{"id":"a"},"candidates":[{"id":"a","rating":5}]}`,
		"no episode id":    `{"target":{"id":"a"},"candidates":[{"id":"a"}]}`,
		"no target":        `{"episode":"e1","candidates":[{"id":"a"}]}`,
		"empty pool":       `{"episode":"e1","target":{"id":"a"},"candidates":[]}`,
		"repeated title":   `{"episode":"e1","target":{"id":"a"},"candidates":[{"id":"a"},{"id":"a"}]}`,
		"similarity range": `{"episode":"e1","target":{"id":"a"},"candidates":[{"id":"a","similarity":1.5}]}`,
		"repeated episode": good + "\n" + good,
		"truncated":        `{"episode":"e1",`,
		"long episode id":  `{"episode":"` + strings.Repeat("e", maxEpisodeID+1) + `","target":{"id":"a"},"candidates":[{"id":"a"}]}`,
	} {
		if _, err := readEpisodes(strings.NewReader(line)); err == nil {
			t.Errorf("%s: read without error", name)
		}
	}
}

func TestRunWritesDecisionsAndSummary(t *testing.T) {
	out := filepath.Join(t.TempDir(), "log.jsonl")
	var summary bytes.Buffer
	args := []string{"-episodes", filepath.Join("testdata", "episodes.jsonl"), "-out", out, "-lambda", "0.1"}
	if err := run(args, &summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary.String(), "policy uniform: 2 episodes") {
		t.Fatalf("summary:\n%s", summary.String())
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"propensity"`, `"features"`, `"oracle"`, `"eligible"`} {
		if !bytes.Contains(raw, []byte(field)) {
			t.Errorf("log has no %s", field)
		}
	}

	for _, bad := range [][]string{
		{},
		{"-episodes", "x", "-lambda", "2"},
		{"-episodes", "x", "-shown", "0"},
		{"-episodes", "x", "-wrong-answer", "1.5"},
		{"-episodes", filepath.Join("testdata", "episodes.jsonl"), "-policy", "missing.json"},
	} {
		if err := run(bad, &summary); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
}
