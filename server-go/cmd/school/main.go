// Command school is the school hub server (Go port of server/school).
package main

import (
	"log"
	"os"
	_ "time/tzdata" // Europe/Vienna in distroless

	"github.com/galsever/school/server-go/internal/app"
	"github.com/galsever/school/server-go/internal/core"
)

func main() {
	core.RunPDFChild() // `school pdftext <size>`: the PDF sandbox child, exits
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("own binary for the pdf sandbox: %v", err)
	}
	core.UsePDFSandbox(exe)
	if err := app.Main(); err != nil {
		log.Fatal(err)
	}
}
