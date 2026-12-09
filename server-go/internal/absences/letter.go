package absences

// The Entschuldigung PDF (German, A4), port of letter.py. The positions follow the reportlab layout of the
// Python version (checked against its content stream). Signed afterwards with ID Austria, so the end of the
// page stays empty.

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/go-pdf/fpdf"
)

const (
	pageW  = 595.2756
	pageH  = 841.8898
	margin = 56.0
)

// pdfCompress is off in tests, to read the content stream.
var pdfCompress = true

type style struct {
	bold          bool
	size, leading float64
	gray          int // text color 0..255 (0 black)
	right         bool
}

var (
	stBase  = style{size: 10.5, leading: 14.7}
	stBold  = style{bold: true, size: 10.5, leading: 14.7}
	stRight = style{size: 10.5, leading: 14.7, right: true}
	stTitle = style{bold: true, size: 16, leading: 22.4}
	stTH    = style{bold: true, size: 9.5, leading: 13.3}
	stSmall = style{size: 9, leading: 12.6, gray: 0x44}
)

type para struct {
	text string
	st   style
}

type pdfDoc struct {
	f  *fpdf.Fpdf
	tr func(string) string
}

func (d *pdfDoc) font(st style) {
	s := ""
	if st.bold {
		s = "B"
	}
	d.f.SetFont("Helvetica", s, st.size)
	d.f.SetTextColor(st.gray, st.gray, st.gray)
}

// lines wraps a paragraph like reportlab: newlines break, whitespace runs collapse, words wrap greedily.
func (d *pdfDoc) lines(p para, width float64) []string {
	d.font(p.st)
	space := d.f.GetStringWidth(" ")
	var out []string
	for _, seg := range strings.Split(p.text, "\n") {
		words := strings.Fields(seg)
		if len(words) == 0 {
			out = append(out, "")
			continue
		}
		cur, w := words[0], d.f.GetStringWidth(d.tr(words[0]))
		for _, word := range words[1:] {
			ww := d.f.GetStringWidth(d.tr(word))
			if w+space+ww > width {
				out = append(out, cur)
				cur, w = word, ww
			} else {
				cur += " " + word
				w += space + ww
			}
		}
		out = append(out, cur)
	}
	return out
}

func (d *pdfDoc) height(ps []para, width float64) float64 {
	h := 0.0
	for _, p := range ps {
		h += float64(len(d.lines(p, width))) * p.st.leading
	}
	return h
}

// draw writes paragraphs from top (distance from the page top) at x within width; returns the new top.
func (d *pdfDoc) draw(ps []para, x, top, width float64) float64 {
	for _, p := range ps {
		ls := d.lines(p, width)
		d.font(p.st)
		for i, l := range ls {
			lx := x
			if p.st.right {
				lx = x + width - d.f.GetStringWidth(d.tr(l))
			}
			d.f.Text(lx, top+p.st.size+float64(i)*p.st.leading, d.tr(l))
		}
		top += float64(len(ls)) * p.st.leading
	}
	return top
}

func letterRow(day DayView) [4][]para {
	var times, units []para
	for _, a := range day.Absences {
		times = append(times, para{formatRange(a.Start, a.End), stBase})
		if a.Late {
			times = append(times, para{"Verspätung, " + strconv.Itoa(a.LateMinutes) + " Min.", stSmall})
		} else if a.LateMinutes > 0 {
			times = append(times, para{"davon " + strconv.Itoa(a.LateMinutes) + " Min. Verspätung", stSmall})
		}
		u := formatUnits(a.Units)
		if u == "" {
			u = "-"
		}
		units = append(units, para{u, stBase})
	}
	return [4][]para{{{formatDay(day.Date), stBase}}, times, units, {{strings.TrimSpace(day.Reason), stBase}}}
}

// renderLetter is the letter of name in klasse, dated day at place, for days (each with a reason).
func renderLetter(name, klasse, place, day string, days []DayView) ([]byte, error) {
	f := fpdf.NewCustom(&fpdf.InitType{OrientationStr: "P", UnitStr: "pt", Size: fpdf.SizeType{Wd: pageW, Ht: pageH}})
	f.SetCompression(pdfCompress)
	f.SetMargins(0, 0, 0)
	f.SetAutoPageBreak(false, 0)
	f.SetTitle("Entschuldigung "+name, true)
	f.SetAuthor(name, true)
	f.SetLang("de-AT")
	d := &pdfDoc{f: f, tr: f.UnicodeTranslatorFromDescriptor("")}
	width := pageW - 2*margin
	bottom := pageH - margin
	f.AddPage()

	// head: name and class left, place and date right
	left := d.draw([]para{{name, stBold}, {"Klasse " + klasse, stBase}}, margin, margin, width*0.6)
	when := "Am " + formatDate(day)
	if place != "" {
		when = place + ", am " + formatDate(day)
	}
	right := d.draw([]para{{when, stRight}}, margin+width*0.6, margin, width*0.4)
	y := max(left, right) + 36
	y = d.draw([]para{{"Entschuldigung", stTitle}}, margin, y, width) + 12
	many := "am folgenden Tag"
	if len(days) > 1 {
		many = "an den folgenden Tagen"
	}
	y = d.draw([]para{{"Hiermit entschuldige ich mein Fernbleiben vom Unterricht " + many + ":", stBase}}, margin, y, width) + 14

	// the table: Datum, Uhrzeit, Stunden, Grund; the head row repeats on a new page
	cols := []float64{width * 0.22, width * 0.22, width * 0.20, width * 0.36}
	head := [4][]para{{{"Datum", stTH}}, {{"Uhrzeit", stTH}}, {{"Stunden", stTH}}, {{"Grund", stTH}}}
	rowHeight := func(r [4][]para) float64 {
		h := 0.0
		for i, cell := range r {
			h = max(h, d.height(cell, cellWidth(cols, i)))
		}
		return h + 10
	}
	drawRow := func(r [4][]para, top float64, isHead bool) float64 {
		h := rowHeight(r)
		x := margin
		for i, cell := range r {
			d.draw(cell, x, top+5, cellWidth(cols, i))
			x += cols[i]
		}
		f.SetLineCapStyle("round")
		f.SetLineJoinStyle("round")
		if isHead {
			f.SetDrawColor(0x99, 0x99, 0x99)
			f.SetLineWidth(1)
			f.Line(margin, top, margin+width, top)
		}
		f.SetDrawColor(0xbb, 0xbb, 0xbb)
		f.SetLineWidth(0.5)
		f.Line(margin, top+h, margin+width, top+h)
		return top + h
	}
	y = drawRow(head, y, true)
	for _, day := range days {
		r := letterRow(day)
		if y+rowHeight(r) > bottom {
			f.AddPage()
			y = drawRow(head, margin, true)
		}
		y = drawRow(r, y, false)
	}

	// closing with room for the ID Austria signature block, never split from each other
	closing := 28 + stBase.leading + 4 + stBase.leading + 140
	if y+closing > bottom {
		f.AddPage()
		y = margin
	}
	y = d.draw([]para{{"Mit freundlichen Grüßen", stBase}}, margin, y+28, width)
	d.draw([]para{{name, stBase}}, margin, y+4, width)

	var buf bytes.Buffer
	if err := f.Output(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// cellWidth is the text width of column i (6 pt right padding, none in the last column).
func cellWidth(cols []float64, i int) float64 {
	if i == len(cols)-1 {
		return cols[i]
	}
	return cols[i] - 6
}

// buildLetter renders the letter for these days and marks them as exported; a day without a reason is a letterError.
func (a *Absences) buildLetter(dates []string) ([]byte, string, error) {
	c, err := a.checkLetter(dates)
	if err != nil {
		return nil, "", err
	}
	today := a.today()
	place := ""
	if l := a.loadLogin(); l != nil {
		place = l.Place
	}
	pdf, err := renderLetter(c.Name, c.Klasse, place, today, c.Days)
	if err != nil {
		return nil, "", err
	}
	ds := make([]string, len(c.Days))
	for i, d := range c.Days {
		ds[i] = d.Date
	}
	if err := a.markExported(ds); err != nil {
		return nil, "", err
	}
	return pdf, "Entschuldigung_" + strings.Join(strings.Fields(c.Name), "_") + "_" + today + ".pdf", nil
}
