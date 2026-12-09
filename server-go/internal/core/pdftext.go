package core

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/ledongthuc/pdf"
)

// PDFPages is the text of every page of a PDF (pypdf's extract_text per page; layout may differ in details).
func PDFPages(data []byte) (pages []string, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	rd, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	fonts := map[string]*pdf.Font{}
	for i := 1; i <= rd.NumPage(); i++ {
		p := rd.Page(i)
		for _, name := range p.Fonts() {
			if _, ok := fonts[name]; !ok {
				f := p.Font(name)
				fonts[name] = &f
			}
		}
		t, _ := p.GetPlainText(fonts)
		pages = append(pages, strings.TrimSpace(t))
	}
	return pages, nil
}
