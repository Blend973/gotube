package preview

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
)

func TestImageRectKeepsTopAligned(t *testing.T) {
	m := &Manager{}
	got := m.imageRect(Rect{X: 0, Y: 2, W: 30, H: 12})
	if got.Y != 2 {
		t.Fatalf("imageRect Y = %d, want 2", got.Y)
	}
	if got.X != 1 {
		t.Fatalf("imageRect X = %d, want 1", got.X)
	}
	if got.W != 28 {
		t.Fatalf("imageRect W = %d, want 28", got.W)
	}
	if got.H != 12 {
		t.Fatalf("imageRect H = %d, want 12", got.H)
	}
}

func TestUpdateCancelsPreviousFetch(t *testing.T) {
	started := make(chan string, 2)
	canceled := make(chan string, 2)

	m := &Manager{
		cacheDir: t.TempDir(),
		httpClient: &http.Client{
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				started <- req.URL.String()
				<-req.Context().Done()
				canceled <- req.URL.String()
				return nil, req.Context().Err()
			}),
		},
		inflight: map[string]struct{}{},
	}
	defer m.Close()

	m.Update(Item{Key: "one", ThumbnailURL: "https://example.com/one.jpg"}, Rect{X: 0, Y: 0, W: 20, H: 10})
	waitForURL(t, started, "https://example.com/one.jpg")

	m.Update(Item{Key: "two", ThumbnailURL: "https://example.com/two.jpg"}, Rect{X: 0, Y: 0, W: 20, H: 10})
	waitForURL(t, canceled, "https://example.com/one.jpg")
}

func TestPrefetchCancelsPreviousBatch(t *testing.T) {
	started := make(chan string, 2)
	canceled := make(chan string, 2)

	m := &Manager{
		cacheDir: t.TempDir(),
		httpClient: &http.Client{
			Transport: roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				started <- req.URL.String()
				<-req.Context().Done()
				canceled <- req.URL.String()
				return nil, req.Context().Err()
			}),
		},
		inflight: map[string]struct{}{},
	}
	defer m.Close()

	m.Prefetch([]Item{{Key: "one", ThumbnailURL: "https://example.com/one.jpg"}})
	waitForURL(t, started, "https://example.com/one.jpg")

	m.Prefetch([]Item{{Key: "two", ThumbnailURL: "https://example.com/two.jpg"}})
	waitForURL(t, canceled, "https://example.com/one.jpg")
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (fn roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func waitForURL(t *testing.T, ch <-chan string, want string) {
	t.Helper()

	deadline := time.After(2 * time.Second)
	for {
		select {
		case got := <-ch:
			if got == want {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", want)
		}
	}
}

// fakeTty is a minimal tcell.Tty that records writes, so tests can verify
// what the kitty renderer would send to the terminal.
type fakeTty struct {
	buf bytes.Buffer
}

func (f *fakeTty) Start() error                          { return nil }
func (f *fakeTty) Stop() error                           { return nil }
func (f *fakeTty) Drain() error                          { return nil }
func (f *fakeTty) NotifyResize(func())                   {}
func (f *fakeTty) WindowSize() (tcell.WindowSize, error) { return tcell.WindowSize{}, nil }
func (f *fakeTty) Read(p []byte) (int, error)            { return 0, nil }
func (f *fakeTty) Write(p []byte) (int, error)           { return f.buf.Write(p) }
func (f *fakeTty) Close() error                          { return nil }

// TestFlushKittyWrites verifies a current-generation burst is written as a
// single ordered sequence (cursor prefix then payload).
func TestFlushKittyWrites(t *testing.T) {
	f := &fakeTty{}
	m := &Manager{tty: f, sequence: 7}
	m.FlushKitty(&KittyBurst{
		Gen:          7,
		CursorPrefix: []byte("\x1b[1;1H"),
		Payload:      []byte("\x1b_G...\x1b\\"),
	})
	want := "\x1b7\x1b[1;1H\x1b_G...\x1b\\\x1b8"
	if f.buf.String() != want {
		t.Fatalf("tty write = %q, want %q", f.buf.String(), want)
	}
}

// TestFlushKittyPreservesCursor verifies the burst is wrapped in DECSC/DECRC
// (ESC 7 / ESC 8) so tcell's cursor tracking is undisturbed, and that the
// cursor prefix and payload are emitted in order inside the wrapper.
func TestFlushKittyPreservesCursor(t *testing.T) {
	f := &fakeTty{}
	m := &Manager{tty: f, sequence: 3}
	m.FlushKitty(&KittyBurst{
		Gen:          3,
		CursorPrefix: []byte("\x1b[5;7H"),
		Payload:      []byte("\x1b_GC=1\x1b\\"),
	})
	got := f.buf.String()
	if !strings.HasPrefix(got, "\x1b7") {
		t.Fatalf("burst does not start with cursor save: %q", got)
	}
	if !strings.HasSuffix(got, "\x1b8") {
		t.Fatalf("burst does not end with cursor restore: %q", got)
	}
	inner := got[len("\x1b7") : len(got)-len("\x1b8")]
	want := "\x1b[5;7H\x1b_GC=1\x1b\\"
	if inner != want {
		t.Fatalf("inner sequence = %q, want %q", inner, want)
	}
}

// TestFlushKittyDropsStale verifies bursts from an older generation (region
// cleared or selection moved while the image was being encoded) are discarded.
func TestFlushKittyDropsStale(t *testing.T) {
	f := &fakeTty{}
	m := &Manager{tty: f, sequence: 9}
	m.FlushKitty(&KittyBurst{Gen: 8, Payload: []byte("stale")})
	if f.buf.Len() != 0 {
		t.Fatalf("stale burst was written: %q", f.buf.String())
	}

	// Closed managers must also drop bursts (app quit while the image was
	// being encoded).
	f2 := &fakeTty{}
	m2 := &Manager{tty: f2, sequence: 9, closed: true}
	m2.FlushKitty(&KittyBurst{Gen: 9, Payload: []byte("late")})
	if f2.buf.Len() != 0 {
		t.Fatalf("burst written after close: %q", f2.buf.String())
	}
}
