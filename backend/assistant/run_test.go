package assistant

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/harshilc/cinematch-backend/db"
	"github.com/harshilc/cinematch-backend/llm"
)

func searchCall(id string) llm.ToolCall {
	return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: toolSearchCatalog, Arguments: `{"query":"korean revenge thriller"}`}}
}

// A remote engine can call tools concurrently. The run cap must hold anyway,
// so the check and the step it guards happen under one lock.
func TestRunCapHoldsUnderConcurrentToolCalls(t *testing.T) {
	a := newTestAgent(&scriptedModel{}, &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.9)}}, &stubTitles{})
	run := a.newRun(Request{UserID: "user-1"}, func(Event) {})

	const callers = 3 * maxToolCallsPerRun
	var wg sync.WaitGroup
	refused := make(chan string, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result := run.execute(context.Background(), searchCall(fmt.Sprintf("c%d", i)))
			if strings.Contains(result.content, toolCapMessage) {
				refused <- result.content
			}
		}()
	}
	wg.Wait()
	close(refused)

	if steps := len(run.outcome().Steps); steps != maxToolCallsPerRun {
		t.Fatalf("steps = %d, want the run cap %d", steps, maxToolCallsPerRun)
	}
	if got := len(refused); got != callers-maxToolCallsPerRun {
		t.Fatalf("refused = %d, want %d", got, callers-maxToolCallsPerRun)
	}
}

// After the run ends, a late tool call must not run, record a step, or reach
// the person's stream after the final answer.
func TestClosedRunRefusesLateCalls(t *testing.T) {
	catalog := &stubCatalog{hits: []db.SearchHit{hit(oldboy, 0.9)}}
	a := newTestAgent(&scriptedModel{}, catalog, &stubTitles{})
	events, emit := collect()
	run := a.newRun(Request{UserID: "user-1"}, emit)

	run.execute(context.Background(), searchCall("c1"))
	run.close()
	before := len(*events)

	result := run.execute(context.Background(), searchCall("c2"))
	done, problem := run.presentPicks(context.Background(), llm.ToolCall{ID: "c3", Function: llm.FunctionCall{
		Name: toolPresentPicks, Arguments: `{"message":"x","picks":[{"ref":"t1","reason":"y"}]}`,
	}}, true)
	run.emit(Event{EventMessage, MessageData{Text: "late"}})

	if !strings.Contains(result.content, "finished") || !strings.Contains(problem, "finished") || done {
		t.Fatalf("late calls not refused: tool %q, picks done=%v problem %q", result.content, done, problem)
	}
	if len(*events) != before {
		t.Fatalf("events after close: %v", eventTypes((*events)[before:]))
	}
	if steps := len(run.outcome().Steps); steps != 1 {
		t.Fatalf("steps = %d, want only the call made before close", steps)
	}
	if len(catalog.queries) != 1 {
		t.Fatalf("catalog searched %d times, want 1", len(catalog.queries))
	}
}
