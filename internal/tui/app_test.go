package tui

import (
	"testing"

	"github.com/gdamore/tcell/v2"

	"github.com/user/gotube/internal/preview"
)

// Complex scripts such as Bengali have grapheme clusters whose uniseg width
// differs from the single cell modern terminals draw for them. Incremental
// repaints then drift from the physical terminal and duplicate words on
// unchanged title rows. invalidateOutsidePreview forces a full repaint of the
// text cells while leaving the graphics pane untouched.
func TestInvalidateOutsidePreview(t *testing.T) {
	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	screen.SetSize(120, 35)

	app := &App{
		screen: screen,
		model:  &Model{width: 120, height: 35},
		previewRect: preview.Rect{
			X: 0, Y: 2, W: 42, H: 32,
		},
	}
	screen.Fill(' ', tcell.StyleDefault)
	screen.Show() // all cells start clean

	app.invalidateOutsidePreview()
	cells := screen.(interface{ GetCells() *tcell.CellBuffer }).GetCells()

	for _, tc := range []struct {
		x, y int
		want bool
	}{
		{0, 0, true},    // header
		{119, 34, true}, // status bar
		{42, 2, true},   // divider
		{43, 2, true},   // video list
		{0, 2, false},   // inside preview pane
		{41, 33, false}, // inside preview pane
	} {
		if got := cells.Dirty(tc.x, tc.y); got != tc.want {
			t.Errorf("Dirty(%d, %d) = %v, want %v", tc.x, tc.y, got, tc.want)
		}
	}
}
