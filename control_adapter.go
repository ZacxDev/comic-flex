package main

import (
	"errors"
	"log"
	"net/http"
	"os"

	"github.com/ZacxDev/comic-flex/internal/control"
	"github.com/gotk3/gotk3/glib"
)

// This file is the GTK side of the control API: the ONLY file in package main
// that names internal/control.
//
// 🔴 That was FALSE for one round and is true again. Round 1 added
// `control.DefaultAddr` to main.go, which already imports gtk/gdk/glib, so the
// claim this comment makes was broken by the same commit that wrote it and
// nothing failed. The fix is the deterministic one rather than a reworded
// comment: controlAddr below re-exports the constant, main.go passes THAT, and
// package main's dependency on internal/control is back to this one file.
// TestOnlyTheAdapterImportsTheControlPackage enforces it — the invariant now
// has a guard instead of a sentence.
//
// internal/control deliberately imports neither gotk3 nor glib — that is
// asserted by TestControlPackageDependenciesIncludeNoGTK in
// internal/control/structure_test.go, which asks the toolchain for the whole
// transitive dependency set — because gotk3 is cgo-bound to GTK3, needs a
// GTK3 + X11 toolchain, and cannot be cross-compiled. Keeping the endpoint
// surface free of it means every handler is unit-testable with no display.

// controlAddr is the address main binds the control API to.
//
// It exists so main.go does not have to name internal/control for the one
// constant it needs. That is not cosmetic: main.go imports gtk, gdk and glib, so
// a reference from there is exactly the layering this file's header claims does
// not exist, and round 1 introduced one.
const controlAddr = control.DefaultAddr

// idleOnce schedules fn to run once on the GTK main loop, at the ordinary idle
// priority.
//
// This is the single glib.IdleAdd call site in the program. GTK is not thread
// safe and an http.Handler runs on a goroutine that is not the main loop, so
// every mutation and every render must come through here. Returning false makes
// the source one-shot.
//
// 🔴 NOTHING IS DISCARDED HERE, and that is a measurement rather than a claim.
// A round-4 review asked for the dropped glib.IdleAdd error to be handled, on
// the ground that since round 3 a lost idle source costs a permanently held
// SCAN slot (maxConcurrentScans is released from inside the scheduled closure)
// as well as a missed render. The blast radius is right; the premise is not. At
// the pinned gotk3 v0.6.2, `func IdleAdd(f interface{}) SourceHandle` returns
// ONE value: there is no error, and a bad argument PANICS rather than reporting.
// The SourceHandle is genuinely unused, and correctly so — the closure returns
// false, so the source removes itself and there is nothing left to remove.
//
// The hazard the review named is real and stays OPEN by the dependency's design:
// if the main loop never runs a scheduled closure, its slot is never returned.
// scanImagesAsyncVia states that case and why refusing is the honest answer.
func idleOnce(fn func()) {
	glib.IdleAdd(func() bool {
		fn()
		return false
	})
}

// idleHigh schedules fn on the GTK main loop AHEAD of everything idleOnce has
// queued.
//
// Shutdown is the only caller and must stay that way: the point of the two
// priorities is that ordinary mutations sit in a queue and the quit does not.
// Promoting a mutation to this priority would let a page turn overtake the page
// turns queued before it.
func idleHigh(fn func()) {
	glib.IdleAddPriority(glib.PRIORITY_HIGH, func() bool {
		fn()
		return false
	})
}

// gtkViewer adapts *ImageViewer to control.Viewer.
//
// THREE kinds of method, not two, and the third is the one to read before
// editing anything here:
//
//	Snapshot, Resolve — reads. They run on the HTTP handler goroutine and take
//	                    only the read lock. They must not render.
//	Rescan            — 🔴 ALSO RUNS ON THE HTTP HANDLER GOROUTINE, and it is a
//	                    WRITE. See its own doc below for why. It must not render
//	                    either, and nothing it calls may reach a widget.
//	everything else   — called from inside an idleOnce closure, i.e. on the GTK
//	                    thread, and may render.
//
// 🔴 This comment used to say "everything else is called from inside an idleOnce
// closure … and may render", full stop, with Rescan's exception stated 70 lines
// further down. That is the belief that makes the obvious mistake here look
// safe: Next, Prev, GotoKey and GotoIndex all call updateImage() after their
// state change, so adding the same line to Rescan is what the four neighbours
// do — and it was measured at 250 PASS / 0 FAIL / 0 races under -race, because
// every test viewer's LoadImage errors out before the widget calls.
// TestNothingOffTheGTKThreadCanReachAWidget is the guard; the comment is no
// longer the only thing holding it.
type gtkViewer struct{ iv *ImageViewer }

// Compile-time proof that the adapter satisfies the port.
var _ control.Viewer = gtkViewer{}

// Enqueue schedules fn on the GTK main loop, or refuses when the loop already
// has maxQueuedMutations MUTATION closures outstanding. See enqueueBounded in
// state.go — and note the cap's stated scope there: Rescan does not come through
// here, and the scan-completion closure is bounded by maxConcurrentScans.
func (g gtkViewer) Enqueue(fn func()) bool { return g.iv.enqueueBounded(idleOnce, fn) }

func (g gtkViewer) Snapshot() control.Snapshot {
	s := g.iv.snapshot()
	return control.Snapshot{
		Total: s.total,
		Index: s.index,
		Key:   s.key,
		// Handed straight across from the viewer's own snapshot — which already
		// copied it out from under the read lock — and NOT rebuilt here from
		// s.index. See control.Snapshot's contract: deriving it is the client-side
		// bug this field exists to remove, and doing it in the adapter would be
		// the same bug wearing a server.
		Keys:             s.keys,
		Target:           s.target,
		Ahead:            s.ahead,
		Behind:           s.behind,
		ViewMode:         string(toControlViewMode(s.viewMode)),
		Paused:           s.paused,
		SlideInterval:    int(s.slideInterval),
		Scanning:         s.scanning,
		SecondsUntilNext: s.secondsUntilNext,
		Queue: control.QueueState{
			ID:       s.queueID,
			Length:   s.queueLength,
			Position: s.queuePosition,
			Skipped:  s.queueSkipped,
		},
		// Not from the snapshot: it is a property of the PROCESS, not of the
		// viewer, and it cannot change while the process runs. Reading it through
		// the viewer's lock would imply it can.
		BootID: bootID,
	}
}

func (g gtkViewer) Resolve(key string) (int, bool) { return g.iv.indexOfKey(key) }

func (g gtkViewer) Next() {
	if g.iv.advance(g.iv.stepSize()) {
		g.iv.updateImage()
	}
}

func (g gtkViewer) Prev() {
	if g.iv.advance(-g.iv.stepSize()) {
		g.iv.updateImage()
	}
}

func (g gtkViewer) SetPaused(paused bool) { g.iv.setPausedState(paused) }

// TogglePaused flips the paused flag and reports what it landed on.
//
// 🔴 It delegates to iv.togglePaused, which is the SAME primitive the `p`
// keypress in main.go uses, and that is deliberate: one rule, one place. The
// keypress and POST /api/toggle mean exactly the same thing — "the other one" —
// and a second implementation here would be a second chance to get the flip
// wrong, in a code path only one of the two callers exercises.
//
// togglePaused reads and writes under a single write-lock acquisition, so the
// flip is atomic against the keypress handler and against any other queued
// mutation. Nothing here renders: the flag is read by the slide timer on its
// next tick, exactly as SetPaused's is, so there is no widget to touch and no
// updateImage() to add by symmetry with Next/Prev.
func (g gtkViewer) TogglePaused() bool { return g.iv.togglePaused() }

func (g gtkViewer) SetViewMode(mode control.ViewMode) {
	// setViewMode does the whole live switch, including the two blocking xrandr
	// calls — which is precisely why this runs on the GTK thread behind a 202
	// rather than under an HTTP connection.
	g.iv.setViewMode(fromControlViewMode(mode))
}

func (g gtkViewer) GotoKey(key string) {
	if g.iv.gotoKey(key) {
		g.iv.updateImage()
	}
}

func (g gtkViewer) GotoIndex(index int) {
	if g.iv.gotoIndex(index) {
		g.iv.updateImage()
	}
}

// SetQueue installs a play queue and turns to its first playable page.
//
// 🔴 IT ADVANCES IMMEDIATELY, and that is the decision rather than an accident of
// reuse. Storing the list alone would leave the display on whatever it was
// showing until the slide timer next fired — up to slide_interval away, which
// POST /api/interval allows to be 3600 — so an operator who tapped "play
// collection" would watch the wrong comic for an hour and reasonably conclude the
// button is broken. POST /api/goto moves the display now for the same reason.
//
// It goes through iv.advance, not through a bespoke "show queue[0]" path, because
// advance is where the queue's skip rule and its drain rule live. A queue whose
// every key has left the gallery therefore drains on this very call, lands back
// on the interrupted position, and reports its skip count on the next
// GET /api/state — which is decision D3 working, not an error.
//
// It is an R1 write: it runs inside an Enqueue closure on the GTK main loop, so
// the updateImage below is legal. 🔴 Do NOT follow Rescan here; Rescan is the
// documented exception that runs on the HTTP handler goroutine and must not
// render. The shape below is Next/Prev's, and that is the correct neighbour.
func (g gtkViewer) SetQueue(keys []string) {
	g.iv.setQueue(keys)
	if g.iv.advance(g.iv.stepSize()) {
		g.iv.updateImage()
	}
}

// CancelQueue ends a running play queue and puts the display back on the page the
// queue interrupted.
//
// 🔴 THE RENDER IS CONDITIONAL, and that is the no-op contract rather than an
// optimisation. cancelQueue reports false when no queue was running, and a cancel
// that rendered anyway would redraw, and possibly fetch again, only to
// put the same frame back on the glass, for a request that arrived after the
// queue had already drained. That is the ordinary case for a UI whose cancel
// button cannot see the drain: it must cost nothing.
//
// It is an R1 write: it runs inside an Enqueue closure on the GTK main loop, so
// the updateImage below is legal. The shape is Next/Prev's; 🔴 do NOT follow
// Rescan, which is the documented exception that runs on the HTTP handler
// goroutine and must not render.
func (g gtkViewer) CancelQueue() {
	if g.iv.cancelQueue() {
		g.iv.updateImage()
	}
}

// SetInterval changes the seconds between slides and makes the change take
// effect NOW, by retiring the pending GLib timeout and arming a fresh one at the
// new interval.
//
// 🔴 Storing the value alone was a defect, not a design. setSlideInterval used to
// be the whole implementation and its own comment said "it takes effect on the
// next tick": lower the interval from 3600 to 30 and the display kept waiting out
// the remaining hour, while GET /api/state reported a stationary 30 the entire
// time (the countdown is clamped to [0, slide_interval], and the real deadline
// was an hour away). Both symptoms are the one cause — a live timer armed for a
// duration nobody wants any more.
//
// It is an R1 write, so it runs inside an Enqueue closure on the GTK main loop,
// which is the only place glib.SourceRemove and glib.TimeoutAdd may be called.
// 🔴 Do NOT follow Rescan here. Rescan is the documented exception that runs on
// the HTTP handler goroutine so it can answer 503 synchronously; this one arms
// GLib sources and must not.
//
// The re-arm is conditional on the value MOVING. Re-arming resets the countdown,
// so an unconditional re-arm would let a client that re-POSTs its current
// interval on every poll push the deadline out forever and starve the advance —
// a display that never turns the page, from an endpoint that "did nothing".
//
// ⚠ SCOPE OF THAT GUARD, stated because the sentence above is easy to read as
// wider than it is: it blocks the IDENTICAL value, and nothing more. A client
// alternating 1, 2, 1, 2 … faster than the armed interval re-arms on every
// request and starves the advance completely.
//
// 🔴 And that is NOT only an abuse case. The client this API exists for is the
// operator's own PWA, and an un-debounced slider or number input dragged across
// a range emits exactly that sequence — an authorised client behaving NORMALLY.
// Authentication bounds WHO can trigger it, not whether it happens by accident;
// an earlier wording of this paragraph said "an authorised client behaving
// pathologically", which reads as an accepted risk rather than a live one. If the
// PWA's interval control is not debounced, this is reachable from a drag.
//
// Closing it properly means conditioning the re-arm on the REMAINING time rather
// than on value equality — a different design with different edge cases. Do not
// "tighten" the equality check and believe the wider sentence has become true.
//
// ⚠ The BIND ADDRESS is not an operational choice: controlAddr =
// control.DefaultAddr = "0.0.0.0:8790" is pinned here at compile time and main
// passes that constant, with no environment, flag or config override anywhere in
// the repo. The listener is on ALL INTERFACES by construction.
//
// 🔴 WHAT NARROWS THAT LISTENER, IF ANYTHING, IS DOCUMENTED AT
// control.DefaultAddr. Read it there. Do not restate or summarise it here.
//
// Successive versions of this paragraph got the network wrong, and the timeline
// is the lesson, so it is recorded rather than smoothed over. The nftables rule
// went live at 2026-08-31 22:17 UTC. The version that asserted a narrowing
// firewall was written the next morning and was therefore TRUE — it was called an
// over-claim on the strength of a measurement from 08-30 that had already been
// overtaken. The version that replaced it, summarising DefaultAddr's comment as
// recording the firewall absent, was FALSE AT THE INSTANT IT WAS WRITTEN, eight
// hours after the rule landed.
//
// So the failure was never "the fact changed underneath me". Both errors came
// from re-stating a fact sourced from a stale reading instead of from the thing
// itself — once to assert it, once to deny it. A summary is a copy wearing a
// citation. Point at DefaultAddr, which is measured and dated, and say nothing
// about the network here.
//
// PAUSED: it re-arms anyway, and that is the decision rather than an oversight.
// The slide timer runs while paused — startSlideshow re-arms on every tick and
// only the ADVANCE is gated on !isPaused — so a pending source exists to retire
// in that state exactly as in any other, and skipping the re-arm would leave the
// old duration armed under the new interval: the same stale-timer defect, just
// invisible until the operator resumes. Nothing is user-visible at the moment of
// the change, because snapshotAt reports seconds_until_next as 0 while paused;
// what it buys is that a resume finds the NEW interval already armed instead of
// silently serving out the rest of the old one.
func (g gtkViewer) SetInterval(seconds int) {
	// 🔴 `<= 0`, not `< 0`, and the zero is the whole point — the belt was
	// narrower than the hazard its own neighbour names. countdownFrom's comment
	// in state.go says plainly which way the damage runs if a 0 ever arrives:
	// "glib.TimeoutAdd(0, …) in startSlideshow turning pages as fast as they load
	// is the real one". Before the re-arm, a 0 that got past here sat in
	// config until the next tick; now it is armed IMMEDIATELY, as a zero-delay
	// timeout that re-arms itself from its own callback — a wedged Pi, not a slow
	// one. POST /api/interval bounds to 1..3600 so this is unreachable from the
	// network today, which is exactly why it has to be a real guard here rather
	// than a comment pointing at the handler: this is the belt for the DIRECT
	// caller, and 0 is the value that hurts.
	if seconds <= 0 {
		// Logged, not dropped in silence, and it has no other way to be seen: the
		// closure runs after the handler has already answered 202, so there is
		// nobody left to return an error to, and refusing means GET /api/state does
		// not change either.
		//
		// It matches the "<noun> refused:" log convention the rest of the program
		// uses. 🔴 DO NOT WRITE A COUNT HERE. This comment has now been wrong
		// about the size of that set TWICE, in opposite directions: it once
		// claimed handleRescan was a third site (it is not — internal/control
		// imports no logger and refuses over HTTP via refuse(w, …), so the line a
		// caller's refusal produces is scanImagesAsyncVia's), and the correction
		// then pinned "the only two" — which the queue work falsified by adding a
		// fourth. **`command grep -rn 'refused: ' --include=*.go .`** is the
		// enumeration; it is one command and it cannot go stale.
		//
		// What is durably true, and is the reason to match the convention at all:
		// every site names the noun that was refused, so an operator grepping
		// journald for "refused:" gets all of them and can tell which admission
		// point spoke. That property does not depend on how many there are.
		//
		// Uncoalesced, because handleInterval rejects anything outside 1..3600
		// before enqueueing and no other caller of SetInterval exists, so this
		// cannot be driven from the network. ⚠ That reasoning is exactly what
		// Viewer.SetInterval's contract tells implementers NOT to rely on, and the
		// tension is deliberate but narrow: if an in-process direct caller is ever
		// added — the case this guard exists for — revisit the coalescing, because
		// an uncoalesced line in a loop reaches journald.
		log.Printf("interval refused: %d is not a positive number of seconds; "+
			"the slide interval is unchanged", seconds)
		return
	}
	if !g.iv.setSlideInterval(uint(seconds)) {
		return
	}
	g.iv.rearmSlideTimer()
}

// Rescan starts a bucket listing, or refuses when maxConcurrentScans scans are
// already outstanding. Unlike every other write here it runs on the HTTP handler
// goroutine — see the Viewer.Rescan contract and maxConcurrentScans in state.go.
//
// 🔴 So it MUST NOT RENDER, and neither may anything it calls. Do not add
// `g.iv.updateImage()` here by symmetry with Next/Prev/GotoKey/GotoIndex: those
// four run inside an Enqueue closure on the GTK thread and this does not.
// TestNothingOffTheGTKThreadCanReachAWidget fails if it ever can.
func (g gtkViewer) Rescan() bool { return g.iv.scanImagesAsync() }

// toControlViewMode maps the internal enum to the wire value.
func toControlViewMode(m ViewMode) control.ViewMode {
	switch m {
	case ViewPortraitSingle:
		return control.ViewPortraitSingle
	case ViewLandscapeTwo:
		return control.ViewLandscapeTwo
	default:
		return control.ViewLandscapeSingle
	}
}

// fromControlViewMode maps a wire value to the internal enum. It is only ever
// called with a mode control.ParseViewMode already accepted.
func fromControlViewMode(m control.ViewMode) ViewMode {
	switch m {
	case control.ViewPortraitSingle:
		return ViewPortraitSingle
	case control.ViewLandscapeTwo:
		return ViewLandscapeTwo
	default:
		return ViewLandscapeSingle
	}
}

// startControlAPI builds and starts the control server, or explains why it did
// not start.
//
// 🔴 The decision, stated rather than implied: a missing or too-short token
// DISABLES THE API and the slideshow carries on. It does not kill the process.
//
// Fail-closed is a claim about the control surface — that no unauthenticated
// one exists — and refusing to bind satisfies it completely. Exiting would
// additionally take down the display, and under the Restart=always the unit
// wants it would produce a permanent crash loop: a blank screen, forever, from
// a missing environment variable, with the one log line that explains it buried
// in restart spam. The slideshow is the product; the API is an accessory to it.
// So: no listener, one loud log line, comics keep playing.
//
// addr is a parameter rather than control.DefaultAddr read inline so that the
// LIVENESS direction is testable: TestStartControlAPIServesOnItsAddress binds an
// ephemeral loopback port and drives the real listener. Pinning only the refusal
// direction left `if true { return nil }` here — the whole control API inert —
// passing the entire suite.
func startControlAPI(iv *ImageViewer, addr string) *control.Server {
	srv, err := control.New(control.Config{
		Addr:    addr,
		Token:   os.Getenv(control.TokenEnvVar),
		Viewer:  gtkViewer{iv: iv},
		Version: version,
		// The control package decides one 503 on its own — the
		// gallery-not-yet-indexed gate on POST /api/queue — and has no logger by
		// design. Without this, an operator turned down for the whole first bucket
		// listing gets no journald evidence at all, while the other two admission
		// points log theirs. Coalesced HERE, through the same refusalLog type and
		// the same interval, because journald volume policy belongs with the
		// process that owns the journal and a client that retries on the
		// Retry-After will drive this once every few seconds until the scan lands.
		RefuseLog: iv.noteAdmissionRefusal,
	})
	if err != nil {
		log.Printf("CONTROL API DISABLED (fail-closed): %v", err)
		log.Printf("CONTROL API DISABLED: set %s to at least %d bytes in the systemd unit's "+
			"Environment to enable it. The slideshow is unaffected and continues running.",
			control.TokenEnvVar, control.MinTokenBytes)
		return nil
	}

	go func() {
		log.Printf("control API listening on %s", srv.Addr())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			// A bind failure must not take the display with it either.
			log.Printf("control API stopped: %v", err)
		}
	}()
	return srv
}
