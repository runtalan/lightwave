package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"
)

const AppName = "Lightwave"

type MIDI struct {
	CC        uint8
	CCAlt     uint8
	NotePlus  uint8
	NoteMinus uint8
	// CCMin/CCMax are the fader's real endpoints. Many controllers do not
	// span the full 0-127: a fader topping out at 117 mapped to 92% and the
	// light could never be driven to full. Calibration records the observed
	// travel so a full throw always means 100%.
	CCMin uint8
	CCMax uint8
	// NoteRecall toggles the most recent scene: everything off, or back on
	// exactly the pads that were lit last. 0 means unassigned.
	NoteRecall uint8
	// Channels narrow each control to one MIDI channel. 0 means "any", which
	// is the default and the safer setting: a controller's firmware can move a
	// control between channels on a remap, and matching the number alone keeps
	// the binding working when it does. Pin a channel only to disambiguate two
	// controls that genuinely share a number.
	ChanCC      uint8 // brightness CC/fader
	ChanPalette uint8 // palette +/- notes
	ChanRecall  uint8 // recall note
}

type SlotBinding struct {
	Slot     int    `json:"slot"`
	DeviceID string `json:"deviceId"`
	Name     string `json:"name"`
	Model    string `json:"model"`
	IP       string `json:"ip"`
	// Custom is a name the user typed. Discovery refreshes Name from the
	// cloud/BLE catalog on every scan, so a rename has to be recorded
	// separately or it would be overwritten minutes later.
	Custom string `json:"custom,omitempty"`
	// Trim scales this lamp's share of the brightness slider, 1-MaxTrim. 0
	// (the zero value, so existing configs need no migration) means "no
	// trim": the lamp tracks the slider exactly. A trim of 70 means this lamp
	// always runs at 70% of whatever the slider says, so one pad can read
	// dimmer than the rest while a single fader still drives all of them
	// together. Above 100 the lamp runs brighter than the slider, up to full.
	Trim int `json:"trim,omitempty"`
	// Color is this lamp's own colour, set apart from the room's: LampPalette
	// shows Palette, LampWarm a white at Kelvin. "" (the zero value) follows
	// the room, which is what every lamp did before lamps had their own.
	Color   string `json:"color,omitempty"`
	Palette string `json:"palette,omitempty"`
	Kelvin  int    `json:"kelvin,omitempty"`
}

// A lamp's own colour modes; see SlotBinding.Color.
const (
	LampRoom    = ""
	LampPalette = "palette"
	LampWarm    = "warm"
)

// MaxTrim caps SlotBinding.Trim. It is high enough that a lamp can reach full
// brightness from a slider at 1%.
const MaxTrim = 10000

// EffectiveTrim is the percentage of the slider this lamp actually gets:
// Trim when set, or 100 (untrimmed) otherwise.
func (s SlotBinding) EffectiveTrim() int {
	if s.Trim <= 0 || s.Trim > MaxTrim {
		return 100
	}
	return s.Trim
}

// OwnColor reports whether the lamp shows a colour of its own rather than the
// room's.
func (s SlotBinding) OwnColor() bool {
	return s.Color == LampPalette || s.Color == LampWarm
}

// Label is the name to display: the user's rename when set, else whatever
// discovery last supplied.
func (s SlotBinding) Label() string {
	if strings.TrimSpace(s.Custom) != "" {
		return s.Custom
	}
	return s.Name
}

type SlotFile struct {
	Configured bool          `json:"configured"`
	Slots      []SlotBinding `json:"slots"`
}

type legacyMap struct {
	Slots map[string]string `json:"slots"`
}

func LoadEnv() {
	for _, p := range envSearchPaths() {
		_ = godotenv.Load(p)
	}
	persistLoadedKey()
}

func envSearchPaths() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		p = filepath.Clean(p)
		if seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}

	add(".env")
	if cwd, err := os.Getwd(); err == nil {
		add(filepath.Join(cwd, ".env"))
	}
	if exe, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
		dir := filepath.Dir(exe)
		add(filepath.Join(dir, ".env"))
		add(filepath.Join(dir, "..", "Resources", ".env"))
		p := dir
		for i := 0; i < 8; i++ {
			add(filepath.Join(p, ".env"))
			parent := filepath.Dir(p)
			if parent == p {
				break
			}
			p = parent
		}
	}
	if dir, err := ConfigDir(); err == nil {
		add(filepath.Join(dir, ".env"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, ".lightwave.env"))
		add(filepath.Join(home, "LightWave", ".env"))
		add(filepath.Join(home, "Lightwave", ".env"))
	}
	return out
}

func persistLoadedKey() {
	key := strings.TrimSpace(os.Getenv("GOVEE_API_KEY"))
	if key == "" {
		return
	}
	if dir, err := ConfigDir(); err == nil {
		dest := filepath.Join(dir, ".env")
		_ = os.WriteFile(dest, []byte("GOVEE_API_KEY="+key+"\n"), 0o600)
	}
	s := LoadSettings()
	if strings.TrimSpace(s.GoveeAPIKey) == "" {
		s.GoveeAPIKey = key
		_ = SaveSettings(s)
	}
}

type Settings struct {
	MidiCC        int `json:"midiCC"`
	MidiCCAlt     int `json:"midiCCAlt"`
	MidiNotePlus  int `json:"midiNotePlus"`
	MidiNoteMinus int `json:"midiNoteMinus"`
	// MidiNoteRecall is the note that toggles the last-lit scene, the same
	// action as the Stream Deck status key. 0 leaves it unassigned.
	MidiNoteRecall int `json:"midiNoteRecall"`
	// Per-control MIDI channel, 1-16. 0 means any channel, which is the
	// default: see config.MIDI for why that is the safer setting.
	MidiChanCC      int `json:"midiChanCC"`
	MidiChanPalette int `json:"midiChanPalette"`
	MidiChanRecall  int `json:"midiChanRecall"`
	// MidiCCMin/Max are the calibrated fader endpoints (0 and 127 when the
	// fader has never been calibrated).
	MidiCCMin int `json:"midiCCMin"`
	MidiCCMax int `json:"midiCCMax"`
	// MidiDisabled keeps the MIDI listener stopped, including across
	// launches. On by default: a settings file without it also stays stopped.
	MidiDisabled    bool   `json:"midiDisabled"`
	IdleHideSeconds int    `json:"idleHideSeconds"`
	GoveeAPIKey     string `json:"goveeApiKey,omitempty"`
	// WebEnabled starts the phone control server at launch. On by default;
	// the private-network check on every request is what keeps it safe.
	WebEnabled bool `json:"webEnabled"`
	// WebAddr is the listen address, e.g. ":8787" for every interface or
	// "100.92.4.7:8787" to bind only a VPN address.
	WebAddr string `json:"webAddr"`
	// WebToken, when set, is required by every request on top of the
	// private-network restriction.
	WebToken string `json:"webToken,omitempty"`
	// Gradient is the HUD scene style: false paints every pooled lamp the
	// same colour; true spreads complementary/adjacent swatches across the pool.
	Gradient bool `json:"gradient"`
	// WarmMode replaces palette scenes with one adjustable white temperature.
	WarmMode bool `json:"warmMode"`
	// Warmness is the white temperature in Kelvin, from cool (6500K) to warm
	// (2000K). It is intentionally stored as Kelvin so controllers can show a
	// useful, device-native value.
	Warmness int `json:"warmness"`
	// FrontWarmth is the white temperature, in Kelvin, of the front light on
	// lamps that carry one beside their colour LEDs (govee.HasFrontLight).
	// It is held apart from Warmness so it survives palette and solid modes.
	FrontWarmth int `json:"frontWarmth"`
	// FrontLevel is how bright that front light is, 1 to 100 percent, beside
	// the lamp's overall brightness. 0 means it was never set here, so the
	// lamp keeps whatever level it was given elsewhere.
	FrontLevel int `json:"frontLevel,omitempty"`
	// BarScene names the Govee scene playing on a front-light lamp's colour
	// LEDs (the monitor bar's back light). Empty: they follow the room.
	BarScene string `json:"barScene,omitempty"`
	// Palette names the room's palette, so a relaunch comes back to it. Empty
	// or unknown: the first palette.
	Palette string `json:"palette,omitempty"`
	// FadeSeconds is how long Color Fade takes to walk the palette once.
	// Lower is more obvious motion. The default 60s is a slow drift; the
	// narrow calm palettes (Sage, Blush, Morning Haze) can look almost
	// static at that speed, which is what this setting is for.
	FadeSeconds int `json:"fadeSeconds"`
	// FadeDrift is how far Color Fade pushes colours from the palette's
	// centre, as a percent. 100 is the palette as written; below that the
	// fade converges toward one shade, above it the colours travel further
	// than the palette's own range. Lets a narrow palette still read as
	// moving without swapping it for a louder one.
	FadeDrift int `json:"fadeDrift"`
	// LaunchAtLogin starts Lightwave when the user logs in (a LaunchAgent on
	// macOS, an HKCU Run entry on Windows). The start passes --hidden, so a
	// login start goes straight to the background: lights, MIDI, and the
	// Stream Deck socket come up without a window taking focus on every boot.
	LaunchAtLogin bool `json:"launchAtLogin"`
}

type settingsFile struct {
	MidiCC          *int    `json:"midiCC"`
	MidiCCAlt       *int    `json:"midiCCAlt"`
	MidiNotePlus    *int    `json:"midiNotePlus"`
	MidiNoteMinus   *int    `json:"midiNoteMinus"`
	MidiNoteRecall  *int    `json:"midiNoteRecall"`
	MidiChanCC      *int    `json:"midiChanCC"`
	MidiChanPalette *int    `json:"midiChanPalette"`
	MidiChanRecall  *int    `json:"midiChanRecall"`
	MidiCCMin       *int    `json:"midiCCMin"`
	MidiCCMax       *int    `json:"midiCCMax"`
	MidiDisabled    *bool   `json:"midiDisabled"`
	IdleHideSeconds *int    `json:"idleHideSeconds"`
	GoveeAPIKey     *string `json:"goveeApiKey"`
	WebEnabled      *bool   `json:"webEnabled"`
	WebAddr         *string `json:"webAddr"`
	WebToken        *string `json:"webToken"`
	Gradient        *bool   `json:"gradient"`
	WarmMode        *bool   `json:"warmMode"`
	Warmness        *int    `json:"warmness"`
	FrontWarmth     *int    `json:"frontWarmth"`
	FrontLevel      *int    `json:"frontLevel"`
	BarScene        *string `json:"barScene"`
	Palette         *string `json:"palette"`
	FadeSeconds     *int    `json:"fadeSeconds"`
	FadeDrift       *int    `json:"fadeDrift"`
	LaunchAtLogin   *bool   `json:"launchAtLogin"`
}

func EnvAPIKey() string {
	return os.Getenv("GOVEE_API_KEY")
}

func GoveeAPIKey() string {
	if k := EnvAPIKey(); k != "" {
		return k
	}
	return LoadSettings().GoveeAPIKey
}

func MIDISettings() MIDI {
	s := LoadSettings()
	return s.MIDI()
}

func (s Settings) MIDI() MIDI {
	return MIDI{
		CC:        clampU8(s.MidiCC, 7),
		CCAlt:     clampU8(s.MidiCCAlt, 1),
		NotePlus:  clampU8(s.MidiNotePlus, 61),
		NoteMinus: clampU8(s.MidiNoteMinus, 60),
		// Default 0 = unassigned: this is a new binding, and silently claiming
		// a note could hijack a key the user already uses for something else.
		NoteRecall:  clampU8(s.MidiNoteRecall, 0),
		ChanCC:      clampChan(s.MidiChanCC),
		ChanPalette: clampChan(s.MidiChanPalette),
		ChanRecall:  clampChan(s.MidiChanRecall),
		CCMin:       clampU8(s.MidiCCMin, 0),
		CCMax:       clampU8(s.MidiCCMax, 127),
	}
}

func DefaultSettings() Settings {
	return Settings{
		MidiCC:          int(uint8Env("MIDI_CC", 7)),
		MidiCCAlt:       int(uint8Env("MIDI_CC_ALT", 1)),
		MidiNotePlus:    int(uint8Env("MIDI_NOTE_PLUS", 61)),
		MidiNoteMinus:   int(uint8Env("MIDI_NOTE_MINUS", 60)),
		MidiCCMin:       0,
		MidiCCMax:       127,
		IdleHideSeconds: 3,
		FadeSeconds:     DefaultFadeSeconds,
		FadeDrift:       DefaultFadeDrift,
		MidiDisabled:    true,
		WebEnabled:      true,
		WebAddr:         DefaultWebAddr,
		Warmness:        DefaultWarmness,
		FrontWarmth:     DefaultFrontWarmth,
	}
}

// Color Fade pacing. The floor is not a taste limit: each tick writes to every
// pooled lamp over UDP, so a very short tour would flood the network and read
// as a strobe rather than a fade. The ceiling keeps a mistyped value from
// looking like the animation is broken.
const (
	MinWarmness     = 2000
	MaxWarmness     = 6500
	DefaultWarmness = 3000
	// A front light is a task light with a narrower span than the room whites.
	MinFrontWarmth     = 2700
	MaxFrontWarmth     = 6500
	DefaultFrontWarmth = 4000
	DefaultFadeSeconds = 60
	MinFadeSeconds     = 5
	MaxFadeSeconds     = 600

	// Drift is a percentage of the palette's natural spread. The ceiling is
	// where clamping starts flattening hues into primaries on most palettes;
	// the floor holds the fade on one colour, which is a legitimate "off".
	DefaultFadeDrift = 100
	MinFadeDrift     = 0
	MaxFadeDrift     = 300
)

// FadeDuration is the clamped tour length, ready to use as a period. Zero or
// missing (an older config.json predating this setting) means the default.
func (s Settings) FadeDuration() time.Duration {
	n := s.FadeSeconds
	if n <= 0 {
		n = DefaultFadeSeconds
	}
	if n < MinFadeSeconds {
		n = MinFadeSeconds
	}
	if n > MaxFadeSeconds {
		n = MaxFadeSeconds
	}
	return time.Duration(n) * time.Second
}

// DriftAmount is the clamped drift as a multiplier for Palette.Spread. Zero or
// missing (a config.json predating this setting) means the palette unchanged.
func (s Settings) DriftAmount() float64 {
	n := s.FadeDrift
	if n == 0 && s.FadeSeconds == 0 {
		// Nothing in this file has ever set fade options: treat drift as
		// untouched rather than as a deliberate 0, which would freeze the
		// fade on one colour for anyone upgrading.
		return 1
	}
	if n < MinFadeDrift {
		n = MinFadeDrift
	}
	if n > MaxFadeDrift {
		n = MaxFadeDrift
	}
	return float64(n) / 100
}

// DefaultWebAddr binds every interface. That is safe here only because the web
// server refuses any client that is not on a private or VPN address; set a
// specific VPN address to narrow it further.
const DefaultWebAddr = ":8787"

func SettingsPath() string {
	if dir, err := ConfigDir(); err == nil {
		return filepath.Join(dir, "config.json")
	}
	return "config.json"
}

func LoadSettings() Settings {
	s := DefaultSettings()
	b, err := os.ReadFile(SettingsPath())
	if err != nil {
		return s
	}
	var raw settingsFile
	if err := json.Unmarshal(b, &raw); err != nil {
		return s
	}
	if raw.MidiCC != nil {
		s.MidiCC = *raw.MidiCC
	}
	if raw.MidiCCAlt != nil {
		s.MidiCCAlt = *raw.MidiCCAlt
	}
	if raw.MidiNotePlus != nil {
		s.MidiNotePlus = *raw.MidiNotePlus
	}
	if raw.MidiNoteMinus != nil {
		s.MidiNoteMinus = *raw.MidiNoteMinus
	}
	if raw.MidiNoteRecall != nil {
		s.MidiNoteRecall = *raw.MidiNoteRecall
	}
	if raw.MidiChanCC != nil {
		s.MidiChanCC = *raw.MidiChanCC
	}
	if raw.MidiChanPalette != nil {
		s.MidiChanPalette = *raw.MidiChanPalette
	}
	if raw.MidiChanRecall != nil {
		s.MidiChanRecall = *raw.MidiChanRecall
	}
	if raw.MidiCCMin != nil {
		s.MidiCCMin = *raw.MidiCCMin
	}
	if raw.MidiCCMax != nil {
		s.MidiCCMax = *raw.MidiCCMax
	}
	if raw.IdleHideSeconds != nil {
		s.IdleHideSeconds = *raw.IdleHideSeconds
	}
	if raw.GoveeAPIKey != nil {
		s.GoveeAPIKey = *raw.GoveeAPIKey
	}
	if raw.LaunchAtLogin != nil {
		s.LaunchAtLogin = *raw.LaunchAtLogin
	}
	if raw.MidiDisabled != nil {
		s.MidiDisabled = *raw.MidiDisabled
	}
	if raw.WebEnabled != nil {
		s.WebEnabled = *raw.WebEnabled
	}
	if raw.WebAddr != nil {
		s.WebAddr = *raw.WebAddr
	}
	if raw.WebToken != nil {
		s.WebToken = *raw.WebToken
	}
	if raw.Gradient != nil {
		s.Gradient = *raw.Gradient
	}
	if raw.WarmMode != nil {
		s.WarmMode = *raw.WarmMode
	}
	if raw.Warmness != nil {
		s.Warmness = *raw.Warmness
	}
	if raw.FrontWarmth != nil {
		s.FrontWarmth = *raw.FrontWarmth
	}
	if raw.FrontLevel != nil {
		s.FrontLevel = max(0, min(100, *raw.FrontLevel))
	}
	if raw.BarScene != nil {
		s.BarScene = *raw.BarScene
	}
	if raw.Palette != nil {
		s.Palette = *raw.Palette
	}
	if raw.FadeSeconds != nil {
		s.FadeSeconds = *raw.FadeSeconds
	}
	if raw.FadeDrift != nil {
		s.FadeDrift = *raw.FadeDrift
	}
	if s.Warmness < MinWarmness || s.Warmness > MaxWarmness {
		s.Warmness = DefaultWarmness
	}
	if s.FrontWarmth < MinFrontWarmth || s.FrontWarmth > MaxFrontWarmth {
		s.FrontWarmth = DefaultFrontWarmth
	}
	return s
}

func SaveSettings(s Settings) error {
	if s.Warmness < MinWarmness || s.Warmness > MaxWarmness {
		s.Warmness = DefaultWarmness
	}
	if s.FrontWarmth < MinFrontWarmth || s.FrontWarmth > MaxFrontWarmth {
		s.FrontWarmth = DefaultFrontWarmth
	}
	s.MidiCC = int(clampU8(s.MidiCC, 7))
	s.MidiCCAlt = int(clampU8(s.MidiCCAlt, 1))
	s.MidiNotePlus = int(clampU8(s.MidiNotePlus, 61))
	s.MidiNoteMinus = int(clampU8(s.MidiNoteMinus, 60))
	// 0 is the "unassigned" value here, so an out-of-range number falls back
	// to unassigned rather than to some arbitrary note.
	s.MidiNoteRecall = int(clampU8(s.MidiNoteRecall, 0))
	s.MidiChanCC = int(clampChan(s.MidiChanCC))
	s.MidiChanPalette = int(clampChan(s.MidiChanPalette))
	s.MidiChanRecall = int(clampChan(s.MidiChanRecall))
	s.MidiCCMin = int(clampU8(s.MidiCCMin, 0))
	s.MidiCCMax = int(clampU8(s.MidiCCMax, 127))
	// A collapsed or inverted range would make every fader move meaningless.
	if s.MidiCCMax <= s.MidiCCMin {
		s.MidiCCMin, s.MidiCCMax = 0, 127
	}
	if s.IdleHideSeconds < 0 {
		s.IdleHideSeconds = 0
	}
	if s.IdleHideSeconds > 120 {
		s.IdleHideSeconds = 120
	}
	s.WebAddr = strings.TrimSpace(s.WebAddr)
	if s.WebAddr == "" {
		s.WebAddr = DefaultWebAddr
	}
	s.WebToken = strings.TrimSpace(s.WebToken)
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	path := SettingsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		path = "config.json"
	}
	return writeFileAtomic(path, b)
}

// writeMu keeps two saves from interleaving on the same file.
var writeMu sync.Mutex

// writeFileAtomic replaces path in one step, so a crash or a second writer
// part-way through cannot leave a half-written file, which would load as an
// empty pad map or default settings.
func writeFileAtomic(path string, b []byte) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	// Write through a link (settings kept in a synced folder, say) rather
	// than replacing it with a file.
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	// CreateTemp makes the file 0600, the mode these files have always had.
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// EnvFileHint names the .env file the app loaded, for display in Config.
// Computed once: env files are only read at startup (LoadEnv), so the hint
// must describe that moment anyway — and this is called from every state
// snapshot, which must not stat a dozen paths each time.
var (
	envHintOnce sync.Once
	envHint     string
)

func EnvFileHint() string {
	envHintOnce.Do(func() {
		envHint = findEnvFile()
	})
	return envHint
}

func findEnvFile() string {
	for _, p := range envSearchPaths() {
		if _, err := os.Stat(p); err == nil {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
			return p
		}
	}
	if dir, err := ConfigDir(); err == nil {
		return filepath.Join(dir, ".env")
	}
	return "project .env or the Lightwave config folder"
}

// clampChan normalises a MIDI channel to 1-16, or 0 for "any". Anything out
// of range becomes "any" rather than an arbitrary channel: a nonsense value
// should widen the match, never silently narrow it to the wrong one.
func clampChan(n int) uint8 {
	if n < 1 || n > 16 {
		return 0
	}
	return uint8(n)
}

func clampU8(n int, fallback uint8) uint8 {
	if n < 0 || n > 127 {
		return fallback
	}
	return uint8(n)
}

func uint8Env(key string, fallback uint8) uint8 {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 127 {
		return fallback
	}
	return uint8(n)
}

// ConfigDir resolves and creates the per-user config directory once. It is on
// the path of every settings/mapping lookup — including each state snapshot —
// so it must not re-run MkdirAll per call.
var (
	configDirOnce sync.Once
	configDirPath string
	configDirErr  error
)

func ConfigDir() (string, error) {
	configDirOnce.Do(func() {
		base, err := os.UserConfigDir()
		if err != nil {
			configDirErr = err
			return
		}
		dir := filepath.Join(base, AppName)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			configDirErr = err
			return
		}
		configDirPath = dir
	})
	return configDirPath, configDirErr
}

func MappingPath() string {
	if dir, err := ConfigDir(); err == nil {
		return filepath.Join(dir, "slots.json")
	}
	return "slots.json"
}

func LoadSlotFile() SlotFile {
	paths := []string{MappingPath(), "slots.json", "devices.json"}
	if dir, err := ConfigDir(); err == nil {
		paths = append([]string{filepath.Join(dir, "devices.json")}, paths...)
	}
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var f SlotFile
		if err := json.Unmarshal(b, &f); err == nil && (f.Configured || len(f.Slots) > 0) {
			f.Slots = normalizeSlots(f.Slots)
			return f
		}
		var legacy legacyMap
		if err := json.Unmarshal(b, &legacy); err == nil && legacy.Slots != nil {
			f := SlotFile{Configured: false, Slots: make([]SlotBinding, 0, 9)}
			anyBound := false
			for n := 1; n <= 9; n++ {
				id := legacy.Slots[strconv.Itoa(n)]
				b := SlotBinding{Slot: n, DeviceID: id}
				if id != "" {
					anyBound = true
				}
				f.Slots = append(f.Slots, b)
			}
			f.Configured = anyBound
			return f
		}
	}
	return emptySlotFile()
}

func emptySlotFile() SlotFile {
	f := SlotFile{Configured: false, Slots: make([]SlotBinding, 9)}
	for i := 0; i < 9; i++ {
		f.Slots[i] = SlotBinding{Slot: i + 1}
	}
	return f
}

func normalizeSlots(in []SlotBinding) []SlotBinding {
	by := map[int]SlotBinding{}
	for _, s := range in {
		if s.Slot < 1 || s.Slot > 9 {
			continue
		}
		by[s.Slot] = s
	}
	out := make([]SlotBinding, 9)
	for i := 1; i <= 9; i++ {
		s := by[i]
		s.Slot = i
		out[i-1] = s
	}
	return out
}

func NeedsSetup(f SlotFile) bool {
	if f.Configured {
		return false
	}
	for _, s := range f.Slots {
		if s.DeviceID != "" {
			return false
		}
	}
	return true
}

func SaveSlotFile(f SlotFile) error {
	f.Slots = normalizeSlots(f.Slots)
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	path := MappingPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		path = "slots.json"
	}
	return writeFileAtomic(path, b)
}
