package main

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"regexp"
	"strconv"
	"testing"
)

func TestPDFHasTwoPagesAndTheText(t *testing.T) {
	scan := image.NewRGBA(image.Rect(0, 0, 40, 20))
	for x := range 40 {
		scan.Set(x, 10, color.Black)
	}
	pdf, err := build(scan)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-1.")) {
		t.Fatalf("header %q", pdf[:8])
	}
	for _, want := range []string{"/Count 2", "/Subtype /Image", "/Width 40", "/Height 20",
		"Pr\xfcfbericht VRAMGATE-DOC-7319", "The quarterly figure is 5280."} {
		if !bytes.Contains(pdf, []byte(want)) {
			t.Errorf("no %q in the PDF", want)
		}
	}
	// Every xref offset points at its object.
	m := regexp.MustCompile(`(?s)xref\n0 (\d+)\n(.*?)trailer`).FindSubmatch(pdf)
	if m == nil {
		t.Fatal("no xref table")
	}
	n, _ := strconv.Atoi(string(m[1]))
	rows := regexp.MustCompile(`(\d{10}) 00000 n`).FindAllSubmatch(m[2], -1)
	if len(rows) != n-1 {
		t.Fatalf("%d in-use xref rows, want %d", len(rows), n-1)
	}
	for i, r := range rows {
		off, _ := strconv.Atoi(string(r[1]))
		if want := fmt.Sprintf("%d 0 obj", i+1); !bytes.HasPrefix(pdf[off:], []byte(want)) {
			t.Errorf("xref %d points at %q", i+1, pdf[off:off+10])
		}
	}
	start := regexp.MustCompile(`startxref\n(\d+)\n%%EOF\n$`).FindSubmatch(pdf)
	if start == nil {
		t.Fatal("no startxref")
	}
	if off, _ := strconv.Atoi(string(start[1])); !bytes.HasPrefix(pdf[off:], []byte("xref")) {
		t.Error("startxref does not point at the xref table")
	}
}
