package main

import (
	"net"
	"testing"
	"time"
)

// A phone's address is remembered across restarts and an offline phone gets a knock there.
func TestKnockReachesOfflinePhone(t *testing.T) {
	s, _ := testServer(t)
	s.phones["p1"] = newPhone("p1", "Pixel", "k")
	s.noteAddr("p1", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 50000})
	if got := loadPhones()["p1"].Addr; got != "127.0.0.1" {
		t.Fatalf("saved addr = %q", got)
	}

	ln, err := net.ListenPacket("udp", "127.0.0.1:47801")
	if err != nil {
		t.Skip("knock port busy:", err)
	}
	defer ln.Close()
	old := knockAfter
	knockAfter = []time.Duration{0}
	defer func() { knockAfter = old }()

	s.knockAll("test")
	ln.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 64)
	n, _, err := ln.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "{\"t\":\"knock\"}\n" {
		t.Fatalf("knock = %q, %v", buf[:n], err)
	}

	// online phones are left alone
	s.online["p1"] = &session{id: "p1"}
	if a := s.offlineAddrs(); len(a) != 0 {
		t.Fatalf("online phone still knocked: %v", a)
	}
}

// Every broadcast address is a valid IPv4 address (nothing is sent: a real phone would hear it).
func TestBroadcastAddrs(t *testing.T) {
	for _, a := range broadcastAddrs() {
		if ip := net.ParseIP(a); ip == nil || ip.To4() == nil {
			t.Fatalf("bad broadcast address %q", a)
		}
	}
}

// A phone's "where" gets a knock back at its address; anything else (an echoed knock) gets nothing.
func TestProbeGetsKnock(t *testing.T) {
	l, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.LocalAddr().(*net.UDPAddr).Port
	l.Close()
	// the phone's knock listener, where the answer must land
	phone, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer phone.Close()
	go answerProbes(port, phone.LocalAddr().(*net.UDPAddr).Port) // the helper side, on a free port
	time.Sleep(100 * time.Millisecond)
	helper := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	buf := make([]byte, 64)

	phone.WriteTo([]byte(`{"t":"knock"}`+"\n"), helper)
	phone.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, _, err := phone.ReadFrom(buf); err == nil {
		t.Fatalf("answered a knock: %q", buf[:n])
	}

	phone.WriteTo([]byte(`{"t":"where"}`+"\n"), helper)
	phone.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := phone.ReadFrom(buf)
	if err != nil || string(buf[:n]) != "{\"t\":\"knock\"}\n" {
		t.Fatalf("answer = %q, %v", buf[:n], err)
	}
}
