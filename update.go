package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Updating the phone app from the PC, without adb or Developer options:
//
//	island-link-pc update-phone app-release.apk
//	pc → phone  {"t":"update","name","size"} on the main link: the phone shows "tap to install"
//	phone → pc  a new connection, hello with "purpose":"apk", then {"t":"get"}
//	pc → phone  8-byte big-endian size, then the APK bytes. Android's installer checks the signature and asks
//	            the owner to confirm, so a wrong file can't replace the app.
const maxAPK = 512 << 20

// offerUpdate remembers the APK and tells the phones about it.
func (s *server) offerUpdate(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() == 0 || st.Size() > maxAPK || !strings.HasSuffix(path, ".apk") {
		return errors.New("that isn't an .apk file")
	}
	sess := s.sessions()
	if len(sess) == 0 {
		return errors.New("the phone isn't connected")
	}
	s.mu.Lock()
	s.apk = path
	s.mu.Unlock()
	for _, p := range sess {
		p.send(msg{T: "update", Name: filepath.Base(path), Size: st.Size()})
	}
	return nil
}

// sendAPK streams the offered APK on the phone's "apk" connection once it asks for it.
func (s *server) sendAPK(c net.Conn, r *bufio.Reader) {
	var m msg
	c.SetReadDeadline(time.Now().Add(15 * time.Second))
	if readMsg(r, &m) != nil || m.T != "get" {
		return
	}
	s.mu.Lock()
	path := s.apk
	s.mu.Unlock()
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return
	}
	var head [8]byte
	binary.BigEndian.PutUint64(head[:], uint64(st.Size()))
	c.SetWriteDeadline(time.Now().Add(5 * time.Minute))
	if _, err := c.Write(head[:]); err != nil {
		return
	}
	io.Copy(c, f)
}

func updatePhoneCmd(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	var reply map[string]any
	if err := ask("update "+abs, &reply); err != nil {
		return err
	}
	if e, _ := reply["error"].(string); e != "" {
		return errors.New(e)
	}
	fmt.Println("Sent. On the phone: tap “New Island Link ready”, then Install.")
	return nil
}
