package preview

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
)

// Native kitty graphics encoding.
//
// The renderer used to shell out to `kitten icat`. That made a detected
// capability useless on terminals that implement the protocol without shipping
// kitty's helper binaries, and it was the source of the shared-memory stalls
// described in manager.go. The protocol is emitted directly.
const kittyChunkSize = 4096

// encodeKittyGraphics builds the complete APC sequence that transmits and
// displays img, deleting the previously placed image first so scrolling does
// not leave stale placements behind.
//
// This matches `kitten icat --place` (and `--unicode-placeholder`, matching
// git HEAD) on the kitty graphics protocol (captured from kitten icat 0.51.1):
// **a=T, q=2, f=100 (PNG), C=1, s=<w>, v=<h>, c=<cellsW>, r=<cellsH>**,
// chunked base64, **no `S`, no raw re-encoding, no extra rescaling**.
// kitty renders the PNG once, sharply, aspect-preserving, in the `c x r`
// cell rectangle. The caller pre-scales once to fit the target cell rectangle
// with Lanczos (no upscaling), sends c=width_cells,r=height_cells (so size is
// not reduced), and moves the cursor to the (horizontally centered) origin;
// C=1 keeps kitty from moving the cursor afterwards.
//
// Sequence shape (one per chunk):
//
//	ESC _ G a=T,f=100,i=<id>,s=<w>,v=<h>,c=<cols>,r=<rows>,C=1,q=2,m=<more>;<base64> ESC \
//	ESC _ G m=<more>;<base64> ESC \        (continuation chunks)
func encodeKittyGraphics(img image.Image, cols, rows int, imageID, deleteID uint32) ([]byte, error) {
	if cols < 1 {
		cols = 1
	}
	if rows < 1 {
		rows = 1
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 1 || h < 1 {
		return nil, fmt.Errorf("kitty: empty image")
	}

	// PNG (f=100) is lossless; kitty renders it sharply. No raw re-encoding,
	// no pre-filter, no rescaling (kitten icat sends original PNG when it
	// does not need to scale; here the caller has already fit-scaled once).
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		return nil, err
	}
	data := base64.StdEncoding.EncodeToString(pngBuf.Bytes())

	var out bytes.Buffer
	if deleteID != 0 {
		fmt.Fprintf(&out, "\x1b_Ga=d,d=i,i=%d,q=2\x1b\\", deleteID)
	}

	first := true
	for {
		n := len(data)
		if n > kittyChunkSize {
			n = kittyChunkSize
		}
		chunk := data[:n]
		data = data[n:]

		more := 0
		if len(data) > 0 {
			more = 1
		}
		if first {
			fmt.Fprintf(&out, "\x1b_Ga=T,f=100,i=%d,s=%d,v=%d,c=%d,r=%d,C=1,q=2,m=%d;%s\x1b\\",
				imageID, w, h, cols, rows, more, chunk)
			first = false
		} else {
			fmt.Fprintf(&out, "\x1b_Gm=%d;%s\x1b\\", more, chunk)
		}
		if len(data) == 0 {
			break
		}
	}

	return out.Bytes(), nil
}

// deleteKittyImage builds the APC sequence that deletes a single image id,
// leaving images owned by other applications alone. id == 0 is a no-op.
func deleteKittyImage(id uint32) []byte {
	if id == 0 {
		return nil
	}
	return []byte(fmt.Sprintf("\x1b_Ga=d,d=i,i=%d,q=2\x1b\\", id))
}
