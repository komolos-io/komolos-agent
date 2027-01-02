package tui

import (
	"math"
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// The loader is the Komolos mark: a cloud, three drops and the ground, drawn
// from the logo's own measures (docs/brand/komolos-mark.svg, 240 by 240). Its
// weather says what the work is doing, and is never there for show.
type weather int

const (
	calm     weather = iota // the mark as it is: nothing runs
	drizzle                 // reading, checking, waiting for an answer
	downpour                // data is being copied, by a measured share
	storm                   // something failed, or is being put back
)

// The brand's colours. The cloud is white on dark, as in the reversed mark.
var (
	cCloud  = lipgloss.AdaptiveColor{Light: "#0A7A43", Dark: "#F2F7FA"}
	cDrop   = lipgloss.AdaptiveColor{Light: "#22A861", Dark: "#3CCF7E"}
	cGround = lipgloss.AdaptiveColor{Light: "#0A7A43", Dark: "#C9D4DD"}
	cStorm  = lipgloss.AdaptiveColor{Light: "#4B5A66", Dark: "#7D8B98"}
	cBolt   = lipgloss.AdaptiveColor{Light: "#8A5000", Dark: "#F7BE5C"}
)

// The mark's box: the part of the 240 square that is drawn.
const (
	markX, markY = 40.0, 24.0
	markW, markH = 168.0, 186.0
	skyY         = 130.0 // where drops leave the cloud
	groundY      = 196.0
)

func inCircle(x, y, cx, cy, r float64) bool { return math.Hypot(x-cx, y-cy) <= r }

func inRound(x, y, x0, y0, x1, y1, r float64) bool {
	if x < x0 || x > x1 || y < y0 || y > y1 {
		return false
	}
	cx, cy := min(max(x, x0+r), x1-r), min(max(y, y0+r), y1-r)
	return math.Hypot(x-cx, y-cy) <= r
}

func inCloud(x, y float64) bool {
	return inCircle(x, y, 132, 72, 48) || inCircle(x, y, 84, 88, 36) || inRound(x, y, 48, 72, 202, 128, 20)
}

func inGround(x, y float64) bool { return inRound(x, y, 40, groundY, 208, 210, 7) }

// bolt is the lightning, as a line of corners from the cloud to the ground.
var bolt = [][2]float64{{136, 118}, {108, 160}, {124, 160}, {110, 196}, {148, 148}, {130, 148}, {146, 118}}

func inBolt(x, y float64) bool {
	in := false
	for i, j := 0, len(bolt)-1; i < len(bolt); j, i = i, i+1 {
		a, b := bolt[i], bolt[j]
		if (a[1] > y) != (b[1] > y) && x < (b[0]-a[0])*(y-a[1])/(b[1]-a[1])+a[0] {
			in = !in
		}
	}
	return in
}

// quadrants are the block characters by which quarters are filled: upper left
// 1, upper right 2, lower left 4, lower right 8.
var quadrants = []rune(" ▘▝▀▖▌▞▛▗▚▐▜▄▙▟█")

// drop is one raindrop's path: its column, how long a fall takes, and where
// in the fall it starts.
type drop struct {
	x    float64
	n    int
	from int
}

// The three drops of the mark, then the ones a downpour adds.
var drops = []drop{{84, 22, 0}, {124, 22, 9}, {164, 22, 16}, {64, 15, 4}, {104, 13, 8}, {144, 14, 1}, {184, 15, 11}}

const (
	stormCycle = 72 // frames from one lightning to the next: over 4 seconds
	splash     = 4  // frames a drop is seen on the ground
)

// flash is how bright the lightning is now, 0 to 1. Two strokes at most in
// four seconds, and never the whole screen: fast flashing can harm people.
func flash(frame int) float64 {
	switch p := phase(frame, stormCycle); {
	case p < 4:
		return 1
	case p < 7:
		return 0.25
	case p < 11:
		return 0.9
	case p < 18:
		return 0.9 * float64(18-p) / 8
	}
	return 0
}

// markArt draws the mark h lines tall in the given weather. It is
// h*2*markW/markH cells wide, as a cell is twice as tall as it is wide.
func (m *Model) markArt(h int, sky weather) []string { return drawMark(h, sky, m.frame, m.still) }

func markCells(h int) int { return int(math.Round(float64(h) * 2 * markW / markH)) }

func drawMark(h int, sky weather, frame int, still bool) []string {
	w := markCells(h)
	dx, dy := markW/float64(w*2), markH/float64(h*2) // one quarter of a cell
	// light is the lightning: the bolt shows while it is over 0.2; lit is how
	// far it brightens the cloud, never when still.
	light, lit := 0.0, 0.0
	if sky == storm {
		light, lit = flash(frame), 0.7*flash(frame)
		if still {
			light, lit = 1, 0
		}
	}
	falling := func(x, y float64) bool {
		if sky == calm || still {
			for _, d := range drops[:3] {
				if math.Abs(x-d.x) <= max(7, dx/2) && y >= 142 && y <= 176 {
					return sky != storm
				}
			}
			return false
		}
		n := 3
		if sky != drizzle {
			n = len(drops)
		}
		long := 30.0
		if h < 7 {
			long = dy * 1.4 // one or two quarters: a drop, not a stripe
		}
		for _, d := range drops[:n] {
			if sky == storm && light > 0 && math.Abs(d.x-128) < 24 {
				continue // the bolt is there
			}
			t := float64(phase(frame+d.from, d.n)) / float64(d.n-splash)
			if t > 1 || math.Abs(x-d.x) > max(5, dx/2) {
				continue
			}
			head := skyY + t*t*(groundY-skyY-4)*0.35 + t*(groundY-skyY-4)*0.65 + 4
			if y <= head && y >= head-long && y > skyY-dy/2 {
				return true
			}
		}
		return false
	}
	// wet is how lit the ground is at x by drops that have just landed.
	wet := func(x float64) float64 {
		if sky == calm || still {
			return 0
		}
		n, out := 3, 0.0
		if sky != drizzle {
			n = len(drops)
		}
		for _, d := range drops[:n] {
			if age := phase(frame+d.from, d.n) - (d.n - splash); age >= 0 {
				reach := 10 + 7*float64(age)
				out = max(out, near(x-d.x, reach)*(1-float64(age)/splash))
			}
		}
		return out
	}

	out := make([]string, h)
	for row := range out {
		var b strings.Builder
		for col := 0; col < w; col++ {
			var cloud, rain, ground, strike int
			for q := 0; q < 4; q++ {
				x := markX + (float64(col*2+q%2)+0.5)*dx
				y := markY + (float64(row*2+q/2)+0.5)*dy
				bit := 1 << q
				switch {
				case light > 0.2 && inBolt(x, y) && y > 126:
					strike |= bit
				case inCloud(x, y):
					cloud |= bit
				case inGround(x, y) || y+dy/2 >= groundY && y-dy/2 <= 210 && row == h-1 && q/2 == 1 && x > 44 && x < 204:
					ground |= bit
				case y > skyY-dy && falling(x, y):
					rain |= bit
				}
			}
			x := markX + (float64(col)+0.5)*2*dx
			y := markY + (float64(row)+0.5)*2*dy
			bits, c := cloud, lipgloss.Color("")
			switch {
			case strike != 0:
				bits, c = strike|cloud, blend(cStorm, cBolt, 0.3+0.7*light)
			case ground != 0 && cloud == 0:
				// A drop that reaches the ground lights it, never breaks it.
				bits, c = ground, blend(cGround, cDrop, max(wet(x), float64(min(rain, 1))*0.6))
			case rain != 0 && cloud == 0:
				bits, c = rain, blend(cDrop, cDrop, 0)
			case sky == storm:
				c = blend(cStorm, cBright, lit)
			default:
				// A little darker towards its foot, as if lit from above.
				c = blend(cCloud, cLine, 0.28*max(0, (y-60)/70))
			}
			if bits == 0 {
				b.WriteByte(' ')
				continue
			}
			b.WriteString(lipgloss.NewStyle().Foreground(c).Render(string(quadrants[bits])))
		}
		out[row] = b.String()
	}
	return out
}

// rainCell is the mark in one cell, for lists and narrow windows: a drop
// falling.
var rainCell = []string{"⠈", "⠘", "⠰", "⢠", "⢀", "⣀", "⠁", "⠃", "⠆", "⡄", "⡀", "⣀"}

func (m *Model) rain1() string {
	if m.still {
		return lipgloss.NewStyle().Foreground(cDrop).Render("•")
	}
	return lipgloss.NewStyle().Foreground(cDrop).Bold(true).Render(rainCell[phase(m.frame, len(rainCell))])
}

// cloudMark is the cloud of the mark in four cells: the top line of the mark
// drawn two lines tall.
var cloudMark = lipgloss.NewStyle().Foreground(cCloud).Bold(true).Render("▄██▄")

// stormFrames is how long a storm lasts after a failure: two strokes, then
// the cloud stays dark and still.
const stormFrames = 2 * stormCycle

// beside sets words to the right of art, gap cells apart, line by line.
func beside(art, words []string, gap int) []string {
	w := 0
	for _, a := range art {
		w = max(w, lipgloss.Width(a))
	}
	n := max(len(art), len(words))
	out := make([]string, n)
	for i := range out {
		a, t := "", ""
		if i < len(art) {
			a = art[i]
		}
		if i < len(words) {
			t = words[i]
		}
		out[i] = a + strings.Repeat(" ", w-lipgloss.Width(a)+gap) + t
	}
	return out
}
