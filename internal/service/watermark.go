package service

import (
	"fmt"
	"image"
	"image/color"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

const (
	defaultWatermarkFontPath  = "public/static/pang_men_zheng_dao_biao_ti_ti_3.0.ttf"
	defaultWatermarkFontSize  = 24
	maxWatermarkFontSize      = 512
	maxWatermarkFontFileBytes = 32 << 20
)

var defaultWatermarkColor = color.NRGBA{R: 255, G: 255, B: 255, A: 180}

type cachedWatermarkFont struct {
	modTime time.Time
	size    int64
	font    *opentype.Font
}

var (
	watermarkFontMu    sync.Mutex
	watermarkFontCache = make(map[string]cachedWatermarkFont)
)

// parseWatermarkColor parses CSS hex (#rgb, #rgba, #rrggbb, #rrggbbaa),
// rgb(...), rgba(...), or comma-separated r,g,b[,a] strings into straight-alpha NRGBA.
func parseWatermarkColor(raw string) color.NRGBA {
	s := strings.TrimSpace(raw)
	if s == "" {
		return defaultWatermarkColor
	}

	if strings.HasPrefix(s, "#") {
		if clr, ok := parseHexColor(s[1:]); ok {
			return clr
		}
		return defaultWatermarkColor
	}

	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "rgba(") && strings.HasSuffix(lower, ")"):
		if clr, ok := parseCommaColor(s[5:len(s)-1], true); ok {
			return clr
		}
	case strings.HasPrefix(lower, "rgb(") && strings.HasSuffix(lower, ")"):
		if clr, ok := parseCommaColor(s[4:len(s)-1], false); ok {
			return clr
		}
	default:
		if clr, ok := parseCommaColor(s, false); ok {
			return clr
		}
		if clr, ok := parseCommaColor(s, true); ok {
			return clr
		}
	}
	return defaultWatermarkColor
}

func parseHexColor(hexStr string) (color.NRGBA, bool) {
	switch len(hexStr) {
	case 3, 4:
		vals := make([]uint8, len(hexStr))
		for i := range len(hexStr) {
			v, err := strconv.ParseUint(hexStr[i:i+1], 16, 8)
			if err != nil {
				return color.NRGBA{}, false
			}
			vals[i] = uint8(v * 17)
		}
		a := uint8(255)
		if len(vals) == 4 {
			a = vals[3]
		}
		return color.NRGBA{R: vals[0], G: vals[1], B: vals[2], A: a}, true
	case 6, 8:
		vals := make([]uint8, len(hexStr)/2)
		for i := range len(vals) {
			v, err := strconv.ParseUint(hexStr[i*2:i*2+2], 16, 8)
			if err != nil {
				return color.NRGBA{}, false
			}
			vals[i] = uint8(v)
		}
		a := uint8(255)
		if len(vals) == 4 {
			a = vals[3]
		}
		return color.NRGBA{R: vals[0], G: vals[1], B: vals[2], A: a}, true
	default:
		return color.NRGBA{}, false
	}
}

func parseCommaColor(inner string, withAlpha bool) (color.NRGBA, bool) {
	parts := strings.Split(inner, ",")
	wantParts := 3
	if withAlpha {
		wantParts = 4
	}
	if len(parts) != wantParts {
		return color.NRGBA{}, false
	}

	var rgb [3]uint8
	for i := range 3 {
		v, err := strconv.Atoi(strings.TrimSpace(parts[i]))
		if err != nil || v < 0 || v > 255 {
			return color.NRGBA{}, false
		}
		rgb[i] = uint8(v)
	}

	alpha := uint8(255)
	if withAlpha {
		aStr := strings.TrimSpace(parts[3])
		aVal, err := strconv.ParseFloat(aStr, 64)
		if err != nil || math.IsNaN(aVal) || aVal < 0 || aVal > 255 {
			return color.NRGBA{}, false
		}
		if aVal <= 1 {
			alpha = uint8(math.Round(aVal * 255))
		} else {
			alpha = uint8(math.Round(aVal))
		}
	}
	return color.NRGBA{R: rgb[0], G: rgb[1], B: rgb[2], A: alpha}, true
}

func resolveWatermarkFontCandidates(configured string) []string {
	candidates := make([]string, 0, 3)
	trimmed := strings.TrimSpace(configured)
	if trimmed != "" {
		candidates = append(candidates, trimmed)
		if strings.HasPrefix(trimmed, "/") {
			candidates = append(candidates, filepath.Join(".", strings.TrimLeft(trimmed, "/")))
		}
	}
	candidates = append(candidates, defaultWatermarkFontPath)
	return candidates
}

func loadWatermarkFont(configured string) (*opentype.Font, error) {
	var lastErr error
	for _, candidate := range resolveWatermarkFontCandidates(configured) {
		absPath, err := filepath.Abs(candidate)
		if err != nil {
			lastErr = err
			continue
		}
		info, err := os.Stat(absPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxWatermarkFontFileBytes {
			if err != nil {
				lastErr = err
			}
			continue
		}

		watermarkFontMu.Lock()
		cached, ok := watermarkFontCache[absPath]
		watermarkFontMu.Unlock()
		if ok && cached.size == info.Size() && cached.modTime.Equal(info.ModTime()) {
			return cached.font, nil
		}

		data, err := os.ReadFile(absPath)
		if err != nil {
			lastErr = err
			continue
		}
		parsed, err := opentype.Parse(data)
		if err != nil {
			lastErr = err
			continue
		}

		watermarkFontMu.Lock()
		watermarkFontCache[absPath] = cachedWatermarkFont{
			modTime: info.ModTime(),
			size:    info.Size(),
			font:    parsed,
		}
		watermarkFontMu.Unlock()
		return parsed, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no usable watermark font found")
	}
	return nil, lastErr
}

// createTextWatermark renders watermark text using the configured or bundled
// TrueType/OpenType font, falling back to basicfont.Face7x13 if no font file exists.
func createTextWatermark(text string, fontSize int, fontPath string, clr color.NRGBA) image.Image {
	if fontSize <= 0 {
		fontSize = defaultWatermarkFontSize
	}
	if fontSize > maxWatermarkFontSize {
		fontSize = maxWatermarkFontSize
	}

	if ttf, err := loadWatermarkFont(fontPath); err == nil {
		face, faceErr := opentype.NewFace(ttf, &opentype.FaceOptions{
			Size:    float64(fontSize),
			DPI:     72,
			Hinting: font.HintingFull,
		})
		if faceErr == nil {
			defer face.Close()
			return renderTextWithFace(text, face, clr, max(8, fontSize/3))
		}
		log.Printf("[Watermark] failed to create font face: %v", faceErr)
	}

	rendered := renderTextWithFace(text, basicfont.Face7x13, clr, 4)
	if fontSize > 13 {
		scale := float64(fontSize) / 13.0
		w := max(1, int(math.Round(float64(rendered.Bounds().Dx())*scale)))
		h := max(1, int(math.Round(float64(rendered.Bounds().Dy())*scale)))
		scaled := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.BiLinear.Scale(scaled, scaled.Bounds(), rendered, rendered.Bounds(), draw.Src, nil)
		return scaled
	}
	return rendered
}

func renderTextWithFace(text string, face font.Face, clr color.NRGBA, pad int) *image.RGBA {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	metrics := face.Metrics()
	lineHeight := max(1, metrics.Height.Ceil())

	measurer := font.Drawer{Face: face}
	minX := 0
	maxX := 0
	minY := 0
	maxY := 0
	hasBounds := false

	for i, line := range lines {
		bounds, advance := measurer.BoundString(line)
		lineTop := i * lineHeight
		lx0 := bounds.Min.X.Floor()
		lx1 := max(bounds.Max.X.Ceil(), advance.Ceil())
		ly0 := lineTop + bounds.Min.Y.Floor()
		ly1 := lineTop + bounds.Max.Y.Ceil()
		if !hasBounds {
			minX, maxX, minY, maxY = lx0, lx1, ly0, ly1
			hasBounds = true
		} else {
			minX = min(minX, lx0)
			maxX = max(maxX, lx1)
			minY = min(minY, ly0)
			maxY = max(maxY, ly1)
		}
	}

	width := max(1, maxX-minX) + pad*2
	height := max(1, maxY-minY) + pad*2
	img := image.NewRGBA(image.Rect(0, 0, width, height))

	drawer := font.Drawer{
		Dst:  img,
		Src:  image.NewUniform(clr),
		Face: face,
	}
	for i, line := range lines {
		drawer.Dot = fixed.P(pad-minX, pad-minY+i*lineHeight)
		drawer.DrawString(line)
	}
	return img
}
