package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ZacxDev/comic-flex/internal/layout"
	"github.com/ZacxDev/comic-flex/internal/lookahead"
	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
)

// waitUntil polls for something a background load does.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---------------------------------------------------------------------------
// target, ahead and behind
// ---------------------------------------------------------------------------

type pages = [][]string

func TestTargetAheadAndBehind(t *testing.T) {
	five := []string{"a", "b", "c", "d", "e"}
	turn := func(n int) func(*ImageViewer) {
		return func(iv *ImageViewer) {
			for range n {
				iv.advance(iv.stepSize())
			}
		}
	}
	queued := func(at int, keys []string, turns int) func(*ImageViewer) {
		return func(iv *ImageViewer) {
			iv.gotoIndex(at)
			iv.setQueue(keys)
			turn(turns)(iv)
		}
	}
	at := func(i int) func(*ImageViewer) { return func(iv *ImageViewer) { iv.gotoIndex(i) } }

	for _, tc := range []struct {
		name   string
		mode   ViewMode
		images []string
		setup  func(*ImageViewer)
		target []string
		ahead  pages
		behind pages
	}{
		{"single, at the front", ViewLandscapeSingle, five, at(0),
			[]string{"a"}, pages{{"b"}, {"c"}, {"d"}, {"e"}}, pages{{"e"}, {"d"}}},
		{"portrait, wrapping forwards", ViewPortraitSingle, five, at(3),
			[]string{"d"}, pages{{"e"}, {"a"}, {"b"}, {"c"}}, pages{{"c"}, {"b"}}},
		{"two-up, at the front", ViewLandscapeTwo, five, at(0),
			[]string{"a", "b"}, pages{{"c", "d"}, {"e", "a"}, {"b", "c"}, {"d", "e"}}, pages{{"d", "e"}, {"b", "c"}}},
		{"two-up, the odd last image pairs with the first", ViewLandscapeTwo, five, at(4),
			[]string{"e", "a"}, pages{{"b", "c"}, {"d", "e"}, {"a", "b"}, {"c", "d"}}, pages{{"c", "d"}, {"a", "b"}}},
		{"single, one image", ViewLandscapeSingle, []string{"a"}, at(0),
			[]string{"a"}, pages{{"a"}, {"a"}, {"a"}, {"a"}}, pages{{"a"}, {"a"}}},
		{"two-up, one image", ViewLandscapeTwo, []string{"a"}, at(0),
			[]string{"a"}, pages{{"a"}, {"a"}, {"a"}, {"a"}}, pages{{"a"}, {"a"}}},
		{"single, no images", ViewLandscapeSingle, nil, at(0), nil, nil, nil},
		{"two-up, no images", ViewLandscapeTwo, nil, at(0), nil, nil, nil},

		// The gallery was interrupted at c, so it carries on at d.
		{"queue, first page, runs out and the gallery resumes", ViewLandscapeSingle, five,
			queued(2, []string{"e", "gone", "a", "b"}, 1),
			[]string{"e"}, pages{{"a"}, {"b"}, {"d"}, {"e"}}, pages{{"e"}, {"e"}}},
		{"queue, in the middle", ViewLandscapeSingle, five,
			queued(2, []string{"e", "gone", "a", "b"}, 2),
			[]string{"a"}, pages{{"b"}, {"d"}, {"e"}, {"a"}}, pages{{"e"}, {"e"}}},
		{"queue, last page", ViewLandscapeSingle, five,
			queued(2, []string{"e", "gone", "a", "b"}, 3),
			[]string{"b"}, pages{{"d"}, {"e"}, {"a"}, {"b"}}, pages{{"a"}, {"e"}}},
		{"queue, over", ViewLandscapeSingle, five,
			queued(2, []string{"e", "gone", "a", "b"}, 4),
			[]string{"d"}, pages{{"e"}, {"a"}, {"b"}, {"c"}}, pages{{"c"}, {"b"}}},
		{"two-up queue, its odd last page stands alone", ViewLandscapeTwo, five,
			queued(0, []string{"e", "c", "a"}, 1),
			[]string{"e", "c"}, pages{{"a"}, {"c", "d"}, {"e", "a"}, {"b", "c"}}, pages{{"e", "c"}, {"e", "c"}}},
		{"two-up queue, on that odd last page", ViewLandscapeTwo, five,
			queued(0, []string{"e", "c", "a"}, 2),
			[]string{"a"}, pages{{"c", "d"}, {"e", "a"}, {"b", "c"}, {"d", "e"}}, pages{{"e", "c"}, {"e", "c"}}},
		{"queue of which nothing is left", ViewLandscapeSingle, five,
			queued(2, []string{"gone", "lost"}, 0),
			[]string{"c"}, pages{{"d"}, {"e"}, {"a"}, {"b"}}, pages{{"b"}, {"a"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			iv := newControlTestViewer(30, tc.images...)
			iv.setViewModeState(tc.mode)
			tc.setup(iv)

			before, _ := iv.navigation()
			got := iv.snapshot()
			after, _ := iv.navigation()

			if !reflect.DeepEqual(got.target, tc.target) {
				t.Errorf("target = %v, want %v", got.target, tc.target)
			}
			if !reflect.DeepEqual(got.ahead, tc.ahead) {
				t.Errorf("ahead = %v, want %v", got.ahead, tc.ahead)
			}
			if !reflect.DeepEqual(got.behind, tc.behind) {
				t.Errorf("behind = %v, want %v", got.behind, tc.behind)
			}
			if !reflect.DeepEqual(before, after) {
				t.Errorf("looking ahead moved the viewer:\n%+v\n%+v", before, after)
			}

			// The prediction is only worth sending if the turns really go there.
			for i, want := range tc.ahead {
				iv.advance(iv.stepSize())
				if got := iv.snapshot().target; !reflect.DeepEqual(got, want) {
					t.Fatalf("turn %d went to %v, ahead said %v", i+1, got, want)
				}
			}
		})
	}
}

func TestBehindIsWhereTurningBackGoes(t *testing.T) {
	iv := newControlTestViewer(30, "a", "b", "c", "d", "e")
	iv.setViewModeState(ViewLandscapeTwo)
	iv.gotoIndex(1)
	for i, want := range (pages{{"e", "a"}, {"c", "d"}}) {
		if got := iv.snapshot().behind; i == 0 && !reflect.DeepEqual(got, pages{{"e", "a"}, {"c", "d"}}) {
			t.Fatalf("behind = %v", got)
		}
		iv.advance(-iv.stepSize())
		if got := iv.snapshot().target; !reflect.DeepEqual(got, want) {
			t.Fatalf("turn back %d went to %v, want %v", i+1, got, want)
		}
	}
}

// TestDuplicateKeysResolveToTheFirst pins what the key index must keep doing now
// that it is a map rather than a scan from the front.
func TestDuplicateKeysResolveToTheFirst(t *testing.T) {
	iv := newControlTestViewer(30, "a", "dup", "b", "dup")
	if i, ok := iv.indexOfKey("dup"); !ok || i != 1 {
		t.Fatalf("indexOfKey(dup) = %d, %v, want 1, true", i, ok)
	}
	iv.setImages([]string{"x"})
	if _, ok := iv.indexOfKey("dup"); ok {
		t.Fatal("a key that left the gallery still resolves")
	}
}

// ---------------------------------------------------------------------------
// Turning pages
// ---------------------------------------------------------------------------

// pageRig is a viewer whose page loads and GTK main loop are run by the test.
// There is no widget: gotk3 passes NULL for a nil one and GTK logs a critical, so
// everything after SetFromPixbuf, noteDisplayed included, still runs.
type pageRig struct {
	iv    *ImageViewer
	sched manualScheduler

	mu     sync.Mutex
	loaded []string
	gate   chan struct{} // one receive per load; closed means never wait
	fail   map[string]bool
}

func newPageRig(t *testing.T, mode ViewMode, images ...string) *pageRig {
	t.Helper()
	pixel, err := gdk.PixbufNew(gdk.COLORSPACE_RGB, false, 8, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	r := &pageRig{gate: make(chan struct{}), fail: map[string]bool{}}
	r.iv = newControlTestViewer(30, images...)
	r.iv.setViewModeState(mode)
	r.iv.pages = lookahead.New(lookahead.Config[pageSpec, *gdk.Pixbuf]{
		Load: func(ctx context.Context, p pageSpec) (*gdk.Pixbuf, error) {
			r.mu.Lock()
			r.loaded = append(r.loaded, p.left)
			bad := r.fail[p.left]
			r.mu.Unlock()
			select {
			case <-r.gate:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if bad {
				return nil, errors.New("not in the bucket")
			}
			return pixel, nil
		},
		Size:          func(*gdk.Pixbuf) int64 { return 1 },
		Budget:        100,
		Post:          r.sched.schedule,
		Reclaim:       func() {},
		PreloadFailed: func(pageSpec, error) {},
	})
	return r
}

func (r *pageRig) loads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.loaded...)
}

// drain runs the main loop until no page is being waited for.
func (r *pageRig) drain(t *testing.T) {
	t.Helper()
	waitUntil(t, "the page to be drawn", func() bool {
		r.sched.runAll()
		return !r.iv.pages.Waiting()
	})
}

func TestAHeldKeyMovesTheTargetEachPressAndDrawsOnlyTheLast(t *testing.T) {
	r := newPageRig(t, ViewLandscapeTwo, "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l")
	r.iv.noteDisplayed([]string{"a", "b"})
	g := gtkViewer{iv: r.iv}

	var drawn []string
	for i, want := range (pages{{"c", "d"}, {"e", "f"}, {"g", "h"}, {"i", "j"}}) {
		g.Next()
		got := g.Snapshot()
		if !reflect.DeepEqual(got.Target, want) {
			t.Fatalf("press %d: target = %v, want %v before any image has loaded", i+1, got.Target, want)
		}
		if !reflect.DeepEqual(got.Keys, []string{"a", "b"}) {
			t.Fatalf("press %d: keys = %v, but a b is what is on the display", i+1, got.Keys)
		}
		drawn = got.Keys
	}
	close(r.gate)
	waitUntil(t, "the page to be drawn", func() bool {
		r.sched.runAll()
		if keys := g.Snapshot().Keys; !reflect.DeepEqual(keys, drawn) {
			drawn = keys
			if !reflect.DeepEqual(keys, []string{"i", "j"}) {
				t.Fatalf("drew %v on the way to i j", keys)
			}
		}
		return !r.iv.pages.Waiting()
	})
	if got := g.Snapshot(); !reflect.DeepEqual(got.Keys, got.Target) || got.Keys[0] != "i" {
		t.Fatalf("settled on keys %v, target %v, want i j for both", got.Keys, got.Target)
	}
}

func TestTheNextTurnIsDrawnAtOnceFromTheCache(t *testing.T) {
	r := newPageRig(t, ViewLandscapeSingle, "a", "b", "c", "d", "e", "f")
	close(r.gate)
	r.iv.updateImage()
	r.drain(t)
	waitUntil(t, "the neighbours to be prepared", func() bool { return len(r.loads()) == 4 })
	if got, want := r.loads(), []string{"a", "b", "c", "f"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("loaded %v, want %v: the page, the next two, then the previous", got, want)
	}
	// The fourth load is recorded when it starts; let it land.
	time.Sleep(20 * time.Millisecond)

	g := gtkViewer{iv: r.iv}
	for _, want := range []string{"b", "a", "f"} {
		if want == "b" {
			g.Next()
		} else {
			g.Prev()
		}
		if got := g.Snapshot().Keys; !reflect.DeepEqual(got, []string{want}) {
			t.Fatalf("keys = %v as the turn returned, want [%s] with no wait", got, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAPageThatCannotBeLoadedLeavesThePreviousOneUp(t *testing.T) {
	r := newPageRig(t, ViewLandscapeSingle, "a", "b", "c")
	close(r.gate)
	r.fail["b"] = true
	r.iv.updateImage()
	r.drain(t)
	g := gtkViewer{iv: r.iv}

	g.Next()
	r.drain(t)
	got := g.Snapshot()
	if !reflect.DeepEqual(got.Keys, []string{"a"}) || !reflect.DeepEqual(got.Target, []string{"b"}) {
		t.Fatalf("keys %v, target %v, want a still on the display and b as the target", got.Keys, got.Target)
	}

	g.Next()
	r.drain(t)
	if got := g.Snapshot().Keys; !reflect.DeepEqual(got, []string{"c"}) {
		t.Fatalf("keys = %v after moving past the missing page, want [c]", got)
	}
}

func TestAViewModeSwitchDoesNotReuseTheOtherModesPages(t *testing.T) {
	box := layout.Box{W: 3840, H: 2160}
	if specFor(ViewLandscapeSingle, []string{"a"}, box) == specFor(ViewLandscapeTwo, []string{"a"}, box) {
		t.Error("one image alone and the same image twice are different pictures")
	}
	if specFor(ViewLandscapeTwo, []string{"a", "b"}, box) == specFor(ViewLandscapeTwo, []string{"b", "a"}, box) {
		t.Error("left and right were swapped without changing the page")
	}
	if specFor(ViewPortraitSingle, []string{"a"}, box) == specFor(ViewPortraitSingle, []string{"a"}, layout.Box{W: 2160, H: 3840}) {
		t.Error("a page scaled for another box would be reused")
	}
}

// TestTheSlideTimerWaitsForThePageItTurnedTo drives the real timer. With the load
// in the background, re-arming on the tick would let an interval shorter than a
// load replace every page before it was drawn.
func TestTheSlideTimerWaitsForThePageItTurnedTo(t *testing.T) {
	r := newPageRig(t, ViewLandscapeSingle, "a", "b", "c", "d", "e", "f")
	r.iv.setSlideInterval(1)
	r.iv.noteDisplayed([]string{"a"})
	r.iv.startSlideshow()
	t.Cleanup(func() { retireArmedTimer(t, r.iv) })
	first, _ := armedTimer(r.iv)

	tick := func(d time.Duration, done func() bool) {
		for end := time.Now().Add(d); time.Now().Before(end) && !done(); {
			glib.MainContextDefault().Iteration(false)
			time.Sleep(time.Millisecond)
		}
	}
	target := func() string { return r.iv.snapshot().target[0] }
	tick(3*time.Second, func() bool { return target() == "b" })

	// Well past another interval, and b is still loading.
	tick(1500*time.Millisecond, func() bool { return false })
	got := r.iv.snapshot()
	if got.target[0] != "b" || got.keys[0] != "a" {
		t.Fatalf("target %v, keys %v: the timer turned past a page before it was drawn", got.target, got.keys)
	}
	if got.secondsUntilNext != 0 {
		t.Fatalf("seconds_until_next = %d while the turn is overdue, want 0", got.secondsUntilNext)
	}
	if h, _ := armedTimer(r.iv); h != first {
		t.Fatalf("timer %d was armed while the page was still loading", h)
	}

	close(r.gate)
	r.drain(t)
	if h, _ := armedTimer(r.iv); h == first || !sourceIsArmed(h) {
		t.Fatal("no timer was armed once the page was up: the slideshow has stopped")
	}
	if got := r.iv.snapshot(); got.keys[0] != "b" || got.secondsUntilNext != 1 {
		t.Fatalf("keys %v, seconds_until_next %d, want b with its whole interval ahead of it", got.keys, got.secondsUntilNext)
	}
	tick(3*time.Second, func() bool { return target() == "c" })
	if target() != "c" {
		t.Fatal("the next slide never came")
	}
}

// TestTheTimerKeepsGoingWhenItsPageIsReplaced: the render the timer is waiting for
// can end by being superseded, and that must arm the next slide too.
func TestTheTimerKeepsGoingWhenItsPageIsReplaced(t *testing.T) {
	r := newPageRig(t, ViewLandscapeSingle, "a", "b", "c", "d", "e", "f")
	settled := 0
	r.iv.advance(1)
	r.iv.updateImageThen(func() { settled++ })
	if settled != 0 {
		t.Fatal("settled before the page loaded")
	}
	gtkViewer{iv: r.iv}.Next()
	if settled != 1 {
		t.Fatalf("settled ran %d times for a render that was replaced, want 1", settled)
	}
	close(r.gate)
	r.drain(t)
	if settled != 1 {
		t.Fatalf("settled ran %d times in the end, want 1", settled)
	}

	empty := newPageRig(t, ViewLandscapeTwo)
	empty.iv.updateImageThen(func() { settled++ })
	if settled != 2 {
		t.Fatal("a render with nothing to show never settled")
	}
}

func TestARescanPreparesTheNewNeighboursAndDropsTheOldPages(t *testing.T) {
	r := newPageRig(t, ViewLandscapeSingle, "a", "b", "c", "d")
	close(r.gate)
	r.iv.store = &instantStore{images: []string{"p", "q", "c", "s", "u"}}
	r.iv.gotoIndex(1)
	r.iv.updateImage()
	r.drain(t)
	waitUntil(t, "the first neighbours", func() bool { return len(r.loads()) == 4 })
	time.Sleep(20 * time.Millisecond)

	if !r.iv.scanImagesAsyncVia(r.sched.schedule) {
		t.Fatal("the rescan was refused")
	}
	waitUntil(t, "the new neighbours", func() bool {
		r.sched.runAll()
		return len(r.loads()) == 8
	})
	if got, want := r.loads()[4:], []string{"q", "c", "s", "p"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the rescan loaded %v, want %v (c again: its image may be a new one)", got, want)
	}
	if got := r.iv.snapshot().keys; !reflect.DeepEqual(got, []string{"b"}) {
		t.Fatalf("keys = %v: a rescan away from the first page must not redraw", got)
	}
}

// ---------------------------------------------------------------------------
// Making a page
// ---------------------------------------------------------------------------

func writePNG(t *testing.T, dir, name string, w, h int, c color.Color) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, pngBytes(t, w, h, c), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func pngBytes(t *testing.T, w, h int, c color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func rgbAt(pb *gdk.Pixbuf, x, y int) [3]byte {
	i := y*pb.GetRowstride() + x*pb.GetNChannels()
	px := pb.GetPixels()
	return [3]byte{px[i], px[i+1], px[i+2]}
}

func TestATwoUpPageIsFinishedAtTheSizeOfTheBox(t *testing.T) {
	dir := t.TempDir()
	red := writePNG(t, dir, "red.png", 100, 150, color.NRGBA{255, 0, 0, 255})
	// Half transparent, so it must be blended with the black behind it.
	blue := writePNG(t, dir, "blue.png", 100, 150, color.NRGBA{0, 0, 255, 128})
	iv := newControlTestViewer(30)
	iv.store = NewFileSystemStore(dir)

	pb, err := iv.loadPage(context.Background(), pageSpec{two: true, left: red, right: blue, box: layout.Box{W: 640, H: 300}})
	if err != nil {
		t.Fatal(err)
	}
	if pb.GetWidth() != 640 || pb.GetHeight() != 300 || pb.GetNChannels() != 3 {
		t.Fatalf("page is %dx%d with %d channels, want 640x300 with 3", pb.GetWidth(), pb.GetHeight(), pb.GetNChannels())
	}
	// Each image is 200x300, either side of a 40 px gap centred on x=320.
	for _, at := range []struct {
		x    int
		want [3]byte
	}{{50, [3]byte{0, 0, 0}}, {200, [3]byte{255, 0, 0}}, {320, [3]byte{0, 0, 0}}, {440, [3]byte{0, 0, 128}}, {600, [3]byte{0, 0, 0}}} {
		if got := rgbAt(pb, at.x, 150); got != at.want {
			t.Errorf("pixel at x=%d is %v, want %v", at.x, got, at.want)
		}
	}
}

func TestASinglePageIsScaledToTheBox(t *testing.T) {
	dir := t.TempDir()
	red := writePNG(t, dir, "red.png", 100, 150, color.NRGBA{255, 0, 0, 255})
	iv := newControlTestViewer(30)
	iv.store = NewFileSystemStore(dir)
	pb, err := iv.loadPage(context.Background(), pageSpec{left: red, box: layout.Box{W: 640, H: 300}})
	if err != nil {
		t.Fatal(err)
	}
	if pb.GetWidth() != 200 || pb.GetHeight() != 300 {
		t.Fatalf("page is %dx%d, want 200x300", pb.GetWidth(), pb.GetHeight())
	}
	if _, err := iv.loadPage(context.Background(), pageSpec{left: filepath.Join(dir, "gone.png"), box: layout.Box{W: 640, H: 300}}); err == nil {
		t.Error("a missing image did not fail the page")
	}
}

// TestFourFullScreenPagesFitTheBudget ties pageBudget to the panel it is for.
func TestFourFullScreenPagesFitTheBudget(t *testing.T) {
	const alphaPage = 3840 * 2160 * 4
	if pageBudget != 134217728 || 4*alphaPage != 132710400 || 4*alphaPage > pageBudget {
		t.Fatalf("budget %d, four of the largest pages %d", pageBudget, 4*alphaPage)
	}
	if n := 1 + preloadAhead + preloadBehind; n != 4 {
		t.Fatalf("the plan holds %d pages, but the budget was chosen for 4", n)
	}
}

// TestFreedPagesLeaveTheProcess is the other half of the budget: a dropped page
// has to give its memory back, or the cache is bounded and the process is not.
func TestFreedPagesLeaveTheProcess(t *testing.T) {
	returnImageMemory()
	runtime.GC()
	before := residentMB(t)

	// Shaped like real loads: several threads, images of mixed sizes, and small
	// allocations left behind in between.
	var keep sync.Map
	for round := range 12 {
		var wg sync.WaitGroup
		for w := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				for _, size := range [][2]int{{2000, 2500}, {1440, 2160}, {3840, 2160}} {
					pb, err := gdk.PixbufNew(gdk.COLORSPACE_RGB, false, 8, size[0], size[1])
					if err != nil {
						t.Error(err)
						return
					}
					pb.Fill(0x204060FF)
					runtime.KeepAlive(pb)
					small, err := gdk.PixbufNew(gdk.COLORSPACE_RGB, false, 8, 64, 64)
					if err != nil {
						t.Error(err)
						return
					}
					keep.Store([3]int{round, w, size[0]}, small)
				}
			}()
		}
		wg.Wait()
		runtime.GC()
	}

	waitUntil(t, "the freed pages to leave the process", func() bool {
		runtime.GC()
		return residentMB(t)-before < 40
	})
	keep.Clear()
}

// The test above sets the threshold itself, so on its own it would pass in a
// program that never does.
func TestMainSetsTheMallocThreshold(t *testing.T) {
	sites := packageCallSites(t, "returnImageMemory")
	if len(sites) != 1 || sites[0].Func != "main" {
		t.Fatalf("returnImageMemory is called from %v, want once, in main", sites)
	}
}

func residentMB(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		t.Skipf("no /proc: %v", err)
	}
	var total, resident int
	if _, err := fmt.Sscan(string(data), &total, &resident); err != nil {
		t.Fatal(err)
	}
	return resident * os.Getpagesize() >> 20
}

// s3Stub is just enough of an S3 server for one GetObject.
func s3Stub(t *testing.T, get http.HandlerFunc) *S3Store {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("location") {
			fmt.Fprint(w, `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></LocationConstraint>`)
			return
		}
		w.Header().Set("ETag", `"0123456789abcdef0123456789abcdef"`)
		w.Header().Set("Last-Modified", "Mon, 28 Dec 2026 00:00:00 GMT")
		get(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "testtest")
	s, err := NewS3Store(strings.TrimPrefix(srv.URL, "http://"), "comics", "", nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestS3ImagesDecodeInPiecesAndStopWhenAbandoned(t *testing.T) {
	// Noise-free PNGs compress to nothing, so pad past several chunks with pixels
	// that do not repeat.
	img := image.NewNRGBA(image.Rect(0, 0, 400, 300))
	seed := uint32(1)
	for i := range img.Pix {
		seed = seed*1664525 + 1013904223
		img.Pix[i] = byte(seed >> 24)
	}
	img.Set(7, 9, color.NRGBA{10, 20, 30, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	if b.Len() < 3*decodeChunk {
		t.Fatalf("the fixture is only %d bytes and does not span several chunks", b.Len())
	}

	s := s3Stub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(b.Len()))
		_, _ = w.Write(b.Bytes())
	})
	pb, err := s.LoadImage(context.Background(), "a.png")
	if err != nil {
		t.Fatal(err)
	}
	if pb.GetWidth() != 400 || pb.GetHeight() != 300 || rgbAt(pb, 7, 9) != [3]byte{10, 20, 30} {
		t.Fatalf("decoded %dx%d, pixel %v", pb.GetWidth(), pb.GetHeight(), rgbAt(pb, 7, 9))
	}

	started := make(chan struct{}, 1)
	stalled := s3Stub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(b.Len()))
		_, _ = w.Write(b.Bytes()[:1000])
		w.(http.Flusher).Flush()
		started <- struct{}{}
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(context.Background())
	failed := make(chan error, 1)
	go func() { _, err := stalled.LoadImage(ctx, "a.png"); failed <- err }()
	waitFor(t, started, "the download to start")
	cancel()
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("an abandoned download reported success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("an abandoned download kept running")
	}
}
