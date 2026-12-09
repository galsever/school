package core

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/galsever/school/server-go/internal/pdf"
)

// Limits of PDFPages for one untrusted PDF (the container has 512 MB).
var (
	pdfMaxStreamBytes int64 = 64 << 20 // decompressed content, font and object streams
	pdfMaxText              = 4 << 20  // extracted text; more is cut off
	pdfMaxPages             = 5000
	pdfTimeBudget           = 20 * time.Second
)

// PDFPages is the text of every page of a PDF (pypdf's extract_text per page; layout may differ in details).
// A loop in the page tree, a compression bomb or a file that takes too long is an error; text past the cap is
// cut off.
func PDFPages(data []byte) (pages []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			pages, err = nil, fmt.Errorf("%v", r)
		}
	}()
	rd, err := pdf.NewReaderLimited(bytes.NewReader(data), int64(len(data)), pdf.Limits{
		MaxStreamBytes: pdfMaxStreamBytes,
		MaxText:        pdfMaxText,
		Deadline:       time.Now().Add(pdfTimeBudget),
	})
	if err != nil {
		return nil, err
	}
	all, err := rd.Pages(pdfMaxPages)
	if err != nil {
		return nil, err
	}
	fonts := map[string]*pdf.Font{}
	for _, p := range all {
		for _, name := range p.Fonts() {
			if _, ok := fonts[name]; !ok {
				f := p.Font(name)
				fonts[name] = &f
			}
		}
		t, _ := p.GetPlainText(fonts)
		if err := rd.LimitErr(); err != nil {
			return nil, err
		}
		pages = append(pages, strings.ToValidUTF8(strings.TrimSpace(t), ""))
	}
	return pages, nil
}

// IsPDFLimit reports whether err is a PDF that broke the limits of PDFPages.
func IsPDFLimit(err error) bool { return errors.Is(err, pdf.ErrLimit) }
