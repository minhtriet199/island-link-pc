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

// fitPhone is a phone session on a pipe; next() returns the PC's next "fit" message.
func fitPhone(t *testing.T, s *server) (*session, func() map[string]any) {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	p := newSession(a, "p1", "Pixel")
	r := bufio.NewReader(b)
	return p, func() map[string]any {
		b.SetReadDeadline(time.Now().Add(2 * time.Second))
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				t.Fatal("no fit message:", err)
			}
			var m map[string]any
			if json.Unmarshal(line, &m) == nil && m["t"] == "fit" {
				return m
			}
		}
	}
}

func setupFit(t *testing.T, lines ...string) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv("FIT_DIR", d)
	os.WriteFile(filepath.Join(d, "log.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "plan.json"), []byte(`{"kcal":2200}`), 0o644)
	return d
}

// First sync sends the PC's lines + plan, stores the phone's lines, and never echoes them back.
func TestFitSyncBothWays(t *testing.T) {
	s, _ := testServer(t)
	setupFit(t, `{"id":"a","mod":1,"k":"food"}`, `{"id":"b","mod":2,"k":"weight"}`)
	p, next := fitPhone(t, s)
	phone := []json.RawMessage{json.RawMessage(`{"id":"ph1","mod":3,"k":"food","name":"pho"}`), json.RawMessage(`{"bad":1}`)}
	go s.fitSync(p, 0, phone, false)
	m := next()
	if n := m["n"].(float64); n != 3 {
		t.Fatalf("n = %v, want 3 (2 PC lines + the phone's 1)", n)
	}
	if m["got"].(float64) != 2 || m["ack"] != true {
		t.Fatalf("got=%v ack=%v, want 2 (bad lines count too: the phone drops what it sent)", m["got"], m["ack"])
	}
	if got := len(m["entries"].([]any)); got != 2 {
		t.Fatalf("sent %d entries, want the 2 PC ones", got)
	}
	if m["plan"].(map[string]any)["kcal"].(float64) != 2200 {
		t.Fatal("plan missing")
	}
	if l := fitLines(); len(l) != 3 || !strings.Contains(string(l[2]), `"ph1"`) {
		t.Fatalf("log = %q", l)
	}
}

// A PC-side change is pushed; a push with nothing new sends nothing.
func TestFitPushOnlyNew(t *testing.T) {
	s, _ := testServer(t)
	d := setupFit(t, `{"id":"a","mod":1,"k":"food"}`)
	p, next := fitPhone(t, s)
	go s.fitSync(p, 0, nil, false)
	next()
	f, _ := os.OpenFile(filepath.Join(d, "log.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"id":"c","mod":5,"k":"gym"}` + "\n")
	f.Close()
	done := make(chan struct{})
	go func() { s.fitSync(p, 1, nil, true); s.fitSync(p, 2, nil, true); close(done) }() // second one: nothing new
	m := next()
	<-done // fitN is only safe to read once both syncs are over (it raced and failed now and then)
	if e := m["entries"].([]any); len(e) != 1 || e[0].(map[string]any)["id"] != "c" {
		t.Fatalf("pushed %v", e)
	}
	if p.fitN != 2 {
		t.Fatalf("fitN = %d", p.fitN)
	}
}

// A phone that is ahead of the log (log replaced) starts over; big logs come in chunks.
func TestFitResetAndChunks(t *testing.T) {
	s, _ := testServer(t)
	lines := make([]string, fitChunk+5)
	for i := range lines {
		lines[i] = `{"id":"x` + string(rune('a'+i%26)) + `","mod":1,"k":"food"}`
	}
	setupFit(t, lines...)
	p, next := fitPhone(t, s)
	go s.fitSync(p, 9999, nil, false)
	m := next()
	if m["more"] != true || m["n"].(float64) != fitChunk {
		t.Fatalf("first chunk: more=%v n=%v", m["more"], m["n"])
	}
	go s.fitSync(p, fitChunk, nil, false)
	if m = next(); m["more"] == true || m["n"].(float64) != float64(fitChunk+5) {
		t.Fatalf("last chunk: more=%v n=%v", m["more"], m["n"])
	}
}

// A phone's plan change keeps the other keys and drops unknown ones.
func TestFitPlanPatch(t *testing.T) {
	s, _ := testServer(t)
	d := setupFit(t)
	if err := s.fitPlanPatch(json.RawMessage(`{"kcal":2050,"note":"rest day","evil":1}`)); err != nil {
		t.Fatal(err)
	}
	var plan map[string]any
	b, _ := os.ReadFile(filepath.Join(d, "plan.json"))
	json.Unmarshal(b, &plan)
	if plan["kcal"].(float64) != 2050 || plan["note"] != "rest day" || plan["evil"] != nil {
		t.Fatalf("plan = %v", plan)
	}
}

func TestFitPlanPatchMergesDays(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FIT_DIR", dir)
	os.WriteFile(filepath.Join(dir, "plan.json"), []byte(`{"kcal":2200,"days":{"2026-12-05":{"kcal":2400},"2026-12-06":{"kcal":1900}}}`), 0o644)
	s := &server{}
	if err := s.fitPlanPatch(json.RawMessage(`{"days":{"2026-12-06":null,"2026-12-07":{"kcal":1950}},"bad":1}`)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "plan.json"))
	var got struct {
		Kcal int                       `json:"kcal"`
		Days map[string]map[string]int `json:"days"`
		Bad  *int                      `json:"bad"`
	}
	json.Unmarshal(b, &got)
	if got.Kcal != 2200 || got.Days["2026-12-05"]["kcal"] != 2400 || got.Days["2026-12-07"]["kcal"] != 1950 || got.Days["2026-12-06"] != nil || got.Bad != nil {
		t.Fatalf("merged plan = %s", b)
	}
}

func TestFitSyncCarriesOfflinePlan(t *testing.T) {
	s, _ := testServer(t)
	setupFit(t)
	p, next := fitPhone(t, s)
	go s.feature(p, msg{T: "fit", Plan: json.RawMessage(`{"days":{"2026-12-06":{"kcal":1900}}}`)})
	m := next()
	days := m["plan"].(map[string]any)["days"].(map[string]any)
	if days["2026-12-06"].(map[string]any)["kcal"].(float64) != 1900 || m["ack"] != true {
		t.Fatalf("reply plan = %v, ack %v: the offline plan must be merged before the reply", m["plan"], m["ack"])
	}
}

// Every kind the phone writes must be stored: an unknown one is dropped while the phone believes it was saved.
func TestFitKeepsEveryPhoneKind(t *testing.T) {
	for _, k := range []string{"food", "preset", "weight", "gym", "water", "steps", "waist", "move", "routine", "exercise", "report"} {
		if cleanEntry(json.RawMessage(`{"id":"x","mod":1,"k":"`+k+`"}`)) == nil {
			t.Errorf("kind %q is dropped", k)
		}
	}
	long := `{"id":"x","mod":1,"k":"gym","note":"` + strings.Repeat("a", 4000) + `"}`
	if cleanEntry(json.RawMessage(long)) == nil {
		t.Error("a long workout is dropped")
	}
}

// The training loop from the phone lands in plan.json as it is.
func TestFitPlanCycle(t *testing.T) {
	s, _ := testServer(t)
	d := setupFit(t)
	if err := s.fitPlanPatch(json.RawMessage(`{"cycle":["r:chest","rest"]}`)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(d, "plan.json"))
	var plan struct{ Cycle []string }
	if json.Unmarshal(b, &plan); len(plan.Cycle) != 2 {
		t.Fatalf("plan = %s", b)
	}
}
