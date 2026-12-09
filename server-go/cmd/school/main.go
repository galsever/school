// Command school is the school hub server (Go port of server/school).
package main

import (
	"log"

	"github.com/galsever/school/server-go/internal/app"
)

func main() {
	log.Fatal(app.Main())
}
