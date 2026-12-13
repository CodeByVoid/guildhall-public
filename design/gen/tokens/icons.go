package tokens

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// IconCatalog holds the parsed icon manifest and SVG vector paths from
// design/icons/.
type IconCatalog struct {
	Version     string
	ViewBox     string
	Width       float64
	Height      float64
	StrokeWidth float64
	Icons       []IconDef
}

// IconDef describes one icon from design/icons/icons.json and its SVG paths.
type IconDef struct {
	Name     string
	File     string
	Category string
	SFSymbol string
	Paths    []string
}

type iconManifestFile struct {
	Version     string              `json:"version"`
	ViewBox     string              `json:"viewBox"`
	StrokeWidth float64             `json:"strokeWidth"`
	Icons       []iconManifestEntry `json:"icons"`
}

type iconManifestEntry struct {
	Name     string `json:"name"`
	File     string `json:"file"`
	Category string `json:"category"`
	SFSymbol string `json:"sfSymbol"`
}

// LoadIcons reads design/icons/icons.json and validates every SVG file in
// iconsDir (bijective match: no missing files and no uncatalogued SVGs).
func LoadIcons(iconsDir string) (*IconCatalog, error) {
	manifestPath := filepath.Join(iconsDir, "icons.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read icon manifest %s: %w", manifestPath, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var mf iconManifestFile
	if err := dec.Decode(&mf); err != nil {
		return nil, fmt.Errorf("decode icon manifest %s: %w", manifestPath, err)
	}
	if mf.ViewBox == "" {
		return nil, fmt.Errorf("icon manifest missing viewBox")
	}
	vbParts := strings.Fields(mf.ViewBox)
	if len(vbParts) != 4 {
		return nil, fmt.Errorf("icon manifest invalid viewBox %q", mf.ViewBox)
	}
	w, err := strconv.ParseFloat(vbParts[2], 64)
	if err != nil || w <= 0 {
		return nil, fmt.Errorf("icon manifest invalid viewBox width in %q", mf.ViewBox)
	}
	h, err := strconv.ParseFloat(vbParts[3], 64)
	if err != nil || h <= 0 {
		return nil, fmt.Errorf("icon manifest invalid viewBox height in %q", mf.ViewBox)
	}
	if mf.StrokeWidth <= 0 {
		return nil, fmt.Errorf("icon manifest strokeWidth must be > 0")
	}
	if len(mf.Icons) == 0 {
		return nil, fmt.Errorf("icon manifest contains no icons")
	}

	// Ensure every *.svg on disk is accounted for in icons.json.
	entries, err := os.ReadDir(iconsDir)
	if err != nil {
		return nil, fmt.Errorf("read icons dir %s: %w", iconsDir, err)
	}
	diskSVGs := make(map[string]bool)
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".svg") {
			diskSVGs[ent.Name()] = true
		}
	}

	seenNames := make(map[string]bool, len(mf.Icons))
	seenFiles := make(map[string]bool, len(mf.Icons))
	icons := make([]IconDef, 0, len(mf.Icons))
	for _, entry := range mf.Icons {
		if entry.Name == "" || entry.File == "" {
			return nil, fmt.Errorf("icon entry missing name or file")
		}
		if seenNames[entry.Name] {
			return nil, fmt.Errorf("duplicate icon name %q", entry.Name)
		}
		if seenFiles[entry.File] {
			return nil, fmt.Errorf("duplicate icon file %q", entry.File)
		}
		seenNames[entry.Name] = true
		seenFiles[entry.File] = true

		svgPath := filepath.Join(iconsDir, entry.File)
		svgBytes, err := os.ReadFile(svgPath)
		if err != nil {
			return nil, fmt.Errorf("read icon svg %s: %w", svgPath, err)
		}
		paths, err := extractSVGPaths(svgBytes, mf.ViewBox)
		if err != nil {
			return nil, fmt.Errorf("parse icon svg %s: %w", svgPath, err)
		}
		icons = append(icons, IconDef{
			Name:     entry.Name,
			File:     entry.File,
			Category: entry.Category,
			SFSymbol: entry.SFSymbol,
			Paths:    paths,
		})
	}

	var uncatalogued []string
	for fname := range diskSVGs {
		if !seenFiles[fname] {
			uncatalogued = append(uncatalogued, fname)
		}
	}
	if len(uncatalogued) > 0 {
		sort.Strings(uncatalogued)
		return nil, fmt.Errorf("SVG file(s) missing from icons.json: %s", strings.Join(uncatalogued, ", "))
	}

	sort.Slice(icons, func(i, j int) bool {
		return icons[i].Name < icons[j].Name
	})

	return &IconCatalog{
		Version:     mf.Version,
		ViewBox:     mf.ViewBox,
		Width:       w,
		Height:      h,
		StrokeWidth: mf.StrokeWidth,
		Icons:       icons,
	}, nil
}

func extractSVGPaths(svgData []byte, expectedViewBox string) ([]string, error) {
	dec := xml.NewDecoder(bytes.NewReader(svgData))
	var paths []string
	sawSVG := false
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("invalid xml: %w", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "svg":
			sawSVG = true
			if vb := attrVal(se.Attr, "viewBox"); vb != expectedViewBox {
				return nil, fmt.Errorf("viewBox %q != expected %q", vb, expectedViewBox)
			}
		case "path":
			d := strings.TrimSpace(attrVal(se.Attr, "d"))
			if d == "" {
				return nil, fmt.Errorf("<path> missing d attribute")
			}
			paths = append(paths, d)
		case "line":
			x1, y1, x2, y2 := attrVal(se.Attr, "x1"), attrVal(se.Attr, "y1"), attrVal(se.Attr, "x2"), attrVal(se.Attr, "y2")
			paths = append(paths, fmt.Sprintf("M %s %s L %s %s", x1, y1, x2, y2))
		case "rect":
			d, err := rectToPath(se.Attr)
			if err != nil {
				return nil, err
			}
			paths = append(paths, d)
		case "circle":
			d, err := circleToPath(se.Attr)
			if err != nil {
				return nil, err
			}
			paths = append(paths, d)
		}
	}
	if !sawSVG {
		return nil, fmt.Errorf("missing root <svg> element")
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("svg contains no vector paths")
	}
	return paths, nil
}

func attrVal(attrs []xml.Attr, name string) string {
	for _, a := range attrs {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

func parseOptFloat(attrs []xml.Attr, name string) (float64, error) {
	v := attrVal(attrs, name)
	if v == "" {
		return 0, nil
	}
	return strconv.ParseFloat(v, 64)
}

func rectToPath(attrs []xml.Attr) (string, error) {
	x, err := parseOptFloat(attrs, "x")
	if err != nil {
		return "", err
	}
	y, err := parseOptFloat(attrs, "y")
	if err != nil {
		return "", err
	}
	w, err := parseOptFloat(attrs, "width")
	if err != nil {
		return "", err
	}
	h, err := parseOptFloat(attrs, "height")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("M %s %s L %s %s L %s %s L %s %s Z",
		fmtNum(x), fmtNum(y), fmtNum(x+w), fmtNum(y), fmtNum(x+w), fmtNum(y+h), fmtNum(x), fmtNum(y+h)), nil
}

func circleToPath(attrs []xml.Attr) (string, error) {
	cx, err := parseOptFloat(attrs, "cx")
	if err != nil {
		return "", err
	}
	cy, err := parseOptFloat(attrs, "cy")
	if err != nil {
		return "", err
	}
	r, err := parseOptFloat(attrs, "r")
	if err != nil {
		return "", err
	}
	k := r * 0.55228475
	return fmt.Sprintf("M %s %s C %s %s %s %s %s %s C %s %s %s %s %s %s C %s %s %s %s %s %s C %s %s %s %s %s %s Z",
		fmtNum(cx), fmtNum(cy-r),
		fmtNum(cx+k), fmtNum(cy-r), fmtNum(cx+r), fmtNum(cy-k), fmtNum(cx+r), fmtNum(cy),
		fmtNum(cx+r), fmtNum(cy+k), fmtNum(cx+k), fmtNum(cy+r), fmtNum(cx), fmtNum(cy+r),
		fmtNum(cx-k), fmtNum(cy+r), fmtNum(cx-r), fmtNum(cy+k), fmtNum(cx-r), fmtNum(cy),
		fmtNum(cx-r), fmtNum(cy-k), fmtNum(cx-k), fmtNum(cy-r), fmtNum(cx), fmtNum(cy-r),
	), nil
}

func fmtNum(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "-0" || s == "" {
		return "0"
	}
	return s
}
