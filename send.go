package main

import (
	"bufio"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Files from the PC to the phone:
//
//	island-link-pc send [file…]        no file = a file picker (Island's "Send files to phone")
//	pc → phone  {"t":"files","id"}     on the main link: files are waiting under this one-time id
//	phone → pc  a new connection, hello with "purpose":"get" and "what": the id, then {"t":"get"}
//	pc → phone  per file: 4-byte big-endian length + {"name","size"} + size raw bytes; a length of 0 ends it
//	phone → pc  {"t":"saved"} once they're all stored, or {"t":"error","msg"}
//
// The phone can only fetch what was picked here, once, and only the phone it was offered to.
const (
	offerTTL  = 10 * time.Minute
	sendChunk = 256 << 10
)

type fileOffer struct {
	phone string
	paths []string
	at    time.Time
}

// offerFiles checks the files and tells every connected phone they're waiting.
func (s *server) offerFiles(paths []string) error {
	if len(paths) == 0 {
		return errors.New("no files picked")
	}
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("can't read %s", filepath.Base(p))
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("%s is a folder: zip it first", filepath.Base(p))
		}
	}
	sess := s.sessions()
	if len(sess) == 0 {
		return errors.New("the phone isn't connected")
	}
	for _, p := range sess {
		b := make([]byte, 16)
		rand.Read(b)
		id := hex.EncodeToString(b)
		s.mu.Lock()
		for k, o := range s.offers {
			if time.Since(o.at) > offerTTL {
				delete(s.offers, k)
			}
		}
		s.offers[id] = fileOffer{p.id, paths, time.Now()}
		s.mu.Unlock()
		p.send(map[string]any{"t": "files", "id": id})
	}
	return nil
}

// sendFiles streams one offer on the phone's "get" connection.
func (s *server) sendFiles(c net.Conn, r *bufio.Reader, phone, name, id string) {
	var m msg
	c.SetReadDeadline(time.Now().Add(15 * time.Second))
	if readMsg(r, &m) != nil || m.T != "get" {
		return
	}
	s.mu.Lock()
	o, ok := s.offers[id]
	ok = ok && o.phone == phone && time.Since(o.at) < offerTTL
	if ok {
		delete(s.offers, id)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	for _, p := range o.paths {
		if err := sendFile(c, p); err != nil {
			log.Printf("sending %q: %v", filepath.Base(p), err)
			notifySent("Couldn't send "+filepath.Base(p), err.Error())
			return
		}
	}
	c.SetWriteDeadline(time.Now().Add(time.Minute))
	c.Write(make([]byte, 4))
	c.SetReadDeadline(time.Now().Add(2 * time.Minute)) // the phone finishes writing first
	if err := readMsg(r, &m); err != nil || m.T != "saved" {
		why := m.Msg
		if why == "" {
			why = "The phone didn't confirm it."
		}
		notifySent("The files didn't arrive", why)
		return
	}
	what := filepath.Base(o.paths[0])
	if n := len(o.paths); n > 1 {
		what = fmt.Sprintf("%d files", n)
	}
	log.Printf("sent %s to %s", what, name)
	notifySent("Sent to "+name, what)
}

func sendFile(c net.Conn, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	head, _ := json.Marshal(map[string]any{"name": filepath.Base(path), "size": st.Size()})
	if _, err := c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(head))), head...)); err != nil {
		return err
	}
	for left := st.Size(); left > 0; {
		c.SetWriteDeadline(time.Now().Add(time.Minute)) // per piece: a big file may take long, a stuck phone may not
		n, err := io.CopyN(c, f, min(left, sendChunk))
		if err != nil {
			return err
		}
		left -= n
	}
	return nil
}

// notifySent is swapped out in tests so they never pop bubbles on the real desktop.
var notifySent = func(title, text string) {
	spawn("notify-send", "-a", "Island Link", "-i", "phone", "--", title, text)
}

// sendCmd is `island-link-pc send`. Picked without files (from Island) it has no terminal, so problems become a bubble.
func sendCmd(args []string) error {
	picked := len(args) == 0
	if picked {
		out, err := exec.Command("zenity", "--file-selection", "--multiple", "--separator=\n", "--title=Send to your phone").Output()
		if errors.Is(err, exec.ErrNotFound) {
			err = errors.New("install zenity for the file picker, or run: island-link-pc send FILE")
			notifySent("Can't pick files", err.Error())
			return err
		}
		args = strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		if args[0] == "" { // closed without picking
			return nil
		}
	}
	for i, a := range args {
		abs, err := filepath.Abs(a)
		if err != nil {
			return err
		}
		args[i] = abs
	}
	list, _ := json.Marshal(args)
	var reply struct{ Error string }
	err := ask("send "+string(list), &reply)
	if err == nil && reply.Error != "" {
		err = errors.New(reply.Error)
	}
	if err != nil && picked {
		notifySent("Nothing sent", err.Error())
	}
	return err
}
