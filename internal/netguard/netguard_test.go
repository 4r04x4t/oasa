package netguard

import (
	"errors"
	"net/netip"
	"testing"
)

func TestPublicAddress(t *testing.T) {
	for address, public := range map[string]bool{
		"8.8.8.8": true, "2a00:1450:4001::1": true, "127.0.0.1": false, "10.1.2.3": false, "192.168.1.1": false,
		"172.16.0.1": false, "169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "::1": false,
		"fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false, "::ffff:192.168.0.1": false, "224.0.0.1": false,
	} {
		if got := PublicAddress(netip.MustParseAddr(address)); got != public {
			t.Errorf("%s public=%v, want %v", address, got, public)
		}
	}
}

func TestCheckDialAndHost(t *testing.T) {
	if err := CheckDial("8.8.8.8:80"); err != nil {
		t.Errorf("public dial: %v", err)
	}
	for _, address := range []string{"127.0.0.1:8000", "[::1]:80", "10.0.0.1:443", "[fe80::1]:80"} {
		if err := CheckDial(address); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("%s: %v, want ErrBlockedAddress", address, err)
		}
	}
	if err := CheckDial("radio.example:80"); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("unresolved host: %v, want ErrBlockedAddress", err)
	}
	if err := CheckHost("radio.example"); err != nil {
		t.Errorf("host name: %v", err)
	}
	if err := CheckHost("192.168.0.9"); !errors.Is(err, ErrBlockedAddress) {
		t.Errorf("private literal host: %v", err)
	}
}
