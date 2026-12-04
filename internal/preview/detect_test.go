package preview

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/user/gotube/internal/config"
)

// TestProbeDisabledYieldsNoRenderer verifies that detection has no fallback:
// with the probe disabled and no explicit override, no renderer is selected.
func TestProbeDisabledYieldsNoRenderer(t *testing.T) {
	t.Setenv("GOTUBE_NO_PROBE", "1")
	t.Setenv("IMAGE_RENDERER", "")
	// Make the ueberzugpp fallback deterministic regardless of host tools.
	t.Setenv("PATH", t.TempDir())

	if kind := Detect(nil); kind != RendererNone {
		t.Fatalf("Detect with probe disabled = %q, want none", kind)
	}
}

// TestParseTerminalProbe verifies a terminal that answers XTGETTCAP, the
// kitty graphics query and DA1 (with sixel attribute 4) is detected. Unknown
// DCS replies are ignored.
func TestParseTerminalProbe(t *testing.T) {
	buf := []byte("" +
		"\x1bP1+r736978656C\x1b\\" + // sixel
		"\x1bP1+r666F6F\x1b\\" + // unknown capability (ignored)
		"\x1b_Gi=31;OK\x1b\\" + // kitty graphics query
		"\x1b[?62;4;6;22;52c") // DA1 with sixel

	got := parseTerminalProbe(buf)
	want := ProbeResult{Kitty: true, Sixel: true, Responded: true}
	if got != want {
		t.Fatalf("parseTerminalProbe = %+v, want %+v", got, want)
	}
}

func TestParseTerminalProbeNegatives(t *testing.T) {
	// A terminal that answers DA1 but implements nothing and explicitly
	// denies sixel via XTGETTCAP.
	buf := []byte("" +
		"\x1bP0+r736978656C\x1b\\" +
		"\x1b[?1;2c")

	got := parseTerminalProbe(buf)
	if got.Kitty || got.Sixel {
		t.Fatalf("parseTerminalProbe = %+v, want no capabilities", got)
	}
	if !got.Responded {
		t.Fatalf("Responded = false, want true (DA1 was answered)")
	}
}

func TestParseTerminalProbeGarbage(t *testing.T) {
	for _, buf := range [][]byte{
		nil,
		[]byte("hello"),
		[]byte("\x1bP1+r736978656C"), // truncated DCS
		[]byte("\x1bP1+rZZZZ\x1b\\"), // invalid hex
		[]byte("\x1b_Gi=31;EINVAL\x1b\\"),
	} {
		got := parseTerminalProbe(buf)
		if got.Kitty || got.Sixel || got.Responded {
			t.Fatalf("parseTerminalProbe(%q) = %+v, want empty", buf, got)
		}
	}
}

// TestRunTerminalProbeRoundTrip drives the probe over pipes: the fake
// terminal consumes the query, asserts it, and reports sixel and kitty.
func TestRunTerminalProbeRoundTrip(t *testing.T) {
	inR, inW, err := os.Pipe() // fake terminal -> app (reply)
	if err != nil {
		t.Fatal(err)
	}
	defer inR.Close()
	outR, outW, err := os.Pipe() // app -> fake terminal (query)
	if err != nil {
		t.Fatal(err)
	}
	defer outW.Close()

	reply := []byte("\x1bP1+r736978656C\x1b\\\x1b_Gi=31;OK\x1b\\\x1b[?62;4c")
	queryOK := make(chan bool, 1)
	go func() {
		buf := make([]byte, len(terminalProbeQuery))
		_, rerr := io.ReadFull(outR, buf)
		queryOK <- rerr == nil && string(buf) == terminalProbeQuery
		_, _ = inW.Write(reply)
		_ = inW.Close()
	}()

	got, ok := runTerminalProbe(inR, outW, 2*time.Second)
	if !ok {
		t.Fatalf("runTerminalProbe reported no answer")
	}
	if !<-queryOK {
		t.Fatalf("terminal did not receive the exact probe query")
	}
	res := parseTerminalProbe(got)
	if !res.Kitty || !res.Sixel {
		t.Fatalf("parsed probe = %+v, want kitty+sixel", res)
	}
}

func TestRunTerminalProbeTimeout(t *testing.T) {
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inR.Close()
	defer inW.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outW.Close()
	go func() { _, _ = io.Copy(io.Discard, outR) }() // drain the query

	start := time.Now()
	_, ok := runTerminalProbe(inR, outW, 30*time.Millisecond)
	if ok {
		t.Fatalf("runTerminalProbe reported an answer from a silent terminal")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("runTerminalProbe took %v, timeout not enforced", elapsed)
	}
}

func TestResolveRendererPrecedence(t *testing.T) {
	t.Setenv("IMAGE_RENDERER", "")
	// Make the ueberzugpp fallback deterministic regardless of host tools.
	t.Setenv("PATH", t.TempDir())

	cases := []struct {
		name string
		cfg  *config.PreviewConfig
		caps GraphicsCaps
		want RendererKind
	}{
		{"kitty wins over sixel", nil, GraphicsCaps{Kitty: true, Sixel: true}, RendererKitty},
		{"sixel only", nil, GraphicsCaps{Sixel: true}, RendererSixel},
		{"nothing detected", nil, GraphicsCaps{}, RendererNone},
		{"explicit none wins", &config.PreviewConfig{Renderer: "none"}, GraphicsCaps{Kitty: true}, RendererNone},
		{"explicit sixel overrides kitty caps", &config.PreviewConfig{Renderer: "sixel"}, GraphicsCaps{Kitty: true}, RendererSixel},
		{"explicit kitty is honoured without caps", &config.PreviewConfig{Renderer: "kitty"}, GraphicsCaps{}, RendererKitty},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveRenderer(tc.cfg, tc.caps); got != tc.want {
				t.Fatalf("resolveRenderer = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSelectRendererFallsBackToUeberzug(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ueberzugpp"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	if got := selectRenderer(GraphicsCaps{}); got != RendererUeberzug {
		t.Fatalf("selectRenderer(no caps) = %q, want ueberzugpp", got)
	}
	// A native protocol always outranks the overlay fallback.
	if got := selectRenderer(GraphicsCaps{Sixel: true}); got != RendererSixel {
		t.Fatalf("selectRenderer(sixel) = %q, want sixel", got)
	}
}
