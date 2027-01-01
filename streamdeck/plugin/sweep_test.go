package main

import (
	"strings"
	"testing"
)

import "lightwave-sd/internal/lw"

// pads builds a state from a pad-number -> lit map. Unlisted pads are unbound,
// which is the case that matters: the knob walks bound lights, not pad slots.
func pads(lit map[int]bool) lw.State {
	var st lw.State
	for n := 1; n <= 9; n++ {
		on, bound := lit[n]
		st.Pads = append(st.Pads, lw.Pad{Number: n, Bound: bound, On: on})
	}
	return st
}

func TestSweepStepFillsInPadOrder(t *testing.T) {
	st := pads(map[int]bool{1: false, 2: false, 3: false})
	for _, want := range []int{1, 2, 3} {
		pad, on, done := sweepStep(st, 3)
		if done || !on || pad != want {
			t.Fatalf("got pad=%d on=%v done=%v, want pad=%d on", pad, on, done, want)
		}
		st.Pad(pad).On = true
	}
	if _, _, done := sweepStep(st, 3); !done {
		t.Fatalf("target reached but sweep not done")
	}
}

func TestSweepStepEmptiesInReverse(t *testing.T) {
	st := pads(map[int]bool{1: true, 2: true, 3: true})
	for _, want := range []int{3, 2, 1} {
		pad, on, done := sweepStep(st, 0)
		if done || on || pad != want {
			t.Fatalf("got pad=%d on=%v done=%v, want pad=%d off", pad, on, done, want)
		}
		st.Pad(pad).On = false
	}
	if _, _, done := sweepStep(st, 0); !done {
		t.Fatalf("all off but sweep not done")
	}
}

// Unbound pads are skipped, so a gap in the pad grid does not stall the walk.
func TestSweepStepSkipsUnboundPads(t *testing.T) {
	st := pads(map[int]bool{2: false, 5: false, 9: false})
	pad, on, done := sweepStep(st, 1)
	if done || !on || pad != 2 {
		t.Fatalf("got pad=%d on=%v done=%v, want pad=2 on", pad, on, done)
	}
}

// The knob targets a count, not a particular set: a pad switched on out of
// order elsewhere counts towards the target instead of being shuffled into pad
// order, so the knob does not fight whoever turned it on.
func TestSweepStepCountsLightsWhereverTheyAre(t *testing.T) {
	st := pads(map[int]bool{1: false, 2: false, 3: true, 4: false})
	if _, _, done := sweepStep(st, 1); !done {
		t.Fatalf("one light lit and one wanted: expected no step")
	}
	pad, on, done := sweepStep(st, 2)
	if done || !on || pad != 1 {
		t.Fatalf("got pad=%d on=%v done=%v, want pad=1 on", pad, on, done)
	}
}

func TestMonitorCmdPicksTheKnobsJob(t *testing.T) {
	st := lw.State{
		Warmness:    3000,
		FrontWarmth: 4000,
		FrontLevel:  80,
		Brightness:  50,
		Pads: []lw.Pad{
			{Number: 1, Bound: true, On: true, Trim: 100, Level: 50},
			// Brighter than the room, where the main dial can leave it.
			{Number: 9, Bound: true, On: true, Front: true, Trim: 160, Level: 80},
		},
	}
	for _, c := range []struct {
		knob  string
		warm  bool
		ticks int
		want  string
	}{
		{knobTemperature, false, 2, "FRONT_WARMTH 3800"}, // clockwise is warmer
		{knobTemperature, false, -1, "FRONT_WARMTH 4100"},
		{knobTemperature, true, 1, "FRONT_WARMTH 3900"}, // the bar's own, not the room's
		{knobBrightness, false, 3, "LEVEL 9 86"},        // on from where it is, not from the slider
		{knobBrightness, true, -50, "LEVEL 9 1"},        // never 0: that would be off
		{knobBrightness, false, 0, ""},
		{knobFrontLevel, false, 5, "FRONT_LEVEL 90"}, // the front light alone, from where it is
		{knobFrontLevel, false, 50, "FRONT_LEVEL 100"},
		{knobFrontLevel, true, -50, "FRONT_LEVEL 1"}, // never 0: that would be off
		{knobScene, false, 1, "BAR_SCENE 1"},         // one click, one scene
		{knobScene, false, 2, "BAR_SCENE 2"},
		{knobScene, false, 3, "BAR_SCENE 6"}, // a fast spin covers more ground
		{knobScene, false, -4, "BAR_SCENE -12"},
		{knobScene, false, 9, "BAR_SCENE 20"}, // but never a leap through the whole list
		{knobScene, true, -1, "BAR_SCENE -1"}, // scenes play in Warmness mode too
	} {
		st.WarmMode = c.warm
		got, ok := monitorCmd(st, c.knob, c.ticks)
		if !ok || got != c.want {
			t.Fatalf("knob=%q warm=%v ticks=%d: %q ok=%v, want %q", c.knob, c.warm, c.ticks, got, ok, c.want)
		}
	}
	// A Lightwave too old to report the front level: count down from full.
	st.FrontLevel = 0
	if got, _ := monitorCmd(st, knobFrontLevel, -1); got != "FRONT_LEVEL 98" {
		t.Fatalf("front level from an unknown start = %q, want FRONT_LEVEL 98", got)
	}
	st.Pads[1].Front = false
	if _, ok := monitorCmd(st, knobTemperature, 1); ok {
		t.Fatal("no front-light lamp bound, but the dial claimed one")
	}
}

func TestMonitorPushWalksEveryPage(t *testing.T) {
	k, seen := knobTemperature, []string{}
	for range monitorKnobs {
		k = nextKnob(k)
		seen = append(seen, k)
	}
	if strings.Join(seen, ",") != "frontlevel,brightness,scene," {
		t.Fatalf("pages = %q", seen)
	}
	if nextKnob("bogus") != knobTemperature {
		t.Fatal("an unknown saved page must fall back to temperature")
	}
}
