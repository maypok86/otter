package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/maypok86/otter/v2/benchmarks/simulator/internal/report/simulation"
)

func TestGapByCapacity(t *testing.T) {
	dir := t.TempDir()
	const data = "Sample,optimal,a,b\n10,80,74,72\n100,90,88,84\n"
	if err := os.WriteFile(filepath.Join(dir, "sample.csv"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	table, err := readTrace(dir, "Sample")
	if err != nil {
		t.Fatal(err)
	}
	got, err := gaps(table)
	if err != nil || len(got) != 2 || got["a"] != 4 || got["b"] != 7 {
		t.Fatalf("gaps = %v, err = %v", got, err)
	}
	if _, err := gaps(table[1:]); err == nil {
		t.Fatal("missing optimal")
	}
	table[1][0] = simulation.NewResult("a", 10, 81)
	if _, err := gaps(table); err == nil {
		t.Fatal("accepted a result above optimal")
	}
}

func TestHeatmap(t *testing.T) {
	scores := map[string][]float64{"a": {}, "b": {}, "c": {}}
	for range traces {
		scores["a"] = append(scores["a"], 1.0)
		scores["b"] = append(scores["b"], 1.05)
		scores["c"] = append(scores["c"], 1.06)
	}
	scores["a"][0] = 9
	svg := heatmap(scores)
	if !bytes.Equal(svg, heatmap(scores)) {
		t.Fatal("rendering changed the data")
	}
	// Cache a's mean is 2.00. Caches b and c both win the mean column.
	for _, want := range []string{`font-weight="normal">2.00</text>`, `font-weight="bold">1.06</text>`, `font-weight="bold">1.05</text>`} {
		if !strings.Contains(string(svg), want) {
			t.Errorf("missing %s", want)
		}
	}
	// The best and a close second are highlighted in all columns, including
	// a tie right at the tolerance boundary. Larger gaps have normal weight.
	if got := bytes.Count(svg, []byte(`font-weight="bold">1.05</text>`)); got != 9 {
		t.Errorf("expected nine bold values, got %d", got)
	}
	if got := bytes.Count(svg, []byte(`font-weight="bold">1.06</text>`)); got != 2 {
		t.Errorf("expected two bold values, got %d", got)
	}
}
