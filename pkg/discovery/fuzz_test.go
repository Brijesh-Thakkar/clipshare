package discovery

import (
	"net"
	"testing"
)

// FuzzParseBeacon hammers the parser for unauthenticated UDP datagrams and
// the registration path behind it. Invariants: no panic; accepted beacons
// satisfy the field limits; the peer table never exceeds MaxPeers.
func FuzzParseBeacon(f *testing.F) {
	f.Add([]byte(`{"id":"abc","addr":":9090"}`))
	f.Add([]byte(`{"id":"abc","addr":"10.0.0.1:9090","ts":1800000000,"mac":"00ff"}`))
	f.Add([]byte(`{"id":"a\u0000","addr":":1"}`))
	f.Add([]byte(`{"id":`))
	f.Add([]byte(`[]`))
	f.Add([]byte(`null`))
	f.Add([]byte{})

	r := NewRegistry("self", ":9090", ":0", "127.0.0.1:9")
	src := &net.UDPAddr{IP: net.ParseIP("192.168.1.9"), Port: 1234}

	f.Fuzz(func(t *testing.T, in []byte) {
		b, err := parseBeacon(in)
		if err == nil {
			if !validField(b.ID) || !validField(b.Addr) {
				t.Fatalf("accepted invalid fields: %+v", b)
			}
			if len(in) > maxBeaconSize {
				t.Fatalf("accepted %d-byte datagram", len(in))
			}
			r.registerBeaconFrom(b, src)
		}
		if n := len(r.Peers()); n > MaxPeers {
			t.Fatalf("peer table grew to %d", n)
		}
	})
}
