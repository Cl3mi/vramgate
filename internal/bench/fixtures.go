package bench

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
)

// pdf is the two-page document of the document OCR checks: born-digital
// text on page 1 and the scanned table on page 2, written by
//
//	test/docpdf/table.sh table.png && go run ./test/docpdf -scan table.png -o internal/bench/fixtures/doc.pdf
//
//go:embed fixtures/doc.pdf
var pdf []byte

// PDF returns the document the document workload sends.
func PDF() []byte { return pdf }

// WAV returns seconds of a 440 Hz tone as 16 kHz mono 16-bit PCM, the
// audio the asr workload sends.
func WAV(seconds int) []byte {
	const rate = 16000
	n := rate * seconds
	var b bytes.Buffer
	le := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	le(uint32(36 + 2*n)) //nolint:gosec // G115: a few seconds of audio
	b.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1)) // PCM
	le(uint16(1)) // mono
	le(uint32(rate))
	le(uint32(2 * rate)) // bytes per second
	le(uint16(2))        // block align
	le(uint16(16))       // bits per sample
	b.WriteString("data")
	le(uint32(2 * n)) //nolint:gosec // G115: a few seconds of audio
	for i := range n {
		le(int16(8000 * math.Sin(2*math.Pi*440*float64(i)/rate)))
	}
	return b.Bytes()
}

// PNG returns the 256×256 image the ocr workload sends: a few filled
// rectangles on white.
func PNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
	for i, c := range []color.RGBA{{200, 40, 40, 255}, {40, 160, 60, 255}, {40, 70, 200, 255}} {
		draw.Draw(img, image.Rect(24+i*76, 40+i*40, 88+i*76, 216), &image.Uniform{c}, image.Point{}, draw.Src)
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}
