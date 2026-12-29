// Command summary rebuilds the hit ratio graphs and the gap table from the same
// CSV files. Each trace counts once, regardless of its length or capacity grid.
package main

import (
	"encoding/csv"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/maypok86/otter/v2/benchmarks/simulator/internal/report/chart"
	"github.com/maypok86/otter/v2/benchmarks/simulator/internal/report/simulation"
)

var traces = []string{"Zipf", "S3", "DS1", "P8", "Glimpse", "OLTP", "Scarab", "Mixed"}

// readTrace returns one series per cache. The first header cell names the trace,
// and the first column holds the capacity shared by all series in that row.
func readTrace(dir, trace string) ([][]simulation.Result, error) {
	f, err := os.Open(filepath.Join(dir, strings.ToLower(trace)+".csv"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	if len(rows) < 2 || rows[0][0] != trace || len(rows[0]) < 3 {
		return nil, fmt.Errorf("missing series or incorrect trace name")
	}
	names := rows[0][1:]
	table := make([][]simulation.Result, len(names))
	last := 0
	for _, row := range rows[1:] {
		capacity, err := strconv.Atoi(row[0])
		if err != nil || capacity <= last {
			return nil, fmt.Errorf("invalid or unordered capacity %q", row[0])
		}
		last = capacity
		for i, name := range names {
			v, err := strconv.ParseFloat(row[i+1], 64)
			if err != nil || !(v >= 0 && v <= 100) {
				return nil, fmt.Errorf("invalid hit ratio for %s at %d", name, capacity)
			}
			table[i] = append(table[i], simulation.NewResult(name, capacity, v))
		}
	}
	return table, nil
}

func gaps(table [][]simulation.Result) (map[string]float64, error) {
	var optimal []simulation.Result
	result := make(map[string]float64)
	for _, series := range table {
		name := series[0].Name()
		if _, ok := result[name]; ok || name == "" {
			return nil, fmt.Errorf("empty or duplicate series %q", name)
		}
		result[name] = 0
		if name == "optimal" {
			optimal = series
		}
	}
	if optimal == nil {
		return nil, fmt.Errorf("missing optimal")
	}
	for _, series := range table {
		name := series[0].Name()
		sum := 0.0
		for i, r := range series {
			delta := optimal[i].Ratio() - r.Ratio()
			if delta < -1e-9 {
				return nil, fmt.Errorf("%s exceeds optimal at %d", name, r.Capacity())
			}
			sum += max(delta, 0)
		}
		result[name] = sum / float64(len(series))
	}
	delete(result, "optimal")
	return result, nil
}

func build(dataDir, dir string) error {
	scores := map[string][]float64{}
	var charts []*chart.Chart
	for i, t := range traces {
		table, err := readTrace(dataDir, t)
		if err != nil {
			return fmt.Errorf("%s: %w", t, err)
		}
		col, err := gaps(table)
		if err != nil {
			return fmt.Errorf("%s: %w", t, err)
		}
		if i > 0 && len(col) != len(scores) {
			return fmt.Errorf("inconsistent caches for %s", t)
		}
		for name, gap := range col {
			if len(scores[name]) != i {
				return fmt.Errorf("unexpected cache %s for %s", name, t)
			}
			scores[name] = append(scores[name], gap)
		}
		charts = append(charts, chart.NewChart(t, table))
	}
	// Check all files before replacing any of the published charts.
	for _, c := range charts {
		if err := c.Draw(dir); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dir, "gap.svg"), heatmap(scores), 0o644)
}

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: summary <data directory> <chart directory>")
	}
	if err := build(os.Args[1], os.Args[2]); err != nil {
		log.Fatal(err)
	}
}
