package tui

import (
	"fmt"
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// Charts drawn in text: a one-line spark of eighth blocks, a braille graph
// of two points a cell and four levels a row, and a meter. They draw only
// numbers that were read; with none they draw nothing.

var sparks = []rune("▁▂▃▄▅▆▇█")

// spark is points as one line of w cells, scaled to ceil (or to the
// largest point when ceil is 0).
func spark(points []float64, w int, ceil float64) string {
	if len(points) == 0 || w <= 0 {
		return ""
	}
	ps := resample(points, w)
	top := scaleTop(ps, ceil)
	var b strings.Builder
	for _, p := range ps {
		if math.IsNaN(p) {
			b.WriteRune(' ')
			continue
		}
		i := 0
		if top > 0 {
			i = int(math.Round(p / top * float64(len(sparks)-1)))
		}
		b.WriteRune(sparks[min(max(i, 0), len(sparks)-1)])
	}
	return sAccent.Render(b.String())
}

// resample fits points into n columns: the newest n when there are more.
// When there are fewer they keep to the right, newest last, and the
// columns before them are NaN: not read yet, never stretched into a line
// that was not measured.
func resample(points []float64, n int) []float64 {
	if len(points) >= n {
		return points[len(points)-n:]
	}
	out := make([]float64, n)
	gap := n - len(points)
	for i := range out {
		if i < gap {
			out[i] = math.NaN()
		} else {
			out[i] = points[i-gap]
		}
	}
	return out
}

func scaleTop(ps []float64, ceil float64) float64 {
	if ceil > 0 {
		return ceil
	}
	top := 0.0
	for _, p := range ps {
		if !math.IsNaN(p) {
			top = max(top, p)
		}
	}
	return top * 1.1
}

// Braille dots from the bottom of a cell up: left column, right column.
var (
	dotL = [4]rune{0x40, 0x04, 0x02, 0x01}
	dotR = [4]rune{0x80, 0x20, 0x10, 0x08}
)

// graph is points as a filled braille graph w cells wide and h rows high.
// Higher rows are drawn brighter, as the level rises.
func graph(points []float64, w, h int, ceil float64) []string {
	if len(points) == 0 || w <= 0 || h <= 0 {
		return nil
	}
	ps := resample(points, 2*w)
	top := scaleTop(ps, ceil)
	levels := make([]int, len(ps))
	unread := 0 // cells on the left with no reading yet
	for c := 0; c < w && math.IsNaN(ps[2*c]) && math.IsNaN(ps[2*c+1]); c++ {
		unread++
	}
	for i, p := range ps {
		if math.IsNaN(p) {
			continue
		}
		if top > 0 {
			levels[i] = int(math.Round(p / top * float64(4*h)))
		}
		if p > 0 && levels[i] == 0 {
			levels[i] = 1 // something, however small, shows
		}
	}
	out := make([]string, h)
	for r := 0; r < h; r++ {
		base := (h - 1 - r) * 4
		var b strings.Builder
		for c := unread; c < w; c++ {
			cell := rune(0x2800)
			for y := 0; y < 4; y++ {
				if levels[2*c] > base+y {
					cell |= dotL[y]
				}
				if levels[2*c+1] > base+y {
					cell |= dotR[y]
				}
			}
			b.WriteRune(cell)
		}
		st := sAccent
		if r == 0 && h > 1 {
			st = lipgloss.NewStyle().Foreground(cBright)
		}
		gap := strings.Repeat(" ", unread)
		if r == h-1 {
			gap = sLine.Render(strings.Repeat("⣀", unread))
		}
		out[r] = gap + st.Render(b.String())
	}
	return out
}

// meter is a share, 0 to 1, as a bar w cells wide, coloured by how full.
func meter(t float64, w int) string {
	if w <= 0 {
		return ""
	}
	t = min(max(t, 0), 1)
	n := int(math.Round(t * float64(w)))
	st := sGreen
	switch {
	case t >= 0.9:
		st = sRed
	case t >= 0.75:
		st = sAmber
	}
	return st.Render(strings.Repeat("█", n)) + sLine.Render(strings.Repeat("░", w-n))
}

// goodMeter is a share where more is better, such as cache hits: green
// when high, amber, then red as it falls.
func goodMeter(t float64, w int) string {
	if w <= 0 {
		return ""
	}
	t = min(max(t, 0), 1)
	n := int(math.Round(t * float64(w)))
	st := sGreen
	switch {
	case t < 0.8:
		st = sRed
	case t < 0.9:
		st = sAmber
	}
	return st.Render(strings.Repeat("█", n)) + sLine.Render(strings.Repeat("░", w-n))
}

// amount is a number with a unit, short: 1.2k/s, 48, 31%, 2.4 GiB.
func amount(v float64, unit string) string {
	switch unit {
	case "%":
		if v < 10 {
			return fmt.Sprintf("%.1f%%", v)
		}
		return fmt.Sprintf("%.0f%%", v)
	case "bytes":
		return bytesShort(v)
	case "cores":
		if v < 1 {
			return fmt.Sprintf("%.0fm", v*1000)
		}
		return fmt.Sprintf("%.2f", v)
	}
	return count(v) + unit
}

func count(v float64) string {
	switch a := math.Abs(v); {
	case a >= 1e9:
		return fmt.Sprintf("%.1fG", v/1e9)
	case a >= 1e6:
		return fmt.Sprintf("%.1fM", v/1e6)
	case a >= 1e4:
		return fmt.Sprintf("%.0fk", v/1e3)
	case a >= 1e3:
		return fmt.Sprintf("%.1fk", v/1e3)
	case a >= 100 || a == math.Trunc(a):
		return fmt.Sprintf("%.0f", v)
	}
	return fmt.Sprintf("%.1f", v)
}

func bytesShort(v float64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	switch {
	case i == 0:
		return fmt.Sprintf("%.0f B", v)
	case v >= 100:
		return fmt.Sprintf("%.0f %s", v, units[i])
	case v >= 10:
		return fmt.Sprintf("%.1f %s", v, units[i])
	}
	return fmt.Sprintf("%.2f %s", v, units[i])
}
