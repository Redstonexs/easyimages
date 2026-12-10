package service

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"easyimage/config"
)

func TestParseWatermarkColor(t *testing.T) {
	tests := []struct {
		in   string
		want color.NRGBA
	}{
		{in: "#0066ff", want: color.NRGBA{R: 0x00, G: 0x66, B: 0xff, A: 0xff}},
		{in: "#0f8", want: color.NRGBA{R: 0x00, G: 0xff, B: 0x88, A: 0xff}},
		{in: "#11223380", want: color.NRGBA{R: 0x11, G: 0x22, B: 0x33, A: 0x80}},
		{in: "rgb(10, 20, 30)", want: color.NRGBA{R: 10, G: 20, B: 30, A: 255}},
		{in: "rgba(10, 20, 30, 0.5)", want: color.NRGBA{R: 10, G: 20, B: 30, A: 128}},
		{in: "rgba(10, 20, 30, 128)", want: color.NRGBA{R: 10, G: 20, B: 30, A: 128}},
		{in: "25,50,75", want: color.NRGBA{R: 25, G: 50, B: 75, A: 255}},
		{in: "invalid", want: defaultWatermarkColor},
		{in: "", want: defaultWatermarkColor},
	}

	for _, tt := range tests {
		if got := parseWatermarkColor(tt.in); got != tt.want {
			t.Errorf("parseWatermarkColor(%q) = %+v, want %+v", tt.in, got, tt.want)
		}
	}
}

func TestCreateTextWatermarkRendersDistinctGlyphsAndBundledFont(t *testing.T) {
	// Tests run in package dir internal/service; locate bundled font in repo root.
	fontPath := filepath.Join("..", "..", defaultWatermarkFontPath)
	clr := color.NRGBA{R: 0, G: 120, B: 255, A: 255}

	imgA := createTextWatermark("AAAA", 28, fontPath, clr)
	imgI := createTextWatermark("IIII", 28, fontPath, clr)
	imgCN := createTextWatermark("简单图床", 28, fontPath, clr)

	if imgA.Bounds().Empty() || imgI.Bounds().Empty() || imgCN.Bounds().Empty() {
		t.Fatal("rendered watermark image is empty")
	}
	if bytes.Equal(imgA.(*image.RGBA).Pix, imgI.(*image.RGBA).Pix) {
		t.Fatal("distinct text strings rendered identical pixels (still drawing placeholder boxes)")
	}
	if countNonTransparentPixels(imgCN) == 0 {
		t.Fatal("Chinese watermark text rendered no visible pixels with bundled font")
	}

	// Verify basicfont fallback when no TTF file is available.
	fallbackA := createTextWatermark("AAAA", 20, "/nonexistent/font.ttf", clr)
	fallbackI := createTextWatermark("IIII", 20, "/nonexistent/font.ttf", clr)
	if countNonTransparentPixels(fallbackA) == 0 || countNonTransparentPixels(fallbackI) == 0 {
		t.Fatal("basicfont fallback rendered no visible pixels")
	}
	if bytes.Equal(fallbackA.(*image.RGBA).Pix, fallbackI.(*image.RGBA).Pix) {
		t.Fatal("basicfont fallback rendered identical pixels for distinct text")
	}
}

func TestAddTextWatermarkAppliesConfiguredColorOnImage(t *testing.T) {
	repoFont, err := filepath.Abs(filepath.Join("..", "..", defaultWatermarkFontPath))
	if err != nil {
		t.Fatalf("resolve bundled font: %v", err)
	}

	t.Chdir(t.TempDir())
	imgPath := filepath.Join("i", "2026", "06", "05", "canvas.png")
	if err := os.MkdirAll(filepath.Dir(imgPath), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	canvas := image.NewRGBA(image.Rect(0, 0, 240, 120))
	for y := range 120 {
		for x := range 240 {
			canvas.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	f, err := os.Create(imgPath)
	if err != nil {
		t.Fatalf("create canvas: %v", err)
	}
	if err := png.Encode(f, canvas); err != nil {
		f.Close()
		t.Fatalf("encode canvas: %v", err)
	}
	f.Close()

	cfg := &config.Config{
		Path:          "/i/",
		Watermark:     1,
		WaterText:     "EasyImage",
		WaterPosition: 5,
		TextColor:     "#0066ff",
		TextSize:      28,
		TextFont:      repoFont,
	}
	if err := AddWatermark(imgPath, cfg); err != nil {
		t.Fatalf("AddWatermark() error = %v", err)
	}

	outFile, err := os.Open(imgPath)
	if err != nil {
		t.Fatalf("open watermarked image: %v", err)
	}
	defer outFile.Close()
	outImg, err := png.Decode(outFile)
	if err != nil {
		t.Fatalf("decode watermarked image: %v", err)
	}

	blueTinted := 0
	redOnly := 0
	b := outImg.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := outImg.At(x, y).RGBA()
			if bl > r && bl > g {
				blueTinted++
			}
			if r > bl && r > g {
				redOnly++
			}
		}
	}
	if blueTinted == 0 {
		t.Fatal("expected blue-tinted watermark pixels on white canvas, found none")
	}
	if redOnly > 0 {
		t.Fatalf("found %d red-tinted pixels despite configured #0066ff color", redOnly)
	}
}

func countNonTransparentPixels(img image.Image) int {
	b := img.Bounds()
	count := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a > 0 {
				count++
			}
		}
	}
	return count
}
