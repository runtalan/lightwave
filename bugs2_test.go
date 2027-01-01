package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"lightwave/internal/color"
	"lightwave/internal/config"
	"lightwave/internal/govee"
)

// A change that lands while a state push is on its way out gets a push of its
// own; it used to be dropped, leaving the window on the value before.
func TestChangeDuringAnEmitIsEmitted(t *testing.T) {
	a := roomApp(50, "192.0.2.10")
	a.emitMu.Lock() // a push in progress
	a.scheduleStateEmit()
	time.Sleep(120 * time.Millisecond) // past the pacing delay, now publishing
	again := a.emitPending.CompareAndSwap(0, 1)
	a.emitMu.Unlock()
	if !again {
		t.Fatal("a change during the push could not ask for another")
	}
}

// barWrites counts what one call sends the bar.
func barWrites(t *testing.T, bar string, do func()) int {
	t.Helper()
	var mu sync.Mutex
	n := 0
	govee.SetTestControlSink(func(ip, _ string) {
		mu.Lock()
		if ip == bar {
			n++
		}
		mu.Unlock()
	})
	defer govee.SetTestControlSink(nil)
	do()
	mu.Lock()
	defer mu.Unlock()
	return n
}

// The fade paints only lamps that follow the room, so a bar with a colour of
// its own has to be handed it back by whatever disturbed it.
func TestFadeDoesNotStrandABarWithItsOwnColour(t *testing.T) {
	const bar, bulb = "192.0.2.91", "192.0.2.92"
	fading := func(own bool) *App {
		a := sceneApp(bar, bulb)
		a.dancing, a.brightness = true, 50
		if own {
			a.slots[0].Color, a.slots[0].Palette = config.LampPalette, "Ocean"
		}
		return a
	}
	room := barWrites(t, bar, fading(false).paintFrontWarmth)
	own := barWrites(t, bar, fading(true).paintFrontWarmth)
	if own <= room {
		t.Fatalf("front warmth during a fade: %d writes with its own colour, %d without; the colour was not put back", own, room)
	}
	room = barWrites(t, bar, func() { fading(false).applyBarScene(true) })
	own = barWrites(t, bar, func() { fading(true).applyBarScene(true) })
	if own <= room {
		t.Fatalf("scene ended during a fade: %d writes with its own colour, %d without; the scene was left playing", own, room)
	}
}

// With no cloud answer, discovery knows a lamp only by its model. That must
// not replace the name the pad already has.
func TestLANOnlyDiscoveryKeepsNames(t *testing.T) {
	for _, d := range govee.Merge(nil, []govee.Device{{ID: "AA:BB", Model: "H6072", IP: "192.0.2.5"}, {ID: "CC"}}) {
		if got := givenName(d); got != "" {
			t.Errorf("%+v: discovery's name %q would overwrite the pad's", d, got)
		}
	}
	named := govee.Merge([]govee.Device{{ID: "AA:BB", Name: "Bedroom Lamp", Model: "H6072"}}, nil)
	if got := givenName(named[0]); got != "Bedroom Lamp" {
		t.Fatalf("cloud name = %q", got)
	}
}

// The room's palette comes back after a relaunch.
func TestPaletteSurvivesRelaunch(t *testing.T) {
	a := roomApp(50)
	a.pool = map[int]bool{}
	i, ok := color.IndexOf("Ocean")
	if !ok {
		t.Fatal("no Ocean palette")
	}
	a.SetPalette(i)
	a.flushSettings()
	if got := config.LoadSettings().Palette; got != "Ocean" {
		t.Fatalf("saved palette = %q, want Ocean", got)
	}
	a.CycleColor(1)
	a.flushSettings()
	if got, want := config.LoadSettings().Palette, color.Palettes[(i+1)%len(color.Palettes)].Name; got != want {
		t.Fatalf("after a step: saved palette = %q, want %q", got, want)
	}
	b := NewApp(false, true)
	if got := b.engine.Name(); got != config.LoadSettings().Palette {
		t.Fatalf("relaunch came back in %q", got)
	}
}

// Dialling up from a slider at zero must not leave every lamp a point above
// the slider, carried as a trim from then on.
func TestDialUpFromZeroLeavesNoTrims(t *testing.T) {
	a := roomApp(0, "192.0.2.10", "192.0.2.11")
	for i := 0; i < 5; i++ {
		a.NudgeBrightness(1)
	}
	for _, s := range a.slots[:2] {
		if s.Trim != 0 {
			t.Fatalf("pad %d carries trim %d after dialling up from zero", s.Slot, s.Trim)
		}
	}
	if a.brightness != 6 {
		t.Fatalf("slider = %d, want 6 (zero and one are the same level)", a.brightness)
	}
}

// Taking a lamp off its pad and putting it back, or dropping it on the pad it
// is already on, keeps its name, level and colour, in memory and on disk.
func TestRebindingKeepsWhatWasSetOnTheLamp(t *testing.T) {
	a := roomApp(50, "192.0.2.10", "192.0.2.11")
	a.catalog = []govee.Device{{ID: "LAMP10", Name: "Lamp", Model: "H6072", IP: "192.0.2.10"}}
	a.slots[0].Custom, a.slots[0].Trim = "Desk", 40
	a.slots[0].Color, a.slots[0].Palette = config.LampPalette, "Ocean"
	if err := a.PersistNow(); err != nil {
		t.Fatal(err)
	}
	want := a.slots[0]
	check := func(when string) {
		t.Helper()
		if got := a.slots[0]; got.Custom != want.Custom || got.Trim != want.Trim || got.Palette != want.Palette || got.Color != want.Color {
			t.Fatalf("%s: pad 1 is %+v, want %+v", when, got, want)
		}
	}
	if _, err := a.AssignSlot(1, "LAMP10"); err != nil {
		t.Fatal(err)
	}
	check("dropped on its own pad")
	if _, err := a.AssignSlot(1, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AssignSlot(1, "LAMP10"); err != nil {
		t.Fatal(err)
	}
	check("taken off and put back")
	// Another pad's level saved meanwhile must not strip the saved entry.
	if err := a.SetSlotLevel(2, 20); err != nil {
		t.Fatal(err)
	}
	if got := config.LoadSlotFile().Slots[0]; got.Custom != "Desk" || got.Trim != 40 || got.Palette != "Ocean" {
		t.Fatalf("saved pad 1 is %+v", got)
	}
}

// The lamps that are on stay in the pool, on whichever pads the map has them,
// when Config is cancelled or saved.
func TestPoolFollowsTheLampsThroughCancelAndSave(t *testing.T) {
	a := roomApp(50, "192.0.2.10", "192.0.2.11")
	a.pool = map[int]bool{1: true}
	a.lastPool = map[int]bool{1: true}
	if err := a.PersistNow(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.MoveSlot(1, 5); err != nil {
		t.Fatal(err)
	}
	_ = a.DiscardConfig() // closing fails with no window; the state is what matters
	if !a.pool[1] || len(a.pool) != 1 {
		t.Fatalf("after Cancel the pool is %v, want pad 1, where the lit lamp is again", a.pool)
	}
	if !a.lastPool[1] || len(a.lastPool) != 1 {
		t.Fatalf("after Cancel Recall would bring back %v, want pad 1", a.lastPool)
	}
	// Save swaps the map in the same way; it also starts a scan, so the swap
	// is made here by hand.
	a.mu.Lock()
	lit, last := a.poolDevicesLocked()
	a.slots[0], a.slots[4] = a.slots[4], a.slots[0]
	a.repoolLocked(lit, last)
	a.mu.Unlock()
	if !a.pool[5] || len(a.pool) != 1 || !a.lastPool[5] {
		t.Fatalf("after Save the pool is %v and Recall's %v, want pad 5, where the lit lamp now is", a.pool, a.lastPool)
	}
}

// Every Go call the shared UI makes has to exist on the phone page too, or
// the code reaching it throws there.
func TestPhoneBridgeDefinesEveryCallTheUIMakes(t *testing.T) {
	bridge, err := os.ReadFile("internal/web/bridge.js")
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob("frontend/src/*.tsx")
	imports := regexp.MustCompile(`(?s)import \{([^}]*)\} from '\.\./wailsjs/go/main/App'`)
	seen := 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range imports.FindAllStringSubmatch(string(src), -1) {
			for _, name := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
				seen++
				if !strings.Contains(string(bridge), "'"+name+"'") {
					t.Errorf("%s calls %s, which bridge.js does not define", f, name)
				}
			}
		}
	}
	if seen < 20 {
		t.Fatalf("found only %d calls in the UI", seen)
	}
}

// Changing the listen address keeps the token; only SetWebConfig replaces it.
func TestWebAddrKeepsTheToken(t *testing.T) {
	a := roomApp(50)
	a.settings.WebToken = "s3cret"
	if _, err := a.SetWebAddr("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	if a.settings.WebToken != "s3cret" || a.settings.WebAddr != "127.0.0.1:0" {
		t.Fatalf("settings = %+v", a.settings)
	}
	if _, err := a.SetWebConfig("", ""); err != nil {
		t.Fatal(err)
	}
	if a.settings.WebToken != "" || a.settings.WebAddr != config.DefaultWebAddr {
		t.Fatalf("after clearing: %+v", a.settings)
	}
}
