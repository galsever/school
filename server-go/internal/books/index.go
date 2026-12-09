package books

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/galsever/school/server-go/internal/core"
	_ "modernc.org/sqlite"
)

// Snippet marks (brackets occur in book text).
const (
	MarkOn  = "\x02"
	MarkOff = "\x03"
)

// Same schema and tokenizer as books.py, so Python and Go share DATA_DIR/books/books.db.
const schema = `
CREATE TABLE IF NOT EXISTS page (book INTEGER, n INTEGER, label TEXT, runs TEXT, text TEXT, PRIMARY KEY (book, n));
CREATE VIRTUAL TABLE IF NOT EXISTS page_fts USING fts5(text, book UNINDEXED, n UNINDEXED, tokenize='unicode61 remove_diacritics 2');
`

func (b *Books) index() (*sql.DB, error) {
	b.dbMu.Lock()
	defer b.dbMu.Unlock()
	if b.db != nil {
		return b.db, nil
	}
	if err := os.MkdirAll(b.root, 0o755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(b.root, "books.db")+"?_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	b.db = db
	return db, nil
}

// TextPage is one page for the index: viewer page n, printed label, runs in SVG coordinates.
type TextPage struct {
	N     int
	Label string
	Runs  []Run
}

// runsJSON is json.dumps(runs, ensure_ascii=False).
func runsJSON(runs []Run) string {
	out := make([]any, len(runs))
	for i, r := range runs {
		out[i] = []any{core.PyFloat(r.X), core.PyFloat(r.Top), core.PyFloat(r.W), core.PyFloat(r.H), r.T}
	}
	return core.PyJSON(out)
}

func (b *Books) deleteText(db *sql.DB, id int) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM page WHERE book=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM page_fts WHERE book=?", id); err != nil {
		return err
	}
	return tx.Commit()
}

// StoreText replaces the text of a book; nothing when ctx (the download) was cancelled, e.g. by Remove.
func (b *Books) StoreText(ctx context.Context, id int, pages []TextPage) error {
	b.textMu.Lock()
	defer b.textMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	db, err := b.index()
	if err != nil {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec("DELETE FROM page WHERE book=?", id); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM page_fts WHERE book=?", id); err != nil {
		return err
	}
	for _, p := range pages {
		text := PageText(p.Runs)
		if _, err := tx.Exec("INSERT INTO page VALUES (?,?,?,?,?)", id, p.N, p.Label, runsJSON(p.Runs), text); err != nil {
			return err
		}
		if pyStrip(text) != "" {
			if _, err := tx.Exec("INSERT INTO page_fts (text, book, n) VALUES (?,?,?)", text, id, p.N); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// Runs of a page as stored (JSON array, "[]" when none).
func (b *Books) Runs(id, n int) (json.RawMessage, error) {
	db, err := b.index()
	if err != nil {
		return nil, err
	}
	var raw string
	err = db.QueryRow("SELECT runs FROM page WHERE book=? AND n=?", id, n).Scan(&raw)
	if err == sql.ErrNoRows {
		return json.RawMessage("[]"), nil
	}
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if json.Compact(&buf, []byte(raw)) != nil {
		return nil, fmt.Errorf("page %d of book %d: bad runs", n, id)
	}
	return json.RawMessage(buf.Bytes()), nil
}

// PageRow is (n, label, text) of a page.
type PageRow struct {
	N     int
	Label string
	Text  string
}

// Texts of pages first..last in order.
func (b *Books) Texts(id, first, last int) ([]PageRow, error) {
	db, err := b.index()
	if err != nil {
		return nil, err
	}
	rows, err := db.Query("SELECT n, label, text FROM page WHERE book=? AND n BETWEEN ? AND ? ORDER BY n", id, first, last)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PageRow
	for rows.Next() {
		var p PageRow
		var label, text sql.NullString
		if err := rows.Scan(&p.N, &label, &text); err != nil {
			return nil, err
		}
		p.Label, p.Text = label.String, text.String
		out = append(out, p)
	}
	return out, rows.Err()
}

var reWord = regexp.MustCompile(`[\p{L}\p{N}_]+`)

// FTSQuery makes every word a prefix; ß and ss find each other. AND OR NOT are words, not operators.
func FTSQuery(q string) string {
	words := reWord.FindAllString(q, -1)
	if len(words) > 12 {
		words = words[:12]
	}
	var parts []string
	for _, w := range words {
		set := map[string]bool{w: true, strings.ReplaceAll(w, "ß", "ss"): true, strings.ReplaceAll(w, "ss", "ß"): true}
		vs := make([]string, 0, len(set))
		for v := range set {
			vs = append(vs, v)
		}
		sort.Strings(vs)
		alt := make([]string, len(vs))
		for i, v := range vs {
			alt[i] = `"` + v + `"*`
		}
		s := strings.Join(alt, " OR ")
		if len(vs) > 1 {
			s = "(" + s + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " AND ")
}

// Hit is one search hit; Snippet marks words with MarkOn / MarkOff.
type Hit struct {
	Book    int    `json:"book"`
	Page    int    `json:"page"`
	Label   string `json:"label"`
	Snippet string `json:"snippet"`
}

// Search the index; with book that book in page order, else the best over all books.
func (b *Books) Search(q string, book, limit int) []Hit {
	query := FTSQuery(q)
	if query == "" {
		return []Hit{}
	}
	db, err := b.index()
	if err != nil {
		b.log.Error("books: index", "err", err)
		return []Hit{}
	}
	s := "SELECT f.book, f.n, p.label, snippet(page_fts, 0, '" + MarkOn + "', '" + MarkOff + "', '…', 14) FROM page_fts f " +
		"JOIN page p ON p.book = f.book AND p.n = f.n WHERE page_fts MATCH ?"
	args := []any{query}
	if book != 0 {
		s += " AND f.book = ?"
		args = append(args, book)
		s += " ORDER BY f.n LIMIT ?"
	} else {
		s += " ORDER BY bm25(page_fts) LIMIT ?"
	}
	args = append(args, limit)
	rows, err := db.Query(s, args...)
	if err != nil {
		return []Hit{}
	}
	defer rows.Close()
	out := []Hit{}
	for rows.Next() {
		var h Hit
		var label, snip sql.NullString
		if rows.Scan(&h.Book, &h.Page, &label, &snip) != nil {
			return []Hit{}
		}
		h.Label, h.Snippet = label.String, collapseSpace(snip.String)
		out = append(out, h)
	}
	if rows.Err() != nil {
		return []Hit{}
	}
	return out
}

// collapseSpace is re.sub(r"\s+", " ", s).
func collapseSpace(s string) string {
	var b strings.Builder
	in := false
	for _, r := range s {
		if pySpace(r) {
			if !in {
				b.WriteByte(' ')
			}
			in = true
			continue
		}
		in = false
		b.WriteRune(r)
	}
	return b.String()
}
