package main

import "errors"

// Find my phone: Island's button makes the phone ring (its alarm sound, so silent mode doesn't matter).
//
//	island → pc     control line "ring 1" / "ring 0"
//	pc → phone      {"t":"ring","on":true|false}
//	phone → pc      {"t":"ringing","on":…}   it really started / stopped (also from the phone's own "Found it" button)
func (s *server) ring(on bool) error {
	sess := s.sessions()
	if len(sess) == 0 {
		return errors.New("the phone isn't connected")
	}
	for _, p := range sess {
		p.send(msg{T: "ring", On: on})
	}
	return nil
}

func (s *server) setRinging(p *session, on bool) {
	s.mu.Lock()
	p.ringing = on
	s.mu.Unlock()
	s.stateChanged()
}
