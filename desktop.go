package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The PC desktop on the phone's Remote screen, as live H.264 from the GPU (like Steam Remote Play):
//
//	phone → pc  a new TLS connection, hello with "purpose":"desk" and "what": the screen ("" = the focused one;
//	            a named screen is also focused, so the touchpad works where the phone looks), then {"t":"go"}
//	pc → phone  frames: 4-byte big-endian length + 1 flag byte + data (as screen.go). First a 0x80 note
//	            {"t":"desk","name":…,"screens":[…],"w":…,"h":…}, then H.264 Annex B NAL units: 1 = SPS/PPS, 2 = key frame
//
// wf-recorder captures DMA-BUFs and encodes with VA-API on the GPU Hyprland draws with: ~20% of a core while the
// screen changes, ~0 while it's still (frames only come on damage). It runs only while a Remote screen is open.
// The packaged wf-recorder 0.6.0 can't use VA-API with ffmpeg 9: a patched one lives in ~/.local/lib/island-link
// (contrib/wf-recorder-ffmpeg9.patch).
const (
	deskMaxW = 1280 // a phone shows ~1080 px across
	deskFPS  = 20
)

// serveDesk streams one screen to the phone until it closes the connection or leaves Remote.
func (s *server) serveDesk(c net.Conn, r *bufio.Reader, id, want string) {
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var m msg
	if readMsg(r, &m) != nil || m.T != "go" {
		return
	}
	c.SetReadDeadline(time.Time{})
	for i := 0; !s.remoteOpenFor(id); i++ { // the main link's "watch remote" may land a moment after this
		if i == 20 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}

	mons, err := monitors()
	if err != nil || len(mons) == 0 {
		writeFrame(c, frameNote, []byte(`{"t":"desk","msg":"The PC has no screen on."}`))
		return
	}
	shown, all := pickScreen(want, mons)
	if want != "" && shown == want {
		focusMonitor(want)
	}
	var mon monitor
	for _, x := range mons {
		if x.Name == shown {
			mon = x
		}
	}
	pw, ph := mon.pixels()
	w, h := fitEven(pw, ph, deskMaxW)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, recorder(), "-y", "-o", shown, "-c", "h264_vaapi", "-d", renderNode(),
		"-F", fmt.Sprintf("fps=%d,hwupload,scale_vaapi=w=%d:h=%d:format=nv12:out_range=full", deskFPS, w, h),
		"-b", "0", "-p", "g="+strconv.Itoa(deskFPS*3), "-m", "h264", "-f", "/dev/stdout")
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) } // wf-recorder ends cleanly on SIGINT
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		log.Printf("desk: %v", err)
		writeFrame(c, frameNote, []byte(`{"t":"desk","msg":"The PC couldn't start its screen video."}`))
		return
	}
	defer cmd.Wait()
	log.Printf("desk: streaming %s at %dx%d", shown, w, h)
	defer log.Printf("desk: stopped")

	note, _ := json.Marshal(map[string]any{"t": "desk", "name": shown, "screens": all, "w": w, "h": h})
	if writeFrame(c, frameNote, note) != nil {
		return
	}
	go func() { io.Copy(io.Discard, r); cancel() }() // the phone closed the link
	go func() {                                      // the phone left Remote (or went offline) without closing this one
		for ctx.Err() == nil {
			time.Sleep(2 * time.Second)
			if !s.remoteOpenFor(id) {
				cancel()
			}
		}
	}()
	err = splitNALs(out, func(nal []byte) error {
		c.SetWriteDeadline(time.Now().Add(writeTimeout))
		return writeFrame(c, nalFlags(nal), nal)
	})
	if err != nil && ctx.Err() == nil {
		log.Printf("desk: %v", err)
	}
}

// remoteOpenFor: is this phone online with its Remote screen open?
func (s *server) remoteOpenFor(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.online[id]
	return p != nil && p.watch["remote"]
}

func writeFrame(w io.Writer, flags byte, data []byte) error {
	head := make([]byte, 5, 5+len(data))
	binary.BigEndian.PutUint32(head, uint32(len(data)+1))
	head[4] = flags
	_, err := w.Write(append(head, data...))
	return err
}

// nalFlags: 1 for SPS/PPS (the decoder's setup), 2 for a key frame (IDR), 0 otherwise.
func nalFlags(nal []byte) byte {
	i := 0
	for i < len(nal) && nal[i] == 0 {
		i++
	}
	if i+1 >= len(nal) {
		return 0
	}
	switch nal[i+1] & 0x1f {
	case 7, 8:
		return frameConfig
	case 5:
		return frameKey
	}
	return 0
}

// splitNALs reads an H.264 Annex B stream and hands over whole NAL units (start code included). The encoder writes
// a frame at once, so the last unit of a read is complete when no more bytes follow within a few ms (waiting for
// the next start code instead would hold every frame until the next one, forever on a still screen).
func splitNALs(r io.Reader, emit func([]byte) error) error {
	chunks := make(chan []byte, 8)
	errc := make(chan error, 1)
	go func() {
		for {
			b := make([]byte, 64<<10)
			n, err := r.Read(b)
			if n > 0 {
				chunks <- b[:n]
			}
			if err != nil {
				close(chunks)
				errc <- err
				return
			}
		}
	}()
	var buf []byte
	flush := func(all bool) error {
		for {
			start := nextStart(buf, 0)
			if start < 0 {
				keep := len(buf) // up to 3 zeros may begin the next start code
				for keep > 0 && len(buf)-keep < 3 && buf[keep-1] == 0 {
					keep--
				}
				buf = append(buf[:0], buf[keep:]...)
				return nil
			}
			end := nextStart(buf, start+3)
			if end < 0 {
				if !all {
					buf = buf[start:]
					return nil
				}
				end = len(buf)
				for end > start+3 && buf[end-1] == 0 { // zeros at the end may be half of the next start code
					end--
				}
			}
			if err := emit(append([]byte(nil), buf[start:end]...)); err != nil {
				return err
			}
			buf = buf[end:]
		}
	}
	idle := time.NewTimer(time.Hour)
	for {
		select {
		case b, ok := <-chunks:
			if !ok {
				if err := flush(true); err != nil {
					return err
				}
				if err := <-errc; err != io.EOF {
					return err
				}
				return nil
			}
			buf = append(buf, b...)
			if err := flush(false); err != nil {
				return err
			}
			idle.Reset(3 * time.Millisecond)
		case <-idle.C:
			if err := flush(true); err != nil {
				return err
			}
		}
	}
}

// nextStart finds a start code (00 00 01, or 00 00 00 01: the extra zero belongs to it) at or after from.
func nextStart(b []byte, from int) int {
	for i := from; i+2 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 && b[i+2] == 1 {
			if i > from && b[i-1] == 0 {
				return i - 1
			}
			return i
		}
	}
	return -1
}

// recorder is the patched wf-recorder if it's there, else the system one (no VA-API with ffmpeg 9: see above).
func recorder() string {
	p := filepath.Join(os.Getenv("HOME"), ".local/lib/island-link/wf-recorder")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return "wf-recorder"
}

// renderNode is the render node of the GPU Hyprland draws with (first in AQ_DRM_DEVICES, see hypr gpu-pick.sh):
// encoding there keeps the captured frames on that GPU.
func renderNode() string {
	card := strings.Split(os.Getenv("AQ_DRM_DEVICES"), ":")[0]
	if card != "" {
		if ents, err := os.ReadDir(filepath.Join("/sys/class/drm", filepath.Base(card), "device/drm")); err == nil {
			for _, e := range ents {
				if strings.HasPrefix(e.Name(), "renderD") {
					return "/dev/dri/" + e.Name()
				}
			}
		}
	}
	return "/dev/dri/renderD128"
}

// fitEven scales w×h down to at most maxW wide, both even (the encoder needs that).
func fitEven(w, h, maxW int) (int, int) {
	if w > maxW {
		h = h * maxW / w
		w = maxW
	}
	return w &^ 1, h &^ 1
}

type monitor struct {
	Name      string  `json:"name"`
	Focused   bool    `json:"focused"`
	X         int     `json:"x"`
	Y         int     `json:"y"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	Scale     float64 `json:"scale"`
	Transform int     `json:"transform"`
}

// pixels is the screen's size as captured (a turned screen swaps width and height).
func (m monitor) pixels() (int, int) {
	if m.Transform%2 == 1 {
		return m.Height, m.Width
	}
	return m.Width, m.Height
}

// layout is the screen's place in Hyprland's layout (logical pixels), where the cursor is moved.
func (m monitor) layout() (x, y, w, h float64) {
	pw, ph := m.pixels()
	s := m.Scale
	if s <= 0 {
		s = 1
	}
	return float64(m.X), float64(m.Y), float64(pw) / s, float64(ph) / s
}

func monitors() ([]monitor, error) {
	out, err := exec.Command("hyprctl", "-j", "monitors").Output()
	if err != nil {
		return nil, fmt.Errorf("hyprctl: %w", err)
	}
	var mons []monitor
	if err := json.Unmarshal(out, &mons); err != nil {
		return nil, err
	}
	return mons, nil
}

// pickScreen: want if it's there, else the focused screen, else the first; and every screen's name.
func pickScreen(want string, mons []monitor) (string, []string) {
	shown, focused, all := "", "", []string{}
	for _, m := range mons {
		all = append(all, m.Name)
		if m.Name == want {
			shown = want
		}
		if m.Focused && focused == "" {
			focused = m.Name
		}
	}
	if shown == "" {
		shown = focused
	}
	if shown == "" && len(all) > 0 {
		shown = all[0]
	}
	return shown, all
}

// focusMonitor moves focus and the mouse to a screen, so the touchpad works where the phone looks.
func focusMonitor(name string) {
	q, _ := json.Marshal(name) // a quoted Lua string (JSON escaping is valid Lua here)
	if err := exec.Command("hyprctl", "dispatch", "hl.dsp.focus({ monitor = "+string(q)+" })").Run(); err != nil {
		log.Printf("desk: focus %s: %v", name, err)
	}
}

var errNoScreen = errors.New("that screen is gone")

// screens for touch moves: asking hyprctl on every move would start ~60 processes a second while dragging
var (
	monCacheMu sync.Mutex
	monCache   []monitor
	monCacheAt time.Time
)

func cachedMonitors() ([]monitor, error) {
	monCacheMu.Lock()
	defer monCacheMu.Unlock()
	if time.Since(monCacheAt) < 2*time.Second {
		return monCache, nil
	}
	mons, err := monitors()
	if err != nil {
		return nil, err
	}
	monCache, monCacheAt = mons, time.Now()
	return mons, nil
}

// moveCursorTo puts the mouse at fraction (fx, fy) of a screen, the spot the phone touched on its picture.
func moveCursorTo(name string, fx, fy float64) error {
	mons, err := cachedMonitors()
	if err != nil {
		return err
	}
	for _, m := range mons {
		if m.Name != name {
			continue
		}
		x, y, w, h := m.layout()
		fx, fy = min(max(fx, 0), 0.999), min(max(fy, 0), 0.999)
		return hyprDispatch(fmt.Sprintf("hl.dsp.cursor.move({ x = %d, y = %d })", int(x+fx*w), int(y+fy*h)))
	}
	return errNoScreen
}

// hyprDispatch runs a dispatcher over Hyprland's socket (no hyprctl process per touch move).
func hyprDispatch(lua string) error {
	sock := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "hypr", os.Getenv("HYPRLAND_INSTANCE_SIGNATURE"), ".socket.sock")
	c, err := net.DialTimeout("unix", sock, time.Second)
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Second))
	if _, err := c.Write([]byte("dispatch " + lua)); err != nil {
		return err
	}
	reply, _ := io.ReadAll(c)
	if s := strings.TrimSpace(string(reply)); s != "ok" {
		return fmt.Errorf("hyprland: %s", s)
	}
	return nil
}
