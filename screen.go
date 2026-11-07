package main

import (
	"bufio"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"sync"
	"time"
)

// Phone screen on the PC, without adb or Developer options:
//
//	island → pc     control line "screen": ask the phone, open the viewer window
//	pc → phone      {"t":"screen","on":true|false} on the main link. The first time (after a phone restart or Stop)
//	                the phone needs Android's "Start now"; after that a closed window only pauses, and "on" resumes it
//	                (the phone wakes and asks for its unlock if it's locked)
//	phone → pc      a new TLS connection, hello with "purpose":"screen", then frames:
//	                4-byte big-endian length + 1 flag byte + data. Flags: 1 codec config, 2 key frame, 0x80 a
//	                JSON note for the viewer (e.g. "turn on Accessibility"). Data is H.264 Annex B.
//	pc → phone      JSON lines on that same connection: touch (down/move/up) / tap / swipe / key / text / keyframe
//	                (ControlService.kt on the phone)
//
// The viewer is a small page in the browser's app mode on 127.0.0.1:screenPort (a token in the URL keeps other
// local pages out). The browser decodes the H.264 in hardware (WebCodecs) and posts the mouse and keys back.
const screenPort = 47802

const (
	frameConfig = 1
	frameKey    = 2
	frameNote   = 0x80
	maxFrame    = 8 << 20
	viewerQueue = 90 // frames a slow viewer may lag behind before it skips to the next key frame
)

// idleStop: how long after the last viewer window closes the phone is told to stop (a var for tests).
var idleStop = 4 * time.Second

//go:embed screen.html
var screenPage []byte

type viewer struct {
	ch      chan []byte
	needKey bool
}

type screenHub struct {
	s       *server
	token   string
	mu      sync.Mutex
	phone   net.Conn // the phone's screen connection, nil when it isn't sharing
	pmu     sync.Mutex
	config  []byte // last codec config frame, so a viewer that opens later can start
	viewers map[*viewer]bool
	stopAt  *time.Timer
}

func newScreenHub(s *server) *screenHub {
	b := make([]byte, 18)
	rand.Read(b)
	return &screenHub{s: s, token: base64.RawURLEncoding.EncodeToString(b), viewers: map[*viewer]bool{}}
}

// listen serves the viewer page; only this PC can reach it.
func (h *screenHub) listen() error {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", screenPort))
	if err != nil {
		return err
	}
	go http.Serve(ln, h.mux())
	return nil
}

func (h *screenHub) mux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/", h.guard(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(screenPage)
	}))
	mux.HandleFunc("/video", h.guard(h.serveVideo))
	mux.HandleFunc("/input", h.guard(h.serveInput))
	return mux
}

func (h *screenHub) guard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("k") != h.token {
			http.Error(w, "no", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

func (h *screenHub) url() string {
	return fmt.Sprintf("http://127.0.0.1:%d/?k=%s", screenPort, h.token)
}

// open asks the phone to share and opens the viewer window. Island's "Show phone screen" card calls this.
func (h *screenHub) open() error {
	sess := h.s.sessions()
	if len(sess) == 0 {
		return errors.New("the phone isn't connected")
	}
	for _, p := range sess {
		p.send(msg{T: "screen", On: true})
	}
	openViewer(h.url())
	return nil
}

// openViewer starts the browser in app mode (a plain window, no address bar). Swapped out in tests.
var openViewer = func(url string) {
	for _, b := range []string{"helium-browser", "chromium", "google-chrome-stable", "brave", "microsoft-edge-stable"} {
		if _, err := exec.LookPath(b); err == nil {
			spawn(b, "--app="+url, "--window-size=460,960")
			return
		}
	}
	spawn("xdg-open", url)
}

// serve takes the phone's screen connection until it ends.
func (h *screenHub) serve(c net.Conn, r *bufio.Reader) {
	h.mu.Lock()
	if h.phone != nil {
		h.phone.Close() // a newer share replaces the old one
	}
	h.phone, h.config = c, nil
	h.mu.Unlock()
	log.Printf("phone screen: sharing")
	defer func() {
		h.mu.Lock()
		if h.phone == c {
			h.phone, h.config = nil, nil
		}
		h.mu.Unlock()
		h.note(`{"t":"ended"}`)
		log.Printf("phone screen: stopped")
	}()
	h.idleCheck()

	var head [4]byte
	for {
		c.SetReadDeadline(time.Now().Add(idleTimeout)) // the phone repeats the last frame while the screen is still
		if _, err := io.ReadFull(r, head[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(head[:])
		if n == 0 || n > maxFrame {
			return
		}
		frame := make([]byte, 4+n)
		copy(frame, head[:])
		if _, err := io.ReadFull(r, frame[4:]); err != nil {
			return
		}
		if frame[4]&frameConfig != 0 {
			h.mu.Lock()
			h.config = frame
			h.mu.Unlock()
		}
		h.fanOut(frame)
	}
}

// fanOut gives a frame to every viewer. One that falls behind skips ahead to the next key frame.
func (h *screenHub) fanOut(frame []byte) {
	flags := frame[4]
	h.mu.Lock()
	defer h.mu.Unlock()
	for v := range h.viewers {
		if v.needKey && flags&(frameKey|frameConfig|frameNote) == 0 {
			continue
		}
		select {
		case v.ch <- frame:
			if flags&frameKey != 0 {
				v.needKey = false
			}
		default:
			if !v.needKey {
				v.needKey = true
				go h.toPhone(`{"t":"keyframe"}`)
			}
		}
	}
}

// note sends a small JSON message to the viewers (shown as a line under the picture).
func (h *screenHub) note(js string) { h.fanOut(noteFrame(js)) }

func (h *screenHub) serveVideo(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no streaming", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	v := &viewer{ch: make(chan []byte, viewerQueue), needKey: true}
	h.mu.Lock()
	h.viewers[v] = true
	if h.config != nil {
		v.ch <- h.config
	}
	sharing := h.phone != nil
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.viewers, v)
		h.mu.Unlock()
		h.idleCheck()
	}()
	if sharing {
		h.toPhone(`{"t":"keyframe"}`)
	} else {
		w.Write(noteFrame(`{"t":"waiting"}`))
	}
	fl.Flush()
	for {
		select {
		case f := <-v.ch:
			if _, err := w.Write(f); err != nil {
				return
			}
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func noteFrame(js string) []byte {
	f := make([]byte, 5+len(js))
	binary.BigEndian.PutUint32(f, uint32(1+len(js)))
	f[4] = frameNote
	copy(f[5:], js)
	return f
}

// serveInput passes the viewer's mouse / keyboard lines on to the phone.
func (h *screenHub) serveInput(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "post", http.StatusMethodNotAllowed)
		return
	}
	sc := bufio.NewScanner(io.LimitReader(r.Body, 64<<10))
	for sc.Scan() {
		var m struct {
			T string `json:"t"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch m.T {
		case "touch", "tap", "swipe", "key", "text", "keyframe":
			h.toPhone(sc.Text())
		case "stop":
			h.stop()
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *screenHub) toPhone(line string) {
	h.mu.Lock()
	c := h.phone
	h.mu.Unlock()
	if c == nil {
		return
	}
	h.pmu.Lock()
	defer h.pmu.Unlock()
	c.SetWriteDeadline(time.Now().Add(writeTimeout))
	c.Write([]byte(line + "\n"))
}

// idleCheck pauses the phone's sharing a few seconds after the last viewer window closed: its session connection
// closes, the phone stops recording but keeps Android's permission, so the next "Show phone screen" needs no
// "Start now" (only an unlock if the phone is locked).
func (h *screenHub) idleCheck() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopAt != nil {
		h.stopAt.Stop()
	}
	if len(h.viewers) == 0 {
		h.stopAt = time.AfterFunc(idleStop, func() {
			h.mu.Lock()
			idle := len(h.viewers) == 0
			h.mu.Unlock()
			if idle {
				h.pause()
			}
		})
	}
}

// pause ends the current session (the phone keeps the permission for next time).
func (h *screenHub) pause() {
	h.mu.Lock()
	c := h.phone
	h.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

// stop tells the phone to end sharing for good (it then needs "Start now" again).
func (h *screenHub) stop() {
	for _, p := range h.s.sessions() {
		p.send(msg{T: "screen", On: false})
	}
	h.mu.Lock()
	c := h.phone
	h.mu.Unlock()
	if c != nil {
		c.Close()
	}
}
