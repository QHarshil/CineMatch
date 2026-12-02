package assistant

import (
	"math"
	"testing"

	"github.com/harshilc/cinematch-backend/db"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// Hand-worked values: a binary facet that splits a uniform prior in half is
// worth one bit, a constant facet nothing, and "no preference" scales the
// gain by 1 - eps.
func TestInformationGainHandWorked(t *testing.T) {
	uniform := []float64{0.25, 0.25, 0.25, 0.25}
	split := [][]string{{"a"}, {"a"}, {"b"}, {"b"}}
	if got := informationGain(uniform, split, []string{"a", "b"}, 0); !near(got, 1) {
		t.Errorf("binary uniform facet = %v bits, want 1", got)
	}
	if got := informationGain(uniform, split, []string{"a", "b"}, 0.25); !near(got, 0.75) {
		t.Errorf("with no-preference 0.25 = %v bits, want 0.75", got)
	}
	constant := [][]string{{"a"}, {"a"}, {"a"}, {"a"}}
	if got := informationGain(uniform, constant, []string{"a"}, 0); !near(got, 0) {
		t.Errorf("constant facet = %v bits, want 0", got)
	}
	// The third title's value is unknown, so it survives either answer:
	// log2(3) bits before, 1 bit after.
	third := []float64{1.0 / 3, 1.0 / 3, 1.0 / 3}
	if got := informationGain(third, [][]string{{"a"}, {"b"}, nil}, []string{"a", "b"}, 0); !near(got, math.Log2(3)-1) {
		t.Errorf("unknown value = %v bits, want %v", got, math.Log2(3)-1)
	}
	// Four equal values: two bits.
	four := [][]string{{"a"}, {"b"}, {"c"}, {"d"}}
	if got := informationGain(uniform, four, []string{"a", "b", "c", "d"}, 0); !near(got, 2) {
		t.Errorf("four-way facet = %v bits, want 2", got)
	}
}

func TestRankPrior(t *testing.T) {
	p := rankPrior(8)
	total := 0.0
	for i, w := range p {
		total += w
		if i > 0 && w >= p[i-1] {
			t.Fatalf("prior not decreasing at %d: %v", i, p)
		}
	}
	if !near(total, 1) || !near(p[0]/p[5], 1.5) {
		t.Fatalf("prior sums to %v, first over sixth %v", total, p[0]/p[5])
	}
}

func TestFacetGainsSkipsPinnedAndUninformativeFacets(t *testing.T) {
	movies := []db.Movie{
		{MediaType: "movie", Genres: []string{"Horror"}, ReleaseYear: 1985, OriginalLanguage: "en", Runtime: 95},
		{MediaType: "tv", Genres: []string{"Comedy"}, ReleaseYear: 2015, OriginalLanguage: "en", Runtime: 30},
		{MediaType: "movie", Genres: []string{"Horror"}, ReleaseYear: 1987, OriginalLanguage: "en", Runtime: 100},
		{MediaType: "tv", Genres: []string{"Comedy"}, ReleaseYear: 2018, OriginalLanguage: "en", Runtime: 25},
		{MediaType: "movie", Genres: []string{"Drama"}, ReleaseYear: 2001, OriginalLanguage: "en", Runtime: 140},
		{MediaType: "tv", Genres: []string{"Drama"}, ReleaseYear: 2020, OriginalLanguage: "en", Runtime: 50},
	}
	gains := facetGains(movies, map[string]bool{facetGenre: true})
	seen := map[string]bool{}
	for i, g := range gains {
		seen[g.facet] = true
		if i > 0 && g.gain > gains[i-1].gain {
			t.Fatalf("gains not sorted: %+v", gains)
		}
		if len(g.options) < 2 || len(g.options) > maxClarifyOptions {
			t.Fatalf("%s has %d options", g.facet, len(g.options))
		}
	}
	if seen[facetGenre] {
		t.Error("a pinned facet was scored")
	}
	if seen[facetLanguage] {
		t.Error("a facet every candidate shares was scored")
	}
	if !seen[facetMediaType] || !seen[facetEra] {
		t.Errorf("facets scored: %v", seen)
	}
	for _, g := range gains {
		if g.facet == facetMediaType && (g.options[0].Label != "Films" || g.options[1].Label != "Series") {
			t.Errorf("media options %+v", g.options)
		}
	}
}
