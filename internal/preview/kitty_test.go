package preview

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

// noisyImage returns an image whose PNG payload is large enough to require
// multiple kitty chunks (pseudo-random pixels defeat PNG compression).
func noisyImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	seed := uint32(0x9e3779b9)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			seed ^= seed << 13
			seed ^= seed >> 17
			seed ^= seed << 5
			img.SetRGBA(x, y, color.RGBA{uint8(seed), uint8(seed >> 8), uint8(seed >> 16), 255})
		}
	}
	return img
}

// kittySegments splits an encoded sequence into its APC bodies.
func kittySegments(t *testing.T, out []byte) []string {
	t.Helper()
	var bodies []string
	for i := 0; i < len(out); {
		start := bytes.Index(out[i:], []byte("\x1b_G"))
		if start < 0 {
			break
		}
		start += i
		end := bytes.Index(out[start:], []byte("\x1b\\"))
		if end < 0 {
			t.Fatalf("unterminated APC segment at %d", start)
		}
		bodies = append(bodies, string(out[start+3:start+end]))
		i = start + end + 2
	}
	return bodies
}

func TestEncodeKittyGraphics(t *testing.T) {
	img := noisyImage(180, 180)
	out, err := encodeKittyGraphics(img, 12, 8, 7, 9)
	if err != nil {
		t.Fatalf("encodeKittyGraphics error: %v", err)
	}
	if !bytes.HasPrefix(out, []byte("\x1b_Ga=d,d=i,i=9,q=2\x1b\\")) {
		t.Fatalf("payload does not delete the previous image first: %q", out[:min(60, len(out))])
	}

	bodies := kittySegments(t, out)
	if len(bodies) < 3 {
		t.Fatalf("got %d chunks, want at least 3 (delete + 2 image chunks)", len(bodies))
	}
	if !strings.HasPrefix(bodies[0], "a=d,d=i,i=9,q=2") {
		t.Fatalf("first body = %q, want the delete command", bodies[0])
	}

	first := bodies[1]
	for _, want := range []string{"a=T", "f=100", "i=7", "s=180", "v=180", "c=12", "r=8", "C=1", "q=2", "m=1"} {
		if !strings.Contains(first, want) {
			t.Fatalf("first chunk %q missing %q", first, want)
		}
	}

	// Every chunk's base64 payload must be <= the protocol limit, and the
	// concatenation must be a valid PNG of the requested pixel size (f=100,
	// lossless; no raw re-encoding, no rescaling).
	var data strings.Builder
	for i, body := range bodies[1:] {
		semi := strings.IndexByte(body, ';')
		if semi < 0 {
			t.Fatalf("chunk %d has no payload separator: %q", i, body)
		}
		payload := body[semi+1:]
		if len(payload) > kittyChunkSize {
			t.Fatalf("chunk %d payload %d bytes exceeds %d", i, len(payload), kittyChunkSize)
		}
		data.WriteString(payload)
	}
	raw, err := base64.StdEncoding.DecodeString(data.String())
	if err != nil {
		t.Fatalf("decoding reassembled base64: %v", err)
	}
	decoded, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("reassembled payload is not a PNG: %v", err)
	}
	if b := decoded.Bounds(); b.Dx() != 180 || b.Dy() != 180 {
		t.Fatalf("decoded image = %dx%d, want 180x180", b.Dx(), b.Dy())
	}

	// The final chunk must terminate the transfer (m=0).
	last := bodies[len(bodies)-1]
	if !strings.HasPrefix(last, "m=0;") {
		t.Fatalf("last chunk = %q, want m=0", last)
	}
}

func TestEncodeKittyGraphicsSmallImageSingleChunk(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	out, err := encodeKittyGraphics(img, 1, 1, 3, 0)
	if err != nil {
		t.Fatalf("encodeKittyGraphics error: %v", err)
	}
	if bytes.Contains(out, []byte("\x1b_Ga=d")) {
		t.Fatalf("delete emitted for deleteID 0")
	}
	bodies := kittySegments(t, out)
	if len(bodies) != 1 {
		t.Fatalf("got %d chunks, want 1", len(bodies))
	}
	if !strings.Contains(bodies[0], "m=0") {
		t.Fatalf("single chunk not marked final: %q", bodies[0])
	}
}

func TestDeleteKittyImage(t *testing.T) {
	if got := deleteKittyImage(0); got != nil {
		t.Fatalf("deleteKittyImage(0) = %q, want nil", got)
	}
	got := string(deleteKittyImage(42))
	want := "\x1b_Ga=d,d=i,i=42,q=2\x1b\\"
	if got != want {
		t.Fatalf("deleteKittyImage(42) = %q, want %q", got, want)
	}
}
