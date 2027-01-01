import { useEffect, useRef, useState, type CSSProperties } from 'react'
import {
  ToggleAll,
  ToggleDance,
  CycleColor,
  Quit,
  SetColorMode,
  SetMIDIListening,
  SetPalette,
  ToggleWarmMode,
  ToggleGradient,
  HideHUD,
  OpenConfig,
  ToggleSlot,
} from '../wailsjs/go/main/App'
import { BrightnessSlider, FrontLevelSlider, FrontWarmthSlider, TitleBar, WarmnessSlider } from './chrome'
import { NUMPAD_ORDER, colorMode, type ColorMode, type HUDState, type SlotView } from './types'
import { slotByNumber } from './lib'

type Props = {
  state: HUDState
  onState: (s: HUDState) => void
}

const KEY_TO_SLOT: Record<string, number> = {
  Digit1: 1,
  Digit2: 2,
  Digit3: 3,
  Digit4: 4,
  Digit5: 5,
  Digit6: 6,
  Digit7: 7,
  Digit8: 8,
  Digit9: 9,
  Numpad1: 1,
  Numpad2: 2,
  Numpad3: 3,
  Numpad4: 4,
  Numpad5: 5,
  Numpad6: 6,
  Numpad7: 7,
  Numpad8: 8,
  Numpad9: 9,
}

function keyToSlot(e: KeyboardEvent): number | null {
  return KEY_TO_SLOT[e.code] ?? null
}

// The three colour modes, under the names the Stream Deck keys and dials use.
const MODES: { id: ColorMode; label: string }[] = [
  { id: 'warmness', label: 'Warmness' },
  { id: 'palette', label: 'Palette' },
  { id: 'solid', label: 'Solid' },
]

// A lit pad glows in the colours its lamp is drawing from, so the grid shows
// which lamps follow the room and which have been set apart.
function lampTint(slot: SlotView | undefined): CSSProperties | undefined {
  const tint = slot?.tint
  if (!tint || tint.length === 0) return undefined
  return {
    '--lamp-a': tint[0],
    '--lamp-b': tint[Math.floor(tint.length / 2)],
    '--lamp-c': tint[tint.length - 1],
  } as CSSProperties
}

// What sets a lamp apart from the room, for the line under its name: a colour
// of its own, and a level of its own. Empty while it simply follows the room.
function lampApart(slot: SlotView | undefined, brightness: number): string {
  if (!slot) return ''
  const parts: string[] = []
  if (slot.color === 'palette' && slot.palette) parts.push(slot.palette)
  if (slot.color === 'warm' && slot.kelvin) parts.push(`${slot.kelvin}K white`)
  if (slot.trim > 0 && slot.trim !== 100) {
    const level = Math.min(100, Math.max(1, Math.round((Math.max(1, brightness) * slot.trim) / 100)))
    parts.push(`${level}%`)
  }
  return parts.join(' · ')
}

export function HUD({ state }: Props) {
  const mode = colorMode(state)

  // Quitting takes two presses of the period key (or its legend entry): the
  // first asks, the second within a couple of seconds quits. It sits beside
  // 0 and Enter on a numpad, and one stray press used to close the app and
  // take the Stream Deck's controls with it.
  const [quitAsked, setQuitAsked] = useState(false)
  const quitTimer = useRef<number | undefined>(undefined)
  const askQuit = useRef(() => {})
  askQuit.current = () => {
    if (quitAsked) {
      void Quit()
      return
    }
    setQuitAsked(true)
    window.clearTimeout(quitTimer.current)
    quitTimer.current = window.setTimeout(() => setQuitAsked(false), 2500)
  }
  useEffect(() => () => window.clearTimeout(quitTimer.current), [])

  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      // Every HUD shortcut below is an unmodified keypress. Without this guard
      // Cmd-S toggled a light on its way to App's save handler, and Cmd-. quit.
      if (e.metaKey || e.ctrlKey || e.altKey) return
      if (e.key === 'Enter' || e.code === 'NumpadEnter') {
        e.preventDefault()
        void HideHUD()
        return
      }
      // Activity pings are handled once, app-wide, by bindWindowActivity;
      // a second ping per keystroke here just doubled the bridge traffic.
      // Period / numpad decimal: quit, unlike Enter which only hides. Asked
      // for twice, and never by a held key repeating.
      if (e.code === 'Period' || e.code === 'NumpadDecimal' || e.key === '.') {
        e.preventDefault()
        if (!e.repeat) askQuit.current()
        return
      }
      if (e.key === 'f' || e.key === 'F') {
        e.preventDefault()
        if (!e.repeat) void ToggleDance()
        return
      }
      // Star / asterisk: numpad *, or Shift+8 on the number row.
      if (e.code === 'NumpadMultiply' || e.key === '*') {
        e.preventDefault()
        if (!e.repeat) void ToggleWarmMode()
        return
      }
      if (e.code === 'Digit0' || e.code === 'Numpad0') {
        e.preventDefault()
        if (!e.repeat) void ToggleAll()
        return
      }
      const slot = keyToSlot(e)
      if (slot) {
        e.preventDefault()
        // A held key repeats, which would flash the light on and off.
        if (!e.repeat) void ToggleSlot(slot)
        return
      }
      if (e.code === 'NumpadAdd' || e.key === '+') {
        e.preventDefault()
        void CycleColor(1)
        return
      }
      if (e.code === 'NumpadSubtract' || e.key === '-') {
        e.preventDefault()
        void CycleColor(-1)
        return
      }
      if (e.code === 'Slash' || e.code === 'NumpadDivide' || e.key === '/') {
        e.preventDefault()
        if (!e.repeat) void ToggleGradient()
        return
      }
      if (e.key === ',' || e.key === 'g' || e.key === 'G') {
        e.preventDefault()
        void import('./Config')
        void OpenConfig()
      }
    }
    // Mouse motion is already relayed (throttled) by bindWindowActivity in
    // App; a second mousemove listener here doubled the per-event IPC.
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('keydown', onKey)
    }
  }, [])

  return (
    <div className="panel hud">
      <TitleBar />
      <header className="mast compact no-drag" data-no-drag>
        <div>
          {/* The heading is what the room is showing. In a colour mode that is
              the palette, and it is a dropdown: +/− still cycle, but every
              palette is one pick away, with the arrow overlaying the select's
              padding so clicking it opens the menu. In Warmness it is the
              white itself, and plain text: there is nothing to pick. */}
          <h1 className="palette-pick">
            {state.warmMode ? (
              <span>{state.warmness}K white</span>
            ) : (
            <>
            <select
              aria-label="Palette"
              value={state.paletteIndex}
              onChange={(e) => void SetPalette(Number(e.target.value))}
            >
              {state.paletteNames.length > 0 ? (
                state.paletteNames.map((name, i) => (
                  <option key={name} value={i}>
                    {name}
                  </option>
                ))
              ) : (
                <option value={state.paletteIndex}>{state.paletteName}</option>
              )}
            </select>
            <span className="palette-arrow" aria-hidden="true">
              ▾
            </span>
            </>
            )}
          </h1>
          {/* One control says which mode the room is in and switches it. It
              replaces a link that named the mode a click would go to beside a
              key label that named the mode the room was in. */}
          <div className="mode-switch" role="group" aria-label="Color mode">
            {MODES.map((m) => (
              <button
                key={m.id}
                type="button"
                className={mode === m.id ? 'on' : ''}
                aria-pressed={mode === m.id}
                onClick={() => {
                  if (mode !== m.id) void SetColorMode(m.id)
                }}
              >
                {m.label}
              </button>
            ))}
          </div>
        </div>
        <button
          type="button"
          className="config-launch"
          onPointerEnter={() => {
            void import('./Config')
          }}
          onFocus={() => {
            void import('./Config')
          }}
          onClick={() => void OpenConfig()}
        >
          Config
        </button>
      </header>

      {/* The legend doubles as controls. On the desktop this just means a key
          can also be clicked; on a phone, where there is no keyboard, it is
          how to step palettes and reach all-off. Entries that only make sense
          on the desktop are marked so the web build can drop them: that
          includes the two mode keys, which the mode switch above already
          covers by tap. A mode key's label never changes; its cap lights while
          that mode is on. */}
      <ul className="keymap" aria-label="Shortcuts">
        <li data-desktop-only>
          <button type="button" className="keycap" onClick={() => void ToggleWarmMode()}>
            <kbd className={mode === 'warmness' ? 'live' : ''}>*</kbd>
            <span>warmness</span>
          </button>
        </li>
        <li>
          <button type="button" className="keycap" onClick={() => void CycleColor(1)}>
            <kbd>+</kbd>
            <span>{state.warmMode ? 'warmer' : 'palette +'}</span>
          </button>
        </li>
        <li>
          <button type="button" className="keycap" onClick={() => void CycleColor(-1)}>
            <kbd>−</kbd>
            <span>{state.warmMode ? 'cooler' : 'palette −'}</span>
          </button>
        </li>
        <li data-desktop-only>
          <button type="button" className="keycap" onClick={() => void ToggleGradient()}>
            <kbd className={mode === 'solid' ? 'live' : ''}>/</kbd>
            <span>solid</span>
          </button>
        </li>
        {/* The fade runs on colours, so in Warmness mode there is nothing for
            it to do and the entry says so by being unavailable. */}
        <li>
          <button
            type="button"
            className="keycap"
            disabled={mode === 'warmness'}
            title={mode === 'warmness' ? 'The fade runs on colors, not on a white' : undefined}
            onClick={() => void ToggleDance()}
          >
            <kbd className={state.dancing ? 'live' : ''}>F</kbd>
            <span>fade</span>
          </button>
        </li>
        <li>
          <button type="button" className="keycap" onClick={() => void ToggleAll()}>
            <kbd>0</kbd>
            <span>all on/off</span>
          </button>
        </li>
        <li data-desktop-only>
          <button type="button" className="keycap" onClick={() => void HideHUD()}>
            <kbd>Enter</kbd>
            <span>minimize</span>
          </button>
        </li>
        <li data-desktop-only>
          <button type="button" className="keycap" onClick={() => askQuit.current()}>
            <kbd className={quitAsked ? 'live' : ''}>.</kbd>
            <span role="status">{quitAsked ? 'again to quit' : 'quit'}</span>
          </button>
        </li>
      </ul>

      <div className="grid lights" role="group" aria-label="Lights">
        {NUMPAD_ORDER.map((n) => {
          const slot = slotByNumber(state, n)
          const mapped = Boolean(slot?.deviceId)
          const apart = mapped ? lampApart(slot, state.brightness) : ''
          return (
            <button
              key={n}
              type="button"
              className={`tile ${slot?.active ? 'ignited' : ''} ${mapped ? '' : 'ghosted'}`}
              style={mapped ? lampTint(slot) : undefined}
              aria-pressed={mapped ? Boolean(slot?.active) : undefined}
              onClick={() => mapped && void ToggleSlot(n)}
              disabled={!mapped}
            >
              <span className="pad">{n}</span>
              <span className="name">{mapped ? slot?.name : '—'}</span>
              {/* A lamp set apart from the room says how; one that follows
                  it shows its model, as before. */}
              {apart ? (
                <span className="apart">{apart}</span>
              ) : (
                mapped && slot?.model && <span className="model">{slot.model}</span>
              )}
              {mapped && !slot?.ip && <span className="warn">no link</span>}
              {mapped && slot?.ip?.startsWith('ble:') && <span className="linkway">BLE</span>}
            </button>
          )
        })}
      </div>

      <BrightnessSlider value={state.brightness} />
      {state.warmMode && <WarmnessSlider value={state.warmness} />}
      {state.frontLight && <FrontLevelSlider value={state.frontLevel} />}
      {state.frontLight && <FrontWarmthSlider value={state.frontWarmth} />}

      <footer className="hud-foot" data-desktop-only>
        <span className="midi-status">
          <span className={state.midiConnected ? 'ok' : 'dim'}>
            {!state.midiListening
              ? 'midi stopped'
              : state.midiConnected
                ? `midi · ${state.midiPort}`
                : 'midi silent'}
          </span>
          {/* Start also rescans, so it doubles as "look again" for a
              controller plugged in after launch. */}
          <button
            type="button"
            className="midi-toggle"
            data-desktop-only
            onClick={() => void SetMIDIListening(!state.midiListening)}
          >
            {state.midiListening ? 'stop' : 'start'}
          </button>
        </span>
        {/* The keys above have their own legend; this is the one shortcut
            it leaves out. */}
        <span className="dim">1–9 switch a light</span>
      </footer>
    </div>
  )
}
