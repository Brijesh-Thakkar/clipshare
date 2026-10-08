package discovery

import (
	"context"
	"net"
	"sync"
	"testing"
)

type sendErrs struct {
	mu   sync.Mutex
	got  []string
	dest []string
}

func (s *sendErrs) record(dest string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dest = append(s.dest, dest)
	s.got = append(s.got, err.Error())
}

func (s *sendErrs) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.got) }

// A node that cannot send its beacon is invisible to every peer, and used to say nothing: the daemon ran and synced with nobody. Every way the
// send can fail is reported, with the destination.
func TestABeaconThatCannotBeSentIsReported(t *testing.T) {
	// 1. the broadcast address cannot be resolved
	r := NewRegistry("self", ":9090", ":0", "not an address")
	se := &sendErrs{}
	r.SetOnSendError(se.record)
	r.sendBeacon(context.Background())
	if se.count() != 1 || se.dest[0] != "not an address" {
		t.Fatalf("an unresolvable destination: reports = %v %v", se.got, se.dest)
	}

	// 2. the socket cannot write (here: it has been closed)
	r = NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	se = &sendErrs{}
	r.SetOnSendError(se.record)
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	r.conn = c
	r.sendBeacon(context.Background())
	if se.count() != 1 || se.dest[0] != "127.0.0.1:9" {
		t.Fatalf("a failing write: reports = %v %v", se.got, se.dest)
	}

	// 3. a send that works reports nothing
	r = NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	se = &sendErrs{}
	r.SetOnSendError(se.record)
	ok, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer ok.Close()
	r.conn = ok
	r.sendBeacon(context.Background())
	if se.count() != 0 {
		t.Fatalf("a successful send was reported: %v", se.got)
	}
}
