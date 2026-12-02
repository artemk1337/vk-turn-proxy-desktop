// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"syscall"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

func (darwinCmds) runPolicyRoutes(ctx context.Context, batch policyRouteBatch, add bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	index := slices.IndexFunc(interfaces, func(iface net.Interface) bool { return iface.Name == batch.Tunnel })
	if index < 0 {
		if add {
			return fmt.Errorf("routing interface %q is missing", batch.Tunnel)
		}
		return nil // macOS removes routes when the tunnel disappears
	}
	iface := interfaces[index]
	kind := unix.RTM_ADD
	var installed map[netip.Prefix]bool
	if !add {
		kind = unix.RTM_DELETE
		installed, err = darwinInstalledPolicyRoutes(iface.Index)
		if err != nil {
			return err
		}
		if len(installed) == 0 {
			return nil
		}
	}

	syscall.ForkLock.RLock()
	fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW, unix.AF_INET)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	// Darwin returns the routing operation's errno from write(2), as used
	// by route(8). Mutation messages do not need a loopback reply.
	if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_USELOOPBACK, 0); err != nil {
		return err
	}
	var first error
	for i, raw := range batch.Prefixes {
		if err := ctx.Err(); err != nil {
			return err
		}
		prefix, _ := netip.ParsePrefix(raw) // validated before platform dispatch
		prefix = prefix.Masked()
		host, present := installed[prefix]
		if !add && !present {
			continue
		}
		message := darwinPolicyRouteMessage(iface, prefix, kind, i+1, host)
		data, err := message.Marshal()
		if err == nil {
			var n int
			n, err = unix.Write(fd, data)
			if err == nil && n != len(data) {
				err = io.ErrShortWrite
			}
		}
		if err == nil || !add && errors.Is(err, unix.ESRCH) {
			continue
		}
		err = fmt.Errorf("route %s via %s: %w", prefix, iface.Name, err)
		if add {
			return err
		}
		if first == nil {
			first = err
		}
	}
	return first
}

func darwinPolicyRouteMessage(iface net.Interface, prefix netip.Prefix, kind, seq int, host bool) route.RouteMessage {
	addrs := []route.Addr{
		unix.RTAX_DST:     &route.Inet4Addr{IP: prefix.Addr().As4()},
		unix.RTAX_GATEWAY: &route.LinkAddr{Index: iface.Index, Name: iface.Name},
		unix.RTAX_NETMASK: &route.Inet4Addr{IP: [4]byte(net.CIDRMask(prefix.Bits(), 32))},
	}
	flags := unix.RTF_UP | unix.RTF_STATIC
	if host {
		flags |= unix.RTF_HOST
		addrs[unix.RTAX_NETMASK] = nil
	}
	return route.RouteMessage{Type: kind, Flags: flags, Seq: seq, Addrs: addrs}
}

func darwinInstalledPolicyRoutes(index int) (map[netip.Prefix]bool, error) {
	data, err := route.FetchRIB(unix.AF_INET, route.RIBTypeRoute, 0)
	if err != nil {
		return nil, err
	}
	messages, err := route.ParseRIB(route.RIBTypeRoute, data)
	if err != nil {
		return nil, err
	}
	return darwinPolicyRoutesInRIB(messages, index), nil
}

// The kernel deletes by destination and mask even when given a gateway.
// Only replay undo for exact static routes still attached to this tunnel.
func darwinPolicyRoutesInRIB(messages []route.Message, index int) map[netip.Prefix]bool {
	installed := make(map[netip.Prefix]bool)
	for _, message := range messages {
		msg, ok := message.(*route.RouteMessage)
		if !ok || msg.Index != index || msg.Flags&unix.RTF_STATIC == 0 ||
			msg.Flags&(unix.RTF_GATEWAY|unix.RTF_IFSCOPE) != 0 || len(msg.Addrs) <= unix.RTAX_NETMASK {
			continue
		}
		dst, ok := msg.Addrs[unix.RTAX_DST].(*route.Inet4Addr)
		if !ok {
			continue
		}
		link, ok := msg.Addrs[unix.RTAX_GATEWAY].(*route.LinkAddr)
		if !ok || link.Index != index {
			continue
		}
		host := msg.Flags&unix.RTF_HOST != 0
		bits := 32
		if !host {
			mask, ok := msg.Addrs[unix.RTAX_NETMASK].(*route.Inet4Addr)
			if !ok {
				continue
			}
			bits, _ = net.IPMask(mask.IP[:]).Size()
			if bits == 0 {
				continue
			}
		}
		prefix := netip.PrefixFrom(netip.AddrFrom4(dst.IP), bits).Masked()
		installed[prefix] = host
	}
	return installed
}
