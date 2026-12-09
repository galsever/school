// Hardening for untrusted files, added to the fork of github.com/ledongthuc/pdf (see README.md):
// a budget of decompressed stream bytes, a wall clock deadline, a cap on extracted text and a page tree
// walk with loop detection.

package pdf

import (
	"errors"
	"fmt"
	"io"
	"time"
)

// Limits bound the work on one untrusted file. Zero values mean no limit.
type Limits struct {
	MaxStreamBytes int64     // decompressed stream bytes over the whole file (content, fonts, object streams)
	MaxText        int       // bytes of text GetPlainText produces over the whole file; more is cut off
	Deadline       time.Time // after it every read fails
}

// Hard caps on the structure of one file, applied with and without Limits.
const (
	maxTokenBytes  = 16 << 20  // one string, name or keyword token
	maxArrayItems  = 1_000_000 // items of one array
	maxDictItems   = 100_000   // keys of one dictionary
	maxStackDepth  = 100_000   // operands on the content stream / CMap stack
	maxCmapEntries = 200_000   // codespace, bfchar and bfrange entries of one CMap
	maxColumns     = 1 << 20   // /Columns of a PNG predictor (bytes per row)
	maxXrefEntries = 2_000_000 // objects in the cross-reference table
	maxBadOperands = 1000      // unreadable operands in one content stream or CMap
)

// ErrLimit is wrapped by the errors of a file that broke its Limits.
var ErrLimit = errors.New("pdf too large or too complex to read")

type limiter struct {
	Limits
	streamBytes int64
	text        int
	err         error // first broken limit, sticky
}

func (l *limiter) fail(format string, args ...any) error {
	if l.err == nil {
		l.err = fmt.Errorf("%w: "+format, append([]any{ErrLimit}, args...)...)
	}
	return l.err
}

func (l *limiter) check() error {
	if l.err != nil {
		return l.err
	}
	if !l.Deadline.IsZero() && time.Now().After(l.Deadline) {
		return l.fail("time budget used up")
	}
	return nil
}

// limitedReaderAt checks the deadline on every read of the raw file.
type limitedReaderAt struct {
	r io.ReaderAt
	l *limiter
}

func (x limitedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if err := x.l.check(); err != nil {
		return 0, err
	}
	return x.r.ReadAt(p, off)
}

// limitedReader counts decompressed stream bytes against the budget.
type limitedReader struct {
	r io.Reader
	l *limiter
}

func (x limitedReader) Read(p []byte) (int, error) {
	if err := x.l.check(); err != nil {
		return 0, err
	}
	n, err := x.r.Read(p)
	x.l.streamBytes += int64(n)
	if x.l.MaxStreamBytes > 0 && x.l.streamBytes > x.l.MaxStreamBytes {
		return 0, x.l.fail("more than %d decompressed bytes", x.l.MaxStreamBytes)
	}
	return n, err
}

// NewReaderLimited is NewReader with limits for an untrusted file.
func NewReaderLimited(f io.ReaderAt, size int64, lim Limits) (*Reader, error) {
	l := &limiter{Limits: lim}
	r, err := newReader(limitedReaderAt{f, l}, size, nil, l)
	if err != nil && l.err != nil {
		return nil, l.err
	}
	return r, err
}

// LimitErr is the first limit the file broke (nil when none).
func (r *Reader) LimitErr() error {
	if r == nil || r.lim == nil {
		return nil
	}
	return r.lim.err
}

// errTextFull stops GetPlainText when MaxText is reached; the text so far is kept.
var errTextFull = errors.New("text limit reached")

// addText reports how much of n more text bytes fit into MaxText.
func (r *Reader) addText(n int) int {
	if r == nil || r.lim == nil || r.lim.MaxText <= 0 {
		return n
	}
	room := r.lim.MaxText - r.lim.text
	if room < 0 {
		room = 0
	}
	if n > room {
		n = room
	}
	r.lim.text += n
	return n
}

// Pages walks the page tree once, in order, and returns at most max pages (max <= 0: all). A loop in the tree,
// a tree deeper than 64 levels or more than 100000 tree nodes is an error.
func (r *Reader) Pages(max int) (pages []Page, err error) {
	defer func() {
		if x := recover(); x != nil {
			if e := r.LimitErr(); e != nil {
				err = e
			} else {
				err = fmt.Errorf("malformed PDF: %v", x)
			}
		}
	}()
	type frame struct {
		node Value
		kids Value // resolved once: an indirect Kids array is parsed again on every Key call
		next int
	}
	root := r.Trailer().Key("Root").Key("Pages")
	if root.Kind() != Dict {
		return nil, nil
	}
	onPath := map[objptr]bool{}
	nodes := 0
	stack := []frame{{node: root, kids: root.Key("Kids")}}
	onPath[root.ptr] = true
	for len(stack) > 0 {
		if err := r.checkLimit(); err != nil {
			return pages, err
		}
		top := &stack[len(stack)-1]
		kids := top.kids
		if top.next >= kids.Len() {
			delete(onPath, top.node.ptr)
			stack = stack[:len(stack)-1]
			continue
		}
		kid := kids.Index(top.next)
		top.next++
		if nodes++; nodes > 100000 {
			return pages, fmt.Errorf("malformed PDF: page tree too large")
		}
		switch kid.Key("Type").Name() {
		case "Pages":
			if kid.ptr != (objptr{}) && onPath[kid.ptr] {
				return pages, fmt.Errorf("malformed PDF: loop in the page tree")
			}
			if len(stack) >= 64 {
				return pages, fmt.Errorf("malformed PDF: page tree too deep")
			}
			onPath[kid.ptr] = true
			stack = append(stack, frame{node: kid, kids: kid.Key("Kids")})
		case "Page":
			pages = append(pages, Page{kid})
			if max > 0 && len(pages) >= max {
				return pages, nil
			}
		}
	}
	return pages, nil
}

func (r *Reader) checkLimit() error {
	if r.lim == nil {
		return nil
	}
	return r.lim.check()
}

// limitErr records a broken structural cap: with Limits it becomes the file's sticky limit error, without it
// is a plain parse error. Either way it panics like the other parse errors.
func limitErr(l *limiter, format string, args ...any) {
	if l != nil {
		panic(l.fail(format, args...))
	}
	panic(fmt.Errorf("malformed PDF: "+format, args...))
}

// limits is the limiter of the file (nil without Limits).
func (r *Reader) limits() *limiter {
	if r == nil {
		return nil
	}
	return r.lim
}
