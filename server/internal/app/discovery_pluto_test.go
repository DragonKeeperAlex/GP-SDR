package app

import "testing"

func TestPreferredPlutoURIOnlyAcceptsNetworkTransport(t *testing.T) {
	t.Setenv("GPSDR_PLUTO_URI", "ip:192.168.2.1")
	if got := preferredPlutoURI(); got != "ip:192.168.2.1" {
		t.Fatalf("preferredPlutoURI() = %q", got)
	}
	t.Setenv("GPSDR_PLUTO_URI", "usb:1.59.5")
	if got := preferredPlutoURI(); got != "" {
		t.Fatalf("USB URI must not override discovery, got %q", got)
	}
}

func TestStationPinnedPluto(t *testing.T) {
	t.Setenv("GPSDR_PLUTO_URI", "ip:192.168.4.1")
	t.Setenv("GPSDR_PLUTO_DRIVER", "tezuka")
	calls := 0
	probe := func(args string) (string, error) {
		calls++
		if args != "driver=tezuka,uri=ip:192.168.4.1" {
			t.Fatal(args)
		}
		return "Device identification\n  hw_serial=TEST\n  Channels: 1 Rx, 1 Tx\n", nil
	}
	devices := soapyDevices("", probe)
	if len(devices) != 1 || devices[0].ID != "soapy-tezuka-TEST" || !devices[0].Connected {
		t.Fatal(devices)
	}
	devices = soapyDevices("Found device 0\n driver = plutosdr\n serial = OTHER\nFound device 1\n driver = hackrf\n", probe)
	if len(devices) != 2 || calls != 2 || devices[0].ID != "soapy-tezuka-TEST" {
		t.Fatal(devices, calls)
	}
	if got := soapyDevices("", func(string) (string, error) { return "Device identification", nil }); len(got) != 0 {
		t.Fatal(got)
	}
	t.Setenv("GPSDR_PLUTO_DRIVER", "")
	if got := soapyDevices("", probe); len(got) != 0 || calls != 2 {
		t.Fatal(got)
	}
}
