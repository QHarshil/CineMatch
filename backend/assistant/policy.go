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

// ClarifyPolicy holds one weight per action and feature. A missing weight
// is zero, so a policy with no weights picks uniformly among eligible
// actions.
type ClarifyPolicy struct {
	Version string                        `json:"version"`
	Weights map[string]map[string]float64 `json:"weights"`
}

// maxPolicyVersion bounds the version stored in assistant_runs.
const maxPolicyVersion = 40

// ParseClarifyPolicy reads a weights file and rejects unknown actions or
// features, which would otherwise be ignored without notice.
func ParseClarifyPolicy(raw []byte) (ClarifyPolicy, error) {
	var p ClarifyPolicy
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("clarify policy: %w", err)
	}
	if p.Version == "" || len(p.Version) > maxPolicyVersion {
		return p, fmt.Errorf("clarify policy version must be 1 to %d characters, got %q", maxPolicyVersion, p.Version)
	}
	for action, weights := range p.Weights {
		if !slices.Contains(clarifyActions, action) {
			return p, fmt.Errorf("clarify policy: unknown action %q", action)
		}
		for name := range weights {
			if !slices.Contains(clarifyFeatureNames, name) {
				return p, fmt.Errorf("clarify policy: %s weights unknown feature %q", action, name)
			}
		}
	}
	return p, nil
}

var defaultClarifyPolicy = func() ClarifyPolicy {
	p, err := ParseClarifyPolicy(clarifyPolicyJSON)
	if err != nil {
		panic("clarify_policy.json: " + err.Error())
	}
	return p
}()

// DefaultClarifyPolicy is the embedded policy production runs.
func DefaultClarifyPolicy() ClarifyPolicy { return defaultClarifyPolicy }

// Probabilities is the softmax over eligible actions, mixed with the floor
// so each eligible action keeps at least policyFloor. Ineligible actions get
// zero.
func (p ClarifyPolicy) Probabilities(features map[string]float64, eligible map[string]bool) map[string]float64 {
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

// Decide draws an action for plan, seeded by seed, and returns it with its
// probability.
func (p ClarifyPolicy) Decide(plan ClarifyPlan, seed string) (string, float64) {
	return draw(p.Probabilities(plan.Features, plan.Eligible), seed)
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

// ClarifyInput is what the policy sees after the first round of tools. The
// clarifysim simulator builds the same input from MovieLens episodes.
type ClarifyInput struct {
	// Candidates are the titles tools returned, in rank order.
	Candidates []db.Movie
	// Similarities are the candidates' search similarities, nil where a
	// tool gave none. It may be shorter than Candidates.
	Similarities []*float64
	// Pinned are facets a search filter fixed.
	Pinned           map[string]bool
	QueryWords       int
	TurnIndex        int
	KnownPreferences int
	AskedLastTurn    bool
}

// ClarifyPlan is one decision's inputs and options before the draw.
type ClarifyPlan struct {
	Features map[string]float64
	Eligible map[string]bool
	// Facet, Question and Options are the most informative question, set
	// when it is worth asking.
	Facet    string
	Question string
	Options  []ClarifyOption
	// Slate holds indexes into the input candidates, one per option.
	Slate []int
}

// PlanClarify computes the features and the eligible actions. It returns
// false when there are too few candidates to narrow.
func PlanClarify(in ClarifyInput) (ClarifyPlan, bool) {
	if len(in.Candidates) < clarifyMinCandidates {
		return ClarifyPlan{}, false
	}
	skip := pinnedFacets(in.Pinned)
	plan := planClarify(in, len(in.Candidates), len(skip), facetGains(in.Candidates, skip))
	if plan.Facet != "" {
		plan.Slate = slateFor(in.Candidates, plan.Facet, plan.Options)
		plan.Eligible[ActionSlate] = len(plan.Slate) >= 2
	}
	return plan, true
}

func pinnedFacets(pinned map[string]bool) map[string]bool {
	skip := map[string]bool{}
	for facet, on := range pinned {
		if on {
			skip[facet] = true
		}
	}
	return skip
}

// planClarify computes the features over n candidates and whether
// recommending or asking is eligible. A slate needs CineMatch titles, so
// PlanClarify adds it.
func planClarify(in ClarifyInput, n, constrained int, gains []facetGain) ClarifyPlan {
	// Every feature is logged, zeros included, so each audit row is a full
	// training example.
	features := make(map[string]float64, len(clarifyFeatureNames))
	for _, name := range clarifyFeatureNames {
		features[name] = 0
	}
	features["bias"] = 1
	features["log_candidates"] = math.Log1p(float64(n))
	features["constrained_facets"] = float64(constrained)
	features["log_query_words"] = math.Log1p(float64(in.QueryWords))
	features["turn_index"] = float64(min(in.TurnIndex, 10)) / 10
	features["known_preferences"] = float64(min(in.KnownPreferences, 10)) / 10
	if in.AskedLastTurn {
		features["asked_last_turn"] = 1
	}
	if len(gains) > 0 {
		features["top_gain"] = gains[0].gain
	}
	if len(gains) > 1 {
		features["second_gain"] = gains[1].gain
	}
	if top := similarityAt(in.Similarities, 0); top != nil {
		features["top_similarity"] = *top
		if last := similarityAt(in.Similarities, clarifyMinCandidates-1); last != nil {
			features["similarity_gap"] = *top - *last
		}
	}
	for name, v := range features {
		features[name] = round3(v)
	}

	plan := ClarifyPlan{Features: features, Eligible: map[string]bool{ActionRecommend: true}}
	if len(gains) > 0 && gains[0].gain >= minAskGain {
		best := gains[0]
		plan.Facet, plan.Question, plan.Options = best.facet, best.question, best.options
		plan.Eligible[ActionAsk] = !in.AskedLastTurn
	}
	return plan
}

func similarityAt(sims []*float64, i int) *float64 {
	if i < len(sims) {
		return sims[i]
	}
	return nil
}

// ClarifyFacetNames lists the facets the policy can ask about.
func ClarifyFacetNames() []string {
	names := make([]string, len(clarifyFacets))
	for i, f := range clarifyFacets {
		names[i] = f.name
	}
	return names
}

// FacetValues returns a title's values for a clarify facet, or nil when the
// value is unknown or the facet is not one the policy asks about.
func FacetValues(facet string, m db.Movie) []string {
	i := slices.IndexFunc(clarifyFacets, func(f clarifyFacet) bool { return f.name == facet })
	if i < 0 {
		return nil
	}
	return clarifyFacets[i].values(m)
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
	plan     ClarifyPlan
	slate    []*groundedTitle
}

// slateFor picks the best-ranked candidate for each option, without
// repeats, and returns their indexes.
func slateFor(candidates []db.Movie, facet string, options []ClarifyOption) []int {
	var picks []int
	for _, opt := range options {
		for i, m := range candidates {
			if slices.Contains(FacetValues(facet, m), opt.Value) && !slices.Contains(picks, i) {
				picks = append(picks, i)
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
// policy does not ask about them. Must-prefer facets reach the filters, so
// they are pinned too. The caller holds mu.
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

// clarify runs the policy once and, when it acts, ends the run with the
// question or slate. Both happen under one lock, so no other ending can come
// between the decision and its answer; a run that already ended is left
// alone. It reports whether the run ended here.
func (s *runState) clarify(ctx context.Context) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finishedLocked() {
		return false
	}
	d := s.decideClarifyLocked(ctx)
	if d == nil || !d.Executed {
		return false
	}
	s.finishClarifyLocked(d)
	return true
}

// decideClarifyLocked runs the policy. It returns nil when the policy is off,
// already ran, or there are too few candidates to narrow. The caller holds mu.
func (s *runState) decideClarifyLocked(ctx context.Context) *PolicyDecision {
	mode := s.agent.clarify
	if mode == ClarifyOff || mode == "" || s.out.Policy != nil {
		return nil
	}
	candidates := s.grounded.candidates()
	in := ClarifyInput{
		Pinned:           s.constrained,
		QueryWords:       len(normalizedWords(s.latest)),
		TurnIndex:        s.turnIndex,
		KnownPreferences: len(effectiveFacets(s.prefs)),
		AskedLastTurn:    s.askedBefore,
	}
	for _, t := range candidates {
		in.Candidates = append(in.Candidates, t.movie)
		in.Similarities = append(in.Similarities, t.similarity)
	}
	plan, ok := PlanClarify(in)
	if !ok {
		return nil
	}

	seed := s.runID
	if seed == "" {
		seed = s.latest
	}
	policy := s.agent.policy
	d := &PolicyDecision{Version: policy.Version, Mode: mode, Features: plan.Features, plan: plan}
	d.Action, d.Propensity = policy.Decide(plan, seed)
	d.Propensity = round3(d.Propensity)
	d.Executed = mode == ClarifyOn && d.Action != ActionRecommend
	for _, i := range plan.Slate {
		d.slate = append(d.slate, candidates[i])
	}
	s.out.Policy = d

	trace.SpanFromContext(ctx).AddEvent("cinematch.clarify", trace.WithAttributes(
		attribute.String("cinematch.clarify.action", d.Action),
		attribute.String("cinematch.clarify.mode", string(mode)),
		attribute.Bool("cinematch.clarify.executed", d.Executed),
	))
	return d
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }

// finishClarifyLocked ends the run with the decision's question or slate. The
// caller holds mu.
func (s *runState) finishClarifyLocked(d *PolicyDecision) {
	if d.Action == ActionSlate {
		picks := make([]Pick, 0, len(d.slate))
		for _, t := range d.slate {
			picks = append(picks, Pick{Movie: t.movie, Reason: describeTitle(t.movie), Similarity: t.similarity, Source: t.source})
		}
		s.emit(Event{EventPicks, PicksData{Message: slateMessage, Picks: picks, Dropped: s.out.UngroundedDropped}})
		s.out.Status, s.out.Message, s.out.Picks = StatusPicks, slateMessage, picks
		return
	}
	s.emit(Event{EventClarify, ClarifyData{Facet: d.plan.Facet, Question: d.plan.Question, Options: d.plan.Options}})
	s.emit(Event{EventMessage, MessageData{Text: d.plan.Question}})
	s.out.Status, s.out.Message = StatusAnswered, d.plan.Question
}
