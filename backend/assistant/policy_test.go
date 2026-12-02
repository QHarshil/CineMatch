package assistant

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
)

func TestClarifyPolicyFileUsesKnownActionsAndFeatures(t *testing.T) {
	if _, err := ParseClarifyPolicy(clarifyPolicyJSON); err != nil {
		t.Fatal(err)
	}
}

func TestParseClarifyPolicyRejectsUnknownNames(t *testing.T) {
	for name, raw := range map[string]string{
		"no version":      `{"weights":{}}`,
		"long version":    `{"version":"` + strings.Repeat("v", maxPolicyVersion+1) + `"}`,
		"unknown action":  `{"version":"x","weights":{"wait":{"bias":1}}}`,
		"unknown feature": `{"version":"x","weights":{"ask":{"mood":1}}}`,
		"not JSON":        `{"version":`,
	} {
		if _, err := ParseClarifyPolicy([]byte(raw)); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}
	p, err := ParseClarifyPolicy([]byte(`{"version":"uniform"}`))
	if err != nil {
		t.Fatal(err)
	}
	probs := p.Probabilities(map[string]float64{"bias": 1}, map[string]bool{ActionRecommend: true, ActionAsk: true, ActionSlate: true})
	for _, action := range clarifyActions {
		if math.Abs(probs[action]-1.0/3) > 1e-12 {
			t.Fatalf("a policy without weights is not uniform: %v", probs)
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
			probs := defaultClarifyPolicy.Probabilities(features, eligible)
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
func forcing(action string) ClarifyPolicy {
	return ClarifyPolicy{Version: "test-" + action, Weights: map[string]map[string]float64{action: {"bias": 100}}}
}

func clarifyRun(t *testing.T, mode ClarifyMode, policy ClarifyPolicy, hits []db.SearchHit, req Request, search string) (Outcome, []Event, *scriptedModel) {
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
	movies := []db.Movie{
		{ID: "m0", MediaType: "movie", Genres: []string{"Comedy", "Drama"}},
		{ID: "m1", MediaType: "movie", Genres: []string{"Comedy"}},
		{ID: "m2", MediaType: "tv", Genres: []string{"Drama"}},
	}
	genres := []ClarifyOption{{Value: "comedy"}, {Value: "drama"}}
	if got := slateFor(movies, facetGenre, genres); !slices.Equal(got, []int{0, 2}) {
		t.Fatalf("genre slate %v, want [0 2]", got)
	}
	media := []ClarifyOption{{Value: "movie"}, {Value: "tv"}}
	if got := slateFor(movies, facetMediaType, media); !slices.Equal(got, []int{0, 2}) {
		t.Fatalf("media slate %v, want [0 2]", got)
	}
}

// PlanClarify is what production and the simulator share, so its features
// must not depend on anything outside the input.
func TestPlanClarifyFeaturesComeFromTheInput(t *testing.T) {
	var in ClarifyInput
	for _, h := range eightTitles() {
		in.Candidates = append(in.Candidates, h.Movie)
		in.Similarities = append(in.Similarities, h.Similarity)
	}
	in.QueryWords, in.TurnIndex, in.KnownPreferences = 3, 2, 4
	plan, ok := PlanClarify(in)
	if !ok {
		t.Fatal("eight candidates gave no plan")
	}
	want := map[string]float64{
		"bias": 1, "log_candidates": round3(math.Log1p(8)), "log_query_words": round3(math.Log1p(3)),
		"turn_index": 0.2, "known_preferences": 0.4, "top_similarity": 0.8, "similarity_gap": 0.05,
		"constrained_facets": 0, "asked_last_turn": 0,
	}
	for name, v := range want {
		if plan.Features[name] != v {
			t.Errorf("%s = %v, want %v", name, plan.Features[name], v)
		}
	}
	if plan.Facet != facetMediaType || !plan.Eligible[ActionAsk] || !plan.Eligible[ActionSlate] || len(plan.Slate) != 2 {
		t.Fatalf("plan %+v", plan)
	}
	if _, ok := PlanClarify(ClarifyInput{Candidates: in.Candidates[:clarifyMinCandidates-1]}); ok {
		t.Fatal("planned over too few candidates")
	}
	in.Pinned = map[string]bool{facetMediaType: true, facetLanguage: false}
	if plan, _ := PlanClarify(in); plan.Features["constrained_facets"] != 1 || plan.Facet == facetMediaType {
		t.Fatalf("pinned plan %+v", plan)
	}
}
