// SPDX-License-Identifier: MIT

package main

import (
	"net"
	"net/netip"
	"testing"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

func TestDarwinPolicyCleanupUsesExactTunnelRoutes(t *testing.T) {
	tunnel := net.Interface{Name: "utun9", Index: 19}
	other := net.Interface{Name: "en0", Index: 4}
	var data []byte
	for _, test := range []struct {
		prefix string
		iface  net.Interface
		scope  int
	}{
		{"0.0.0.0/1", tunnel, 0},
		{"192.0.2.17/32", tunnel, 0},
		{"203.0.113.0/24", other, 0},
		{"198.51.100.0/24", tunnel, unix.RTF_IFSCOPE},
	} {
		message := darwinPolicyRouteMessage(test.iface, netip.MustParsePrefix(test.prefix), unix.RTM_GET, 1, false)
		message.Index = test.iface.Index
		message.Flags |= test.scope
		raw, err := message.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, raw...)
	}
	messages, err := route.ParseRIB(route.RIBTypeRoute, data)
	if err != nil {
		t.Fatal(err)
	}
	installed := darwinPolicyRoutesInRIB(messages, tunnel.Index)
	if len(installed) != 2 {
		t.Fatalf("unexpected cleanup candidates: %v", installed)
	}
	for _, prefix := range []string{"0.0.0.0/1", "192.0.2.17/32"} {
		if host, ok := installed[netip.MustParsePrefix(prefix)]; !ok || host {
			t.Errorf("missing exact netmask for %s: %v", prefix, installed)
		}
	}
}
