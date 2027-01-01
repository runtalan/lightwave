package main

import (
	"context"
	"fmt"
	"io/fs"
	"log"
	"math"
	"os"
	stdruntime "runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"lightwave/internal/color"
	"lightwave/internal/config"
	"lightwave/internal/govee"
	"lightwave/internal/ipc"
	midilstn "lightwave/internal/midi"
	"lightwave/internal/web"

	"github.com/wailsapp/wails/v2/pkg/runtime"
)

// Window geometry. The HUD is a compact deck; Config is much larger because
// the Lights tab puts the pad grid and the device list side by side.
const (
	HUDW = 520
	HUDH = 620
	// Config is deliberately much wider than the HUD: the Lights tab lays pads
	// out as a numpad grid beside the device list, and at 680 the two were
	// stacked into a single cramped column.
	ConfigW    = 1080
	ConfigH    = 900
	WindowMinW = 420
	WindowMinH = 480
)

// Govee LAN control is UDP with no flow control, and the devices are small
// embedded controllers. A fast slider drag can generate events far quicker
// than a lamp can act on them, so brightness writes are both coalesced and
// rate limited: at most one write per pool every brightMinInterval.
const (
	brightCoalesce    = 16 * time.Millisecond
	brightMinInterval = 100 * time.Millisecond

	// Status polling is adaptive: responsive while the HUD is in use, then
	// backing off hard once it is hidden or idle. A fixed 1s poll would be
	// ~500k packets/day for three lamps to keep a window nobody is looking at
	// up to date.
	statusPollActive = time.Second
	statusPollIdle   = 30 * time.Second
	// statusPollActiveFor is how long after the last interaction the fast rate
	// persists.
	statusPollActiveFor = 30 * time.Second
	// brightSyncGuard keeps a poll reply from yanking the slider out from
	// under an adjustment the user is still making.
	brightSyncGuard = 1500 * time.Millisecond
	// commandSettle is how long a just-commanded slot ignores devStatus
	// replies. Govee lamps need a moment before they report a new power state.
	commandSettle = 3 * time.Second

	// danceStep is the interval between colour updates during the fade
	// animation. It is deliberately slower than the brightness rate limit:
	// each tick writes to every pooled lamp, and the effect should drift
	// rather than strobe. How long a full tour of the palette takes is the
	// user's to set — see config.Settings.FadeDuration.
	danceStep = 900 * time.Millisecond
	// danceProbeWait is how long each fade tick waits for devStatus replies
	// before writing, so a lamp turned off elsewhere is not relit.
	// Bluetooth replies queue behind the lamp's pending writes, hence the
	// margin over a LAN round trip.
	danceProbeWait = 250 * time.Millisecond
)

// sendPoolBrightness is a seam so tests can observe the LAN write rate.
var (
	sendMu       sync.RWMutex
	sendPoolFunc = govee.ApplyPoolBrightnessMap
)

// sendPoolBrightness dims each lamp to its own target percent (per-lamp
// trim applied by the caller), so one pad can run dimmer than the rest
// while all of them still move together off the same slider.
func sendPoolBrightness(targets map[string]int, turnOn bool) {
	sendMu.RLock()
	f := sendPoolFunc
	sendMu.RUnlock()
	f(targets, turnOn)
}

// sendTurn is a seam so tests can observe on/off commands.
var sendTurn = govee.SendTurn

type SlotView struct {
	Number   int    `json:"number"`
	DeviceID string `json:"deviceId"`
	Name     string `json:"name"`
	Model    string `json:"model"`
	IP       string `json:"ip"`
	Active   bool   `json:"active"`
	Online   bool   `json:"online"`
	// Trim is this pad's brightness trim, 1-100, or 0 when untrimmed (the
	// pad tracks the slider exactly). See config.SlotBinding.Trim.
	Trim int `json:"trim"`
	// Color, Palette and Kelvin are the lamp's own colour when it has been
	// set apart from the room: Color is "palette" or "warm", and empty while
	// it follows the room.
	Color   string `json:"color,omitempty"`
	Palette string `json:"palette,omitempty"`
	Kelvin  int    `json:"kelvin,omitempty"`
	// Tint is the colours the lamp draws from, as #rrggbb: its own palette or
	// white, otherwise the room's. The HUD lights a pad in these, so the pads
	// show which lamps follow the room and which do not.
	Tint []string `json:"tint,omitempty"`
}

// tintOf writes colours as the #rrggbb strings the HUD paints with.
func tintOf(cs []color.RGBK) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = fmt.Sprintf("#%02x%02x%02x", clamp8(c.R), clamp8(c.G), clamp8(c.B))
	}
	return out
}

func clamp8(v int) int { return max(0, min(255, v)) }

// slotTintLocked is the colours a bound lamp draws from: its own palette or
// white when it has one, otherwise room, the room's. Caller holds a.mu.
func slotTintLocked(s config.SlotBinding, room []string) []string {
	switch s.Color {
	case config.LampWarm:
		return tintOf([]color.RGBK{warmRGB(s.Kelvin)})
	case config.LampPalette:
		if i, ok := color.IndexOf(s.Palette); ok {
			return tintOf(color.Palettes[i].Colors)
		}
	}
	return room
}

type HUDState struct {
	Slots        []SlotView `json:"slots"`
	ActivePool   []int      `json:"activePool"`
	Brightness   int        `json:"brightness"`
	PaletteIndex int        `json:"paletteIndex"`
	PaletteName  string     `json:"paletteName"`
	PaletteNames []string   `json:"paletteNames"`
	WarmMode     bool       `json:"warmMode"`
	Warmness     int        `json:"warmness"`
	// FrontLight is true while a pooled lamp has a front light of its own,
	// which is when FrontWarmth and FrontLevel have something to drive.
	FrontLight    bool   `json:"frontLight"`
	FrontWarmth   int    `json:"frontWarmth"`
	FrontLevel    int    `json:"frontLevel"`
	MIDIConnected bool   `json:"midiConnected"`
	MIDIPort      string `json:"midiPort"`
	MIDIListening bool   `json:"midiListening"`
	DeviceCount   int    `json:"deviceCount"`
	NeedsSetup    bool   `json:"needsSetup"`
	SetupOpen     bool   `json:"setupOpen"`
	HasAPIKey     bool   `json:"hasApiKey"`
	DiscoverError string `json:"discoverError"`
	Discovering   bool   `json:"discovering"`
	FirstRun      bool   `json:"firstRun"`
	// Omitted from HUD snapshots (and always from phone state): only Config
	// renders the device list, so copying it on every status poll was wasted
	// JSON and a React re-render of data the HUD never reads.
	Catalog         []govee.Device `json:"catalog,omitempty"`
	Hidden          bool           `json:"hidden"`
	MappingPath     string         `json:"mappingPath"`
	ConfigOpen      bool           `json:"configOpen"`
	MapDirty        bool           `json:"mapDirty"`
	Dancing         bool           `json:"dancing"`
	Gradient        bool           `json:"gradient"`
	BleScanning     bool           `json:"bleScanning"`
	BluetoothDenied bool           `json:"bluetoothDenied"`
	BluetoothOff    bool           `json:"bluetoothOff"`
	Platform        string         `json:"platform"`
	Settings        SettingsView   `json:"settings"`
}

type SettingsView struct {
	MidiCC          int      `json:"midiCC"`
	MidiCCAlt       int      `json:"midiCCAlt"`
	MidiNotePlus    int      `json:"midiNotePlus"`
	MidiNoteMinus   int      `json:"midiNoteMinus"`
	MidiNoteRecall  int      `json:"midiNoteRecall"`
	MidiChanCC      int      `json:"midiChanCC"`
	MidiChanPalette int      `json:"midiChanPalette"`
	MidiChanRecall  int      `json:"midiChanRecall"`
	MidiCCMin       int      `json:"midiCCMin"`
	MidiCCMax       int      `json:"midiCCMax"`
	IdleHideSeconds int      `json:"idleHideSeconds"`
	FadeSeconds     int      `json:"fadeSeconds"`
	FadeDrift       int      `json:"fadeDrift"`
	HasEnvKey       bool     `json:"hasEnvKey"`
	HasConfigKey    bool     `json:"hasConfigKey"`
	HasAPIKey       bool     `json:"hasApiKey"`
	EnvPath         string   `json:"envPath"`
	ConfigPath      string   `json:"configPath"`
	MappingPath     string   `json:"mappingPath"`
	WebEnabled      bool     `json:"webEnabled"`
	LaunchAtLogin   bool     `json:"launchAtLogin"`
	WebAddr         string   `json:"webAddr"`
	WebRunning      bool     `json:"webRunning"`
	WebHasToken     bool     `json:"webHasToken"`
	WebURLs         []string `json:"webUrls,omitempty"`
}

type App struct {
	// ctx is written once by startup and read by every background goroutine
	// (MIDI drain, brightness pump, idle loop, IPC). It must be accessed only
	// through ctxOK/setCtx: handing Wails a context that lacks "events" or
	// "frontend" makes the runtime call log.Fatalf — an immediate os.Exit
	// that no recover() can stop. Stored by value (atomic.Value), never as a
	// pointer to a function parameter: that pointer can dangle after startup
	// returns and later ShowHUD/emit calls then kill the process on load.
	ctxVal atomic.Value // context.Context

	mu         sync.Mutex
	slots      []config.SlotBinding
	configured bool
	setupOpen  bool
	// mapDirty is set by pad edits that live only in memory (AssignSlot,
	// MoveSlot) and cleared by CommitMappings. Escape uses it to decide
	// whether leaving config would discard work.
	mapDirty bool
	// unbound holds the bindings AssignSlot has taken off pads since the map
	// was last saved or discarded, by device, so binding one again is not a
	// fresh start. Guarded by mu.
	unbound    map[string]config.SlotBinding
	forceSetup bool
	pool       map[int]bool
	// lastPool is the set of pads that were lit the last time the pool went
	// empty, so a controller can bring back exactly that scene rather than
	// every bound light. Survives until something is lit again.
	lastPool     map[int]bool
	brightness   int
	engine       color.Engine
	catalog      []govee.Device
	discoverErr  string
	discovering  bool
	midiOK       bool
	midiPort     string
	hidden       bool
	hiding       bool
	lastActivity time.Time
	shownAt      time.Time
	uiReady      bool
	// hideGen increments only when the window is deliberately shown or
	// dragged. HideHUD captures it so an in-flight fade can be aborted by
	// ShowHUD — not by clicks, keys, or MIDI, which used to emit hud:shown
	// 90ms after hud:fade-out and flicker the shell.
	hideGen   int
	sizedMode int // 0 never sized, 1 HUD, 2 config

	ipcSrv       atomic.Pointer[ipc.Server]
	emitMu       sync.Mutex // orders emitState's pushes; taken before mu
	lastRemoteMu sync.Mutex
	lastRemote   string
	udp          *govee.UDP
	ble          *govee.BLE
	// webSrv serves the HUD to phones; webAssets is the same embedded bundle
	// the desktop window runs, so hosting it costs no extra memory.
	webSrv    *web.Server
	webAssets fs.FS
	midi      *midilstn.Listener
	midiCfg   config.MIDI
	settings  config.Settings
	// midiCtl serialises listener Start/Stop so a quick stop-start cannot
	// open the port twice.
	midiCtl sync.Mutex

	stop          chan struct{}
	brightKick    chan struct{}
	pendingBright atomic.Int32
	// paintMu serialises lamp paints. A fast spin of a palette dial starts a
	// paint per detent, and Bluetooth lamps queue what they are sent, so
	// overlapping paints interleave and the last colour a lamp ends on can be
	// an earlier palette's. paintSeq numbers whole-room paints so a paint
	// that a newer one has overtaken can be skipped, and paintOn carries a
	// skipped paint's turn-on forward to the one that runs.
	paintMu     sync.Mutex
	paintSeq    atomic.Uint64
	paintOn     atomic.Bool
	emitPending atomic.Uint32
	// midiLastCC is the last fader reading applied, packed as
	// 1<<16 | cc<<8 | value (0 = none yet). Repeats of it are dropped.
	midiLastCC     atomic.Uint32
	lastSentBright int
	// reported is the level each lamp last answered a status poll with.
	reported map[string]int
	// trimDirty holds the IPs of lamps whose trim changed since the last
	// brightnessPump cycle. While the slider is parked the pump resends to
	// those lamps alone, so trimming one pad leaves the rest of the room be.
	trimDirty       map[string]bool
	dragging        bool
	lastBrightTouch time.Time
	hiddenAt        time.Time
	dancing         bool
	danceGen        int
	// gradient selects the scene style: false paints every pooled lamp the
	// same palette colour; true spreads complementary/adjacent swatches
	// across the pool. RGBIC strips also get a zone ramp in gradient mode.
	gradient bool
	warmMode bool
	warmness int
	// frontWarmth is the Kelvin of front lights (govee.HasFrontLight), kept
	// apart from warmness so it holds through palette and solid modes.
	frontWarmth int
	// frontLevel is how bright front lights are, 1 to 100 percent beside the
	// lamp's own brightness, or 0 while it was never set.
	frontLevel int
	// barScene names the Govee scene playing on front-light lamps' colour
	// LEDs, or is empty while they follow the room like every other lamp.
	// barSceneGen debounces a dial spinning through scenes; sceneLib caches
	// each model's scene library. See barscene.go.
	barScene    string
	barSceneGen int
	// warmPace and frontPace pace the warmth sliders' repaints; saveTimer
	// holds back the settings write until a drag rests.
	warmPace  pacer
	frontPace pacer
	levelPace pacer // the front light's level
	saveTimer *time.Timer
	// saveMu orders writes of the settings and the pad map. Taken before mu.
	saveMu sync.Mutex
	// While a scene plays, front-light warmth is throttled (frontSentAt,
	// frontPending) and frontSceneTimer starts the scene again once the dial
	// rests.
	frontSentAt     time.Time
	frontPending    bool
	frontSceneTimer *time.Timer
	sceneLib        map[string][]govee.Scene
	// sceneFailedAt is when a scene library download last failed.
	sceneFailedAt time.Time
	// iconFetching is set while fetchSceneIcons is downloading.
	iconFetching bool
	lastColor    map[string]color.RGBK
	// slotTouched[n] is when the user last commanded slot n. A devStatus reply
	// that predates the command must not undo it: Govee lamps take a beat to
	// report a new power state, and believing a stale reply would toggle the
	// pad straight back off.
	slotTouched map[int]time.Time
}

// configOpen mirrors App.setupOpen for the keyboard tap, which runs on the
// main thread and cannot wait for a.mu.
var configOpen atomic.Bool

func NewApp(forceSetup, startHidden bool) *App {
	f := config.LoadSlotFile()
	needs := config.NeedsSetup(f)
	settings := config.LoadSettings()
	a := &App{
		slots:        f.Slots,
		configured:   !needs,
		forceSetup:   forceSetup,
		setupOpen:    forceSetup || needs,
		pool:         map[int]bool{},
		slotTouched:  map[int]time.Time{},
		brightness:   80,
		udp:          govee.NewUDP(),
		ble:          govee.NewBLE(),
		settings:     settings,
		midiCfg:      settings.MIDI(),
		lastActivity: time.Now(),
		hidden:       startHidden,
		stop:         make(chan struct{}),
		brightKick:   make(chan struct{}, 1),
		gradient:     settings.Gradient,
		warmMode:     settings.WarmMode,
		warmness:     settings.Warmness,
		frontWarmth:  settings.FrontWarmth,
		frontLevel:   settings.FrontLevel,
		barScene:     settings.BarScene,
		lastColor:    map[string]color.RGBK{},
	}
	configOpen.Store(a.setupOpen)
	if len(a.slots) != 9 {
		a.slots = config.LoadSlotFile().Slots
	}
	if i, ok := color.IndexOf(settings.Palette); ok {
		a.engine.Index = i
	}
	// main.go already sizes the launch window to match the mode; remember it
	// so the first sizeForMode call doesn't redo the work.
	a.sizedMode = 1
	if a.setupOpen {
		a.sizedMode = 2
	}
	a.pendingBright.Store(80)
	a.lastSentBright = -1
	for _, s := range a.slots {
		if s.IP != "" && s.Model != "" {
			govee.Remember(s.IP, s.Model)
		}
	}
	return a
}

func (a *App) IsSetupOpen() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.setupOpen
}

// setCtx publishes the lifecycle context. Called once, from startup, before
// any goroutine that emits is launched.
func (a *App) setCtx(ctx context.Context) {
	if ctx == nil {
		return
	}
	a.ctxVal.Store(ctx)
}

// ctxOK returns the lifecycle context and whether it is safe to hand to the
// Wails runtime. WindowShow/Hide/Quit need "frontend"; EventsEmit needs
// "events". Either missing makes the runtime call log.Fatalf and kill the
// process, so both are required before any runtime call.
func (a *App) ctxOK() (context.Context, bool) {
	v := a.ctxVal.Load()
	if v == nil {
		return nil, false
	}
	ctx, ok := v.(context.Context)
	if !ok || ctx == nil {
		return nil, false
	}
	if ctx.Value("events") == nil || ctx.Value("frontend") == nil {
		return nil, false
	}
	return ctx, true
}

func (a *App) startup(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("startup recovered: %v", r)
		}
	}()
	a.setCtx(ctx)
	// Env and settings were already loaded in main before NewApp; nothing can
	// have changed them since, so re-walking the .env search paths here only
	// delayed first paint.

	a.udp.OnStatus(a.applyDeviceStatus)
	govee.OnBLEStatus(a.applyDeviceStatus)
	if err := a.udp.Start(func(d govee.Device) {
		a.mergeLAN(d)
		a.scheduleStateEmit()
		// A newly discovered device: ask what it is currently doing so the HUD
		// reflects reality rather than assuming everything is off.
		if ip := d.IP; ip != "" {
			go func() { _ = govee.QueryStatus(ip) }()
		}
	}); err != nil {
		log.Printf("govee lan: %v", err)
	}

	a.ble.StartTransport()
	a.ble.OnAdapter(func() { a.scheduleStateEmit() })
	a.ble.OnReady(a.repaintReconnected)
	if err := a.ble.Start(func(d govee.Device) {
		a.mergeBLE(d)
		a.scheduleStateEmit()
	}); err != nil {
		log.Printf("govee ble: %v", err)
	}

	a.midi = midilstn.New(a.midiCfg)
	// LIGHTWAVE_MIDI_TRACE=1 logs every raw MIDI message before any filtering,
	// for working out what a remapped control actually emits.
	if os.Getenv("LIGHTWAVE_MIDI_TRACE") == "1" {
		a.midi.SetTrace(true)
		log.Printf("midi: raw trace enabled")
	}
	go a.midiApplyLoop()
	go a.brightnessPump()
	startGlobalNumpad(a.handleGlobalNumpad)
	if !a.settingsSnapshot().MidiDisabled {
		go a.startMIDI()
	} else {
		log.Println("midi: listener left stopped (disabled in settings)")
	}

	// --hidden (login agent) must not pop a window: StartHidden already
	// kept it off screen, and WindowShow here would undo that and pay for
	// a first paint nobody asked to see.
	if !a.hidden {
		if c, ok := a.ctxOK(); ok {
			runtime.WindowShow(c)
			runtime.WindowCenter(c)
		}
		a.noteShow()
	} else {
		a.mu.Lock()
		a.hiddenAt = time.Now()
		a.mu.Unlock()
	}

	// Clicking the Dock icon while the HUD is hidden must bring it back.
	// AppKit's reopen event has no Wails hook, so watch for its signature
	// instead: the app becoming frontmost with no visible window.
	go a.dockReopenLoop()

	if a.settingsSnapshot().WebEnabled {
		if err := a.startWebServer(); err != nil {
			log.Printf("web: %v", err)
		}
	}

	go a.refreshDevices()
	// Keep the monitor bar's scene list current; the cached copy covers a
	// start without network.
	go a.barScenes(true)
	go a.inactivityLoop()
	go a.statusPollLoop()
	go func() {
		t := time.NewTicker(45 * time.Second)
		defer t.Stop()
		n := 0
		for range t.C {
			_ = a.udp.Scan()
			// BLE discovery holds the radio for a whole window, so rescan on
			// a slower beat than the cheap UDP broadcast.
			if n++; n%4 == 0 {
				a.ble.Scan()
			}
			a.foldBLE()
		}
	}()
	// The first BLE finds can land before the cloud catalog does; one early
	// re-fold links them to their cloud names without waiting for the ticker.
	time.AfterFunc(8*time.Second, a.foldBLE)
}

func (a *App) shutdown(ctx context.Context) {
	stopGlobalNumpad()
	a.flushSettings()
	select {
	case <-a.stop:
	default:
		close(a.stop)
	}
	if a.midi != nil {
		a.midi.Close()
	}
	if a.ble != nil {
		a.ble.Close()
	}
	if a.udp != nil {
		a.udp.Close()
	}
	if a.webSrv != nil {
		_ = a.webSrv.Stop()
	}
}

// handleGlobalNumpad mirrors the lighting bindings in the HUD, but works while
// another macOS app owns focus. The event tap filters auto-repeat, so holding a
// number cannot accidentally toggle a light back off.
func (a *App) handleGlobalNumpad(key int) {
	switch key {
	case 82: // keypad 0
		a.ToggleAll()
	case 83, 84, 85, 86, 87, 88, 89, 91, 92: // keypad 1–9
		pad := map[int]int{83: 1, 84: 2, 85: 3, 86: 4, 87: 5, 88: 6, 89: 7, 91: 8, 92: 9}[key]
		if err := a.ToggleSlot(pad); err != nil {
			log.Printf("global numpad slot %d: %v", pad, err)
		}
	case 69: // keypad +
		a.CycleColor(1)
	case 78: // keypad −
		a.CycleColor(-1)
	case 67: // keypad ×
		a.ToggleWarmMode()
	case 75: // keypad ÷
		a.ToggleGradient()
	}
}

// settingsSnapshot copies the settings under the lock.
func (a *App) settingsSnapshot() config.Settings {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.settings
}

// MIDI events land in atomics on the CGO thread and are polled here. CoreMIDI
// already delivers via callback; this loop only applies the latest atomic.
// Fast matches scheduleStateEmit (32ms): the HUD cannot show a quicker
// update, and lamp writes are capped at brightMinInterval (100ms) anyway.
// After a quiet stretch the poll backs off; a note after idle waits at most
// one slow tick and snaps the rate back up.
const (
	midiPollFast    = 32 * time.Millisecond
	midiPollSlow    = 100 * time.Millisecond
	midiPollIdle    = 250 * time.Millisecond
	midiPollFastFor = 2 * time.Second
)

func (a *App) midiApplyLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("midi: apply loop recovered: %v", r)
		}
	}()
	t := time.NewTimer(midiPollFast)
	defer t.Stop()
	lastEvent := time.Now()
	for {
		select {
		case <-a.stop:
			return
		case <-t.C:
		}
		if a.drainMIDI() {
			lastEvent = time.Now()
		}
		a.mu.Lock()
		midiLive := a.midiOK
		a.mu.Unlock()
		next := midiPollFast
		if !midiLive {
			// No controller: nothing can arrive on TakeCC/TakeNote, so the
			// only event worth catching is a port showing up via TakeStatus.
			next = midiPollIdle
		} else if time.Since(lastEvent) > midiPollFastFor {
			next = midiPollSlow
		}
		t.Reset(next)
	}
}

func (a *App) startMIDI() {
	a.midiCtl.Lock()
	defer a.midiCtl.Unlock()
	// A fresh port's first reading must apply even if it matches the last
	// one seen before the stop.
	a.midiLastCC.Store(0)
	_ = a.midi.Start()
}

// SetMIDIListening starts or stops the MIDI listener and remembers the choice
// across launches. Stopping releases the port, so another app can use the
// controller; starting rescans, which also picks up a controller plugged in
// since launch.
func (a *App) SetMIDIListening(on bool) error {
	if a.midi == nil {
		return fmt.Errorf("midi: not started")
	}
	a.mu.Lock()
	a.settings.MidiDisabled = !on
	a.mu.Unlock()
	if on {
		a.startMIDI()
	} else {
		a.midiCtl.Lock()
		a.midi.Stop()
		a.midiCtl.Unlock()
	}
	err := a.writeSettings()
	a.emitState()
	return err
}

// drainMIDI applies pending MIDI input and reports whether anything arrived.
func (a *App) drainMIDI() bool {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("midi: drain recovered: %v", r)
		}
	}()
	if a.midi == nil {
		return false
	}
	activity := false
	for _, e := range a.midi.DrainTrace() {
		log.Printf("midi: raw %s ch %d num %d val %d", e.Kind(), e.Channel(), e.Num, e.Val)
	}
	if ok, port, changed := a.midi.TakeStatus(); changed {
		a.mu.Lock()
		a.midiOK = ok
		a.midiPort = port
		a.mu.Unlock()
		a.emitState()
		activity = true
	}
	if cc, val, ok := a.midi.TakeCC(); ok {
		// A controller that re-sends a parked fader's position would otherwise
		// re-apply it on every poll: a full state push to the HUD, Stream Deck
		// and web clients each time, the poll pinned at its fast rate, and the
		// fader overriding every other brightness source. Only a new reading
		// counts as input.
		if a.newFaderReading(cc, val) {
			// Brightness only. Never ShowHUD/HideHUD/ToggleWindow from MIDI.
			a.applyBrightness(midilstn.CCToPercent(val))
			activity = true
		}
	}
	if note, viaCC, recall, ok := a.midi.TakeNote(); ok {
		a.mu.Lock()
		plus, minus := a.midiCfg.NotePlus, a.midiCfg.NoteMinus
		a.mu.Unlock()
		kind := "note"
		if viaCC {
			kind = "cc"
		}
		if recall {
			// The listener already matched this against the configured recall
			// key, so it wins outright — including when it is 60 or 61.
			log.Printf("midi: %s %d → RecallToggle", kind, note)
			a.RecallToggle()
		} else if dir, hit := midilstn.PaletteDelta(note, plus, minus); hit {
			log.Printf("midi: %s %d → CycleColor(%d)", kind, note, dir)
			a.CycleColor(dir)
		}
		activity = true
	}
	return activity
}

// newFaderReading records cc/val as the latest fader reading and reports
// whether it differs from the one before it.
func (a *App) newFaderReading(cc, val uint8) bool {
	packed := 1<<16 | uint32(cc)<<8 | uint32(val)
	return a.midiLastCC.Swap(packed) != packed
}

func (a *App) scheduleStateEmit() {
	if !a.emitPending.CompareAndSwap(0, 1) {
		return
	}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("midi: emit recovered: %v", r)
			}
		}()
		time.Sleep(32 * time.Millisecond)
		// Cleared before the state is read: a change landing while this one is
		// on its way out asks for the next, or nothing would ever show it.
		a.emitPending.Store(0)
		a.emitState()
	}()
}

func (a *App) HandleIPC(cmd string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ipc: %q recovered: %v", cmd, r)
		}
	}()
	switch cmd {
	case "SETUP", "CONFIG":
		a.OpenConfig()
		a.ShowHUD()
	case "SHOW":
		a.ShowHUD()
	case "TOGGLE":
		// Stream Deck / `lightwave --toggle` only. Unknown socket lines must
		// not hide the window — a stuck sender would flicker hide/show.
		a.ToggleWindow()
	}
}

func (a *App) mergeLAN(d govee.Device) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id := govee.NormalizeID(d.ID)
	found := false
	for i, c := range a.catalog {
		if govee.NormalizeID(c.ID) == id {
			c.IP = d.IP
			c.Online = true
			if c.Model == "" {
				c.Model = d.Model
			}
			a.catalog[i] = c
			found = true
			break
		}
	}
	if !found {
		a.catalog = append(a.catalog, d)
	}
	for i, s := range a.slots {
		if govee.NormalizeID(s.DeviceID) == id {
			a.slots[i].IP = d.IP
			// Treat a name that is just the model code as no name at all:
			// older builds persisted the SKU here, and the friendly name from
			// cloud discovery should replace it.
			if a.slots[i].Name == "" || a.slots[i].Name == a.slots[i].Model {
				if d.Name != "" {
					a.slots[i].Name = d.Name
				}
			}
			if a.slots[i].Model == "" {
				a.slots[i].Model = d.Model
			}
			govee.Remember(a.slots[i].IP, a.slots[i].Model)
		}
	}
	if d.IP != "" {
		govee.Remember(d.IP, d.Model)
	}
}

// mergeBLE folds a Bluetooth discovery into the catalog and slots. A BLE
// address is a fallback link: it never replaces a working LAN IP. When the
// peripheral can be matched to a cloud identity — same model, and the MAC
// tail from its advertised name appearing inside the cloud device ID — it
// adopts that entry (and its friendly name) instead of duplicating it.
func (a *App) mergeBLE(d govee.Device) {
	a.mu.Lock()
	changed := a.mergeBLELocked(d)
	a.mu.Unlock()
	if changed {
		a.saveSlots()
	}
}

func (a *App) mergeBLELocked(d govee.Device) bool {
	suffix := govee.BLESuffixFromName(d.AdvName)
	target := -1
	if suffix != "" && d.Model != "" {
		for i, c := range a.catalog {
			if strings.EqualFold(c.Model, d.Model) && strings.Contains(govee.NormalizeID(c.ID), suffix) {
				target = i
				break
			}
		}
	}
	if target == -1 {
		id := govee.NormalizeID(d.ID)
		for i, c := range a.catalog {
			if govee.NormalizeID(c.ID) == id {
				target = i
				break
			}
		}
	}
	var id, best string
	if target >= 0 {
		c := a.catalog[target]
		if a.bleMayReplaceLocked(c.IP) {
			c.IP = d.IP
		}
		if c.Model == "" {
			c.Model = d.Model
		}
		if d.AdvName != "" {
			c.AdvName = d.AdvName
		}
		c.Online = true
		placeholder := c.Name == "" || c.Name == "Govee BLE" || c.Name == c.Model || c.Name == c.Model+" (BLE)"
		if d.Name != "" && d.Name != "Govee BLE" && placeholder {
			c.Name = d.Name
		}
		a.catalog[target] = c
		id = govee.NormalizeID(c.ID)
		best = c.Name
	} else {
		if d.Name == "" {
			d.Name = govee.BLEFallbackName(d.Model, suffix)
		}
		a.catalog = append(a.catalog, d)
		id = govee.NormalizeID(d.ID)
		best = d.Name
	}
	slotDirty := false
	for i, s := range a.slots {
		sameID := govee.NormalizeID(s.DeviceID) == id
		tail := govee.BLEBindingMatch(d.Model, d.AdvName, s.Model, s.DeviceID, s.Name, s.Custom)
		if !sameID && !tail {
			continue
		}
		if !sameID && tail {
			taken := false
			for j, o := range a.slots {
				if i != j && govee.NormalizeID(o.DeviceID) == id {
					taken = true
					break
				}
			}
			if !taken && (s.DeviceID == "" || strings.HasPrefix(strings.ToUpper(s.DeviceID), "BLE")) {
				log.Printf("govee ble: pad %d remapped id %s → %s", i+1, s.DeviceID, id)
				a.slots[i].DeviceID = id
				slotDirty = true
			}
		}
		if a.bleMayReplaceLocked(s.IP) {
			if a.slots[i].IP != d.IP {
				log.Printf("govee ble: pad %d (%s) bluetooth %s", i+1, s.Name, d.IP)
				slotDirty = true
			}
			a.slots[i].IP = d.IP
		}
		if a.slots[i].Model == "" {
			a.slots[i].Model = d.Model
		}
		govee.Remember(a.slots[i].IP, a.slots[i].Model)
		// Upgrade placeholder names ("H617A", "H617A (BLE)") to the best we
		// have — the cloud name for matched lamps, the suffixed fallback
		// otherwise — but never touch a name the user chose.
		stale := s.Name == "" || s.Name == s.Model || s.Name == s.Model+" (BLE)"
		if best != "" && stale && s.Name != best {
			a.slots[i].Name = best
		}
	}
	if d.IP != "" {
		govee.Remember(d.IP, d.Model)
	}
	return slotDirty
}

// foldBLE re-merges every known BLE peripheral into the catalog and slots.
// The discovery callback can fire before the cloud catalog is loaded; folding
// again once it is warm closes that race and picks up friendly names.
func (a *App) foldBLE() {
	devs := a.ble.Devices()
	if len(devs) == 0 {
		return
	}
	a.mu.Lock()
	changed := false
	for _, d := range devs {
		if a.mergeBLELocked(d) {
			changed = true
		}
	}
	a.mu.Unlock()
	if changed {
		a.saveSlots()
	}
	a.scheduleStateEmit()
}

// bleMayReplaceLocked decides whether a BLE address may take over a slot's
// address. Empty or BLE always may; a LAN IP only if nothing has answered on
// it this run — e.g. a model with no LAN API carrying a stale WiFi address.
// If a later LAN scan proves the IP real, mergeLAN puts it back: LAN wins.
func (a *App) bleMayReplaceLocked(cur string) bool {
	cur = strings.TrimSpace(cur)
	if cur == "" || govee.IsBLE(cur) {
		return true
	}
	return !a.udp.SeenIP(cur)
}

// givenName is the name discovery has for a lamp, or "" when it has only the
// label Merge made up from the model or ID.
func givenName(d govee.Device) string {
	if d.Name == d.Model || d.Name == d.ID {
		return ""
	}
	return d.Name
}

func (a *App) refreshDevices() {
	a.mu.Lock()
	a.discovering = true
	a.discoverErr = ""
	a.mu.Unlock()
	a.emitState()

	var cloud []govee.Device
	key := a.apiKey()
	if key == "" {
		a.mu.Lock()
		a.discoverErr = "missing_key"
		a.mu.Unlock()
	} else {
		devs, err := govee.DiscoverCloud(key)
		if err != nil {
			a.mu.Lock()
			a.discoverErr = err.Error()
			a.mu.Unlock()
		} else {
			cloud = devs
		}
	}

	_ = a.udp.Scan()
	a.ble.Scan()
	time.Sleep(1200 * time.Millisecond)
	lan := a.udp.Devices()
	merged := govee.Merge(cloud, lan)
	bleDevs := a.ble.Devices()

	a.mu.Lock()
	a.catalog = merged
	byID := map[string]govee.Device{}
	for _, d := range merged {
		byID[govee.NormalizeID(d.ID)] = d
	}
	for i, s := range a.slots {
		id := govee.NormalizeID(s.DeviceID)
		if id == "" {
			continue
		}
		if d, ok := byID[id]; ok {
			// Merge names a lamp the cloud said nothing about after its model
			// or ID. That is a label for the list, not a name to keep.
			if name := givenName(d); name != "" {
				a.slots[i].Name = name
			}
			if d.Model != "" {
				a.slots[i].Model = d.Model
			}
			if d.IP != "" {
				a.slots[i].IP = d.IP
			}
		}
	}
	// Rebuilding the catalog from cloud+LAN dropped the Bluetooth entries;
	// fold the known peripherals back in (BLE never overrides a LAN IP).
	for _, d := range bleDevs {
		a.mergeBLELocked(d)
	}
	a.discovering = false
	a.mu.Unlock()
	a.emitState()
}

// statusPollLoop asks every known lamp for its power/brightness once a second
// so the HUD mirrors the real world, including changes made from the Govee app
// or a physical switch.
func (a *App) statusPollLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("status poll recovered: %v", r)
		}
	}()
	t := time.NewTimer(statusPollActive)
	defer t.Stop()
	for {
		select {
		case <-a.stop:
			return
		case <-t.C:
		}

		a.mu.Lock()
		// Hidden window or no recent interaction: the HUD is not being read,
		// so a slow heartbeat is enough to catch external changes.
		idle := a.hidden || time.Since(a.lastActivity) > statusPollActiveFor
		dancing := a.dancing
		ips := make([]string, 0, 9)
		var bles []string
		for i, s := range a.slots {
			ip := strings.TrimSpace(s.IP)
			switch {
			case ip == "" || s.DeviceID == "":
			case dancing && a.pool[i+1] && !s.OwnColor():
				// The fade probes the lamps it paints before every write.
			case govee.IsBLE(ip):
				bles = append(bles, ip)
			default:
				ips = append(ips, ip)
			}
		}
		a.mu.Unlock()

		// Bluetooth lamps answer the heartbeat with their power state; this
		// only connects the ones not linked yet, at most once a minute each.
		if a.ble != nil {
			for _, ip := range bles {
				a.ble.RequestStatus(ip)
			}
		}

		// Lamps outside the fade still need polling, or one switched on from
		// its own remote would go unnoticed until the fade stops.
		for _, ip := range ips {
			_ = govee.QueryStatus(ip)
		}

		next := statusPollActive
		if idle {
			next = statusPollIdle
		}
		t.Reset(next)
	}
}

// applyDeviceStatus folds a devStatus reply into HUD state: a lamp that is on
// belongs in the active pool, one that is off does not. Runs on the UDP read
// goroutine, so it must not block.
func (a *App) applyDeviceStatus(st govee.DevStatus) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("status apply recovered: %v", r)
		}
	}()
	a.mu.Lock()
	changed := false
	// trim is the pad's whose lamp answered, or 0 when there is none to go by:
	// the lamp is on no pad, or the reply may predate a command just sent.
	trim := 0
	for i, s := range a.slots {
		if s.DeviceID == "" || strings.TrimSpace(s.IP) != st.IP {
			continue
		}
		n := i + 1
		if a.pool == nil {
			a.pool = map[int]bool{}
		}
		// Ignore a reply that may predate a just-issued command.
		if t, ok := a.slotTouched[n]; ok && time.Since(t) < commandSettle {
			continue
		}
		trim = s.EffectiveTrim()
		if st.On != a.pool[n] {
			if st.On {
				a.pool[n] = true
			} else {
				delete(a.pool, n)
			}
			changed = true
		}
	}
	// Mirror the device's own brightness only while the user is not driving
	// the slider, so polling never fights an in-progress adjustment.
	if trim > 0 && st.On && st.Brightness > 0 && time.Since(a.lastBrightTouch) > brightSyncGuard {
		if a.reported == nil {
			a.reported = map[string]int{}
		}
		a.reported[st.IP] = normalizeReportedBrightness(st.Brightness)
		reported := sliderFromReported(a.reported[st.IP], a.brightness, trim)
		// The slider is the room's, so it goes where most lamps are. One lamp
		// dimmed from the Govee app must not drag it along, and two that
		// disagree would otherwise swing it back and forth on every poll.
		if a.brightness != reported && a.lampsAtLocked(reported) > a.lampsAtLocked(a.brightness) {
			a.brightness = reported
			a.pendingBright.Store(int32(reported))
			changed = true
		}
	}
	a.mu.Unlock()
	if changed {
		a.scheduleStateEmit()
	}
}

// lampsAtLocked counts the lit lamps whose last reported level is what the
// slider at this position gives them. Caller holds a.mu.
func (a *App) lampsAtLocked(slider int) int {
	n := 0
	for _, d := range a.poolDestsLocked() {
		level, ok := a.reported[d.IP]
		if ok && sliderFromReported(level, slider, d.Trim) == slider {
			n++
		}
	}
	return n
}

// ToggleDance starts or stops the slow colour fade across every pooled lamp.
// Each lamp walks the same palette from a different offset, so they stay
// related without ever showing the identical colour.
func (a *App) ToggleDance() HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("dance toggle recovered: %v", r)
		}
	}()
	a.recordUserActivity()
	a.mu.Lock()
	if a.warmMode {
		a.mu.Unlock()
		return a.snapshot()
	}
	a.dancing = !a.dancing
	a.danceGen++
	gen := a.danceGen
	on := a.dancing
	a.mu.Unlock()

	if on {
		go a.danceLoop(gen)
	}
	a.emitState()
	a.emit("dance:toggle", on)
	return a.snapshot()
}

// Quit exits the process entirely. Bound to the period key, and distinct from
// Enter/HideHUD, which only hides the window and leaves Lightwave resident.
// The animation is stopped first so no colour write races the teardown; Wails
// then calls shutdown, which closes the MIDI and UDP listeners.
func (a *App) Quit() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("quit recovered: %v", r)
		}
	}()
	a.mu.Lock()
	a.dancing = false
	a.danceGen++
	a.mu.Unlock()

	ctx, ok := a.ctxOK()
	if !ok {
		return
	}
	runtime.Quit(ctx)
}

// Dancing reports whether the colour animation is running.
func (a *App) Dancing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dancing
}

func (a *App) danceLoop(gen int) {
	painting := false // holding paintMu
	defer func() {
		if r := recover(); r != nil {
			log.Printf("dance loop recovered: %v", r)
			if painting {
				a.paintMu.Unlock()
			}
		}
	}()
	t := time.NewTicker(danceStep)
	defer t.Stop()
	// Phase accumulates per tick rather than being derived from elapsed time
	// over a fixed period. The tour length is a live setting, and dividing
	// total elapsed time by a period the user just changed would jump the
	// colours; advancing by each tick's share keeps the fade continuous
	// across a speed change.
	phase := 0.0
	last := time.Now()
	for {
		select {
		case <-a.stop:
			return
		case <-t.C:
		}

		// A colour write powers a lamp on, so a lamp switched off from its own
		// remote would be relit by the next tick before the status poll (idle
		// during the fade) or the 2s Bluetooth heartbeat noticed. Ask the
		// lamps first and give the replies a moment to drop any that are now
		// off from the pool.
		a.mu.Lock()
		var probe []string
		for _, d := range a.poolDestsLocked() {
			if d.Own == nil {
				probe = append(probe, d.IP)
			}
		}
		a.mu.Unlock()
		if len(probe) > 0 {
			for _, ip := range probe {
				_ = govee.QueryStatus(ip)
			}
			time.Sleep(danceProbeWait)
		}

		// Held until this tick's last write, so a lamp switched off meanwhile is
		// switched off after it; see turnOff.
		a.paintMu.Lock()
		painting = true
		a.mu.Lock()
		// A newer generation means the animation was restarted or stopped;
		// this goroutine must retire rather than fight the current one.
		if !a.dancing || a.danceGen != gen {
			a.mu.Unlock()
			a.paintMu.Unlock()
			return
		}
		pal := a.engine.Palette()
		// Lamps with their own colour hold it through the fade.
		var dests []lampDest
		for _, d := range a.poolDestsLocked() {
			if d.Own == nil {
				dests = append(dests, d)
			}
		}
		grad := a.gradient
		period := a.settings.FadeDuration()
		// Widen (or narrow) the palette before walking it. Done here rather
		// than in paintScene: drift is a property of the animation, and the
		// static scenes should keep showing the palette as written.
		pal = pal.Spread(a.settings.DriftAmount())
		_, hold := a.barSceneLocked()
		a.mu.Unlock()

		now := time.Now()
		elapsed := now.Sub(last)
		last = now
		if period > 0 {
			phase += elapsed.Seconds() / period.Seconds()
		}

		for i, d := range dests {
			if hold && govee.HasFrontLight(d.Model) {
				continue
			}
			if grad && govee.SupportsSegments(d.Model) {
				lampStep := 1.0 / float64(len(pal.Colors))
				_ = govee.SendGradient(d.IP, pal.GradientAt(phase+float64(i)*lampStep, govee.GradientBands))
				continue
			}
			offset := 0
			if grad {
				offset = i
			}
			c := pal.Walk(offset, phase)
			_ = govee.SendColor(d.IP, c.R, c.G, c.B, 0)
			a.reassertFrontLevel(d)
		}
		painting = false
		a.paintMu.Unlock()
	}
}

// dockReopenLoop restores the HUD when the user activates Lightwave while it
// has no visible window — which is what clicking the Dock tile does. Where
// the platform reports activation changes it waits on those; elsewhere it
// polls every 300ms.
func (a *App) dockReopenLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("dock reopen recovered: %v", r)
		}
	}()
	if events := watchActivation(); events != nil {
		a.dockReopenOnActivation(events)
		return
	}
	t := time.NewTicker(300 * time.Millisecond)
	defer t.Stop()
	// Edge-triggered: activation only counts as a summon if the app was first
	// observed NOT frontmost after this hide. macOS occasionally fails to
	// complete the deactivation for frameless windows, and a level check
	// ("hidden and frontmost") would read that leftover focus as a Dock click
	// and pop the HUD straight back up.
	sawInactive := false
	var session time.Time
	for {
		select {
		case <-a.stop:
			return
		case <-t.C:
			a.mu.Lock()
			hidden := a.hidden
			hiding := a.hiding
			hiddenAt := a.hiddenAt
			a.mu.Unlock()
			if !hidden || hiding {
				sawInactive = false
				continue
			}
			// hideApp() can bounce activation for a beat.
			// Treat that leftover focus as part of the hide, not a Dock click.
			if time.Since(hiddenAt) < time.Second {
				sawInactive = false
				continue
			}
			if !hiddenAt.Equal(session) {
				// New hide session: previous observations do not carry over.
				session = hiddenAt
				sawInactive = false
			}
			if !appFrontmost() {
				sawInactive = true
				continue
			}
			if sawInactive {
				log.Printf("dock: reopen detected, showing HUD")
				a.ShowHUD()
			}
		}
	}
}

// dockReopenOnActivation is dockReopenLoop driven by activation changes, so a
// hidden Lightwave does no work until the user switches apps. A summon is an
// activation that follows a spell inactive, at least a second after the hide:
// hideApp can bounce activation for a beat, and macOS sometimes leaves a
// frameless window's app active after hide:, neither of which is a Dock click.
func (a *App) dockReopenOnActivation(events <-chan bool) {
	active := appFrontmost()
	for {
		select {
		case <-a.stop:
			return
		case now := <-events:
			wasInactive := !active
			active = now
			if !now || !wasInactive {
				continue
			}
			a.mu.Lock()
			hidden, hiding, hiddenAt := a.hidden, a.hiding, a.hiddenAt
			a.mu.Unlock()
			if !hidden || hiding || time.Since(hiddenAt) < time.Second {
				continue
			}
			log.Printf("dock: reopen detected, showing HUD")
			a.ShowHUD()
		}
	}
}

func (a *App) snapshot() HUDState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.snapshotLocked()
}

func (a *App) snapshotLocked() HUDState {
	if len(a.slots) < 9 {
		next := make([]config.SlotBinding, 9)
		copy(next, a.slots)
		for i := len(a.slots); i < 9; i++ {
			next[i] = config.SlotBinding{Slot: i + 1}
		}
		a.slots = next
	}
	if a.pool == nil {
		a.pool = map[int]bool{}
	}
	views := make([]SlotView, 9)
	pool := make([]int, 0, 9)
	byID := map[string]govee.Device{}
	for _, d := range a.catalog {
		byID[govee.NormalizeID(d.ID)] = d
	}
	// What a lamp that follows the room is drawing from.
	var roomTint []string
	if a.warmMode {
		roomTint = tintOf([]color.RGBK{warmRGB(a.warmness)})
	} else {
		roomTint = tintOf(a.engine.Palette().Colors)
	}
	for i := 1; i <= 9; i++ {
		s := a.slots[i-1]
		v := SlotView{
			Number:   i,
			DeviceID: s.DeviceID,
			Name:     s.Label(),
			Model:    s.Model,
			IP:       s.IP,
			Active:   a.pool[i],
			Online:   s.IP != "",
			Trim:     s.Trim,
		}
		if s.DeviceID != "" {
			v.Tint = slotTintLocked(s, roomTint)
			if s.OwnColor() {
				v.Color, v.Palette, v.Kelvin = s.Color, s.Palette, s.Kelvin
			}
		}
		if d, ok := byID[govee.NormalizeID(s.DeviceID)]; ok {
			if v.Name == "" {
				v.Name = d.Name
			}
			if v.Model == "" {
				v.Model = d.Model
			}
			if d.IP != "" {
				v.IP = d.IP
				v.Online = true
			}
		}
		if v.Name == "" && v.DeviceID == "" {
			v.Name = "unmapped"
		}
		views[i-1] = v
		if a.pool[i] {
			pool = append(pool, i)
		}
	}
	ok, port := false, ""
	if a.midi != nil {
		ok, port = a.midi.Connected()
	} else {
		ok, port = a.midiOK, a.midiPort
	}
	return HUDState{
		Slots:           views,
		ActivePool:      pool,
		Brightness:      clampBrightness(a.brightness),
		PaletteIndex:    a.engine.Index,
		PaletteName:     a.engine.Name(),
		PaletteNames:    paletteNames,
		WarmMode:        a.warmMode,
		Warmness:        a.warmness,
		FrontLight:      a.frontLightPooledLocked(),
		FrontWarmth:     clampFrontWarmth(a.frontWarmth),
		FrontLevel:      shownFrontLevel(a.frontLevel),
		Dancing:         a.dancing,
		Gradient:        a.gradient,
		MIDIConnected:   ok,
		MIDIPort:        port,
		MIDIListening:   !a.settings.MidiDisabled,
		DeviceCount:     len(a.catalog),
		NeedsSetup:      a.setupOpen,
		SetupOpen:       a.setupOpen,
		ConfigOpen:      a.setupOpen,
		MapDirty:        a.mapDirty,
		HasAPIKey:       a.apiKeyLocked() != "",
		DiscoverError:   a.discoverErr,
		Discovering:     a.discovering,
		FirstRun:        !a.configured,
		Catalog:         catalogForView(a.setupOpen, a.catalog),
		Hidden:          a.hidden,
		MappingPath:     config.MappingPath(),
		BleScanning:     a.ble != nil && a.ble.Scanning(),
		BluetoothDenied: a.ble != nil && a.ble.Unauthorized(),
		BluetoothOff:    a.ble != nil && a.ble.PoweredOff(),
		Platform:        stdruntime.GOOS,
		Settings:        a.settingsViewLocked(),
	}
}

// catalogForView copies the device list only while Config is open. The HUD
// never renders it, and phone state strips it separately.
func catalogForView(configOpen bool, catalog []govee.Device) []govee.Device {
	if !configOpen || len(catalog) == 0 {
		return nil
	}
	return append([]govee.Device{}, catalog...)
}

func (a *App) apiKey() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.apiKeyLocked()
}

func (a *App) apiKeyLocked() string {
	if k := config.EnvAPIKey(); k != "" {
		return k
	}
	return a.settings.GoveeAPIKey
}

func (a *App) settingsViewLocked() SettingsView {
	env := config.EnvAPIKey()
	running := a.webSrv != nil && a.webSrv.Running()
	var urls []string
	// Interface enumeration is wasted work on every HUD status poll: only
	// the Remote tab displays the URLs.
	if running && a.setupOpen {
		urls = web.URLs(a.webSrv.Addr())
	}
	launch := a.settings.LaunchAtLogin
	if a.setupOpen {
		// Read the agent from disk rather than trusting the saved flag: the
		// user can remove it in System Settings, and the toggle should show
		// what is actually installed. HUD never displays this, so skip the
		// stat while the window is the control deck.
		launch = config.LoginItemEnabled()
	}
	return SettingsView{
		MidiCC:          a.settings.MidiCC,
		MidiCCAlt:       a.settings.MidiCCAlt,
		MidiNotePlus:    a.settings.MidiNotePlus,
		MidiNoteMinus:   a.settings.MidiNoteMinus,
		MidiNoteRecall:  a.settings.MidiNoteRecall,
		MidiChanCC:      a.settings.MidiChanCC,
		MidiChanPalette: a.settings.MidiChanPalette,
		MidiChanRecall:  a.settings.MidiChanRecall,
		MidiCCMin:       a.settings.MidiCCMin,
		MidiCCMax:       a.settings.MidiCCMax,
		IdleHideSeconds: a.settings.IdleHideSeconds,
		FadeSeconds:     a.settings.FadeSeconds,
		FadeDrift:       a.settings.FadeDrift,
		HasEnvKey:       env != "",
		HasConfigKey:    a.settings.GoveeAPIKey != "",
		HasAPIKey:       env != "" || a.settings.GoveeAPIKey != "",
		EnvPath:         config.EnvFileHint(),
		ConfigPath:      config.SettingsPath(),
		MappingPath:     config.MappingPath(),
		LaunchAtLogin:   launch,
		WebEnabled:      a.settings.WebEnabled,
		WebAddr:         a.settings.WebAddr,
		WebHasToken:     a.settings.WebToken != "",
		WebRunning:      running,
		WebURLs:         urls,
	}
}

func (a *App) emit(name string, data ...interface{}) {
	ctx, ok := a.ctxOK()
	if !ok {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("emit %s recovered: %v", name, r)
		}
	}()
	runtime.EventsEmit(ctx, name, data...)
}

func (a *App) emitState() {
	// One at a time, snapshot included: two pushes racing could otherwise
	// arrive the wrong way round and leave a screen on the older state.
	a.emitMu.Lock()
	defer a.emitMu.Unlock()
	st := a.snapshot()
	a.emit("state", st)
	// External controllers (the Stream Deck plugin) subscribe over the IPC
	// socket; pushing here means their keys track the HUD, the numpad, and
	// status polling without any extra plumbing at each call site.
	a.publishRemoteState()
	// Browsers get the same push. Only "state" is forwarded: the window
	// events (hud:fade-out and friends) describe the desktop window, and
	// replaying them would fade a phone screen to black when the desktop HUD
	// is dismissed.
	if a.webSrv != nil && a.webSrv.Running() {
		// Reuse the snapshot already taken above rather than locking again.
		a.webSrv.Publish("state", webStateFrom(st))
	}
}

// SetIPCServer hands the app the socket server so it can answer remote
// commands and push state. Safe before or after startup.
func (a *App) SetIPCServer(s *ipc.Server) {
	a.ipcSrv.Store(s)
	s.SetReplier(a.RemoteCommand)
}

func (a *App) ipcServer() *ipc.Server { return a.ipcSrv.Load() }

func (a *App) GetState() HUDState {
	return a.snapshot()
}

func (a *App) GetSlots() []SlotView {
	return a.snapshot().Slots
}

func (a *App) GetDevices() []govee.Device {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]govee.Device(nil), a.catalog...)
}

func (a *App) GetActivePool() []int {
	return a.snapshot().ActivePool
}

func (a *App) GetPaletteIndex() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.engine.Index
}

func (a *App) Discover() HUDState {
	a.refreshDevices()
	return a.snapshot()
}

func (a *App) PingActivity() {
	a.recordUserActivity()
}

// PingMotion records pointer motion. It must not abort an in-flight hide.
func (a *App) PingMotion() {
	a.mu.Lock()
	a.lastActivity = time.Now()
	a.mu.Unlock()
}

func (a *App) MarkUIReady() {
	a.mu.Lock()
	a.uiReady = true
	if a.shownAt.IsZero() {
		a.shownAt = time.Now()
	}
	a.mu.Unlock()
}

func (a *App) noteShow() {
	a.mu.Lock()
	a.lastActivity = time.Now()
	a.hideGen++
	a.shownAt = time.Now()
	a.mu.Unlock()
}

func (a *App) recordUserActivity() {
	a.mu.Lock()
	a.lastActivity = time.Now()
	a.mu.Unlock()
}

func (a *App) ToggleSlot(n int) error {
	if n < 1 || n > 9 {
		return fmt.Errorf("slot must be 1-9")
	}
	a.recordUserActivity()
	a.mu.Lock()
	if n > len(a.slots) {
		a.mu.Unlock()
		return fmt.Errorf("slot %d is unmapped", n)
	}
	id := a.slots[n-1].DeviceID
	if id == "" {
		a.mu.Unlock()
		return fmt.Errorf("slot %d is unmapped", n)
	}
	if a.pool == nil {
		a.pool = map[int]bool{}
	}
	if a.pool[n] {
		// Snapshot first: if this is the last lit pad, the scene about to go
		// dark is what a recall should bring back.
		a.rememberPoolLocked()
		delete(a.pool, n)
	} else {
		a.pool[n] = true
	}
	active := a.pool[n]
	ip, model, label := a.slotLinkLocked(n)
	if ip != "" && ip != a.slots[n-1].IP {
		log.Printf("pad %d %s using live address %s (slot had %s)", n, label, ip, a.slots[n-1].IP)
		a.slots[n-1].IP = ip
		if model != "" {
			a.slots[n-1].Model = model
		}
	}
	bright := ignitedBrightness(ignitedBrightness(a.brightness) * a.slots[n-1].EffectiveTrim() / 100)
	if a.slotTouched == nil {
		a.slotTouched = map[int]time.Time{}
	}
	a.slotTouched[n] = time.Now()
	a.mu.Unlock()
	log.Printf("pad %d %s ignite=%v ip=%q model=%q", n, label, active, ip, model)
	if ip != "" && model != "" {
		govee.Remember(ip, model)
	}
	if govee.IsBLE(ip) {
		a.ble.Scan()
	}
	if active && ip != "" {
		// Bring the lamp up at the level the slider is already showing, rather
		// than whatever brightness it happened to retain. Brightness is sent
		// after turn so the device is awake to receive it. A slider at the
		// bottom means "dimmest", not "off": only key 0 powers lights down.
		_ = sendTurn(ip, true)
		_ = govee.SendBrightness(ip, bright)
		// The pool changed, so the pump's "same value, skip it" shortcut no
		// longer reflects reality: a newly ignited lamp still needs the next
		// slider move even if the percentage has not changed.
		a.mu.Lock()
		a.lastSentBright = -1
		a.mu.Unlock()
		// Paint the whole pool from the current palette so the new lamp comes
		// up in palette colors and the group re-spreads to stay complementary.
		a.applyPaletteToPool()
		if govee.HasFrontLight(model) {
			a.applyBarScene(false)
		}
	} else if !active && ip != "" {
		// Un-igniting a pad must actually extinguish the lamp; dropping it from
		// the pool only stops future slider updates reaching it.
		a.turnOff(ip)
	} else if ip == "" {
		log.Printf("pad %d %s has no address — cannot send power", n, label)
	}
	a.emitState()
	a.emit("slot:toggle", n)
	return nil
}

// AllOff turns off every light currently in the active pool and empties the
// pool. Bound to key 0 / numpad 0. Devices without a LAN IP are skipped, the
// same as every other control path.
// ToggleAll switches every bound light off, or — when nothing is lit — brings
// them all back on at the current slider level and palette. Key 0 and the
// Stream Deck "All Lights" action both land here.
func (a *App) ToggleAll() HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("toggle all recovered: %v", r)
		}
	}()
	a.mu.Lock()
	anyLit := len(a.pool) > 0
	a.mu.Unlock()
	if anyLit {
		return a.AllOff()
	}
	return a.AllOn()
}

// AllOn ignites every bound light, matching what pressing each pad would do:
// power on, brightness at the slider level, then the palette spread across the
// group so no two lamps come up identical.
func (a *App) AllOn() HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("all on recovered: %v", r)
		}
	}()
	a.recordUserActivity()
	a.mu.Lock()
	if a.pool == nil {
		a.pool = map[int]bool{}
	}
	if a.slotTouched == nil {
		a.slotTouched = map[int]time.Time{}
	}
	now := time.Now()
	type target struct {
		n, trim int
		ip      string
	}
	var targets []target
	limit := len(a.slots)
	if limit > 9 {
		limit = 9
	}
	for n := 1; n <= limit; n++ {
		s := a.slots[n-1]
		ip, model, _ := a.slotLinkLocked(n)
		if s.DeviceID == "" || ip == "" {
			continue
		}
		if model != "" {
			govee.Remember(ip, model)
		}
		a.pool[n] = true
		a.slotTouched[n] = now
		targets = append(targets, target{n: n, trim: s.EffectiveTrim(), ip: ip})
	}
	bright := ignitedBrightness(a.brightness)
	// The pool changed, so the pump's "same value, skip it" shortcut no longer
	// reflects reality.
	a.lastSentBright = -1
	a.mu.Unlock()

	for _, t := range targets {
		// Trimmed, as ToggleSlot does, so a dimmed pad does not flash at the
		// full slider level until the palette paint reasserts its share.
		_ = sendTurn(t.ip, true)
		_ = govee.SendBrightness(t.ip, ignitedBrightness(bright*t.trim/100))
	}
	a.applyPaletteToPool()
	a.applyBarScene(false)
	a.emitState()
	a.emit("pool:allon")
	return a.snapshot()
}

// turnOff switches lamps off once any paint under way has finished. A colour
// write powers a lamp on, so a paint still part-way through its ramp would
// light a lamp straight back up. The caller has already taken the lamps out of
// the pool, so a paint that starts later leaves them alone.
func (a *App) turnOff(ips ...string) {
	a.paintMu.Lock()
	defer a.paintMu.Unlock()
	for _, ip := range ips {
		_ = sendTurn(ip, false)
	}
}

func (a *App) AllOff() HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("all off recovered: %v", r)
		}
	}()
	a.recordUserActivity()
	a.mu.Lock()
	// Turning everything off ends the animation; otherwise it would keep
	// writing colours to lamps the user just switched off.
	a.dancing = false
	a.danceGen++
	ips := a.poolIPsLocked()
	if a.slotTouched == nil {
		a.slotTouched = map[int]time.Time{}
	}
	now := time.Now()
	for n := range a.pool {
		a.slotTouched[n] = now
	}
	a.rememberPoolLocked()
	a.pool = map[int]bool{}
	// Keep the pump's idea of what was last sent in step with reality, so the
	// next slider move re-issues turn:on instead of assuming the lights are lit.
	a.lastSentBright = 0
	a.mu.Unlock()

	a.turnOff(ips...)
	a.emitState()
	a.emit("pool:alloff")
	return a.snapshot()
}

// rememberPoolLocked snapshots the lit pads before they are extinguished, so
// RECALL_TOGGLE can restore the same scene. Called while a.mu is held, and
// only when something is actually lit: turning off an already-dark room must
// not overwrite the memory with an empty set.
func (a *App) rememberPoolLocked() {
	if len(a.pool) == 0 {
		return
	}
	last := make(map[int]bool, len(a.pool))
	for n := range a.pool {
		last[n] = true
	}
	a.lastPool = last
}

// RecallToggle turns off whatever is lit, or — when the room is dark — brings
// back exactly the pads that were on last time, rather than every bound light.
// This is the Stream Deck status key's press action.
func (a *App) RecallToggle() HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("recall toggle recovered: %v", r)
		}
	}()
	a.mu.Lock()
	lit := len(a.pool) > 0
	want := make([]int, 0, len(a.lastPool))
	for n := range a.lastPool {
		want = append(want, n)
	}
	a.mu.Unlock()

	if lit {
		return a.AllOff()
	}
	if len(want) == 0 {
		// Nothing remembered — a first run, or the app restarted. Falling back
		// to every light is friendlier than a key that does nothing.
		return a.AllOn()
	}
	sort.Ints(want)
	for _, n := range want {
		// ToggleSlot is the only ignite path; guard it so a pad that somehow
		// came on in between is not flipped straight back off.
		a.mu.Lock()
		on := a.pool[n]
		a.mu.Unlock()
		if on {
			continue
		}
		if err := a.ToggleSlot(n); err != nil {
			log.Printf("recall pad %d: %v", n, err)
		}
	}
	return a.snapshot()
}

func clampBrightness(percent int) int {
	if percent < 0 {
		return 0
	}
	if percent > 100 {
		return 100
	}
	return percent
}

// ignitedBrightness is the value written to a lamp that is already on.
// Govee treats brightness 0 as power-off (LAN value 0 and BLE 0x33 0x04 0x00),
// so a fader at the bottom must still send 1%. Off is power packets only.
func ignitedBrightness(percent int) int {
	percent = clampBrightness(percent)
	if percent < 1 {
		return 1
	}
	return percent
}

// normalizeReportedBrightness maps a Govee status brightness onto 0–100.
// LAN firmware usually reports 1–100; some replies use the 0–255 BLE scale,
// and treating 235 as a percent would clamp the slider to 92 after a poll.
// sliderFromReported is the slider position a lamp's reported level stands
// for. A trimmed lamp runs below the slider on purpose, so its own level read
// back as the slider would pull the slider down by the trim on every poll, and
// the next send would dim the lamp further. A level within a step of what the
// slider already gives the lamp is that send coming back and leaves the slider
// be; anything else was set elsewhere and is scaled back up by the trim.
func sliderFromReported(reported, slider, trim int) int {
	if trim <= 0 || trim > config.MaxTrim {
		trim = 100
	}
	expected := ignitedBrightness(ignitedBrightness(slider) * trim / 100)
	if d := reported - expected; d >= -1 && d <= 1 {
		return slider
	}
	if trim > 100 && reported >= 100 {
		// A boosted lamp tops out at full well before the slider does, so full
		// says nothing about where the slider is.
		return slider
	}
	return clampBrightness((reported*100 + trim/2) / trim)
}

func normalizeReportedBrightness(v int) int {
	if v > 100 {
		return clampBrightness((v*100 + 127) / 255)
	}
	return clampBrightness(v)
}

func (a *App) SetBrightness(percent int) {
	a.applyBrightness(percent)
}

func (a *App) applyBrightness(percent int) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("brightness recovered: %v", r)
		}
	}()
	percent = clampBrightness(percent)
	a.mu.Lock()
	a.brightness = percent
	a.lastBrightTouch = time.Now()
	// The slider is absolute: it puts every lamp at its level, so a lamp set
	// above or below the room by a dial comes back in line with the rest.
	cleared := false
	for i := range a.slots {
		if a.slots[i].Trim != 0 {
			a.slots[i].Trim = 0
			cleared = true
			// The pump skips lamps when the slider lands where it already was;
			// this one still has to come back to it.
			a.markTrimLocked(i + 1)
		}
	}
	// Under the lock, with brightness: the pump copies one onto the other.
	a.pendingBright.Store(int32(percent))
	a.mu.Unlock()
	if cleared {
		a.saveSlots()
	}
	select {
	case a.brightKick <- struct{}{}:
	default:
	}
	a.scheduleStateEmit()
}

// markTrimLocked has the pump send pad n's lamp its level even when the slider
// has not moved. Caller holds a.mu.
func (a *App) markTrimLocked(n int) {
	ip, _, _ := a.slotLinkLocked(n)
	if ip == "" {
		return
	}
	if a.trimDirty == nil {
		a.trimDirty = map[string]bool{}
	}
	a.trimDirty[ip] = true
}

func (a *App) brightnessPump() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("brightness pump recovered: %v", r)
		}
	}()
	for {
		select {
		case <-a.stop:
			return
		case <-a.brightKick:
		}
		// Coalesce a burst of slider events into one send.
		time.Sleep(brightCoalesce)
	drain:
		for {
			select {
			case <-a.brightKick:
			default:
				break drain
			}
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("brightness apply recovered: %v", r)
				}
			}()
			a.mu.Lock()
			ui := clampBrightness(int(a.pendingBright.Load()))
			wire := ignitedBrightness(ui)
			a.brightness = ui
			// Slider / MIDI CC counts as activity here (after coalesce), never
			// from the CoreMIDI callback, and never as a show/hide.
			a.lastActivity = time.Now()
			dests := a.poolDestsLocked()
			wasOff := a.lastSentBright == 0
			sliderMoved := a.lastSentBright != wire
			trimmed := a.trimDirty
			// Store the ignited value, never 0: lastSentBright==0 means AllOff,
			// not "user parked the fader at the bottom".
			a.lastSentBright = wire
			a.trimDirty = nil
			a.mu.Unlock()
			if !sliderMoved {
				// Only a trim changed: that lamp alone takes the new level.
				only := dests[:0]
				for _, d := range dests {
					if trimmed[d.IP] {
						only = append(only, d)
					}
				}
				dests = only
			}
			if len(dests) == 0 {
				return
			}
			// Dim only. Never SendTurn(false) and never paint RGB 0,0,0 —
			// those are extinguish / palette paths, not fader motion.
			targets := make(map[string]int, len(dests))
			for _, d := range dests {
				targets[d.IP] = ignitedBrightness(wire * d.Trim / 100)
			}
			sendPoolBrightness(targets, wasOff)
		}()
		// Hard floor between LAN writes, so a fast slide cannot flood the
		// devices. A value arriving during this window is not lost: it stays
		// in pendingBright and the next loop picks up the latest one.
		time.Sleep(brightMinInterval)
	}
}

// applyPaletteToPool paints every pooled lamp with the current palette's
// spread. Skipped while the dance animation owns the colors.
func (a *App) applyPaletteToPool() {
	a.mu.Lock()
	dancing := a.dancing
	warm := a.warmMode
	a.mu.Unlock()
	if dancing {
		// The fade leaves lamps with their own colour alone, so a lamp lit
		// mid-fade still needs its colour from here.
		a.paintOwnLamps(false)
		return
	}
	if warm {
		a.paintWarmness(true)
		return
	}
	a.paintScene(false)
}

// paintScene writes the current palette across the pool.
//
// Single mode: every lamp gets the same centre swatch.
// Gradient mode: complementary/adjacent swatches are spread across devices
// (that's the room-level scene). RGBIC strips and Lyra floor lamps (H6072)
// also get a zone ramp; classic bulbs such as H6001 take a solid colour.
//
// turnOn re-ignites each lamp first. Cycling the palette does that (the lamp
// may have been switched off at the wall).
func (a *App) paintScene(turnOn bool) {
	a.paintSceneOnly(turnOn, nil)
}

// beginPaint takes the paint lock. For a whole-room paint it reports false
// when a newer whole-room paint has been asked for since, which will paint the
// state as it now stands, and otherwise folds in any turn-on it skipped. The
// caller defers a.paintMu.Unlock() when ok.
func (a *App) beginPaint(turnOn, whole bool) (bool, bool) {
	var seq uint64
	if whole {
		seq = a.paintSeq.Add(1)
		if turnOn {
			a.paintOn.Store(true)
		}
	}
	a.paintMu.Lock()
	if whole {
		if a.paintSeq.Load() != seq {
			a.paintMu.Unlock()
			return turnOn, false
		}
		if a.paintOn.Swap(false) {
			turnOn = true
		}
	}
	return turnOn, true
}

// repaintReconnected gives a Bluetooth lamp the room's colour again when its
// link comes back: whatever was sent while it was out of reach was dropped, so
// a lamp that dropped and rejoined would otherwise keep its old colour.
func (a *App) repaintReconnected(addr string) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("ble repaint recovered: %v", r)
		}
	}()
	// Let the worker finish its handshake and the first keep-alive.
	time.Sleep(700 * time.Millisecond)
	a.mu.Lock()
	dancing := a.dancing
	a.mu.Unlock()
	match := func(d lampDest) bool { return strings.EqualFold(d.IP, addr) }
	if dancing {
		// The fade repaints the room's lamps on its next step.
		a.paintOwnOnly(match)
		return
	}
	a.paintSceneOnly(false, match)
}

// paintOwnOnly repaints the pooled lamps that show a colour of their own and
// that only accepts. The fade leaves those lamps alone, so whatever disturbs
// one while it runs has to hand its colour back itself.
func (a *App) paintOwnOnly(only func(lampDest) bool) {
	if _, ok := a.beginPaint(false, false); !ok {
		return
	}
	defer a.paintMu.Unlock()
	a.mu.Lock()
	dests := a.poolDestsLocked()
	a.mu.Unlock()
	for _, d := range dests {
		if d.Own != nil && (only == nil || only(d)) {
			a.paintOwn(d, false)
		}
	}
}

// paintSceneOnly is paintScene narrowed to the lamps only accepts, each still
// taking the swatch its place in the pool gives it. nil paints every lamp.
func (a *App) paintSceneOnly(turnOn bool, only func(lampDest) bool) {
	turnOn, ok := a.beginPaint(turnOn, only == nil)
	if !ok {
		return
	}
	defer a.paintMu.Unlock()
	a.mu.Lock()
	warm := a.warmMode
	a.mu.Unlock()
	if warm {
		a.paintWarmnessBody(turnOn, only)
		return
	}
	a.mu.Lock()
	all := a.poolDestsLocked()
	// Lamps with their own colour sit out of the room's spread, so the rest
	// still share the palette between them.
	var dests, own []lampDest
	for _, d := range all {
		if d.Own != nil {
			own = append(own, d)
		} else {
			dests = append(dests, d)
		}
	}
	grad := a.gradient
	pal := a.engine.Palette()
	swatches := a.engine.SceneColors(len(dests), grad)
	brightness := ignitedBrightness(a.brightness)
	_, hold := a.barSceneLocked()
	prev := map[string]color.RGBK{}
	for k, v := range a.lastColor {
		prev[k] = v
	}
	// A palette repaint moves every lamp into a colour mode, so the pump's
	// "same value, skip it" shortcut no longer reflects what the lamps are
	// actually showing — the next slider move must reach them.
	a.lastSentBright = -1
	a.mu.Unlock()
	for _, d := range own {
		if only == nil || only(d) {
			a.paintOwn(d, turnOn)
		}
	}
	if len(dests) == 0 || len(swatches) == 0 {
		return
	}

	// Some BLE RGBIC controllers retain a separate level per colour mode, so a
	// lamp painted into manual/segment colour adopts whatever brightness it had
	// stored for that mode rather than the one on the slider. Reassert it after
	// the colour, exactly as paintWarmness does, or a slider already sitting at
	// 100% never gets re-sent and the lamp stays dim. Every exit from the paint
	// loop below has to pass through here.
	reassertLevel := func(d lampDest) {
		level := brightness
		if d.Trim > 0 {
			level = ignitedBrightness(brightness * d.Trim / 100)
		}
		_ = govee.SendBrightness(d.IP, level)
		a.reassertFrontLevel(d)
	}

	const steps = 4
	type ramp struct {
		d        lampDest
		from, to color.RGBK
		rgbOnly  bool
	}
	var ramps []ramp
	next := make([]color.RGBK, len(dests))
	painted := make([]bool, len(dests))
	for i, d := range dests {
		if only != nil && !only(d) {
			continue
		}
		// A lamp playing a Govee scene keeps it; applyBarScene owns its colour.
		if hold && govee.HasFrontLight(d.Model) {
			if turnOn {
				_ = govee.SendTurn(d.IP, true)
			}
			continue
		}
		painted[i] = true
		c := swatches[0]
		if i < len(swatches) {
			c = swatches[i]
		}
		// Gradient scenes must travel as RGB. Sending colorTemInKelvin>0 makes
		// Govee ignore RGB and light the white diodes — a pool of Warm Whites
		// then looks like one colour.
		//
		// A front light is all the white a lamp like the H2800 has, and
		// SetFrontWarmth owns it: a palette's Kelvin would overwrite the
		// temperature chosen there, so these lamps take RGB as well.
		rgbOnly := grad || govee.HasFrontLight(d.Model)
		if rgbOnly {
			c.Kelvin = 0
		}
		if turnOn {
			_ = govee.SendTurn(d.IP, true)
		}
		if grad && govee.SupportsSegments(d.Model) {
			ramp := pal.Gradient(i, govee.GradientBands)
			_ = govee.SendGradient(d.IP, ramp)
			// Record what the lamp was actually told, not the single-mode
			// swatch it never received. Caching the wrong colour makes the
			// next paint mis-judge its starting point: on a Kelvin palette
			// the equality check below would see a stale Kelvin and lerp
			// from a temperature the lamp is not showing, so the white
			// diodes never come back and the pool stays dim.
			if len(ramp) > 0 {
				next[i] = ramp[len(ramp)/2]
			} else {
				next[i] = c
			}
			reassertLevel(d)
			continue
		}
		next[i] = c
		from, ok := prev[d.IP]
		if !ok || (from.R == c.R && from.G == c.G && from.B == c.B && from.Kelvin == c.Kelvin) {
			_ = govee.SendColor(d.IP, c.R, c.G, c.B, c.Kelvin)
			reassertLevel(d)
			continue
		}
		ramps = append(ramps, ramp{d: d, from: from, to: c, rgbOnly: rgbOnly})
	}
	// The ramps run side by side: every lamp takes step s before any takes
	// step s+1. One lamp after another made the room change as a ripple and
	// held the caller for 30ms × 3 per lamp.
	for s := 1; s <= steps && len(ramps) > 0; s++ {
		for _, r := range ramps {
			mix := color.Lerp(r.from, r.to, float64(s)/float64(steps))
			k := mix.Kelvin
			if r.rgbOnly {
				k = 0
			}
			// Lerp only blends Kelvin when both ends carry one, so a ramp
			// that starts from an RGB-only colour would end RGB-only too and
			// leave a white-capable lamp dim. The last step is the target:
			// send it exactly, temperature included.
			if s == steps {
				k = r.to.Kelvin
			}
			_ = govee.SendColor(r.d.IP, mix.R, mix.G, mix.B, k)
		}
		if s < steps {
			time.Sleep(30 * time.Millisecond)
		}
	}
	for _, r := range ramps {
		reassertLevel(r.d)
	}
	a.mu.Lock()
	if a.lastColor == nil {
		a.lastColor = map[string]color.RGBK{}
	}
	for i, d := range dests {
		if painted[i] {
			a.lastColor[d.IP] = next[i]
		}
	}
	a.mu.Unlock()
}

// ToggleGradient switches between a single colour for the whole pool and a
// complementary spread across devices, then repaints so the change is visible
// at once. Bound to `/` (slash / numpad divide). Persisted in config.json.
func (a *App) ToggleGradient() HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("gradient toggle recovered: %v", r)
		}
	}()
	a.recordUserActivity()
	a.releaseOwnColors()
	a.mu.Lock()
	a.gradient = !a.gradient
	on := a.gradient
	dancing := a.dancing
	s := a.settings
	s.Gradient = on
	a.settings = s
	a.mu.Unlock()
	a.saveSettingsNow()

	// While dancing, the animation loop owns the colours and will pick the new
	// style up on its next tick; repainting here would only fight it.
	if !dancing {
		a.paintScene(true)
	}
	a.emitState()
	a.emit("gradient:toggle", on)
	return a.snapshot()
}

func (a *App) CycleColor(direction int) HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("color cycle recovered: %v", r)
		}
	}()
	if direction == 0 {
		direction = 1
	}
	a.recordUserActivity()
	a.releaseOwnColors()
	a.mu.Lock()
	if a.warmMode {
		// Positive palette movement means more warmth: step down in Kelvin.
		a.warmness = clampWarmness(a.warmness - direction*100)
		s := a.settings
		s.Warmness = a.warmness
		a.settings = s
		a.mu.Unlock()
		a.saveSettingsNow()
		a.paintWarmness(true)
		a.emitState()
		return a.snapshot()
	}
	pal := a.engine.Cycle(direction)
	a.settings.Palette = pal.Name
	a.mu.Unlock()
	a.saveSettingsSoon()
	a.paintScene(true)
	a.emitState()
	a.emit("color:cycle", pal.Name)
	return a.snapshot()
}

// ToggleWarmMode switches between Lightwave palettes and one adjustable white
// temperature. Palette selections remain available when switched back.
func (a *App) ToggleWarmMode() HUDState {
	a.recordUserActivity()
	a.releaseOwnColors()
	a.mu.Lock()
	a.warmMode = !a.warmMode
	if a.warmMode {
		a.dancing = false
		a.danceGen++
	}
	s := a.settings
	s.WarmMode = a.warmMode
	s.Warmness = a.warmness
	a.settings = s
	warm := a.warmMode
	a.mu.Unlock()
	a.saveSettingsNow()
	if warm {
		a.paintWarmness(true)
	} else {
		a.sendFrontWarmth()
		a.applyBarScene(false)
		a.paintScene(true)
	}
	a.emitState()
	return a.snapshot()
}

// Colour modes as controllers name them. Palette and Solid are the two
// patterns of LightWave mode (gradient on or off); Warmness is one white.
const (
	ModeWarmness = "warmness"
	ModePalette  = "palette"
	ModeSolid    = "solid"
)

var colorModes = []string{ModeWarmness, ModePalette, ModeSolid}

// colorModeLocked reports the current mode. Caller holds a.mu.
func (a *App) colorModeLocked() string {
	switch {
	case a.warmMode:
		return ModeWarmness
	case a.gradient:
		return ModePalette
	}
	return ModeSolid
}

// StepColorMode moves through Warmness -> Palette -> Solid and round again.
func (a *App) StepColorMode(direction int) HUDState {
	a.mu.Lock()
	cur := a.colorModeLocked()
	a.mu.Unlock()
	i := 0
	for j, m := range colorModes {
		if m == cur {
			i = j
		}
	}
	n := len(colorModes)
	return a.SetColorMode(colorModes[((i+direction)%n+n)%n])
}

// SetColorMode switches straight to one mode with a single repaint, where
// toggling warm mode and then the gradient would paint the room twice.
func (a *App) SetColorMode(mode string) HUDState {
	a.recordUserActivity()
	released := a.releaseOwnColors()
	a.mu.Lock()
	warm := mode == ModeWarmness
	grad := a.gradient
	if !warm {
		grad = mode == ModePalette
	}
	if warm == a.warmMode && grad == a.gradient && !released {
		a.mu.Unlock()
		return a.snapshot()
	}
	leftWarm := a.warmMode && !warm
	a.warmMode, a.gradient = warm, grad
	if warm {
		a.dancing = false
		a.danceGen++
	}
	dancing := a.dancing
	s := a.settings
	s.WarmMode, s.Gradient, s.Warmness = warm, grad, a.warmness
	a.settings = s
	a.mu.Unlock()
	a.saveSettingsNow()
	// While dancing, the animation loop owns the colours and picks the new
	// pattern up on its next tick.
	if leftWarm {
		a.sendFrontWarmth()
		a.applyBarScene(false)
	}
	if !dancing {
		a.paintScene(true)
	}
	a.emitState()
	return a.snapshot()
}

// SetWarmness sets a native white temperature in Kelvin.
func (a *App) SetWarmness(kelvin int) HUDState {
	a.recordUserActivity()
	a.releaseOwnColors()
	a.mu.Lock()
	a.warmness = clampWarmness(kelvin)
	s := a.settings
	s.Warmness = a.warmness
	a.settings = s
	a.mu.Unlock()
	a.saveSettingsSoon()
	a.warmPace.kick(frontWarmthEvery, func() { a.paintWarmness(true) })
	a.emitState()
	return a.snapshot()
}

// SetFrontWarmth sets the white temperature of front lights, in Kelvin,
// whatever colour mode the rest of the lamp is in.
func (a *App) SetFrontWarmth(kelvin int) HUDState {
	a.recordUserActivity()
	a.mu.Lock()
	a.frontWarmth = clampFrontWarmth(kelvin)
	s := a.settings
	s.FrontWarmth = a.frontWarmth
	a.settings = s
	_, scene := a.barSceneLocked()
	a.mu.Unlock()
	a.saveSettingsSoon()
	if scene {
		// The Kelvin write whitens the back light as well and stops its scene.
		// The front light follows the dial as it turns; the scene, a burst of
		// frames, is started again once, after the dial rests.
		a.sendFrontWarmthThrottled()
		a.restartSceneAtRest()
	} else {
		a.frontPace.kick(frontWarmthEvery, a.paintFrontWarmth)
	}
	a.emitState()
	return a.snapshot()
}

// restartSceneAtRest starts the bar's scene again once the front light's
// controls have been still for barSceneSettle.
func (a *App) restartSceneAtRest() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.frontSceneTimer == nil {
		a.frontSceneTimer = time.AfterFunc(barSceneSettle, func() { a.applyBarScene(false) })
		return
	}
	a.frontSceneTimer.Reset(barSceneSettle)
}

// SetFrontLevel sets how bright front lights are, 1 to 100 percent, without
// touching the rest of the lamp. The main slider still dims the whole lamp.
func (a *App) SetFrontLevel(percent int) HUDState {
	a.recordUserActivity()
	a.mu.Lock()
	a.frontLevel = max(1, min(100, percent))
	a.settings.FrontLevel = a.frontLevel
	_, scene := a.barSceneLocked()
	a.mu.Unlock()
	a.saveSettingsSoon()
	a.levelPace.kick(frontWarmthEvery, a.sendFrontLevel)
	if scene {
		// The write ends a scene on the back light, as a Kelvin write does.
		a.restartSceneAtRest()
	}
	a.emitState()
	return a.snapshot()
}

// sendFrontLevel writes the front light's level to every pooled lamp.
func (a *App) sendFrontLevel() {
	a.mu.Lock()
	dests := a.poolDestsLocked()
	a.mu.Unlock()
	for _, d := range dests {
		a.reassertFrontLevel(d)
	}
}

// reassertFrontLevel writes the front light's level to d. A whole-lamp colour
// or Kelvin write reaches the front light too, so every paint follows with
// this. It does nothing on a lamp without a front light, or before a level has
// been chosen.
func (a *App) reassertFrontLevel(d lampDest) {
	if !govee.HasFrontLight(d.Model) {
		return
	}
	a.mu.Lock()
	level := a.frontLevel
	a.mu.Unlock()
	if level > 0 {
		_ = govee.SendFrontLevel(d.IP, level)
	}
}

// shownFrontLevel is the level a control shows: full until one is chosen.
func shownFrontLevel(level int) int {
	if level < 1 || level > 100 {
		return 100
	}
	return level
}

// paintFrontWarmth brings the front lights to frontWarmth outside a scene.
// SetFrontWarmth paces it, so it reads the mode afresh each time it runs.
func (a *App) paintFrontWarmth() {
	a.mu.Lock()
	warm, dancing := a.warmMode, a.dancing
	_, scene := a.barSceneLocked()
	a.mu.Unlock()
	frontOnly := func(d lampDest) bool { return govee.HasFrontLight(d.Model) }
	switch {
	case scene:
		// A scene was chosen since; its own path owns the bar now.
	case warm:
		// In Warmness mode the bar's whole lamp takes this temperature, so it
		// alone is repainted; the rest of the room keeps the main warmth.
		a.paintWarmnessOnly(false, frontOnly)
	default:
		a.sendFrontWarmth()
		// The Kelvin write can take the colour LEDs to white along with the
		// front light, so hand them their colour back. The fade repaints on
		// its own next tick, but not a lamp with a colour of its own.
		if dancing {
			a.paintOwnOnly(frontOnly)
		} else {
			a.paintSceneOnly(false, frontOnly)
		}
	}
}

// frontWarmthEvery spaces front-light writes while a dial turns, as
// brightMinInterval does for the slider. It must stay under barSceneSettle so
// the last temperature lands before the scene starts again.
const frontWarmthEvery = 100 * time.Millisecond

// sendFrontWarmthThrottled writes the front-light temperature now, or, inside
// frontWarmthEvery of the last write, once when the interval ends. Values in
// between are skipped: the delayed write sends whatever is latest by then.
func (a *App) sendFrontWarmthThrottled() {
	a.mu.Lock()
	wait := frontWarmthEvery - time.Since(a.frontSentAt)
	if wait <= 0 {
		a.frontSentAt = time.Now()
		a.mu.Unlock()
		a.sendFrontWarmth()
		return
	}
	if a.frontPending {
		a.mu.Unlock()
		return
	}
	a.frontPending = true
	a.mu.Unlock()
	time.AfterFunc(wait, func() {
		a.mu.Lock()
		a.frontPending = false
		a.frontSentAt = time.Now()
		a.mu.Unlock()
		a.sendFrontWarmth()
	})
}

// sendFrontWarmth writes the front-light temperature to every pooled lamp
// that has a front light. The write also stops a scene on the back light;
// callers that keep one going start it again with applyBarScene.
func (a *App) sendFrontWarmth() {
	a.mu.Lock()
	dests := a.poolDestsLocked()
	k := clampFrontWarmth(a.frontWarmth)
	a.mu.Unlock()
	for _, d := range dests {
		if govee.HasFrontLight(d.Model) {
			_ = govee.SendFrontWarmth(d.IP, k)
			a.reassertFrontLevel(d)
		}
	}
}

// frontLightPooledLocked reports whether a pooled lamp has a front light.
// Caller holds a.mu.
func (a *App) frontLightPooledLocked() bool {
	for _, d := range a.poolDestsLocked() {
		if govee.HasFrontLight(d.Model) {
			return true
		}
	}
	return false
}

func clampFrontWarmth(k int) int {
	if k < config.MinFrontWarmth {
		return config.MinFrontWarmth
	}
	if k > config.MaxFrontWarmth {
		return config.MaxFrontWarmth
	}
	return k
}

func clampWarmness(k int) int {
	if k < config.MinWarmness {
		return config.MinWarmness
	}
	if k > config.MaxWarmness {
		return config.MaxWarmness
	}
	return k
}

func warmRGB(k int) color.RGBK {
	// Bluetooth H6072s receive RGB rather than a native Kelvin opcode. This
	// established colour-temperature curve keeps the lamp's output near its
	// maximum at cool white (6000K is 255/246/237), unlike our old hand-picked
	// swatch whose 232 red channel made the lamp visibly dim at full brightness.
	t := float64(clampWarmness(k)) / 100
	var r, g, b float64
	if t <= 66 {
		r = 255
		g = 99.4708025861*math.Log(t) - 161.1195681661
		if t <= 19 {
			b = 0
		} else {
			b = 138.5177312231*math.Log(t-10) - 305.0447927307
		}
	} else {
		r = 329.698727446 * math.Pow(t-60, -0.1332047592)
		g = 288.1221695283 * math.Pow(t-60, -0.0755148492)
		b = 255
	}
	channel := func(v float64) int {
		return max(0, min(255, int(math.Round(v))))
	}
	return color.RGBK{R: channel(r), G: channel(g), B: channel(b), Kelvin: k}
}

func (a *App) paintWarmness(turnOn bool) {
	a.paintWarmnessOnly(turnOn, nil)
}

// paintWarmnessOnly is paintWarmness narrowed to the lamps only accepts. nil
// paints every lamp.
//
// Lamps with a front light take frontWarmth rather than the main warmth: the
// monitor bar keeps its own temperature, set from its own dial.
func (a *App) paintWarmnessOnly(turnOn bool, only func(lampDest) bool) {
	turnOn, ok := a.beginPaint(turnOn, only == nil)
	if !ok {
		return
	}
	defer a.paintMu.Unlock()
	a.paintWarmnessBody(turnOn, only)
}

// paintWarmnessBody is paintWarmnessOnly with the paint lock already held.
func (a *App) paintWarmnessBody(turnOn bool, only func(lampDest) bool) {
	a.mu.Lock()
	dests := a.poolDestsLocked()
	room := warmRGB(a.warmness)
	front := warmRGB(clampFrontWarmth(a.frontWarmth))
	brightness := ignitedBrightness(a.brightness)
	_, hold := a.barSceneLocked()
	a.mu.Unlock()
	for _, d := range dests {
		if only != nil && !only(d) {
			continue
		}
		if d.Own != nil {
			a.paintOwn(d, turnOn)
			continue
		}
		if turnOn {
			_ = govee.SendTurn(d.IP, true)
		}
		if hold && govee.HasFrontLight(d.Model) {
			continue
		}
		c := room
		if govee.HasFrontLight(d.Model) {
			c = front
		}
		_ = govee.SendColor(d.IP, c.R, c.G, c.B, c.Kelvin)
		// Some BLE RGBIC controllers retain a separate level per colour mode.
		// Reassert brightness after switching into manual/segment colour so a
		// 100% slider really finishes with the device's brightness at 100%.
		level := brightness
		if d.Trim > 0 {
			level = ignitedBrightness(brightness * d.Trim / 100)
		}
		_ = govee.SendBrightness(d.IP, level)
		a.reassertFrontLevel(d)
	}
}

// The palette table is fixed at compile time, so snapshots can share one list
// instead of rebuilding it on every state push.
var paletteNames = color.Names()

// SetPalette jumps straight to palette index i, for the HUD dropdown and the
// Stream Deck's direct-select keys. Out-of-range indexes wrap, matching how
// Cycle treats the table as a ring.
func (a *App) SetPalette(index int) HUDState {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("palette select recovered: %v", r)
		}
	}()
	a.recordUserActivity()
	a.releaseOwnColors()
	a.mu.Lock()
	n := len(color.Palettes)
	a.engine.Index = ((index % n) + n) % n
	pal := a.engine.Palette()
	a.settings.Palette = pal.Name
	a.mu.Unlock()
	a.saveSettingsSoon()
	a.paintScene(true)
	a.emitState()
	a.emit("color:cycle", pal.Name)
	return a.snapshot()
}

func (a *App) poolIPsLocked() []string {
	dests := a.poolDestsLocked()
	ips := make([]string, len(dests))
	for i, d := range dests {
		ips[i] = d.IP
	}
	return ips
}

type lampDest struct {
	IP    string
	Model string
	// Trim is this lamp's share of the brightness slider (100 = no trim).
	// See config.SlotBinding.Trim.
	Trim int
	// Own is the lamp's binding when it shows a colour of its own rather
	// than the room's, nil when it follows the room. See paintOwn.
	Own *config.SlotBinding
}

func (a *App) poolDestsLocked() []lampDest {
	out := make([]lampDest, 0, 9)
	if a.pool == nil {
		return out
	}
	limit := len(a.slots)
	if limit > 9 {
		limit = 9
	}
	for n := 1; n <= limit; n++ {
		if !a.pool[n] {
			continue
		}
		ip, model, _ := a.slotLinkLocked(n)
		if ip == "" {
			continue
		}
		govee.Remember(ip, model)
		d := lampDest{IP: ip, Model: model, Trim: a.slots[n-1].EffectiveTrim()}
		if s := a.slots[n-1]; s.OwnColor() {
			d.Own = &s
		}
		out = append(out, d)
	}
	return out
}

// slotLinkLocked returns the live control address for a pad. Catalog and BLE
// discovery can rewrite a stale CoreBluetooth UUID (H6001 C883 vs a dead
// identifier) without waiting for the user to re-save the map.
func (a *App) slotLinkLocked(n int) (ip, model, label string) {
	s := a.slots[n-1]
	ip = strings.TrimSpace(s.IP)
	model = s.Model
	label = s.Custom
	if label == "" {
		label = s.Name
	}
	for _, d := range a.catalog {
		if govee.NormalizeID(d.ID) == govee.NormalizeID(s.DeviceID) {
			if d.IP != "" {
				ip = d.IP
			}
			if model == "" && d.Model != "" {
				model = d.Model
			}
		}
		adv := d.AdvName
		if adv == "" {
			adv = d.Name
		}
		if d.IP != "" && govee.IsBLE(d.IP) && govee.BLEBindingMatch(d.Model, adv, s.Model, s.DeviceID, s.Name, s.Custom) {
			ip = d.IP
			if d.Model != "" {
				model = d.Model
			}
		}
	}
	return ip, model, label
}

func (a *App) OpenSetup() {
	a.OpenConfig()
}

func (a *App) OpenConfig() {
	a.mu.Lock()
	a.setupOpen = true
	configOpen.Store(true)
	a.discovering = true
	a.mu.Unlock()
	if a.ble != nil {
		a.ble.SetKeepScanning(true)
	}
	a.noteShow()
	a.sizeForMode(true)
	a.emitState()
	a.emit("hud:shown")
	go a.scanForConfig()
}

// scanForConfig keeps BLE discovery alive while the Lights tab is open.
// Govee's developer cloud often omits BLE-only bulbs (H6001); they only
// appear once CoreBluetooth hears them.
func (a *App) scanForConfig() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("config scan recovered: %v", r)
		}
	}()
	_ = a.udp.Scan()
	if a.ble != nil {
		a.ble.Scan()
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(2 * time.Second)
		a.mu.Lock()
		open := a.setupOpen
		a.mu.Unlock()
		if !open {
			break
		}
		if a.ble != nil {
			a.ble.Scan()
		}
		a.foldBLE()
		a.emitState()
	}
	a.mu.Lock()
	a.discovering = false
	a.mu.Unlock()
	a.emitState()
}

// MoveSlot relocates the binding on pad `from` to pad `to`. If the target pad
// already holds a light the two swap, so a drag can never silently discard a
// binding. Pool membership follows the lights to their new pads.
func (a *App) MoveSlot(from, to int) (HUDState, error) {
	if from < 1 || from > 9 || to < 1 || to > 9 {
		return a.snapshot(), fmt.Errorf("pads must be 1-9")
	}
	if from == to {
		return a.snapshot(), nil
	}
	a.mu.Lock()
	if a.slots[from-1].DeviceID == "" {
		st := a.snapshotLocked()
		a.mu.Unlock()
		return st, fmt.Errorf("pad %d is empty", from)
	}
	a.slots[from-1], a.slots[to-1] = a.slots[to-1], a.slots[from-1]
	a.slots[from-1].Slot = from
	a.slots[to-1].Slot = to
	if a.pool == nil {
		a.pool = map[int]bool{}
	}
	fromLit, toLit := a.pool[from], a.pool[to]
	delete(a.pool, from)
	delete(a.pool, to)
	if fromLit {
		a.pool[to] = true
	}
	if toLit && a.slots[from-1].DeviceID != "" {
		a.pool[from] = true
	}
	// Recall remembers pads too, and the lamps under them have just moved.
	if fromLast, toLast := a.lastPool[from], a.lastPool[to]; fromLast || toLast {
		delete(a.lastPool, from)
		delete(a.lastPool, to)
		if fromLast {
			a.lastPool[to] = true
		}
		if toLast && a.slots[from-1].DeviceID != "" {
			a.lastPool[from] = true
		}
	}
	a.mapDirty = true
	st := a.snapshotLocked()
	a.mu.Unlock()
	a.emitState()
	return st, nil
}

func (a *App) FillRemaining() HUDState {
	a.mu.Lock()
	used := map[string]bool{}
	for _, s := range a.slots {
		if s.DeviceID != "" {
			used[govee.NormalizeID(s.DeviceID)] = true
		}
	}
	unused := make([]govee.Device, 0)
	for _, d := range a.catalog {
		id := govee.NormalizeID(d.ID)
		if id == "" || used[id] {
			continue
		}
		unused = append(unused, d)
	}
	ui := 0
	for i := range a.slots {
		if a.slots[i].DeviceID != "" || ui >= len(unused) {
			continue
		}
		d := unused[ui]
		ui++
		a.slots[i].DeviceID = d.ID
		a.slots[i].Name = d.Name
		a.slots[i].Model = d.Model
		a.slots[i].IP = d.IP
		a.mapDirty = true
	}
	a.mu.Unlock()
	a.emitState()
	return a.snapshot()
}

// RenameSlot gives a pad a custom label. An empty name clears the rename and
// falls back to the discovered name. Persisted immediately: a rename is a
// deliberate edit, not part of the pad map the user still has to save.
func (a *App) RenameSlot(slot int, name string) (HUDState, error) {
	if slot < 1 || slot > 9 {
		return a.snapshot(), fmt.Errorf("slot must be 1-9")
	}
	name = strings.TrimSpace(name)
	if r := []rune(name); len(r) > 40 {
		name = string(r[:40])
	}
	a.mu.Lock()
	if slot > len(a.slots) || a.slots[slot-1].DeviceID == "" {
		st := a.snapshotLocked()
		a.mu.Unlock()
		return st, fmt.Errorf("pad %d has no light bound", slot)
	}
	a.slots[slot-1].Custom = name
	st := a.snapshotLocked()
	a.mu.Unlock()
	a.saveSlots()
	a.emitState()
	return st, nil
}

// SetSlotTrim sets a pad's brightness trim: that lamp always runs at percent
// of whatever the slider says, so it can read dimmer (or brighter) than the
// rest of the pool while a single fader still drives all of them together.
// percent <= 0 clears the trim — the pad goes back to tracking the slider
// exactly. Persisted immediately, like a rename.
func (a *App) SetSlotTrim(slot int, percent int) (HUDState, error) {
	if slot < 1 || slot > 9 {
		return a.snapshot(), fmt.Errorf("slot must be 1-9")
	}
	if percent < 0 {
		percent = 0
	}
	if percent > config.MaxTrim {
		percent = config.MaxTrim
	}
	a.mu.Lock()
	if slot > len(a.slots) || a.slots[slot-1].DeviceID == "" {
		st := a.snapshotLocked()
		a.mu.Unlock()
		return st, fmt.Errorf("pad %d has no light bound", slot)
	}
	a.slots[slot-1].Trim = percent
	a.markTrimLocked(slot)
	// A reply already on its way carries the lamp's old level. Read against the
	// new trim it would stand for some other slider position, and the whole
	// room would jump there.
	a.lastBrightTouch = time.Now()
	st := a.snapshotLocked()
	a.mu.Unlock()
	a.saveSlots()
	select {
	case a.brightKick <- struct{}{}:
	default:
	}
	a.emitState()
	return st, nil
}

func (a *App) AssignSlot(slot int, deviceID string) (HUDState, error) {
	if slot < 1 || slot > 9 {
		return a.snapshot(), fmt.Errorf("slot must be 1-9")
	}
	id := govee.NormalizeID(deviceID)
	a.mu.Lock()
	if id != "" {
		for i, s := range a.slots {
			if i == slot-1 {
				continue
			}
			if govee.NormalizeID(s.DeviceID) == id {
				name := s.Name
				if name == "" {
					name = id
				}
				st := a.snapshotLocked()
				a.mu.Unlock()
				return st, fmt.Errorf("already on pad %d (%s)", s.Slot, name)
			}
		}
	}
	old := a.slots[slot-1]
	oldID := govee.NormalizeID(old.DeviceID)
	if id != "" && oldID == id {
		// Already here: binding it afresh would only strip its name, level
		// and colour.
		st := a.snapshotLocked()
		a.mu.Unlock()
		return st, nil
	}
	bind := config.SlotBinding{Slot: slot, DeviceID: id}
	if id != "" {
		for _, d := range a.catalog {
			if govee.NormalizeID(d.ID) == id {
				bind.Name = d.Name
				bind.Model = d.Model
				bind.IP = d.IP
				break
			}
		}
		// A lamp taken off a pad in this visit to Config comes back with
		// the name, level and colour it had.
		if p, ok := a.unbound[id]; ok {
			bind.Custom, bind.Trim = p.Custom, p.Trim
			bind.Color, bind.Palette, bind.Kelvin = p.Color, p.Palette, p.Kelvin
			delete(a.unbound, id)
		}
	}
	if oldID != "" {
		if a.unbound == nil {
			a.unbound = map[string]config.SlotBinding{}
		}
		a.unbound[oldID] = old
	}
	a.slots[slot-1] = bind
	delete(a.pool, slot)
	a.mapDirty = true
	st := a.snapshotLocked()
	a.mu.Unlock()
	a.emitState()
	return st, nil
}

func (a *App) CancelSetup() error {
	return a.CloseConfig()
}

// DiscardConfig leaves config without saving: in-memory pad edits (AssignSlot,
// MoveSlot) are thrown away by reloading the map from disk, so Escape cannot
// silently keep a binding the user chose not to save. Settings are not touched
// here -- the frontend simply drops its draft.
func (a *App) DiscardConfig() error {
	saved := config.LoadSlotFile()
	a.mu.Lock()
	lit, last := a.poolDevicesLocked()
	if saved.Configured {
		a.slots = append([]config.SlotBinding(nil), saved.Slots...)
		a.configured = true
	}
	a.mapDirty = false
	a.unbound = nil
	// The lamps that are on are still on, wherever the saved map has them,
	// and a pad whose binding just vanished must not stay lit.
	a.repoolLocked(lit, last)
	a.mu.Unlock()
	return a.CloseConfig()
}

// poolDevicesLocked names the lamps on the lit pads, and on the pads Recall
// would bring back, by device. Caller holds a.mu.
func (a *App) poolDevicesLocked() (lit, last map[string]bool) {
	ids := func(pads map[int]bool) map[string]bool {
		out := map[string]bool{}
		for n := range pads {
			if n >= 1 && n <= len(a.slots) {
				if id := govee.NormalizeID(a.slots[n-1].DeviceID); id != "" {
					out[id] = true
				}
			}
		}
		return out
	}
	return ids(a.pool), ids(a.lastPool)
}

// repoolLocked puts those lamps back in the pool on whichever pads hold them
// now, after the pad map has been replaced. Caller holds a.mu.
func (a *App) repoolLocked(lit, last map[string]bool) {
	a.pool = map[int]bool{}
	var lastPool map[int]bool
	for i, s := range a.slots {
		id := govee.NormalizeID(s.DeviceID)
		if id == "" {
			continue
		}
		if lit[id] {
			a.pool[i+1] = true
		}
		if last[id] {
			if lastPool == nil {
				lastPool = map[int]bool{}
			}
			lastPool[i+1] = true
		}
	}
	a.lastPool = lastPool
}

func (a *App) CloseConfig() error {
	a.mu.Lock()
	if !a.configured {
		a.mu.Unlock()
		return fmt.Errorf("save the pad map before leaving config")
	}
	a.setupOpen = false
	configOpen.Store(false)
	a.mu.Unlock()
	if a.ble != nil {
		a.ble.SetKeepScanning(false)
	}
	a.sizeForMode(false)
	a.noteShow()
	a.emitState()
	return nil
}

func (a *App) SaveMappings(slots []config.SlotBinding) error {
	seen := map[string]int{}
	normalized := config.SlotFile{Configured: true, Slots: make([]config.SlotBinding, 9)}
	for i := 0; i < 9; i++ {
		normalized.Slots[i] = config.SlotBinding{Slot: i + 1}
	}
	for _, s := range slots {
		if s.Slot < 1 || s.Slot > 9 {
			continue
		}
		id := govee.NormalizeID(s.DeviceID)
		if id != "" {
			if other, ok := seen[id]; ok {
				return fmt.Errorf("device mapped to both pad %d and pad %d", other, s.Slot)
			}
			seen[id] = s.Slot
		}
		s.DeviceID = id
		normalized.Slots[s.Slot-1] = s
	}
	a.mu.Lock()
	byID := map[string]govee.Device{}
	for _, d := range a.catalog {
		byID[govee.NormalizeID(d.ID)] = d
	}
	for i, s := range normalized.Slots {
		d, ok := byID[govee.NormalizeID(s.DeviceID)]
		if !ok {
			continue
		}
		if s.Name == "" {
			s.Name = d.Name
		}
		if s.Model == "" {
			s.Model = d.Model
		}
		if s.IP == "" {
			s.IP = d.IP
		}
		normalized.Slots[i] = s
	}
	a.mu.Unlock()
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	if err := config.SaveSlotFile(normalized); err != nil {
		return err
	}
	a.mu.Lock()
	lit, last := a.poolDevicesLocked()
	a.slots = normalized.Slots
	a.configured = true
	a.unbound = nil
	a.repoolLocked(lit, last)
	a.mu.Unlock()
	a.emitState()
	go a.refreshDevices()
	return nil
}

func (a *App) CommitMappings() error {
	a.mu.Lock()
	slots := append([]config.SlotBinding(nil), a.slots...)
	a.mu.Unlock()
	if err := a.SaveMappings(slots); err != nil {
		return err
	}
	a.mu.Lock()
	a.mapDirty = false
	a.mu.Unlock()
	return nil
}

// PersistNow writes the pad map and current config (gradient, MIDI, scene)
// without emptying the active pool. Bound to ⌘S. On the HUD there is no form
// to flush; this still snapshots the last scene so a relaunch comes back the same.
func (a *App) PersistNow() error {
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	a.mu.Lock()
	snap := config.SlotFile{
		Configured: true,
		Slots:      append([]config.SlotBinding(nil), a.slots...),
	}
	a.configured = true
	s := a.settings
	s.Gradient = a.gradient
	a.settings = s
	a.mu.Unlock()
	if err := config.SaveSlotFile(snap); err != nil {
		return err
	}
	a.mu.Lock()
	a.mapDirty = false // the map just written is the one on screen
	a.unbound = nil
	a.mu.Unlock()
	return config.SaveSettings(s)
}

// LiveCC reports the raw value the fader is currently sending, for the
// calibration UI. Returns -1 when no CC has arrived yet.
func (a *App) LiveCC() int {
	a.mu.Lock()
	l := a.midi
	a.mu.Unlock()
	if l == nil {
		return -1
	}
	_, val, ok := l.PeekRawCC()
	if !ok {
		return -1
	}
	return int(val)
}

// SaveCCCalibration stores the fader's measured endpoints and applies them
// immediately, so a full throw means 100% on this controller.
func (a *App) SaveCCCalibration(min, max int) error {
	if min < 0 || max > 127 || max <= min {
		return fmt.Errorf("bad calibration range %d-%d", min, max)
	}
	a.mu.Lock()
	s := a.settings
	s.MidiCCMin = min
	s.MidiCCMax = max
	a.settings = s
	a.mu.Unlock()
	if err := a.writeSettings(); err != nil {
		return err
	}
	a.mu.Lock()
	a.midiCfg = a.settings.MIDI()
	if a.midi != nil {
		a.midi.Update(a.midiCfg)
	}
	a.mu.Unlock()
	a.emitState()
	return nil
}

func (a *App) SaveSettings(in SettingsView) error {
	a.mu.Lock()
	s := a.settings
	s.MidiCC = in.MidiCC
	s.MidiCCAlt = in.MidiCCAlt
	s.MidiNotePlus = in.MidiNotePlus
	s.MidiNoteMinus = in.MidiNoteMinus
	s.MidiNoteRecall = in.MidiNoteRecall
	s.MidiChanCC = in.MidiChanCC
	s.MidiChanPalette = in.MidiChanPalette
	s.MidiChanRecall = in.MidiChanRecall
	s.MidiCCMin = in.MidiCCMin
	s.MidiCCMax = in.MidiCCMax
	s.IdleHideSeconds = in.IdleHideSeconds
	// Clamp on the way in so a hand-edited config.json or an out-of-range
	// value from the form cannot strobe the lamps.
	s.FadeSeconds = in.FadeSeconds
	if s.FadeSeconds != 0 {
		if s.FadeSeconds < config.MinFadeSeconds {
			s.FadeSeconds = config.MinFadeSeconds
		}
		if s.FadeSeconds > config.MaxFadeSeconds {
			s.FadeSeconds = config.MaxFadeSeconds
		}
	}
	s.FadeDrift = in.FadeDrift
	if s.FadeDrift < config.MinFadeDrift {
		s.FadeDrift = config.MinFadeDrift
	}
	if s.FadeDrift > config.MaxFadeDrift {
		s.FadeDrift = config.MaxFadeDrift
	}
	a.settings = s
	a.mu.Unlock()
	if err := a.writeSettings(); err != nil {
		return err
	}
	a.mu.Lock()
	a.midiCfg = a.settings.MIDI()
	if a.midi != nil {
		a.midi.Update(a.midiCfg)
	}
	a.mu.Unlock()
	a.emitState()
	return nil
}

func (a *App) SetConfigAPIKey(key string) error {
	a.mu.Lock()
	s := a.settings
	s.GoveeAPIKey = strings.TrimSpace(key)
	a.settings = s
	a.mu.Unlock()
	if err := a.writeSettings(); err != nil {
		return err
	}
	a.emitState()
	go a.refreshDevices()
	return nil
}

func (a *App) ScanLAN() HUDState {
	a.mu.Lock()
	a.discovering = true
	a.mu.Unlock()
	a.emitState()
	_ = a.udp.Scan()
	a.ble.Scan()
	time.Sleep(1200 * time.Millisecond)
	lan := a.udp.Devices()
	bleDevs := a.ble.Devices()
	a.mu.Lock()
	a.catalog = govee.Merge(append([]govee.Device(nil), a.catalog...), lan)
	for _, d := range bleDevs {
		a.mergeBLELocked(d)
	}
	a.discovering = false
	a.mu.Unlock()
	a.emitState()
	return a.snapshot()
}

func (a *App) sizeForMode(setup bool) {
	ctx, ok := a.ctxOK()
	if !ok {
		return
	}
	// Resizing and re-centering are only needed when the mode actually
	// changes. Doing them on every show made each reappearance pay three
	// synchronous AppKit calls — and snapped a dragged window back to center.
	mode := 1
	wantW, wantH := HUDW, HUDH
	if setup {
		mode, wantW, wantH = 2, ConfigW, ConfigH
	}
	a.mu.Lock()
	same := a.sizedMode == mode
	a.sizedMode = mode
	a.mu.Unlock()

	defer func() {
		if r := recover(); r != nil {
			log.Printf("window size recovered: %v", r)
		}
	}()

	// The cached mode says whether the *mode* changed, not whether the window
	// is actually that size. A window restored by AppKit at another size — or
	// one whose launch size never matched the mode NewApp assumed — would keep
	// the stale geometry forever, since every later call short-circuits here.
	// Measuring is one cheap read and settles it.
	if same {
		w, h := runtime.WindowGetSize(ctx)
		if w == wantW && h == wantH {
			return
		}
		log.Printf("window: %dx%d does not match mode %d (%dx%d); resizing", w, h, mode, wantW, wantH)
	}

	runtime.WindowSetMinSize(ctx, WindowMinW, WindowMinH)
	runtime.WindowSetSize(ctx, wantW, wantH)
	// Re-center after a resize so the window does not drift toward a corner
	// when it grows.
	runtime.WindowCenter(ctx)
}

func (a *App) ShowHUD() {
	ctx, ok := a.ctxOK()
	if !ok {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("window show recovered: %v", r)
		}
	}()
	a.mu.Lock()
	setup := a.setupOpen
	wasHidden := a.hidden || a.hiding
	a.hidden = false
	a.hiding = false
	a.hideGen++
	a.mu.Unlock()
	a.sizeForMode(setup)
	// Restore opacity before the window is on screen, so it appears with the
	// UI already fully drawn instead of fading in after the fact.
	a.emit("hud:shown")
	a.emitState()
	runtime.WindowShow(ctx)
	// Raising on every show — especially from the 300ms dock watcher — makes
	// AppKit bounce a frameless window. Only raise when coming back from a hide.
	if wasHidden {
		activateApp()
	}
	a.noteShow()
}

// HideHUD minimises the window. Config open (setupOpen) blocks the automatic
// paths so a half-built pad map is never yanked off screen mid-edit, but the
// titlebar's minimise button is an explicit request and must work from any
// screen — see HideWindow.
func (a *App) HideHUD() {
	a.hideHUD(false)
}

// HideWindow is the titlebar minimise: the same fade and hide, but it also
// applies while Config is open. The window is only minimised, so unsaved pad
// edits and form drafts are still there when it comes back.
func (a *App) HideWindow() {
	a.hideHUD(true)
}

func (a *App) hideHUD(explicit bool) {
	if _, ok := a.ctxOK(); !ok {
		return
	}
	a.mu.Lock()
	if a.hidden || a.hiding || a.dragging || (a.setupOpen && !explicit) {
		a.mu.Unlock()
		return
	}
	a.hiding = true
	token := a.hideGen
	a.mu.Unlock()
	a.emit("hud:fade-out")
	go func() {
		// Just long enough for the quick CSS fade to land; anything slower
		// reads as the UI dismantling itself piece by piece.
		time.Sleep(90 * time.Millisecond)
		a.mu.Lock()
		// Abort only if ShowHUD / drag / config bumped hideGen. Clicks, keys,
		// and MIDI must not emit hud:shown here or the shell flickers.
		if a.hideGen != token || a.dragging || (a.setupOpen && !explicit) {
			a.hiding = false
			a.mu.Unlock()
			a.emit("hud:shown")
			return
		}
		a.hidden = true
		a.hiddenAt = time.Now()
		a.hiding = false
		a.mu.Unlock()
		a.safeWindowHide()
		a.emitState()
	}()
}

func (a *App) safeWindowHide() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("window hide recovered: %v", r)
		}
	}()
	ctx, ok := a.ctxOK()
	if !ok {
		return
	}
	runtime.WindowHide(ctx)
	// Hand focus back to the previous app. Without this Lightwave stays
	// frontmost after the window vanishes, and the Dock-reopen watcher would
	// read that leftover focus as a summon and re-show the HUD immediately.
	hideApp()
}

func (a *App) StartWindowDrag() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("window drag recovered: %v", r)
		}
	}()
	a.mu.Lock()
	a.dragging = true
	a.lastActivity = time.Now()
	a.hideGen++
	if a.hiding {
		a.hiding = false
		a.hidden = false
	}
	a.mu.Unlock()
	startNativeWindowDrag()
}

func (a *App) EndWindowDrag() {
	a.mu.Lock()
	a.dragging = false
	a.lastActivity = time.Now()
	a.mu.Unlock()
}

func (a *App) ToggleWindow() {
	a.mu.Lock()
	hidden := a.hidden || a.hiding
	a.mu.Unlock()
	if hidden {
		a.ShowHUD()
		return
	}
	a.HideHUD()
}

// inactivityLoop no longer hides anything: the HUD stays up until the user
// dismisses it (Enter, Stream Deck toggle, or --toggle). It only clears a
// stale window-drag flag if a drag never received its pointerup. The stale
// threshold is 2s, so a 1s tick resolves it just as well as the old 120ms
// one at a fraction of the wakeups.
func (a *App) inactivityLoop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for range t.C {
		a.mu.Lock()
		if a.dragging && time.Since(a.lastActivity) > 2*time.Second {
			a.dragging = false
		}
		a.mu.Unlock()
	}
}
