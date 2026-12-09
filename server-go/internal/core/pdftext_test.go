package core

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildPDF writes a PDF with objects 1..n (objs[i] is the body of object i+1) and a correct xref table.
func buildPDF(objs ...string) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x)
	return b.Bytes()
}

func stream(dict string, data []byte) string {
	return fmt.Sprintf("<< %s /Length %d >>\nstream\n%s\nendstream", dict, len(data), data)
}

func flate(n int, fill byte, prefix string) []byte {
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, zlib.BestCompression)
	w.Write([]byte(prefix))
	chunk := bytes.Repeat([]byte{fill}, 1<<20)
	for n > 0 {
		k := min(n, len(chunk))
		w.Write(chunk[:k])
		n -= k
	}
	w.Close()
	return b.Bytes()
}

func helloPDF() []byte {
	content := []byte("BT /F1 12 Tf 72 712 Td (Hallo Welt) Tj ET")
	return buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		stream("", content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	)
}

func TestPDFPagesText(t *testing.T) {
	pages, err := PDFPages(helloPDF())
	if err != nil || len(pages) != 1 || pages[0] != "Hallo Welt" {
		t.Fatal(pages, err)
	}
}

func TestPDFPageTreeLoop(t *testing.T) {
	// the 329-byte reviewer case: /Pages kids [3 0 R], object 3 kids [2 0 R]
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 2 >>",
		"<< /Type /Pages /Kids [2 0 R] /Count 2 >>",
	)
	done := make(chan error, 1)
	go func() { _, err := PDFPages(data); done <- err }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "loop") {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("page tree loop hangs")
	}
}

func TestPDFParentLoopAndPrevLoop(t *testing.T) {
	// a page whose Parent chain loops (inherited Resources lookup)
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 /Parent 3 0 R >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream("", []byte("BT (x) Tj ET")),
	)
	done := make(chan struct{})
	go func() { PDFPages(data); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("parent loop hangs")
	}
	// xref /Prev pointing at itself
	h := helloPDF()
	i := bytes.LastIndex(h, []byte("startxref\n"))
	var x int
	fmt.Sscanf(string(h[i+len("startxref\n"):]), "%d", &x)
	h = bytes.Replace(h, []byte("/Root 1 0 R >>"), []byte(fmt.Sprintf("/Root 1 0 R /Prev %d >>", x)), 1)
	done = make(chan struct{}, 1)
	go func() { PDFPages(h); done <- struct{}{} }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("xref Prev loop hangs")
	}
}

func TestPDFCompressionBomb(t *testing.T) {
	// one 200 MB keyword token in a ~200 KB content stream: must fail at the byte budget, not eat the memory
	bomb := flate(200<<20, 'a', "BT ")
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream("/Filter /FlateDecode", bomb),
	)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, err := PDFPages(data)
	runtime.ReadMemStats(&after)
	if !IsPDFLimit(err) {
		t.Fatal(err)
	}
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 1<<30 {
		t.Fatalf("allocated %d MB", grown>>20)
	}
}

func TestPDFTextCapAndDeadline(t *testing.T) {
	old := pdfMaxText
	pdfMaxText = 6 // "\n" of BT + "Hallo"
	pages, err := PDFPages(helloPDF())
	pdfMaxText = old
	if err != nil || len(pages) != 1 || pages[0] != "Hallo" {
		t.Fatal(pages, err)
	}
	oldT := pdfTimeBudget
	pdfTimeBudget = -time.Second
	_, err = PDFPages(helloPDF())
	pdfTimeBudget = oldT
	if !IsPDFLimit(err) {
		t.Fatal(err)
	}
}
