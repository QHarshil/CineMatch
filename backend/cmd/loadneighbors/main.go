// Command loadneighbors loads the EASE top-20 neighbour lists the research
// export writes (research/cinematch_research/export/item_neighbors.py) into
// item_neighbors, replacing the stored model in one transaction.
//
// Usage, from backend/ with SUPABASE_URL and SUPABASE_SECRET_KEY in the
// repo-root .env:
//
//	go run ./cmd/loadneighbors -file ../research/data/serving/item-neighbors-ucm.json
//	go run ./cmd/loadneighbors -file <file> -dry-run
//
// The file is checked before anything is sent; the database checks it again.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"regexp"
	"time"

	"github.com/joho/godotenv"

	"github.com/harshilc/cinematch-backend/db"
)

// The limits migration 0018 enforces.
const (
	maxNeighborRows   = 50000
	maxPerTitle       = 20
	maxModelVersion   = 60
	maxAbsoluteWeight = 1000
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// neighborFile is the export's JSON document.
type neighborFile struct {
	ModelVersion  string        `json:"model_version"`
	Source        string        `json:"source"`
	Lambda        float64       `json:"lambda"`
	TrainedBefore string        `json:"trained_before"`
	Titles        int           `json:"titles"`
	Neighbors     []neighborRow `json:"neighbors"`
}

// neighborRow is one exported weight. Weight is a pointer so a missing or
// null weight is an error; a plain float64 would decode it as 0.
type neighborRow struct {
	MovieID    string   `json:"movie_id"`
	NeighborID string   `json:"neighbor_id"`
	Weight     *float64 `json:"weight"`
}

type neighborStore interface {
	ReplaceItemNeighbors(ctx context.Context, modelVersion string, rows []db.ItemNeighbor) (int, error)
}

func main() {
	if err := godotenv.Load("../.env"); err != nil {
		slog.Info("no ../.env found, reading environment variables directly")
	}
	connect := func() (neighborStore, error) {
		url, key := os.Getenv("SUPABASE_URL"), os.Getenv("SUPABASE_SECRET_KEY")
		if url == "" || key == "" {
			return nil, errors.New("SUPABASE_URL and SUPABASE_SECRET_KEY must be set")
		}
		return db.NewSupabaseClient(url, key), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, connect); err != nil {
		fmt.Fprintln(os.Stderr, "loadneighbors:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer, connect func() (neighborStore, error)) error {
	fs := flag.NewFlagSet("loadneighbors", flag.ContinueOnError)
	path := fs.String("file", "", "neighbour JSON from the research export")
	dryRun := fs.Bool("dry-run", false, "check the file and load nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		return errors.New("-file is required")
	}
	f, err := os.Open(*path)
	if err != nil {
		return err
	}
	defer f.Close()
	file, err := readNeighborFile(f)
	if err != nil {
		return fmt.Errorf("%s: %w", *path, err)
	}
	rows := make([]db.ItemNeighbor, len(file.Neighbors))
	for i, row := range file.Neighbors {
		rows[i] = db.ItemNeighbor{MovieID: row.MovieID, NeighborID: row.NeighborID, Weight: *row.Weight}
	}
	titles := titlesWithNeighbors(rows)
	fmt.Fprintf(out, "%s: %d neighbours over %d titles (%s, lambda %g, trained before %s)\n",
		file.ModelVersion, len(rows), titles, file.Source, file.Lambda, file.TrainedBefore)
	if *dryRun {
		return nil
	}
	store, err := connect()
	if err != nil {
		return err
	}
	loaded, err := store.ReplaceItemNeighbors(ctx, file.ModelVersion, rows)
	if err != nil {
		return err
	}
	if loaded != len(rows) {
		return fmt.Errorf("stored %d rows, sent %d", loaded, len(rows))
	}
	fmt.Fprintf(out, "loaded %d rows as %s\n", loaded, file.ModelVersion)
	return nil
}

// readNeighborFile decodes and checks an export. Unknown fields and missing
// weights are errors, so a renamed field fails here and not as zero weights.
func readNeighborFile(r io.Reader) (neighborFile, error) {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	var file neighborFile
	if err := decoder.Decode(&file); err != nil {
		return neighborFile{}, fmt.Errorf("decoding: %w", err)
	}
	if decoder.More() {
		return neighborFile{}, errors.New("trailing data after the document")
	}
	if n := len(file.ModelVersion); n == 0 || n > maxModelVersion {
		return neighborFile{}, fmt.Errorf("model_version must be 1 to %d characters", maxModelVersion)
	}
	if n := len(file.Neighbors); n == 0 || n > maxNeighborRows {
		return neighborFile{}, fmt.Errorf("%d neighbour rows, want 1 to %d", n, maxNeighborRows)
	}
	type pair struct{ movie, neighbor string }
	seen := make(map[pair]bool, len(file.Neighbors))
	perTitle := map[string]int{}
	for i, row := range file.Neighbors {
		switch {
		case !uuidPattern.MatchString(row.MovieID) || !uuidPattern.MatchString(row.NeighborID):
			return neighborFile{}, fmt.Errorf("row %d: ids must be lowercase UUIDs", i)
		case row.Weight == nil:
			return neighborFile{}, fmt.Errorf("row %d: weight is missing", i)
		case row.MovieID == row.NeighborID:
			return neighborFile{}, fmt.Errorf("row %d: a title cannot be its own neighbour", i)
		case math.Abs(*row.Weight) > maxAbsoluteWeight:
			return neighborFile{}, fmt.Errorf("row %d: weight %v is outside ±%d", i, *row.Weight, maxAbsoluteWeight)
		case seen[pair{row.MovieID, row.NeighborID}]:
			return neighborFile{}, fmt.Errorf("row %d: repeats a neighbour pair", i)
		}
		seen[pair{row.MovieID, row.NeighborID}] = true
		perTitle[row.MovieID]++
		if perTitle[row.MovieID] > maxPerTitle {
			return neighborFile{}, fmt.Errorf("title %s has more than %d neighbours", row.MovieID, maxPerTitle)
		}
	}
	return file, nil
}

func titlesWithNeighbors(rows []db.ItemNeighbor) int {
	titles := map[string]bool{}
	for _, row := range rows {
		titles[row.MovieID] = true
	}
	return len(titles)
}
