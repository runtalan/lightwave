package ipc

import (
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// A subscriber that falls behind ends on the newest state, not an old one.
func TestPublishKeepsTheNewest(t *testing.T) {
	ch := make(chan string, 4)
	s := &Server{subs: map[chan string]struct{}{ch: {}}}
	for i := 0; i < 10; i++ {
		s.Publish(strconv.Itoa(i))
	}
	last := ""
	for len(ch) > 0 {
		last = <-ch
	}
	if last != "9" {
		t.Fatalf("newest waiting line is %q, want 9", last)
	}
}

// Quitting while a state push is going out must not panic.
func TestCloseDuringPublish(t *testing.T) {
	for i := 0; i < 200; i++ {
		ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
		if err != nil {
			t.Skip(err)
		}
		s := &Server{ln: ln, subs: map[chan string]struct{}{}}
		for j := 0; j < 50; j++ {
			s.subs[make(chan string, 4)] = struct{}{}
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 20; k++ {
				s.Publish("x")
			}
		}()
		s.Close()
		wg.Wait()
	}
}
