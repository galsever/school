// Command school is the school hub server (Go port of server/school).
package main

import (
	"log"
	_ "time/tzdata" // Europe/Vienna in distroless

	"github.com/galsever/school/server-go/internal/app"
)

func main() {
	if err := app.Main(); err != nil {
		log.Fatal(err)
	}
}
