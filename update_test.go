package main

import (
	"bufio"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An offered APK reaches the phone in one piece; anything that isn't an .apk is refused.
func TestUpdateFromPC(t *testing.T) {
	s, cfg := testServer(t)
	s.phones["p"] = newPhone("p", "Pixel 9", "k")
	if err := s.offerUpdate("/etc/passwd"); err == nil {
		t.Fatal("non-apk accepted")
	}
	apk := filepath.Join(t.TempDir(), "app-release.apk")
	os.WriteFile(apk, []byte("PK fake apk bytes"), 0o644)
	s.apk = apk

	enc, _, c := dial(t, s, cfg)
	enc.Encode(msg{T: "hello", ID: "p", Key: "k", Purpose: "apk"})
	r := bufio.NewReader(c)
	if line, _ := r.ReadString('\n'); !strings.Contains(line, "welcome") {
		t.Fatalf("hello: %q", line)
	}
	enc.Encode(msg{T: "get"})
	var head [8]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		t.Fatal(err)
	}
	body := make([]byte, binary.BigEndian.Uint64(head[:]))
	if _, err := io.ReadFull(r, body); err != nil || string(body) != "PK fake apk bytes" {
		t.Fatalf("apk = %q, %v", body, err)
	}
}
