package main

import (
	"testing"
	"time"

	"lightwave-sd/internal/lw"
	"lightwave-sd/internal/sd"
)

// A pad key's title follows the light: picking another pad, renaming the
// light, or binding one to an empty pad writes the new name, and nothing is
// written when nothing changed.
func TestPadTitleFollowsTheLight(t *testing.T) {
	inst := &instance{}
	desk := &lw.Pad{Number: 7, Name: "Desk", Bound: true, Link: "lan"}
	steps := []struct {
		pad   *lw.Pad
		n     int
		write bool
		want  string
	}{
		{desk, 7, true, "Desk"},
		{desk, 7, false, "Desk"},
		{&lw.Pad{Number: 2, Name: "Bed", Bound: true, Link: "ble"}, 2, true, "Bed"},
		{&lw.Pad{Number: 2}, 2, true, "pad 2\nunbound"},
		{&lw.Pad{Number: 2}, 2, false, "pad 2\nunbound"},
		{&lw.Pad{Number: 2, Name: "Bed", Bound: true}, 2, true, "Bed\n(no link)"},
		{nil, 9, true, "pad 9\nunbound"},
	}
	for i, s := range steps {
		want := padTitle(s.pad, s.n)
		if want != s.want {
			t.Fatalf("step %d: title %q, want %q", i, want, s.want)
		}
		if got := inst.takeTitle(want); got != s.write {
			t.Fatalf("step %d (%q): write = %v, want %v", i, want, got, s.write)
		}
	}
}

// What the plugin wrote is not the user's title, including the "(no link)"
// line; anything else is, and is then left alone.
func TestTypedTitleIsLeftAlone(t *testing.T) {
	inst := &instance{}
	inst.takeTitle("Desk")
	inst.takeTitle("Bed\n(no link)")
	for _, mine := range []string{"Bed\n(no link)", "Desk"} {
		if inst.titleIsUsers(mine) {
			t.Fatalf("%q was written by the plugin", mine)
		}
	}
	if !inst.titleIsUsers("B") || !inst.titleIsUsers("") {
		t.Fatal("a typed or cleared title is the user's")
	}
	inst.custom = true
	if inst.takeTitle("Lamp") {
		t.Fatal("a key with a typed title must not be retitled")
	}
}

func sweepPlugin(lit, bound int) *plugin {
	st := lw.State{}
	for n := 1; n <= bound; n++ {
		st.Pads = append(st.Pads, lw.Pad{Number: n, Bound: true, On: n <= lit})
	}
	return &plugin{state: st, haveState: true, sweepWake: make(chan struct{}, 1), contexts: map[string]*instance{}}
}

func turn(ticks int) sd.Event {
	ev := sd.Event{Context: "dial"}
	ev.Payload.Ticks = ticks
	return ev
}

// Pushing the Sweep dial ends a walk, and the next turn counts from the room
// as the push left it, however soon it comes.
func TestSweepPushEndsTheWalkAndReanchors(t *testing.T) {
	p := sweepPlugin(0, 8)
	p.sweepTarget, p.sweepAt = 3, time.Now() // a walk towards three, just asked for
	p.contexts["dial"] = &instance{context: "dial", action: actSweep}
	// The push itself, without the socket: what press does before the command.
	p.mu.Lock()
	p.sweepTarget, p.sweepAt = sweepStopped, time.Time{}
	p.mu.Unlock()
	if _, _, done := sweepStep(p.state, 3); done {
		t.Fatal("test room should still have a walk to do")
	}
	p.rotateSweep(turn(1))
	if p.sweepTarget != 1 {
		t.Fatalf("one click after a push aims for %d lights, want 1", p.sweepTarget)
	}
}

// A long walk keeps its target: a turn more than the idle time after the last
// one, with the walk still going, adds to where the knob was heading.
func TestSweepTurnDuringALongWalkKeepsItsTarget(t *testing.T) {
	p := sweepPlugin(3, 8) // three lit so far, on the way to eight
	p.sweepTarget, p.sweepAt, p.sweeping = 8, time.Now().Add(-2*sweepIdle), true
	p.rotateSweep(turn(-1))
	if p.sweepTarget != 7 {
		t.Fatalf("target = %d, want 7", p.sweepTarget)
	}
	p.sweeping = false
	p.sweepAt = time.Now().Add(-2 * sweepIdle)
	p.rotateSweep(turn(1))
	if p.sweepTarget != 4 {
		t.Fatalf("an idle knob should count from the three lit: target = %d, want 4", p.sweepTarget)
	}
}
