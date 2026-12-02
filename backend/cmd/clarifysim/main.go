// Command clarifysim replays MovieLens episodes through the assistant's
// clarify policy, to log decisions for offline training and to score a
// policy against simulated people.
//
// Episodes come from the research package's export: one test-window user
// each, with a held-out liked title as the target and the pool a
// collaborative model ranked for them before the cutoff. The pool order
// stands in for the search order a vague request would get. The planning
// code (features, information gain, eligibility, the slate) and the policy
// draw are the ones production runs, imported from package assistant.
//
// Usage:
//
//	go run ./cmd/clarifysim -episodes episodes.jsonl -policy uniform -out log.jsonl
//	go run ./cmd/clarifysim -episodes episodes.jsonl -policy assistant/clarify_policy.json
//
// The summary on stderr gives each policy's simulated value, computed from
// every action's outcome, for each lambda.
package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/harshilc/cinematch-backend/assistant"
)

func main() {
	if err := run(os.Args[1:], os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "clarifysim:", err)
		os.Exit(1)
	}
}

func run(args []string, summary io.Writer) error {
	fs := flag.NewFlagSet("clarifysim", flag.ContinueOnError)
	episodesPath := fs.String("episodes", "", "episodes JSON lines from the research export")
	policyName := fs.String("policy", "uniform", `"uniform", "embedded", or a weights file`)
	outPath := fs.String("out", "", "write one decision per line here")
	lambdas := fs.String("lambda", "0.05,0.1,0.2", "comma-separated costs of one extra turn")
	cfg := defaultConfig
	fs.IntVar(&cfg.Shown, "shown", cfg.Shown, "titles the first round of tools returns")
	fs.IntVar(&cfg.Picks, "picks", cfg.Picks, "titles a recommendation shows")
	fs.Float64Var(&cfg.NoPreference, "no-preference", cfg.NoPreference, "chance the person answers either is fine")
	fs.Float64Var(&cfg.WrongAnswer, "wrong-answer", cfg.WrongAnswer, "chance the person picks a value the target does not have")
	fs.StringVar(&cfg.Salt, "salt", "", "varies every draw between runs")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *episodesPath == "" {
		return errors.New("-episodes is required")
	}
	if cfg.Shown < 1 || cfg.Picks < 1 || !isChance(cfg.NoPreference) || !isChance(cfg.WrongAnswer) {
		return errors.New("-shown and -picks must be positive, and -no-preference and -wrong-answer in [0, 1]")
	}
	costs, err := parseLambdas(*lambdas)
	if err != nil {
		return err
	}
	policy, err := loadPolicy(*policyName)
	if err != nil {
		return err
	}

	f, err := os.Open(*episodesPath)
	if err != nil {
		return err
	}
	defer f.Close()
	episodes, err := readEpisodes(f)
	if err != nil {
		return err
	}

	var records []record
	for _, ep := range episodes {
		if rec, ok := simulate(ep, policy, cfg); ok {
			records = append(records, rec)
		}
	}
	if *outPath != "" {
		if err := writeRecords(*outPath, records); err != nil {
			return err
		}
	}
	writeSummary(summary, policy, len(episodes), records, costs)
	return nil
}

func isChance(p float64) bool { return p >= 0 && p <= 1 }

func parseLambdas(s string) ([]float64, error) {
	var costs []float64
	for _, part := range strings.Split(s, ",") {
		v, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil || v < 0 || v > 1 {
			return nil, fmt.Errorf("-lambda: %q is not a cost in [0, 1]", part)
		}
		costs = append(costs, v)
	}
	return costs, nil
}

func loadPolicy(name string) (assistant.ClarifyPolicy, error) {
	switch name {
	case "uniform":
		return assistant.ClarifyPolicy{Version: "uniform"}, nil
	case "embedded":
		return assistant.DefaultClarifyPolicy(), nil
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		return assistant.ClarifyPolicy{}, err
	}
	return assistant.ParseClarifyPolicy(raw)
}

func writeRecords(path string, records []record) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// policyValue is the policy's expected reward over the records, computed
// exactly from every eligible action's outcome.
func policyValue(records []record, lambda float64) float64 {
	if len(records) == 0 {
		return 0
	}
	total := 0.0
	for _, rec := range records {
		for action, p := range rec.Logging {
			total += p * rec.Oracle[action].reward(lambda)
		}
	}
	return total / float64(len(records))
}

func fixedValue(records []record, action string, lambda float64) float64 {
	if len(records) == 0 {
		return 0
	}
	total := 0.0
	for _, rec := range records {
		o, ok := rec.Oracle[action]
		if !ok {
			o = rec.Oracle[assistant.ActionRecommend]
		}
		total += o.reward(lambda)
	}
	return total / float64(len(records))
}

func writeSummary(w io.Writer, policy assistant.ClarifyPolicy, episodes int, records []record, costs []float64) {
	counts := map[string]int{}
	eligible := map[string]int{}
	inPool := 0
	for _, rec := range records {
		counts[rec.Action]++
		for _, a := range rec.Eligible {
			eligible[a]++
		}
		if rec.TargetInPool {
			inPool++
		}
	}
	fmt.Fprintf(w, "policy %s: %d episodes, %d decided, target in pool for %d\n", policy.Version, episodes, len(records), inPool)
	for _, a := range []string{assistant.ActionRecommend, assistant.ActionAsk, assistant.ActionSlate} {
		fmt.Fprintf(w, "  %-9s eligible %6d  drawn %6d\n", a, eligible[a], counts[a])
	}
	fmt.Fprintf(w, "  %-7s %10s %10s %10s %10s\n", "lambda", "policy", "recommend", "ask", "slate")
	for _, lambda := range costs {
		fmt.Fprintf(w, "  %-7.2f %10.4f %10.4f %10.4f %10.4f\n", lambda, policyValue(records, lambda),
			fixedValue(records, assistant.ActionRecommend, lambda),
			fixedValue(records, assistant.ActionAsk, lambda),
			fixedValue(records, assistant.ActionSlate, lambda))
	}
	fmt.Fprintln(w, "  ask and slate take that action whenever it is eligible and recommend otherwise")
}
