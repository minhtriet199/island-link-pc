package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Notes sync: Island's to-do boards (~/Documents/Todo/*.md) and notes (~/Documents/Notes/<id>.json, text + drawing),
// whole small files both ways. A file's key is "todo/<name>.md" or "notes/<id>.json".
//
//	phone → pc  {"t":"notes","have":{key:hash},"changes":[{"k","was","base","text","del"}]}
//	            have = the files as the phone last got them; was = hash it started from, base = that text (boards)
//	pc → phone  {"t":"notes","docs":[{"k","text","mod"} | {"k","same":true,"mod"}],"gone":[key],"want":[key],"ack":bool}
//	            same = saved exactly as sent · want = send it again (the PC's folder is gone) · big answers come as
//	            several messages, ack is on the last one · no ack = the PC's own news
//
// Nothing is overwritten blindly: a board changed on both sides is merged item by item, a note changed on both sides
// is kept twice, and a file deleted on one side but changed on the other stays.
const (
	notesMax   = 3 << 20   // bytes a file may have
	notesChunk = 512 << 10 // bytes of text per message
	notesPoll  = 3 * time.Second
)

type noteChange struct {
	K    string `json:"k"`
	Was  string `json:"was"`
	Base string `json:"base"`
	Text string `json:"text"`
	Del  bool   `json:"del"`
}

type noteDoc struct {
	K    string `json:"k"`
	Text string `json:"text,omitempty"`
	Same bool   `json:"same,omitempty"`
	Mod  int64  `json:"mod"` // ms
	skip bool   // there, but can't be sent (too big, unreadable): never reported as gone
}

// docsDir is ~/Documents, or $ISLAND_DOCS (tests).
func docsDir() string {
	if d := os.Getenv("ISLAND_DOCS"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Documents")
}

var noteKinds = map[string]struct{ dir, ext string }{"todo": {"Todo", ".md"}, "notes": {"Notes", ".json"}}

// notePath turns a key into its file, or "" if it isn't a name this sync may touch.
func notePath(k string) string {
	kind, name, _ := strings.Cut(k, "/")
	d, ok := noteKinds[kind]
	if !ok || len(name) > 200 || len(name) <= len(d.ext) || !strings.HasSuffix(name, d.ext) || name[0] == '.' ||
		strings.ContainsAny(name, "/\\\x00\n") {
		return ""
	}
	return filepath.Join(docsDir(), d.dir, name)
}

func noteHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:8])
}

// readNotes reads every file. missing holds the kinds whose folder isn't there at all.
func readNotes() (docs map[string]noteDoc, missing map[string]bool, err error) {
	docs, missing = map[string]noteDoc{}, map[string]bool{}
	for kind, d := range noteKinds {
		list, err := os.ReadDir(filepath.Join(docsDir(), d.dir))
		if errors.Is(err, fs.ErrNotExist) {
			missing[kind] = true
			continue
		} else if err != nil {
			return nil, nil, err
		}
		for _, f := range list {
			k := kind + "/" + f.Name()
			p := notePath(k)
			if p == "" || !f.Type().IsRegular() {
				continue
			}
			doc := noteDoc{K: k, skip: true}
			if fi, err := f.Info(); err == nil && fi.Size() <= notesMax {
				if b, err := os.ReadFile(p); err == nil && utf8.Valid(b) && (kind != "notes" || json.Valid(b)) {
					doc = noteDoc{K: k, Text: string(b), Mod: fi.ModTime().UnixMilli()}
				}
			}
			docs[k] = doc
		}
	}
	return docs, missing, nil
}

// toTrash keeps a deleted note findable. Swapped out in tests.
var toTrash = func(path string) error { return exec.Command("gio", "trash", "--", path).Run() }

// applyNote saves one phone change. An error means nothing was saved: the phone keeps its change and tries again.
func applyNote(c noteChange, now noteDoc, exists bool) error {
	path := notePath(c.K)
	if path == "" || now.skip || len(c.Text) > notesMax {
		return errors.New("not a note I can save")
	}
	isNote := strings.HasPrefix(c.K, "notes/")
	untouched := exists && noteHash(now.Text) == c.Was
	switch {
	case c.Del:
		if !untouched {
			return nil // gone already, or changed here since: the PC's version stays and goes back to the phone
		}
		return toTrash(path)
	case isNote && !json.Valid([]byte(c.Text)):
		return errors.New("not a note")
	case !exists || untouched || now.Text == c.Text:
	case isNote:
		k, text, err := noteCopy(c.Text)
		if err != nil {
			return err
		}
		return writeAtomic(notePath(k), []byte(text), 0o644)
	default:
		c.Text = mergeBoard(c.Base, c.Text, now.Text)
	}
	return writeAtomic(path, []byte(c.Text), 0o644)
}

// noteCopy gives a note a new id and says in its title where it came from.
func noteCopy(text string) (key, out string, err error) {
	n := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(text), &n); err != nil {
		return "", "", err
	}
	b := make([]byte, 8)
	rand.Read(b)
	id := "n" + hex.EncodeToString(b)
	var title string
	json.Unmarshal(n["title"], &title)
	n["id"], _ = json.Marshal(id)
	n["title"], _ = json.Marshal(strings.TrimSpace(title + " (phone copy)"))
	raw, err := json.Marshal(n)
	return "notes/" + id + ".json", string(raw), err
}

// boardItem is one "- [ ] text ⏰ time" line and the indented lines under it (its files).
type boardItem struct {
	key, text, when, extra string // key = text without its time, numbered when the same text is there twice
	done                   bool
}

// A time, as the phone (when.dart) and Island (When.js) write it: at the end of an item, or on a line above the first one
// for the whole board.
const timeMark = `⏰ \d{4}-\d\d-\d\d \d\d:\d\d(?: 🔁 (?:day|week|month))?`

var (
	itemTime = regexp.MustCompile(`^(.*?) ?(` + timeMark + `)\s*$`)
	headTime = regexp.MustCompile(`(?m)^(` + timeMark + `)\s*?$`)
)

// setHeadTime puts a board's time under its title, or takes it away.
func setHeadTime(head, when string) string {
	var title, rest []string
	for _, l := range strings.Split(strings.TrimRight(head, "\n"), "\n") {
		switch {
		case headTime.MatchString(l):
		case len(title) == 0 && strings.HasPrefix(l, "# "):
			title = append(rest, l)
			rest = nil
		case l != "" || len(rest) > 0:
			rest = append(rest, l)
		}
	}
	out := title
	if len(title) > 0 {
		out = append(out, "")
	}
	if when != "" {
		out = append(out, when, "")
	}
	if len(rest) > 0 {
		out = append(append(out, rest...), "")
	}
	return strings.Join(out, "\n") + "\n"
}

func parseBoard(s string) (head string, items []boardItem) {
	seen := map[string]int{}
	for _, l := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		if len(l) >= 5 && l[:3] == "- [" && l[4] == ']' && strings.ContainsRune(" xX", rune(l[3])) {
			text, when := strings.TrimPrefix(l[5:], " "), ""
			if m := itemTime.FindStringSubmatch(text); m != nil {
				text, when = m[1], m[2]
			}
			seen[text]++
			items = append(items, boardItem{key: text + "\x00" + strings.Repeat("+", seen[text]), text: text, when: when, done: l[3] != ' '})
		} else if len(items) == 0 {
			head += l + "\n"
		} else {
			items[len(items)-1].extra += l + "\n"
		}
	}
	return head, items
}

// mergeBoard puts the phone's changes (base → phone) into the PC's board.
func mergeBoard(base, phone, pc string) string {
	index := func(items []boardItem) map[string]boardItem {
		m := map[string]boardItem{}
		for _, it := range items {
			m[it.key] = it
		}
		return m
	}
	baseHead, baseList := parseBoard(base)
	phoneHead, phoneList := parseBoard(phone)
	head, pcList := parseBoard(pc)
	if was, now := headTime.FindString(baseHead), headTime.FindString(phoneHead); was != now {
		head = setHeadTime(head, now)
	}
	was, mine, theirs := index(baseList), index(phoneList), index(pcList)

	var out []boardItem
	for _, it := range pcList {
		b, inBase := was[it.key]
		p, inPhone := mine[it.key]
		if inBase && !inPhone {
			continue // removed on the phone
		}
		if inBase && p.done != b.done {
			it.done = p.done
		}
		if inBase && p.when != b.when {
			it.when = p.when
		}
		if inBase && p.extra != b.extra {
			it.extra = p.extra
		}
		out = append(out, it)
	}
	// the phone's new items go after the same neighbour they have there
	for i, it := range phoneList {
		_, inBase := was[it.key]
		_, inPC := theirs[it.key]
		if inBase || inPC {
			continue
		}
		at := 0
		for j := i - 1; j >= 0 && at == 0; j-- {
			for n, o := range out {
				if o.key == phoneList[j].key {
					at = n + 1
				}
			}
		}
		if at == 0 && i > 0 {
			at = len(out) // none of its neighbours is left
		}
		out = append(out[:at], append([]boardItem{it}, out[at:]...)...)
	}
	var sb strings.Builder
	sb.WriteString(head)
	for _, it := range out {
		mark := " "
		if it.done {
			mark = "x"
		}
		line := "- [" + mark + "] " + it.text
		if it.when != "" {
			line += " " + it.when
		}
		sb.WriteString(line + "\n" + it.extra)
	}
	return sb.String()
}

// notesSync takes a phone's changes and answers with everything that differs from what it has.
func (s *server) notesSync(p *session, have map[string]string, changes []noteChange) {
	s.notesMu.Lock()
	defer s.notesMu.Unlock()
	docs, _, err := readNotes()
	if err != nil {
		log.Printf("notes: %v", err)
		p.send(map[string]any{"t": "notes", "ack": true})
		return
	}
	first, had := p.notes == nil, len(have)
	sent, failed := map[string]noteChange{}, map[string]bool{}
	for _, c := range changes {
		now, exists := docs[c.K]
		if err := applyNote(c, now, exists); err != nil {
			log.Printf("notes: saving %q: %v", c.K, err)
			failed[c.K] = true
		}
		sent[c.K] = c
	}
	if have == nil {
		have = map[string]string{}
	}
	for k := range failed {
		delete(have, k) // not answered: the phone still has its change waiting
	}
	p.notes = have
	s.notesSend(p, sent, failed, true)
	if first || len(changes) > 0 {
		log.Printf("notes: %s synced (it had %d, sent %d changes, now has %d)", p.name, had, len(changes), len(p.notes))
	}
	if len(changes) > 0 {
		s.toIsland(map[string]string{"ev": "notes"})
	}
}

// notesSend sends what differs from p.notes. Call with notesMu held.
func (s *server) notesSend(p *session, sent map[string]noteChange, failed map[string]bool, ack bool) {
	docs, missing, err := readNotes()
	if err != nil {
		log.Printf("notes: %v", err)
		if ack {
			p.send(map[string]any{"t": "notes", "ack": true})
		}
		return
	}
	var out []noteDoc
	gone, want := []string{}, []string{}
	for k, d := range docs {
		c, wasSent := sent[k]
		h := noteHash(d.Text)
		if d.skip || failed[k] || (p.notes[k] == h && !wasSent) {
			continue
		}
		p.notes[k] = h
		if wasSent && !c.Del && c.Text == d.Text {
			d.Text, d.Same = "", true
		}
		out = append(out, d)
	}
	lost := func(k string) {
		if _, there := docs[k]; there || failed[k] {
			return
		}
		kind, _, _ := strings.Cut(k, "/")
		if c, wasSent := sent[k]; missing[kind] && !(wasSent && c.Del) {
			want = append(want, k)
		} else {
			gone = append(gone, k)
		}
		delete(p.notes, k)
	}
	for k := range p.notes {
		lost(k)
	}
	for k := range sent {
		if _, inHave := p.notes[k]; !inHave && !contains(gone, k) && !contains(want, k) {
			lost(k)
		}
	}
	if !ack && len(out)+len(gone)+len(want) == 0 {
		return
	}
	sort.Slice(out, func(i, j int) bool { return out[i].K < out[j].K })
	for {
		n, size := 0, 0
		for n < len(out) && (n == 0 || size+len(out[n].Text) <= notesChunk) {
			size += len(out[n].Text)
			n++
		}
		last := n == len(out)
		m := map[string]any{"t": "notes", "docs": append([]noteDoc{}, out[:n]...), "ack": ack && last}
		if last {
			m["gone"], m["want"] = gone, want
		}
		if p.send(m) != nil || last {
			return
		}
		out = out[n:]
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// notesStat changes whenever a file in the two folders does (stat only).
func notesStat() string {
	var sb strings.Builder
	for _, kind := range []string{"todo", "notes"} {
		list, err := os.ReadDir(filepath.Join(docsDir(), noteKinds[kind].dir))
		if err != nil {
			sb.WriteString("-")
		}
		for _, f := range list {
			if fi, err := f.Info(); err == nil && fi.Mode().IsRegular() {
				sb.WriteString(f.Name() + fi.ModTime().String() + "\n")
			}
		}
	}
	return sb.String()
}

// watchNotes sends what Island (or an editor) changed to every phone that synced on this link.
func (s *server) watchNotes(every time.Duration) {
	seen := ""
	for range time.Tick(every) {
		list := s.sessions()
		if len(list) == 0 {
			continue
		}
		st := notesStat()
		if st == seen {
			continue
		}
		seen = st
		s.notesMu.Lock()
		for _, p := range list {
			if p.notes != nil {
				s.notesSend(p, nil, nil, false)
			}
		}
		s.notesMu.Unlock()
	}
}
