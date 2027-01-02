package bench

import (
	"bytes"
	"encoding/binary"
	"image/png"
	"testing"
)

func TestFixtures(t *testing.T) {
	wav := WAV(10)
	if len(wav) != 320044 {
		t.Errorf("WAV(10) is %d bytes, want 320044", len(wav))
	}
	if string(wav[:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		t.Errorf("WAV header %q", wav[:12])
	}
	if ch, rate := binary.LittleEndian.Uint16(wav[22:]), binary.LittleEndian.Uint32(wav[24:]); ch != 1 || rate != 16000 {
		t.Errorf("WAV: %d channels at %d Hz, want mono 16000", ch, rate)
	}

	img, err := png.Decode(bytes.NewReader(PNG()))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != 256 || b.Dy() != 256 {
		t.Errorf("PNG is %v, want 256×256", b)
	}

	pdf := PDF()
	if !bytes.HasPrefix(pdf, []byte("%PDF-")) {
		t.Errorf("PDF starts with %q", pdf[:min(8, len(pdf))])
	}
	if n := bytes.Count(pdf, []byte("/Type /Page ")) + bytes.Count(pdf, []byte("/Type /Page\n")) + bytes.Count(pdf, []byte("/Type /Page/")); n != 2 {
		t.Errorf("PDF has %d pages, want 2", n)
	}
}
