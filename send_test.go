package main

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Picked files reach the phone they were offered to, once; nobody else and nothing else.
func TestSendFiles(t *testing.T) {
	sent := make(chan string, 4)
	old := notifySent
	notifySent = func(title, text string) { sent <- title + ": " + text }
	t.Cleanup(func() { notifySent = old })

	s, cfg := testServer(t)
	s.phones["p"] = newPhone("p", "Pixel 9", "k")
	s.phones["other"] = newPhone("other", "Tablet", "k2")
	d := t.TempDir()
	big := strings.Repeat("ảnh đẹp ", 100_000)
	a, b := filepath.Join(d, "ảnh 1.png"), filepath.Join(d, "empty.txt")
	os.WriteFile(a, []byte(big), 0o644)
	os.WriteFile(b, nil, 0o644)

	if err := s.offerFiles([]string{a}); err == nil || !strings.Contains(err.Error(), "connected") {
		t.Fatalf("no phone: %v", err)
	}
	if err := s.offerFiles([]string{d}); err == nil {
		t.Fatal("a folder was accepted")
	}

	// fetch asks for an offer the way the phone does and returns name → content
	fetch := func(phone, key, id string) (map[string]string, *json.Encoder) {
		enc, _, c := dial(t, s, cfg)
		enc.Encode(msg{T: "hello", ID: phone, Key: key, Purpose: "get", What: id})
		r := bufio.NewReader(c)
		r.ReadString('\n') // welcome
		enc.Encode(msg{T: "get"})
		got := map[string]string{}
		for {
			var n uint32
			if binary.Read(r, binary.BigEndian, &n) != nil || n == 0 {
				return got, enc
			}
			head := make([]byte, n)
			io.ReadFull(r, head)
			var h struct {
				Name string
				Size int64
			}
			json.Unmarshal(head, &h)
			body, _ := io.ReadAll(io.LimitReader(r, h.Size))
			got[h.Name] = string(body)
		}
	}
	s.offers["x"] = fileOffer{"p", []string{a, b}, time.Now()}
	s.offers["old"] = fileOffer{"p", []string{a}, time.Now().Add(-time.Hour)}
	if got, _ := fetch("other", "k2", "x"); len(got) != 0 {
		t.Fatal("another phone got the files")
	}
	if got, _ := fetch("p", "k", "old"); len(got) != 0 {
		t.Fatal("an expired offer still works")
	}
	got, enc := fetch("p", "k", "x")
	if got["ảnh 1.png"] != big || len(got) != 2 {
		t.Fatalf("got %d files", len(got))
	}
	enc.Encode(msg{T: "saved"})
	select {
	case m := <-sent:
		if m != "Sent to Pixel 9: 2 files" {
			t.Fatal(m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no bubble")
	}
	if got, _ := fetch("p", "k", "x"); len(got) != 0 {
		t.Fatal("the same offer worked twice")
	}
}
