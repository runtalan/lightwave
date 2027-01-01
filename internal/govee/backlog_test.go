//go:build darwin || windows

package govee

import (
	"bytes"
	"strings"
	"testing"
)

// What waits for a lamp out of reach folds to the newest of each kind, in
// order, so the lamp comes back to the last colour asked for.
func TestLatestPacketsFoldsABacklog(t *testing.T) {
	on, off := blePacketPower(true), blePacketPower(false)
	bandA := blePacketColorSegmentMask(1, 1, 1, 0x00ff)
	bandB := blePacketColorSegmentMask(2, 2, 2, 0xff00)
	newA := blePacketColorSegmentMask(3, 3, 3, 0x00ff)
	dim, bright := blePacketBrightness(10), blePacketBrightness(90)
	old, latest := blePacketColorLegacy(9, 9, 9), blePacketColorLegacy(8, 8, 8)
	got := latestPackets([][]byte{off, on, old, bandA, bandB, dim, latest, newA, bright})
	want := [][]byte{on, bandB, latest, newA, bright}
	if len(got) != len(want) {
		t.Fatalf("kept %d packets, want %d: % x", len(got), len(want), got)
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("packet %d = % x, want % x", i, got[i], want[i])
		}
	}
}

// A ramp starts from the level the lamp was last sent, whoever sent it.
func TestRampStartsWhereTheLampIs(t *testing.T) {
	const ip = "192.0.2.150"
	var sent []string
	SetTestControlSink(func(_, p string) { sent = append(sent, p) })
	t.Cleanup(func() { SetTestControlSink(nil) })
	ApplyPoolBrightnessMap(map[string]int{ip: 90}, false)
	_ = SendBrightness(ip, 20) // as lighting a pad or a paint does
	sent = nil
	ApplyPoolBrightnessMap(map[string]int{ip: 40}, false)
	if !strings.Contains(sent[0], `"value":25}`) {
		t.Fatalf("ramp from 20 to 40 began with %s", sent[0])
	}
}

// A classic bulb is sent its power frame twice on purpose; folding a backlog
// must leave the pair.
func TestLatestPacketsKeepsADoubledPowerFrame(t *testing.T) {
	on, off := blePacketPower(true), blePacketPower(false)
	dim := blePacketBrightness(10)
	got := latestPackets([][]byte{off, off, dim, on, on, blePacketBrightness(90)})
	if len(got) != 3 || !bytes.Equal(got[0], on) || !bytes.Equal(got[1], on) {
		t.Fatalf("kept % x, want the two newest power frames and one brightness", got)
	}
}
