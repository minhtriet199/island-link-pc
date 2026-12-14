package main

import "testing"

func TestRingReachesThePhoneAndIslandSeesIt(t *testing.T) {
	s, _ := testServer(t)
	if s.ring(true) == nil {
		t.Fatal("no phone, no error")
	}
	enc, r := online(t, s)
	go s.ring(true)
	if m := reply(t, r); m.T != "ring" || !m.On {
		t.Fatalf("got %+v", m)
	}
	ringing := func() bool { return s.snapshot().Phones[0].Ringing }
	enc.Encode(msg{T: "ringing", On: true})
	waitFor(t, ringing)
	enc.Encode(msg{T: "ringing"}) // "Found it" on the phone
	waitFor(t, func() bool { return !ringing() })
	go s.ring(false)
	if m := reply(t, r); m.T != "ring" || m.On {
		t.Fatalf("got %+v", m)
	}
}
