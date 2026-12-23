package main

import (
	"bytes"
	"cmp"
	"fmt"
	"html"
	"math"
	"slices"
	"strings"
)

// Heatmap colors use a shared linear scale in percentage points.
func color(t float64) string {
	a, b, c := [3]int{133, 218, 196}, [3]int{251, 241, 207}, [3]int{246, 156, 120}
	if t > .5 {
		a, b = b, c
		t -= .5
	}
	for i := range a {
		a[i] += int(math.Round(2 * t * float64(b[i]-a[i])))
	}
	return fmt.Sprintf("#%02x%02x%02x", a[0], a[1], a[2])
}

func heatmap(gapsByCache map[string][]float64) []byte {
	scores := make(map[string][]float64, len(gapsByCache))
	const tolerance = 0.05 // Percentage points, applied before rounding.
	const left, width, top, height = 136, 84, 47, 42
	names := make([]string, 0, len(gapsByCache))
	hi := 0.0
	for name, values := range gapsByCache {
		sum := 0.0
		for _, gap := range values {
			sum += gap
			hi = max(hi, gap)
		}
		scores[name] = append(slices.Clone(values), sum/float64(len(values)))
		names = append(names, name)
	}
	hi = max(10, math.Ceil(hi/10)*10)
	bottom := top + height*len(names)
	var svg bytes.Buffer
	write := func(format string, args ...any) { fmt.Fprintf(&svg, format+"\n", args...) }
	write(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 900 %d" role="img" aria-labelledby="title">`, bottom+50)
	write(`<title id="title">Mean gap to optimal in percentage points. Lower is better.</title>`)
	write(`<rect width="100%%" height="100%%" fill="white"/>`)
	write(`<g font-family="Arial, sans-serif" font-size="17" fill="#172f3a">`)
	write(`<text x="12" y="30" font-weight="bold">Cache</text>`)
	// Resolve ties by name so identical inputs always produce identical SVGs.
	rank := func(j int) func(a, b string) int {
		return func(a, b string) int {
			return cmp.Or(cmp.Compare(scores[a][j], scores[b][j]), strings.Compare(a, b))
		}
	}
	slices.SortFunc(names, rank(len(traces)))
	for i, n := range names {
		write(`<text x="12" y="%d">%s</text>`, top+i*height+27, html.EscapeString(n))
	}
	for j, label := range append(slices.Clone(traces), "Mean") {
		x := left + j*width
		write(`<text x="%d" y="30" text-anchor="middle" font-weight="bold">%s</text>`, x+width/2, label)
		order := slices.Clone(names)
		slices.SortFunc(order, rank(j))
		for i, n := range names {
			y := top + i*height
			v := scores[n][j]
			weight := "normal"
			if v == scores[order[0]][j] || (n == order[1] && v-scores[order[0]][j] <= tolerance+1e-12) {
				weight = "bold"
			}
			write(`<rect x="%d" y="%d" width="%d" height="%d" rx="4" fill="%s"/>`, x+1, y+1, width-2, height-2, color(v/hi))
			write(`<text x="%d" y="%d" text-anchor="middle" font-weight="%s">%.2f</text>`, x+width/2, y+27, weight, v)
		}
	}
	write(`<path d="M %d 10 V %d" stroke="#355869" stroke-width="2"/>`, left+len(traces)*width, bottom)
	write(`<defs><linearGradient id="scale"><stop stop-color="%s"/><stop offset=".5" stop-color="%s"/><stop offset="1" stop-color="%s"/></linearGradient></defs>`, color(0), color(.5), color(1))
	write(`<text x="12" y="%d" font-size="15">Gap to optimal (percentage points)</text>`, bottom+31)
	write(`<text x="264" y="%d" font-size="15">0</text><rect x="282" y="%d" width="172" height="12" rx="3" fill="url(#scale)"/><text x="462" y="%d" font-size="15">%.0f</text>`, bottom+31, bottom+20, bottom+31, hi)
	write(`<text x="890" y="%d" text-anchor="end" font-size="15">Lower is better</text></g></svg>`, bottom+31)
	return svg.Bytes()
}
