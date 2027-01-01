// Command lightwave-sd is the Stream Deck plugin for Lightwave.
//
// It is a protocol adapter, not a second copy of the app: Stream Deck events
// come in over a WebSocket, and lighting commands go out to the running
// Lightwave daemon over its local socket. All device logic — LAN discovery,
// the BLE bridge, palettes, rate limiting — stays in Lightwave.
//
// That split is also what makes Bluetooth work. The OS gates BLE on the
// responsible process, and the Stream Deck app does not hold that permission,
// so the plugin asks Lightwave to do the work.
package main

import (
	"encoding/json"
	"flag"
	"image"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"lightwave-sd/internal/dreame"
	"lightwave-sd/internal/lw"
	"lightwave-sd/internal/render"
	"lightwave-sd/internal/sd"
	"lightwave-sd/internal/tapo"
)

// Action UUIDs, matching manifest.json.
const (
	actPad        = "com.dinksf.lightwave.pad"
	actAllOff     = "com.dinksf.lightwave.alloff"
	actPalette    = "com.dinksf.lightwave.palette"
	actDance      = "com.dinksf.lightwave.dance"
	actGradient   = "com.dinksf.lightwave.gradient"
	actBrightness = "com.dinksf.lightwave.brightness"
	actStatus     = "com.dinksf.lightwave.status"
	actSweep      = "com.dinksf.lightwave.sweep"
	actMode       = "com.dinksf.lightwave.mode"
	actMonitor    = "com.dinksf.lightwave.monitor"
	actLightLevel = "com.dinksf.lightwave.lightlevel"
	actLightColor = "com.dinksf.lightwave.lightcolor"
	actTapo       = "com.dinksf.lightwave.tapo"
	actVacuum     = "com.dinksf.lightwave.vacuum"
	actVacuumBar  = "com.dinksf.lightwave.vacuumbar"
)

// Controller kinds Stream Deck reports for an action instance.
const encoder = "Encoder"

// Sweep pacing. One light per step is the whole point of the knob — the room
// should fill and empty visibly rather than all at once — and the gap also
// keeps a fast spin from firing eight lamp commands into the daemon at once.
const (
	sweepStepDelay = 300 * time.Millisecond
	// A knob left alone this long re-anchors to the lights as they actually
	// are, so a pad toggled from the HUD or the numpad in the meantime does not
	// make the next turn jump.
	sweepIdle = 2 * time.Second
	// sweepStopped is the target after a push of the knob: no walk, and the
	// next turn counts from the room as it then is.
	sweepStopped = -1
)

func main() {
	port := flag.Int("port", 0, "Stream Deck websocket port")
	pluginUUID := flag.String("pluginUUID", "", "plugin instance uuid")
	registerEvent := flag.String("registerEvent", "registerPlugin", "registration event name")
	info := flag.String("info", "", "registration info json")
	flag.Parse()
	_ = info

	setupLogging()
	log.Printf("lightwave-sd starting (port=%d uuid=%s)", *port, *pluginUUID)

	if *port == 0 || *pluginUUID == "" {
		log.Fatalf("missing -port/-pluginUUID; this binary is launched by Stream Deck")
	}

	p := &plugin{
		client:     lw.NewClient(),
		tapo:       tapo.NewClient(),
		dreame:     dreame.NewClient(),
		pluginUUID: *pluginUUID,
		contexts:   map[string]*instance{},
		plugs:      map[string]plugView{},
		vacs:       map[string]vacView{},
		sweepWake:  make(chan struct{}, 1),
		plugWake:   make(chan struct{}, 1),
		vacWake:    make(chan struct{}, 1),
	}

	conn, err := sd.Dial(*port, *pluginUUID, *registerEvent)
	if err != nil {
		log.Fatalf("connect to Stream Deck: %v", err)
	}
	p.sd = conn
	// The TP-Link login for Tapo plugs lives in Stream Deck's global settings.
	conn.GetGlobalSettings(*pluginUUID)

	// Lightwave state pushes drive key appearance, so keys reflect changes made
	// from the HUD, the numpad, or the lamps themselves.
	go p.client.Subscribe(p.onLightwaveState, p.onLightwaveGone)
	go p.animate()
	go p.sweepLoop()
	go p.plugLoop()
	go p.vacuumLoop()

	conn.Run(p.onEvent)
}

func setupLogging() {
	var logDir string
	if runtime.GOOS == "windows" {
		base, err := os.UserConfigDir()
		if err != nil {
			return
		}
		logDir = filepath.Join(base, "Lightwave", "Logs")
	} else {
		dir, err := os.UserHomeDir()
		if err != nil {
			return
		}
		logDir = filepath.Join(dir, "Library", "Logs", "Lightwave")
	}
	l := &logFile{path: filepath.Join(logDir, "streamdeck-plugin.log")}
	if err := l.open(); err != nil {
		return
	}
	log.SetOutput(l)
}

// instance is one key on the deck.
type instance struct {
	action   string
	context  string
	settings settings
	// controller is "Keypad" or "Encoder". A dial draws into its touch-strip
	// layout rather than a key image, so the same action renders differently.
	controller string
	// offline is set while the key shows that Lightwave is not running, so the
	// first real state clears it.
	offline bool
	// custom is set once the user types their own key title in Stream Deck.
	// Long lamp names ("ClaudiaBulbH6001-C883") do not wrap onto a 72px key,
	// so the light name is only a starting point: the plugin seeds it, and
	// from the first manual edit onward it leaves the title alone.
	custom bool
	// title is the pad title the plugin last wrote and prevTitle the one
	// before it; titled is set once there is one. A title is written again
	// only when the light's name or binding changes, so one the user typed or
	// deliberately cleared is not re-filled on the next state push.
	title, prevTitle string
	titled           bool
	// knob is which page a monitor bar dial is on: knobFrontLevel,
	// knobBrightness, knobScene, or "" for the front light's warmness.
	// Pushing the dial moves to the next.
	// Held here rather than read back from settings on every event, because
	// an event already in flight still carries the settings from before the
	// push and would move it straight back.
	knob string
	// pick is the light the main brightness dial is on, 0 for every light.
	// A tap moves it, and it goes back to 0 once the dial has been left alone
	// for pickIdle: at rest this dial always means the whole room. pickGen
	// counts taps and turns, so a timer set by an earlier one does nothing.
	pick    int
	pickGen int
	// layout is the touch-strip layout last set on a monitor bar dial, ""
	// until the plugin has set one.
	layout string
}

type settings struct {
	Pad       int    `json:"pad,omitempty"`
	Direction string `json:"direction,omitempty"`
	// Knob is a monitor bar dial's saved page; see instance.knob.
	Knob string `json:"knob,omitempty"`
	// Light is the pad the light dials were last on; see plugin.light. The
	// main brightness dial used to save its own light here too; it no longer
	// does, and one saved by an older build is ignored.
	Light int `json:"light,omitempty"`
	// Host and Name are a Tapo plug key's plug: its address on the LAN, and the
	// label to draw on the key.
	Host string `json:"host,omitempty"`
	Name string `json:"name,omitempty"`
	// DID and Mode are a vacuum key's vacuum (its Dreame device id) and what a
	// press does: "dock" sends it home, "room" cleans one room, anything else
	// starts or pauses it.
	// Name labels the key, as for a plug.
	DID  string `json:"did,omitempty"`
	Mode string `json:"mode,omitempty"`
	// Room is the map's number for the room a "room" key cleans, and Repeat how
	// many passes (1 to 3).
	Room   int `json:"room,omitempty"`
	Repeat int `json:"repeat,omitempty"`
}

// The monitor bar dial's pages, in the order a push walks them: the front
// light's two, then the whole bar's brightness, then the back light's scenes.
// Temperature is the empty string, so settings saved before the pages had
// names still read as it.
const (
	knobTemperature = ""
	knobFrontLevel  = "frontlevel"
	knobBrightness  = "brightness"
	knobScene       = "scene"
)

var monitorKnobs = []string{knobTemperature, knobFrontLevel, knobBrightness, knobScene}

// pickIdle is how long the main brightness dial stays on one light after the
// last tap or turn before it goes back to every light.
var pickIdle = 5 * time.Second

// nextKnob is the page a push on the monitor bar dial moves to.
func nextKnob(knob string) string {
	for i, k := range monitorKnobs {
		if k == knob {
			return monitorKnobs[(i+1)%len(monitorKnobs)]
		}
	}
	return knobTemperature
}

type plugin struct {
	sd         *sd.Conn
	client     *lw.Client
	tapo       *tapo.Client
	dreame     *dreame.Client
	pluginUUID string

	mu        sync.Mutex
	contexts  map[string]*instance
	state     lw.State
	haveState bool
	// gone is set once the deck has been painted as "not running", so the
	// retries that follow do not paint it again.
	gone  bool
	phase float64
	// icons holds scene pictures already read from disk, by path.
	icons map[string]image.Image

	// How many lights the sweep knob is currently asking for, and when it was
	// last turned. sweepLoop walks the room towards the target one light at a
	// time; sweepWake nudges it awake.
	sweepTarget int
	sweepAt     time.Time
	// sweeping is set while sweepLoop is walking towards the target.
	sweeping  bool
	sweepWake chan struct{}

	// What each Tapo plug last reported, by host, and a nudge for plugLoop to
	// poll now rather than at the next tick.
	plugs    map[string]plugView
	plugWake chan struct{}
	// haveGlobals is set once Stream Deck has sent the plugin-wide settings,
	// which carry the TP-Link login.
	haveGlobals bool

	// The same for Dreame vacuums, by device id.
	vacs    map[string]vacView
	vacWake chan struct{}
	// What the user has called the vacuum's rooms, by the map's room number.
	rooms map[int]string

	// light is the pad the Light Brightness and Light Color dials are on, 0
	// until one has been pushed. The two share it, so pushing either moves
	// both to the next light and they always adjust the same one.
	light int

	// The info bar is tied to the account's one vacuum, which it finds itself:
	// barDID is that vacuum, and barErr why it could not be found.
	barDID     string
	barErr     error
	barRetryAt time.Time
}

func (p *plugin) onEvent(ev sd.Event) {
	switch ev.Event {
	case "willAppear":
		p.trackContext(ev)
		p.refreshOne(ev.Context)
	case "willDisappear":
		p.mu.Lock()
		delete(p.contexts, ev.Context)
		p.mu.Unlock()
	case "didReceiveSettings":
		p.trackContext(ev)
		p.refreshOne(ev.Context)
	case "titleParametersDidChange":
		p.onTitleChanged(ev)
	case "didReceiveGlobalSettings":
		p.onGlobalSettings(ev)
	case "propertyInspectorDidAppear", "sendToPlugin":
		// The inspector cannot reach Lightwave itself, so hand it the current
		// pads or palettes as soon as it opens (and again if it asks).
		p.sendInspector(ev)
	case "keyUp":
		p.trackContext(ev)
		p.press(ev)
	case "dialRotate":
		p.trackContext(ev)
		p.rotate(ev)
	case "dialDown":
		p.trackContext(ev)
		p.press(ev)
	case "touchTap":
		p.trackContext(ev)
		p.touch(ev)
	}
}

// touch handles a finger on the strip above a dial. Mostly it is the same as
// pushing the dial, with two exceptions.
//
// Light Color's push is taken by moving between lights, so its strip is how it
// switches the light between room, colour and white.
//
// Light Sweep, Palette and Color Mode change the whole room: every light off
// or on, or a new colour mode, which also takes back each light's own colour.
// The strip sits right above the dials and is easy to brush, so for those a
// quick tap does nothing and only a held touch counts.
func (p *plugin) touch(ev sd.Event) {
	switch ev.Action {
	case actLightColor:
		p.tapLightColor(ev)
		return
	case actSweep, actPalette, actMode:
		if !ev.Payload.Hold {
			return
		}
	}
	p.press(ev)
}

// padOption is one entry in the Property Inspector's light dropdown.
type padOption struct {
	Pad   int    `json:"pad"`
	Name  string `json:"name"`
	Bound bool   `json:"bound"`
}

// sendInspector hands the Property Inspector what its dropdown needs from
// Lightwave: the bound lights for a pad key, the palette list for a palette key.
func (p *plugin) sendInspector(ev sd.Event) {
	// An inspector that has just saved a login sends it along, so the plugin
	// does not depend on Stream Deck announcing the change.
	if ev.Event == "sendToPlugin" && len(ev.Payload.Globals) > 0 {
		p.applyGlobals(ev.Payload.Globals)
	}
	if ev.Action == actTapo {
		// Plugs come from the network, not from Lightwave, and finding them
		// takes seconds, so only when the inspector asks.
		if ev.Event == "sendToPlugin" && ev.Payload.Want == "discover" {
			go p.sendPlugs(ev)
		}
		return
	}
	if ev.Action == actVacuum {
		if ev.Event == "sendToPlugin" && ev.Payload.Want == "vacuums" {
			go p.sendVacuums(ev)
		}
		return
	}
	if ev.Action != actPad && ev.Action != actPalette {
		return
	}
	p.mu.Lock()
	st, have := p.state, p.haveState
	p.mu.Unlock()
	if !have {
		if fresh, err := p.client.Command("STATE"); err == nil {
			p.applyState(fresh)
			st, have = fresh, true
		}
	}
	if ev.Action == actPalette {
		// Without Lightwave the inspector keeps its built-in list.
		if have && len(st.Palettes) > 0 {
			p.sd.SendToPropertyInspector(ev.Context, ev.Action, map[string]any{"palettes": st.Palettes})
		}
		return
	}
	p.sendPads(ev, st, have)
}

// sendPads hands the Property Inspector the nine pads with whatever Lightwave
// currently has bound to them, so the dropdown can offer real device names
// instead of "Pad 8". Falls back to the bare pad numbers when the daemon is not
// reachable — an inspector that lists nothing would be worse than one that
// lists numbers.
func (p *plugin) sendPads(ev sd.Event, st lw.State, have bool) {
	opts := make([]padOption, 0, 9)
	for n := 1; n <= 9; n++ {
		o := padOption{Pad: n, Name: "Pad " + strconv.Itoa(n)}
		if have {
			if pad := st.Pad(n); pad != nil && pad.Bound && strings.TrimSpace(pad.Name) != "" {
				o.Name, o.Bound = pad.Name, true
			}
		}
		opts = append(opts, o)
	}
	p.sd.SendToPropertyInspector(ev.Context, ev.Action, map[string]any{"pads": opts})
}

// onTitleChanged records whether the title on a pad key is the plugin's own
// seeded light name or something the user typed. Stream Deck sends this both
// when the plugin sets a title and when a person edits one, so the comparison
// against the light name is what distinguishes the two.
func (p *plugin) onTitleChanged(ev sd.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	inst := p.contexts[ev.Context]
	if inst == nil || inst.action != actPad || !inst.titled {
		return
	}
	inst.custom = inst.titleIsUsers(ev.Payload.Title)
}

// titleIsUsers reports whether a title Stream Deck reports on a pad key is one
// a person typed: anything other than a string the plugin wrote. The title
// before the current one counts as the plugin's too, since word of it can
// arrive after the next has been written.
func (inst *instance) titleIsUsers(title string) bool {
	return title != inst.title && title != inst.prevTitle
}

// padTitle is the title the plugin gives a pad key: the light's name, or that
// the pad has no light.
func padTitle(pad *lw.Pad, n int) string {
	if pad == nil || !pad.Bound {
		return "pad " + strconv.Itoa(n) + "\nunbound"
	}
	label := wrapTitle(pad.Name)
	if pad.Link == "" {
		// Appended after wrapping: wrapTitle re-flows on whitespace and
		// would otherwise swallow this deliberate line break.
		label += "\n(no link)"
	}
	return label
}

// takeTitle records want as the pad key's title and reports whether it has to
// be written: the user has typed none of their own, and it is not the one
// already there. Caller holds p.mu.
func (inst *instance) takeTitle(want string) bool {
	if inst.custom || (inst.titled && inst.title == want) {
		return false
	}
	inst.prevTitle, inst.title, inst.titled = inst.title, want, true
	return true
}

func (p *plugin) trackContext(ev sd.Event) {
	var s settings
	if len(ev.Payload.Settings) > 0 {
		_ = json.Unmarshal(ev.Payload.Settings, &s)
	}
	// A fresh pad key has no saved pad, but its inspector already shows Pad 7
	// selected, so treat unset as 7 rather than leaving the key blank.
	if ev.Action == actPad && s.Pad == 0 {
		s.Pad = 7
	}
	p.mu.Lock()
	inst := p.contexts[ev.Context]
	if inst == nil {
		inst = &instance{context: ev.Context, knob: s.Knob}
		p.contexts[ev.Context] = inst
	}
	// Keep the title bookkeeping: only action and settings come from the event.
	inst.action, inst.settings = ev.Action, s
	if isLightDial(ev.Action) && p.light == 0 && s.Light != 0 {
		// The light dials were on this pad when Stream Deck last ran.
		p.light = s.Light
	}
	// Only appearance and settings events name the controller; key and dial
	// events that omit it must not wipe it.
	if ev.Payload.Controller != "" {
		inst.controller = ev.Payload.Controller
	}
	p.mu.Unlock()
}

// press handles a key release, a dial push, and a tap on the touch strip.
func (p *plugin) press(ev sd.Event) {
	p.mu.Lock()
	inst := p.contexts[ev.Context]
	st, have := p.state, p.haveState
	p.mu.Unlock()
	if inst == nil {
		return
	}
	if inst.action == actTapo {
		// A plug does not need Lightwave, and may take a moment to answer, so
		// it stays off the event loop that every key shares.
		go p.togglePlug(ev.Context, inst.settings.Host)
		return
	}
	if inst.action == actVacuum {
		go p.pressVacuum(ev.Context, inst.settings)
		return
	}
	warm := have && st.WarmMode
	// Leaving Warmness mode returns to whichever pattern was last in use.
	backToColors := "MODE " + lw.ModeSolid
	if st.Gradient {
		backToColors = "MODE " + lw.ModePalette
	}

	var cmds []string
	switch inst.action {
	case actPad:
		if inst.settings.Pad < 1 || inst.settings.Pad > 9 {
			p.sd.ShowAlert(ev.Context)
			log.Printf("pad action on %s has no pad configured", ev.Context)
			return
		}
		cmds = []string{"TOGGLE_SLOT " + strconv.Itoa(inst.settings.Pad)}
	case actAllOff:
		cmds = []string{"ALL_TOGGLE"}
	case actDance:
		// The fade does not run on a white, so starting it from Warmness mode
		// goes back to the palette first rather than doing nothing.
		if warm {
			cmds = append(cmds, backToColors)
		}
		cmds = append(cmds, "DANCE")
	case actGradient:
		if warm {
			// The key reads "Use Colors" here: pattern means nothing on a white.
			cmds = []string{backToColors}
		} else {
			cmds = []string{"GRADIENT"}
		}
	case actMode:
		cmds = []string{"MODE next"}
	case actMonitor:
		// Pushing moves to the dial's next page. Nothing is sent to the lamp.
		p.mu.Lock()
		inst.knob = nextKnob(inst.knob)
		saved := settings{Knob: inst.knob}
		p.mu.Unlock()
		p.sd.SetSettings(ev.Context, saved)
		p.refreshOne(ev.Context)
		return
	case actLightLevel, actLightColor:
		// Pushing either light dial moves both to the next light. Nothing is
		// sent to any lamp.
		p.nextLightDial(st, have)
		return
	case actPalette:
		if inst.controller == encoder {
			// The dial turns through palettes or temperatures; pushing it is
			// how one dial reaches all three modes.
			cmds = []string{"MODE next"}
			break
		}
		// "set:<name>" jumps straight to one palette; anything else keeps the
		// original prev/next cycling, so profiles saved before direct select
		// existed still work.
		if name, ok := strings.CutPrefix(inst.settings.Direction, "set:"); ok && name != "" {
			cmds = []string{"PALETTE SET " + name}
			if warm {
				// Picking a palette means wanting to see it. Set it first so
				// leaving Warmness mode paints the room once, in that palette.
				cmds = append(cmds, backToColors)
			}
		} else if inst.settings.Direction == "prev" {
			// In Warmness mode Lightwave reads these as cooler/warmer.
			cmds = []string{"PALETTE -1"}
		} else {
			cmds = []string{"PALETTE +1"}
		}
	case actSweep:
		// Pushing the knob is the shortcut past the slow walk: everything off,
		// or everything back on. It ends a walk still under way, which would
		// otherwise undo it, and the next turn re-anchors from there.
		p.mu.Lock()
		p.sweepTarget, p.sweepAt = sweepStopped, time.Time{}
		p.mu.Unlock()
		cmds = []string{"ALL_TOGGLE"}
	case actStatus:
		// The status key is the "is anything on?" key, so pressing it answers
		// that: turn the room off, or bring back exactly the lights that were
		// on last time. Palette cycling lives on its own keys, which show
		// where they land — doing it from here was a hidden side effect.
		cmds = []string{"RECALL_TOGGLE"}
	case actBrightness:
		if inst.controller != encoder {
			// A key is only a readout: brightness belongs to the slider.
			return
		}
		// Tapping or pushing the dial moves it through each light that is on,
		// then back to all of them. Nothing is sent to any lamp.
		if !have {
			fresh, err := p.client.Command("STATE")
			if err != nil {
				log.Printf("brightness dial: %v", err)
				p.sd.ShowAlert(ev.Context)
				return
			}
			p.applyState(fresh)
			st = fresh
		}
		p.mu.Lock()
		inst.pick = nextBrightnessPick(st, inst.pick)
		p.mu.Unlock()
		p.holdPick(ev.Context)
		p.refreshOne(ev.Context)
		return
	default:
		return
	}
	p.run(ev.Context, cmds...)
}

// holdPick keeps the main brightness dial on its one light for another
// pickIdle, counted from now, after which it goes back to every light. Called
// on each tap and turn, so the dial only lets go once it has been left alone.
func (p *plugin) holdPick(context string) {
	p.mu.Lock()
	inst := p.contexts[context]
	if inst == nil {
		p.mu.Unlock()
		return
	}
	inst.pickGen++
	gen, picked := inst.pickGen, inst.pick != 0
	p.mu.Unlock()
	if picked {
		time.AfterFunc(pickIdle, func() { p.releasePick(context, gen) })
	}
}

// releasePick puts the main brightness dial back on every light, unless it has
// been tapped or turned since gen.
func (p *plugin) releasePick(context string, gen int) {
	p.mu.Lock()
	inst := p.contexts[context]
	if inst == nil || inst.pickGen != gen || inst.pick == 0 {
		p.mu.Unlock()
		return
	}
	inst.pick = 0
	p.mu.Unlock()
	p.refreshOne(context)
}

// run sends commands in order, stopping at the first failure, and repaints
// from the last reply.
func (p *plugin) run(context string, cmds ...string) {
	for _, cmd := range cmds {
		st, err := p.client.Command(cmd)
		if err != nil {
			log.Printf("command %q: %v", cmd, err)
			p.sd.ShowAlert(context)
			// Stream Deck flips a two-state key when it is pressed, whether or
			// not anything happened. Show what is still true.
			p.mu.Lock()
			inst := p.contexts[context]
			last, have := p.state, p.haveState
			p.mu.Unlock()
			if inst != nil && have {
				p.render(inst, last)
			}
			return
		}
		p.applyState(st)
	}
}

// rotate handles a Stream Deck + dial.
func (p *plugin) rotate(ev sd.Event) {
	p.mu.Lock()
	inst := p.contexts[ev.Context]
	p.mu.Unlock()
	if inst != nil && inst.action == actSweep {
		p.rotateSweep(ev)
		return
	}
	if inst != nil && inst.action == actPalette {
		p.rotatePalette(ev)
		return
	}
	if inst != nil && inst.action == actLightLevel {
		p.rotateLightLevel(ev)
		return
	}
	if inst != nil && inst.action == actLightColor {
		p.rotateLightColor(ev)
		return
	}
	if inst != nil && inst.action == actMode {
		p.rotateMode(ev)
		return
	}
	if inst != nil && inst.action == actMonitor {
		p.rotateMonitor(ev, inst)
		return
	}
	if inst != nil && inst.action == actBrightness {
		p.mu.Lock()
		st, pick := p.state, inst.pick
		p.mu.Unlock()
		if pad := brightnessPick(st, pick); pad != nil {
			// On one light, the dial is that light's brightness.
			p.holdPick(ev.Context)
			if cmd, _ := lightLevelCmd(st, pad, ev.Payload.Ticks); cmd != "" {
				p.run(ev.Context, cmd)
			}
			return
		}
	}
	p.rotateBrightness(ev)
}

// rotateMonitor turns the monitor bar's temperature, brightness or scene,
// whichever page the dial is on.
func (p *plugin) rotateMonitor(ev sd.Event, inst *instance) {
	p.mu.Lock()
	st, have, knob := p.state, p.haveState, inst.knob
	p.mu.Unlock()
	if !have {
		fresh, err := p.client.Command("STATE")
		if err != nil {
			log.Printf("monitor dial: %v", err)
			p.sd.ShowAlert(ev.Context)
			return
		}
		p.applyState(fresh)
		st = fresh
	}
	cmd, ok := monitorCmd(st, knob, ev.Payload.Ticks)
	if !ok {
		p.sd.ShowAlert(ev.Context)
		return
	}
	if cmd != "" {
		p.run(ev.Context, cmd)
	}
}

// monitorCmd is the command one turn of a monitor bar dial sends. ok is false
// when no bound lamp has a front light; an empty cmd means nothing to do.
//
// Clockwise is warmer, as on the palette dial, brighter, or the next scene.
// Brightness is the whole bar's level, as on the Light Brightness dial, so it
// moves alone and can sit above or below the rest of the room. Front level is
// the front light alone, the same value as the app's front level slider.
// Temperature is the front light's own, in Warmness mode too, so the room's
// warmness stays put. Scenes play on the back light; Lightwave holds the list
// and wraps it, with the room's own colours between the last scene and the
// first.
func monitorCmd(st lw.State, knob string, ticks int) (cmd string, ok bool) {
	pad := st.FrontPad()
	if pad == nil {
		return "", false
	}
	if ticks == 0 {
		return "", true
	}
	switch {
	case knob == knobScene:
		return "BAR_SCENE " + strconv.Itoa(sceneSteps(ticks)), true
	case knob == knobBrightness:
		return lightLevelCmd(st, pad, ticks)
	case knob == knobFrontLevel:
		return "FRONT_LEVEL " + strconv.Itoa(clampInt(frontLevel(st)+ticks*lightLevelStep, 1, 100)), true
	}
	return "FRONT_WARMTH " + strconv.Itoa(st.FrontWarmth-ticks*100), true
}

// sceneSteps is how many scenes one dial event moves. Turned slowly a dial
// reports one or two detents at a time and moves that many scenes, so each
// click is one scene. Spun fast it reports three or more at once, and those
// count for more: a bar has around ninety scenes, which is a long walk at one
// per click.
func sceneSteps(ticks int) int {
	n := ticks
	if n < 0 {
		n = -n
	}
	if n >= 3 {
		n = min(20, n*(n-1))
	}
	if ticks < 0 {
		return -n
	}
	return n
}

// frontLevel is how bright the front light is, 1-100. A Lightwave too old to
// say is taken as full, which is where the light starts.
func frontLevel(st lw.State) int {
	if st.FrontLevel < 1 {
		return 100
	}
	return min(100, st.FrontLevel)
}

// rotatePalette turns through palettes, or through temperatures in Warmness
// mode, one step per detent. Clockwise is the next palette, or warmer.
func (p *plugin) rotatePalette(ev sd.Event) {
	ticks := ev.Payload.Ticks
	if ticks == 0 {
		return
	}
	p.mu.Lock()
	st, have := p.state, p.haveState
	p.mu.Unlock()
	var cmd string
	switch {
	case have && st.WarmMode:
		cmd = "WARMNESS " + strconv.Itoa(st.Warmness-ticks*100)
	case have && st.PaletteIndex() >= 0:
		// Jump by the whole turn at once: a fast spin arrives as one event
		// with several ticks, and PALETTE +1 would only move one.
		n := len(st.Palettes)
		i := ((st.PaletteIndex()+ticks)%n + n) % n
		cmd = "PALETTE SET " + strconv.Itoa(i)
	case ticks < 0:
		cmd = "PALETTE -1"
	default:
		cmd = "PALETTE +1"
	}
	p.run(ev.Context, cmd)
}

// rotateMode steps through Warmness, Palette and Solid.
func (p *plugin) rotateMode(ev sd.Event) {
	ticks := ev.Payload.Ticks
	if ticks == 0 {
		return
	}
	p.mu.Lock()
	st, have := p.state, p.haveState
	p.mu.Unlock()
	switch {
	case have:
		p.run(ev.Context, "MODE "+st.StepMode(ticks))
	case ticks < 0:
		p.run(ev.Context, "MODE prev")
	default:
		p.run(ev.Context, "MODE next")
	}
}

// rotateBrightness brightens or dims every light by the same amount from its
// own level, so lights set apart from the room keep their distance from it.
func (p *plugin) rotateBrightness(ev sd.Event) {
	ticks := ev.Payload.Ticks
	if ticks == 0 {
		return
	}
	delta := ticks * 2 // a gentle ramp; a full turn is a large sweep
	sign := "+"
	if delta < 0 {
		sign = "-"
		delta = -delta
	}
	st, err := p.client.Command("BRIGHTNESS " + sign + strconv.Itoa(delta))
	if err != nil {
		log.Printf("dial brightness: %v", err)
		p.sd.ShowAlert(ev.Context)
		return
	}
	p.applyState(st)
}

// rotateSweep moves the light-count target the knob is aiming for. It does not
// switch anything itself: turning the knob is instant, but the lights are not,
// so the work is handed to sweepLoop and paced there.
func (p *plugin) rotateSweep(ev sd.Event) {
	ticks := ev.Payload.Ticks
	if ticks == 0 {
		return
	}
	p.mu.Lock()
	st, have := p.state, p.haveState
	p.mu.Unlock()
	if !have {
		fresh, err := p.client.Command("STATE")
		if err != nil {
			log.Printf("sweep: %v", err)
			p.sd.ShowAlert(ev.Context)
			return
		}
		p.applyState(fresh)
		st = fresh
	}
	on, total := st.CountOn()
	if total == 0 {
		// Nothing bound: there is no room to walk through.
		p.sd.ShowAlert(ev.Context)
		return
	}

	p.mu.Lock()
	// A walk still under way keeps its target however long it takes: anchoring
	// again part-way would count from a room only half changed.
	if p.sweepTarget == sweepStopped || (!p.sweeping && time.Since(p.sweepAt) > sweepIdle) {
		p.sweepTarget = on
	}
	p.sweepTarget = clampInt(p.sweepTarget+ticks, 0, total)
	p.sweepAt = time.Now()
	p.mu.Unlock()

	select {
	case p.sweepWake <- struct{}{}:
	default: // already running or already asked to run
	}
}

// sweepLoop walks the lit lights towards the knob's target, one light and one
// step delay at a time. It re-reads the state on every step, so a target the
// knob moves mid-walk — or a pad switched somewhere else — is picked up on the
// next light rather than fought over.
func (p *plugin) sweepLoop() {
	for range p.sweepWake {
		p.mu.Lock()
		p.sweeping = true
		p.mu.Unlock()
		for {
			p.mu.Lock()
			st, have, target := p.state, p.haveState, p.sweepTarget
			p.mu.Unlock()
			if !have || target == sweepStopped {
				break
			}
			pad, on, done := sweepStep(st, target)
			if done {
				break
			}
			cmd := "SLOT_OFF "
			if on {
				cmd = "SLOT_ON "
			}
			next, err := p.client.Command(cmd + strconv.Itoa(pad))
			if err != nil {
				log.Printf("sweep %s%d: %v", cmd, pad, err)
				break
			}
			p.applyState(next)
			time.Sleep(sweepStepDelay)
		}
		p.mu.Lock()
		p.sweeping = false
		p.mu.Unlock()
	}
}

// sweepStep names the one light to change to move the room towards target.
//
// The order is pad order: turning right lights the lowest dark pad, so the room
// fills 1, 2, 3, ...; turning left darkens the highest lit pad, so a left turn
// undoes a right turn light for light. Picking from the live state rather than
// replaying a remembered sequence is what lets the knob pick up wherever the
// lights happen to be.
func sweepStep(st lw.State, target int) (pad int, on, done bool) {
	lowestDark, highestLit, lit := 0, 0, 0
	for n := 1; n <= 9; n++ {
		p := st.Pad(n)
		if p == nil || !p.Bound {
			continue
		}
		if p.On {
			lit++
			highestLit = n
		} else if lowestDark == 0 {
			lowestDark = n
		}
	}
	switch {
	case lit < target && lowestDark != 0:
		return lowestDark, true, false
	case lit > target && highestLit != 0:
		return highestLit, false, false
	}
	return 0, false, true
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// onLightwaveState receives pushes from the daemon.
func (p *plugin) onLightwaveState(st lw.State) {
	p.applyState(st)
}

// onLightwaveGone is called when the connection to Lightwave drops or cannot
// be made. Every key and dial says so: left alone they would go on showing the
// last brightness and palette as if a turn would still do something.
func (p *plugin) onLightwaveGone() {
	p.mu.Lock()
	if p.gone {
		p.mu.Unlock()
		return
	}
	p.gone, p.haveState = true, false
	ctxs := make([]*instance, 0, len(p.contexts))
	for _, inst := range p.contexts {
		ctxs = append(ctxs, inst)
	}
	p.mu.Unlock()
	for _, inst := range ctxs {
		p.renderGone(inst)
	}
}

// renderGone paints one key or dial as "Lightwave is not running". Plugs and
// vacuums are not Lightwave's, so they are left as they are.
func (p *plugin) renderGone(inst *instance) {
	switch inst.action {
	case actTapo, actVacuum, actVacuumBar:
		return
	}
	p.mu.Lock()
	inst.offline = true
	dial := inst.controller == encoder
	p.mu.Unlock()
	if dial {
		fb := map[string]any{"title": "Lightwave", "value": "Not running"}
		if inst.action == actSweep {
			// The built-in layout has a gauge and no picture.
			fb["indicator"] = 0
		} else {
			fb["strip"] = ""
		}
		p.sd.SetFeedback(inst.context, fb)
		return
	}
	// A key goes back to its plain, unlit look under the words: a lit pad or
	// a drawn palette would say the opposite.
	switch inst.action {
	case actPad, actAllOff, actDance, actGradient:
		p.sd.SetState(inst.context, 0)
	default:
		p.sd.SetImage(inst.context, "")
	}
	p.sd.SetTitle(inst.context, "Lightwave\nnot running")
}

func (p *plugin) applyState(st lw.State) {
	p.mu.Lock()
	p.state = st
	p.haveState = true
	p.gone = false
	ctxs := make([]*instance, 0, len(p.contexts))
	for _, inst := range p.contexts {
		ctxs = append(ctxs, inst)
	}
	p.mu.Unlock()
	for _, inst := range ctxs {
		p.render(inst, st)
	}
}

func (p *plugin) refreshOne(context string) {
	p.mu.Lock()
	inst := p.contexts[context]
	st, have := p.state, p.haveState
	p.mu.Unlock()
	if inst == nil {
		return
	}
	if inst.action == actTapo {
		// Not Lightwave's to paint, and not "offline" when Lightwave is.
		p.releaseOffline(inst.settings.Host)
		p.renderPlug(inst)
		p.wakePlugs()
		return
	}
	if inst.action == actVacuum {
		p.clearVacBackoff(inst.settings.DID)
		p.renderVacuum(inst)
		p.wakeVacuums()
		return
	}
	if inst.action == actVacuumBar {
		p.renderBar(inst)
		p.wakeVacuums()
		return
	}
	if !have {
		// No push yet — ask directly so a key painted at startup is correct.
		if fresh, err := p.client.Command("STATE"); err == nil {
			p.applyState(fresh)
			return
		}
		p.renderGone(inst)
		return
	}
	p.render(inst, st)
}

// render paints one key from the current Lightwave state.
func (p *plugin) render(inst *instance, st lw.State) {
	p.mu.Lock()
	wasOffline := inst.offline
	inst.offline = false
	dial := inst.controller == encoder
	if wasOffline && !dial {
		// The empty title below takes a pad key's light name with it.
		inst.prevTitle, inst.title, inst.titled = inst.title, "", false
	}
	p.mu.Unlock()
	if wasOffline && !dial {
		// An empty title hands the key back to whatever the user typed.
		p.sd.SetTitle(inst.context, "")
	}
	switch inst.action {
	case actTapo, actVacuum, actVacuumBar:
		// Driven by their own loops, not by Lightwave's state.
	case actPad:
		pad := st.Pad(inst.settings.Pad)
		// The light's name is only a starting point: a title typed in Stream
		// Deck is left alone, and the dark key state carries "unbound".
		want := padTitle(pad, inst.settings.Pad)
		p.mu.Lock()
		write := inst.takeTitle(want)
		p.mu.Unlock()
		if write {
			p.sd.SetTitle(inst.context, want)
		}
		if pad == nil || !pad.Bound {
			p.sd.SetState(inst.context, 0)
			return
		}
		if pad.On {
			p.sd.SetState(inst.context, 1)
		} else {
			p.sd.SetState(inst.context, 0)
		}
	case actBrightness:
		if dial {
			// The dial keeps its manifest icon and draws its touch strip like
			// Light Brightness does, for every light at once.
			p.sd.SetImage(inst.context, "")
			p.renderBrightnessDial(inst, st)
			break
		}
		// A read-only gauge: the slider owns the value, this reports it.
		if img, err := render.Level(st.Brightness, st.AnyOn()); err == nil {
			p.sd.SetImage(inst.context, img)
		} else {
			log.Printf("level render: %v", err)
		}
	case actSweep:
		// The dial reports how far through the room the knob has walked, as a
		// count and as the same arc gauge the brightness dial uses.
		on, total := st.CountOn()
		pct := 0
		if total > 0 {
			pct = on * 100 / total
		}
		if img, err := render.Level(pct, on > 0); err == nil {
			p.sd.SetImage(inst.context, img)
		} else {
			log.Printf("sweep render: %v", err)
		}
		p.sd.SetFeedback(inst.context, map[string]any{
			"title":     "Lights",
			"value":     strconv.Itoa(on) + " of " + strconv.Itoa(total) + " on",
			"indicator": pct,
		})
	case actPalette:
		if dial {
			p.renderPaletteDial(inst, st)
			break
		}
		p.renderPaletteKey(inst, st)
	case actMode:
		p.renderMode(inst, st, dial)
	case actMonitor:
		p.renderMonitor(inst, st)
	case actLightLevel:
		p.renderLightLevel(inst, st)
	case actLightColor:
		p.renderLightColor(inst, st)
	case actDance:
		// Title names the action, not the state: the key says what it will do.
		if st.Dancing {
			p.sd.SetState(inst.context, 1)
			p.sd.SetTitle(inst.context, "Stop\nFade")
		} else {
			p.sd.SetState(inst.context, 0)
			p.sd.SetTitle(inst.context, "Start\nFade")
		}
	case actGradient:
		if st.WarmMode {
			// Pattern only applies to colours; from a white the key goes back.
			p.sd.SetState(inst.context, 0)
			p.sd.SetTitle(inst.context, "Use\nColors")
		} else if st.Gradient {
			p.sd.SetState(inst.context, 1)
			p.sd.SetTitle(inst.context, "Use\nSolid")
		} else {
			p.sd.SetState(inst.context, 0)
			p.sd.SetTitle(inst.context, "Use\nGradient")
		}
	case actStatus:
		p.renderStatus(inst, st)
	case actAllOff:
		// Two states so the key shows whether anything is currently lit.
		if st.AnyOn() {
			p.sd.SetState(inst.context, 1)
		} else {
			p.sd.SetState(inst.context, 0)
		}
	}
}

// renderPaletteDial fills the palette dial's touch strip with what it is
// turning: the current palette and its colours, or the current temperature.
func (p *plugin) renderPaletteDial(inst *instance, st lw.State) {
	fb := map[string]any{"title": lw.ModeLabel(st.ColorMode())}
	var strip string
	var err error
	switch st.ColorMode() {
	case lw.ModeWarmness:
		fb["value"] = kelvinText(st.Warmness)
		strip, err = render.WarmStrip(st.Warmness)
	case lw.ModeSolid:
		fb["value"] = st.Palette
		if c, ok := st.LeadSwatch(); ok {
			strip, err = render.SolidStrip(swatches([]lw.Color{c})[0])
		}
	default:
		fb["value"] = st.Palette
		strip, err = render.SwatchStrip(swatches(st.Swatches))
	}
	if err != nil {
		log.Printf("palette strip render: %v", err)
	} else if strip != "" {
		fb["strip"] = strip
	}
	p.sd.SetFeedback(inst.context, fb)
}

// renderMonitor fills the monitor bar dial's touch strip with whichever of its
// pages is live, so a glance says what a turn will change.
func (p *plugin) renderMonitor(inst *instance, st lw.State) {
	p.mu.Lock()
	knob := inst.knob
	p.mu.Unlock()
	pad := st.FrontPad()
	if pad == nil {
		p.sd.SetFeedback(inst.context, map[string]any{"title": "Monitor Bar", "value": "No light bar", "strip": ""})
		return
	}
	// The title names what a turn changes: the whole bar, or its front light
	// alone. With the bar off it says so first, and still names the page.
	title := func(lit, page string) string {
		if pad.On {
			return lit
		}
		return "Bar off · " + page
	}
	fb := map[string]any{}
	var strip string
	var err error
	layout := layoutDial
	switch knob {
	case knobScene:
		fb["title"] = title("Monitor Bar · Scene", "Scene")
		switch {
		case st.BarScene != "":
			fb["value"] = st.BarScene
			icon := p.sceneIcon(st.BarSceneIcon)
			if icon != nil {
				layout = layoutScene
			}
			strip, err = render.SceneStrip(icon, st.BarSceneIndex, st.BarSceneCount)
		case st.BarSceneCount == 0:
			// An older Lightwave, or the scene list has not loaded yet.
			fb["value"] = "No scenes"
			strip, err = render.PositionStrip(0, 0)
		default:
			fb["value"] = "Room colors"
			strip, err = render.SwatchStrip(swatches(st.Swatches))
		}
	case knobBrightness:
		level := lightLevel(st, pad)
		fb["title"] = title("Monitor Bar · Brightness", "Brightness")
		fb["value"] = strconv.Itoa(level) + "%"
		strip, err = render.LevelStrip(level, pad.On)
	case knobFrontLevel:
		level := frontLevel(st)
		fb["title"] = title("Front light · Level", "Front level")
		fb["value"] = strconv.Itoa(level) + "%"
		strip, err = render.FrontLevelStrip(level, st.FrontWarmth, pad.On)
	default:
		k := clampInt(st.FrontWarmth, render.MinFrontKelvin, render.MaxFrontKelvin)
		fb["title"] = title("Front light · Warmness", "Front warmness")
		fb["value"] = kelvinText(k)
		strip, err = render.FrontStrip(k)
	}
	if err != nil {
		log.Printf("monitor strip render: %v", err)
	} else {
		fb["strip"] = strip
	}
	p.mu.Lock()
	swap := inst.layout != layout
	inst.layout = layout
	p.mu.Unlock()
	if swap {
		p.sd.SetFeedbackLayout(inst.context, layout)
	}
	p.sd.SetFeedback(inst.context, fb)
}

// Touch-strip layouts for the monitor bar dial. The scene layout narrows the
// name so it stops short of the scene's picture.
const (
	layoutDial  = "layouts/dial.json"
	layoutScene = "layouts/scene.json"
)

// sceneIcon returns the scene picture at path, read once and then kept. nil
// when there is none yet or it will not decode.
func (p *plugin) sceneIcon(path string) image.Image {
	if path == "" {
		return nil
	}
	p.mu.Lock()
	icon, ok := p.icons[path]
	p.mu.Unlock()
	if ok {
		return icon
	}
	icon, err := render.LoadIcon(path)
	if err != nil {
		// Remembered as nil, so a bad file is not re-read on every redraw.
		log.Printf("scene icon %s: %v", path, err)
		icon = nil
	}
	p.mu.Lock()
	if p.icons == nil {
		p.icons = map[string]image.Image{}
	}
	p.icons[path] = icon
	p.mu.Unlock()
	return icon
}

// renderPaletteKey draws a palette key: where a press lands, or in Warmness
// mode the temperature it will set.
func (p *plugin) renderPaletteKey(inst *instance, st lw.State) {
	var img string
	var err error
	name, fixed := strings.CutPrefix(inst.settings.Direction, "set:")
	fixed = fixed && name != ""
	switch {
	case fixed:
		// A fixed jump target shows that palette itself, in any mode: pressing
		// it from Warmness mode goes straight to it.
		sw, known := st.PaletteSwatches[name]
		if !known {
			// Older Lightwave that does not send the full catalog: fall back
			// to the name rather than painting an empty key.
			p.sd.SetTitle(inst.context, wrapTitle(name))
			return
		}
		img, err = render.PaletteKey(name, swatches(sw))
	case st.WarmMode:
		// Next is warmer, previous cooler, matching Lightwave's own keys.
		warmer := inst.settings.Direction != "prev"
		k := st.Warmness + 100
		if warmer {
			k = st.Warmness - 100
		}
		img, err = render.WarmKey(clampInt(k, render.MinKelvin, render.MaxKelvin), warmer)
	default:
		// Show where a press lands, not the palette already showing.
		nav := render.Nav{Forward: inst.settings.Direction != "prev"}
		if nav.Forward {
			nav.Name, nav.Swatches = st.NextPalette, swatches(st.NextSwatches)
		} else {
			nav.Name, nav.Swatches = st.PrevPalette, swatches(st.PrevSwatches)
		}
		if nav.Name == "" {
			// Older Lightwave that does not send neighbours: fall back to the
			// current name rather than painting an empty key.
			p.sd.SetTitle(inst.context, wrapTitle(st.Palette))
			return
		}
		img, err = render.NavKey(nav)
	}
	if err != nil {
		log.Printf("palette render: %v", err)
		return
	}
	p.sd.SetImage(inst.context, img)
	// The image carries the text; clear any fallback title left from before.
	p.sd.SetTitle(inst.context, "")
}

// renderMode draws the mode switch on a key or a dial.
func (p *plugin) renderMode(inst *instance, st lw.State, dial bool) {
	mode := st.ColorMode()
	sw := swatches(st.Swatches)
	if dial {
		fb := map[string]any{"title": "Color Mode", "value": lw.ModeLabel(mode)}
		if strip, err := render.ModeStrip(mode, sw, st.Warmness); err == nil {
			fb["strip"] = strip
		} else {
			log.Printf("mode strip render: %v", err)
		}
		p.sd.SetFeedback(inst.context, fb)
		return
	}
	img, err := render.ModeKey(mode, st.StepMode(1), sw, st.Warmness)
	if err != nil {
		log.Printf("mode render: %v", err)
		return
	}
	p.sd.SetImage(inst.context, img)
}

// wrapTitle keeps long lamp names readable on a 72px key.
func wrapTitle(s string) string {
	if len(s) <= 9 {
		return s
	}
	words := strings.Fields(s)
	if len(words) < 2 {
		return s
	}
	var lines []string
	cur := ""
	for _, w := range words {
		switch {
		case cur == "":
			cur = w
		case len(cur)+1+len(w) <= 9:
			cur += " " + w
		default:
			lines = append(lines, cur)
			cur = w
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	if len(lines) > 3 {
		lines = lines[:3]
	}
	return strings.Join(lines, "\n")
}

// renderStatus draws the live indicator key: palette name and colours, fade
// state, and how many lights are lit.
func (p *plugin) renderStatus(inst *instance, st lw.State) {
	on, total := st.CountOn()
	name, sw, grad := st.Palette, swatches(st.Swatches), st.Gradient
	if st.WarmMode {
		// A white has no palette: show the temperature and its colour.
		name, sw, grad = strconv.Itoa(st.Warmness)+"K", []render.Swatch{render.KelvinRGB(st.Warmness)}, false
	}
	p.mu.Lock()
	phase := p.phase
	p.mu.Unlock()
	img, err := render.Indicator(render.Status{
		Palette:    name,
		Swatches:   sw,
		Dancing:    st.Dancing,
		Gradient:   grad,
		Brightness: st.Brightness,
		OnNames:    st.OnNames(),
		LightsOn:   on,
		Total:      total,
		Phase:      phase,
	})
	if err != nil {
		log.Printf("indicator render: %v", err)
		return
	}
	p.sd.SetImage(inst.context, img)
}

// animate advances the indicator's wave. It only redraws while a status key is
// actually on screen, and runs slowly when the fade animation is off, so an
// idle deck is not repainted for no reason.
func (p *plugin) animate() {
	// The wave crosses the key in about 18s either way; idle it takes fewer,
	// larger steps, since each frame is a PNG encoded here and decoded again by
	// Stream Deck.
	const (
		danceStep = 220 * time.Millisecond
		idleStep  = time.Second
	)
	step := idleStep
	t := time.NewTicker(step)
	defer t.Stop()
	for range t.C {
		p.mu.Lock()
		var keys []*instance
		for _, inst := range p.contexts {
			if inst.action == actStatus {
				keys = append(keys, inst)
			}
		}
		if len(keys) == 0 {
			p.mu.Unlock()
			continue
		}
		st, have := p.state, p.haveState
		// A drifting wave when idle, faster while the colour fade runs, so the
		// key's motion mirrors what the lights are doing.
		want, inc := idleStep, 0.055
		if st.Dancing {
			want, inc = danceStep, 0.05
		}
		if want != step {
			step = want
			t.Reset(step)
		}
		p.phase += inc
		if p.phase > 1 {
			p.phase -= 1
		}
		p.mu.Unlock()
		if !have {
			continue
		}
		for _, inst := range keys {
			p.renderStatus(inst, st)
		}
	}
}

// swatches converts wire colours into the renderer's form.
func swatches(cs []lw.Color) []render.Swatch {
	out := make([]render.Swatch, 0, len(cs))
	for _, c := range cs {
		out = append(out, render.Swatch{R: c.R, G: c.G, B: c.B})
	}
	return out
}
