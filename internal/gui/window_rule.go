package gui

import (
	"errors"
	"math"
	"math/bits"
	"strings"

	"github.com/yetone/magpie/internal/settings"
)

// The main window opens as it was last left: at the size it was last given
// (settings.Window), where it was last put (settings.WindowAt) and maximised
// again if it was (settings.WindowMaximised).

// windowW, windowH is the main window's size, in points, before it is first
// given one.
const windowW, windowH = 660, 600

// errWindowUnchanged tells settings.Edit to skip writing when a resize or move
// left the saved window geometry unchanged.
var errWindowUnchanged = errors.New("window state unchanged")

// openSize is the size, in points, the main window opens at: the one it was
// last given (saved), else windowW×windowH; no smaller than its least (minW,
// minH).
func openSize(saved []int, minW, minH int) (int, int) {
	w, h := windowW, windowH
	if len(saved) == 2 && saved[0] >= windowMinW && saved[1] >= windowMinH {
		w, h = saved[0], saved[1]
	}
	return max(w, minW), max(h, minH)
}

// fitRoom is w×h no larger than the work area of the screen it is on (sw,
// sh; 0 when unknown), and whether that changed it: a size kept on a larger
// screen, or before the display was scaled up, still fits, title bar in
// sight.
func fitRoom(w, h, sw, sh int) (int, int, bool) {
	fw, fh := w, h
	if sw > 0 {
		fw = min(fw, sw)
	}
	if sh > 0 {
		fh = min(fh, sh)
	}
	return fw, fh, fw != w || fh != h
}

// settle keeps in s the main window as it has settled, w×h and maximised or
// not, on a screen whose work area is sw×sh (0s when unknown), and says
// whether s changed. A maximised window is the screen's size, not one the
// user gave it: the size it is restored to stays as it was. So does one
// under the least, or within 2 points of the size kept — macOS opens a
// window a point short of the size it was given, and kept as it is the
// window would shrink a point at every start. A side as long as the screen's
// keeps a longer one kept: the window was fitted to a smaller screen
// (fitRoom), and opens at its own size again on the larger one.
func settle(s *settings.Settings, w, h, sw, sh int, maximised bool) bool {
	changed := s.WindowMaximised != maximised
	s.WindowMaximised = maximised
	if maximised || w < windowMinW || h < windowMinH {
		return changed
	}
	if len(s.Window) == 2 {
		w, h = fitted(s.Window[0], w, sw), fitted(s.Window[1], h, sh)
		if abs(s.Window[0]-w) <= 2 && abs(s.Window[1]-h) <= 2 {
			return changed
		}
	}
	s.Window = []int{w, h}
	return true
}

// fitted is the side kept for one now as long as the screen's, room: the
// longer one kept before, if it was.
func fitted(kept, now, room int) int {
	if room > 0 && kept > now && abs(now-room) <= 2 {
		return kept
	}
	return now
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}

// area is a screen's work area, in the units and coordinates of the main
// window's Position: x, y of its top left corner, width and height.
type area struct{ x, y, w, h int }

// addSat returns a + b for non-negative b, saturating at math.MaxInt so
// corrupt coordinates can never wrap negative.
func addSat(a, b int) int {
	if b > 0 && a > math.MaxInt-b {
		return math.MaxInt
	}
	return a + b
}

// overlap is how much of the span from p, n long, lies in the one from
// ap, an long, without signed integer overflow.
func overlap(p, n, ap, an int) int {
	if n <= 0 || an <= 0 {
		return 0
	}
	lo := max(p, ap)
	hi := min(addSat(p, n), addSat(ap, an))
	if hi <= lo {
		return 0
	}
	return hi - lo
}

// bestArea returns the screen work area holding the largest non-empty
// intersection with the rect (x, y, w, h), comparing 128-bit areas so extreme
// dimensions never overflow.
func bestArea(x, y, w, h int, areas []area) (best area, ok bool) {
	if w <= 0 || h <= 0 {
		return area{}, false
	}
	var mostHi, mostLo uint64
	for _, a := range areas {
		if a.w <= 0 || a.h <= 0 {
			continue
		}
		ox, oy := overlap(x, w, a.x, a.w), overlap(y, h, a.y, a.h)
		if ox == 0 || oy == 0 {
			continue
		}
		hi, lo := bits.Mul64(uint64(ox), uint64(oy))
		if !ok || hi > mostHi || (hi == mostHi && lo > mostLo) {
			best, mostHi, mostLo, ok = a, hi, lo, true
		}
	}
	return best, ok
}

// openAt is where the main window, w×h, opens: at the place it was last
// left (saved: x, y), moved as little as it takes to lie whole on the work
// area of the screen holding most of it now (areas). Not ok — left where the
// system puts it, the middle of the screen — when no place was kept, or
// no screen there now holds any of it: the screen it was on is gone, the
// screens were laid out again, or none is known. A window larger than the
// area keeps its top left corner in it, title bar in reach.
func openAt(saved []int, w, h int, areas []area) (x, y int, ok bool) {
	if len(saved) != 2 || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	best, ok := bestArea(saved[0], saved[1], w, h, areas)
	if !ok {
		return 0, 0, false
	}
	return within(saved[0], w, best.x, best.w), within(saved[1], h, best.y, best.h), true
}

// within is p moved as little as it takes for the span from it, n long, to
// lie in the one from ap, an long; ap when it is the longer.
func within(p, n, ap, an int) int {
	if an <= n {
		return ap
	}
	return max(ap, min(p, addSat(ap, an-n)))
}

// windowPlan is the single-pass size and position adjustment for placing the
// main window on its first show.
type windowPlan struct {
	w, h     int
	resized  bool
	x, y     int
	move     bool
	fallback bool // savedAt was absent or off every current screen
	fitted   bool // window exceeded its screen without being resized here (macOS)
}

// planWindow computes the clamped size and position for opening a w×h window.
// When fitToScreen is true (Windows), the window is fitted to the target
// screen's work area before clamping its position so mixed-DPI monitors never
// overshoot onto a neighbour, and an unplugged monitor falls back cleanly to
// the centre of primary's work area (title bar reachable, without activating
// the window via w32.CenterWindow).
func planWindow(savedAt []int, w, h, sw, sh int, areas []area, primary area, fitToScreen bool) windowPlan {
	plan := windowPlan{w: w, h: h}
	if len(savedAt) == 2 {
		if best, ok := bestArea(savedAt[0], savedAt[1], w, h, areas); ok {
			fw, fh, fitted := fitRoom(w, h, best.w, best.h)
			if fitToScreen {
				plan.w, plan.h, plan.resized = fw, fh, fitted
				plan.x = within(savedAt[0], fw, best.x, best.w)
				plan.y = within(savedAt[1], fh, best.y, best.h)
				plan.move = true
				return plan
			}
			plan.x = within(savedAt[0], w, best.x, best.w)
			plan.y = within(savedAt[1], h, best.y, best.h)
			plan.move = true
			plan.fitted = fitted
			return plan
		}
	}
	plan.fallback = true
	rw, rh := sw, sh
	if primary.w > 0 && primary.h > 0 {
		rw, rh = primary.w, primary.h
	}
	fw, fh, fitted := fitRoom(w, h, rw, rh)
	if fitToScreen {
		plan.w, plan.h, plan.resized = fw, fh, fitted
		if primary.w > 0 && primary.h > 0 && (fitted || len(savedAt) == 2) {
			plan.x = within(primary.x+(primary.w-fw)/2, fw, primary.x, primary.w)
			plan.y = within(primary.y+(primary.h-fh)/2, fh, primary.y, primary.h)
			plan.move = true
		}
		return plan
	}
	plan.fitted = fitted
	return plan
}

// settleAt keeps in s the place the main window was left at, x, y, and
// says whether s changed.
func settleAt(s *settings.Settings, x, y int) bool {
	if len(s.WindowAt) == 2 && s.WindowAt[0] == x && s.WindowAt[1] == y {
		return false
	}
	s.WindowAt = []int{x, y}
	return true
}

// settleAtOn is settleAt guarded against off-screen coordinates (such as
// Windows' -32000,-32000 minimised sentinel): when screens are known, a
// position overlapping none of them is ignored so the last valid place stays.
func settleAtOn(s *settings.Settings, x, y, w, h int, areas []area) bool {
	if len(areas) > 0 {
		if _, ok := bestArea(x, y, w, h, areas); !ok {
			return false
		}
	}
	return settleAt(s, x, y)
}

// loadWindowPrefs reads settings for window placement; an unreadable or
// corrupt file is treated as unknown (ok == false), never panicking.
func loadWindowPrefs() (settings.Settings, bool) {
	s, err := settings.LoadChecked()
	if err != nil {
		return settings.Settings{}, false
	}
	return s, true
}

// keepWindowState atomically updates the main window's settled size, maximised
// flag, and (when keepPos is true and on-screen) position under settings.Edit.
// An unreadable settings file is left untouched, and unchanged geometry writes
// nothing.
func keepWindowState(w, h, sw, sh int, maximised, keepPos bool, x, y int, areas []area) error {
	err := settings.Edit(func(s *settings.Settings) error {
		changed := settle(s, w, h, sw, sh, maximised)
		if keepPos && !maximised && settleAtOn(s, x, y, w, h, areas) {
			changed = true
		}
		if !changed {
			return errWindowUnchanged
		}
		return nil
	})
	if errors.Is(err, errWindowUnchanged) {
		return nil
	}
	return err
}

// keepWindowPlace atomically persists a settled on-screen window position
// under settings.Edit, leaving unreadable settings untouched and skipping
// unchanged or off-screen coordinates.
func keepWindowPlace(x, y, w, h int, areas []area) error {
	err := settings.Edit(func(s *settings.Settings) error {
		if !settleAtOn(s, x, y, w, h, areas) {
			return errWindowUnchanged
		}
		return nil
	})
	if errors.Is(err, errWindowUnchanged) {
		return nil
	}
	return err
}

// keepsPlace says whether the main window's place can be read and set on
// goos: not in a Wayland session (unless GTK is made to speak X11 there,
// GDK_BACKEND=x11), where a window has no place it can know and the
// compositor puts it where it likes; Wails reads 0, 0 there.
func keepsPlace(goos string, getenv func(string) string) bool {
	return !waylandSession(goos, getenv) || strings.HasPrefix(getenv("GDK_BACKEND"), "x11")
}
