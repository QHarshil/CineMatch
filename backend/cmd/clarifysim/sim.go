package main

import (
	"hash/fnv"
	"math/rand/v2"
	"slices"

	"github.com/harshilc/cinematch-backend/assistant"
	"github.com/harshilc/cinematch-backend/db"
)

// simConfig holds the simulated person's and assistant's settings.
type simConfig struct {
	// Shown is how many titles the first round of tools returns, the
	// search tool's maximum.
	Shown int
	// Picks is how many titles a recommendation shows.
	Picks int
	// NoPreference is the chance the person answers "either is fine". It is
	// set apart from the 0.25 the information gain assumes, so the policy
	// is not scored against its own model of the person.
	NoPreference float64
	// WrongAnswer is the chance the person picks an offered value the
	// target does not have, when one is offered. People often do not know
	// what they will like, and without this an answer could never hurt.
	WrongAnswer float64
	// Salt varies every draw, for repeated runs over the same episodes.
	Salt string
}

var defaultConfig = simConfig{Shown: 10, Picks: 6, NoPreference: 0.15, WrongAnswer: 0.2}

// outcome is what one action achieves in one episode.
type outcome struct {
	Hit   int `json:"hit"`
	Asked int `json:"asked"`
}

// reward is hit@Picks minus lambda for each extra turn the person spent.
func (o outcome) reward(lambda float64) float64 {
	return float64(o.Hit) - lambda*float64(o.Asked)
}

// record is one logged decision. Outcome is the logged action's result,
// the only one a real log would have. Oracle holds every eligible action's
// outcome, which only a simulator can know; estimators must not read it,
// and it is there to check them.
type record struct {
	Episode      string             `json:"episode"`
	Policy       string             `json:"policy"`
	Revealed     []string           `json:"revealed"`
	Facet        string             `json:"facet,omitempty"`
	Features     map[string]float64 `json:"features"`
	Eligible     []string           `json:"eligible"`
	Logging      map[string]float64 `json:"logging"`
	Action       string             `json:"action"`
	Propensity   float64            `json:"propensity"`
	Outcome      outcome            `json:"outcome"`
	Oracle       map[string]outcome `json:"oracle"`
	TargetInPool bool               `json:"target_in_pool"`
}

func seeded(parts ...string) *rand.Rand {
	h := fnv.New64a()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	sum := h.Sum64()
	return rand.New(rand.NewPCG(sum, sum^0x632be59bd9b4e019))
}

// revealedFacet is one facet value the opening request states.
type revealedFacet struct{ facet, value string }

func matchesAll(m db.Movie, revealed []revealedFacet) bool {
	for _, r := range revealed {
		if !slices.Contains(assistant.FacetValues(r.facet, m), r.value) {
			return false
		}
	}
	return true
}

func containsID(titles []db.Movie, id string) bool {
	return slices.ContainsFunc(titles, func(m db.Movie) bool { return m.ID == id })
}

// person is the simulated person in one episode, drawn before any action
// so that every action faces the same person.
type person struct {
	// revealed are the facet values the opening request states.
	revealed   []revealedFacet
	queryWords int
	// saysEither means they answer any question with "either is fine".
	saysEither bool
	// answersWrong means they pick a value the target does not have.
	answersWrong bool
	// pick in [0, 1) chooses among the options they would pick.
	pick float64
}

// drawPerson states 0 to 2 of the target's known facet values.
func drawPerson(ep episode, cfg simConfig) person {
	rng := seeded(ep.ID, cfg.Salt, "person")
	target := ep.Target.movie()
	var known []string
	for _, facet := range assistant.ClarifyFacetNames() {
		if len(assistant.FacetValues(facet, target)) > 0 {
			known = append(known, facet)
		}
	}
	rng.Shuffle(len(known), func(i, j int) { known[i], known[j] = known[j], known[i] })
	var p person
	for _, facet := range known[:min(rng.IntN(3), len(known))] {
		values := assistant.FacetValues(facet, target)
		p.revealed = append(p.revealed, revealedFacet{facet, values[rng.IntN(len(values))]})
	}
	p.queryWords = 1 + rng.IntN(4) + 2*len(p.revealed)
	p.saysEither = rng.Float64() < cfg.NoPreference
	p.pick = rng.Float64()
	p.answersWrong = rng.Float64() < cfg.WrongAnswer
	return p
}

// simulate replays one episode with a drawn person. It returns false when
// the policy would not run.
func simulate(ep episode, policy assistant.ClarifyPolicy, cfg simConfig) (record, bool) {
	return replay(ep, drawPerson(ep, cfg), policy, cfg)
}

// replay plays one episode:
//
//  1. The opening request's facet values act as search filters and pin
//     those facets.
//  2. The first Shown pool titles that pass the filters are the candidates
//     the policy sees. Too few, and the policy does not run, as in
//     production.
//  3. Every eligible action is played out against the same person:
//     recommend shows the first Picks candidates; ask offers the planned
//     options, the person picks the target's value if it is offered (or
//     says either is fine), and the next search adds that filter over the
//     whole pool; slate shows one title per option, which is a hit when it
//     holds the target and otherwise works like a question whose answer
//     brings titles like the chosen one. Any extra turn counts as asked.
func replay(ep episode, who person, policy assistant.ClarifyPolicy, cfg simConfig) (record, bool) {
	target := ep.Target.movie()
	pool := make([]db.Movie, len(ep.Candidates))
	for i, t := range ep.Candidates {
		pool[i] = t.movie()
	}
	in := assistant.ClarifyInput{Pinned: map[string]bool{}, QueryWords: who.queryWords}
	for i, m := range pool {
		if len(in.Candidates) == cfg.Shown {
			break
		}
		if matchesAll(m, who.revealed) {
			in.Candidates = append(in.Candidates, m)
			in.Similarities = append(in.Similarities, ep.Candidates[i].Similarity)
		}
	}
	for _, r := range who.revealed {
		in.Pinned[r.facet] = true
	}
	plan, ok := assistant.PlanClarify(in)
	if !ok {
		return record{}, false
	}
	shown := in.Candidates

	// answer is the option value the person chooses among offered, or ""
	// when they say either is fine or nothing they would pick is offered.
	answer := func(offered []string) string {
		var fits, misfits []string
		for _, v := range offered {
			if slices.Contains(assistant.FacetValues(plan.Facet, target), v) {
				fits = append(fits, v)
			} else {
				misfits = append(misfits, v)
			}
		}
		choices := fits
		if who.answersWrong {
			choices = misfits
		}
		if who.saysEither || len(choices) == 0 {
			return ""
		}
		return choices[int(who.pick*float64(len(choices)))]
	}
	// followUp is the next turn's recommendation after an answer.
	followUp := func(value string, exclude []db.Movie) []db.Movie {
		var next []db.Movie
		source := shown
		if value != "" {
			source = pool
		}
		for _, m := range source {
			if len(next) == cfg.Picks {
				break
			}
			if containsID(exclude, m.ID) || !matchesAll(m, who.revealed) {
				continue
			}
			if value != "" && !slices.Contains(assistant.FacetValues(plan.Facet, m), value) {
				continue
			}
			next = append(next, m)
		}
		return next
	}
	hit := func(titles []db.Movie) int {
		if containsID(titles, target.ID) {
			return 1
		}
		return 0
	}

	oracle := map[string]outcome{assistant.ActionRecommend: {Hit: hit(shown[:min(cfg.Picks, len(shown))])}}
	if plan.Eligible[assistant.ActionAsk] {
		offered := make([]string, len(plan.Options))
		for i, o := range plan.Options {
			offered[i] = o.Value
		}
		oracle[assistant.ActionAsk] = outcome{Hit: hit(followUp(answer(offered), nil)), Asked: 1}
	}
	if plan.Eligible[assistant.ActionSlate] {
		var slate []db.Movie
		var offered []string
		for _, i := range plan.Slate {
			slate = append(slate, shown[i])
			for _, o := range plan.Options {
				if slices.Contains(assistant.FacetValues(plan.Facet, shown[i]), o.Value) && !slices.Contains(offered, o.Value) {
					offered = append(offered, o.Value)
				}
			}
		}
		if hit(slate) == 1 {
			oracle[assistant.ActionSlate] = outcome{Hit: 1}
		} else {
			oracle[assistant.ActionSlate] = outcome{Hit: hit(followUp(answer(offered), slate)), Asked: 1}
		}
	}

	rec := record{
		Episode: ep.ID, Policy: policy.Version, Revealed: []string{}, Facet: plan.Facet,
		Features: plan.Features, Oracle: oracle, Logging: map[string]float64{},
		TargetInPool: containsID(pool, target.ID),
	}
	for _, r := range who.revealed {
		rec.Revealed = append(rec.Revealed, r.facet)
	}
	probs := policy.Probabilities(plan.Features, plan.Eligible)
	for _, action := range []string{assistant.ActionRecommend, assistant.ActionAsk, assistant.ActionSlate} {
		if plan.Eligible[action] {
			rec.Eligible = append(rec.Eligible, action)
			rec.Logging[action] = probs[action]
		}
	}
	rec.Action, rec.Propensity = policy.Decide(plan, ep.ID+"\x00"+cfg.Salt+"\x00policy")
	rec.Outcome = oracle[rec.Action]
	return rec, true
}
