package books

import (
	"html"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Run is one text run [x, top, width, height, text]; in content.xml coordinates or, once placed, the SVG's.
type Run struct {
	X, Top, W, H float64
	T            string
}

// Point is a glyph origin (x, baseline) of the page SVG.
type Point struct{ X, Y float64 }

// Sample is a page's glyphs and its runs.
type Sample struct {
	Points []Point
	Runs   []Run
}

// ContentPage is one page of content.xml.
type ContentPage struct {
	W, H float64
	Runs []Run
}

// Content is content.xml: pages by number, Order the numbers in file order (Python dict order).
type Content struct {
	Pages map[int]*ContentPage
	Order []int
}

// Max is the highest page number (0 when empty).
func (c Content) Max() int {
	m := 0
	for _, n := range c.Order {
		m = max(m, n)
	}
	return m
}

// First is the first page in file order (nil when empty).
func (c Content) First() *ContentPage {
	if len(c.Order) == 0 {
		return nil
	}
	return c.Pages[c.Order[0]]
}

// ---- Python semantics: rounding, whitespace, \w ----

// pyRound is round(x) (half to even).
func pyRound(x float64) int { return int(math.RoundToEven(x)) }

// pyRoundN is round(x, n): correctly rounded on the exact binary value, ties to even.
func pyRoundN(x float64, n int) float64 {
	f, _ := strconv.ParseFloat(strconv.FormatFloat(x, 'f', n, 64), 64)
	return f
}

func round1(x float64) float64 { return pyRoundN(x, 1) }

// pySpace is str.isspace for one character.
func pySpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

func pyWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_' }

// letters is len(re.sub(r"\s", "", t)).
func letters(t string) int {
	n := 0
	for _, r := range t {
		if !pySpace(r) {
			n++
		}
	}
	return n
}

func leadingSpace(t string) bool {
	r, size := utf8.DecodeRuneInString(t)
	return size > 0 && pySpace(r)
}

func pyStrip(s string) string { return strings.TrimFunc(s, pySpace) }

// ---- content.xml ----

var (
	rePage = regexp.MustCompile(`(?s)<page number="(\d+)"[^>]*?height="([\d.]+)" width="([\d.]+)">(.*?)</page>`)
	reText = regexp.MustCompile(`(?s)<text top="(-?[\d.]+)" left="(-?[\d.]+)" width="(-?[\d.]+)" height="(-?[\d.]+)"[^>]*>(.*?)</text>`)
	reTag  = regexp.MustCompile(`<[^>]+>`)
)

// ParseContent reads content.xml with regexes, not an XML parser: the file is often not well-formed.
func ParseContent(raw string) Content {
	c := Content{Pages: map[int]*ContentPage{}}
	for _, m := range rePage.FindAllStringSubmatch(raw, -1) {
		n, err1 := strconv.Atoi(m[1])
		h, err2 := strconv.ParseFloat(m[2], 64)
		w, err3 := strconv.ParseFloat(m[3], 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		runs := []Run{}
		for _, t := range reText.FindAllStringSubmatch(m[4], -1) {
			var v [4]float64
			ok := true
			for i := range 4 {
				f, err := strconv.ParseFloat(t[i+1], 64)
				v[i], ok = f, ok && err == nil
			}
			text := html.UnescapeString(reTag.ReplaceAllString(t[5], ""))
			if ok && pyStrip(text) != "" {
				runs = append(runs, Run{X: v[1], Top: v[0], W: v[2], H: v[3], T: text})
			}
		}
		if _, seen := c.Pages[n]; !seen {
			c.Order = append(c.Order, n)
		}
		c.Pages[n] = &ContentPage{W: w, H: h, Runs: runs}
	}
	return c
}

var reUse = regexp.MustCompile(`<use\s+xlink:href\s*=\s*"#[^"]+"\s+transform="matrix\(([^)]+)\)"`)

// GlyphPoints are the translates of unrotated, unmirrored glyph uses.
func GlyphPoints(svg string) []Point {
	out := []Point{}
	for _, m := range reUse.FindAllStringSubmatch(svg, -1) {
		parts := strings.Split(m[1], ",")
		if len(parts) != 6 {
			continue
		}
		var v [6]float64
		ok := true
		for i, p := range parts {
			f, err := strconv.ParseFloat(pyStrip(p), 64)
			v[i], ok = f, ok && err == nil
		}
		if ok && math.Abs(v[1]) < 1e-6 && math.Abs(v[2]) < 1e-6 && v[0] > 0 {
			out = append(out, Point{v[4], v[5]})
		}
	}
	return out
}

// ---- placement ----

const (
	MaxOffset = 150 // media box vs crop box: bleed and crop marks, never half a page
	Baseline  = 0.8 // the reader draws a run's text at top + 0.8 * height
)

// rows groups glyph x by rounded baseline, keys in first-seen order (Python dict order).
type rows struct {
	keys []float64
	xs   map[float64][]float64
}

func rowsOf(points []Point) rows {
	r := rows{xs: map[float64][]float64{}}
	for _, p := range points {
		k := round1(p.Y)
		if _, ok := r.xs[k]; !ok {
			r.keys = append(r.keys, k)
		}
		r.xs[k] = append(r.xs[k], p.X)
	}
	return r
}

type vote struct{ x, y int }

// counter is collections.Counter with insertion order.
type counter struct {
	keys []vote
	n    map[vote]int
}

func newCounter() *counter { return &counter{n: map[vote]int{}} }

func (c *counter) add(v vote) {
	if _, ok := c.n[v]; !ok {
		c.keys = append(c.keys, v)
	}
	c.n[v]++
}

// fit lists candidate offsets (ox, oy) for runs scaled by scale, strongest votes first.
func fit(pages []Sample, scale float64) [][2]float64 {
	votes, lead := newCounter(), newCounter()
	type cand struct {
		x, span float64
		y       int
	}
	for _, pg := range pages {
		var keys []int
		byY := map[int][]float64{}
		for _, p := range pg.Points {
			k := pyRound(p.Y)
			if _, ok := byY[k]; !ok {
				keys = append(keys, k)
			}
			byY[k] = append(byY[k], p.X)
		}
		byCount := map[int][]cand{}
		for _, y := range keys {
			xs := byY[y]
			lo, hi := xs[0], xs[0]
			for _, x := range xs {
				lo, hi = min(lo, x), max(hi, x)
			}
			byCount[len(xs)] = append(byCount[len(xs)], cand{lo, hi - lo, y})
		}
		for _, r := range pg.Runs {
			n := letters(r.T)
			if n < 6 {
				continue
			}
			l, t, w, h := r.X*scale, r.Top*scale, r.W*scale, r.H*scale
			// leading spaces: the box starts before the first letter, such runs only count when there are no others
			into := votes
			if leadingSpace(r.T) {
				into = lead
			}
			for _, c := range byCount[n] {
				if !(0.7*w-3 <= c.span && c.span <= w+3) {
					continue
				}
				dx, dy := pyRound(l-c.x), pyRound(t+h-float64(c.y))
				if abs(dx) <= MaxOffset && abs(dy) <= MaxOffset {
					into.add(vote{dx, dy})
				}
			}
		}
	}
	if len(votes.keys) == 0 {
		votes = lead
	}
	score := func(v vote) int {
		s := 0
		for i := -1; i <= 1; i++ {
			for j := -4; j <= 4; j++ {
				s += votes.n[vote{v.x + i, v.y + j}]
			}
		}
		return s
	}
	order := append([]vote{}, votes.keys...)
	scores := map[vote]int{}
	for _, v := range order {
		scores[v] = score(v)
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := order[i], order[j]
		if scores[a] != scores[b] {
			return scores[a] > scores[b]
		}
		return votes.n[a] > votes.n[b]
	})
	var out [][2]float64
	for _, v := range order {
		if len(out) >= 6 {
			break
		}
		if scores[v] < 3 {
			continue
		}
		near := false
		for _, o := range out {
			if math.Abs(float64(v.x)-o[0]) <= 2 && math.Abs(float64(v.y)-o[1]) <= 8 {
				near = true
				break
			}
		}
		if near {
			continue
		}
		// y: the votes within +-4 of the window (fonts with and without descenders); snapRuns finishes each run
		sum, cnt := 0, 0
		for _, u := range votes.keys {
			if u.x == v.x && abs(u.y-v.y) <= 4 {
				sum += u.y * votes.n[u]
				cnt += votes.n[u]
			}
		}
		out = append(out, [2]float64{float64(v.x), float64(pyRound(float64(sum) / float64(cnt)))})
	}
	return out
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// fitQuality counts runs (4+ letters) that, once snapped, lie on a glyph row with as many glyphs under them as
// they have letters. tol < 0: snapRuns' default.
func fitQuality(pages []Sample, placed [][]Run, tol float64) int {
	ok := 0
	for i := range min(len(pages), len(placed)) {
		points := pages[i].Points
		rs := rowsOf(points)
		for _, r := range snapRuns(points, placed[i], tol, true) {
			n := letters(r.T)
			if n < 4 {
				continue
			}
			xs := rs.xs[round1(r.Top+Baseline*r.H)]
			if len(xs) == 0 {
				continue
			}
			c := 0
			for _, g := range xs {
				if r.X-4 <= g && g <= r.X+r.W+2 {
					c++
				}
			}
			if abs(c-n) <= max(1, n/10) {
				ok++
			}
		}
	}
	return ok
}

func transform(runs []Run, scale, ox, oy float64) []Run {
	out := make([]Run, len(runs))
	for i, r := range runs {
		out[i] = Run{r.X*scale - ox, r.Top*scale - oy, r.W * scale, r.H * scale, r.T}
	}
	return out
}

// FitOffset finds (scale, ox, oy) with svg = content * scale - offset over several pages (docs/BOOKS.md, Text on
// the page). ok false when nothing fits.
func FitOffset(pages []Sample, scales ...float64) (scale, ox, oy float64, ok bool) {
	if len(scales) == 0 {
		scales = []float64{1.0}
	}
	eligible := 0
	for _, p := range pages {
		for _, r := range p.Runs {
			if letters(r.T) >= 4 {
				eligible++
			}
		}
	}
	var uniq []float64
	for _, s := range scales {
		if 0.5 < s && s < 2 {
			s = pyRoundN(s, 4)
			dup := false
			for _, u := range uniq {
				dup = dup || u == s
			}
			if !dup {
				uniq = append(uniq, s)
			}
		}
	}
	found := false
	bestQ := [2]int{0, 0}
	var best [3]float64
	placedAll := func(sc, x, y float64) [][]Run {
		out := make([][]Run, len(pages))
		for i, p := range pages {
			out[i] = transform(p.Runs, sc, x, y)
		}
		return out
	}
	for _, sc := range uniq {
		for _, c := range fit(pages, sc) {
			placed := placedAll(sc, c[0], c[1])
			// ties (a wrong scale still lands most runs on their rows): the one whose runs start at a glyph
			starts := 0
			for i, p := range pages {
				starts += startsAt(p.Points, placed[i], 0, 0)
			}
			q := [2]int{fitQuality(pages, placed, -1), starts}
			if q[0] > bestQ[0] || (q[0] == bestQ[0] && q[1] > bestQ[1]) {
				best, bestQ, found = [3]float64{sc, c[0], c[1]}, q, true
			}
		}
	}
	if !found || float64(bestQ[0]) < max(5, 0.2*float64(eligible)) {
		return 0, 0, 0, false
	}
	// y needs no more (snapRuns settles every run); x is the left of the first letter, the same for every run
	scale, ox0, oy := best[0], best[1], best[2]
	placed := placedAll(scale, ox0, oy)
	bestD, bestS := 0, -1
	for d := -12; d <= 12; d++ {
		s := 0
		for i, p := range pages {
			s += startsAt(p.Points, placed[i], float64(d), 0)
		}
		if s > bestS || (s == bestS && abs(d) < abs(bestD)) {
			bestD, bestS = d, s
		}
	}
	return scale, ox0 - float64(bestD), oy, true
}

// startsAt counts runs (without leading spaces) that, moved by (dx, dy) and snapped to their row, start at a glyph
// with no other glyph just before it: how well x fits.
func startsAt(points []Point, runs []Run, dx, dy float64) int {
	rs := rowsOf(points)
	var moved []Run
	for _, r := range runs {
		if !leadingSpace(r.T) && utf8.RuneCountInString(pyStrip(r.T)) > 1 {
			moved = append(moved, Run{r.X + dx, r.Top + dy, r.W, r.H, r.T})
		}
	}
	ok := 0
	for _, r := range snapRuns(points, moved, -1, false) {
		xs := rs.xs[round1(r.Top+Baseline*r.H)]
		at, before := false, false
		for _, g := range xs {
			at = at || math.Abs(g-r.X) <= 1.5
			before = before || (r.X-0.5*r.H <= g && g < r.X-1.5)
		}
		if at && !before {
			ok++
		}
	}
	return ok
}

// PlacePage moves runs (already moved by the book's offset) onto this page's glyphs: the page's own shift near the
// book's, then every run snapped to its row.
func PlacePage(points []Point, runs []Run) []Run {
	if len(points) == 0 || len(runs) == 0 {
		return runs
	}
	page := []Sample{{Points: points}}
	dy, bestQ := 0, -1
	for d := -14; d <= 14; d += 2 {
		q := fitQuality(page, [][]Run{transform(runs, 1, 0, -float64(d))}, -1)
		if q > bestQ || (q == bestQ && abs(d) < abs(dy)) {
			dy, bestQ = d, q
		}
	}
	dx, bestS := 0, -1
	for d := -14; d <= 14; d++ {
		s := startsAt(points, runs, float64(d), float64(dy))
		if s > bestS || (s == bestS && abs(d) < abs(dx)) {
			dx, bestS = d, s
		}
	}
	if startsAt(points, runs, float64(dx), float64(dy)) < 3 {
		dx = 0
	}
	moved := make([]Run, len(runs))
	for i, r := range runs {
		moved[i] = Run{round1(r.X + float64(dx)), round1(r.Top + float64(dy)), r.W, r.H, r.T}
	}
	return snapRuns(points, moved, -1, true)
}

// snapRuns puts each run on its glyph row: of the rows within tol (tol < 0: max(6, 0.75 height)) with a glyph
// where the run starts, the one with as many glyphs under it as it has letters, then the nearest. fixX: a run
// without leading spaces also starts at its first glyph. Runs without such a row stay.
func snapRuns(points []Point, runs []Run, tol float64, fixX bool) []Run {
	rs := rowsOf(points)
	out := make([]Run, 0, len(runs))
	for _, r := range runs {
		x, top, w, h, t := r.X, r.Top, r.W, r.H, r.T
		base := top + Baseline*h
		n := letters(t)
		limit := tol
		if tol < 0 {
			limit = max(6.0, 0.75*h)
		}
		found := false
		var bestMiss bool
		var bestD, bestY float64
		for _, y := range rs.keys {
			xs := rs.xs[y]
			d := math.Abs(y - base)
			if d > limit {
				continue
			}
			start := false
			for _, gx := range xs {
				if x-3 <= gx && gx <= x+h {
					start = true
					break
				}
			}
			if !start {
				continue
			}
			c := 0
			for _, g := range xs {
				if x-4 <= g && g <= x+w+2 {
					c++
				}
			}
			miss := abs(c-n) > max(1, n/10)
			if !found || (!miss && bestMiss) || (miss == bestMiss && d < bestD) {
				found, bestMiss, bestD, bestY = true, miss, d, y
			}
		}
		if !found {
			out = append(out, r)
			continue
		}
		if fixX && !leadingSpace(t) {
			gx, bd := x, math.Inf(1)
			for _, g := range rs.xs[bestY] {
				if dd := math.Abs(g - x); dd <= 0.6*h && dd < bd {
					gx, bd = g, dd
				}
			}
			x, w = gx, w+x-gx
		}
		out = append(out, Run{round1(x), round1(bestY - Baseline*h), round1(w), h, t})
	}
	return out
}

// PageText joins runs in file order (pdftohtml writes reading order): runs on one line with a space unless they
// touch, a word broken by a hyphen at the line end joined again, soft hyphens dropped.
func PageText(runs []Run) string {
	var lines []string
	var lastY, lastEnd float64
	hasLast := false
	for _, r := range runs {
		t := strings.ReplaceAll(r.T, "­", "")
		x, y, w, h := r.X, r.Top, r.W, r.H
		if hasLast && math.Abs(y-lastY) < max(2.0, h*0.5) && x >= lastEnd-2 {
			touching := x-lastEnd < max(1.0, 0.12*h)
			sep := " "
			if touching || strings.HasSuffix(lines[len(lines)-1], " ") || strings.HasPrefix(t, " ") {
				sep = ""
			}
			lines[len(lines)-1] += sep + t
		} else if len(lines) > 0 && brokenWord(lines[len(lines)-1]) && lowerStart(t) {
			prev := []rune(strings.TrimRightFunc(lines[len(lines)-1], pySpace))
			lines[len(lines)-1] = string(prev[:len(prev)-1]) + strings.TrimLeftFunc(t, pySpace)
		} else {
			lines = append(lines, t)
		}
		lastY, lastEnd, hasLast = y, x+w, true
	}
	for i, s := range lines {
		lines[i] = strings.TrimRightFunc(s, pySpace)
	}
	return strings.Join(lines, "\n")
}

// brokenWord is re.search(r"\w-$", line.rstrip()).
func brokenWord(line string) bool {
	r := []rune(strings.TrimRightFunc(line, pySpace))
	return len(r) >= 2 && r[len(r)-1] == '-' && pyWord(r[len(r)-2])
}

// lowerStart is re.match(r"\s*[a-zäöüß]", t).
func lowerStart(t string) bool {
	for _, r := range t {
		if pySpace(r) {
			continue
		}
		return (r >= 'a' && r <= 'z') || strings.ContainsRune("äöüß", r)
	}
	return false
}
