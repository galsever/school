package app

import (
	"github.com/galsever/school/server-go/internal/absences"
	"github.com/galsever/school/server-go/internal/core"
)

// realAreas are the areas after Microsoft, in the Python tool order: absences (with timetable), moodle, books.
func realAreas(d core.Deps) ([]core.Area, error) {
	ab, err := absences.New(d)
	if err != nil {
		return nil, err
	}
	return []core.Area{ab}, nil
}
