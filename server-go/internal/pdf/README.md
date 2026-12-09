Fork of github.com/ledongthuc/pdf (BSD, see LICENSE) at e8918f005efa, hardened for untrusted files in limits.go:
decompressed byte budget, deadline, text cap, page tree walk with loop detection, loop guards for the xref Prev
chain, object stream Extends and Reader.Page; hard caps on token size, array and dictionary items, operand stack
depth, CMap entries (bfchar is a map), PNG predictor /Columns, xref size and indirect object nesting; object
streams are inflated once per Reader; fonts are cached per font object (FontCache), not by resource name.
The server runs it in a child process with its own memory limit (internal/core/pdfchild.go).
