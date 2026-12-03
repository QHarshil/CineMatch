package assistant

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/harshilc/cinematch-backend/db"
)

// Expected information gain of one clarifying question.
//
// The candidates are the titles tools returned, in rank order. Before any
// answer, the chance that candidate i is the one the person wants is
// proportional to 1/(10+i), a soft version of "the search order is probably
// right". Asking about a facet (films or series, genre, era, language,
// length) splits the candidates by their value. The person picks one option,
// or with probability noPreference says they do not mind, which leaves the
// distribution as it was. The gain is the entropy before the question minus
// the expected entropy after it, in bits.

const (
	// noPreference is the chance the person answers "either is fine".
	noPreference = 0.25
	// maxClarifyOptions bounds the chips in a question. Titles with none of
	// the shown values stay in play whatever the answer.
	maxClarifyOptions = 4
	// rankPriorOffset flattens the rank prior: at 10, the first title is only
	// 1.5 times as likely as the sixth.
	rankPriorOffset = 10
	// longRuntime is the runtime option above the longest vocabulary bound.
	longRuntime = "long"
)

// ClarifyOption is one answer chip.
type ClarifyOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
	// mass is the prior mass of the candidates with this value.
	mass float64
}

// facetGain is how much asking about one facet is expected to narrow the
// candidates.
type facetGain struct {
	facet    string
	question string
	gain     float64
	options  []ClarifyOption
}

// clarifyFacet maps a title to its values for one facet. An empty result
// means the value is unknown, and the title survives any answer.
type clarifyFacet struct {
	name     string
	question string
	values   func(m db.Movie) []string
	label    func(value string) string
}

// genreWordsOf maps a stored genre name to the vocabulary words it belongs
// to, for example "Sci-Fi & Fantasy" to science fiction and fantasy.
var genreWordsOf = func() map[string][]string {
	out := map[string][]string{}
	for _, word := range preferenceVocab[facetGenre] {
		entry := genreVocab[word]
		for _, name := range append(slices.Clone(entry.movie), entry.tv...) {
			if !slices.Contains(out[name], word) {
				out[name] = append(out[name], word)
			}
		}
	}
	return out
}()

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// eraOf is the era vocabulary value for a release year, or "" when unknown.
func eraOf(year int) string {
	switch {
	case year <= 0:
		return ""
	case year < 1970:
		return "pre1970"
	case year >= 2030:
		return ""
	}
	return strconv.Itoa(year/10*10) + "s"
}

// runtimeOf buckets a runtime by the vocabulary bounds.
func runtimeOf(minutes int) string {
	switch {
	case minutes <= 0:
		return ""
	case minutes <= 90:
		return "le90"
	case minutes <= 120:
		return "le120"
	case minutes <= 150:
		return "le150"
	}
	return longRuntime
}

// clarifyFacets are the questions the policy can ask, each a facet the
// person could also state as a preference.
var clarifyFacets = []clarifyFacet{
	{
		name: facetMediaType, question: "Films or series?",
		values: func(m db.Movie) []string { return nonEmpty(m.MediaType) },
		label: func(v string) string {
			if v == "tv" {
				return "Series"
			}
			return "Films"
		},
	},
	{
		name: facetGenre, question: "Which of these is closest to what you want?",
		values: func(m db.Movie) []string {
			var words []string
			for _, g := range m.Genres {
				for _, w := range genreWordsOf[g] {
					if !slices.Contains(words, w) {
						words = append(words, w)
					}
				}
			}
			return words
		},
		label: capitalize,
	},
	{
		name: facetEra, question: "Any period in mind?",
		values: func(m db.Movie) []string { return nonEmpty(eraOf(m.ReleaseYear)) },
		label: func(v string) string {
			if v == "pre1970" {
				return "Before 1970"
			}
			return v
		},
	},
	{
		name: facetLanguage, question: "Any language you prefer?",
		values: func(m db.Movie) []string {
			if _, known := languageWords[m.OriginalLanguage]; known {
				return []string{m.OriginalLanguage}
			}
			return nil
		},
		label: func(v string) string { return capitalize(languageWords[v][0]) },
	},
	{
		name: facetRuntime, question: "How long should it be?",
		values: func(m db.Movie) []string { return nonEmpty(runtimeOf(m.Runtime)) },
		label: func(v string) string {
			if v == longRuntime {
				return "Longer"
			}
			return "Up to " + strconv.Itoa(runtimeMinutes[v]) + " minutes"
		},
	},
}

func nonEmpty(v string) []string {
	if v == "" {
		return nil
	}
	return []string{v}
}

// rankPrior is the normalized 1/(10+rank) prior over n candidates.
func rankPrior(n int) []float64 {
	p := make([]float64, n)
	total := 0.0
	for i := range p {
		p[i] = 1 / float64(rankPriorOffset+i)
		total += p[i]
	}
	for i := range p {
		p[i] /= total
	}
	return p
}

// entropy in bits of weights that need not sum to 1.
func entropy(weights []float64) float64 {
	total := 0.0
	for _, w := range weights {
		total += w
	}
	if total <= 0 {
		return 0
	}
	h := 0.0
	for _, w := range weights {
		if w > 0 {
			q := w / total
			h -= q * math.Log2(q)
		}
	}
	return h
}

// informationGain is the expected entropy reduction from asking about facet
// over candidates with prior p. values[i] are candidate i's values; options
// are the values the question offers. A candidate with none of them stays in
// play whatever the answer.
func informationGain(p []float64, values [][]string, options []string, eps float64) float64 {
	before := entropy(p)
	answerMass := make([]float64, len(options))
	total := 0.0
	for o, opt := range options {
		for i := range p {
			if slices.Contains(values[i], opt) {
				answerMass[o] += p[i]
			}
		}
		total += answerMass[o]
	}
	if total <= 0 {
		return 0
	}
	after := eps * before
	for o, opt := range options {
		if answerMass[o] == 0 {
			continue
		}
		kept := make([]float64, len(p))
		for i := range p {
			if slices.Contains(values[i], opt) || !slices.ContainsFunc(values[i], func(v string) bool { return slices.Contains(options, v) }) {
				kept[i] = p[i]
			}
		}
		after += (1 - eps) * (answerMass[o] / total) * entropy(kept)
	}
	return max(before-after, 0)
}

// askableFacet is one facet the policy can ask about, with every
// candidate's values for it in rank order. A benchmark harness supplies
// these for titles that are not CineMatch rows.
type askableFacet struct {
	name     string
	question string
	label    func(value string) string
	values   [][]string
}

// facetGains scores the clarify facets not in skip over CineMatch titles,
// best first.
func facetGains(candidates []db.Movie, skip map[string]bool) []facetGain {
	facets := make([]askableFacet, len(clarifyFacets))
	for i, f := range clarifyFacets {
		values := make([][]string, len(candidates))
		for j, m := range candidates {
			values[j] = f.values(m)
		}
		facets[i] = askableFacet{name: f.name, question: f.question, label: f.label, values: values}
	}
	return gainsOver(facets, len(candidates), skip)
}

// gainsOver scores every facet not in skip over n candidates, best first. A
// facet whose candidates share one value, or whose values are unknown, is
// left out.
func gainsOver(facets []askableFacet, n int, skip map[string]bool) []facetGain {
	p := rankPrior(n)
	var gains []facetGain
	for _, f := range facets {
		if skip[f.name] {
			continue
		}
		values := f.values
		mass := map[string]float64{}
		for i, vs := range values {
			for _, v := range vs {
				mass[v] += p[i]
			}
		}
		options := make([]ClarifyOption, 0, len(mass))
		for v, w := range mass {
			options = append(options, ClarifyOption{Value: v, Label: f.label(v), mass: w})
		}
		sort.Slice(options, func(i, j int) bool {
			if options[i].mass != options[j].mass {
				return options[i].mass > options[j].mass
			}
			return options[i].Value < options[j].Value
		})
		options = options[:min(len(options), maxClarifyOptions)]
		if len(options) < 2 {
			continue
		}
		offered := make([]string, len(options))
		for i, o := range options {
			offered[i] = o.Value
		}
		gains = append(gains, facetGain{
			facet: f.name, question: f.question, options: options,
			gain: informationGain(p, values, offered, noPreference),
		})
	}
	sort.SliceStable(gains, func(i, j int) bool { return gains[i].gain > gains[j].gain })
	return gains
}
