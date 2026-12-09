package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// The PDF sandbox: `<server binary> pdftext <size>` reads the PDF on stdin and writes its pages as JSON on
// stdout, under a hard memory limit; the parent kills it after pdfChildTimeout, caps what it reads back and
// runs at most pdfChildSlots at once. An out of memory in the child is its own death, not the server's.
const pdfChildArg = "pdftext"

var (
	pdfSandboxExe   atomic.Pointer[string]
	pdfChildMem     uint64 = 256 << 20 // RLIMIT_DATA of the child
	pdfChildTimeout        = 20 * time.Second
	pdfChildWait           = 60 * time.Second // longest wait for a free slot
	pdfChildMaxOut         = 6*pdfMaxText + 1<<20
	pdfSlots               = make(chan struct{}, 2)
	pdfChildMaxIn          = 128 << 20
	pdfChildEnv            = []string{"GOMAXPROCS=2"} // none of the server's secrets
)

// UsePDFSandbox makes PDFPages parse in child processes of exe (the running server binary, os.Executable),
// which must call RunPDFChild first thing in main.
func UsePDFSandbox(exe string) { pdfSandboxExe.Store(&exe) }

// RunPDFChild runs the child side when the arguments ask for it (`pdftext <size>`) and then exits;
// otherwise it returns at once.
func RunPDFChild() {
	if len(os.Args) < 3 || os.Args[1] != pdfChildArg {
		return
	}
	os.Exit(pdfChild(os.Args[2], os.Stdin, os.Stdout))
}

type pdfResult struct {
	Pages []string `json:"pages"`
	Error string   `json:"error,omitempty"`
	Limit bool     `json:"limit,omitempty"`
}

func pdfChild(size string, in io.Reader, out io.Writer) int {
	if raceEnabled {
		pdfChildMem = 1 << 40 // no limit: see raceEnabled
	}
	if mb, err := strconv.Atoi(os.Getenv("SCHOOL_PDF_CHILD_MEM_MB")); err == nil && mb > 0 { // tests; set by the parent only
		pdfChildMem = uint64(mb) << 20
	}
	// a race build (tests only, never deployed) cannot run under the limit; every other build refuses to
	// parse without it
	if err := limitChildMemory(pdfChildMem); err != nil && !raceEnabled {
		fmt.Fprintln(os.Stderr, "pdftext: memory limit:", err)
		return 3 // never parse without the limit
	}
	debug.SetMemoryLimit(int64(pdfChildMem) * 3 / 4) // GC hard before the rlimit kills
	n, err := strconv.Atoi(size)
	if err != nil || n < 0 || n > pdfChildMaxIn {
		fmt.Fprintln(os.Stderr, "pdftext: bad size")
		return 3
	}
	data := make([]byte, n) // exactly once: ReadAll would double its buffer on the way
	if _, err := io.ReadFull(in, data); err != nil {
		fmt.Fprintln(os.Stderr, "pdftext: reading the pdf:", err)
		return 3
	}
	pages, err := pdfPagesLocal(data)
	res := pdfResult{Pages: pages}
	if err != nil {
		res = pdfResult{Error: err.Error(), Limit: IsPDFLimit(err)}
	}
	w := bufio.NewWriter(out)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if enc.Encode(res) != nil || w.Flush() != nil {
		return 4
	}
	return 0
}

// pdfPagesChild runs one parse in a child process.
func pdfPagesChild(exe string, data []byte) ([]string, error) {
	if len(data) > pdfChildMaxIn {
		return nil, pdfLimitf("file larger than %d MB", pdfChildMaxIn>>20)
	}
	select {
	case pdfSlots <- struct{}{}:
		defer func() { <-pdfSlots }()
	case <-time.After(pdfChildWait):
		return nil, pdfLimitf("too many PDFs being read, try again")
	}
	ctx, cancel := context.WithTimeout(context.Background(), pdfChildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, pdfChildArg, strconv.Itoa(len(data)))
	cmd.Env = pdfChildEnv
	cmd.Stdin = bytes.NewReader(data)
	cmd.WaitDelay = 2 * time.Second
	setChildAttrs(cmd)
	var stderr bytes.Buffer
	cmd.Stderr = &capped{buf: &stderr, max: 4 << 10}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("pdf reader did not start: %v", err)
	}
	body, rerr := io.ReadAll(io.LimitReader(stdout, int64(pdfChildMaxOut)+1))
	tooMuch := len(body) > pdfChildMaxOut
	if tooMuch {
		cmd.Process.Kill()
	}
	werr := cmd.Wait()
	switch {
	case tooMuch:
		return nil, pdfLimitf("more than %d bytes of text", pdfChildMaxOut)
	case ctx.Err() != nil:
		return nil, pdfLimitf("time budget used up")
	case werr != nil:
		if strings.Contains(stderr.String(), "out of memory") {
			return nil, pdfLimitf("more than %d MB of memory", pdfChildMem>>20)
		}
		var ee *exec.ExitError
		if errors.As(werr, &ee) {
			return nil, pdfLimitf("the reader stopped (%v)", ee.ProcessState)
		}
		return nil, fmt.Errorf("pdf reader: %v", werr)
	case rerr != nil:
		return nil, fmt.Errorf("pdf reader: %v", rerr)
	}
	var res pdfResult
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("pdf reader: bad answer: %v", err)
	}
	if res.Error != "" || res.Limit {
		return nil, &pdfError{msg: res.Error, limit: res.Limit}
	}
	return res.Pages, nil
}

// capped keeps the first max bytes written to it and drops the rest.
type capped struct {
	buf *bytes.Buffer
	max int
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(room, len(p))])
	}
	return len(p), nil
}
