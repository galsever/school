package moodle

import (
	"github.com/galsever/school/server-go/internal/core"

	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ---- text of a file ------------------------------------------------------------------

var textExt = strings.Fields(".txt .md .csv .json .xml .yml .yaml .sql .java .kt .cs .py .js .ts .c .h .cpp .go .sh .css .tex .log .ini .toml .gradle .properties")

var images = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

var slideRe = regexp.MustCompile(`^ppt/slides/slide(\d+)\.xml$`)

// NoText says why a file has no text for the model.
type NoText struct{ Msg string }

func (e *NoText) Error() string { return e.Msg }

// officeText is the text runs of OOXML and ODF documents, one paragraph per line (ODF keeps text in <text:p>).
func officeText(data []byte, want func(string) bool, odf bool) (string, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", &NoText{"not a valid office file"}
	}
	var parts []*zip.File
	for _, f := range z.File {
		if want(f.Name) {
			parts = append(parts, f)
		}
	}
	key := func(n string) int {
		if g := slideRe.FindStringSubmatch(n); g != nil {
			i, _ := strconv.Atoi(g[1])
			return i
		}
		return 0
	}
	sort.SliceStable(parts, func(i, j int) bool { return key(parts[i].Name) < key(parts[j].Name) })
	var out strings.Builder
	for _, part := range parts {
		if g := slideRe.FindStringSubmatch(part.Name); g != nil {
			out.WriteString("--- slide " + g[1] + " ---\n")
		}
		rc, err := part.Open()
		if err != nil {
			return "", &NoText{"not a valid office file"}
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return "", &NoText{"not a valid office file"}
		}
		if err := xmlRuns(b, odf, &out); err != nil {
			return "", &NoText{"bad document xml"}
		}
	}
	return out.String(), nil
}

// xmlRuns walks the end events like ElementTree.iterparse: w:t / a:t text, tab, br, paragraph ends;
// ODF writes the whole text of each p or h (nested ones too) when it closes.
func xmlRuns(b []byte, odf bool, out *strings.Builder) error {
	dec := xml.NewDecoder(bytes.NewReader(b))
	var stack []string           // local names of open elements
	var texts []*strings.Builder // ODF: text of the open p/h elements
	var direct strings.Builder   // OOXML: text directly inside the innermost open t
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if len(stack) > 0 {
				return errors.New("unclosed element")
			}
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			stack = append(stack, t.Name.Local)
			if odf && (t.Name.Local == "p" || t.Name.Local == "h") {
				texts = append(texts, &strings.Builder{})
			}
			direct.Reset()
		case xml.CharData:
			if odf {
				for _, sb := range texts {
					sb.Write(t)
				}
			} else if len(stack) > 0 && stack[len(stack)-1] == "t" {
				direct.Write(t)
			}
		case xml.EndElement:
			tag := t.Name.Local
			stack = stack[:len(stack)-1]
			if odf {
				if tag == "p" || tag == "h" {
					sb := texts[len(texts)-1]
					texts = texts[:len(texts)-1]
					out.WriteString(sb.String() + "\n")
				}
				continue
			}
			switch tag {
			case "t":
				out.WriteString(direct.String())
			case "tab":
				out.WriteString("\t")
			case "br":
				out.WriteString("\n")
			case "p":
				out.WriteString("\n")
			}
			direct.Reset()
		}
	}
}

// suffix is Path(name).suffix.lower().
func suffix(name string) string {
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	i := strings.LastIndex(name, ".")
	if i <= 0 || i >= len(name)-1 {
		return ""
	}
	return strings.ToLower(name[i:])
}

// ExtractText is the plain text of a downloaded file for the model; *NoText when there is none.
func ExtractText(name, mime string, data []byte) (string, error) {
	ext := suffix(name)
	switch {
	case mime == "application/pdf" || ext == ".pdf":
		pages, err := core.PDFPages(data)
		if err != nil {
			return "", &NoText{"could not read the pdf: " + err.Error()}
		}
		var out strings.Builder
		any := false
		for i, p := range pages {
			p = strings.TrimSpace(p)
			any = any || p != ""
			out.WriteString("--- page " + strconv.Itoa(i+1) + " ---\n" + p + "\n")
		}
		if !any {
			return "", &NoText{"pdf has no text layer (scanned?)"}
		}
		return out.String(), nil
	case ext == ".docx":
		return officeText(data, func(n string) bool { return n == "word/document.xml" }, false)
	case ext == ".pptx":
		return officeText(data, slideRe.MatchString, false)
	case ext == ".odt" || ext == ".odp":
		return officeText(data, func(n string) bool { return n == "content.xml" }, true)
	case mime == "text/html" || ext == ".html" || ext == ".htm":
		return htmlText(decodeReplace(data)), nil
	case strings.HasPrefix(mime, "text/") || contains(textExt, ext) || mime == "application/json" || mime == "application/xml":
		return decodeReplace(data), nil
	}
	return "", &NoText{"no text extractor for this file type"}
}
