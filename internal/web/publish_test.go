package web

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

// Switching the phone page off while a state push is going out must not panic,
// and a phone that falls behind keeps the newest state.
func TestStopDuringPublish(t *testing.T) {
	for i := 0; i < 200; i++ {
		s := New()
		s.running = true
		for j := 0; j < 50; j++ {
			s.subs[make(chan []byte, 8)] = struct{}{}
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 20; k++ {
				s.Publish("state", k)
			}
		}()
		_ = s.Stop()
		wg.Wait()
	}
	s := New()
	s.running = true
	ch := make(chan []byte, 2)
	s.subs[ch] = struct{}{}
	for k := 0; k < 5; k++ {
		s.Publish("state", k)
	}
	<-ch
	if got := string(<-ch); !strings.Contains(got, `"data":4`) {
		t.Fatalf("newest waiting frame is %s", got)
	}
}

// A form or a plain-text post from some other site's page is refused.
func TestCallNeedsJSON(t *testing.T) {
	s := startTest(t, Options{})
	resp, err := http.Post("http://"+s.Addr()+"/_lw/call", "text/plain", strings.NewReader(`{"method":"AllOff"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("status %d, want 415", resp.StatusCode)
	}
}

// A browser opened with the token in the address has to be able to load the
// page's own script and come back later, neither of which can carry it there.
func TestTokenFollowsTheBrowserAsACookie(t *testing.T) {
	s := startTest(t, Options{Token: "s3cret"})
	base := "http://" + s.Addr()
	get := func(path, cookie string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, base+path, nil)
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	cookie := ""
	for _, c := range get("/?token=s3cret", "").Cookies() {
		if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
			t.Fatalf("cookie %+v must be HttpOnly and SameSite=Strict", c)
		}
		cookie = c.Name + "=" + c.Value
	}
	if cookie == "" {
		t.Fatal("opening the page with the token set no cookie")
	}
	for _, path := range []string{"/_lw/bridge.js", "/"} {
		if got := get(path, cookie).StatusCode; got != http.StatusOK {
			t.Fatalf("%s with the cookie: status %d, want 200", path, got)
		}
		if got := get(path, "lw_token=wrong").StatusCode; got != http.StatusForbidden {
			t.Fatalf("%s with a wrong cookie: status %d, want 403", path, got)
		}
	}
	if len(get("/?token=wrong", "").Cookies()) != 0 {
		t.Fatal("a wrong token was handed a cookie")
	}
}
