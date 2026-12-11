package main

import (
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Waking the phone instead of making it poll:
//
//	pc → phone  {"t":"bye"}    on the main link when this helper stops (shutdown, reboot, log out):
//	                           the phone stops retrying and waits
//	pc → phone  UDP {"t":"knock"} to the phone's last address and as a broadcast on every network the
//	                           PC is on, port knockPort, when the helper starts, the PC wakes from sleep or
//	                           joins a new network (USB tethering, hotspot): the phone connects back to the
//	                           knock's sender, so it follows the PC to a new address without re-pairing
//
//	phone → pc UDP {"t":"where"} broadcast on knockPort by a phone that isn't linked (app opened, Try again,
//	                           Wi-Fi joined, unlocked): the helper answers with a knock to the sender, so the
//	                           phone finds the PC after either side got a new address, outside the 2-min knock window
//
// A knock carries nothing secret. It only makes the phone try the normal TLS link, which checks the
// PC's fingerprint, so a fake knock costs at most one connection attempt.
const knockPort = 47801

// knock times after a start or wake: Wi-Fi may need a few seconds to come back first.
var knockAfter = []time.Duration{0, 3 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute}

// noteAddr remembers where a phone connected from, so a knock can find it later.
func (s *server) noteAddr(id string, addr net.Addr) {
	ip := ""
	if a, ok := addr.(*net.TCPAddr); ok {
		ip = a.IP.String()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.phones[id]
	if !ok || ip == "" || p.Addr == ip {
		return
	}
	p.Addr = ip
	s.phones[id] = p
	if err := savePhones(s.phones); err != nil {
		log.Printf("saving phones: %v", err)
	}
}

// offlineAddrs are the last addresses of the paired phones that aren't connected.
func (s *server) offlineAddrs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, p := range s.phones {
		if s.online[id] == nil && p.Addr != "" {
			out = append(out, p.Addr)
		}
	}
	return out
}

// knockAll tells the offline phones that the PC is here, a few times, until they're all back.
func (s *server) knockAll(why string) {
	start := time.Now()
	for _, at := range knockAfter {
		time.Sleep(time.Until(start.Add(at)))
		addrs := s.offlineAddrs()
		if len(addrs) == 0 {
			return
		}
		if at == 0 {
			log.Printf("%s: knocking on %d phone(s)", why, len(addrs))
		}
		for _, a := range append(addrs, broadcastAddrs()...) {
			knock(a)
		}
	}
}

// answerProbes listens on port and answers a phone's "where" with a knock to the sender's address on replyPort
// (the phone's knock listener; the probe comes from a throwaway socket). Anything else (this PC's own broadcast
// knocks echo back here) is ignored; one answer per sender a second at most.
func answerProbes(port, replyPort int) {
	c, err := net.ListenPacket("udp4", ":"+strconv.Itoa(port))
	if err != nil {
		log.Printf("probe listener: %v (phones on a new network wait for a knock)", err)
		return
	}
	defer c.Close()
	last := map[string]time.Time{}
	buf := make([]byte, 64)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return
		}
		a, ok := from.(*net.UDPAddr)
		if !ok || strings.TrimSpace(string(buf[:n])) != `{"t":"where"}` {
			continue
		}
		ip := a.IP.String()
		if time.Since(last[ip]) < time.Second {
			continue
		}
		if len(last) > 64 {
			clear(last)
		}
		last[ip] = time.Now()
		log.Printf("phone at %s asked where the PC is: knocked back", ip)
		knockTo(ip, replyPort)
	}
}

func knock(ip string) { knockTo(ip, knockPort) }

func knockTo(ip string, port int) {
	c, err := net.Dial("udp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return
	}
	defer c.Close()
	c.Write([]byte(`{"t":"knock"}` + "\n"))
}

// broadcastAddrs are the IPv4 broadcast addresses of the PC's networks (not loopback). A phone that
// changed networks (or is this PC's USB tether / hotspot) hears its knock there.
func broadcastAddrs() []string {
	ifs, _ := net.Interfaces()
	var out []string
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			b := make(net.IP, 4)
			for i := range b {
				b[i] = n.IP.To4()[i] | ^n.Mask[len(n.Mask)-4+i]
			}
			out = append(out, b.String())
		}
	}
	return out
}

// netKey names the PC's current networks; it changes when one comes or goes.
func netKey() string {
	return strings.Join(broadcastAddrs(), " ")
}

// watchWake knocks after the PC wakes up or joins a network. Go's monotonic clock stops while the PC sleeps and the wall
// clock doesn't, so a gap between them means it slept (no D-Bus needed).
func (s *server) watchWake(every time.Duration) {
	wall, mono := time.Now().Round(0), time.Now()
	nets := netKey()
	for range time.Tick(every) {
		if n := netKey(); n != nets {
			nets = n
			if n != "" {
				go s.knockAll("networks changed")
			}
		}
		now := time.Now()
		slept := now.Round(0).Sub(wall) - now.Sub(mono)
		wall, mono = now.Round(0), now
		if slept > every {
			// links from before the sleep are dead but would only time out later: drop them so the
			// phones count as offline and get knocked
			for _, p := range s.sessions() {
				p.conn.Close()
			}
			go func() {
				time.Sleep(time.Second)
				s.knockAll("woke up after " + slept.Round(time.Second).String())
			}()
		}
	}
}

// byeOnStop says goodbye to the phones when systemd stops the helper, then exits.
func (s *server) byeOnStop() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	s.broadcast(msg{T: "bye"})
	time.Sleep(300 * time.Millisecond) // let the TLS records leave before the process ends
	os.Exit(0)
}
