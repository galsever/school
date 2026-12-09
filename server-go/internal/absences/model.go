package absences

// The model built from a raw pull, attendance per subject and the German formatting (port of absences.py).
// Times are minutes since midnight, dates ISO strings (YYYY-MM-DD). Lateness never counts as absent.

import (
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var isoRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

var weekdays = []string{"So", "Mo", "Di", "Mi", "Do", "Fr", "Sa"}

func toMinutes(hhmm int64) int { return int(hhmm/100*60 + hhmm%100) }

func overlap(a0, a1, b0, b1 int) int { return max(0, min(a1, b1)-max(a0, b0)) }

// weekday: 0 = Sunday, like the German list above.
func weekday(iso string) int {
	t, err := parseISO(iso)
	if err != nil {
		return 0
	}
	return int(t.Weekday())
}

// ---- the raw pull as stored (only the fields the model reads) ----

type rawPull struct {
	FetchedAt   string          `json:"fetchedAt"`
	KlasseID    *int64          `json:"klasseId"`
	DisplayName string          `json:"displayName"`
	Schoolyear  rawSchoolyear   `json:"schoolyear"`
	Holidays    []rawHoliday    `json:"holidays"`
	Timegrid    []rawGridDay    `json:"timegrid"`
	Lessons     []rawLesson     `json:"lessons"`
	Absences    []rawAbsence    `json:"absences"`
	AbsenceTms  *[]rawTimePiece `json:"absenceTimes"`
	LatenessTms *[]rawTimePiece `json:"latenessTimes"`
}

type rawSchoolyear struct {
	Name      any   `json:"name"`
	StartDate int64 `json:"startDate"`
	EndDate   int64 `json:"endDate"`
}

type rawHoliday struct {
	Name      string `json:"name"`
	LongName  string `json:"longName"`
	StartDate int64  `json:"startDate"`
	EndDate   int64  `json:"endDate"`
}

type rawGridDay struct {
	TimeUnits []struct {
		Name      string `json:"name"`
		StartTime int64  `json:"startTime"`
		EndTime   int64  `json:"endTime"`
	} `json:"timeUnits"`
}

type rawElem struct {
	ID       *int64 `json:"id"`
	Name     string `json:"name"`
	Longname string `json:"longname"`
}

type rawLesson struct {
	Date      int64      `json:"date"`
	StartTime int64      `json:"startTime"`
	EndTime   int64      `json:"endTime"`
	Su        []*rawElem `json:"su"`
	Kl        []rawElem  `json:"kl"`
	Code      string     `json:"code"`
}

type rawAbsence struct {
	ID           int64  `json:"id"`
	StartDate    int64  `json:"startDate"`
	EndDate      int64  `json:"endDate"`
	StartTime    int64  `json:"startTime"`
	EndTime      int64  `json:"endTime"`
	IsExcused    any    `json:"isExcused"`
	ExcuseStatus any    `json:"excuseStatus"`
	Excuse       any    `json:"excuse"`
	Reason       string `json:"reason"`
	StudentName  string `json:"studentName"`
}

type rawTimePiece struct {
	AbsenceID  int64  `json:"absenceId"`
	Date       int64  `json:"date"`
	StartTime  int64  `json:"startTime"`
	EndTime    int64  `json:"endTime"`
	Excused    any    `json:"excused"`
	MissedMins *int   `json:"missedMins"`
	KlasseName string `json:"klasseName"`
}

// ---- the model ----

type Semester struct {
	Name  string `json:"name"`
	Start string `json:"start"`
	End   string `json:"end"`
}

type Unit struct {
	Name  string `json:"name"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

type Lesson struct {
	Date        string `json:"date"`
	Start       int    `json:"start"`
	End         int    `json:"end"`
	Subject     string `json:"subject"`
	SubjectLong string `json:"subjectLong"`
	Cancelled   bool   `json:"cancelled"`
}

type Part struct {
	AbsenceID int64  `json:"absenceId"`
	Date      string `json:"date"`
	Start     int    `json:"start"`
	End       int    `json:"end"`
	Late      bool   `json:"late"`
	Excused   bool   `json:"excused"`
	Minutes   int    `json:"minutes"`
}

type Absence struct {
	ID          int64    `json:"id"`
	Date        string   `json:"date"`
	Start       int      `json:"start"`
	End         int      `json:"end"`
	Excused     bool     `json:"excused"`
	Status      any      `json:"status"`
	UntisReason string   `json:"untisReason"`
	Late        bool     `json:"late"`
	LateMinutes int      `json:"lateMinutes"`
	Units       []string `json:"units"`
}

type Schoolyear struct {
	Name  any    `json:"name"`
	Start string `json:"start"`
	End   string `json:"end"`
}

type Snapshot struct {
	FetchedAt  string
	Name       string
	Klasse     string
	Schoolyear Schoolyear
	Semesters  []Semester
	Units      []Unit
	Lessons    []Lesson
	Parts      []Part
	Absences   []Absence
}

var semesterRe = regexp.MustCompile(`(?i)semester`)

// semesters: semester 1 ends before the Semesterferien, semester 2 starts after them.
func semesters(raw *rawPull) []Semester {
	start, end := fromUntisDate(raw.Schoolyear.StartDate), fromUntisDate(raw.Schoolyear.EndDate)
	var brk *[2]string
	for _, h := range raw.Holidays {
		hs, he := fromUntisDate(h.StartDate), fromUntisDate(h.EndDate)
		if semesterRe.MatchString(h.Name+" "+h.LongName) && hs > start && he < end {
			brk = &[2]string{hs, he}
			break
		}
	}
	if brk == nil {
		// Vienna: the first full week (Monday to Sunday) of February.
		monday := end[:4] + "-02-01"
		for weekday(monday) != 1 {
			monday = addDays(monday, 1)
		}
		brk = &[2]string{monday, addDays(monday, 6)}
	}
	return []Semester{
		{"1. Semester", start, addDays(brk[0], -1)},
		{"2. Semester", addDays(brk[1], 1), end},
	}
}

func timeUnits(raw *rawPull) []Unit {
	// The grid is the same every weekday at Spengergasse; take the day with the most units.
	days := append([]rawGridDay(nil), raw.Timegrid...)
	sort.SliceStable(days, func(i, j int) bool { return len(days[i].TimeUnits) > len(days[j].TimeUnits) })
	out := []Unit{}
	if len(days) > 0 {
		for _, u := range days[0].TimeUnits {
			out = append(out, Unit{u.Name, toMinutes(u.StartTime), toMinutes(u.EndTime)})
		}
	}
	return out
}

func lessons(raw *rawPull) []Lesson {
	type key struct {
		d, s       string
		start, end int
		cancelled  bool
	}
	seen := map[key]bool{}
	out := []Lesson{}
	for _, l := range raw.Lessons {
		if len(l.Su) == 0 || l.Su[0] == nil {
			continue // excursions, events: no subject, not part of the stats
		}
		su := l.Su[0]
		long := su.Longname
		if long == "" {
			long = su.Name
		}
		x := Lesson{fromUntisDate(l.Date), toMinutes(l.StartTime), toMinutes(l.EndTime), su.Name, long, l.Code == "cancelled"}
		k := key{x.Date, x.Subject, x.Start, x.End, x.Cancelled}
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, x)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].Start < out[j].Start
	})
	return out
}

func part(t rawTimePiece, late bool) Part {
	start, end := toMinutes(t.StartTime), toMinutes(t.EndTime)
	minutes := end - start
	if t.MissedMins != nil {
		minutes = *t.MissedMins
	}
	return Part{t.AbsenceID, fromUntisDate(t.Date), start, end, late, truthy(t.Excused), minutes}
}

type absenceDay struct {
	id         int64
	date       string
	start, end int
	src        *rawAbsence
}

// absenceDays splits absences per day (WebUntis can return one absence spanning several days).
func absenceDays(raw *rawPull, units []Unit) []absenceDay {
	first, last := 0, 24*60
	if len(units) > 0 {
		first, last = units[0].Start, units[len(units)-1].End
	}
	var out []absenceDay
	for i := range raw.Absences {
		a := &raw.Absences[i]
		start, end := fromUntisDate(a.StartDate), fromUntisDate(a.EndDate)
		for d := start; d <= end; d = addDays(d, 1) {
			if start != end && (weekday(d) == 0 || weekday(d) == 6) {
				continue
			}
			x := absenceDay{a.ID, d, first, last, a}
			if d == start {
				x.start = toMinutes(a.StartTime)
			}
			if d == end {
				x.end = toMinutes(a.EndTime)
			}
			out = append(out, x)
		}
	}
	return out
}

// guessParts: without the per-lesson endpoint, an absence inside one unit that starts at its start and ends early is lateness.
func guessParts(days []absenceDay, units []Unit) []Part {
	parts := []Part{}
	for _, a := range days {
		for i, u := range units {
			o := overlap(a.start, a.end, u.Start, u.End)
			if o == 0 {
				continue
			}
			late := a.src.Reason == "Verspätung"
			if !late && a.start <= u.Start && u.Start < a.end && a.end < u.End {
				late = true
				for j, x := range units {
					if j != i && overlap(a.start, a.end, x.Start, x.End) > 0 {
						late = false
						break
					}
				}
			}
			parts = append(parts, Part{a.id, a.date, max(a.start, u.Start), min(a.end, u.End), late, truthy(a.src.IsExcused), o})
		}
	}
	return parts
}

func parseRaw(b []byte) (*rawPull, error) {
	var raw rawPull
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	return &raw, nil
}

func buildSnapshot(raw *rawPull) *Snapshot {
	units := timeUnits(raw)
	days := absenceDays(raw, units)
	var parts []Part
	if raw.AbsenceTms != nil && raw.LatenessTms != nil {
		parts = []Part{}
		for _, t := range *raw.AbsenceTms {
			parts = append(parts, part(t, false))
		}
		for _, t := range *raw.LatenessTms {
			parts = append(parts, part(t, true))
		}
	} else {
		parts = guessParts(days, units)
	}

	// Every timetable entry that took place, including subject-less ones like a Lehrausgang:
	// they decide which lesson numbers an absence is listed with.
	type slot struct {
		date       string
		start, end int
	}
	var slots []slot
	for _, l := range raw.Lessons {
		if l.Code != "cancelled" {
			slots = append(slots, slot{fromUntisDate(l.Date), toMinutes(l.StartTime), toMinutes(l.EndTime)})
		}
	}
	absences := []Absence{}
	for _, a := range days {
		src := a.src
		var own []Part
		for _, p := range parts {
			if p.AbsenceID == a.id && p.Date == a.date {
				own = append(own, p)
			}
		}
		var daySlots []slot
		for _, l := range slots {
			if l.date == a.date {
				daySlots = append(daySlots, l)
			}
		}
		var touched []Unit
		for _, u := range units {
			if overlap(a.start, a.end, u.Start, u.End) == 0 {
				continue
			}
			ok := len(daySlots) == 0
			for _, l := range daySlots {
				if overlap(l.start, l.end, u.Start, u.End) > 0 {
					ok = true
					break
				}
			}
			if ok {
				touched = append(touched, u)
			}
		}
		x := Absence{ID: a.id, Date: a.date, Start: a.start, End: a.end, Excused: truthy(src.IsExcused), UntisReason: src.Reason, Units: []string{}}
		// Only the time that overlaps actual lessons (school may start later than the absence entry).
		if len(touched) > 0 {
			x.Start = max(a.start, touched[0].Start)
			x.End = min(a.end, touched[len(touched)-1].End)
		}
		x.Status = src.ExcuseStatus
		if !truthy(x.Status) {
			ex, _ := src.Excuse.(map[string]any)
			x.Status = ex["excuseStatus"]
			if !truthy(x.Status) {
				x.Status = nil
			}
		}
		if len(own) > 0 {
			x.Late = true
			for _, p := range own {
				x.Late = x.Late && p.Late
				if p.Late {
					x.LateMinutes += p.Minutes
				}
			}
		} else {
			x.Late = src.Reason == "Verspätung"
		}
		for _, u := range touched {
			x.Units = append(x.Units, u.Name)
		}
		absences = append(absences, x)
	}
	sort.SliceStable(absences, func(i, j int) bool { return absences[i].Start < absences[j].Start })
	sort.SliceStable(absences, func(i, j int) bool { return absences[i].Date > absences[j].Date })

	klasse, found := "", false
	for _, l := range raw.Lessons {
		for _, k := range l.Kl {
			if samePtr(k.ID, raw.KlasseID) {
				klasse, found = k.Name, true
				break
			}
		}
		if found {
			break
		}
	}
	if !found && raw.AbsenceTms != nil && len(*raw.AbsenceTms) > 0 {
		klasse = (*raw.AbsenceTms)[0].KlasseName
	}
	name := raw.DisplayName
	if name == "" && len(raw.Absences) > 0 {
		name = raw.Absences[0].StudentName
	}
	return &Snapshot{
		FetchedAt: raw.FetchedAt,
		Name:      name,
		Klasse:    klasse,
		Schoolyear: Schoolyear{
			Name:  raw.Schoolyear.Name,
			Start: fromUntisDate(raw.Schoolyear.StartDate),
			End:   fromUntisDate(raw.Schoolyear.EndDate),
		},
		Semesters: semesters(raw),
		Units:     units,
		Lessons:   lessons(raw),
		Parts:     parts,
		Absences:  absences,
	}
}

func samePtr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

type dayGroup struct {
	Date     string
	Absences []Absence
}

// groupDays groups absences per day, newest day first.
func groupDays(absences []Absence) []dayGroup {
	by := map[string][]Absence{}
	var dates []string
	for _, a := range absences {
		if _, ok := by[a.Date]; !ok {
			dates = append(dates, a.Date)
		}
		by[a.Date] = append(by[a.Date], a)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dates)))
	out := make([]dayGroup, 0, len(dates))
	for _, d := range dates {
		list := by[d]
		sort.SliceStable(list, func(i, j int) bool { return list[i].Start < list[j].Start })
		out = append(out, dayGroup{d, list})
	}
	return out
}

// ---- attendance per subject, counted in time-grid units (Stunden) ----

type Stats struct {
	Subject     string   `json:"subject"`
	SubjectLong string   `json:"subjectLong"`
	Held        int      `json:"held"`
	Excused     int      `json:"excused"`
	Unexcused   int      `json:"unexcused"`
	Present     int      `json:"present"`
	Percent     *float64 `json:"percent"`
}

type Now struct {
	Date    string
	Minutes int
}

// lessonUnits are the units a lesson covers (a double lesson covers two); one unit for odd times.
func lessonUnits(l Lesson, units []Unit) [][2]int {
	var out [][2]int
	for _, u := range units {
		if overlap(l.Start, l.End, u.Start, u.End)*2 >= u.End-u.Start {
			out = append(out, [2]int{max(l.Start, u.Start), min(l.End, u.End)})
		}
	}
	if len(out) == 0 {
		out = [][2]int{{l.Start, l.End}}
	}
	return out
}

func casefold(s string) string { return strings.ReplaceAll(strings.ToLower(s), "ß", "ss") }

func finish(rows []*Stats) []*Stats {
	for _, s := range rows {
		s.Present = s.Held - s.Excused - s.Unexcused
		s.Percent = nil
		if s.Held > 0 {
			p := float64(s.Present) / float64(s.Held) * 100
			s.Percent = &p
		}
	}
	key := func(s *Stats) float64 {
		if s.Percent == nil {
			return 101
		}
		return *s.Percent
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if a, b := key(rows[i]), key(rows[j]); a != b {
			return a < b
		}
		return casefold(rows[i].Subject) < casefold(rows[j].Subject)
	})
	return rows
}

func subjectStats(ls []Lesson, parts []Part, units []Unit, start, end string, now Now) []*Stats {
	var absent []Part
	for _, p := range parts {
		if !p.Late {
			absent = append(absent, p)
		}
	}
	idx := map[string]*Stats{}
	var rows []*Stats
	for _, l := range ls {
		if l.Cancelled || l.Date < start || l.Date > end {
			continue
		}
		if l.Date > now.Date || (l.Date == now.Date && l.End > now.Minutes) {
			continue // not held yet
		}
		s := idx[l.Subject]
		if s == nil {
			s = &Stats{Subject: l.Subject, SubjectLong: l.SubjectLong}
			idx[l.Subject] = s
			rows = append(rows, s)
		}
		for _, uu := range lessonUnits(l, units) {
			s.Held++
			// Absent when at least half of the unit is covered by a (non-late) absence slice.
			missed, allExcused := 0, true
			for _, p := range absent {
				if p.Date == l.Date && overlap(p.Start, p.End, uu[0], uu[1]) > 0 {
					missed += overlap(p.Start, p.End, uu[0], uu[1])
					allExcused = allExcused && p.Excused
				}
			}
			if missed*2 >= uu[1]-uu[0] {
				if allExcused {
					s.Excused++
				} else {
					s.Unexcused++
				}
			}
		}
	}
	return finish(rows)
}

func totalStats(stats []*Stats) *Stats {
	t := &Stats{Subject: "Gesamt", SubjectLong: "Alle Fächer"}
	for _, s := range stats {
		t.Held += s.Held
		t.Excused += s.Excused
		t.Unexcused += s.Unexcused
	}
	t.Present = t.Held - t.Excused - t.Unexcused
	if t.Held > 0 {
		p := float64(t.Present) / float64(t.Held) * 100
		t.Percent = &p
	}
	return t
}

type Group struct {
	Name     string   `json:"name"`
	Subjects []string `json:"subjects"`
}

// groupStats merges the stats of grouped subjects (e.g. BWM = BWM1 + BWM2) into one row per group.
func groupStats(stats []*Stats, groups []Group) []*Stats {
	groupOf := map[string]*Group{}
	for i := range groups {
		for _, s := range groups[i].Subjects {
			groupOf[s] = &groups[i]
		}
	}
	known := map[string]bool{}
	for _, s := range stats {
		known[s.Subject] = true
	}
	merged := map[string]*Stats{}
	var out []*Stats
	for _, s := range stats {
		g := groupOf[s.Subject]
		switch {
		case g == nil:
			out = append(out, s)
		case merged[g.Name] == nil:
			var names []string
			for _, x := range g.Subjects {
				if known[x] {
					names = append(names, x)
				}
			}
			row := *s
			row.Subject, row.SubjectLong = g.Name, strings.Join(names, " + ")
			merged[g.Name] = &row
			out = append(out, &row)
		default:
			m := merged[g.Name]
			m.Held += s.Held
			m.Excused += s.Excused
			m.Unexcused += s.Unexcused
		}
	}
	return finish(out)
}

// ---- German formatting for the letter and the MCP output ----

func formatDate(iso string) string {
	p := strings.SplitN(iso, "-", 3)
	if len(p) != 3 {
		return iso
	}
	return p[2] + "." + p[1] + "." + p[0]
}

func formatDay(iso string) string { return weekdays[weekday(iso)] + ", " + formatDate(iso) }

func formatTime(m int) string { return pad2(m/60) + ":" + pad2(m%60) }

func pad2(n int) string {
	if n >= 0 && n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

func formatRange(start, end int) string { return formatTime(start) + " bis " + formatTime(end) }

// formatUnits: ["3","4","5","7"] -> "3. bis 5., 7. Stunde"; ["2"] -> "2. Stunde".
func formatUnits(units []string) string {
	if len(units) == 0 {
		return ""
	}
	nums := make([]int, 0, len(units))
	for _, u := range units {
		n, err := strconv.Atoi(strings.TrimSpace(u))
		if err != nil {
			return strings.Join(units, ", ") + " Stunde"
		}
		nums = append(nums, n)
	}
	var runs [][2]int
	for _, n := range nums {
		if len(runs) > 0 && n == runs[len(runs)-1][1]+1 {
			runs[len(runs)-1][1] = n
		} else {
			runs = append(runs, [2]int{n, n})
		}
	}
	parts := make([]string, len(runs))
	for i, r := range runs {
		if r[0] == r[1] {
			parts[i] = strconv.Itoa(r[0]) + "."
		} else {
			parts[i] = strconv.Itoa(r[0]) + ". bis " + strconv.Itoa(r[1]) + "."
		}
	}
	return strings.Join(parts, ", ") + " Stunde"
}
