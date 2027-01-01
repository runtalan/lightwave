package main

import (
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"lightwave/internal/color"
	"lightwave/internal/config"
	"lightwave/internal/govee"
)

// roomApp is a room of lit LAN lamps, one pad each, at the slider's level.
func roomApp(brightness int, ips ...string) *App {
	a := &App{
		configured: true,
		pool:       map[int]bool{},
		slots:      make([]config.SlotBinding, 9),
		brightness: brightness,
		lastColor:  map[string]color.RGBK{},
		brightKick: make(chan struct{}, 1),
		stop:       make(chan struct{}),
	}
	a.pendingBright.Store(int32(brightness))
	a.lastSentBright = brightness
	for i := range a.slots {
		a.slots[i].Slot = i + 1
		if i < len(ips) {
			a.slots[i].DeviceID = "LAMP" + ips[i][strings.LastIndex(ips[i], ".")+1:]
			a.slots[i].IP, a.slots[i].Model = ips[i], "H6072"
			a.pool[i+1] = true
		}
	}
	return a
}

func status(ip string, level int) govee.DevStatus {
	return govee.DevStatus{IP: ip, On: true, Brightness: level}
}

// A Govee lamp on no pad is not part of the room.
func TestUnboundLampLeavesSliderBe(t *testing.T) {
	a := roomApp(60, "192.0.2.10")
	a.applyDeviceStatus(status("192.0.2.200", 15))
	if a.brightness != 60 {
		t.Fatalf("slider went to %d for a lamp on no pad, want 60", a.brightness)
	}
}

// A lamp just lit may answer with the level it had before it was told.
func TestJustLitLampLeavesSliderBe(t *testing.T) {
	a := roomApp(60, "192.0.2.10")
	a.slotTouched = map[int]time.Time{1: time.Now()}
	a.applyDeviceStatus(status("192.0.2.10", 100))
	if a.brightness != 60 {
		t.Fatalf("slider went to %d on a stale reply, want 60", a.brightness)
	}
}

// One lamp changed elsewhere must not swing the room's slider on every poll;
// the whole room changing still carries it, as does a lone lamp.
func TestSliderFollowsTheRoomNotOneLamp(t *testing.T) {
	a := roomApp(80, "192.0.2.10", "192.0.2.11", "192.0.2.12")
	poll := func(levels ...int) {
		for i, l := range levels {
			a.applyDeviceStatus(status("192.0.2.1"+string(rune('0'+i)), l))
		}
	}
	poll(80, 80, 80)
	for i := 0; i < 2; i++ {
		poll(80, 30) // looked at before the third lamp answers
		if a.brightness != 80 {
			t.Fatalf("one lamp at 30 moved the slider to %d, want 80", a.brightness)
		}
		poll(80, 30, 80)
	}
	poll(30, 30, 30)
	if a.brightness != 30 {
		t.Fatalf("whole room at 30 left the slider at %d", a.brightness)
	}
	// Just launched, slider unknown, first answer from the odd one out.
	b := roomApp(80, "192.0.2.10", "192.0.2.11", "192.0.2.12")
	a = b
	poll(30, 59, 59)
	if a.brightness != 59 {
		t.Fatalf("slider settled at %d, want 59 where most lamps are", a.brightness)
	}
	a = roomApp(80, "192.0.2.10")
	poll(45)
	if a.brightness != 45 {
		t.Fatalf("a lone lamp at 45 left the slider at %d", a.brightness)
	}
}

// Dimming one lamp, then hearing the level it had before, must not be read as
// the room having gone to full.
func TestTrimIgnoresAReplyAlreadyOnItsWay(t *testing.T) {
	a := roomApp(59, "192.0.2.10")
	if err := a.SetSlotLevel(1, 9); err != nil {
		t.Fatal(err)
	}
	a.applyDeviceStatus(status("192.0.2.10", 59))
	if a.brightness != 59 {
		t.Fatalf("slider jumped to %d, want 59", a.brightness)
	}
}

// The slider is absolute even when it lands where it already was.
func TestSliderAtSameValueStillResetsATrimmedLamp(t *testing.T) {
	a := roomApp(100, "192.0.2.10", "192.0.2.11")
	a.slots[0].Trim = 40
	got := make(chan map[string]int, 4)
	sendMu.Lock()
	old := sendPoolFunc
	sendPoolFunc = func(m map[string]int, _ bool) { got <- m }
	sendMu.Unlock()
	t.Cleanup(func() {
		close(a.stop)
		sendMu.Lock()
		sendPoolFunc = old
		sendMu.Unlock()
	})
	go a.brightnessPump()
	a.SetBrightness(100)
	select {
	case m := <-got:
		if m["192.0.2.10"] != 100 {
			t.Fatalf("sent %v, want the dimmed lamp at 100", m)
		}
	case <-time.After(time.Second):
		t.Fatal("the dimmed lamp was never sent its new level")
	}
}

// Turning the dial quickly must not lose steps to the pump.
func TestNudgesSurviveThePump(t *testing.T) {
	a := roomApp(10, "192.0.2.10", "192.0.2.11")
	sendMu.Lock()
	old := sendPoolFunc
	sendPoolFunc = func(map[string]int, bool) {}
	sendMu.Unlock()
	t.Cleanup(func() {
		close(a.stop)
		sendMu.Lock()
		sendPoolFunc = old
		sendMu.Unlock()
	})
	a.slots[0].Trim = 50 // so every step also saves the pad map
	go a.brightnessPump()
	for i := 0; i < 40; i++ {
		a.NudgeBrightness(2)
		time.Sleep(7 * time.Millisecond)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.brightness != 90 {
		t.Fatalf("40 steps of 2 from 10 gave %d, want 90", a.brightness)
	}
}

// A colour write lights a lamp, so none may follow the switch-off.
func TestAllOffLandsAfterAPaint(t *testing.T) {
	const ip = "192.0.2.10"
	a := roomApp(60, ip)
	a.slots[0].Model = "H6001"                     // one colour, so the paint ramps
	a.lastColor[ip] = color.RGBK{R: 1, G: 2, B: 3} // from somewhere else
	var mu sync.Mutex
	var sent []string
	govee.SetTestControlSink(func(_, p string) {
		mu.Lock()
		sent = append(sent, p)
		mu.Unlock()
	})
	t.Cleanup(func() { govee.SetTestControlSink(nil) })
	done := make(chan struct{})
	go func() { a.paintScene(false); close(done) }()
	time.Sleep(20 * time.Millisecond) // part-way up the ramp
	a.AllOff()
	<-done
	mu.Lock()
	defer mu.Unlock()
	if last := sent[len(sent)-1]; !strings.Contains(last, `"cmd":"turn","data":{"value":0}`) {
		t.Fatalf("last write after All Off was %s", last)
	}
}

// Giving the bar a colour of its own ends the scene that would hide it.
func TestOwnColourEndsBarScene(t *testing.T) {
	a := sceneApp("192.0.2.10", "192.0.2.11")
	a.barScene = "Cyber"
	govee.SetTestControlSink(func(_, _ string) {})
	t.Cleanup(func() { govee.SetTestControlSink(nil) })
	if err := a.SetSlotColor(2, config.LampPalette, "Ocean", 0); err != nil || a.barScene != "Cyber" {
		t.Fatalf("another lamp's colour: scene=%q err=%v, want it kept", a.barScene, err)
	}
	if err := a.SetSlotColor(1, config.LampPalette, "Ocean", 0); err != nil || a.barScene != "" {
		t.Fatalf("the bar's colour: scene=%q err=%v, want it ended", a.barScene, err)
	}
}

// A dial turned while Config holds unsaved pad edits saves the level and not
// the edits, so Cancel still throws those away.
func TestLevelSaveLeavesUnsavedPadEdits(t *testing.T) {
	a := roomApp(50, "192.0.2.10", "192.0.2.11")
	if err := a.PersistNow(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.MoveSlot(1, 5); err != nil {
		t.Fatal(err)
	}
	if err := a.SetSlotLevel(5, 20); err != nil {
		t.Fatal(err)
	}
	f := config.LoadSlotFile()
	if f.Slots[0].DeviceID != "LAMP10" || f.Slots[4].DeviceID != "" {
		t.Fatalf("unsaved move reached the saved map: %+v", f.Slots)
	}
	if f.Slots[0].Trim != 40 {
		t.Fatalf("saved trim = %d, want 40", f.Slots[0].Trim)
	}
	if err := a.PersistNow(); err != nil || a.mapDirty {
		t.Fatalf("after a save: err=%v dirty=%v", err, a.mapDirty)
	}
	if f = config.LoadSlotFile(); f.Slots[4].DeviceID != "LAMP10" {
		t.Fatal("an explicit save must write the move")
	}
}

func TestRenameCutsWholeCharacters(t *testing.T) {
	a := roomApp(50, "192.0.2.10")
	if _, err := a.RenameSlot(1, "x"+strings.Repeat("é", 50)); err != nil {
		t.Fatal(err)
	}
	if got := a.slots[0].Custom; !utf8.ValidString(got) || utf8.RuneCountInString(got) != 40 {
		t.Fatalf("custom name %q", got)
	}
}

// Every control the app honours from a phone has to exist on the page's side,
// or the slider for it throws and does nothing.
func TestPhoneBridgeOffersEveryControl(t *testing.T) {
	api, err := os.ReadFile("webapi.go")
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := os.ReadFile("internal/web/bridge.js")
	if err != nil {
		t.Fatal(err)
	}
	remote := string(bridge)
	remote = remote[strings.Index(remote, "var REMOTE"):strings.Index(remote, "var LOCAL")]
	cases := regexp.MustCompile(`(?m)^\tcase "(\w+)":`).FindAllStringSubmatch(string(api), -1)
	if len(cases) < 10 {
		t.Fatalf("found only %d controls in webapi.go", len(cases))
	}
	for _, c := range cases {
		if !strings.Contains(remote, "'"+c[1]+"'") {
			t.Errorf("bridge.js does not offer %s", c[1])
		}
	}
}
