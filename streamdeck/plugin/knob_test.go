package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"lightwave-sd/internal/lw"
	"lightwave-sd/internal/sd"
)

// fakeLightwave stands in for the app on its socket: it answers every command
// with the same state and remembers what it was asked.
type fakeLightwave struct {
	mu   sync.Mutex
	cmds []string
}

func (f *fakeLightwave) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.cmds {
		if c != "STATE" {
			out = append(out, c)
		}
	}
	return out
}

func startFakeLightwave(t *testing.T, st lw.State) *fakeLightwave {
	t.Helper()
	// A socket path has to be short, and the test's own temp folder is not.
	dir, err := os.MkdirTemp("", "lw")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LIGHTWAVE_SOCK", path)
	t.Cleanup(func() { ln.Close(); os.RemoveAll(dir) })
	reply, _ := json.Marshal(st)
	f := &fakeLightwave{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				line, err := bufio.NewReader(c).ReadString('\n')
				if err != nil {
					return
				}
				f.mu.Lock()
				f.cmds = append(f.cmds, strings.TrimSpace(line))
				f.mu.Unlock()
				_, _ = c.Write(append(append([]byte("STATE "), reply...), '\n'))
			}()
		}
	}()
	return f
}

// deckPlugin is a plugin wired to a stand-in Lightwave and a deck that only
// records what is sent to it.
func deckPlugin(t *testing.T, st lw.State) (*plugin, *fakeLightwave, func() []map[string]any) {
	t.Helper()
	f := startFakeLightwave(t, st)
	conn, sent, stop := sd.Loopback()
	t.Cleanup(stop)
	p := &plugin{
		sd: conn, client: lw.NewClient(),
		state: st, haveState: true,
		contexts:  map[string]*instance{},
		sweepWake: make(chan struct{}, 1),
	}
	return p, f, sent
}

func (p *plugin) addDial(context, action string) {
	p.contexts[context] = &instance{context: context, action: action, controller: encoder}
}

func touchEv(context, action string, hold bool) sd.Event {
	ev := sd.Event{Event: "touchTap", Context: context, Action: action}
	ev.Payload.Hold = hold
	return ev
}

// sentTo waits until the newest event of this kind sent to context carries
// key = want, and returns its payload. The deck reads on its own goroutine, so
// a message can land a moment after the call that sent it returns.
func sentTo(t *testing.T, sent func() []map[string]any, context, event, key string, want any) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var last map[string]any
		msgs := sent()
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i]["context"] == context && msgs[i]["event"] == event {
				last, _ = msgs[i]["payload"].(map[string]any)
				break
			}
		}
		if last != nil && last[key] == want {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s to %q: %s = %v, want %v", event, context, key, last[key], want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The strips above Light Sweep, Palette and Color Mode change the whole room,
// so a quick tap does nothing there and only a held touch counts. A push still
// works, and so does a tap on the dials whose strip only concerns one light.
func TestQuickTapOnARoomWideStripDoesNothing(t *testing.T) {
	st := pads(map[int]bool{2: true, 5: true})
	p, lightwave, _ := deckPlugin(t, st)
	p.addDial("sweep", actSweep)
	p.addDial("palette", actPalette)
	p.addDial("mode", actMode)
	p.addDial("color", actLightColor)
	p.addDial("bright", actBrightness)

	for _, c := range []struct{ context, action string }{
		{"sweep", actSweep}, {"palette", actPalette}, {"mode", actMode},
	} {
		p.touch(touchEv(c.context, c.action, false))
	}
	if got := lightwave.asked(); len(got) != 0 {
		t.Fatalf("a quick tap changed the room: %q", got)
	}

	p.touch(touchEv("sweep", actSweep, true))
	p.touch(touchEv("palette", actPalette, true))
	p.touch(touchEv("mode", actMode, true))
	if got := strings.Join(lightwave.asked(), ","); got != "ALL_TOGGLE,MODE next,MODE next" {
		t.Fatalf("held touches sent %q", got)
	}

	// One light's colour source, and which light Brightness is on, are not
	// room-wide: a quick tap still does them.
	p.touch(touchEv("color", actLightColor, false))
	if got := lightwave.asked(); len(got) != 4 || !strings.HasPrefix(got[3], "LIGHT_COLOR 2 ") {
		t.Fatalf("a tap on Light Color sent %q", got)
	}
	p.touch(touchEv("bright", actBrightness, false))
	if p.contexts["bright"].pick != 2 {
		t.Fatalf("a tap on Brightness left it on pad %d, want 2", p.contexts["bright"].pick)
	}
}

// Tapped onto one light, the Brightness dial goes back to every light once it
// has been left alone, and a tap or turn in the meantime keeps it there.
func TestBrightnessDialGoesBackToAllWhenLeftAlone(t *testing.T) {
	old := pickIdle
	pickIdle = time.Hour // the timers must not fire; the test calls them
	t.Cleanup(func() { pickIdle = old })

	st := pads(map[int]bool{2: true, 5: true})
	p, _, sent := deckPlugin(t, st)
	p.addDial("bright", actBrightness)
	inst := p.contexts["bright"]

	p.press(sd.Event{Context: "bright", Action: actBrightness})
	if inst.pick != 2 {
		t.Fatalf("first tap: on pad %d, want 2", inst.pick)
	}
	sentTo(t, sent, "bright", "setFeedback", "title", "Pad 2 · 1 of 2")
	first := inst.pickGen

	// A turn while it is on the light starts the wait again.
	p.rotate(turn2("bright", 1))
	p.releasePick("bright", first)
	if inst.pick != 2 {
		t.Fatal("the dial let go of its light while it was still being turned")
	}

	p.releasePick("bright", inst.pickGen)
	if inst.pick != 0 {
		t.Fatalf("left alone, the dial stayed on pad %d", inst.pick)
	}
	sentTo(t, sent, "bright", "setFeedback", "title", "All Lights · 2 on")
}

func turn2(context string, ticks int) sd.Event {
	ev := sd.Event{Context: context, Action: actBrightness}
	ev.Payload.Ticks = ticks
	return ev
}

// The timer really is armed: with a short wait the dial lets go by itself.
func TestBrightnessDialLetsGoByItself(t *testing.T) {
	old := pickIdle
	pickIdle = 40 * time.Millisecond
	t.Cleanup(func() { pickIdle = old })

	p, _, _ := deckPlugin(t, pads(map[int]bool{2: true, 5: true}))
	p.addDial("bright", actBrightness)
	p.press(sd.Event{Context: "bright", Action: actBrightness})
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		pick := p.contexts["bright"].pick
		p.mu.Unlock()
		if pick == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("still on pad %d long after the wait", pick)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A light saved on the Brightness dial by an older build is ignored: the dial
// starts on every light.
func TestBrightnessDialIgnoresASavedLight(t *testing.T) {
	p := &plugin{contexts: map[string]*instance{}}
	ev := sd.Event{Context: "bright", Action: actBrightness}
	ev.Payload.Settings = json.RawMessage(`{"light":2}`)
	ev.Payload.Controller = encoder
	p.trackContext(ev)
	if got := p.contexts["bright"].pick; got != 0 {
		t.Fatalf("dial came up on pad %d", got)
	}
}

// When Lightwave goes away every Lightwave key and dial says so, once, and the
// first state after it is back clears it. Keys for other things are left be.
func TestDeckSaysWhenLightwaveIsNotRunning(t *testing.T) {
	st := pads(map[int]bool{2: true})
	p, _, sent := deckPlugin(t, st)
	p.addDial("bright", actBrightness)
	p.addDial("sweep", actSweep)
	p.contexts["pad"] = &instance{context: "pad", action: actPad, controller: "Keypad", settings: settings{Pad: 2}}
	p.contexts["plug"] = &instance{context: "plug", action: actTapo, controller: "Keypad"}

	p.onLightwaveGone()
	if p.haveState {
		t.Fatal("the plugin still trusts the last state")
	}
	for _, dial := range []string{"bright", "sweep"} {
		fb := sentTo(t, sent, dial, "setFeedback", "value", "Not running")
		if fb["title"] != "Lightwave" {
			t.Fatalf("%s strip = %v", dial, fb)
		}
	}
	sentTo(t, sent, "pad", "setTitle", "title", "Lightwave\nnot running")
	sentTo(t, sent, "pad", "setState", "state", float64(0))
	for _, m := range sent() {
		if m["context"] == "plug" {
			t.Fatalf("a plug key was repainted: %v", m)
		}
	}

	// The retries that follow find it still gone: nothing more is sent.
	before := len(sent())
	p.onLightwaveGone()
	time.Sleep(30 * time.Millisecond)
	if after := len(sent()); after != before {
		t.Fatalf("a second notice repainted the deck: %d more messages", after-before)
	}

	p.applyState(st)
	sentTo(t, sent, "bright", "setFeedback", "title", "All Lights · 1 on")
	if p.gone || !p.haveState {
		t.Fatal("the plugin did not notice Lightwave was back")
	}
}

// The Brightness dial says so when its command cannot be sent, instead of
// doing nothing.
func TestBrightnessDialAlertsWhenLightwaveIsGone(t *testing.T) {
	conn, sent, stop := sd.Loopback()
	t.Cleanup(stop)
	t.Setenv("LIGHTWAVE_SOCK", filepath.Join(t.TempDir(), "nobody-home"))
	p := &plugin{sd: conn, client: lw.NewClient(), contexts: map[string]*instance{}}
	p.addDial("bright", actBrightness)
	p.rotate(turn2("bright", 1))
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, m := range sent() {
			if m["event"] == "showAlert" && m["context"] == "bright" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no alert was shown; sent: %v", sent())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The Monitor Bar dial's pages name what they change, and the front light's
// level reads differently from the whole bar's brightness.
func TestMonitorPagesNameWhatTheyChange(t *testing.T) {
	st := lw.State{
		Brightness: 50, FrontWarmth: 2700, FrontLevel: 100,
		Pads: []lw.Pad{{Number: 1, Name: "Monitor", Bound: true, On: true, Front: true, Trim: 100, Level: 50}},
	}
	p, _, sent := deckPlugin(t, st)
	p.addDial("bar", actMonitor)
	inst := p.contexts["bar"]
	want := []struct{ knob, title, value string }{
		{knobTemperature, "Front light · Warmness", "2700K"},
		{knobFrontLevel, "Front light · Level", "100%"},
		{knobBrightness, "Monitor Bar · Brightness", "50%"},
	}
	strips := map[string]bool{}
	for _, w := range want {
		inst.knob = w.knob
		p.render(inst, st)
		fb := sentTo(t, sent, "bar", "setFeedback", "title", w.title)
		if fb["value"] != w.value {
			t.Fatalf("page %q: value %v, want %q", w.knob, fb["value"], w.value)
		}
		strips[fb["strip"].(string)] = true
	}
	if len(strips) != len(want) {
		t.Fatal("two pages drew the same picture")
	}

	st.Pads[0].On = false
	inst.knob = knobFrontLevel
	p.render(inst, st)
	sentTo(t, sent, "bar", "setFeedback", "title", "Bar off · Front level")
}
