// Command docpdf writes the test document of the document OCR checks: two
// A4 pages, the first born-digital text (read without OCR), the second a
// "scanned" table, an image the OCR has to read. Its text is what a model
// cannot guess:
//
//	page 1: "Prüfbericht VRAMGATE-DOC-7319", "Die Prüfung ergab keine
//	        Mängel.", "The quarterly figure is 5280."
//	page 2: the table in the image given with -scan (test/docpdf/table.sh)
//
//	go run ./test/docpdf -scan table.png -o doc.pdf
//
// It writes the PDF by hand, with the standard library only.
package main

import (
	"bytes"
	"compress/zlib"
	"flag"
	"fmt"
	"image"
	"image/png"
	"log"
	"os"
	"strings"
)

// page1 is the text of the first page, top to bottom, in Latin-1, which
// matches WinAnsiEncoding for these characters.
var page1 = []string{
	"Pr\xfcfbericht VRAMGATE-DOC-7319",
	"Die Pr\xfcfung ergab keine M\xe4ngel.",
	"The quarterly figure is 5280.",
}

// A4 in points.
const pageW, pageH = 595, 842

func main() {
	scanPath := flag.String("scan", "", "PNG of the scanned page")
	out := flag.String("o", "", "PDF to write")
	flag.Parse()
	if *scanPath == "" || *out == "" {
		log.Fatal("usage: docpdf -scan table.png -o doc.pdf")
	}
	f, err := os.Open(*scanPath)
	if err != nil {
		log.Fatal(err)
	}
	scan, err := png.Decode(f)
	_ = f.Close()
	if err != nil {
		log.Fatalf("%s: %v", *scanPath, err)
	}
	pdf, err := build(scan)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, pdf, 0o644); err != nil { //nolint:gosec // G306: a test document
		log.Fatal(err)
	}
}

// build returns the two-page PDF with scan as the second page.
func build(scan image.Image) ([]byte, error) {
	var text strings.Builder
	text.WriteString("BT\n/F1 20 Tf\n72 760 Td\n")
	for i, line := range page1 {
		if i > 0 {
			text.WriteString("0 -32 Td\n")
		}
		fmt.Fprintf(&text, "(%s) Tj\n", escape(line))
	}
	text.WriteString("ET\n")

	b := scan.Bounds()
	w, h := b.Dx(), b.Dy()
	rgb := make([]byte, 0, w*h*3)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			r, g, bl, _ := scan.At(x, y).RGBA()
			rgb = append(rgb, byte(r>>8), byte(g>>8), byte(bl>>8)) //nolint:gosec // G115: RGBA() is 16-bit, >>8 fits a byte
		}
	}
	var pixels bytes.Buffer
	zw := zlib.NewWriter(&pixels)
	if _, err := zw.Write(rgb); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	// The image fills the page width less 50 pt margins, keeping its aspect.
	dw := float64(pageW - 100)
	dh := dw * float64(h) / float64(w)
	draw := fmt.Sprintf("q\n%.2f 0 0 %.2f 50 %.2f cm\n/Im1 Do\nQ\n", dw, dh, pageH-50-dh)

	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R 6 0 R] /Count 2 >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>", pageW, pageH),
		stream("", text.String()),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>",
		fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %d %d] /Resources << /XObject << /Im1 8 0 R >> >> /Contents 7 0 R >>", pageW, pageH),
		stream("", draw),
		stream(fmt.Sprintf("/Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace /DeviceRGB /BitsPerComponent 8 /Filter /FlateDecode ", w, h), pixels.String()),
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n%\xe2\xe3\xcf\xd3\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return out.Bytes(), nil
}

// stream is a stream object with extra dictionary entries.
func stream(dict, data string) string {
	return fmt.Sprintf("<< %s/Length %d >>\nstream\n%s\nendstream", dict, len(data), data)
}

// escape quotes a PDF literal string.
func escape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(s)
}
