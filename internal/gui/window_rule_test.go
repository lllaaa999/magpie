package gui

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/yetone/magpie/internal/settings"
)

// The window opens at the size it was last given, the default before
// that, and never smaller than its least.
func TestOpenSize(t *testing.T) {
	for _, c := range []struct {
		name       string
		saved      []int
		minW, minH int
		w, h       int
	}{
		{"default", nil, 560, 420, windowW, windowH},
		{"kept", []int{1713, 1084}, 560, 420, 1713, 1084},
		{"under the least", []int{300, 200}, 560, 420, windowW, windowH},
		{"malformed", []int{900}, 560, 420, windowW, windowH},
		{"least at a larger text size", []int{600, 450}, 840, 630, 840, 630},
	} {
		if w, h := openSize(c.saved, c.minW, c.minH); w != c.w || h != c.h {
			t.Errorf("%s: openSize = %d×%d, want %d×%d", c.name, w, h, c.w, c.h)
		}
	}
}

// A window larger than its screen's work area is fitted to it, so its
// title bar is in sight; one that fits, or on a screen not known, is left.
func TestFitRoom(t *testing.T) {
	for _, c := range []struct {
		name         string
		w, h, sw, sh int
		fw, fh       int
		changed      bool
	}{
		{"fits", 1200, 800, 1920, 1040, 1200, 800, false},
		{"kept on a larger screen", 2400, 1400, 1920, 1040, 1920, 1040, true},
		{"too tall only", 1200, 1300, 1920, 1040, 1200, 1040, true},
		{"screen unknown", 2400, 1400, 0, 0, 2400, 1400, false},
	} {
		if fw, fh, changed := fitRoom(c.w, c.h, c.sw, c.sh); fw != c.fw || fh != c.fh || changed != c.changed {
			t.Errorf("%s: fitRoom = %d×%d %v, want %d×%d %v", c.name, fw, fh, changed, c.fw, c.fh, c.changed)
		}
	}
}

// The window is kept as it settles: maximised or not, and the size it is
// restored to. Maximised, the size kept stays the one the user gave it, so
// it opens maximised and restores to that size (on a MacBook: zoomed last,
// it opened at an older size a few points short of the screen). Fitted to a
// smaller screen, it keeps the larger size for the larger screen.
func TestSettle(t *testing.T) {
	type step struct {
		w, h, sw, sh int
		maximised    bool
		changed      bool
		window       []int
		max          bool
	}
	for _, c := range []struct {
		name  string
		steps []step
	}{
		{"resized", []step{{900, 700, 0, 0, false, true, []int{900, 700}, false}}},
		{"maximised keeps its size", []step{
			{900, 700, 0, 0, false, true, []int{900, 700}, false},
			{1728, 1084, 0, 0, true, true, []int{900, 700}, true},
		}},
		{"restored", []step{
			{900, 700, 0, 0, false, true, []int{900, 700}, false},
			{1728, 1084, 0, 0, true, true, []int{900, 700}, true},
			{899, 699, 0, 0, false, true, []int{900, 700}, false},
		}},
		{"maximised again, nothing new", []step{
			{1728, 1084, 0, 0, true, true, nil, true},
			{1728, 1084, 0, 0, true, false, nil, true},
		}},
		{"a point short", []step{
			{900, 700, 0, 0, false, true, []int{900, 700}, false},
			{899, 699, 0, 0, false, false, []int{900, 700}, false},
		}},
		{"under the least", []step{{300, 200, 0, 0, false, false, nil, false}}},
		{"fitted to a smaller screen", []step{
			{2400, 1400, 0, 0, false, true, []int{2400, 1400}, false},
			{1920, 1040, 1920, 1040, false, false, []int{2400, 1400}, false},
		}},
		{"fitted, then made narrower", []step{
			{2400, 1400, 0, 0, false, true, []int{2400, 1400}, false},
			{1500, 1040, 1920, 1040, false, true, []int{1500, 1400}, false},
		}},
		{"as large as the screen, nothing larger kept", []step{
			{1920, 1040, 1920, 1040, false, true, []int{1920, 1040}, false},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var s settings.Settings
			for i, st := range c.steps {
				changed := settle(&s, st.w, st.h, st.sw, st.sh, st.maximised)
				if changed != st.changed || !slices.Equal(s.Window, st.window) || s.WindowMaximised != st.max {
					t.Fatalf("step %d: changed %v, window %v, maximised %v; want %v, %v, %v",
						i, changed, s.Window, s.WindowMaximised, st.changed, st.window, st.max)
				}
			}
		})
	}
}

// The window opens where it was left (jorbenzhu on Discord: back in the
// middle after every update), moved whole onto a screen there now; with
// no place kept, or its screen gone, it is left to the system's centre.
func TestOpenAt(t *testing.T) {
	laptop := area{0, 25, 1512, 919}      // a Mac's work area under the menu bar
	left := area{-1920, -200, 1920, 1040} // a monitor to its left, higher
	right := area{1512, 0, 2560, 1400}    // one to its right
	for _, c := range []struct {
		name  string
		saved []int
		w, h  int
		areas []area
		x, y  int
		ok    bool
	}{
		{"nothing kept", nil, 800, 600, []area{laptop}, 0, 0, false},
		{"malformed", []int{40}, 800, 600, []area{laptop}, 0, 0, false},
		{"no screen known", []int{100, 100}, 800, 600, nil, 0, 0, false},
		{"where it was", []int{300, 140}, 800, 600, []area{laptop}, 300, 140, true},
		{"on the left monitor", []int{-1500, -100}, 800, 600, []area{laptop, left}, -1500, -100, true},
		{"its monitor gone", []int{-1500, -100}, 800, 600, []area{laptop}, 0, 0, false},
		{"its right monitor gone", []int{2400, 300}, 800, 600, []area{laptop}, 0, 0, false},
		{"over the edge, onto the screen with most of it", []int{1300, 200}, 800, 600, []area{laptop, right}, 1512, 200, true},
		{"hanging off the bottom", []int{900, 700}, 800, 600, []area{laptop}, 712, 344, true},
		{"under the menu bar", []int{100, 0}, 800, 600, []area{laptop}, 100, 25, true},
		{"larger than the screen", []int{-50, 10}, 1600, 1000, []area{laptop}, 0, 25, true},
		{"no size", []int{100, 100}, 0, 0, []area{laptop}, 0, 0, false},
	} {
		x, y, ok := openAt(c.saved, c.w, c.h, c.areas)
		if x != c.x || y != c.y || ok != c.ok {
			t.Errorf("%s: openAt = %d, %d, %v; want %d, %d, %v", c.name, x, y, ok, c.x, c.y, c.ok)
		}
	}
}

// Where the window was moved to is kept, and a move to the same place
// writes nothing.
func TestSettleAt(t *testing.T) {
	var s settings.Settings
	if !settleAt(&s, -1500, -100) || !slices.Equal(s.WindowAt, []int{-1500, -100}) {
		t.Fatalf("not kept: %v", s.WindowAt)
	}
	if settleAt(&s, -1500, -100) {
		t.Fatal("the same place counted as a change")
	}
	if !settleAt(&s, 0, 25) || !slices.Equal(s.WindowAt, []int{0, 25}) {
		t.Fatalf("a new place not kept: %v", s.WindowAt)
	}
}

// A Wayland session can't place a window, so no place is kept or put
// back there; X11, XWayland by GDK_BACKEND, the Mac and Windows can.
func TestKeepsPlace(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(k string) string {
			for i := 0; i+1 < len(kv); i += 2 {
				if kv[i] == k {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	for _, c := range []struct {
		name string
		goos string
		env  func(string) string
		want bool
	}{
		{"mac", "darwin", env("WAYLAND_DISPLAY", "wayland-0"), true},
		{"windows", "windows", env(), true},
		{"x11", "linux", env("XDG_SESSION_TYPE", "x11", "DISPLAY", ":0"), true},
		{"wayland", "linux", env("XDG_SESSION_TYPE", "wayland", "WAYLAND_DISPLAY", "wayland-0"), false},
		{"wayland by its display alone", "linux", env("WAYLAND_DISPLAY", "wayland-0"), false},
		{"xwayland by GDK_BACKEND", "linux", env("XDG_SESSION_TYPE", "wayland", "GDK_BACKEND", "x11"), true},
	} {
		if got := keepsPlace(c.goos, c.env); got != c.want {
			t.Errorf("%s: keepsPlace = %v, want %v", c.name, got, c.want)
		}
	}
}

// Corrupt or extreme saved coordinates (e.g. near math.MaxInt or Windows'
// minimised sentinel -32000,-32000) must never overflow overlap() into a false
// positive monitor hit.
func TestOpenAtOverflowCorruptCoords(t *testing.T) {
	screen := area{0, 0, 1920, 1040}
	for _, c := range []struct {
		name  string
		saved []int
		w, h  int
	}{
		{"x near MaxInt", []int{math.MaxInt - 50, 100}, 800, 600},
		{"y near MaxInt", []int{100, math.MaxInt - 50}, 800, 600},
		{"x at MinInt", []int{math.MinInt, 100}, 800, 600},
		{"windows minimised sentinel", []int{-32000, -32000}, 800, 600},
	} {
		if x, y, ok := openAt(c.saved, c.w, c.h, []area{screen}); ok {
			t.Errorf("%s: openAt(%v) = (%d, %d, true), want false", c.name, c.saved, x, y)
		}
	}
}

// Windows multi-monitor restore: fits an oversized window to its target screen
// before clamping its position (mixed-DPI or DPI scale-up), preserves valid
// negative-coordinate monitors, and falls back to the centre of the primary
// screen's work area (clearing top/left taskbars) when a monitor is unplugged.
func TestPlanWindowWindowsMultiMonitor(t *testing.T) {
	primary := area{0, 48, 1280, 672}      // 150% DPI laptop with 48px top taskbar
	right4K := area{1280, 0, 1920, 1040}   // 4K external monitor to the right
	left := area{-1920, -100, 1920, 1040}  // external monitor to the left, higher
	smallRight := area{1280, 0, 1024, 600} // secondary after DPI raised to 200%

	for _, c := range []struct {
		name        string
		savedAt     []int
		w, h        int
		sw, sh      int
		areas       []area
		primary     area
		fitToScreen bool
		want        windowPlan
	}{
		{
			name:        "secondary monitor DPI increased fits then clamps in one pass",
			savedAt:     []int{1400, 80},
			w:           1200,
			h:           800,
			areas:       []area{primary, smallRight},
			primary:     primary,
			fitToScreen: true,
			want:        windowPlan{w: 1024, h: 600, resized: true, x: 1280, y: 0, move: true},
		},
		{
			name:        "left negative-coord monitor preserved when connected",
			savedAt:     []int{-1500, -20},
			w:           900,
			h:           650,
			areas:       []area{primary, left},
			primary:     primary,
			fitToScreen: true,
			want:        windowPlan{w: 900, h: 650, resized: false, x: -1500, y: -20, move: true},
		},
		{
			name:        "right monitor unplugged centres inside primary work area below top taskbar",
			savedAt:     []int{1600, 120},
			w:           900,
			h:           600,
			areas:       []area{primary},
			primary:     primary,
			fitToScreen: true,
			want:        windowPlan{w: 900, h: 600, resized: false, x: 190, y: 84, move: true, fallback: true},
		},
		{
			name:        "right monitor unplugged and oversized fits and centres cleanly in primary",
			savedAt:     []int{1600, 120},
			w:           1600,
			h:           900,
			areas:       []area{primary},
			primary:     primary,
			fitToScreen: true,
			want:        windowPlan{w: 1280, h: 672, resized: true, x: 0, y: 48, move: true, fallback: true},
		},
		{
			name:        "partially overhanging right monitor clamped onto it",
			savedAt:     []int{2600, 700},
			w:           900,
			h:           600,
			areas:       []area{primary, right4K},
			primary:     primary,
			fitToScreen: true,
			want:        windowPlan{w: 900, h: 600, resized: false, x: 2300, y: 440, move: true},
		},
		{
			name:        "no saved position and oversized fits and centres in primary",
			savedAt:     nil,
			w:           1600,
			h:           900,
			areas:       []area{primary},
			primary:     primary,
			fitToScreen: true,
			want:        windowPlan{w: 1280, h: 672, resized: true, x: 0, y: 48, move: true, fallback: true},
		},
		{
			name:        "macOS leaves oversized resize to OS and suppresses zoom",
			savedAt:     []int{100, 50},
			w:           1600,
			h:           900,
			areas:       []area{primary},
			primary:     primary,
			fitToScreen: false,
			want:        windowPlan{w: 1600, h: 900, resized: false, x: 0, y: 48, move: true, fitted: true},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := planWindow(c.savedAt, c.w, c.h, c.sw, c.sh, c.areas, c.primary, c.fitToScreen)
			if got != c.want {
				t.Fatalf("planWindow = %+v, want %+v", got, c.want)
			}
		})
	}
}

// settleAtOn ignores off-screen coordinates (such as Windows' minimised
// sentinel -32000,-32000) when current monitors are known, preserving the
// user's last valid WindowAt.
func TestSettleAtOnRejectsOffScreenAndMinimisedSentinel(t *testing.T) {
	areas := []area{{0, 0, 1920, 1040}, {-1920, 0, 1920, 1040}}
	s := settings.Settings{WindowAt: []int{200, 150}}

	if settleAtOn(&s, -32000, -32000, 900, 650, areas) {
		t.Fatal("minimised sentinel (-32000,-32000) overwrote saved WindowAt")
	}
	if !slices.Equal(s.WindowAt, []int{200, 150}) {
		t.Fatalf("WindowAt = %v, want [200 150]", s.WindowAt)
	}
	if settleAtOn(&s, 5000, 5000, 900, 650, areas) {
		t.Fatal("off-screen coordinates overwrote saved WindowAt")
	}
	if !settleAtOn(&s, -1400, 120, 900, 650, areas) || !slices.Equal(s.WindowAt, []int{-1400, 120}) {
		t.Fatalf("valid left-monitor position not kept: %v", s.WindowAt)
	}
}

// Full save/restore persistence round-trip, KeepOwn per-machine semantics,
// and corrupt/unreadable settings.json safety ("unknown", never overwrites,
// never panics).
func TestKeepWindowStatePersistenceAndCorruptFile(t *testing.T) {
	h := t.TempDir()
	t.Setenv("HOME", h)
	t.Setenv("USERPROFILE", h)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(h, ".config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(h, ".cache"))
	t.Setenv("APPDATA", filepath.Join(h, "AppData", "Roaming"))

	areas := []area{{0, 0, 1920, 1040}, {1920, 0, 2560, 1400}}

	// Save size and position atomically on monitor 2
	if err := keepWindowState(1200, 820, 2560, 1400, false, true, 2100, 140, areas); err != nil {
		t.Fatalf("keepWindowState: %v", err)
	}
	got, ok := loadWindowPrefs()
	if !ok {
		t.Fatal("loadWindowPrefs returned ok=false on valid settings")
	}
	if !slices.Equal(got.Window, []int{1200, 820}) || !slices.Equal(got.WindowAt, []int{2100, 140}) || got.WindowMaximised {
		t.Fatalf("restored = Window:%v WindowAt:%v Max:%v", got.Window, got.WindowAt, got.WindowMaximised)
	}

	// KeepOwn preserves this machine's window geometry when remote/synced settings arrive
	incoming := settings.Settings{Window: []int{700, 500}, WindowAt: []int{10, 10}, WindowMaximised: true}
	incoming.KeepOwn(got)
	if !slices.Equal(incoming.Window, []int{1200, 820}) || !slices.Equal(incoming.WindowAt, []int{2100, 140}) || incoming.WindowMaximised {
		t.Fatalf("KeepOwn did not preserve local window state: Window:%v WindowAt:%v Max:%v", incoming.Window, incoming.WindowAt, incoming.WindowMaximised)
	}

	// Minimised sentinel via keepWindowPlace must NOT clobber saved WindowAt
	if err := keepWindowPlace(-32000, -32000, 1200, 820, areas); err != nil {
		t.Fatalf("keepWindowPlace sentinel: %v", err)
	}
	if after, ok := loadWindowPrefs(); !ok || !slices.Equal(after.WindowAt, []int{2100, 140}) {
		t.Fatalf("sentinel clobbered WindowAt: ok=%v WindowAt=%v", ok, after.WindowAt)
	}

	// Corrupt/unreadable settings.json: treated as unknown, never panics, never overwritten
	corrupt := []byte("{not valid json")
	if err := os.MkdirAll(filepath.Dir(settings.Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings.Path(), corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := loadWindowPrefs(); ok {
		t.Fatal("loadWindowPrefs returned ok=true for corrupt settings.json")
	}
	if err := keepWindowState(1000, 700, 1920, 1040, false, true, 100, 100, areas); err == nil {
		t.Fatal("keepWindowState succeeded over corrupt settings.json")
	}
	if err := keepWindowPlace(100, 100, 1000, 700, areas); err == nil {
		t.Fatal("keepWindowPlace succeeded over corrupt settings.json")
	}
	if raw, err := os.ReadFile(settings.Path()); err != nil || string(raw) != string(corrupt) {
		t.Fatalf("corrupt settings.json was modified: %q (%v)", raw, err)
	}
}
