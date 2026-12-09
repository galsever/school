package absences

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The days of the layout check; server/school/letter.py rendered the same days for the positions below.
func letterDays() []DayView {
	return []DayView{
		{Date: "2026-09-28", Reason: "Krank (Fieber)\nzweite Zeile", Absences: []Absence{
			{Start: 480, End: 580, Units: []string{"1", "2"}},
			{Start: 595, End: 607, Late: true, LateMinutes: 12, Units: []string{"3"}},
		}},
		{Date: "2026-09-29", Reason: "Arzttermin", Absences: []Absence{{Start: 480, End: 580, LateMinutes: 13}}},
	}
}

func TestLetterLayoutMatchesPython(t *testing.T) {
	pdfCompress = false
	defer func() { pdfCompress = true }()
	pdf, err := renderLetter("Test Person", "5XHIF", "Wien", "2026-10-06", letterDays())
	if err != nil || !bytes.HasPrefix(pdf, []byte("%PDF")) {
		t.Fatal(err)
	}
	if os.Getenv("LETTER_OUT") != "" {
		_ = os.WriteFile(os.Getenv("LETTER_OUT"), pdf, 0o644)
	}
	// text -> "x y" of its baseline, from the reportlab content stream of letter.py
	want := map[string]string{
		"Test Person":                   "56.00 775.39",
		"Klasse 5XHIF":                  "56.00 760.69",
		"Wien, am 06.10.2026":           "439.47 775.39",
		"Entschuldigung":                "56.00 704.49",
		"Datum":                         "56.00 642.89",
		"Uhrzeit":                       "162.32 642.89",
		"Stunden":                       "268.64 642.89",
		"Grund":                         "365.30 642.89",
		"Mo, 28.09.2026":                "56.00 618.59",
		"09:55 bis 10:07":               "162.32 603.89",
		"Versp\xe4tung, 12 Min.":        "162.32 590.69",
		"1. bis 2. Stunde":              "268.64 618.59",
		"Krank \\(Fieber\\)":            "365.30 618.59",
		"zweite Zeile":                  "365.30 603.89",
		"Di, 29.09.2026":                "56.00 566.59",
		"davon 13 Min.":                 "162.32 553.39",
		"Versp\xe4tung":                 "162.32 540.79",
		"-":                             "268.64 566.59",
		"Mit freundlichen Gr\xfc\xdfen": "56.00 493.69",
	}
	re := regexp.MustCompile(`BT ([\d.]+) ([\d.]+) Td \((.*?)\) Tj ET`)
	got := map[string][]string{}
	for _, m := range re.FindAllStringSubmatch(string(pdf), -1) {
		got[m[3]] = append(got[m[3]], m[1]+" "+m[2])
	}
	for text, pos := range want {
		ok := false
		for _, p := range got[text] {
			ok = ok || near(p, pos)
		}
		if !ok {
			t.Errorf("%q at %v, want %s", text, got[text], pos)
		}
	}
	// table rules: 1 pt above the head, 0.5 pt below every row
	for _, y := range []string{"657.39", "634.09", "582.09", "532.19"} {
		if !strings.Contains(string(pdf), "56.00 "+y+" m 539.28 "+y+" l S") {
			t.Errorf("no rule at %s", y)
		}
	}
	if !strings.Contains(string(pdf), "/Title") || got["Hiermit entschuldige ich mein Fernbleiben vom Unterricht an den folgenden Tagen:"] == nil {
		t.Error("title or intro missing")
	}
}

// near: positions within 0.02 pt (rounding of the two writers).
func near(a, b string) bool {
	var ax, ay, bx, by float64
	if _, err := fmtSscan(a, &ax, &ay); err != nil {
		return false
	}
	if _, err := fmtSscan(b, &bx, &by); err != nil {
		return false
	}
	return abs(ax-bx) <= 0.02 && abs(ay-by) <= 0.02
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

func TestLetterBreaksPagesAndRepeatsTheHead(t *testing.T) {
	pdfCompress = false
	defer func() { pdfCompress = true }()
	var days []DayView
	for i := range 40 {
		days = append(days, DayView{Date: "2026-10-" + pad2(i%28+1), Reason: "Krank", Absences: []Absence{{Start: 480, End: 580, Units: []string{"1"}}}})
	}
	pdf, err := renderLetter("Test Person", "5XHIF", "", "2026-10-06", days)
	if err != nil {
		t.Fatal(err)
	}
	pages := strings.Count(string(pdf), "/Type /Page\n")
	heads := strings.Count(string(pdf), "(Datum) Tj")
	if pages < 2 || heads != pages || !strings.Contains(string(pdf), "(Am 06.10.2026)") {
		t.Fatal(pages, heads)
	}
}

func fmtSscan(s string, a ...any) (int, error) { return fmt.Sscan(s, a...) }
