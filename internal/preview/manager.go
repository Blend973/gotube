package preview

import (
	"context"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/gdamore/tcell/v2/terminfo"

	"github.com/user/gotube/internal/config"
)

// Timeouts and retry policy for the in-process renderers. The kitty renderer
// previously ran `kitten icat` synchronously on the main event loop: when
// Kitty's shared-memory IPC stalled, `cmd.Run()` blocked forever and the TUI
// froze. Kitty graphics are now encoded natively (kitty.go), so there is no
// subprocess to stall; the retry window remains to avoid re-encoding a
// pathological image on every frame.
const (
	// kittyRetryWait is how long the renderer stays marked as failed after an
	// encode error, so a broken image isn't re-encoded on every frame while
	// the user scrolls.
	kittyRetryWait = 10 * time.Second
)

type RendererKind string

const (
	RendererNone     RendererKind = ""
	RendererKitty    RendererKind = "kitty"
	RendererUeberzug RendererKind = "ueberzugpp"
	RendererSixel    RendererKind = "sixel"
)

type Rect struct {
	X int
	Y int
	W int
	H int
}

type Item struct {
	Key          string
	ThumbnailURL string
}

// KittyBurst carries a completed kitty graphics write from the background
// renderer goroutine to the event loop. The event loop flushes it so the
// escape sequence can never interleave with tcell's own output during Show().
type KittyBurst struct {
	Gen          uint64 // manager sequence at spawn time; stale bursts are dropped
	ImageID      uint32 // kitty image id carried by this burst
	CursorPrefix []byte // cursor-positioning escape (may be nil)
	Payload      []byte // complete APC graphics sequence
}

type Manager struct {
	screen tcell.Screen
	tty    tcell.Tty
	ti     *terminfo.Terminfo

	renderer RendererKind
	cacheDir string

	httpClient *http.Client

	mu       sync.Mutex
	region   Rect
	itemKey  string
	itemPath string
	sequence uint64
	inflight map[string]struct{}
	closed   bool

	ueberzug *ueberzugSession
	refresh  func()

	// Kitty renderer state. ttyMu serializes all raw TTY writes made by the
	// preview manager so two background renderers can never interleave their
	// escape sequences.
	ttyMu          sync.Mutex
	kittyInFlight  bool      // true while a kitty encode is running
	kittyFailUntil time.Time // grace period after an encode failure

	// kittyImageID is the id assigned to the next image; kittyPlacedID is the
	// id currently on screen (deleted when the region is cleared or the next
	// image replaces it). Both are only meaningful for the kitty renderer.
	kittyImageID  uint32
	kittyPlacedID uint32

	// Sixel renderer state. Failure grace period mirrors the kitty fields; the
	// pipeline runs on a background goroutine (sixel.go).
	sixelFailUntil time.Time

	// sixelDecoding gates the decode stage of the sixel pipeline (only one
	// item decodes at a time). The pipeline bounds to at most one decoder
	// at a time; encodes run in the same goroutine after decode.
	sixelDecoding bool
	sixelDither   bool // from config.Preview.SixelDither

	// sixelCancel cancels the in-flight sixel en/decode pipeline when the
	// selection changes, so a stale pipeline stops burning CPU immediately
	// instead of hogging the single decode slot while the new selection waits
	// behind it (issue: images missing/hanging on fast selection).
	sixelCancel context.CancelFunc

	// sixelPayloadCache memoizes finished payloads on disk (one file per
	// (path, maxW, maxH), see sixel.go) so a revisit — even across process
	// restarts — is a bare TTY write instead of a re-decode and re-quantize.
	// Bounded below by count and total bytes; eviction deletes oldest files.
	sixelCacheDir string

	// pendingRender is set whenever a render for the current selection is
	// coalesced away because another render is still in flight. The stale
	// render that frees the gate later fires a refresh event; Update() consumes
	// this flag to force a render of the current item instead of swallowing it
	// in the unchanged-item dedup (issue: images missing on fast selection).
	pendingRender bool

	// cellW/cellH are the assumed terminal cell pixel dimensions used to size
	// a sixel image from a cell-based rect (config cell_width/cell_height).
	// Defaults are 8x16 (see resolveCellPixels).
	cellW int
	cellH int

	activeCancel   context.CancelFunc
	prefetchCancel context.CancelFunc
}

func NewManager(screen tcell.Screen, cfg *config.PreviewConfig, renderer RendererKind, detectedCellW, detectedCellH int) (*Manager, error) {
	// Resolve cache directory: config override > default.
	cacheDir := previewCacheDir()
	if cfg != nil && cfg.CacheDir != "" {
		cacheDir = cfg.CacheDir
	}

	tty, ok := screen.Tty()
	if !ok {
		cellW, cellH := resolveCellPixels(cfg, detectedCellW, detectedCellH)
		return &Manager{
			screen:     screen,
			renderer:   RendererNone,
			cacheDir:   cacheDir,
			httpClient: newPreviewHTTPClient(),
			inflight:   map[string]struct{}{},
			cellW:      cellW,
			cellH:      cellH,
		}, nil
	}

	// The renderer was resolved by Detect before tcell took over the terminal,
	// because that is the only point at which the capability probe can run.
	cellW, cellH := resolveCellPixels(cfg, detectedCellW, detectedCellH)
	m := &Manager{
		screen:     screen,
		tty:        tty,
		renderer:   renderer,
		cacheDir:   cacheDir,
		httpClient: newPreviewHTTPClient(),
		inflight:   map[string]struct{}{},
		cellW:      cellW,
		cellH:      cellH,
	}
	if ti, err := tcell.LookupTerminfo(os.Getenv("TERM")); err == nil {
		m.ti = ti
	}

	switch m.renderer {
	case RendererUeberzug:
		sess, err := newUeberzugSession()
		if err != nil {
			m.renderer = RendererNone
		} else {
			m.ueberzug = sess
		}
	case RendererSixel:
		if cfg != nil {
			m.sixelDither = cfg.SixelDither
		}
		m.sixelCacheDir = sixelPayloadsDir()
	}

	if err := os.MkdirAll(m.cacheDir, 0o755); err != nil {
		return nil, err
	}

	// Use config max age if set, otherwise default 24h.
	maxAge := 24
	if cfg != nil && cfg.CacheMaxAge > 0 {
		maxAge = cfg.CacheMaxAge
	}
	CleanupCache(m.cacheDir, maxAge)

	return m, nil
}

func (m *Manager) Supported() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.renderer != RendererNone
}

func (m *Manager) SetRefreshHook(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refresh = fn
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.activeCancel != nil {
		m.activeCancel()
		m.activeCancel = nil
	}
	m.cancelSixelLocked()
	if m.prefetchCancel != nil {
		m.prefetchCancel()
		m.prefetchCancel = nil
	}
	if m.ueberzug != nil {
		_ = m.ueberzug.Close()
		m.ueberzug = nil
	}
}

func (m *Manager) Clear() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	m.sequence++
	m.itemKey = ""
	m.itemPath = ""
	m.pendingRender = false
	if m.activeCancel != nil {
		m.activeCancel()
		m.activeCancel = nil
	}
	if m.prefetchCancel != nil {
		m.prefetchCancel()
		m.prefetchCancel = nil
	}
	m.cancelSixelLocked()
	m.clearLocked()
}

// cancelSixelLocked cancels the in-flight sixel pipeline, if any. Caller must
// hold m.mu.
func (m *Manager) cancelSixelLocked() {
	if m.sixelCancel != nil {
		m.sixelCancel()
		m.sixelCancel = nil
	}
}

func (m *Manager) Update(item Item, rect Rect) {
	if rect.W <= 0 || rect.H <= 0 {
		return
	}

	key := itemKey(item)
	if key == "" || strings.TrimSpace(item.ThumbnailURL) == "" {
		m.Clear()
		return
	}

	path := m.cachePath(item.ThumbnailURL)

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	changedRect := rect != m.region
	changedItem := key != m.itemKey || path != m.itemPath
	if changedRect {
		m.setRegionLocked(rect)
	}
	// A prior render was coalesced away while another was in flight. Force a
	// render of the current item even though it's unchanged: the stale render
	// that freed the gate kicked a refresh, and without this the dedup below
	// would swallow that recovery and the image would never paint until the
	// user navigates (issue: images missing on fast selection).
	forceRender := m.pendingRender
	m.pendingRender = false
	if !changedItem && !changedRect && fileExists(path) && !forceRender {
		m.mu.Unlock()
		return
	}
	m.itemKey = key
	m.itemPath = path
	m.sequence++
	seq := m.sequence
	if m.activeCancel != nil {
		m.activeCancel()
		m.activeCancel = nil
	}
	// Selection changed: cancel any in-flight sixel en/decode for the old
	// item so the decode slot frees up immediately for this item.
	m.cancelSixelLocked()
	if fileExists(path) {
		m.mu.Unlock()
		m.renderCached(path, rect)
		return
	}
	if _, ok := m.inflight[path]; ok {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.activeCancel = cancel
	m.inflight[path] = struct{}{}
	m.mu.Unlock()

	go func(gen uint64, item Item, rect Rect, path string) {
		defer func() {
			m.mu.Lock()
			if m.activeCancel != nil && m.sequence == gen {
				m.activeCancel()
				m.activeCancel = nil
			}
			m.mu.Unlock()
		}()
		if err := m.ensureThumbnail(ctx, item.ThumbnailURL, path); err != nil {
			m.mu.Lock()
			delete(m.inflight, path)
			m.mu.Unlock()
			return
		}

		m.mu.Lock()
		delete(m.inflight, path)
		stillCurrent := !m.closed && m.sequence == gen && m.itemKey == itemKey(item) && m.itemPath == path && m.region == rect
		if stillCurrent {
			// The thumbnail just finished downloading for the item the user is
			// looking at. Mark it so the refresh below force-renders it; the
			// plain dedup would otherwise swallow it and the first image for a
			// brand-new item would never paint (issue: images missing on fast
			// selection).
			m.pendingRender = true
		}
		refresh := m.refresh
		m.mu.Unlock()
		if stillCurrent && refresh != nil {
			refresh()
		}
	}(seq, item, rect, path)
}

func (m *Manager) Prefetch(items []Item) {
	if len(items) == 0 {
		return
	}
	go func(items []Item) {
		m.mu.Lock()
		if m.prefetchCancel != nil {
			m.prefetchCancel()
			m.prefetchCancel = nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		m.prefetchCancel = cancel
		m.mu.Unlock()

		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for _, item := range items {
			item := item
			if ctx.Err() != nil {
				break
			}
			if strings.TrimSpace(item.ThumbnailURL) == "" {
				continue
			}
			path := m.cachePath(item.ThumbnailURL)
			if fileExists(path) {
				continue
			}
			m.mu.Lock()
			if m.closed {
				m.mu.Unlock()
				return
			}
			if _, ok := m.inflight[path]; ok {
				m.mu.Unlock()
				continue
			}
			m.inflight[path] = struct{}{}
			m.mu.Unlock()

			sem <- struct{}{}
			wg.Add(1)
			go func(item Item, path string) {
				defer wg.Done()
				defer func() { <-sem }()
				if err := m.ensureThumbnail(ctx, item.ThumbnailURL, path); err != nil {
					m.mu.Lock()
					delete(m.inflight, path)
					m.mu.Unlock()
					return
				}
				m.mu.Lock()
				delete(m.inflight, path)
				stillCurrent := !m.closed && m.itemKey == itemKey(item) && m.itemPath == path
				if stillCurrent {
					m.pendingRender = true
				}
				refresh := m.refresh
				m.mu.Unlock()
				if stillCurrent && refresh != nil {
					refresh()
				}
			}(item, path)
		}
		wg.Wait()
		m.mu.Lock()
		if m.prefetchCancel != nil {
			m.prefetchCancel()
			m.prefetchCancel = nil
		}
		m.mu.Unlock()
	}(append([]Item(nil), items...))
}

func (m *Manager) cachePath(thumbURL string) string {
	sum := crc32.ChecksumIEEE([]byte(strings.TrimSpace(thumbURL)))
	name := fmt.Sprintf("%08x.jpg", sum)
	return filepath.Join(m.cacheDir, name)
}

func (m *Manager) ensureThumbnail(ctx context.Context, thumbURL, dest string) error {
	if fileExists(dest) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, thumbURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected thumbnail status: %d", resp.StatusCode)
	}

	tmp := dest + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (m *Manager) renderCached(path string, rect Rect) {
	m.mu.Lock()
	renderer := m.renderer
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return
	}

	switch renderer {
	case RendererKitty:
		m.renderKitty(path, m.imageRect(rect))
	case RendererUeberzug:
		m.renderUeberzug(path, m.imageRect(rect))
	case RendererSixel:
		m.renderSixel(path, m.imageRect(rect))
	}
}

func (m *Manager) renderKitty(path string, rect Rect) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	// During the failure grace period, skip rendering entirely instead of
	// re-encoding a pathological image on every frame.
	if time.Now().Before(m.kittyFailUntil) {
		m.mu.Unlock()
		return
	}
	// Coalesce: only one kitty encode may be in flight. Rapid scrolling
	// otherwise decodes and encodes an image per frame and floods the event
	// queue with refresh events. The dropped render is recorded so Update()
	// can force a re-render once the gate clears.
	if m.kittyInFlight {
		m.pendingRender = true
		m.mu.Unlock()
		return
	}
	m.kittyInFlight = true
	gen := m.sequence
	cellW, cellH := m.cellW, m.cellH
	m.kittyImageID++
	imageID := m.kittyImageID
	deleteID := m.kittyPlacedID
	m.mu.Unlock()

	go m.renderKittyAsync(path, rect, gen, imageID, deleteID, cellW, cellH)
}

// renderKittyAsync decodes, fits the thumbnail to the rect, and emits raw
// kitty graphics off the main thread, then hands the finished APC sequence to
// the event loop via a KittyBurst so it can be flushed without racing tcell.
func (m *Manager) renderKittyAsync(path string, rect Rect, gen uint64, imageID, deleteID uint32, cellW, cellH int) {
	// Always clear the in-flight flag so later frames can retry.
	defer func() {
		m.mu.Lock()
		m.kittyInFlight = false
		m.mu.Unlock()
	}()

	img, err := decodeImage(context.Background(), path)
	if err == nil {
		// Scale down to fit the cell rectangle, preserving aspect ratio
		// (kitten icat --place semantics: no upscaling). The kitty placement
		// below then occupies exactly the image's own cell size instead of
		// stretching it across the whole rectangle.
		img = fitImage(img, rect.W*cellW, rect.H*cellH)
	}
	if err != nil {
		m.markKittyFailed()
		return
	}

	// kitten icat (`--unicode-placeholder --place`, matching git HEAD): scale
	// once sharply to fit (Lanczos, no upscale), then send `c=width_cells,
	// r=height_cells`. This renders the image `cellsW x cellsH` cells — the
	// full preview size — sharply, not smaller/natural, not stretched.
	cw := cellW
	if cw < 1 {
		cw = 1
	}
	ch := cellH
	if ch < 1 {
		ch = 1
	}
	b := img.Bounds()
	cellsW := (b.Dx() + cw - 1) / cw
	if cellsW < 1 {
		cellsW = 1
	}
	if cellsW > rect.W {
		cellsW = rect.W
	}
	cellsH := (b.Dy() + ch - 1) / ch
	if cellsH < 1 {
		cellsH = 1
	}
	if cellsH > rect.H {
		cellsH = rect.H
	}

	// f=100 PNG + single Lanczos fit + `c=cellsW,r=cellsH` + C=1 (kitten icat).
	payload, err := encodeKittyGraphics(img, cellsW, cellsH, imageID, deleteID)
	if err != nil {
		m.markKittyFailed()
		return
	}

	// The selection may have moved while the image was encoding. If so,
	// discard it and kick a redraw so the current selection gets rendered.
	m.mu.Lock()
	if m.closed || m.sequence != gen || m.itemPath != path || m.imageRect(m.region) != rect {
		if !m.closed {
			m.pendingRender = true
		}
		refreshFn := m.refresh
		m.mu.Unlock()
		if refreshFn != nil {
			refreshFn()
		}
		return
	}
	// Place at the rect's top-left, horizontally centered within it
	// (kitten icat --place --align=center); C=1 keeps the cursor put.
	posX := rect.X + (rect.W-cellsW)/2
	if posX < rect.X {
		posX = rect.X
	}
	prefix := m.gotoPrefix(Rect{X: posX, Y: rect.Y})
	m.mu.Unlock()

	burst := &KittyBurst{Gen: gen, ImageID: imageID, CursorPrefix: prefix, Payload: payload}

	m.mu.Lock()
	screen := m.screen
	m.mu.Unlock()
	if screen == nil {
		return
	}

	// Post to the event loop. Retry briefly if the queue is momentarily full
	// (PostEvent drops events rather than blocking, and a dropped burst means
	// the image never paints, so a couple of quick retries are worth it).
	for i := 0; i < 5; i++ {
		if err := screen.PostEvent(tcell.NewEventInterrupt(burst)); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// markKittyFailed enters the failure grace period so a pathological image
// isn't re-encoded on every frame while the user scrolls.
func (m *Manager) markKittyFailed() {
	m.mu.Lock()
	m.kittyFailUntil = time.Now().Add(kittyRetryWait)
	m.mu.Unlock()
}

// FlushKitty emits a completed kitty graphics burst to the TTY. It must be
// called from the event loop thread so the write is serialized with tcell's
// own flushes (issue: uncoordinated TTY writes between tcell and Kitty).
// Bursts whose generation no longer matches are dropped — the region was
// cleared or the selection moved while the image was rendering.
func (m *Manager) FlushKitty(b *KittyBurst) {
	if b == nil {
		return
	}
	m.mu.Lock()
	closed := m.closed
	stale := m.sequence != b.Gen
	if !closed && !stale && b.ImageID != 0 {
		m.kittyPlacedID = b.ImageID
	}
	m.mu.Unlock()
	if closed || stale {
		return
	}

	m.ttyMu.Lock()
	defer m.ttyMu.Unlock()
	if m.tty == nil {
		return
	}
	// Positioning must not disturb tcell's own cursor tracking. The cursor
	// prefix moves the cursor to the image origin for the kitty placement,
	// so wrap the whole burst in DECSC/DECRC (ESC 7 / ESC 8): the cursor
	// returns to exactly where tcell left it. C=1 in the kitty command
	// keeps kitty itself from moving the cursor after placement. Everything
	// goes out in one serialized write sequence under ttyMu so it can never
	// interleave with tcell's Show() output or a sixel burst.
	_, _ = io.WriteString(m.tty, "\x1b7")
	if len(b.CursorPrefix) > 0 {
		_, _ = m.tty.Write(b.CursorPrefix)
	}
	if len(b.Payload) > 0 {
		_, _ = m.tty.Write(b.Payload)
	}
	_, _ = io.WriteString(m.tty, "\x1b8")
}

// clearKittyGraphics deletes the image gotube placed (by id, so images owned
// by other applications are untouched). It is a tiny synchronous write with no
// subprocess, so it can never stall on IPC the way `kitten icat --clear` could.
// It is used to reset kitty's graphics state before clearing the region and
// before handing the terminal to mpv.
func (m *Manager) clearKittyGraphics() {
	m.ttyMu.Lock()
	defer m.ttyMu.Unlock()
	if m.tty == nil {
		return
	}
	id := m.kittyPlacedID
	m.kittyPlacedID = 0
	if payload := deleteKittyImage(id); payload != nil {
		_, _ = m.tty.Write(payload)
		return
	}
	// No image id was recorded (for example the renderer was forced after a
	// failed detection); fall back to deleting all placements.
	_, _ = io.WriteString(m.tty, "\x1b_Ga=d\x1b\\")
}

func (m *Manager) clearRegion(rect Rect) {
	if m.screen == nil || rect.W <= 0 || rect.H <= 0 {
		return
	}
	// LockRegion prevents tcell from redrawing characters in a rectangle.
	// For kitty and sixel it is useless (both are terminal-side graphics
	// overlays, not cell content) and it only interferes with tcell's
	// rendering, so it is skipped for those renderers (issue: LockRegion
	// ineffective for kitty graphics).
	lockable := m.renderer != RendererKitty && m.renderer != RendererSixel
	if lockable {
		m.screen.LockRegion(rect.X, rect.Y, rect.W, rect.H, false)
	}
	for y := rect.Y; y < rect.Y+rect.H; y++ {
		for x := rect.X; x < rect.X+rect.W; x++ {
			m.screen.SetContent(x, y, ' ', nil, tcell.StyleDefault)
		}
	}
	m.screen.Show()
	if lockable {
		m.screen.LockRegion(rect.X, rect.Y, rect.W, rect.H, true)
	}
}

func (m *Manager) renderUeberzug(path string, rect Rect) {
	if m.ueberzug == nil {
		return
	}
	_ = m.ueberzug.Show(path, rect)
}

func (m *Manager) imageRect(rect Rect) Rect {
	if rect.W <= 2 || rect.H <= 2 {
		return rect
	}
	insetX := 1
	if rect.W < 18 {
		insetX = 0
	}
	if rect.W <= insetX*2 {
		return rect
	}
	return Rect{
		X: rect.X + insetX,
		Y: rect.Y,
		W: rect.W - insetX*2,
		H: rect.H,
	}
}

func (m *Manager) clearLocked() {
	// For kitty, delete the GPU overlays first via a raw (non-blocking)
	// escape, then clear the cells, so the background redraw never fights a
	// stale image (issue: missing kitty graphics cleanup).
	if m.renderer == RendererKitty {
		m.clearKittyGraphics()
	}
	// Sixel needs no equivalent of kitty's delete-all: sixel graphics are a
	// cell-bound layer, so filling the region with background cells below
	// covers and clears a previously emitted image. Any in-flight burst for a
	// stale generation is dropped by the generation check in FlushSixel.
	m.clearRegion(m.region)
	switch m.renderer {
	case RendererUeberzug:
		if m.ueberzug != nil {
			_ = m.ueberzug.Clear()
		}
	}
}

func (m *Manager) setRegionLocked(rect Rect) {
	if m.region == rect {
		return
	}
	if m.screen == nil {
		m.region = rect
		return
	}
	// LockRegion only makes sense for renderers whose images live in cell
	// content (ueberzug). Kitty and sixel images are graphics overlays, so
	// locking the region buys nothing and can fight tcell's own redraws
	// (issue: LockRegion ineffective for kitty graphics).
	lockable := m.renderer != RendererKitty && m.renderer != RendererSixel
	if lockable && m.region.W > 0 && m.region.H > 0 {
		m.screen.LockRegion(m.region.X, m.region.Y, m.region.W, m.region.H, false)
	}
	m.region = rect
	if lockable && rect.W > 0 && rect.H > 0 {
		m.screen.LockRegion(rect.X, rect.Y, rect.W, rect.H, true)
	}
}

func previewCacheDir() string {
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "gotube", "preview_images")
}

func itemKey(item Item) string {
	if strings.TrimSpace(item.Key) != "" {
		return item.Key
	}
	return item.ThumbnailURL
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() > 0
}

func commandExists(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func newPreviewHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:    10,
			IdleConnTimeout: 60 * time.Second,
		},
	}
}

const (
	maxCacheSize  = 500 * 1024 * 1024 // 500 MB max cache
	maxCacheFiles = 2000              // 2000 files max
)

func CleanupCache(dir string, maxAgeHours int) {
	if maxAgeHours <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-time.Duration(maxAgeHours) * time.Hour)

	type entryInfo struct {
		name string
		info os.FileInfo
	}
	var aged []entryInfo
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		} else {
			aged = append(aged, entryInfo{name: entry.Name(), info: info})
		}
	}

	// Enforce max file count (oldest first)
	if len(aged) > maxCacheFiles {
		sort.Slice(aged, func(i, j int) bool {
			return aged[i].info.ModTime().Before(aged[j].info.ModTime())
		})
		for _, e := range aged[maxCacheFiles:] {
			_ = os.Remove(filepath.Join(dir, e.name))
		}
		aged = aged[:maxCacheFiles]
	}

	// Enforce max total size (oldest first)
	var totalSize int64
	for _, e := range aged {
		totalSize += e.info.Size()
	}
	if totalSize > maxCacheSize {
		sort.Slice(aged, func(i, j int) bool {
			return aged[i].info.ModTime().Before(aged[j].info.ModTime())
		})
		for _, e := range aged {
			if totalSize <= maxCacheSize {
				break
			}
			totalSize -= e.info.Size()
			_ = os.Remove(filepath.Join(dir, e.name))
		}
	}
}
