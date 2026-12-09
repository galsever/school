package core

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"os"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func z(data []byte) []byte {
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, zlib.BestCompression)
	w.Write(data)
	w.Close()
	return b.Bytes()
}

func run(t *testing.T, name string, data []byte) {
	t.Helper()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	done := make(chan struct{})
	var pages []string
	var err error
	go func() { pages, err = PDFPages(data); close(done) }()
	select {
	case <-done:
	case <-time.After(90 * time.Second):
		t.Fatalf("%s: still running after 90s (file %d bytes)", name, len(data))
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	tl := 0
	for _, p := range pages {
		tl += len(p)
	}
	es := fmt.Sprint(err)
	if len(es) > 160 {
		es = es[:160]
	}
	t.Logf("%s: file=%dB took=%v pages=%d textlen=%d err=%s limit=%v alloc=%dMB heapSys=%dMB maxRSS=%dMB",
		name, len(data), time.Since(start).Round(time.Millisecond), len(pages), tl, es, IsPDFLimit(err),
		(after.TotalAlloc-before.TotalAlloc)>>20, after.HeapSys>>20, maxrss())
	if os.Getenv("DUMP") != "" && len(pages) > 0 {
		t.Logf("page1=%q", trunc(pages[0], 200))
	}
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func page1(content []byte, filter bool, extra ...string) []byte {
	d := ""
	if filter {
		d = "/Filter /FlateDecode"
		content = z(content)
	}
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		stream(d, content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	return buildPDF(append(objs, extra...)...)
}

func TestAtkSelfLoop(t *testing.T) {
	run(t, "selfloop", buildPDF("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [2 0 R] /Count 1 >>"))
}
func TestAtkCycle3(t *testing.T) {
	run(t, "cycle3", buildPDF("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] >>", "<< /Type /Pages /Kids [4 0 R] >>", "<< /Type /Pages /Kids [2 0 R] >>"))
}
func TestAtkKidsIndirectLoop(t *testing.T) {
	run(t, "kidsindirect", buildPDF("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids 3 0 R >>", "[2 0 R 2 0 R]"))
}

// a DAG: each level has K kids all pointing at the next level; 5000 page cap and 100000 node cap
func TestAtkDAG(t *testing.T) {
	const levels, k = 20, 20
	objs := []string{"<< /Type /Catalog /Pages 2 0 R >>"}
	for l := 0; l < levels; l++ {
		kids := strings.Repeat(fmt.Sprintf("%d 0 R ", l+3), k)
		objs = append(objs, fmt.Sprintf("<< /Type /Pages /Kids [%s] >>", kids))
	}
	n := len(objs) + 1 // next id: the leaf page
	objs = append(objs, fmt.Sprintf("<< /Type /Page /Resources << /Font << /F1 %d 0 R >> >> /Contents %d 0 R >>", n+2, n+1))
	objs = append(objs, stream("", []byte(strings.Repeat("BT /F1 1 Tf (hello world) Tj ET\n", 2000))))
	objs = append(objs, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	run(t, "dag", buildPDF(objs...))
}

// many kids in one indirect Kids array: Key("Kids") reparsed each iteration (quadratic)
func TestAtkWideIndirectKids(t *testing.T) {
	const n = 100000
	kids := strings.Repeat("4 0 R ", n)
	run(t, "widekids", buildPDF("<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids 3 0 R >>", "["+kids+"]", "<< /Type /Foo >>"))
}

// operand stack growth with no operator: 64 MB of "0 "
func TestAtkStackNumbers(t *testing.T) {
	run(t, "stack-0", page1(append([]byte("BT "), bytes.Repeat([]byte("0 "), 31<<20)...), true))
}
func TestAtkStackStrings(t *testing.T) {
	run(t, "stack-str", page1(bytes.Repeat([]byte("()"), 31<<20), true))
}
func TestAtkStackNames(t *testing.T) {
	run(t, "stack-names", page1(bytes.Repeat([]byte("/a"), 31<<20), true))
}
func TestAtkHugeArray(t *testing.T) {
	c := append([]byte("BT ["), bytes.Repeat([]byte("0 "), 31<<20)...)
	c = append(c, []byte("] TJ ET")...)
	run(t, "array-0", page1(c, true))
}
func TestAtkHugeDict(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("<<")
	for i := 0; b.Len() < 60<<20; i++ {
		fmt.Fprintf(&b, "/k%d 0", i)
	}
	b.WriteString(">> pop")
	run(t, "dict", page1(b.Bytes(), true))
}
func TestAtkNestedArrays(t *testing.T) {
	run(t, "nested-[", page1(bytes.Repeat([]byte("["), 60<<20), true))
}
func TestAtkNestedRaw(t *testing.T) {
	// deep nesting in the raw file (catalog)
	run(t, "nested-raw", buildPDF("<< /Type /Catalog /Pages 2 0 R /X "+strings.Repeat("[", 5<<20)+" >>", "<< /Type /Pages /Kids [] >>"))
}

// many tiny text ops: text cap and time
func TestAtkTinyText(t *testing.T) {
	run(t, "tinytext", page1(bytes.Repeat([]byte("(a)Tj "), 10<<20), true))
}

// one huge literal string in one Tj
func TestAtkHugeString(t *testing.T) {
	c := append([]byte("BT ("), bytes.Repeat([]byte("a"), 60<<20)...)
	c = append(c, []byte(") Tj ET")...)
	run(t, "hugestring", page1(c, true))
}

// chained filters: ASCIIHex of a flate bomb
func TestAtkChained(t *testing.T) {
	inner := z(append([]byte("BT "), bytes.Repeat([]byte("(a)Tj "), 20<<20)...))
	hex := []byte(fmt.Sprintf("%X>", inner))
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream("/Filter [/ASCIIHexDecode /FlateDecode]", hex),
	)
	run(t, "chained", data)
}

// predictor bomb
func TestAtkPredictor(t *testing.T) {
	cols := 1 << 20
	row := make([]byte, cols+1)
	var raw bytes.Buffer
	for raw.Len() < 200<<20 {
		raw.Write(row)
	}
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream(fmt.Sprintf("/Filter /FlateDecode /DecodeParms << /Predictor 12 /Columns %d >>", cols), z(raw.Bytes())),
	)
	run(t, "predictor", data)
}

func TestAtkPredictorHugeColumns(t *testing.T) {
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream("/Filter /FlateDecode /DecodeParms << /Predictor 12 /Columns 2000000000 >>", z([]byte("x"))),
	)
	run(t, "predictor-cols", data)
}

// ToUnicode cmap: beginbfchar with a huge count and empty stack: CPU and memory without reads
func TestAtkCmapCount(t *testing.T) {
	cm := []byte("/CIDInit /ProcSet findresource begin begincmap 1 begincodespacerange <00> <FF> endcodespacerange 200000000 beginbfchar endbfchar endcmap")
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		stream("", []byte("BT /F1 1 Tf (abc) Tj ET")),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /ToUnicode 6 0 R >>",
		stream("", cm),
	)
	run(t, "cmap-count", data)
}

// ToUnicode cmap with many bfchar entries and a long text: linear scan per character, no reads
func TestAtkCmapScan(t *testing.T) {
	var cm bytes.Buffer
	cm.WriteString("begincmap 1 begincodespacerange <0000> <FFFF> endcodespacerange\n")
	const n = 60000
	for i := 0; i < n; i += 100 {
		cm.WriteString("100 beginbfchar\n")
		for j := i; j < i+100; j++ {
			fmt.Fprintf(&cm, "<%04X> <0041>\n", j+1)
		}
		cm.WriteString("endbfchar\n")
	}
	cm.WriteString("endcmap")
	// one Tj with 1 MB of code 0xFFFF (misses every bfchar)
	str := bytes.Repeat([]byte{0xFF}, 2<<20)
	content := fmt.Sprintf("BT /F1 1 Tf <%X> Tj ET", str)
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		stream("/Filter /FlateDecode", z([]byte(content))),
		"<< /Type /Font /Subtype /Type0 /BaseFont /X /Encoding /Identity-H /ToUnicode 6 0 R >>",
		stream("/Filter /FlateDecode", z(cm.Bytes())),
	)
	run(t, "cmap-scan", data)
}

// Length pointing at its own object
func TestAtkLengthSelf(t *testing.T) {
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		"<< /Length 4 0 R >>\nstream\nBT (x) Tj ET\nendstream",
	)
	run(t, "lengthself", data)
}

// many pages with a shared content stream: page cap and budget
func TestAtkManyPages(t *testing.T) {
	const n = 20000
	kids := strings.Repeat("3 0 R ", n)
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids ["+kids+"] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
		stream("/Filter /FlateDecode", z(bytes.Repeat([]byte("BT /F1 1 Tf (hello) Tj ET\n"), 4000))),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	)
	run(t, "manypages", data)
}

// ---- object streams ----

// buildObjStm writes a PDF 1.5: objects 1..len(objs), those with inStm[i] go into one object stream, the rest
// direct; an xref stream at the end. Streams cannot be in the object stream.
func buildObjStm(objs []string, inStm []bool, perStm int) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.5\n")
	n := len(objs)
	type ent struct {
		typ byte
		f2  uint32
		f3  uint16
	}
	ents := make([]ent, n+1)
	nextID := n + 1
	var stmIDs []int
	var cur []int
	flush := func() {
		if len(cur) == 0 {
			return
		}
		id := nextID
		nextID++
		var hdr, body bytes.Buffer
		for k, oid := range cur {
			fmt.Fprintf(&hdr, "%d %d ", oid+1, body.Len())
			body.WriteString(objs[oid])
			body.WriteString("\n")
			ents[oid+1] = ent{2, uint32(id), uint16(k)}
		}
		data := append(hdr.Bytes(), body.Bytes()...)
		stmIDs = append(stmIDs, id)
		ents = append(ents, ent{})
		off := b.Len()
		ents[id] = ent{1, uint32(off), 0}
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", id, stream(fmt.Sprintf("/Type /ObjStm /N %d /First %d /Filter /FlateDecode", len(cur), hdr.Len()), z(data)))
		cur = nil
	}
	for i, o := range objs {
		if inStm[i] {
			cur = append(cur, i)
			if len(cur) >= perStm {
				flush()
			}
			continue
		}
		ents[i+1] = ent{1, uint32(b.Len()), 0}
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	flush()
	xid := nextID
	ents = append(ents, ent{})
	xoff := b.Len()
	ents[xid] = ent{1, uint32(xoff), 0}
	var xs bytes.Buffer
	for i, e := range ents {
		if i == 0 {
			xs.Write([]byte{0, 0, 0, 0, 0, 0xff, 0xff})
			continue
		}
		xs.WriteByte(e.typ)
		binary.Write(&xs, binary.BigEndian, e.f2)
		binary.Write(&xs, binary.BigEndian, e.f3)
	}
	fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\nstartxref\n%d\n%%%%EOF\n", xid,
		stream(fmt.Sprintf("/Type /XRef /Size %d /W [1 4 2] /Root 1 0 R", len(ents)), xs.Bytes()), xoff)
	return b.Bytes()
}

// a normal multi page document with fonts, resources and pages in object streams
func legitObjStm(pages, perStm int) []byte {
	// ids: 1 catalog, 2 pages, 3 font, then per page: page, resources, content
	objs := []string{"<< /Type /Catalog /Pages 2 0 R >>", "", "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>"}
	in := []bool{true, true, true}
	var kids []string
	for p := 0; p < pages; p++ {
		pid := len(objs) + 1
		kids = append(kids, fmt.Sprintf("%d 0 R", pid))
		objs = append(objs, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources %d 0 R /Contents %d 0 R >>", pid+1, pid+2))
		objs = append(objs, "<< /Font << /F1 3 0 R >> /ProcSet [/PDF /Text] >>")
		objs = append(objs, stream("/Filter /FlateDecode", z([]byte(fmt.Sprintf("BT /F1 12 Tf 72 712 Td (Seite %d Text hier) Tj ET", p+1)))))
		in = append(in, true, true, false)
	}
	objs[1] = fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), pages)
	return buildObjStm(objs, in, perStm)
}

func TestAtkLegitObjStm(t *testing.T) {
	for _, c := range []struct{ pages, per int }{{50, 100}, {300, 100}, {300, 100000}, {1000, 100000}, {1000, 200}} {
		data := legitObjStm(c.pages, c.per)
		os.WriteFile(fmt.Sprintf("/tmp/rev2-pdfwork/legit_%d_%d.pdf", c.pages, c.per), data, 0o644)
		run(t, fmt.Sprintf("legit pages=%d perStm=%d", c.pages, c.per), data)
	}
}

// object stream bomb: one object deep in a huge object stream, referenced many times
func TestAtkObjStmBomb(t *testing.T) {
	objs := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>", stream("", []byte("BT (x) Tj ET"))}
	in := []bool{true, true, true, false}
	// pad the object stream with many big objects so the catalog is fine but later ones are deep
	for i := 0; i < 2000; i++ {
		objs = append(objs, "("+strings.Repeat("A", 50000)+")")
		in = append(in, true)
	}
	data := buildObjStm(objs, in, 100000)
	run(t, "objstm-bomb", data)
}

func TestAtkWriteSamples(t *testing.T) {
	os.WriteFile("/tmp/rev2-pdfwork/hello.pdf", helloPDF(), 0o644)
}

func maxrss() int64 {
	var ru syscall.Rusage
	syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return ru.Maxrss >> 10
}

// predictor 12 with one huge row: the row buffer is filled from zlib before the byte budget sees any byte
func TestAtkPredictorRowBomb(t *testing.T) {
	cols := 1 << 30
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, zlib.BestCompression)
	w.Write([]byte{2})
	chunk := make([]byte, 1<<20)
	for i := 0; i < cols>>20; i++ {
		w.Write(chunk)
	}
	w.Close()
	data := buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream(fmt.Sprintf("/Filter /FlateDecode /DecodeParms << /Predictor 12 /Columns %d >>", cols), b.Bytes()),
	)
	os.WriteFile("/tmp/rev2-pdfwork/predictor_rowbomb.pdf", data, 0o644)
	run(t, "predictor-rowbomb", data)
}

func TestAtkOrigBomb(t *testing.T) {
	run(t, "orig-bomb", page1(nil, false, ""))
	bomb := flate(200<<20, 'a', "BT ")
	run(t, "orig-bomb", buildPDF(
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /Contents 4 0 R >>",
		stream("/Filter /FlateDecode", bomb),
	))
}
