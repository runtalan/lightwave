package main

import (
	"encoding/json"
	"reflect"
	"testing"

	"lightwave/internal/color"
	"lightwave/internal/config"
)

// Each bound pad carries the colours its lamp draws from, so the HUD can light
// it in them: the room's for a lamp that follows the room, its own palette or
// white for one set apart, and nothing for an empty pad.
func TestPadsCarryTheirLampsColours(t *testing.T) {
	a := roomApp(50, "192.0.2.10", "192.0.2.11", "192.0.2.12")
	a.slots[1].Color, a.slots[1].Palette = config.LampPalette, "Deep Oranges"
	a.slots[2].Color, a.slots[2].Kelvin = config.LampWarm, 3200

	st := a.snapshot()
	room := tintOf(a.engine.Palette().Colors)
	if got := st.Slots[0].Tint; !reflect.DeepEqual(got, room) || len(got) == 0 {
		t.Fatalf("a lamp following the room has tint %v, want the room's %v", got, room)
	}
	if st.Slots[0].Color != "" || st.Slots[0].Palette != "" {
		t.Fatalf("a lamp following the room is marked as set apart: %+v", st.Slots[0])
	}

	i, ok := color.IndexOf("Deep Oranges")
	if !ok {
		t.Fatal("no Deep Oranges palette")
	}
	if got, want := st.Slots[1].Tint, tintOf(color.Palettes[i].Colors); !reflect.DeepEqual(got, want) {
		t.Fatalf("own palette: tint %v, want %v", got, want)
	}
	if st.Slots[1].Color != config.LampPalette || st.Slots[1].Palette != "Deep Oranges" {
		t.Fatalf("own palette is not named: %+v", st.Slots[1])
	}
	if reflect.DeepEqual(st.Slots[1].Tint, room) {
		t.Fatal("a lamp on its own palette looks like the room")
	}

	if got := st.Slots[2].Tint; len(got) != 1 || st.Slots[2].Kelvin != 3200 || st.Slots[2].Color != config.LampWarm {
		t.Fatalf("own white: %+v", st.Slots[2])
	}
	if st.Slots[3].Tint != nil {
		t.Fatalf("an empty pad has a tint: %v", st.Slots[3].Tint)
	}
	for _, c := range st.Slots[0].Tint {
		if len(c) != 7 || c[0] != '#' {
			t.Fatalf("tint %q is not #rrggbb", c)
		}
	}

	// In Warmness mode the room is one white, and a lamp with its own palette
	// still shows that palette.
	a.warmMode, a.warmness = true, 2700
	st = a.snapshot()
	if got := st.Slots[0].Tint; len(got) != 1 {
		t.Fatalf("in Warmness mode a room lamp has tint %v, want one white", got)
	}
	if len(st.Slots[1].Tint) < 2 {
		t.Fatalf("in Warmness mode the lamp on its own palette lost it: %v", st.Slots[1].Tint)
	}
}

// The phone page can switch colour mode by name, as the HUD's mode switch
// does, and anything that is not a mode is refused.
func TestPhoneCanSetTheColourMode(t *testing.T) {
	a := roomApp(50)
	a.gradient = true
	arg := func(v any) []json.RawMessage {
		b, _ := json.Marshal(v)
		return []json.RawMessage{b}
	}
	out, err := a.webCall("SetColorMode", arg("solid"))
	if err != nil {
		t.Fatal(err)
	}
	if st := out.(HUDState); st.Gradient || st.WarmMode {
		t.Fatalf("after solid: gradient=%v warm=%v", st.Gradient, st.WarmMode)
	}
	if _, err := a.webCall("SetColorMode", arg("warmness")); err != nil {
		t.Fatal(err)
	}
	if !a.warmMode {
		t.Fatal("warmness was not set")
	}
	for _, bad := range [][]json.RawMessage{arg("disco"), arg(3), nil} {
		if _, err := a.webCall("SetColorMode", bad); err == nil {
			t.Fatalf("SetColorMode accepted %s", bad)
		}
	}
	if !a.warmMode {
		t.Fatal("a refused call changed the mode")
	}
}
