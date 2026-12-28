package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime"
	"sync"

	"github.com/ZacxDev/comic-flex/internal/layout"
	"github.com/ZacxDev/comic-flex/internal/lookahead"
	"github.com/gotk3/gotk3/gdk"
)

// This file prepares pages ahead of time so that a page turn only has to hand GTK
// a finished picture. internal/lookahead decides WHICH pages and when; this file
// says what a page is and how one is made.

// pageBudget is the most memory prepared pages may use.
//
// What is cached is the FINISHED page, already scaled into the layout box, so
// showing one costs no fetch, decode or scale. On the 3840x2160 panel a two-up
// page is 3840*2160*3 = 24.9 MB, and the plan holds at most four: the page on
// screen (which GTK is holding anyway), the next two and the previous one, i.e.
// 99.5 MB. A full-screen page with an alpha channel is 33.2 MB, 132.7 MB for four,
// which is the worst case and just fits. The Pi has about 545 MB free.
const pageBudget = 128 << 20

// How far to prepare: the next page, then the one after, then the previous one.
const (
	preloadAhead  = 2
	preloadBehind = 1
)

// pageSpec identifies one finished page. Everything that changes its pixels is in
// here, so a view-mode switch or a new layout box needs no invalidation: the old
// pages are simply no longer the ones being asked for.
type pageSpec struct {
	two         bool
	left, right string // right is only set when two is
	box         layout.Box
}

func (p pageSpec) String() string {
	if p.two {
		return fmt.Sprintf("%q and %q", p.left, p.right)
	}
	return fmt.Sprintf("%q", p.left)
}

// specFor builds the pageSpec for a page as navState.pageLocked reports it. The
// two-up view reports ONE key when both halves are the same position.
func specFor(mode ViewMode, keys []string, box layout.Box) pageSpec {
	if mode != ViewLandscapeTwo {
		return pageSpec{left: keys[0], box: box}
	}
	return pageSpec{two: true, left: keys[0], right: keys[len(keys)-1], box: box}
}

func newPages(iv *ImageViewer) *lookahead.Pages[pageSpec, *gdk.Pixbuf] {
	return lookahead.New(lookahead.Config[pageSpec, *gdk.Pixbuf]{
		Load:   iv.loadPage,
		Size:   func(pb *gdk.Pixbuf) int64 { return int64(pb.GetRowstride()) * int64(pb.GetHeight()) },
		Budget: pageBudget,
		Post:   idleOnce,
		// Pixel data lives on the C heap, where the Go collector cannot see its
		// size, so dropping the last reference frees nothing until a collection
		// happens to run. Nothing here unrefs a pixbuf by hand: a render may still
		// be using it, and reachability is the one thing that knows.
		Reclaim: runtime.GC,
		PreloadFailed: func(p pageSpec, err error) {
			log.Printf("Unable to prepare %s: %v", p, err)
		},
	})
}

// showPage gets page and passes it to draw on the GTK thread, unless a later page
// turn replaces it first. It must be called on the GTK thread. settled runs once,
// after draw or when it is certain draw will not run.
//
// A page that cannot be loaded is logged and skipped, which leaves the previous
// comic on the display.
func (iv *ImageViewer) showPage(page pageSpec, settled func(), draw func(*gdk.Pixbuf)) {
	iv.pages.Show(page, iv.neighbours(page.box), func(pixbuf *gdk.Pixbuf, err error) {
		defer settled()
		if errors.Is(err, lookahead.ErrSuperseded) {
			return
		}
		if err != nil {
			log.Printf("Unable to show %s: %v", page, err)
			return
		}
		draw(pixbuf)
		// gotk3 passes C a bare pointer, so pixbuf counts as unused as soon as the
		// call begins, and loads on other threads run the collector.
		runtime.KeepAlive(pixbuf)
		// The box was read before the load, and a rotation may have finished since.
		// Its own relayout compared against the page BEFORE this one and could have
		// found nothing to do.
		if iv.layoutBox() != page.box {
			iv.scheduleRelayout(idleOnce)
		}
	})
}

// neighbours is what to prepare around the selected page, most wanted first.
func (iv *ImageViewer) neighbours(box layout.Box) []pageSpec {
	nav, mode := iv.navigation()
	_, ahead, behind := nav.lookAround(mode, preloadAhead, preloadBehind)
	specs := make([]pageSpec, 0, len(ahead)+len(behind))
	for _, keys := range append(ahead, behind...) {
		specs = append(specs, specFor(mode, keys, box))
	}
	return specs
}

// refreshPreloads prepares the selected page and its neighbours without drawing
// anything, for when the gallery changed under a page that stays up. It reads the
// layout box, so it must run on the GTK thread.
func (iv *ImageViewer) refreshPreloads() {
	nav, mode := iv.navigation()
	keys := nav.pageLocked(mode)
	if keys == nil {
		return
	}
	box := iv.layoutBox()
	iv.pages.Preload(append([]pageSpec{specFor(mode, keys, box)}, iv.neighbours(box)...))
}

// loadPage makes one finished page. It runs OFF the GTK thread and so may touch
// pixbufs, which are plain memory, but no widget and no window geometry.
//
// 🔴 runtime.KeepAlive after the last use of a pixbuf is not decoration. gotk3
// hands C a bare pointer, so the collector may finalise the wrapper, and free the
// pixels, while the C call is still reading them. Collections run on other
// threads during these calls (Reclaim above), which makes that likely rather than
// unlucky.
func (iv *ImageViewer) loadPage(ctx context.Context, page pageSpec) (*gdk.Pixbuf, error) {
	if page.two {
		return iv.loadTwoUp(ctx, page)
	}
	pixbuf, err := iv.store.LoadImage(ctx, page.left)
	if err != nil {
		return nil, fmt.Errorf("unable to load image: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	scaled, err := scaleToFit(pixbuf, page.box.W, page.box.H)
	runtime.KeepAlive(pixbuf)
	if err != nil {
		return nil, fmt.Errorf("unable to scale pixbuf: %w", err)
	}
	return scaled, nil
}

func (iv *ImageViewer) loadTwoUp(ctx context.Context, page pageSpec) (*gdk.Pixbuf, error) {
	// Load both images in parallel
	var leftPb, rightPb *gdk.Pixbuf
	var leftErr, rightErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		leftPb, leftErr = iv.store.LoadImage(ctx, page.left)
	}()
	go func() {
		defer wg.Done()
		rightPb, rightErr = iv.store.LoadImage(ctx, page.right)
	}()
	wg.Wait()

	if leftErr != nil {
		return nil, fmt.Errorf("unable to load left image: %w", leftErr)
	}
	if rightErr != nil {
		return nil, fmt.Errorf("unable to load right image: %w", rightErr)
	}

	// Layout: [margin][left image][gap][right image][margin], each image centred
	// vertically in the canvas. All of that arithmetic is layout.TwoUp, so it is
	// testable without a display.
	box := page.box
	plan := layout.TwoUp(box, leftPb.GetWidth(), leftPb.GetHeight(), rightPb.GetWidth(), rightPb.GetHeight())

	// A box too narrow to hold two images either side of the gap leaves a
	// non-positive scale target. ScaleSimple does return an error for that, but
	// only after gdk_pixbuf emits a g_return_val_if_fail critical, so say it
	// plainly here instead.
	if plan.Left.ScaleW < 1 || plan.Left.ScaleH < 1 || plan.Right.ScaleW < 1 || plan.Right.ScaleH < 1 {
		return nil, fmt.Errorf("unable to lay two images out in a %dx%d box", box.W, box.H)
	}

	// The canvas is opaque black, so it needs no alpha channel. Leaving that out
	// saves a quarter of what every cached page costs.
	canvas, err := gdk.PixbufNew(gdk.COLORSPACE_RGB, false, 8, plan.CanvasW, plan.CanvasH)
	if err != nil {
		return nil, fmt.Errorf("unable to create canvas: %w", err)
	}
	canvas.Fill(0x000000FF)

	if err := composeHalf(ctx, canvas, leftPb, plan.Left); err != nil {
		return nil, fmt.Errorf("left image: %w", err)
	}
	if err := composeHalf(ctx, canvas, rightPb, plan.Right); err != nil {
		return nil, fmt.Errorf("right image: %w", err)
	}
	return canvas, nil
}

// composeHalf scales one image to its allocated space and draws it on the canvas.
// Never crop - always scale to fit entirely within bounds.
func composeHalf(ctx context.Context, canvas, src *gdk.Pixbuf, at layout.Placement) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	scaled, err := src.ScaleSimple(at.ScaleW, at.ScaleH, gdk.INTERP_BILINEAR)
	runtime.KeepAlive(src)
	if err != nil {
		return fmt.Errorf("unable to scale: %w", err)
	}
	// dest_x/y: where to start writing in dest
	// dest_width/height: how many pixels to write (clamped to canvas bounds)
	// offset_x/y: maps source (0,0) to this dest coordinate
	if at.Visible() {
		scaled.Composite(canvas, at.X, at.Y, at.DestW, at.DestH,
			float64(at.X), float64(at.Y), 1.0, 1.0, gdk.INTERP_BILINEAR, 255)
	}
	runtime.KeepAlive(scaled)
	runtime.KeepAlive(canvas)
	return nil
}
