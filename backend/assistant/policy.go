package assistant

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/harshilc/cinematch-backend/db"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// The clarify policy decides, once per run, whether to recommend now, ask
// one question, or show a diverse slate that lets the person steer. It runs
// after the first round of catalog tools, from numbers only: the candidates'
// information gains, their similarity spread, and the shape of the request.
// Asking costs no model tokens, since the question and its options come from
// Go templates.
//
// The policy is a linear softmax with a floor on every eligible action, so
// logged decisions carry the propensities off-policy evaluation needs. The
// draw is seeded from the run ID, so a decision can be reproduced.

// ClarifyMode turns the policy off, logs its decisions without acting on
// them (shadow), or acts on them (on).
type ClarifyMode string

// Clarify modes, from ASSISTANT_CLARIFY_POLICY.
const (
	ClarifyOff    ClarifyMode = "off"
	ClarifyShadow ClarifyMode = "shadow"
	ClarifyOn     ClarifyMode = "on"
)

// ParseClarifyMode reads ASSISTANT_CLARIFY_POLICY; empty means off.
func ParseClarifyMode(s string) (ClarifyMode, error) {
	switch ClarifyMode(strings.TrimSpace(s)) {
	case "", ClarifyOff:
		return ClarifyOff, nil
	case ClarifyShadow:
		return ClarifyShadow, nil
	case ClarifyOn:
		return ClarifyOn, nil
	}
	return ClarifyOff, fmt.Errorf("ASSISTANT_CLARIFY_POLICY must be off, shadow or on, got %q", s)
}

// Policy actions, stored in assistant_runs.policy_action.
const (
	ActionRecommend = "recommend"
	ActionAsk       = "ask"
	ActionSlate     = "slate"
)

var clarifyActions = []string{ActionRecommend, ActionAsk, ActionSlate}

const (
	// clarifyMinCandidates is the fewest candidates worth narrowing.
	clarifyMinCandidates = 6
	// policyFloor is every eligible action's minimum probability.
	policyFloor = 0.05
	// minAskGain is the least a question must be expected to narrow, in bits,
	// before asking or a slate is eligible. Splitting off one of eight titles
	// is worth about 0.14 bits and an even split 0.75, so 0.25 asks only when
	// an answer would rule out a real share of the candidates.
	minAskGain = 0.25
	// slateMessage introduces a diverse slate.
	slateMessage = "These go in different directions. Tell me which is closest and I will find more like it."
)

// clarifyFeatureNames are the policy's inputs. Every value is a number, as
// the policy_features check in migration 0017 requires.
var clarifyFeatureNames = []string{
	"bias", "log_candidates", "top_gain", "second_gain", "top_similarity", "similarity_gap",
	"constrained_facets", "log_query_words", "turn_index", "known_preferences", "asked_last_turn",
}

//go:embed clarify_policy.json
var clarifyPolicyJSON []byte

// clarifyPolicy holds one weight per action and feature. A missing weight
// is zero.
type clarifyPolicy struct {
	Version string                        `json:"version"`
	Weights map[string]map[string]float64 `json:"weights"`
}

var defaultClarifyPolicy = func() clarifyPolicy {
	var p clarifyPolicy
	if err := json.Unmarshal(clarifyPolicyJSON, &p); err != nil {
		panic("clarify_policy.json: " + err.Error())
	}
	return p
}()

// probabilities is the softmax over eligible actions, mixed with the floor
// so each eligible action keeps at least policyFloor. Ineligible actions get
// zero.
func (p clarifyPolicy) probabilities(features map[string]float64, eligible map[string]bool) map[string]float64 {
	logits := map[string]float64{}
	peak := math.Inf(-1)
	for _, action := range clarifyActions {
		if !eligible[action] {
			continue
		}
		z := 0.0
		for name, w := range p.Weights[action] {
			z += w * features[name]
		}
		logits[action] = z
		peak = max(peak, z)
	}
	total := 0.0
	for action, z := range logits {
		logits[action] = math.Exp(z - peak)
		total += logits[action]
	}
	probs := make(map[string]float64, len(clarifyActions))
	share := 1 - float64(len(logits))*policyFloor
	for _, action := range clarifyActions {
		if e, ok := logits[action]; ok {
			probs[action] = policyFloor + share*e/total
		} else {
			probs[action] = 0
		}
	}
	return probs
}

// draw picks an action with the given probabilities from a draw seeded by
// seed, and returns its probability.
func draw(probs map[string]float64, seed string) (string, float64) {
	h := fnv.New64a()
	h.Write([]byte(seed))
	sum := h.Sum64()
	u := rand.New(rand.NewPCG(sum, sum^0x9e3779b97f4a7c15)).Float64()
	acc := 0.0
	for _, action := range clarifyActions {
		acc += probs[action]
		if probs[action] > 0 && u < acc {
			return action, probs[action]
		}
	}
	return ActionRecommend, probs[ActionRecommend]
}

// PolicyDecision is one run's clarify decision, recorded in the audit log.
type PolicyDecision struct {
	Version    string
	Mode       ClarifyMode
	Action     string
	Propensity float64
	Features   map[string]float64
	// Executed is true when the run acted on Action instead of recommending.
	Executed bool
	question facetGain
	slate    []*groundedTitle
}

// slateFor picks the best-ranked candidate for each option of the top
// facet, without repeats.
func slateFor(candidates []*groundedTitle, gain facetGain) []*groundedTitle {
	facet := slices.IndexFunc(clarifyFacets, func(f clarifyFacet) bool { return f.name == gain.facet })
	if facet < 0 {
		return nil
	}
	var picks []*groundedTitle
	for _, opt := range gain.options {
		for _, t := range candidates {
			if slices.Contains(clarifyFacets[facet].values(t.movie), opt.Value) && !slices.Contains(picks, t) {
				picks = append(picks, t)
				break
			}
		}
	}
	return picks
}

// askedLastTurn reports whether the assistant's previous turn was a short
// question, so the policy never asks twice in a row.
func askedLastTurn(turns []Turn) bool {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == assistantTurns {
			text := strings.TrimSpace(turns[i].Content)
			return strings.HasSuffix(text, "?") && len([]rune(text)) <= maxUngroundedReply
		}
	}
	return false
}

// noteConstrained records which facets a search pinned with filters, so the
// policy does not ask about them. The caller holds mu.
func (s *runState) noteConstrained(f db.SearchFilters) {
	if s.constrained == nil {
		s.constrained = map[string]bool{}
	}
	s.constrained[facetMediaType] = s.constrained[facetMediaType] || f.MediaType != ""
	s.constrained[facetGenre] = s.constrained[facetGenre] || len(f.Genres) > 0
	s.constrained[facetEra] = s.constrained[facetEra] || f.MinYear > 0 || f.MaxYear > 0
	s.constrained[facetLanguage] = s.constrained[facetLanguage] || f.Language != ""
	s.constrained[facetRuntime] = s.constrained[facetRuntime] || f.MaxRuntime > 0
}

// decideClarify runs the policy once. It returns nil when the policy is off,
// already ran, or there are too few candidates to narrow.
func (s *runState) decideClarify(ctx context.Context) *PolicyDecision {
	s.mu.Lock()
	defer s.mu.Unlock()
	mode := s.agent.clarify
	if mode == ClarifyOff || mode == "" || s.out.Policy != nil {
		return nil
	}
	candidates := s.grounded.candidates()
	if len(candidates) < clarifyMinCandidates {
		return nil
	}

	// Must-prefer facets reach the filters, so they are pinned here too.
	skip := map[string]bool{}
	constrained := 0
	for facet, pinned := range s.constrained {
		if pinned {
			skip[facet] = true
			constrained++
		}
	}
	movies := make([]db.Movie, len(candidates))
	for i, t := range candidates {
		movies[i] = t.movie
	}
	gains := facetGains(movies, skip)

	// Every feature is logged, zeros included, so each audit row is a full
	// training example.
	features := make(map[string]float64, len(clarifyFeatureNames))
	for _, name := range clarifyFeatureNames {
		features[name] = 0
	}
	features["bias"] = 1
	features["log_candidates"] = math.Log1p(float64(len(candidates)))
	features["constrained_facets"] = float64(constrained)
	features["log_query_words"] = math.Log1p(float64(len(normalizedWords(s.latest))))
	features["turn_index"] = float64(min(s.turnIndex, 10)) / 10
	features["known_preferences"] = float64(min(len(effectiveFacets(s.prefs)), 10)) / 10
	if s.askedBefore {
		features["asked_last_turn"] = 1
	}
	if len(gains) > 0 {
		features["top_gain"] = gains[0].gain
	}
	if len(gains) > 1 {
		features["second_gain"] = gains[1].gain
	}
	if sim := candidates[0].similarity; sim != nil {
		features["top_similarity"] = *sim
		if last := candidates[clarifyMinCandidates-1].similarity; last != nil {
			features["similarity_gap"] = *sim - *last
		}
	}
	for name, v := range features {
		features[name] = round3(v)
	}

	policy := s.agent.policy
	d := &PolicyDecision{Version: policy.Version, Mode: mode, Features: features}
	eligible := map[string]bool{ActionRecommend: true}
	if len(gains) > 0 && gains[0].gain >= minAskGain {
		d.question = gains[0]
		eligible[ActionAsk] = !s.askedBefore
		d.slate = slateFor(candidates, gains[0])
		eligible[ActionSlate] = len(d.slate) >= 2
	}
	seed := s.runID
	if seed == "" {
		seed = s.latest
	}
	d.Action, d.Propensity = draw(policy.probabilities(features, eligible), seed)
	d.Propensity = round3(d.Propensity)
	d.Executed = mode == ClarifyOn && d.Action != ActionRecommend
	s.out.Policy = d

	trace.SpanFromContext(ctx).AddEvent("cinematch.clarify", trace.WithAttributes(
		attribute.String("cinematch.clarify.action", d.Action),
		attribute.String("cinematch.clarify.mode", string(mode)),
		attribute.Bool("cinematch.clarify.executed", d.Executed),
	))
	return d
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }

// finishClarify ends the run with the decision's question or slate.
func (s *runState) finishClarify(d *PolicyDecision) Outcome {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Action == ActionSlate {
		picks := make([]Pick, 0, len(d.slate))
		for _, t := range d.slate {
			picks = append(picks, Pick{Movie: t.movie, Reason: describeTitle(t.movie), Similarity: t.similarity, Source: t.source})
		}
		s.emit(Event{EventPicks, PicksData{Message: slateMessage, Picks: picks, Dropped: s.out.UngroundedDropped}})
		s.out.Status, s.out.Message, s.out.Picks = StatusPicks, slateMessage, picks
		return s.out
	}
	s.emit(Event{EventClarify, ClarifyData{Facet: d.question.facet, Question: d.question.question, Options: d.question.options}})
	s.emit(Event{EventMessage, MessageData{Text: d.question.question}})
	s.out.Status, s.out.Message = StatusAnswered, d.question.question
	return s.out
}
