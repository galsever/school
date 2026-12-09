package core

import (
	"bytes"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The test binary is its own PDF child (`core.test pdftext <size>`), like the server binary.
func TestMain(m *testing.M) {
	RunPDFChild()
	os.Exit(m.Run())
}

func withSandbox(t *testing.T) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	UsePDFSandbox(exe)
	t.Cleanup(func() { pdfSandboxExe.Store(nil) })
}

func TestPDFSandboxText(t *testing.T) {
	withSandbox(t)
	pages, err := PDFPages(helloPDF())
	if err != nil || len(pages) != 1 || pages[0] != "Hallo Welt" {
		t.Fatal(pages, err)
	}
	// a valid 1000 page file with one object stream (was quadratic: the stream was inflated per object)
	start := time.Now()
	pages, err = PDFPages(legitObjStm(1000, 100000))
	if err != nil || len(pages) != 1000 || pages[999] != "Seite 1000 Text hier" || time.Since(start) > 10*time.Second {
		t.Fatal(len(pages), err, time.Since(start))
	}
	// a parse error comes back as the same error, a broken limit stays a limit
	_, err = PDFPages([]byte("not a pdf"))
	if err == nil || IsPDFLimit(err) || !strings.Contains(err.Error(), "not a PDF") {
		t.Fatal(err)
	}
	_, err = PDFPages(page1(append([]byte("BT "), bytes.Repeat([]byte("0 "), 1<<20)...), true))
	if !IsPDFLimit(err) || !strings.Contains(err.Error(), "operands") {
		t.Fatal(err)
	}
}

// Every attack ends quickly in an error or text, and the parent does not grow with the attack.
func TestPDFSandboxAttacks(t *testing.T) {
	withSandbox(t)
	for name, data := range attackPDFs() {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		pages, err := PDFPages(data)
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		if took > pdfChildTimeout+5*time.Second {
			t.Errorf("%s: took %v", name, took)
		}
		if grown := int64(after.TotalAlloc - before.TotalAlloc); grown > 2*int64(pdfMaxText)*6+64<<20 {
			t.Errorf("%s: parent allocated %d MB", name, grown>>20)
		}
		t.Logf("%s: %v pages=%d err=%v", name, took.Round(time.Millisecond), len(pages), err)
	}
}

func TestPDFSandboxChildMemoryLimit(t *testing.T) {
	if raceEnabled {
		t.Skip("a race build child runs without the memory limit")
	}
	withSandbox(t)
	old := pdfChildEnv
	pdfChildEnv = append([]string{"SCHOOL_PDF_CHILD_MEM_MB=32"}, old...)
	defer func() { pdfChildEnv = old }()
	// 40 MB of input cannot even be read under 32 MB: the child dies, the server only sees an error
	h := helloPDF()
	big := append(append(h[:9:9], bytes.Repeat([]byte("%"), 40<<20)...), h[9:]...)
	_, err := PDFPages(big)
	if !IsPDFLimit(err) || !strings.Contains(err.Error(), "memory") {
		t.Fatal(err)
	}
	pages, err := PDFPages(helloPDF()) // the next one works
	if err != nil || len(pages) != 1 {
		t.Fatal(pages, err)
	}
}

func TestPDFSandboxTimeoutOutputAndSlots(t *testing.T) {
	withSandbox(t)
	slow := page1(bytes.Repeat([]byte("(a)Tj "), 10<<20), true)
	old := pdfChildTimeout
	pdfChildTimeout = 50 * time.Millisecond
	start := time.Now()
	_, err := PDFPages(slow)
	pdfChildTimeout = old
	if !IsPDFLimit(err) || !strings.Contains(err.Error(), "time") || time.Since(start) > 5*time.Second {
		t.Fatal(err, time.Since(start))
	}

	oldOut := pdfChildMaxOut
	pdfChildMaxOut = 10
	_, err = PDFPages(helloPDF())
	pdfChildMaxOut = oldOut
	if !IsPDFLimit(err) || !strings.Contains(err.Error(), "bytes of text") {
		t.Fatal(err)
	}

	// both slots taken: the third waits, then gives up
	oldWait := pdfChildWait
	pdfChildWait = 50 * time.Millisecond
	pdfSlots <- struct{}{}
	pdfSlots <- struct{}{}
	_, err = PDFPages(helloPDF())
	<-pdfSlots
	<-pdfSlots
	pdfChildWait = oldWait
	if !IsPDFLimit(err) || !strings.Contains(err.Error(), "too many") {
		t.Fatal(err)
	}
	if cap(pdfSlots) != 2 {
		t.Fatal(cap(pdfSlots))
	}
}

// attackPDFs are the reviewers' repro files (zz_attack_test.go), smaller where size does not matter.
func attackPDFs() map[string][]byte {
	cmapCount := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		stream("", []byte("BT /F1 1 Tf (abc) Tj ET")),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /ToUnicode 6 0 R >>",
		stream("", []byte("/CIDInit /ProcSet findresource begin begincmap 1 begincodespacerange <00> <FF> endcodespacerange 200000000 beginbfchar endbfchar endcmap")),
	)
	var dict bytes.Buffer
	dict.WriteString("<<")
	for i := 0; dict.Len() < 4<<20; i++ {
		fmt.Fprintf(&dict, "/k%d 0", i)
	}
	dict.WriteString(">> pop")
	return map[string][]byte{
		"stack":        page1(bytes.Repeat([]byte("/a"), 8<<20), true),
		"array":        page1(append(append([]byte("BT ["), bytes.Repeat([]byte("0 "), 8<<20)...), "] TJ ET"...), true),
		"dict":         page1(dict.Bytes(), true),
		"nested":       page1(bytes.Repeat([]byte("["), 20<<20), true),
		"hugestring":   page1(append(append([]byte("BT ("), bytes.Repeat([]byte("a"), 20<<20)...), ") Tj ET"...), true),
		"cmap-count":   cmapCount,
		"cmap-scan":    cmapScanPDF(),
		"predictor":    predictorPDF(2000000000),
		"widekids":     buildPDF("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids 3 0 R >>", "["+strings.Repeat("4 0 R ", 100000)+"]", "<< /Type /Foo >>"),
		"objstm-self":  objStmSelfLength(),
		"xref-size":    xrefSizeBomb(),
		"bomb":         buildPDF("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>", "<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>", stream("/Filter /FlateDecode", flate(200<<20, 'a', "BT "))),
		"tinytext":     page1(bytes.Repeat([]byte("(a)Tj "), 2<<20), true),
		"legit-objstm": legitObjStm(1000, 100000),
	}
}

func cmapScanPDF() []byte {
	var cm bytes.Buffer
	cm.WriteString("begincmap 1 begincodespacerange <0000> <FFFF> endcodespacerange\n")
	for i := 0; i < 60000; i += 100 {
		cm.WriteString("100 beginbfchar\n")
		for j := i; j < i+100; j++ {
			fmt.Fprintf(&cm, "<%04X> <0041>\n", j+1)
		}
		cm.WriteString("endbfchar\n")
	}
	cm.WriteString("endcmap")
	content := fmt.Sprintf("BT /F1 1 Tf <%X> Tj ET", bytes.Repeat([]byte{0xFF}, 2<<20))
	return buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		stream("/Filter /FlateDecode", z([]byte(content))),
		"<< /Type /Font /Subtype /Type0 /BaseFont /X /Encoding /Identity-H /ToUnicode 6 0 R >>",
		stream("/Filter /FlateDecode", z(cm.Bytes())),
	)
}

func predictorPDF(cols int) []byte {
	return buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream(fmt.Sprintf("/Filter /FlateDecode /DecodeParms << /Predictor 12 /Columns %d >>", cols), z([]byte("x"))),
	)
}

// objStmSelfLength is an object stream whose /Length is an object inside it (endless recursion before).
func objStmSelfLength() []byte {
	data := legitObjStm(3, 100)
	re := regexp.MustCompile(`<< /Type /ObjStm /N (\d+) /First (\d+) /Filter /FlateDecode /Length (\d+) >>`)
	return re.ReplaceAllFunc(data, func(m []byte) []byte {
		s := re.FindSubmatch(m)
		r := fmt.Sprintf("<</Type/ObjStm/N %s/First %s/Filter/FlateDecode/Length 1 0 R", s[1], s[2])
		return []byte(r + strings.Repeat(" ", len(m)-len(r)-2) + ">>")
	})
}

// xrefSizeBomb is an xref stream with /Size 2000000000 (a 64 GB table before).
func xrefSizeBomb() []byte {
	data := legitObjStm(3, 100)
	re := regexp.MustCompile(`/Type /XRef /Size (\d+) `)
	return re.ReplaceAllFunc(data, func(m []byte) []byte {
		r := "/Type/XRef/Size 2000000000 "
		return []byte(r + strings.Repeat(" ", max(len(m)-len(r), 0)))
	})
}

// In process (the second layer) the attacks end fast with bounded memory, and the structural caps are
// limit errors.
func TestPDFHardeningInProcess(t *testing.T) {
	want := map[string]string{
		"stack":       "operands",
		"array":       "array with more than",
		"dict":        "dictionary with more than",
		"hugestring":  "token longer",
		"bomb":        "", // a limit, any
		"objstm-self": "-",
		"xref-size":   "-",
	}
	for name, data := range attackPDFs() {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		pages, err := pdfPagesLocal(data)
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		t.Logf("%s: %v pages=%d err=%v heap=%dMB", name, took.Round(time.Millisecond), len(pages), err, after.HeapSys>>20)
		if took > 5*time.Second {
			t.Errorf("%s: took %v", name, took)
		}
		w, ok := want[name]
		switch {
		case !ok:
		case w == "-":
			if err == nil {
				t.Errorf("%s: no error", name)
			}
		case !IsPDFLimit(err) || !strings.Contains(err.Error(), w):
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestPDFCmapAndPredictorCaps(t *testing.T) {
	// a 200000000 entry count with an empty stack: done at once, the text decodes with the empty map
	pages, err := pdfPagesLocal(attackPDFs()["cmap-count"])
	if err != nil || len(pages) != 1 {
		t.Fatal(pages, err)
	}
	// 1M lookups in 60000 bfchar entries: a map, not a scan per character
	start := time.Now()
	pages, err = pdfPagesLocal(cmapScanPDF())
	if err != nil || len(pages) != 1 || time.Since(start) > 5*time.Second {
		t.Fatal(len(pages), err, time.Since(start))
	}
	// a 2 GB predictor row is refused before the allocation
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	pdfPagesLocal(predictorPDF(1 << 30))
	runtime.ReadMemStats(&after)
	if after.TotalAlloc-before.TotalAlloc > 64<<20 {
		t.Fatalf("allocated %d MB", (after.TotalAlloc-before.TotalAlloc)>>20)
	}
}

func TestPDFFontsPerPage(t *testing.T) {
	// /F1 is a different font on each page: page 2 must not decode with page 1's font
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 6 0 R >> >> /Contents 5 0 R >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 7 0 R >> >> /Contents 5 0 R >>",
		stream("", []byte("BT /F1 12 Tf (a) Tj ET")),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding << /Differences [97 /b] >> >>",
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
	)
	pages, err := pdfPagesLocal(data)
	if err != nil || len(pages) != 2 || pages[0] != "b" || pages[1] != "a" {
		t.Fatalf("%q %v", pages, err)
	}
	// the limit type survives a panic with a limit error
	_, err = pdfPagesLocal(page1(bytes.Repeat([]byte("/a"), 200000), false))
	if !IsPDFLimit(err) {
		t.Fatal(err)
	}
}
