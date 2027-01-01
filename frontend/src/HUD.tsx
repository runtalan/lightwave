import { useEffect } from 'react'
import {
  ToggleAll,
  CycleColor,
  Quit,
  SetMIDIListening,
  SetPalette,
  ToggleWarmMode,
  ToggleGradient,
  HideHUD,
  OpenConfig,
  ToggleSlot,
} from '../wailsjs/go/main/App'
import { BrightnessSlider, FrontLevelSlider, FrontWarmthSlider, TitleBar, WarmnessSlider } from './chrome'
import { NUMPAD_ORDER, type HUDState } from './types'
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

export function HUD({ state }: Props) {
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
      // Period / numpad decimal: quit outright, unlike Enter which only hides.
      if (e.code === 'Period' || e.code === 'NumpadDecimal' || e.key === '.') {
        e.preventDefault()
        void Quit()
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
          <p className="eyebrow">lightwave</p>
          {/* The palette name is a dropdown: +/− still cycle, but every
              palette is one pick away. Styled as the h1 it replaced, with the
              arrow overlaying the select's padding so clicking it opens the
              menu. */}
          <h1 className="palette-pick">
            {state.warmMode ? (
              <button type="button" className="mode-heading" onClick={() => void ToggleWarmMode()}>Warmness</button>
            ) : (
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
            )}
            <span className="palette-arrow" aria-hidden="true">
              ▾
            </span>
          </h1>
          <button type="button" className="mode-toggle" onClick={() => void ToggleWarmMode()}>
            {state.warmMode ? 'LightWave mode' : 'Warmness mode'}
          </button>
          <p className={`mode-chip ${state.gradient ? 'on' : ''}`}>
            {state.gradient ? 'GRADIENT' : 'SINGLE'}
          </p>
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
          the only way to reach fades, palettes and all-off. Entries that only
          make sense on the desktop are marked so the web build can drop
          them. */}
      <ul className="keymap" aria-label="Shortcuts">
        <li>
          <button type="button" className="keycap" onClick={() => void ToggleWarmMode()}>
            <kbd className={state.warmMode ? 'live' : ''}>*</kbd>
            <span>{state.warmMode ? 'warmness' : 'LightWave mode'}</span>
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
        <li>
          <button type="button" className="keycap" onClick={() => void ToggleGradient()}>
            <kbd className={state.gradient ? 'live' : ''}>/</kbd>
            <span>{state.gradient ? 'gradient' : 'single'}</span>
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
          <button type="button" className="keycap" onClick={() => void Quit()}>
            <kbd>.</kbd>
            <span>quit</span>
          </button>
        </li>
      </ul>

      <div className="grid" role="grid" aria-label="Active pool">
        {NUMPAD_ORDER.map((n) => {
          const slot = slotByNumber(state, n)
          const mapped = Boolean(slot?.deviceId)
          return (
            <button
              key={n}
              type="button"
              className={`tile ${slot?.active ? 'ignited' : ''} ${mapped ? '' : 'ghosted'}`}
              onClick={() => mapped && void ToggleSlot(n)}
              disabled={!mapped}
            >
              <span className="pad">{n}</span>
              <span className="name">{mapped ? slot?.name : '—'}</span>
              {mapped && slot?.model && <span className="model">{slot.model}</span>}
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

      <footer className="hud-foot">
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
        <span className="dim">+ / − {state.warmMode ? 'warmth' : 'palette'} · / {state.gradient ? 'gradient' : 'single'} · 1–9 pool</span>
      </footer>
    </div>
  )
}
