package assistant

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
)

func TestClarifyPolicyFileUsesKnownActionsAndFeatures(t *testing.T) {
	p := defaultClarifyPolicy
	if p.Version == "" || len(p.Version) > 40 {
		t.Fatalf("version %q", p.Version)
	}
	for action, weights := range p.Weights {
		if !slices.Contains(clarifyActions, action) {
			t.Errorf("unknown action %q", action)
		}
		for name := range weights {
			if !slices.Contains(clarifyFeatureNames, name) {
				t.Errorf("%s weights unknown feature %q", action, name)
			}
		}
	}
}

// Probabilities sum to 1, every eligible action keeps the floor, and an
// ineligible one gets nothing, whatever the features.
func TestPolicyProbabilitiesKeepTheFloor(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	eligibility := []map[string]bool{
		{ActionRecommend: true, ActionAsk: true, ActionSlate: true},
		{ActionRecommend: true, ActionAsk: true},
		{ActionRecommend: true},
	}
	for range 500 {
		features := map[string]float64{}
		for _, name := range clarifyFeatureNames {
			features[name] = rng.NormFloat64() * 20
		}
		for _, eligible := range eligibility {
			probs := defaultClarifyPolicy.probabilities(features, eligible)
			total := 0.0
			for _, action := range clarifyActions {
				p := probs[action]
				total += p
				if eligible[action] && p < policyFloor-1e-12 {
					t.Fatalf("%s = %v below the floor for %v", action, p, features)
				}
				if !eligible[action] && p != 0 {
					t.Fatalf("ineligible %s = %v", action, p)
				}
			}
			if math.Abs(total-1) > 1e-9 {
				t.Fatalf("probabilities sum to %v", total)
			}
		}
	}
}

// The draw is reproducible from the seed and follows the probabilities.
func TestDrawIsSeededAndUnbiased(t *testing.T) {
	probs := map[string]float64{ActionRecommend: 0.6, ActionAsk: 0.3, ActionSlate: 0.1}
	a1, p1 := draw(probs, "run-42")
	a2, p2 := draw(probs, "run-42")
	if a1 != a2 || p1 != p2 || p1 != probs[a1] {
		t.Fatalf("same seed drew %s %v then %s %v", a1, p1, a2, p2)
	}
	counts := map[string]int{}
	const n = 30000
	for i := range n {
		action, _ := draw(probs, fmt.Sprintf("run-%d", i))
		counts[action]++
	}
	for action, want := range probs {
		if got := float64(counts[action]) / n; math.Abs(got-want) > 0.015 {
			t.Errorf("%s drawn %.3f of the time, want %.2f", action, got, want)
		}
	}
}

// Off-policy estimates are only as good as the logged propensities. On a toy
// bandit with known rewards, inverse propensity weighting of decisions drawn
// by draw recovers a target policy's value.
func TestLoggedPropensitiesGiveUnbiasedEstimates(t *testing.T) {
	logging := map[string]float64{ActionRecommend: 0.5, ActionAsk: 0.3, ActionSlate: 0.2}
	reward := map[string]float64{ActionRecommend: 0.4, ActionAsk: 0.7, ActionSlate: 0.1}
	target := map[string]float64{ActionRecommend: 0.2, ActionAsk: 0.7, ActionSlate: 0.1}
	want := 0.0
	for action, p := range target {
		want += p * reward[action]
	}
	const n = 60000
	estimate := 0.0
	for i := range n {
		action, propensity := draw(logging, fmt.Sprintf("toy-%d", i))
		estimate += target[action] / propensity * reward[action]
	}
	if got := estimate / n; math.Abs(got-want) > 0.01 {
		t.Fatalf("IPS estimate %.4f, true value %.4f", got, want)
	}
}

// eightTitles mixes films and series so media type is the most informative
// question.
func eightTitles() []db.SearchHit {
	var hits []db.SearchHit
	for i := range 8 {
		m := db.Movie{ID: fmt.Sprintf("22222222-0000-4000-8000-%012d", i), Title: fmt.Sprintf("Title %d", i),
			MediaType: []string{"movie", "tv"}[i%2], Genres: []string{"Thriller"}, ReleaseYear: 2015, OriginalLanguage: "ko"}
		hits = append(hits, hit(m, 0.8-float64(i)*0.01))
	}
	return hits
}

// forcing returns a policy that always draws action unless it is ineligible.
func forcing(action string) clarifyPolicy {
	return clarifyPolicy{Version: "test-" + action, Weights: map[string]map[string]float64{action: {"bias": 100}}}
}

func clarifyRun(t *testing.T, mode ClarifyMode, policy clarifyPolicy, hits []db.SearchHit, req Request, search string) (Outcome, []Event, *scriptedModel) {
	t.Helper()
	model := &scriptedModel{replies: []llm.Completion{
		toolCall("c1", toolSearchCatalog, search),
		toolCall("c2", toolPresentPicks, `{"message":"Picks.","picks":[{"ref":"t1","reason":"Fits."}]}`),
	}}
	agent := newTestAgent(model, &stubCatalog{hits: hits}, &stubTitles{}).WithClarifyPolicy(mode)
	agent.policy = policy
	events, emit := collect()
	out := agent.Run(context.Background(), req, emit)
	return out, *events, model
}

var vagueRequest = Request{UserID: "user-1", RunID: "run-1", Turns: []Turn{{Role: "user", Content: "something korean"}}}

func TestShadowModeLogsWithoutActing(t *testing.T) {
	out, events, model := clarifyRun(t, ClarifyShadow, forcing(ActionAsk), eightTitles(), vagueRequest, `{"query":"korean"}`)

	if out.Status != StatusPicks || len(model.received) != 2 {
		t.Fatalf("shadow mode changed the run: %s after %d model calls", out.Status, len(model.received))
	}
	if slices.Contains(eventTypes(events), EventClarify) {
		t.Fatal("shadow mode asked a question")
	}
	p := out.Policy
	if p == nil || p.Action != ActionAsk || p.Executed || p.Version != "test-ask" || p.Propensity <= 0 || p.Propensity > 1 {
		t.Fatalf("decision %+v", p)
	}
	if len(p.Features) != len(clarifyFeatureNames) {
		t.Fatalf("features %v", p.Features)
	}
	for name, v := range p.Features {
		if !slices.Contains(clarifyFeatureNames, name) || math.IsNaN(v) || math.IsInf(v, 0) {
			t.Errorf("feature %s = %v", name, v)
		}
	}
	if p.Features["top_gain"] <= 0 || p.Features["top_similarity"] != 0.8 {
		t.Errorf("features %v", p.Features)
	}
}

// Asking ends the run with a templated question and costs no further model
// call.
func TestOnModeAsksATemplatedQuestion(t *testing.T) {
	out, events, model := clarifyRun(t, ClarifyOn, forcing(ActionAsk), eightTitles(), vagueRequest, `{"query":"korean"}`)

	if out.Status != StatusAnswered || out.Message != "Films or series?" || len(model.received) != 1 {
		t.Fatalf("outcome %s %q after %d model calls", out.Status, out.Message, len(model.received))
	}
	types := eventTypes(events)
	i := slices.Index(types, EventClarify)
	if i < 0 || i+1 >= len(types) || types[i+1] != EventMessage {
		t.Fatalf("events %v, want clarify then message", types)
	}
	data := events[i].Data.(ClarifyData)
	if data.Facet != facetMediaType || len(data.Options) != 2 || data.Options[0].Value != "movie" {
		t.Fatalf("clarify %+v", data)
	}
	if !out.Policy.Executed {
		t.Error("decision not marked executed")
	}
}

func TestOnModeSlateShowsOneTitlePerOption(t *testing.T) {
	out, _, _ := clarifyRun(t, ClarifyOn, forcing(ActionSlate), eightTitles(), vagueRequest, `{"query":"korean"}`)

	if out.Status != StatusPicks || out.Message != slateMessage || len(out.Picks) != 2 {
		t.Fatalf("outcome %s %q with %d picks", out.Status, out.Message, len(out.Picks))
	}
	if out.Picks[0].Movie.MediaType == out.Picks[1].Movie.MediaType {
		t.Fatalf("slate repeats a media type: %+v", out.Picks)
	}
}

func TestPolicyNeverAsksTwiceOrAboutPinnedFacets(t *testing.T) {
	afterQuestion := Request{UserID: "user-1", RunID: "run-2", Turns: []Turn{
		{Role: "user", Content: "something korean"}, {Role: "assistant", Content: "Films or series?"}, {Role: "user", Content: "either"},
	}}
	out, _, _ := clarifyRun(t, ClarifyOn, forcing(ActionAsk), eightTitles(), afterQuestion, `{"query":"korean"}`)
	if out.Policy == nil || out.Policy.Action == ActionAsk || out.Policy.Features["asked_last_turn"] != 1 {
		t.Fatalf("asked again right after a question: %+v", out.Policy)
	}

	// The search pinned media type, and every title shares the other
	// facets, so nothing is worth asking.
	out, events, _ := clarifyRun(t, ClarifyOn, forcing(ActionAsk), eightTitles(), vagueRequest, `{"query":"korean","media_type":"tv"}`)
	if out.Policy == nil || out.Policy.Action != ActionRecommend || slices.Contains(eventTypes(events), EventClarify) {
		t.Fatalf("asked about a pinned facet: %+v", out.Policy)
	}
	if out.Policy.Features["constrained_facets"] != 1 {
		t.Errorf("constrained %v", out.Policy.Features["constrained_facets"])
	}
}

func TestPolicySkipsSmallCandidateSetsAndOffMode(t *testing.T) {
	out, _, _ := clarifyRun(t, ClarifyOn, forcing(ActionAsk), eightTitles()[:5], vagueRequest, `{"query":"korean"}`)
	if out.Policy != nil || out.Status != StatusPicks {
		t.Fatalf("five candidates: %+v, %s", out.Policy, out.Status)
	}
	out, _, _ = clarifyRun(t, ClarifyOff, forcing(ActionAsk), eightTitles(), vagueRequest, `{"query":"korean"}`)
	if out.Policy != nil {
		t.Fatalf("off mode decided: %+v", out.Policy)
	}
}

// A must-prefer facet fills the search filter, which pins the facet, so the
// policy does not ask about what the person already said.
func TestPolicySkipsFacetsFixedByMustPreferences(t *testing.T) {
	store := &stubPreferences{facets: []db.PreferenceFacet{saved(facetMediaType, "tv", polarityPrefer, strengthMust)}}
	model := &scriptedModel{replies: []llm.Completion{toolCall("c1", toolSearchCatalog, `{"query":"korean"}`)}}
	agent := newTestAgent(model, &stubCatalog{hits: eightTitles()}, &stubTitles{}).WithPreferences(store).WithClarifyPolicy(ClarifyShadow)
	agent.policy = forcing(ActionAsk)

	out := agent.Run(context.Background(), vagueRequest, func(Event) {})

	// The stub catalog ignores filters, so films and series both come back;
	// only the pin keeps media type from being asked.
	if out.Policy == nil || out.Policy.Action != ActionRecommend || out.Policy.Features["constrained_facets"] != 1 {
		t.Fatalf("decision %+v", out.Policy)
	}
}

// A question that would barely narrow the candidates is not eligible: here
// only the two lowest-ranked of eight titles have a known media type.
func TestPolicyDoesNotAskALowGainQuestion(t *testing.T) {
	hits := eightTitles()
	for i := range hits {
		if i < 6 {
			hits[i].Movie.MediaType = ""
		}
	}
	movies := make([]db.Movie, len(hits))
	for i, h := range hits {
		movies[i] = h.Movie
	}
	gains := facetGains(movies, nil)
	if len(gains) != 1 || gains[0].gain >= minAskGain {
		t.Fatalf("gains %+v, want one media type gain under %v", gains, minAskGain)
	}
	out, _, _ := clarifyRun(t, ClarifyOn, forcing(ActionAsk), hits, vagueRequest, `{"query":"korean"}`)
	if out.Policy == nil || out.Policy.Action != ActionRecommend {
		t.Fatalf("asked a %.3f-bit question: %+v", gains[0].gain, out.Policy)
	}
}

// Each slate title must have its option's value, and a title with two
// values (a comedy drama) fills only one slot.
func TestSlateForPicksADistinctTitlePerOption(t *testing.T) {
	g := newGroundingSet()
	for _, m := range []db.Movie{
		{ID: "m0", MediaType: "movie", Genres: []string{"Comedy", "Drama"}},
		{ID: "m1", MediaType: "movie", Genres: []string{"Comedy"}},
		{ID: "m2", MediaType: "tv", Genres: []string{"Drama"}},
	} {
		g.add(m, nil, toolSearchCatalog)
	}
	gain := facetGain{facet: facetGenre, options: []clarifyOption{{Value: "comedy"}, {Value: "drama"}}}
	ids := func(ts []*groundedTitle) (out []string) {
		for _, t := range ts {
			out = append(out, t.movie.ID)
		}
		return out
	}
	if got := ids(slateFor(g.candidates(), gain)); !slices.Equal(got, []string{"m0", "m2"}) {
		t.Fatalf("genre slate %v, want [m0 m2]", got)
	}
	media := facetGain{facet: facetMediaType, options: []clarifyOption{{Value: "movie"}, {Value: "tv"}}}
	if got := ids(slateFor(g.candidates(), media)); !slices.Equal(got, []string{"m0", "m2"}) {
		t.Fatalf("media slate %v, want [m0 m2]", got)
	}
}
