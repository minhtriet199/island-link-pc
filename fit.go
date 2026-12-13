package main

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"
)

// Fitness sync: the `fit` tracker's data (~/Documents/Fitness/data, or $FIT_DIR) on the PC and in the phone app.
// log.jsonl is append-only, one entry per line; readers keep the newest "mod" per id ("del" hides one). So syncing
// is only moving lines, never merging fields:
//
//	phone → pc  {"t":"fit","since":N,"entries":[…],"plan":{…}}   N = PC log lines the phone has; entries = its unsent
//	            lines; plan = plan changes saved on the phone while offline (merged before the reply, which carries the result)
//	phone → pc  {"t":"fitplan","plan":{…}}           targets the phone's coach chat changed (only known keys)
//	pc → phone  {"t":"fit","n":M,"entries":[…],"plan":{…},"more":bool,"ack":bool}   lines N…M + plan.json; ack = reply to the phone, got = how many of its entries arrived (it drops that many)
//
// The reply is read BEFORE the phone's lines are appended, so a phone never gets its own lines back. The phone syncs
// on every connect; while it's online the PC also pushes whatever the CLI, Island or the coach chat wrote.
const (
	fitChunk    = 300             // lines per message (a few dozen KB, far under maxLine)
	fitMaxEntry = 8192            // bytes; a long workout (12 exercises x 5 sets) is about 2 KB
	fitPoll     = 3 * time.Second // stat only; files are read when they changed
)

var fitKinds = map[string]bool{"food": true, "preset": true, "weight": true, "gym": true, "water": true, "steps": true, "waist": true, "move": true, "routine": true, "exercise": true, "report": true}

func fitDir() string {
	if d := os.Getenv("FIT_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Documents", "Fitness", "data")
}

func fitLog() string  { return filepath.Join(fitDir(), "log.jsonl") }
func fitPlan() string { return filepath.Join(fitDir(), "plan.json") }

// fitLines returns the log's lines (bad ones included: line numbers are the sync position).
func fitLines() [][]byte {
	b, err := os.ReadFile(fitLog())
	if err != nil {
		return nil
	}
	return bytes.Split(bytes.TrimRight(b, "\n"), []byte("\n"))
}

// cleanEntry checks one phone entry and returns it as a compact single line, or nil.
func cleanEntry(raw json.RawMessage) []byte {
	var e map[string]any
	if json.Unmarshal(raw, &e) != nil {
		return nil
	}
	id, _ := e["id"].(string)
	k, _ := e["k"].(string)
	if _, ok := e["mod"].(float64); !ok || id == "" || len(id) > 80 || !fitKinds[k] {
		return nil
	}
	b, err := json.Marshal(e)
	if err != nil || len(b) > fitMaxEntry {
		return nil
	}
	return b
}

func fitAppend(entries []json.RawMessage) error {
	var buf bytes.Buffer
	for _, raw := range entries {
		if b := cleanEntry(raw); b != nil {
			buf.Write(b)
			buf.WriteByte('\n')
		}
	}
	if buf.Len() == 0 {
		return nil
	}
	if err := os.MkdirAll(fitDir(), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(fitLog(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.Write(buf.Bytes()) // one write: the CLI appending at the same time can't split a line
	return err
}

// fitPlanKeys are what a phone may change in plan.json (its coach chat's targets); anything else is ignored.
var fitPlanKeys = map[string]bool{"goalKg": true, "kcal": true, "protein": true, "waterMl": true, "steps": true, "lateHour": true, "note": true, "tips": true, "days": true, "remind": true, "cycle": true}

// fitPlanPatch merges a phone's plan change into plan.json; the poll then pushes the result to every phone.
func (s *server) fitPlanPatch(raw json.RawMessage) error {
	var patch map[string]json.RawMessage
	if err := json.Unmarshal(raw, &patch); err != nil {
		return err
	}
	s.fitMu.Lock()
	defer s.fitMu.Unlock()
	plan := map[string]json.RawMessage{}
	if b, err := os.ReadFile(fitPlan()); err == nil {
		json.Unmarshal(b, &plan)
	}
	for k, v := range patch {
		switch {
		case !fitPlanKeys[k]:
		case k == "days" || k == "remind":
			plan[k] = mergeObject(plan[k], v) // one day's targets must not wipe the others
		default:
			plan[k] = v
		}
	}
	b, err := json.MarshalIndent(plan, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(fitPlan(), append(b, '\n'), 0o644)
}

// mergeObject adds patch's keys to old (both JSON objects); a null value removes that key.
func mergeObject(old, patch json.RawMessage) json.RawMessage {
	o, p := map[string]json.RawMessage{}, map[string]json.RawMessage{}
	json.Unmarshal(old, &o)
	if json.Unmarshal(patch, &p) != nil {
		return old
	}
	for k, v := range p {
		if string(v) == "null" {
			delete(o, k)
		} else {
			o[k] = v
		}
	}
	b, _ := json.Marshal(o)
	return b
}

// fitState is what the PC knows about the files, to skip work when nothing changed.
type fitState struct {
	logSize int64
	planMod int64
}

func fitStat() fitState {
	var st fitState
	if fi, err := os.Stat(fitLog()); err == nil {
		st.logSize = fi.Size()
	}
	if fi, err := os.Stat(fitPlan()); err == nil {
		st.planMod = fi.ModTime().UnixNano()
	}
	return st
}

// fitSync answers a phone's sync and stores its lines; push = the PC's own update, sent only if something is new.
func (s *server) fitSync(p *session, since int, entries []json.RawMessage, push bool) {
	s.fitMu.Lock()
	defer s.fitMu.Unlock()
	lines := fitLines()
	if since < 0 || since > len(lines) { // the log was replaced (restore, new PC): start over
		since = 0
	}
	out, more := lines[since:], false
	if len(out) > fitChunk {
		out, more = out[:fitChunk], true
	}
	if err := fitAppend(entries); err != nil {
		log.Printf("fit: saving phone entries: %v", err)
		p.send(msg{T: "toast", Msg: "The PC couldn't save your fitness log."})
	}
	n := since + len(out)
	if !more { // the phone's own lines are now at the end: it has them already
		n = len(fitLines())
	}
	st := fitStat()
	planRaw, _ := os.ReadFile(fitPlan())
	if !json.Valid(planRaw) {
		planRaw = []byte("null") // a half-written edit: the next poll sends it
		st.planMod = 0
	}
	s.mu.Lock()
	unchanged := push && p.fitN == n && p.fitPlan == st.planMod
	p.fitN, p.fitPlan = n, st.planMod
	s.mu.Unlock()
	if unchanged {
		return
	}
	if !push {
		log.Printf("fit: %s synced (sent %d lines, got %d, log has %d)", p.name, len(out), len(entries), n)
	}
	rows := make([]json.RawMessage, 0, len(out))
	for _, l := range out {
		if json.Valid(l) {
			rows = append(rows, l)
		}
	}
	p.send(map[string]any{"t": "fit", "n": n, "entries": rows, "plan": json.RawMessage(planRaw), "more": more, "ack": !push, "got": len(entries)})
}

// watchFit pushes PC-side changes (CLI, Island card, coach chat) to every synced phone.
func (s *server) watchFit(every time.Duration) {
	var seen fitState
	for range time.Tick(every) {
		st := fitStat()
		if st == seen {
			continue
		}
		seen = st
		s.mu.Lock()
		since := map[*session]int{}
		for _, p := range s.online {
			if p.fitN >= 0 {
				since[p] = p.fitN
			}
		}
		s.mu.Unlock()
		for p, n := range since {
			s.fitSync(p, n, nil, true)
		}
	}
}
