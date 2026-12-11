package main

import (
	"bytes"
	"fmt"
	"io"
	"testing"
	"time"
)

// The picked screen wins; gone or none picked → the focused one; nothing focused → the first.
func TestPickScreen(t *testing.T) {
	mons := []monitor{{Name: "eDP-1"}, {Name: "HDMI-A-1", Focused: true}}
	for _, c := range []struct{ want, got string }{{"eDP-1", "eDP-1"}, {"", "HDMI-A-1"}, {"DP-9", "HDMI-A-1"}} {
		if got, all := pickScreen(c.want, mons); got != c.got || len(all) != 2 {
			t.Fatalf("pickScreen(%q) = %q %v", c.want, got, all)
		}
	}
	if got, _ := pickScreen("", []monitor{{Name: "a"}, {Name: "b"}}); got != "a" {
		t.Fatalf("no focus: %q", got)
	}
}

// A 2560×1600 screen at scale 1.6 is 1600×1000 in the layout; a turned one swaps; video sizes stay even.
func TestScreenSizes(t *testing.T) {
	m := monitor{X: 100, Width: 2560, Height: 1600, Scale: 1.6}
	if x, y, w, h := m.layout(); x != 100 || y != 0 || w != 1600 || h != 1000 {
		t.Fatalf("layout = %v %v %v %v", x, y, w, h)
	}
	m.Transform = 1
	if w, h := m.pixels(); w != 1600 || h != 2560 {
		t.Fatalf("turned = %dx%d", w, h)
	}
	if w, h := fitEven(2560, 1600, 1280); w != 1280 || h != 800 {
		t.Fatalf("fit = %dx%d", w, h)
	}
	if w, h := fitEven(1366, 769, 1280); w != 1280 || h != 720 {
		t.Fatalf("fit odd = %dx%d", w, h)
	}
}

// slowPipe hands over the stream in the pieces given, with a pause after each (like an encoder writing frames).
type slowPipe struct{ parts [][]byte }

func (p *slowPipe) Read(b []byte) (int, error) {
	if len(p.parts) == 0 {
		return 0, io.EOF
	}
	time.Sleep(20 * time.Millisecond)
	n := copy(b, p.parts[0])
	p.parts = p.parts[1:]
	return n, nil
}

// NAL units come out whole, with flags, even when a read ends mid-unit or a unit is the last of a frame.
func TestSplitNALs(t *testing.T) {
	sps := []byte{0, 0, 0, 1, 0x67, 1, 2}
	pps := []byte{0, 0, 0, 1, 0x68, 3}
	idr := []byte{0, 0, 1, 0x65, 9, 9, 9, 9}
	p := []byte{0, 0, 0, 1, 0x41, 7, 7}
	frame1 := append(append(append([]byte{}, sps...), pps...), idr...)
	pipe := &slowPipe{parts: [][]byte{frame1[:9], frame1[9:], p}} // a read ends inside the PPS
	var got []string
	err := splitNALs(pipe, func(n []byte) error {
		got = append(got, fmt.Sprintf("%d:%x", nalFlags(n), n))
		return nil
	})
	want := []string{
		fmt.Sprintf("1:%x", sps), fmt.Sprintf("1:%x", pps), fmt.Sprintf("2:%x", idr), fmt.Sprintf("0:%x", p),
	}
	if err != nil || fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v, %v\nwant %v", got, err, want)
	}
}

// A frame is written as length + flag + data.
func TestWriteFrame(t *testing.T) {
	var b bytes.Buffer
	writeFrame(&b, frameKey, []byte{7, 8})
	if fmt.Sprint(b.Bytes()) != "[0 0 0 3 2 7 8]" {
		t.Fatalf("frame = %v", b.Bytes())
	}
}
