package preview

import (
	"bytes"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/user/gotube/internal/config"
)

// Graphics protocol detection.
//
// Capabilities are never inferred from TERM, TERM_PROGRAM or a terminal-name
// table: a terminal may speak any protocol while advertising an unrelated TERM.
// Instead, before tcell takes over the TTY, gotube asks the terminal directly
// and uses only what it answers:
//
//   - an XTGETTCAP query for the "sixel" capability;
//   - the kitty graphics query (a=q), the protocol's own support check;
//   - primary device attributes (DA1), whose attribute 4 means sixel.
//
// The advertised protocols are then ranked kitty > sixel. ueberzugpp is used
// only when neither is advertised and the helper is installed. An explicit
// renderer in the config or IMAGE_RENDERER overrides all of this.

// GraphicsCaps is the set of graphics protocols the current terminal
// advertises. Capability is independent of whether gotube can drive it: both
// protocols are rendered in-process (kitty.go, sixel.go), so a detected
// capability is always usable.
type GraphicsCaps struct {
	Kitty bool
	Sixel bool
}

// Supports reports whether the terminal advertises the protocol behind kind.
// RendererUeberzug is not a terminal protocol; its availability is checked
// separately by selectRenderer.
func (c GraphicsCaps) Supports(kind RendererKind) bool {
	switch kind {
	case RendererKitty:
		return c.Kitty
	case RendererSixel:
		return c.Sixel
	default:
		return false
	}
}

// Detect resolves the renderer to use. The probe runs before tcell initialises
// the screen; callers must invoke it while the terminal is still in its normal
// (or restored) mode.
func Detect(cfg *config.PreviewConfig) RendererKind {
	var caps GraphicsCaps
	if shouldProbe(cfg) {
		if probe, ok := probeTerminal(); ok {
			caps = GraphicsCaps{
				Kitty: probe.Kitty,
				Sixel: probe.Sixel,
			}
		}
	}
	return resolveRenderer(cfg, caps)
}

// shouldProbe limits the startup latency to cases where it can change the
// outcome: previews enabled and not explicitly disabled.
func shouldProbe(cfg *config.PreviewConfig) bool {
	if cfg != nil {
		if !cfg.Enabled {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(cfg.Renderer)) {
		case "none", "off", "false", "disabled":
			return false
		}
	}
	if os.Getenv("GOTUBE_NO_PROBE") != "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(os.Getenv("TERM")), "dumb") {
		return false
	}
	// Both directions must be a terminal: the query goes to stdout and the
	// reply comes back on stdin. Redirected output must never be polluted.
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

// ProbeResult is the raw outcome of the escape-sequence probe.
type ProbeResult struct {
	Kitty bool
	Sixel bool
	// Responded is true when the terminal answered at least one query (in
	// practice DA1, the sentinel at the end of the probe).
	Responded bool
}

// The probe asks each protocol for a self-description before a final DA1
// request, which acts as the sentinel: terminals process input in order, so a
// DA1 reply means every earlier query has already been answered or ignored.
//
//   - XTGETTCAP ("DCS + q <hex-name> ST") asks for a terminfo capability by
//     name; a terminal that implements it answers "1+r<name>".
//   - The kitty graphics query is the spec-recommended check; the 1x1 black
//     RGB image is a valid payload that is never stored (a=q).
const terminalProbeQuery = "" +
	"\x1bP+q736978656C\x1b\\" + // XTGETTCAP: sixel
	"\x1b_Gi=31,s=1,v=1,a=q,t=d,f=24;AAAA\x1b\\" + // kitty graphics query
	"\x1b[c" // DA1 sentinel

const (
	// probeTimeout bounds the whole round-trip. Terminals that answer do so in
	// milliseconds; this only delays startup on terminals that stay silent.
	probeTimeout = 300 * time.Millisecond
	// probeMaxBytes caps the reply buffer against a terminal that streams.
	probeMaxBytes = 8192
)

// probeTerminal runs the query against the real TTY. It returns ok=false when
// stdin is not usable as a terminal or the terminal did not answer at all.
func probeTerminal() (ProbeResult, bool) {
	fd := int(os.Stdin.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return ProbeResult{}, false
	}
	if _, err := term.MakeRaw(fd); err != nil {
		return ProbeResult{}, false
	}
	defer func() { _ = term.Restore(fd, state) }()

	buf, answered := runTerminalProbe(os.Stdin, os.Stdout, probeTimeout)
	if !answered {
		return ProbeResult{}, false
	}
	res := parseTerminalProbe(buf)
	return res, res.Responded
}

// runTerminalProbe writes the query and reads replies with a bounded,
// goroutine-free wait. readTerminalReply uses poll(2) on the file descriptor:
// a background reader blocked in read() would outlive the timeout and then
// steal keystrokes from tcell's input loop.
func runTerminalProbe(in *os.File, out io.Writer, timeout time.Duration) ([]byte, bool) {
	if _, err := io.WriteString(out, terminalProbeQuery); err != nil {
		return nil, false
	}
	return readTerminalReply(int(in.Fd()), timeout, hasDA1Reply)
}

// hasDA1Reply reports whether buf contains a complete primary device
// attributes reply: CSI ? <params> c.
func hasDA1Reply(buf []byte) bool {
	i := bytes.Index(buf, []byte("\x1b[?"))
	if i < 0 {
		return false
	}
	return bytes.IndexByte(buf[i+3:], 'c') >= 0
}

// parseTerminalProbe parses XTGETTCAP replies, the kitty graphics query reply
// and DA1 out of one read buffer.
func parseTerminalProbe(buf []byte) ProbeResult {
	var res ProbeResult

	// DCS replies: XTGETTCAP.
	for i := 0; i < len(buf); {
		start := bytes.Index(buf[i:], []byte("\x1bP"))
		if start < 0 {
			break
		}
		start += i
		end := bytes.Index(buf[start:], []byte("\x1b\\"))
		if end < 0 {
			break
		}
		body := buf[start+2 : start+end]
		i = start + end + 2

		// XTGETTCAP: DCS (1|0) + r <hex-name> [= <hex-value>] ST.
		if len(body) < 4 || body[1] != '+' || body[2] != 'r' {
			continue
		}
		supported := body[0] == '1'
		rest := body[3:]
		if eq := bytes.IndexByte(rest, '='); eq >= 0 {
			rest = rest[:eq]
		}
		name, err := decodeHexBytes(string(rest))
		if err != nil {
			continue
		}
		res.Responded = true
		if strings.EqualFold(name, "sixel") {
			res.Sixel = supported
		}
	}

	// Kitty graphics query reply: APC G <...>;OK ST (or ;EINVAL etc.).
	for i := 0; i < len(buf); {
		start := bytes.Index(buf[i:], []byte("\x1b_G"))
		if start < 0 {
			break
		}
		start += i
		end := bytes.Index(buf[start:], []byte("\x1b\\"))
		if end < 0 {
			break
		}
		body := buf[start+3 : start+end]
		i = start + end + 2
		if bytes.Contains(body, []byte(";OK")) {
			res.Kitty = true
			res.Responded = true
		}
	}

	// DA1: CSI ? <params> c. Attribute 4 is sixel.
	for i := 0; i < len(buf); {
		start := bytes.Index(buf[i:], []byte("\x1b[?"))
		if start < 0 {
			break
		}
		start += i
		end := bytes.IndexByte(buf[start+3:], 'c')
		if end < 0 {
			break
		}
		params := string(buf[start+3 : start+3+end])
		i = start + 3 + end + 1
		res.Responded = true
		for _, p := range strings.Split(params, ";") {
			if p == "4" {
				res.Sixel = true
			}
		}
	}

	return res
}

// decodeHexBytes decodes the hex-encoded payload of an XTGETTCAP field.
// Empty input is not an error (boolean capabilities have no value).
func decodeHexBytes(s string) (string, error) {
	if len(s)%2 != 0 {
		return "", hex.ErrLength
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// resolveRenderer applies the precedence config > IMAGE_RENDERER > detected
// capabilities. An explicit renderer is honoured even when detection says the
// protocol is unsupported: the user may be forcing it through a multiplexer
// that hides the terminal's capabilities.
func resolveRenderer(cfg *config.PreviewConfig, caps GraphicsCaps) RendererKind {
	if cfg != nil {
		if kind, ok := rendererFromName(cfg.Renderer); ok {
			return kind
		}
	}
	if explicit := strings.TrimSpace(os.Getenv("IMAGE_RENDERER")); explicit != "" {
		if kind, ok := rendererFromName(explicit); ok {
			return kind
		}
	}

	return selectRenderer(caps)
}

// rendererRank is the protocol preference order. Kitty comes first because it
// carries lossless RGBA payloads with cell-accurate placement; sixel is the
// next most widely implemented bitmap protocol. ueberzugpp is a window overlay
// rather than a terminal protocol and is used only when neither is advertised.
var rendererRank = [...]RendererKind{RendererKitty, RendererSixel}

// selectRenderer returns the highest-ranked protocol the terminal advertises,
// falling back to ueberzugpp when no native protocol is available.
func selectRenderer(caps GraphicsCaps) RendererKind {
	for _, kind := range rendererRank {
		if caps.Supports(kind) {
			return kind
		}
	}
	if commandExists("ueberzugpp") {
		return RendererUeberzug
	}
	return RendererNone
}

// rendererFromName maps a renderer name to a kind. "auto"/"detect"/"" return
// ok=false so the caller continues to the next detection layer.
func rendererFromName(name string) (RendererKind, bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "kitty", "kitten", "icat":
		return RendererKitty, true
	case "sixel":
		return RendererSixel, true
	case "ueberzugpp", "ueberzug":
		if commandExists("ueberzugpp") {
			return RendererUeberzug, true
		}
		return RendererNone, true
	case "none", "off", "false", "disabled":
		return RendererNone, true
	default:
		return RendererNone, false
	}
}
