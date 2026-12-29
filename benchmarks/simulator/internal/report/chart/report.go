package chart

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	pngchart "github.com/maypok86/otter/v2/benchmarks/internal/chart"
	"github.com/maypok86/otter/v2/benchmarks/simulator/internal/report/simulation"
)

type Chart struct {
	name  string
	table [][]simulation.Result
}

func NewChart(name string, table [][]simulation.Result) *Chart {
	return &Chart{
		name:  name,
		table: table,
	}
}

func (c *Chart) Report() error {
	if c == nil {
		return nil
	}

	const dir = "results"
	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return fmt.Errorf("create directory: %w", err)
	}

	// Save the measurements so the summary never has to read rounded labels
	// or infer hit ratios from the positions of points in an SVG.
	var buf bytes.Buffer
	head := []string{c.name}
	for _, series := range c.table {
		head = append(head, series[0].Name())
	}
	rows := [][]string{head}
	for i, r := range c.table[0] {
		row := []string{strconv.Itoa(r.Capacity())}
		for _, series := range c.table {
			row = append(row, strconv.FormatFloat(series[i].Ratio(), 'f', -1, 64))
		}
		rows = append(rows, row)
	}
	if err := csv.NewWriter(&buf).WriteAll(rows); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, strings.ToLower(c.name)+".csv"), buf.Bytes(), 0o644); err != nil {
		return err
	}
	return c.Draw(dir)
}

// Draw renders the series from a live simulation or a saved measurement.
func (c *Chart) Draw(dir string) error {
	imagePath := filepath.Join(dir, strings.ToLower(c.name)+".svg")
	capacities := make([]string, 0, len(c.table[0]))
	for _, r := range c.table[0] {
		capacities = append(capacities, strconv.Itoa(r.Capacity()))
	}

	names := make([]string, 0, len(c.table))
	values := make([][]float64, 0, len(c.table))
	for _, results := range c.table {
		ratios := make([]float64, 0, len(results))
		for _, res := range results {
			ratios = append(ratios, res.Ratio())
		}
		names = append(names, results[0].Name())
		values = append(values, ratios)
	}

	return pngchart.SaveLine(imagePath, pngchart.Line{
		Title:  c.name,
		XName:  "capacity",
		YName:  "hit ratio",
		X:      capacities,
		Names:  names,
		Values: values,
		Format: func(v float64) string {
			return strconv.FormatFloat(v, 'f', -1, 64) + "%"
		},
	})
}
