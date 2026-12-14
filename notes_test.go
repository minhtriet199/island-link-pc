package main

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// notesPhone is a phone on a pipe: ask() sends a sync and returns the PC's whole answer as one message.
type notesPhone struct {
	s *server
	p *session
	r *bufio.Reader
	t *testing.T
}

type notesReply struct {
	T    string    `json:"t"`
	Docs []noteDoc `json:"docs"`
	Gone []string  `json:"gone"`
	Want []string  `json:"want"`
	Ack  bool      `json:"ack"`
}

func setupNotes(t *testing.T) (*notesPhone, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("ISLAND_DOCS", dir)
	os.MkdirAll(filepath.Join(dir, "Todo"), 0o755)
	os.MkdirAll(filepath.Join(dir, "Notes"), 0o755)
	old := toTrash
	toTrash = os.Remove
	t.Cleanup(func() { toTrash = old })
	s, _ := testServer(t)
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	b.SetReadDeadline(time.Now().Add(5 * time.Second))
	return &notesPhone{s, newSession(a, "p1", "Pixel"), bufio.NewReader(b), t}, dir
}

func (n *notesPhone) next() (m notesReply) {
	n.t.Helper()
	line, err := n.r.ReadBytes('\n')
	if err != nil {
		n.t.Fatal("no answer:", err)
	}
	json.Unmarshal(line, &m)
	return m
}

func (n *notesPhone) ask(have map[string]string, changes ...noteChange) (all notesReply) {
	n.t.Helper()
	done := make(chan struct{})
	go func() { n.s.notesSync(n.p, have, changes); close(done) }()
	for !all.Ack {
		m := n.next()
		all.Docs, all.Gone, all.Want, all.Ack = append(all.Docs, m.Docs...), append(all.Gone, m.Gone...), append(all.Want, m.Want...), m.Ack
	}
	<-done
	return all
}

func put(t *testing.T, dir, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(dir, name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }

const games = "# Games\n\n- [ ] Mario\n- [x] Haste\n    - [a.png](</x/a.png>)\n- [ ] GTA\n"

func TestNotesFirstSyncThenNothing(t *testing.T) {
	n, dir := setupNotes(t)
	put(t, dir, "Todo/Games.md", games)
	put(t, dir, "Notes/n1.json", `{"id":"n1","text":"hi"}`)
	put(t, dir, "Notes/broken.json", `{"id"`) // half written: left out, not an error
	r := n.ask(nil)
	if len(r.Docs) != 2 || r.Docs[1].Text != games || len(r.Gone) != 0 {
		t.Fatalf("first sync: %+v", r)
	}
	if r = n.ask(map[string]string{"todo/Games.md": noteHash(games), "notes/n1.json": noteHash(`{"id":"n1","text":"hi"}`)}); len(r.Docs)+len(r.Gone) != 0 {
		t.Fatalf("nothing changed, got %+v", r)
	}
}

func TestNotesPhoneChange(t *testing.T) {
	n, dir := setupNotes(t)
	put(t, dir, "Todo/Games.md", games)
	mine := strings.Replace(games, "[ ] Mario", "[x] Mario", 1)
	k := "todo/Games.md"
	r := n.ask(map[string]string{k: noteHash(games)}, noteChange{K: k, Was: noteHash(games), Base: games, Text: mine})
	if get(dir, "Todo/Games.md") != mine {
		t.Fatal("not saved")
	}
	if len(r.Docs) != 1 || !r.Docs[0].Same || r.Docs[0].Text != "" {
		t.Fatalf("want a short \"same\" answer, got %+v", r.Docs)
	}
}

func TestNotesBoardMerge(t *testing.T) {
	phone := "# Games\n\n- [x] Mario\n- [x] Haste\n    - [a.png](</x/a.png>)\n- [ ] Diablo\n"          // ticked Mario, removed GTA, added Diablo
	pc := "# Games\n\n- [ ] Mario\n- [x] Haste\n    - [a.png](</x/a.png>)\n- [ ] GTA\n- [ ] Persona\n" // added Persona
	want := "# Games\n\n- [x] Mario\n- [x] Haste\n    - [a.png](</x/a.png>)\n- [ ] Diablo\n- [ ] Persona\n"
	if got := mergeBoard(games, phone, pc); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := mergeBoard(games, phone, want); got != want {
		t.Fatalf("merging the same change twice changed it:\n%s", got)
	}
	// the same text twice, only the second one ticked
	if got := mergeBoard("- [ ] a\n- [ ] a\n", "- [ ] a\n- [x] a\n", "- [ ] a\n- [ ] a\n- [ ] b\n"); got != "- [ ] a\n- [x] a\n- [ ] b\n" {
		t.Fatalf("doubles: %s", got)
	}
	// both made a board with this name: keep everything
	if got := mergeBoard("", "# N\n\n- [ ] p\n", "# N\n\n- [ ] q\n"); got != "# N\n\n- [ ] p\n- [ ] q\n" {
		t.Fatalf("two new boards: %q", got)
	}
}

func TestNotesBoardMergeTimes(t *testing.T) {
	base := "# Home\n\n- [ ] Rent ⏰ 2026-12-31 09:00 🔁 month\n- [ ] Call\n- [ ] Wash\n"
	// the phone moved Rent on, timed Call and the board; the PC ticked Call and timed Wash
	phone := "# Home\n\n⏰ 2026-12-20 18:00\n\n- [ ] Rent ⏰ 2027-01-31 09:00 🔁 month\n- [ ] Call ⏰ 2026-12-15 10:00\n- [ ] Wash\n"
	pc := "# Home\n\n- [ ] Rent ⏰ 2026-12-31 09:00 🔁 month\n- [x] Call\n- [ ] Wash ⏰ 2026-12-16 08:00\n"
	want := "# Home\n\n⏰ 2026-12-20 18:00\n\n- [ ] Rent ⏰ 2027-01-31 09:00 🔁 month\n- [x] Call ⏰ 2026-12-15 10:00\n- [ ] Wash ⏰ 2026-12-16 08:00\n"
	got := mergeBoard(base, phone, pc)
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	// and taken away again on the phone, words under the title stay
	if got := mergeBoard(phone, base, strings.Replace(want, "18:00\n", "18:00\n\nwords\n", 1)); got !=
		"# Home\n\nwords\n\n- [ ] Rent ⏰ 2026-12-31 09:00 🔁 month\n- [x] Call\n- [ ] Wash ⏰ 2026-12-16 08:00\n" {
		t.Fatalf("times taken away: %s", got)
	}
}

func TestNoteChangedOnBothSidesIsKeptTwice(t *testing.T) {
	n, dir := setupNotes(t)
	was, pc := `{"id":"n1","title":"Plan","text":"a"}`, `{"id":"n1","title":"Plan","text":"pc"}`
	put(t, dir, "Notes/n1.json", pc)
	r := n.ask(map[string]string{"notes/n1.json": noteHash(was)},
		noteChange{K: "notes/n1.json", Was: noteHash(was), Text: `{"id":"n1","title":"Plan","text":"phone","draw":[{"p":[1.5,2]}]}`})
	if get(dir, "Notes/n1.json") != pc || len(r.Docs) != 2 {
		t.Fatalf("PC version must stay and the phone's must come back as a copy: %+v", r.Docs)
	}
	for _, d := range r.Docs {
		if d.K != "notes/n1.json" && (!strings.Contains(d.Text, "Plan (phone copy)") || !strings.Contains(d.Text, `"p":[1.5,2]`)) {
			t.Fatalf("copy = %s", d.Text)
		}
	}
}

func TestNotesDelete(t *testing.T) {
	n, dir := setupNotes(t)
	put(t, dir, "Todo/Games.md", games)
	k := "todo/Games.md"
	// changed on the PC since: it stays and goes back to the phone
	r := n.ask(map[string]string{k: "old"}, noteChange{K: k, Was: "old", Del: true})
	if len(r.Docs) != 1 || r.Docs[0].Text != games {
		t.Fatalf("a changed board must survive: %+v", r)
	}
	r = n.ask(map[string]string{k: noteHash(games)}, noteChange{K: k, Was: noteHash(games), Del: true})
	if len(r.Gone) != 1 || get(dir, "Todo/Games.md") != "" {
		t.Fatalf("not deleted: %+v", r)
	}
}

// The folder vanished (new install, moved): the phone is asked for its copies, not told to delete them.
func TestNotesFolderGone(t *testing.T) {
	n, dir := setupNotes(t)
	os.RemoveAll(filepath.Join(dir, "Todo"))
	r := n.ask(map[string]string{"todo/Games.md": "x", "notes/n1.json": "y"})
	if len(r.Want) != 1 || r.Want[0] != "todo/Games.md" || len(r.Gone) != 1 {
		t.Fatalf("%+v", r)
	}
}

func TestNotesBadKeys(t *testing.T) {
	n, dir := setupNotes(t)
	for _, k := range []string{"todo/../x.md", "todo/.x.md", "todo/a/b.md", "todo/x.txt", "evil/x.md", "todo/.md", "notes/x.md", ""} {
		if notePath(k) != "" {
			t.Errorf("%q must not be allowed", k)
		}
	}
	r := n.ask(nil, noteChange{K: "todo/../../x.md", Text: "x"}, noteChange{K: "notes/bad.json", Text: "{"})
	if len(r.Docs)+len(r.Gone) != 0 || get(dir, "Notes/bad.json") != "" {
		t.Fatalf("unsaved changes must stay unanswered: %+v", r)
	}
}

// Island's edits are pushed; big answers are split and only the last part is the ack.
func TestNotesPushAndChunks(t *testing.T) {
	n, dir := setupNotes(t)
	big := `{"id":"x","text":"` + strings.Repeat("a", notesChunk*2/3) + `"}`
	for _, id := range []string{"a", "b", "c"} {
		put(t, dir, "Notes/"+id+".json", big)
	}
	if r := n.ask(nil); len(r.Docs) != 3 {
		t.Fatalf("got %d docs", len(r.Docs))
	}
	n.s.mu.Lock()
	n.s.online["p1"] = n.p
	n.s.mu.Unlock()
	put(t, dir, "Todo/New.md", games)
	go n.s.watchNotes(5 * time.Millisecond)
	if m := n.next(); m.Ack || len(m.Docs) != 1 || m.Docs[0].K != "todo/New.md" {
		t.Fatalf("push = %+v", m)
	}
	os.Remove(filepath.Join(dir, "Todo/New.md"))
	if m := n.next(); len(m.Gone) != 1 {
		t.Fatalf("push = %+v", m)
	}
}

func TestReadLongMsg(t *testing.T) {
	text := strings.Repeat("x", 3*maxLine)
	in := `{"t":"clip","text":"` + text + "\"}\n{\"t\":\"pong\"}\n"
	r := bufio.NewReaderSize(strings.NewReader(in), maxLine)
	var a, b msg
	if readLongMsg(r, &a) != nil || a.Text != text || readLongMsg(r, &b) != nil || b.T != "pong" {
		t.Fatal("long message not read whole")
	}
	r = bufio.NewReaderSize(strings.NewReader(strings.Repeat("x", maxMsg+2*maxLine)), maxLine)
	if readLongMsg(r, &a) == nil {
		t.Fatal("no limit")
	}
}
