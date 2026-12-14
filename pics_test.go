package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestPicsAskSaveSend(t *testing.T) {
	ph, dir := setupNotes(t)
	data := []byte("a picture")
	name := noteHash(string(data)) + ".jpg"
	put(t, dir, "Notes/a.json", `{"id":"a","body":[{"t":"pic","k":"`+name+`"},{"t":"text","s":"0123456789abcdef.jpg?"}]}`)
	var got struct {
		T, K, Data string
		Want       []string
	}
	read := func() {
		t.Helper()
		line, err := ph.r.ReadBytes('\n')
		if err != nil {
			t.Fatal(err)
		}
		got.Want = nil
		json.Unmarshal(line, &got)
	}
	go ph.s.askPics(ph.p)
	read()
	if got.T != "pics" || !reflect.DeepEqual(got.Want, []string{name}) {
		t.Fatalf("asked %+v", got)
	}
	ph.s.askPics(ph.p) // asked already: a second message would block on the pipe

	b64 := base64.StdEncoding.EncodeToString(data)
	for _, bad := range [][2]string{{"../a.jpg", b64}, {"0123456789abcdef.jpg", b64}, {name, "%%"}, {name, ""}} {
		if savePic(bad[0], bad[1]) {
			t.Errorf("saved %v", bad)
		}
	}
	if !savePic(name, b64) || get(dir, "Notes/img/"+name) != string(data) {
		t.Fatal("not saved")
	}
	go ph.s.sendPics(ph.p, []string{"../../x", "0123456789abcdef.jpg", name})
	read()
	if got.T != "pic" || got.K != name || got.Data != b64 {
		t.Fatalf("sent %+v", got)
	}
}

func TestTidyPics(t *testing.T) {
	_, dir := setupNotes(t)
	used, old, fresh := "00000000000000aa.jpg", "00000000000000bb.jpg", "00000000000000cc.png"
	put(t, dir, "Notes/a.json", `{"id":"a","body":[{"t":"pic","k":"`+used+`"}]}`)
	os.MkdirAll(filepath.Join(dir, "Notes/img"), 0o755)
	long := time.Now().Add(-2 * picKeep)
	for _, n := range []string{used, old, fresh, "mine.jpg"} {
		put(t, dir, "Notes/img/"+n, "x")
		if n != fresh {
			os.Chtimes(filepath.Join(dir, "Notes/img", n), long, long)
		}
	}
	put(t, dir, "Notes/b.json", `{broken`)
	tidyPics(time.Now())
	if get(dir, "Notes/img/"+old) == "" {
		t.Fatal("a note couldn't be read: nothing may go")
	}
	os.Remove(filepath.Join(dir, "Notes/b.json"))
	tidyPics(time.Now())
	for n, there := range map[string]bool{used: true, old: false, fresh: true, "mine.jpg": true} {
		if (get(dir, "Notes/img/"+n) != "") != there {
			t.Errorf("%s: there = %v", n, !there)
		}
	}
}
