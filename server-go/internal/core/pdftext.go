package core

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/galsever/school/server-go/internal/pdf"
)

// Limits of PDFPages for one untrusted PDF (the container has 512 MB). They are the second layer: the server
// parses in a child process with its own memory limit, wall clock and output cap (pdfchild_linux.go).
var (
	pdfMaxStreamBytes int64 = 64 << 20 // decompressed content, font and object streams
	pdfMaxText              = 4 << 20  // extracted text; more is cut off
	pdfMaxPages             = 5000
	pdfTimeBudget           = 18 * time.Second // the child is killed after pdfChildTimeout
)

// PDFPages is the text of every page of a PDF (pypdf's extract_text per page; layout may differ in details).
// A loop in the page tree, a compression bomb or a file that takes too long or too much memory is an error
// (IsPDFLimit); text past the cap is cut off. With UsePDFSandbox (the server) the parse runs in a child
// process, so no input can take the server down.
func PDFPages(data []byte) ([]string, error) {
	if exe := pdfSandboxExe.Load(); exe != nil {
		return pdfPagesChild(*exe, data)
	}
	return pdfPagesLocal(data)
}

// pdfPagesLocal parses in this process with the in-process caps only.
func pdfPagesLocal(data []byte) (pages []string, err error) {
	var rd *pdf.Reader
	defer func() {
		if r := recover(); r != nil {
			pages = nil
			if e := rd.LimitErr(); e != nil {
				err = e
			} else if e, ok := r.(error); ok {
				err = e // keeps a wrapped pdf.ErrLimit
			} else {
				err = fmt.Errorf("%v", r)
			}
		}
	}()
	rd, err = pdf.NewReaderLimited(bytes.NewReader(data), int64(len(data)), pdf.Limits{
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
	fonts := pdf.FontCache{} // per font object, so /F1 of one page is not reused for another page's /F1
	for _, p := range all {
		t, _ := p.GetPlainText(p.FontsCached(fonts))
		if err := rd.LimitErr(); err != nil {
			return nil, err
		}
		pages = append(pages, strings.ToValidUTF8(strings.TrimSpace(t), ""))
	}
	return pages, nil
}

// IsPDFLimit reports whether err is a PDF that broke the limits of PDFPages.
func IsPDFLimit(err error) bool { return errors.Is(err, pdf.ErrLimit) }

// pdfError is an error of the child process; a broken limit unwraps to pdf.ErrLimit.
type pdfError struct {
	msg   string
	limit bool
}

func (e *pdfError) Error() string { return e.msg }

func (e *pdfError) Unwrap() error {
	if e.limit {
		return pdf.ErrLimit
	}
	return nil
}

// pdfLimitf is a limit error found by the parent (kill, crash, output cap).
func pdfLimitf(format string, args ...any) error {
	return &pdfError{msg: pdf.ErrLimit.Error() + ": " + fmt.Sprintf(format, args...), limit: true}
}
