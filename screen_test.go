package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func frameOf(flags byte, data string) []byte {
	f := make([]byte, 5+len(data))
	binary.BigEndian.PutUint32(f, uint32(1+len(data)))
	f[4] = flags
	copy(f[5:], data)
	return f
}

func readFrame(t *testing.T, r io.Reader) (byte, string) {
	t.Helper()
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, binary.BigEndian.Uint32(head[:]))
	if _, err := io.ReadFull(r, b); err != nil {
		t.Fatal(err)
	}
	return b[0], string(b[1:])
}

// The phone's frames reach the viewer, the viewer's taps reach the phone, closing the viewer ends the share.
func TestScreenShare(t *testing.T) {
	s, cfg := testServer(t)
	old := idleStop
	idleStop = 50 * time.Millisecond
	t.Cleanup(func() { idleStop = old })
	s.phones["p"] = newPhone("p", "Pixel 9", "k")
	web := httptest.NewServer(s.screen.mux())
	defer web.Close()

	if res, _ := http.Get(web.URL + "/video?k=wrong"); res.StatusCode != http.StatusForbidden {
		t.Fatalf("no token: %d", res.StatusCode)
	}

	res, err := http.Get(web.URL + "/video?k=" + s.screen.token)
	if err != nil {
		t.Fatal(err)
	}
	if f, d := readFrame(t, res.Body); f != frameNote || !strings.Contains(d, "waiting") {
		t.Fatalf("first frame = %x %q", f, d)
	}

	enc, _, c := dial(t, s, cfg)
	enc.Encode(msg{T: "hello", ID: "p", Key: "k", Purpose: "screen"})
	phone := bufio.NewReader(c)
	if line, _ := phone.ReadString('\n'); !strings.Contains(line, "welcome") {
		t.Fatalf("hello: %q", line)
	}
	go func() {
		c.Write(frameOf(frameConfig, "SPS"))
		c.Write(frameOf(frameKey, "KEY"))
		c.Write(frameOf(0, "DELTA"))
	}()
	for _, want := range []string{"SPS", "KEY", "DELTA"} {
		if _, d := readFrame(t, res.Body); d != want {
			t.Fatalf("got %q, want %q", d, want)
		}
	}

	// the phone reads in the background: the pipe has no buffer, so the PC's writes wait for it
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		for {
			line, err := phone.ReadString('\n')
			if err != nil {
				return
			}
			lines <- line
		}
	}()
	http.Post(web.URL+"/input?k="+s.screen.token, "text/plain", strings.NewReader(`{"t":"evil"}`+"\n"+`{"t":"tap","x":0.5,"y":0.5}`+"\n"))
	for line := range lines {
		if strings.Contains(line, "evil") {
			t.Fatal("unknown input passed on")
		}
		if strings.Contains(line, `"tap"`) {
			break
		}
	}

	res.Body.Close() // the viewer window closed → the share ends and the phone's connection closes
	done := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-lines:
			if !ok {
				return
			}
		case <-done:
			t.Fatal("share still open after the viewer closed")
		}
	}
}
