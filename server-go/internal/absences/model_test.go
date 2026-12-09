package absences

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/galsever/school/server-go/internal/core"
)

// A small made-up WebUntis pull (same as server/tests/test_absences.py).

var grid = []any{
	map[string]any{"name": "1", "startTime": 800, "endTime": 850},
	map[string]any{"name": "2", "startTime": 850, "endTime": 940},
	map[string]any{"name": "3", "startTime": 955, "endTime": 1045},
	map[string]any{"name": "4", "startTime": 1045, "endTime": 1135},
}

func lessonRaw(day, start, end int, su string, code any) map[string]any {
	return map[string]any{"id": 0, "date": day, "startTime": start, "endTime": end, "kl": []any{map[string]any{"id": 7, "name": "5XHIF"}},
		"su": []any{map[string]any{"id": 1, "name": su, "longname": su + " lang"}}, "code": code}
}

func absenceRaw(id, day, start, end int, excused bool, reason string) map[string]any {
	var status any
	if excused {
		status = "entschuldigt"
	}
	return map[string]any{"id": id, "startDate": day, "endDate": day, "startTime": start, "endTime": end, "isExcused": excused, "excuseStatus": status, "reason": reason}
}

func piece(id, day, start, end int, excused bool) map[string]any {
	return map[string]any{"absenceId": id, "date": day, "startTime": start, "endTime": end, "excused": excused,
		"missedMins": toMinutes(int64(end)) - toMinutes(int64(start))}
}

func rawMap(over map[string]any) map[string]any {
	r := map[string]any{
		"fetchedAt":   "2026-10-06T08:00:00Z",
		"personId":    1,
		"klasseId":    7,
		"displayName": "Test Person",
		"schoolyear":  map[string]any{"id": 1, "name": "2026/2027", "startDate": 20260907, "endDate": 20270704},
		"holidays":    []any{map[string]any{"id": 1, "name": "Ferien4", "longName": "Semesterferien", "startDate": 20270201, "endDate": 20270207}},
		"timegrid":    []any{map[string]any{"day": 2, "timeUnits": grid}},
		"lessons": []any{
			lessonRaw(20260928, 800, 850, "AM", nil),
			lessonRaw(20260928, 850, 940, "AM", nil),
			lessonRaw(20260928, 955, 1045, "D", nil),
			lessonRaw(20260928, 1045, 1135, "D", "cancelled"),
			lessonRaw(20260929, 800, 940, "POS", nil), // double lesson
			lessonRaw(20260929, 955, 1045, "D", nil),
		},
		"absences":      []any{absenceRaw(10, 20260928, 800, 940, true, "Krankheit"), absenceRaw(11, 20260929, 955, 1007, false, "Verspätung")},
		"absenceTimes":  []any{piece(10, 20260928, 800, 850, true), piece(10, 20260928, 850, 940, true)},
		"latenessTimes": []any{piece(11, 20260929, 955, 1007, false)},
	}
	for k, v := range over {
		r[k] = v
	}
	return r
}

func mustRaw(t *testing.T, over map[string]any) *rawPull {
	t.Helper()
	b, err := json.Marshal(rawMap(over))
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseRaw(b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var testNow = Now{"2026-10-06", 12 * 60}

func stats(s *Snapshot, start, end string, now Now) []*Stats {
	return subjectStats(s.Lessons, s.Parts, s.Units, start, end, now)
}

func year(s *Snapshot) []*Stats { return stats(s, "2026-09-07", "2027-07-04", testNow) }

func bySubject(rows []*Stats) map[string]*Stats {
	m := map[string]*Stats{}
	for _, r := range rows {
		m[r.Subject] = r
	}
	return m
}

func pct(s *Stats) float64 {
	if s.Percent == nil {
		return -1
	}
	return *s.Percent
}

func TestSemestersSplitAtTheSemesterferien(t *testing.T) {
	got := semesters(mustRaw(t, nil))
	want := []Semester{{"1. Semester", "2026-09-07", "2027-01-31"}, {"2. Semester", "2027-02-08", "2027-07-04"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestSemestersFallBackToTheFirstFullWeekOfFebruary(t *testing.T) {
	s := semesters(mustRaw(t, map[string]any{"holidays": []any{}}))
	if s[0].End != "2027-01-31" || s[1].Start != "2027-02-08" { // 1 Feb 2027 is a Monday
		t.Fatal(s)
	}
}

func TestSnapshotReadsNameClassLatenessAndLessonNumbers(t *testing.T) {
	snap := buildSnapshot(mustRaw(t, nil))
	if snap.Name != "Test Person" || snap.Klasse != "5XHIF" {
		t.Fatal(snap.Name, snap.Klasse)
	}
	late, sick := snap.Absences[0], snap.Absences[1] // newest first
	if late.Date != "2026-09-29" || !late.Late || late.LateMinutes != 12 || !reflect.DeepEqual(late.Units, []string{"3"}) {
		t.Fatal(late)
	}
	if sick.Date != "2026-09-28" || sick.Late || !sick.Excused || !reflect.DeepEqual(sick.Units, []string{"1", "2"}) || sick.UntisReason != "Krankheit" {
		t.Fatal(sick)
	}
	if sick.Status != "entschuldigt" || late.Status != nil {
		t.Fatal(sick.Status, late.Status)
	}
	g := groupDays(snap.Absences)
	if len(g) != 2 || g[0].Date != "2026-09-29" || g[1].Date != "2026-09-28" {
		t.Fatal(g)
	}
}

func TestMultiDayAbsencesSplitPerWeekday(t *testing.T) {
	long := absenceRaw(20, 20261002, 955, 1135, false, "")
	long["endDate"] = 20261005
	snap := buildSnapshot(mustRaw(t, map[string]any{"absences": []any{long}, "absenceTimes": []any{}, "latenessTimes": []any{}}))
	var got [][3]any
	for _, a := range snap.Absences {
		got = append(got, [3]any{a.Date, a.Start, a.End})
	}
	want := [][3]any{{"2026-10-05", 480, 695}, {"2026-10-02", 595, 695}}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
}

func TestLatenessIsGuessedWithoutThePerLessonEndpoint(t *testing.T) {
	snap := buildSnapshot(mustRaw(t, map[string]any{"absenceTimes": nil, "latenessTimes": nil,
		"absences": []any{absenceRaw(30, 20260928, 800, 812, false, "")}}))
	if !snap.Absences[0].Late || len(snap.Parts) == 0 {
		t.Fatal(snap.Absences)
	}
	for _, p := range snap.Parts {
		if !p.Late {
			t.Fatal(p)
		}
	}
}

func TestSubjectStats(t *testing.T) {
	snap := buildSnapshot(mustRaw(t, nil))
	rows := year(snap)
	by := bySubject(rows)
	// excused absences per subject, cancelled lessons skipped
	if am := by["AM"]; am.Held != 2 || am.Excused != 2 || am.Unexcused != 0 || pct(am) != 0 {
		t.Fatal(am)
	}
	if d := by["D"]; d.Held != 2 || d.Excused != 0 || pct(d) != 100 {
		t.Fatal(d)
	}
	// a double lesson is two units, lateness is not an absence
	if pos := by["POS"]; pos.Held != 2 || pos.Present != 2 {
		t.Fatal(pos)
	}
	total := totalStats(rows)
	if total.Held != 6 || total.Excused != 2 || total.Unexcused != 0 {
		t.Fatal(total)
	}
	// lessons that have not happened yet do not count
	early := bySubject(stats(snap, "2026-09-07", "2027-07-04", Now{"2026-09-28", 9 * 60}))
	if early["AM"].Held != 1 {
		t.Fatal(early["AM"])
	}
	one := stats(snap, "2026-09-29", "2026-09-29", testNow)
	if len(one) != 2 || bySubject(one)["D"] == nil || bySubject(one)["POS"] == nil {
		t.Fatal(one)
	}
	// lowest percent first
	if rows[0].Subject != "AM" {
		t.Fatal(rows[0])
	}
}

func TestGroupedSubjectsMergeIntoOneRow(t *testing.T) {
	rows := year(buildSnapshot(mustRaw(t, nil)))
	before := *totalStats(rows)
	grouped := groupStats(rows, []Group{{"AMD", []string{"AM", "D", "X"}}})
	amd := bySubject(grouped)["AMD"]
	if amd.SubjectLong != "AM + D" || amd.Held != 4 || amd.Excused != 2 || amd.Present != 2 || pct(amd) != 50 {
		t.Fatal(amd)
	}
	if by := bySubject(grouped); by["AM"] != nil || by["D"] != nil {
		t.Fatal(grouped)
	}
	after := *totalStats(grouped)
	if after.Held != before.Held || after.Excused != before.Excused || after.Unexcused != before.Unexcused || *after.Percent != *before.Percent {
		t.Fatal(before, after)
	}
}

func TestHelpers(t *testing.T) {
	for in, want := range map[string]string{"2": "2. Stunde", "1,2,3,5": "1. bis 3., 5. Stunde", "a,b": "a, b Stunde"} {
		if got := formatUnits(splitComma(in)); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
	if formatUnits(nil) != "" || formatDay("2026-10-06") != "Di, 06.10.2026" {
		t.Fatal(formatDay("2026-10-06"))
	}
	if c := chunks("2026-09-07", "2026-10-06", 28); !reflect.DeepEqual(c, [][2]string{{"2026-09-07", "2026-10-04"}, {"2026-10-05", "2026-10-06"}}) {
		t.Fatal(c)
	}
	if h, s := parseServer("https://x.webuntis.com/WebUntis/?school=abc#/basic/login"); h != "x.webuntis.com" || s != "abc" {
		t.Fatal(h, s)
	}
	if h, s := parseServer("Spengergasse.WebUntis.com"); h != "spengergasse.webuntis.com" || s != "" {
		t.Fatal(h, s)
	}
	if h, s := parseServer("x.webuntis.com/WebUntis/#/basic/login?school=frag"); h != "x.webuntis.com" || s != "frag" {
		t.Fatal(h, s)
	}
	if core.Quote("HTL Spengergasse/ä", "") != "HTL%20Spengergasse%2F%C3%A4" {
		t.Fatal(core.Quote("HTL Spengergasse/ä", ""))
	}
	if loginHash(&Login{"a", "b", "c", "d", "x"}) != "cf92326f85f50aa8" {
		t.Fatal(loginHash(&Login{"a", "b", "c", "d", "x"}))
	}
	if pyDumps(core.O{{K: "a", V: "Gr\u00fc\u00dfe \U0001F600"}, {K: "b", V: []any{1, nil}}}) != "{\"a\": \"Gr\\u00fc\\u00dfe \\ud83d\\ude00\", \"b\": [1, null]}" {
		t.Fatal(pyDumps(core.O{{K: "a", V: "Grüße 😀"}, {K: "b", V: []any{1, nil}}}))
	}
	if string(round1Str(66.66666)) != "66.7" || string(round1Str(100)) != "100.0" || string(round1Str(0.25)) != "0.2" {
		t.Fatal(round1Str(66.66666), round1Str(0.25))
	}
}

func round1Str(x float64) string { return core.PyJSON(round1(x)) }

func splitComma(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == ',' {
			out = append(out, cur)
			cur = ""
		} else {
			cur += string(r)
		}
	}
	return append(out, cur)
}
