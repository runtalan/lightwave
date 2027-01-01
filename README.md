# Lightwave

**Instant, local control of your Govee lights — from a keypad, a dial, or a Stream Deck.**

Lightwave is a small desktop app for **macOS and Windows 11** that talks to Govee lights **directly on your own network and over Bluetooth**. No cloud round-trip when you turn a light on, no lag, and it keeps working when your internet is down. Turn a knob and the room responds immediately.

![The Lightwave HUD](docs/img/hud.png)

---

## Why this exists

The Govee app is fine for setting up a light and forgetting about it. It's less fine when you want to *use* your lights constantly — dimming while you work, killing everything when a movie starts, shifting the room warm in the evening. Reaching for your phone, waiting for a cloud request, and hunting through menus is too much friction for something you do thirty times a day.

Lightwave puts your lights on physical controls. A number key toggles a lamp. A slider dims everything at once. One key turns the whole room off. It's the difference between operating your lights and *playing* them.

**Local control means:**

- **Fast** — commands go straight to the light over your LAN or Bluetooth, typically in milliseconds
- **Private** — light commands never leave your network
- **Reliable** — works during an internet outage
- **Gentle on rate limits** — Govee's cloud API caps requests; local control has no such ceiling

The cloud is used for exactly one thing: reading your light *names* during setup, so your keys say "Bedroom Lamp" instead of "H6072."

---

## What you can do

| Control | What it does |
|---|---|
| **1–9** | Toggle that light on or off |
| **0** | Toggle every light — all off, or all back on |
| **Slider / dial** | Dim every lit light together, smoothly |
| **Front level / front warmness** | Shown while a monitor light bar (H2800) is on: the brightness and white temperature of its front light alone |
| **+** / **−** | Next or previous color palette; warmer or cooler in Warmness mode |
| **/** | Switch between Palette (a gradient across the lights) and Solid (one color each) |
| **\*** | Switch Warmness mode on or off |
| **F** | Start or stop the slow color fade |
| **Enter** | Hide the window (it keeps running) |
| **.** | Quit. Press it twice: the first press asks, so a stray key cannot close the app |

The three names under the palette (**Warmness**, **Palette**, **Solid**) show which color mode the room is in; click one to switch. They are the same three modes as the Stream Deck's Color Mode key.

Lights that are on glow on screen in their own colors, so the window is a live map of the room. A light you have given its own palette, white or level says so under its name. If you change a light in the Govee app or flip a physical switch, Lightwave notices and updates.

### Color palettes

Twenty-one built-in palettes, in three groups.

**Vivid** — for when the lights are part of the room's character: Warm Whites, Soft Ambers, Deep Oranges, Reds, Purples, Ocean, Fall Leaves, Sunset, Campfire, Embers, Golden Hour, Last Light, Seventies, Desert Dusk.

**Peaceful** — quiet light to live under rather than look at: Sage, Lavender Mist, Candlelight, Morning Haze, Blush.

**Whites** — Ivory and Pure White.

The peaceful set stays inside a narrow band of hue and lightness, and every swatch keeps a grey undertone instead of running a channel to full — that is what separates sage from lime, and dusty rose from red. Candlelight sits at the 1850–2150K a candle actually burns at, deeper and oranger than Warm Whites, for the end of an evening rather than the working part of one.

Because they are low-contrast, pooled lamps land on closely related shades rather than contrasting ones. That is the point: the room reads as calm and whole. The vivid palettes are still there when a set of lamps should read as distinct.

When several lights are on, they don't all get the same color — Lightwave spreads related shades across the group, so a room reads as *composed* rather than uniform. Press `F` and those colors drift slowly through the palette, each light offset from the next.

### Single or gradient scenes

Press `/` to switch between the two scene styles:

- **Solid** — every light gets one color from the palette.
- **Palette** (a gradient) — RGBIC strips get a *multi-color* scene instead: the palette is painted across the strip's length as a smooth ramp, so one strip shows several related shades at once. Each strip starts its ramp at a different point in the palette, so two strips in a room complement rather than mirror each other.

Gradient mode stays inside the palette you picked — it's the same theme, spread out in space rather than collapsed to one color. It also works while the fade is running, in which case the gradient travels along the strip.

Lights that can't show more than one color at a time — single-zone bulbs, and anything on Wi-Fi, since Govee's LAN API has no multi-zone command — fall back to the middle color of the ramp, which is the color they would have shown in single mode. Nothing goes dark, and gradient mode is safe to leave on with a mixed set of lights.

---

## Phone control over your network

Lightwave can serve its own HUD to a phone or tablet. It is the *same* interface
— the same React build the desktop window runs, not a second mobile app — so
the pads, the dimmer, the palettes and the fades all behave identically.

Turn it on in **Config → Remote**, then open the printed address on your phone.

### It is control-only

A browser can work the lights and nothing else. It cannot quit Lightwave, hide
or move the window, rescan for devices, edit the pad map, or read or change
your Govee API key. The allowlist lives in Go, so this holds for a hand-written
request too, not just for the buttons the phone shows.

The phone always shows the control HUD, whatever the desktop window happens to
be displaying.

### Only reachable on a private network

Every request is checked against the client's address, and **anything routable
on the public internet is refused**. Allowed: your LAN (`10.x`, `172.16–31.x`,
`192.168.x`), VPN ranges including the `100.64/10` block Tailscale hands out,
IPv6 unique-local (`fc00::/7`), link-local, and loopback.

This is enforced on every request, so even if the server is bound more widely
than you meant, a public client still cannot touch the lights.

Two further controls:

- **Listen address.** `:8787` listens on every interface. Set it to a specific
  VPN address — `100.92.4.7:8787` — to bind only that one, so the port is not
  open on your LAN at all.
- **Token.** Optional, blank by default. When set, every request must carry it,
  which is worth doing on a VPN shared with people who should not be reaching
  your lights. Open the URL with `?token=…` once and the phone stores it, so
  bookmarking or adding to the home screen keeps working.

The server is **on by default**. Turn it off in **Config → Remote** if you don't want it.
Starting and stopping take effect immediately — no restart.

### What it costs

Close to nothing. It serves the bundle already embedded in the binary, so the
assets are not duplicated. Measured heap with the server up and six live
clients streaming state: **about 170 KB**. Idle, it is lost in GC noise. There
is no polling — state is pushed over a single event stream, and the phone
reconnects on its own after a sleep or a network change.

## Requirements

- **macOS 11 or later** (Apple Silicon or Intel), or **Windows 11**
- **Govee lights** — see [compatibility](#which-lights-work) below
- **A Govee API key** (free) for reading light names — [get one here](https://developer.govee.com/reference/apply-you-govee-api-key)
- Optionally: a MIDI keypad, a USB dial, or a Stream Deck

---

## Which lights work

Lightwave reaches lights two ways, and prefers whichever is faster.

### Wi-Fi (LAN control) — best

The fastest and most reliable path. Enable it per light in the Govee app: **Device Settings → LAN Control → on**.

Govee's officially LAN-capable models include **H6046, H6047, H6051, H6056, H6059, H6061, H6062, H6065, H6066, H6067, H6072, H6073, H6076, H6078, H6087, H6088, H610A, H610B, H6110, H6117, H6159, H615A, H615B, H615C, H615D, H6163, H6168, H6172, H6173, H6175, H6176, H618A, H618C, H618E, H618F, H619A, H619B, H619C, H619D, H619E, H619Z, H61A0, H61A1, H61A2, H61A3, H61A5, H61A8, H61B2, H61E1, H61E5, H6640, H6641, H7012, H7013, H7021, H7028, H7041, H7042, H7050, H7051, H7055, H705A, H705B, H705C, H7060, H7061, H7062, H7065, H7066, H7075, H70B1, H70C1, H70C2, H7099** — plus others Govee adds over time.

The list is a guide, not a wall: some models support LAN control without appearing on it. Lightwave discovers whatever answers on your network, so **try your light even if it isn't listed**.

📖 [Govee's official LAN API documentation](https://app-h5.govee.com/user-manual/wlan-guide)

### Bluetooth — the fallback

Lights with no LAN support are driven over Bluetooth LE instead. Lightwave finds any Govee light advertising nearby and controls power, brightness, and color. This covers many strips and bulbs Govee never exposed to LAN control, including **H617A** and similar RGBIC strips.

Bluetooth is slightly slower than Wi-Fi and needs the light in range of the computer running Lightwave. When a light supports both, **Wi-Fi always wins**.

> **First launch:** the OS will ask for Bluetooth permission. Lightwave can't find Bluetooth lights without it.

### Which is my light using?

Look at the pad in the app. **BLE** means Bluetooth; an IP address means Wi-Fi; **no link** means it hasn't been found yet — check that the light is powered on, and that LAN Control is enabled in the Govee app.

---

## Setup

1. **Install and launch.** On first run, Lightwave opens its Config screen.
2. **Add your API key** in the **Account** tab (or put `GOVEE_API_KEY=...` in a `.env` file). This is only for reading light names.
3. **Enable LAN Control** on each supported light in the Govee app.
4. **Scan** with the **Scan LAN + BLE** button.
5. **Bind your lights.** Click a numbered pad, then a light. Repeat.
6. **Save map.**

![Config screen](docs/img/config.png)

Useful extras: **drag a pad onto another** to move or swap it, and click the **✎** on a pad to rename a light for yourself. Renames survive rescans.

---

## Using a keypad, knob, or dial

Lightwave listens to **any MIDI controller**. It's built around a numpad, but a knob box, a DJ controller, or a MIDI foot pedal works just as well — anything that sends MIDI over USB. MIDI listening is **off by default**; turn it on in **Config → MIDI** ("Start listening").

### The quick path: auto-learn

Lightwave learns your dial automatically. Open the app, **turn the knob back and forth a few times**, and it will adopt it for brightness.

The rule it uses: a control that reports *more than one distinct value* is a real dial; one that always sends the same number is a button. That distinction matters, and it's the source of the most common problem below.

### Doing it manually

If auto-learn picks the wrong control, set it explicitly in **Config → MIDI**:

| Setting | What it controls |
|---|---|
| Brightness CC | The dial or fader that dims your lights |
| Alternate CC | A second dial, if you have one |
| Color + note | Button that cycles palettes |
| Gradient toggle note | Button that switches single / gradient scenes |

To find your controller's numbers, use a free MIDI monitor ([MIDI Monitor](https://www.snoize.com/midimonitor/) on macOS, or any USB MIDI monitor on Windows), turn the knob, and read the **CC number** it reports.

### Known-good controllers

Anything class-compliant over USB works. Common choices:

- **[GMMK Numpad](https://www.gloriousgaming.com/products/gmmk-numpad)** — a numpad with a fader; the layout Lightwave was designed around
- **Korg nanoKONTROL2** — eight faders and knobs, great for per-room dimming
- **Behringer X-Touch Mini** — eight rotary encoders plus buttons
- **Akai MIDImix / LPD8** — plenty of knobs and pads
- Any MIDI keyboard with a mod wheel or assignable knob

### ⚠️ If your dial doesn't do anything

**The most common cause isn't Lightwave — it's the controller's own firmware.**

Many keypads (the GMMK Numpad included) ship with the fader mapped as a *button* rather than a continuous control, so it sends the same value forever no matter where you move it. Lightwave deliberately ignores such a control, because acting on it would jam brightness at one value and fight every other input.

**The fix is in your controller's configuration software** — [VIA](https://usevia.app/) for QMK keyboards, or the vendor's editor:

1. Open the configurator and select your device
2. Find the fader or knob in the key map
3. Set it to send a **MIDI CC (Control Change)** with an **absolute/continuous** value — not a button, note, or key press
4. Save to the device
5. Restart Lightwave and turn the knob

In a MIDI monitor, a correctly configured dial shows values *sweeping* across 0–127. If you only ever see one number, it's still bound as a button.

---

## Stream Deck plugin

Lightwave ships an Elgato Stream Deck plugin, so your lights live on the deck alongside everything else.

![Stream Deck action icons](docs/img/action-icons.png)

| Action | What it does |
|---|---|
| **Status** | Live display: what's on, brightness, palette (or warmness) and its colors, pattern, and fade state. Press to turn everything off, or bring back the lights that were on last |
| **Light** | Toggle one light; the key shows its name and lights up when on. Rename it in Stream Deck if the light's own name is too long for a key |
| **All Lights** | Everything off — or back on when all are off |
| **Brightness** | A read-only readout of the current level on a key. On **Stream Deck +**, turn the dial to brighten or dim every light by the same amount from where each one is, so a light set brighter or dimmer than the rest keeps that difference (one that reaches 100% or 1% stops there while the others carry on). Tap or push the dial to step through each light that's on and turn just that one; a tap past the last light goes back to **All**, and so does leaving the dial alone for five seconds, so at rest it always means the whole room. The touch strip shows a row for each light on **All** and a single bar on one light. The app's slider and the MIDI fader are absolute: they put every light at the slider's level (100% is 100% on every light) |
| **Palette** | Step to the next or previous palette — or warmer/cooler in Warmness mode. Each key shows where you'll land. A key can also jump straight to one palette. On **Stream Deck +** the dial turns through palettes or temperatures, the touch strip shows the current one, and pushing it switches mode. Holding a finger on the touch strip switches mode too; a quick tap there does nothing, so brushing the strip cannot change the room |
| **Color Mode** | Switch between **Warmness** (one adjustable white), **Palette** (a gradient across your lights) and **Solid Color** (one shared color). The key shows the current mode, its colors, and which mode a press moves to. Works as a key or a **Stream Deck +** dial: push the dial, or hold a finger on the touch strip, for the next mode (a quick tap on the strip does nothing) |
| **Monitor Bar** | A **Stream Deck +** dial for a monitor light bar (H2800). Push it to step through the front light's **Warmness** and **Level** (the same two as the app's front sliders), the whole bar's **Brightness**, and **Scene**; turn to adjust whichever the touch strip names. On Scene a slow turn moves one scene a click and a fast spin skips ahead. The Scene page plays Govee's effects for the bar (Cyber, Colorful, Esports, Flow and the rest) on its back light. Turn past the last scene, or back before the first, and the bar follows the room's colors again |
| **Color Fade** | Start or stop the slow fade — the key says which it will do. Starting it from Warmness mode returns to your palette first |
| **Pattern** | Switch between one shared color and a gradient across your lights — the key says which it will do |
| **Tapo Plug** | Switch a TP-Link Tapo smart plug (P110, P115) on or off. The key shows the plug's name and, while it's on, how many watts it is drawing right now. Works without Lightwave running — see [Tapo plugs](#tapo-plugs) |
| **Vacuum** | Start or pause a Dreame robot vacuum, or send it home. The key shows its battery and what it's doing. See [Dreame vacuum](#dreame-vacuum) |
| **Vacuum Status** | For the **Stream Deck Neo** info bar: the Dreame vacuum's state, battery, and the minutes and area cleaned in the current run. It shows the account's one vacuum. Needs Stream Deck 7.6 or later. See [Dreame vacuum](#dreame-vacuum) |
| **Light Sweep** | A **Stream Deck +** dial. Turn right and your lights come up one at a time in pad order; turn left and they go back down, last one first. Push for all off, or all on; holding a finger on the touch strip does the same, and a quick tap there does nothing |
| **Light Brightness** | A **Stream Deck +** dial for each light on its own. Turn to dim or brighten the light named on the touch strip, above or below the rest of the room; push to move to the next light that's on (lights that are off are skipped). The Brightness dial moves every light together and keeps each one's difference; the app's slider and the MIDI fader put every light back on the one level |
| **Light Color** | A **Stream Deck +** dial that gives each light its own color. Turn to step the light through palettes — the touch strip previews the palette, outlining the color a single-color bulb takes from it — or warmer and cooler on a white. Tap the touch strip to switch the light between following the **Room**, a **Palette** of its own and a **Warmness** (white) of its own; push to move to the next light that's on. Pushing either light dial moves both, so they always adjust the same light. Changing the room's palette, warmness or mode puts every light back on the **Room** |

### The Status key

A live, animated readout of your lighting, drawn in the Lightwave style — neon waves over a dark grid:

![Status key in several states](docs/img/indicator-states.png)

- **The headline** answers what's on right now. One light lit gets **named**, in the largest type that fits; several are counted as **"5 OF 8 ON"**; nothing lit reads **"ALL OFF"**
- **Brightness and palette**, on the line below — the percentage dimmed, since it's context rather than the headline, with the palette's name beside it
- **Swatch strip** — the palette's exact colors, currently in play
- **Pattern, top-left** — stepped bars in the palette's colors when the gradient is spread across your lights, one solid block when they all share a color
- **Dot, top-right** — glowing and pulsing while the color fade runs, a hollow ring when idle
- **Fader, along the bottom** — the pool's brightness; it dims when every light is off, since the level is then only what the lights will return to
- **The wave** drifts gently behind it all, and speeds up while the fade is running

Press it to turn everything off, or bring back the lights that were on last. In Warmness mode it shows the temperature in place of the palette.

### Tapo plugs

The **Tapo Plug** key drives TP-Link Tapo plugs through [python-kasa](https://github.com/python-kasa/python-kasa), so it needs a one-time Python setup. It doesn't depend on Lightwave or your Govee lights; a deck can use it on its own.

```bash
./streamdeck/setup-tapo.sh        # macOS; Windows: .\streamdeck\setup-tapo.ps1
```

This creates a Python environment (needs Python 3.11+, or [uv](https://docs.astral.sh/uv/)) with python-kasa installed, kept next to Lightwave's other data so reinstalling the plugin doesn't remove it.

Then add a **Tapo Plug** key and, in its inspector:

1. Enter your **TP-Link (Tapo) account email and password** — current Tapo firmware refuses local control without them. They're saved once for all Tapo keys, in Stream Deck's plugin settings on this computer rather than in the profile.
2. Press **Find** to list the plugs on your network by name, and pick one — or type its address. Give the plug a fixed address in your router so the key keeps finding it.

The key reads the plug every few seconds, so the wattage is live. A key that can't show a reading says why instead: **OFFLINE**, **NO LOGIN**, **BAD LOGIN**, **NOT SET UP** (run the setup script), or **SET PLUG** (pick a plug in the inspector). Plugs without a power meter just show **ON**. Other plugs python-kasa supports, such as Kasa plugs, should work the same way.

### Dreame vacuum

The **Vacuum** key drives a Dreame robot vacuum through the Dreamehome cloud. Dreame publishes no API, so this uses the protocol code from [Tasshack/dreame-vacuum](https://github.com/Tasshack/dreame-vacuum) (MIT), fetched at a pinned commit. It signs in as the Dreamehome app does, so it needs your internet connection and your Dreamehome account, and a Dreame app update could break it. Like the Tapo key, it works without Lightwave running.

```bash
./streamdeck/setup-dreame.sh      # macOS
```

This creates a separate Python environment (Python 3.11+, or [uv](https://docs.astral.sh/uv/)) and downloads the three protocol files. To check that your account signs in before touching Stream Deck, run `streamdeck/dreame_probe.py` with that environment's Python; it lists your vacuums and changes nothing.

Then add a **Vacuum** key and, in its inspector, enter your **Dreamehome email and password** and the **region** your account was created in, and press **Find**. The vacuum has to be in the Dreamehome app, not only in Google Home. A press starts the vacuum, or pauses it while it is cleaning; or set the key to **Return to dock**, or to **Clean one room**. A room key takes the room's number from the vacuum's own map (not the name in the app, which the plugin can't read), so you find it by trying 1, 2, 3 and watching where it goes. Then type the names into the inspector's **Room names** box, one per line (`1 = Living Room`): the room picker lists them by name, and the key shows the name instead of the number. Suction and water are whatever the vacuum is set to now. The key is checked every 10 seconds and shows the battery, with CLEANING, PAUSED, RETURNING, DOCKED and so on beneath. Like the Tapo key it says why when it can't: **NO LOGIN**, **BAD LOGIN**, **OFFLINE**, **NOT SET UP**, **SET VACUUM**. A wrong password is retried only every five minutes, to stay clear of an account lockout.

**Info bar (Stream Deck Neo).** Drag **Vacuum Status** onto the Neo's info bar. It needs no settings of its own: it uses the Dreamehome login from any Vacuum key's inspector and shows the one vacuum on that account. It reads the vacuum every 10 seconds. The plugin as a whole now requires Stream Deck 7.6 or later, the first version with info bar actions.

### Install

```bash
./streamdeck/build.sh --install          # macOS
# Windows:  .\streamdeck\build.ps1 -Install
```

Then open Stream Deck and drag **Lightwave** actions onto your keys. A ready-made two-page layout is included — open `streamdeck/Lightwave.streamDeckProfile` to import it, then set which light each key controls.

**Stream Deck keys stay in sync.** Turn a light off from the app, the numpad, or the Govee app, and the key updates. Lightwave must be running; the plugin reconnects on its own if you restart it.

---

## Everything talks to everything

Every control drives the same shared state, so nothing gets out of step:

```
  Keypad / dial  ─┐
  Stream Deck    ─┼──►  Lightwave  ──┬──►  Wi-Fi (LAN)  ──►  your lights
  The app window ─┘                  └──►  Bluetooth    ──┘
```

Dim with the knob and the on-screen slider moves. Toggle a light on the deck and the app's pad lights up.

---

## Troubleshooting

**No lights found.** Enable LAN Control in the Govee app, confirm this computer is on the same network as the lights, then **Scan LAN + BLE**. If your lights are on a guest network or separate VLAN, move them to the same subnet — network isolation blocks local discovery.

**A light shows "no link."** It's known from your Govee account but hasn't answered locally. Check that it's powered on and in Bluetooth range, or enable LAN Control.

**Bluetooth lights don't appear.** Grant Bluetooth permission (**System Settings → Privacy & Security → Bluetooth** on macOS; **Settings → Privacy & security → Bluetooth** on Windows). Bluetooth range is much shorter than Wi-Fi.

**Names show as model numbers** (like "H6072"). Add your Govee API key in the **Account** tab and rescan. Lights not registered in your Govee account have no name to fetch — rename them yourself with the **✎** button.

**The dial does nothing.** See [the warning above](#️-if-your-dial-doesnt-do-anything) — it's almost always the controller's firmware mapping.

**Stream Deck keys and dials say "Lightwave not running."** Lightwave has quit or was never started. Start it; they recover automatically.

---

## Privacy

Lightwave runs entirely on your machine. Light commands go directly to your lights over your own network or Bluetooth — never through a server. Your Govee API key is stored locally and used only to fetch device names. If a monitor light bar is bound, Lightwave also downloads that model's scene list from Govee (no account or key involved) and keeps a copy locally.

---

## Building from source

Go, Node, and [Wails](https://github.com/wailsapp/wails) required:

```bash
./scripts/build.sh              # macOS app
./streamdeck/build.sh --install # Stream Deck plugin
```

On Windows 11 (from PowerShell, with a CGO-capable gcc on PATH as [Wails documents](https://wails.io/docs/gettingstarted/installation)):

```powershell
.\scripts\build.ps1
.\streamdeck\build.ps1 -Install
```

Architecture, the local protocols, and development notes are in [docs/DEVELOPING.md](docs/DEVELOPING.md).

---

## License

MIT — see [LICENSE](LICENSE).

Lightwave is an independent project. It is not affiliated with, endorsed by, or supported by Govee or Elgato. Govee and Elgato are trademarks of their respective owners.
