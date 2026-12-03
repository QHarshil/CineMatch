package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/harshilc/cinematch-backend/db"
)

type fakeStore struct {
	version string
	rows    []db.ItemNeighbor
	stored  int
	err     error
}

func (f *fakeStore) ReplaceItemNeighbors(_ context.Context, version string, rows []db.ItemNeighbor) (int, error) {
	f.version, f.rows = version, rows
	if f.err != nil {
		return 0, f.err
	}
	if f.stored != 0 {
		return f.stored, nil
	}
	return len(rows), nil
}

func neighborJSON(version string, rows ...string) string {
	return fmt.Sprintf(`{"model_version":%q,"source":"synthetic","lambda":2,"trained_before":"2023-01-01","titles":3,"neighbors":[%s]}`,
		version, strings.Join(rows, ","))
}

func row(movie, neighbor int, weight float64) string {
	return fmt.Sprintf(`{"movie_id":"00000000-0000-0000-0000-%012d","neighbor_id":"00000000-0000-0000-0000-%012d","weight":%v}`,
		movie, neighbor, weight)
}

func TestReadNeighborFileAcceptsTheExport(t *testing.T) {
	f, err := os.Open("testdata/neighbors.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	file, err := readNeighborFile(f)
	if err != nil {
		t.Fatal(err)
	}
	if file.ModelVersion != "ease-top20-test" || len(file.Neighbors) != 3 || *file.Neighbors[1].Weight != 0.25 {
		t.Fatalf("decoded %+v", file)
	}
}

func TestReadNeighborFileRejects(t *testing.T) {
	var tooMany []string
	for n := 2; n <= 22; n++ {
		tooMany = append(tooMany, row(1, n, 0.1))
	}
	cases := map[string]string{
		"unknown field":  strings.Replace(neighborJSON("v1", row(1, 2, 0.1)), `"titles"`, `"extra":1,"titles"`, 1),
		"trailing data":  neighborJSON("v1", row(1, 2, 0.1)) + `{}`,
		"empty version":  neighborJSON("", row(1, 2, 0.1)),
		"long version":   neighborJSON(strings.Repeat("v", maxModelVersion+1), row(1, 2, 0.1)),
		"no rows":        neighborJSON("v1"),
		"uppercase id":   neighborJSON("v1", strings.Replace(row(1, 2, 0.1), "-0000-0000-0000-", "-0000-0000-000A-", 1)),
		"short id":       neighborJSON("v1", `{"movie_id":"1","neighbor_id":"00000000-0000-0000-0000-000000000002","weight":0.1}`),
		"own neighbour":  neighborJSON("v1", row(1, 1, 0.1)),
		"huge weight":    neighborJSON("v1", row(1, 2, 1001)),
		"negative huge":  neighborJSON("v1", row(1, 2, -1001)),
		"repeated pair":  neighborJSON("v1", row(1, 2, 0.1), row(1, 2, 0.2)),
		"21 for a title": neighborJSON("v1", tooMany...),
		"not an object":  `[]`,
		"weight as text": neighborJSON("v1", `{"movie_id":"00000000-0000-0000-0000-000000000001","neighbor_id":"00000000-0000-0000-0000-000000000002","weight":"NaN"}`),
		"no weight":      neighborJSON("v1", `{"movie_id":"00000000-0000-0000-0000-000000000001","neighbor_id":"00000000-0000-0000-0000-000000000002"}`),
		"null weight":    neighborJSON("v1", `{"movie_id":"00000000-0000-0000-0000-000000000001","neighbor_id":"00000000-0000-0000-0000-000000000002","weight":null}`),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := readNeighborFile(strings.NewReader(doc)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	// Twenty neighbours and a negative weight inside the range are fine.
	if _, err := readNeighborFile(strings.NewReader(neighborJSON("v1", append(tooMany[:19], row(1, 30, -0.5))...))); err != nil {
		t.Fatalf("rejected 20 neighbours: %v", err)
	}
}

func TestRunLoadsTheFile(t *testing.T) {
	store := &fakeStore{}
	var out bytes.Buffer
	err := run(context.Background(), []string{"-file", "testdata/neighbors.json"}, &out,
		func() (neighborStore, error) { return store, nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []db.ItemNeighbor{
		{MovieID: "00000000-0000-0000-0000-000000000001", NeighborID: "00000000-0000-0000-0000-000000000002", Weight: 0.5},
		{MovieID: "00000000-0000-0000-0000-000000000001", NeighborID: "00000000-0000-0000-0000-000000000003", Weight: 0.25},
		{MovieID: "00000000-0000-0000-0000-000000000002", NeighborID: "00000000-0000-0000-0000-000000000001", Weight: 0.125},
	}
	if store.version != "ease-top20-test" || !slices.Equal(store.rows, want) {
		t.Fatalf("store got %q with %+v", store.version, store.rows)
	}
	if !strings.Contains(out.String(), "loaded 3 rows as ease-top20-test") {
		t.Fatalf("output %q", out.String())
	}
}

func TestRunDryRunNeverConnects(t *testing.T) {
	var out bytes.Buffer
	err := run(context.Background(), []string{"-file", "testdata/neighbors.json", "-dry-run"}, &out,
		func() (neighborStore, error) { t.Fatal("dry run connected"); return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "3 neighbours over 2 titles") {
		t.Fatalf("output %q", out.String())
	}
}

func TestRunReportsFailures(t *testing.T) {
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte(neighborJSON("v1")), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct {
		args    []string
		store   *fakeStore
		connErr error
	}{
		"no file flag":    {args: nil, store: &fakeStore{}},
		"missing file":    {args: []string{"-file", "testdata/absent.json"}, store: &fakeStore{}},
		"invalid file":    {args: []string{"-file", bad}, store: &fakeStore{}},
		"no credentials":  {args: []string{"-file", "testdata/neighbors.json"}, connErr: errors.New("unset")},
		"database error":  {args: []string{"-file", "testdata/neighbors.json"}, store: &fakeStore{err: errors.New("fk violation")}},
		"row count drift": {args: []string{"-file", "testdata/neighbors.json"}, store: &fakeStore{stored: 2}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			connect := func() (neighborStore, error) {
				if tc.connErr != nil {
					return nil, tc.connErr
				}
				return tc.store, nil
			}
			if err := run(context.Background(), tc.args, &bytes.Buffer{}, connect); err == nil {
				t.Fatal("no error")
			}
		})
	}
}
