package tokens

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// RenderVectorPDF renders an SVG icon (paths using M/L/H/V/C/Z commands) into a
// deterministic PDF 1.4 vector asset suitable for Apple .xcassets template
// imagesets (Master Plan 15.1).
func RenderVectorPDF(width, height, strokeWidth float64, paths []string) ([]byte, error) {
	var stream bytes.Buffer
	fmt.Fprintf(&stream, "q\n0 G\n%s w\n1 J\n1 j\n", fmtNum(strokeWidth))
	for _, p := range paths {
		ops, err := svgPathToPDFOps(p, height)
		if err != nil {
			return nil, fmt.Errorf("convert path %q to PDF: %w", p, err)
		}
		stream.WriteString(ops)
	}
	stream.WriteString("Q\n")
	content := stream.Bytes()

	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	// 5 indirect objects: 1=Catalog, 2=Pages, 3=Page, 4=Contents, 5=Resources
	offsets := make([]int, 5)

	offsets[0] = pdf.Len()
	pdf.WriteString("1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n")

	offsets[1] = pdf.Len()
	pdf.WriteString("2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n")

	offsets[2] = pdf.Len()
	fmt.Fprintf(&pdf, "3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %s %s] /Resources 5 0 R /Contents 4 0 R >>\nendobj\n",
		fmtNum(width), fmtNum(height))

	offsets[3] = pdf.Len()
	fmt.Fprintf(&pdf, "4 0 obj\n<< /Length %d >>\nstream\n", len(content))
	pdf.Write(content)
	pdf.WriteString("endstream\nendobj\n")

	offsets[4] = pdf.Len()
	pdf.WriteString("5 0 obj\n<< >>\nendobj\n")

	xrefOffset := pdf.Len()
	pdf.WriteString("xref\n0 6\n")
	pdf.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size 6 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOffset)
	return pdf.Bytes(), nil
}

func svgPathToPDFOps(d string, height float64) (string, error) {
	toks := tokenizeSVGPath(d)
	var b strings.Builder
	var curX, curY, startX, startY float64
	var cmd byte
	hasPath := false

	nextFloat := func(idx *int) (float64, error) {
		if *idx >= len(toks) {
			return 0, fmt.Errorf("unexpected end of path after %c", cmd)
		}
		v, err := strconv.ParseFloat(toks[*idx], 64)
		if err != nil {
			return 0, fmt.Errorf("invalid number %q: %w", toks[*idx], err)
		}
		*idx++
		return v, nil
	}

	flipY := func(y float64) float64 { return height - y }

	for i := 0; i < len(toks); {
		t := toks[i]
		if len(t) == 1 && isSVGCommand(t[0]) {
			cmd = t[0]
			i++
			if cmd == 'Z' || cmd == 'z' {
				b.WriteString("h\n")
				curX, curY = startX, startY
				continue
			}
		}
		if cmd == 0 {
			return "", fmt.Errorf("path must start with a command, got %q", t)
		}
		switch cmd {
		case 'M', 'm':
			x, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			y, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			if cmd == 'm' {
				x += curX
				y += curY
			}
			curX, curY = x, y
			startX, startY = x, y
			fmt.Fprintf(&b, "%s %s m\n", fmtNum(curX), fmtNum(flipY(curY)))
			hasPath = true
			// Subsequent coordinate pairs after M/m are implicit L/l.
			if cmd == 'M' {
				cmd = 'L'
			} else {
				cmd = 'l'
			}
		case 'L', 'l':
			x, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			y, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			if cmd == 'l' {
				x += curX
				y += curY
			}
			curX, curY = x, y
			fmt.Fprintf(&b, "%s %s l\n", fmtNum(curX), fmtNum(flipY(curY)))
		case 'H', 'h':
			x, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			if cmd == 'h' {
				x += curX
			}
			curX = x
			fmt.Fprintf(&b, "%s %s l\n", fmtNum(curX), fmtNum(flipY(curY)))
		case 'V', 'v':
			y, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			if cmd == 'v' {
				y += curY
			}
			curY = y
			fmt.Fprintf(&b, "%s %s l\n", fmtNum(curX), fmtNum(flipY(curY)))
		case 'C', 'c':
			x1, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			y1, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			x2, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			y2, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			x, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			y, err := nextFloat(&i)
			if err != nil {
				return "", err
			}
			if cmd == 'c' {
				x1 += curX
				y1 += curY
				x2 += curX
				y2 += curY
				x += curX
				y += curY
			}
			curX, curY = x, y
			fmt.Fprintf(&b, "%s %s %s %s %s %s c\n",
				fmtNum(x1), fmtNum(flipY(y1)),
				fmtNum(x2), fmtNum(flipY(y2)),
				fmtNum(x), fmtNum(flipY(y)))
		default:
			return "", fmt.Errorf("unsupported SVG path command %c (use M/L/H/V/C/Z)", cmd)
		}
	}
	if hasPath {
		b.WriteString("S\n")
	}
	return b.String(), nil
}

func isSVGCommand(c byte) bool {
	switch c {
	case 'M', 'm', 'L', 'l', 'H', 'h', 'V', 'v', 'C', 'c', 'Z', 'z':
		return true
	default:
		return false
	}
}

func tokenizeSVGPath(d string) []string {
	var toks []string
	for i := 0; i < len(d); {
		c := d[i]
		if c == ',' || unicode.IsSpace(rune(c)) {
			i++
			continue
		}
		if isSVGCommand(c) {
			toks = append(toks, string(c))
			i++
			continue
		}
		start := i
		if c == '-' || c == '+' {
			i++
		}
		seenDot := false
		for i < len(d) {
			ch := d[i]
			if ch >= '0' && ch <= '9' {
				i++
				continue
			}
			if ch == '.' && !seenDot {
				seenDot = true
				i++
				continue
			}
			break
		}
		if i == start {
			// Skip unknown separator to avoid infinite loop.
			i++
			continue
		}
		toks = append(toks, d[start:i])
	}
	return toks
}
