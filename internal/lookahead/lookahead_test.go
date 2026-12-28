package lookahead

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sync"
	"testing"
	"time"
)

// harness drives a Pages with loads that finish only when the test says so, and a
// display thread that runs only when the test runs it.
//
// A page is an int key and its value is "page <key>". Every page is 10 bytes
// unless sizes says otherwise.
type harness struct {
	t     *testing.T
	p     *Pages[int, string]
	sizes map[int]int64

	mu       sync.Mutex
	started  []int // every Load call, in order
	running  map[int]*load
	peak     int // most Load calls running at once
	posted   []func()
	failures []int
	shown    []string // what done was given, in order: a page, or the error
}

type load struct {
	ctx    context.Context
	result chan error
}

func newHarness(t *testing.T, budget int64) *harness {
	h := &harness{t: t, sizes: map[int]int64{}, running: map[int]*load{}}
	h.p = New(Config[int, string]{
		Load:   h.load,
		Budget: budget,
		Size: func(v string) int64 {
			var k int
			fmt.Sscanf(v, "page %d", &k)
			if n, ok := h.sizes[k]; ok {
				return n
			}
			return 10
		},
		Post: func(fn func()) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.posted = append(h.posted, fn)
		},
		Reclaim: func() {},
		PreloadFailed: func(k int, _ error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.failures = append(h.failures, k)
		},
	})
	return h
}

// load does NOT return when its context is cancelled. That is the awkward case:
// a decode that cannot be interrupted.
func (h *harness) load(ctx context.Context, k int) (string, error) {
	l := &load{ctx: ctx, result: make(chan error, 1)}
	h.mu.Lock()
	h.started = append(h.started, k)
	h.running[k] = l
	h.peak = max(h.peak, len(h.running))
	h.mu.Unlock()
	err := <-l.result
	return fmt.Sprintf("page %d", k), err
}

func (h *harness) until(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		ok := cond()
		h.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(100 * time.Microsecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.t.Fatalf("timed out waiting for %s (started %v, shown %v)", what, h.started, h.shown)
}

// loading waits for a load of k to be running and returns it.
func (h *harness) loading(k int) *load {
	h.t.Helper()
	h.until(fmt.Sprintf("a load of %d", k), func() bool { return h.running[k] != nil })
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.running[k]
}

// finish lets the running load of k end, and waits for Pages to have taken it in.
func (h *harness) finish(k int, err error) {
	h.t.Helper()
	l := h.loading(k)
	h.mu.Lock()
	delete(h.running, k)
	h.mu.Unlock()
	h.p.mu.Lock()
	j := h.p.jobs[k]
	h.p.mu.Unlock()
	l.result <- err
	if l.ctx.Err() == nil {
		h.until(fmt.Sprintf("%d to be taken in", k), func() bool {
			h.p.mu.Lock()
			defer h.p.mu.Unlock()
			// Post is called just after the lock is released, so wait for that too.
			return h.p.jobs[k] != j && h.p.posted == (len(h.posted) > 0)
		})
	}
}

// runPosted is the display thread catching up.
func (h *harness) runPosted() {
	h.mu.Lock()
	fns := h.posted
	h.posted = nil
	h.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (h *harness) postedCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.posted)
}

func (h *harness) show(k int, ahead ...int) {
	h.p.Show(k, ahead, func(v string, err error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		if err != nil {
			v = err.Error()
		}
		h.shown = append(h.shown, v)
	})
}

func (h *harness) wantShown(want ...string) {
	h.t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if !reflect.DeepEqual(append([]string{}, h.shown...), append([]string{}, want...)) {
		h.t.Fatalf("shown %q, want %q", h.shown, want)
	}
}

func (h *harness) wantStarted(want ...int) {
	h.t.Helper()
	// Give a load that should NOT start the chance to show itself.
	time.Sleep(5 * time.Millisecond)
	h.mu.Lock()
	defer h.mu.Unlock()
	if !reflect.DeepEqual(append([]int{}, h.started...), append([]int{}, want...)) {
		h.t.Fatalf("loads started: %v, want %v", h.started, want)
	}
}

// cachedPages reports which of the keys are held, and checks the accounting.
func (h *harness) cachedPages(among ...int) []int {
	h.t.Helper()
	h.p.mu.Lock()
	defer h.p.mu.Unlock()
	var sum int64
	for _, e := range h.p.cached {
		sum += e.size
	}
	if sum != h.p.used {
		h.t.Fatalf("used = %d but the cached pages add up to %d", h.p.used, sum)
	}
	if h.p.used > h.p.cfg.Budget {
		h.t.Fatalf("%d bytes cached, over the budget of %d", h.p.used, h.p.cfg.Budget)
	}
	held := []int{}
	for _, k := range among {
		if _, ok := h.p.cached[k]; ok {
			held = append(held, k)
		}
	}
	return held
}

// settle shows k and lets it and everything planned around it load.
func (h *harness) settle(k int, ahead ...int) {
	h.t.Helper()
	h.show(k, ahead...)
	h.finish(k, nil)
	h.runPosted()
	for _, a := range ahead {
		h.finish(a, nil)
	}
}

const superseded = "superseded by a later page turn"

func TestPreloadsRunInOrderAfterThePageBeingShown(t *testing.T) {
	h := newHarness(t, 1000)
	h.show(1, 2, 3, 0)
	h.loading(1)
	h.wantStarted(1) // nothing may compete with the page being waited for

	h.finish(1, nil)
	h.loading(2)
	h.wantStarted(1, 2) // and preloads go one at a time
	h.finish(2, nil)
	h.loading(3)
	h.wantStarted(1, 2, 3)
	h.finish(3, nil)
	h.finish(0, nil)

	h.wantStarted(1, 2, 3, 0)
	h.runPosted()
	h.wantShown("page 1")
	if got := h.cachedPages(0, 1, 2, 3); !reflect.DeepEqual(got, []int{0, 1, 2, 3}) {
		t.Fatalf("cached %v, want all four pages", got)
	}
}

func TestAPreparedPageIsShownBeforeShowReturns(t *testing.T) {
	h := newHarness(t, 1000)
	h.settle(1, 2, 3, 0)

	h.show(2, 3, 4, 1)
	h.wantShown("page 1", "page 2")
	if n := h.postedCount(); n != 0 {
		t.Fatalf("%d functions posted for a page that was ready", n)
	}
	// 3 was ready and 1 has just been left, so one turn costs one load.
	h.finish(4, nil)
	h.wantStarted(1, 2, 3, 0, 4)
	if got := h.cachedPages(0, 1, 2, 3, 4); !reflect.DeepEqual(got, []int{1, 2, 3, 4}) {
		t.Fatalf("cached %v, want [1 2 3 4]: page 0 is out of the plan", got)
	}
}

func TestTheBudgetIsHardAndTheLeastWantedPageGoesFirst(t *testing.T) {
	t.Run("the last preload does not fit", func(t *testing.T) {
		h := newHarness(t, 35) // three pages of 10, not four
		h.settle(1, 2, 3, 0)
		if got := h.cachedPages(0, 1, 2, 3); !reflect.DeepEqual(got, []int{1, 2, 3}) {
			t.Fatalf("cached %v, want [1 2 3]", got)
		}
		h.wantStarted(1, 2, 3, 0) // and it is not loaded again and again
	})
	t.Run("a more wanted page evicts a less wanted one", func(t *testing.T) {
		h := newHarness(t, 35)
		h.settle(1, 2, 3)
		h.show(1, 9, 2, 3)
		h.finish(9, nil)
		if got := h.cachedPages(1, 2, 3, 9); !reflect.DeepEqual(got, []int{1, 2, 9}) {
			t.Fatalf("cached %v, want [1 2 9]: 3 is the least wanted", got)
		}
		h.wantStarted(1, 2, 3, 9)
	})
	t.Run("a page over the whole budget is shown but not kept", func(t *testing.T) {
		h := newHarness(t, 35)
		h.sizes[1] = 36
		h.show(1, 2)
		h.finish(1, nil)
		h.runPosted()
		h.wantShown("page 1")
		h.finish(2, nil)
		if got := h.cachedPages(1, 2); !reflect.DeepEqual(got, []int{2}) {
			t.Fatalf("cached %v, want [2]", got)
		}
		h.wantStarted(1, 2)
	})
	t.Run("exactly the budget fits", func(t *testing.T) {
		h := newHarness(t, 30)
		h.settle(1, 2, 3)
		if got := h.cachedPages(1, 2, 3); !reflect.DeepEqual(got, []int{1, 2, 3}) {
			t.Fatalf("cached %v, want [1 2 3]", got)
		}
	})
	t.Run("a plan that names a page twice does not evict it", func(t *testing.T) {
		h := newHarness(t, 25)
		// A two-image gallery: next is 2, the one after is 1 again, so is previous.
		h.settle(1, 2)
		h.sizes[3] = 10
		h.show(1, 3, 2, 1)
		h.finish(3, nil)
		if got := h.cachedPages(1, 2, 3); !reflect.DeepEqual(got, []int{1, 3}) {
			t.Fatalf("cached %v, want [1 3]: 1 is on the display", got)
		}
	})
}

func TestShowingAPageThatIsBeingPreloadedJoinsThatLoad(t *testing.T) {
	h := newHarness(t, 1000)
	h.show(1, 2, 3)
	h.finish(1, nil)
	h.runPosted()
	l := h.loading(2)

	h.show(2, 3, 4, 1)
	if l.ctx.Err() != nil {
		t.Fatal("the load of the page now being shown was cancelled")
	}
	h.finish(2, nil)
	h.runPosted()
	h.wantShown("page 1", "page 2")
	h.loading(3)
	h.wantStarted(1, 2, 3) // 2 once
}

func TestAPreloadIsAbandonedWhenNavigationMovesOn(t *testing.T) {
	h := newHarness(t, 1000)
	h.show(1, 2, 3)
	h.finish(1, nil)
	h.runPosted()
	old := h.loading(2)

	h.show(50, 51)
	if old.ctx.Err() == nil {
		t.Fatal("the preload of a page nobody is near any more was left running")
	}
	// 🔴 old has NOT returned. The new page must not wait for it.
	h.finish(50, nil)
	h.runPosted()
	h.wantShown("page 1", "page 50")

	// Its late result is not kept.
	h.finish(2, nil)
	h.finish(51, nil)
	if got := h.cachedPages(1, 2, 3, 50, 51); !reflect.DeepEqual(got, []int{50, 51}) {
		t.Fatalf("cached %v, want [50 51]", got)
	}
}

func TestAPreloadStillWantedSurvivesATurn(t *testing.T) {
	h := newHarness(t, 1000)
	h.show(1, 2, 3)
	h.finish(1, nil)
	h.runPosted()
	h.finish(2, nil)
	l := h.loading(3)

	h.show(2, 3, 4, 1) // a hit, so nothing is waiting and 3 is still next
	if l.ctx.Err() != nil {
		t.Fatal("a preload was thrown away although its page is still in the plan")
	}
	h.finish(3, nil)
	h.loading(4)
	h.wantStarted(1, 2, 3, 4)
}

func TestACancelledLoadIsNotJoined(t *testing.T) {
	h := newHarness(t, 1000)
	h.show(1, 2)
	h.finish(1, nil)
	h.runPosted()
	old := h.loading(2)
	h.show(50) // cancels 2, which does not stop
	h.finish(50, nil)
	h.runPosted()

	h.mu.Lock()
	delete(h.running, 2)
	h.mu.Unlock()
	h.show(2)
	h.loading(2) // a second load, in the foreground slot, while old still runs
	h.finish(2, nil)
	h.runPosted()
	h.wantShown("page 1", "page 50", "page 2")
	old.result <- nil
}

func TestAFailureIsNotRemembered(t *testing.T) {
	boom := errors.New("not in the bucket")
	h := newHarness(t, 1000)
	h.show(1, 2, 3)
	h.finish(1, nil)
	h.runPosted()
	h.finish(2, boom)
	h.loading(3) // the next preload goes ahead
	h.until("the failure to be reported", func() bool { return reflect.DeepEqual(h.failures, []int{2}) })
	h.finish(3, nil)
	h.wantStarted(1, 2, 3) // and 2 is not retried in a loop

	h.show(2, 3) // but it is retried when it is turned to
	h.finish(2, boom)
	h.runPosted()
	h.wantShown("page 1", "not in the bucket")

	h.show(2, 3) // every time
	h.finish(2, nil)
	h.runPosted()
	h.wantShown("page 1", "not in the bucket", "page 2")

	h.show(2, 8)
	h.finish(8, boom)
	h.show(2, 8) // and the next plan preloads it again
	h.loading(8)
}

func TestAHeldKeyLoadsAndDrawsOnlyWhereItStops(t *testing.T) {
	h := newHarness(t, 1000)
	want := []string{}
	for k := 1; k <= 20; k++ {
		h.show(k, k+1, k+2, k-1)
		if k == 1 {
			h.loading(1) // the first page gets as far as loading
		}
		if k > 1 {
			want = append(want, superseded)
		}
		h.wantShown(want...)
	}
	h.finish(1, nil) // returns late, long since passed
	h.finish(20, nil)
	h.runPosted()

	h.wantShown(append(want, "page 20")...)
	h.loading(21)
	h.wantStarted(1, 20, 21)
}

func TestAPagePassedAfterItLoadedButBeforeItWasDrawnIsNotDrawn(t *testing.T) {
	h := newHarness(t, 1000)
	h.show(1)
	h.finish(1, nil)
	h.until("the delivery to be posted", func() bool { return len(h.posted) == 1 })

	h.show(4) // before the display thread gets to it
	h.runPosted()
	h.wantShown(superseded) // 1 is history and 4 is still loading

	h.finish(4, nil)
	h.show(5)
	h.finish(5, nil)
	if n := h.postedCount(); n != 1 {
		t.Fatalf("%d deliveries are queued on the display thread, want at most 1", n)
	}
	h.runPosted()
	h.wantShown(superseded, superseded, "page 5")
}

func TestAskingAgainForAPageThatIsReadyButTooBigToCache(t *testing.T) {
	h := newHarness(t, 35)
	h.sizes[1] = 36
	h.show(1)
	h.finish(1, nil)
	h.show(1)
	h.wantShown(superseded, "page 1")
	h.runPosted()
	h.wantShown(superseded, "page 1")
	h.wantStarted(1)
}

func TestFlushForgetsPagesButNotTheOneBeingWaitedFor(t *testing.T) {
	h := newHarness(t, 1000)
	h.settle(1, 2)
	h.p.Flush()
	if got := h.cachedPages(1, 2); len(got) != 0 {
		t.Fatalf("cached %v after a flush, want nothing", got)
	}

	h.show(1, 2)
	l := h.loading(1) // loaded again, not served from before the flush
	h.p.Flush()
	if l.ctx.Err() != nil {
		t.Fatal("the flush cancelled the page the display is waiting for")
	}
	h.p.Preload([]int{1, 7})
	h.finish(1, nil)
	h.runPosted()
	h.wantShown("page 1", "page 1")
	h.finish(7, nil)
	if got := h.cachedPages(1, 2, 7); !reflect.DeepEqual(got, []int{1, 7}) {
		t.Fatalf("cached %v, want [1 7]", got)
	}
}

// TestNoMoreThanTwoLoadsRunAtOnce is what the memory estimate rests on: loads that
// were cancelled but have not stopped still hold their images.
func TestNoMoreThanTwoLoadsRunAtOnce(t *testing.T) {
	h := newHarness(t, 1000)
	h.show(1, 2)
	h.finish(1, nil)
	h.runPosted()
	h.loading(2)
	for k := 10; k < 60; k += 10 {
		h.show(k, k+1)
		if k == 10 {
			h.loading(10)
		}
	}
	h.wantStarted(1, 2, 10)
	h.finish(10, nil)
	h.loading(50)
	h.wantStarted(1, 2, 10, 50)
	if h.peak != 2 {
		t.Fatalf("%d loads ran at once, want 2", h.peak)
	}
	h.finish(2, nil)
	h.finish(50, nil)
}

// TestRandomNavigationKeepsItsPromises is for -race, and checks what must hold in
// any order: done runs once per Show, the last page asked for is the last drawn,
// and the budget holds throughout.
func TestRandomNavigationKeepsItsPromises(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	display := make(chan func(), 64)
	var drawn []int
	calls := 0
	p := New(Config[int, int]{
		Load: func(ctx context.Context, k int) (int, error) {
			select {
			case <-time.After(time.Duration(k%7) * 50 * time.Microsecond):
				return k, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		},
		Size:          func(int) int64 { return 10 },
		Budget:        25,
		Post:          func(fn func()) { display <- fn },
		Reclaim:       func() {},
		PreloadFailed: func(int, error) {},
	})
	const turns = 2000
	k := 500
	for i := 0; i < turns; i++ {
		k += rng.Intn(5) - 2
		p.Show(k, []int{k + 1, k + 2, k - 1}, func(v int, err error) {
			calls++
			if err == nil {
				drawn = append(drawn, v)
			}
		})
		p.mu.Lock()
		if p.used > 25 {
			t.Fatalf("%d bytes cached, over the budget", p.used)
		}
		p.mu.Unlock()
		for stop := time.After(time.Duration(rng.Intn(300)) * time.Microsecond); stop != nil; {
			select {
			case fn := <-display:
				fn()
			case <-stop:
				stop = nil
			}
		}
	}
	for p.Waiting() {
		(<-display)()
	}
	if calls != turns {
		t.Fatalf("done ran %d times for %d page turns", calls, turns)
	}
	if len(drawn) == 0 || drawn[len(drawn)-1] != k {
		t.Fatalf("the last page drawn is not the last one asked for, %d", k)
	}
}
