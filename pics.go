package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Pictures in notes: ~/Documents/Notes/img/<first 16 hex of their sha256>.jpg|png. A file never changes, so there's
// nothing to merge: each side asks for the pictures its notes name and it doesn't have.
//
//	both ways  {"t":"pics","want":["<name>",…]}   then per picture  {"t":"pic","k":"<name>","data":"<base64>"}
const (
	picMax  = 5 << 20 // bytes
	picKeep = 30 * 24 * time.Hour
)

var (
	picName   = regexp.MustCompile(`^[0-9a-f]{16}\.(jpg|png)$`)
	picInNote = regexp.MustCompile(`"([0-9a-f]{16}\.(?:jpg|png))"`)
)

func picDir() string { return filepath.Join(docsDir(), noteKinds["notes"].dir, "img") }

// picsNamed lists the pictures the notes name. whole = every note could be read.
func picsNamed(docs map[string]noteDoc) (names map[string]bool, whole bool) {
	names, whole = map[string]bool{}, true
	for k, d := range docs {
		if !strings.HasPrefix(k, "notes/") {
			continue
		}
		whole = whole && !d.skip
		for _, m := range picInNote.FindAllStringSubmatch(d.Text, -1) {
			names[m[1]] = true
		}
	}
	return names, whole
}

// askPics asks the phone for what its notes name and isn't here, each picture once per link.
func (s *server) askPics(p *session) {
	docs, _, err := readNotes()
	if err != nil {
		return
	}
	names, _ := picsNamed(docs)
	var want []string
	for n := range names {
		if _, err := os.Stat(filepath.Join(picDir(), n)); err != nil && !p.picsAsked[n] {
			p.picsAsked[n] = true
			want = append(want, n)
		}
	}
	if len(want) > 0 {
		p.send(map[string]any{"t": "pics", "want": want})
	}
}

func (s *server) sendPics(p *session, want []string) {
	for _, n := range want {
		if !picName.MatchString(n) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(picDir(), n))
		if err != nil || len(b) > picMax {
			continue
		}
		if p.send(map[string]any{"t": "pic", "k": n, "data": base64.StdEncoding.EncodeToString(b)}) != nil {
			return
		}
	}
}

// savePic keeps a picture if it is what its name says.
func savePic(name, data string) bool {
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil || len(b) == 0 || len(b) > picMax || !picName.MatchString(name) {
		return false
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:8]) != name[:16] {
		return false
	}
	if err := os.MkdirAll(picDir(), 0o755); err != nil {
		log.Printf("pictures: %v", err)
		return false
	}
	if err := writeAtomic(filepath.Join(picDir(), name), b, 0o644); err != nil {
		log.Printf("pictures: %v", err)
		return false
	}
	return true
}

// tidyPics moves pictures no note has named for a month to the trash. A note in the trash can come back, so not sooner.
func tidyPics(now time.Time) {
	docs, missing, err := readNotes()
	if err != nil || missing["notes"] {
		return
	}
	names, whole := picsNamed(docs)
	list, err := os.ReadDir(picDir())
	if err != nil || !whole {
		return
	}
	for _, f := range list {
		fi, err := f.Info()
		if err == nil && picName.MatchString(f.Name()) && !names[f.Name()] && now.Sub(fi.ModTime()) > picKeep {
			if err := toTrash(filepath.Join(picDir(), f.Name())); err != nil {
				log.Printf("pictures: %v", err)
			}
		}
	}
}
