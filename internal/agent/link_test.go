/*
Copyright 2026 Maarlab Rethinking.
Licensed under the Apache License, Version 2.0 (the "License").
*/

package agent

import (
	"net"
	"os"
	"runtime"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
)

// These tests run the agent's netlink code for real, in a network namespace of their
// own, so they need CAP_NET_ADMIN there: they skip unless the test binary runs as root.
// `make test-netlink` runs them in an unprivileged user namespace; CI runs them with sudo.

// inTestNetns moves the test onto a locked OS thread in a new, empty network namespace,
// and back when the test ends.
func inTestNetns(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root in a user namespace (make test-netlink) or sudo")
	}
	runtime.LockOSThread()
	orig, err := netns.Get()
	if err != nil {
		runtime.UnlockOSThread()
		t.Fatalf("current netns: %v", err)
	}
	ns, err := netns.New()
	if err != nil {
		_ = orig.Close()
		runtime.UnlockOSThread()
		t.Fatalf("new netns: %v", err)
	}
	t.Cleanup(func() {
		_ = netns.Set(orig)
		_ = ns.Close()
		_ = orig.Close()
		runtime.UnlockOSThread()
	})
}

// linkState returns whether the link is up and its global addresses.
func linkState(t *testing.T, name string) (bool, []string) {
	t.Helper()
	link, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf("link %s: %v", name, err)
	}
	addrs, err := netlink.AddrList(link, netlink.FAMILY_ALL)
	if err != nil {
		t.Fatalf("addresses of %s: %v", name, err)
	}
	var global []string
	for _, a := range addrs {
		if a.IP.IsGlobalUnicast() {
			global = append(global, a.IP.String())
		}
	}
	return link.Attrs().Flags&net.FlagUp != 0, global
}

func TestReleaseInterfaceKeepsTheLink(t *testing.T) {
	inTestNetns(t)
	a := &config{iface: "egr0", ipAddr: "203.0.113.10", ipMask: "32"}
	b := &config{iface: "egr0", ipAddr: "203.0.113.11", ipMask: "32"}
	for _, c := range []*config{a, b} {
		if err := c.ensureInterface(); err != nil {
			t.Fatalf("ensure %s: %v", c.ipAddr, err)
		}
	}

	// Two gateways share the link: releasing one leaves the other's address, up.
	if err := a.releaseInterface(); err != nil {
		t.Fatalf("release %s: %v", a.ipAddr, err)
	}
	if up, addrs := linkState(t, "egr0"); !up || len(addrs) != 1 || addrs[0] != b.ipAddr {
		t.Fatalf("after releasing %s: up=%v addrs=%v, want up with only %s", a.ipAddr, up, addrs, b.ipAddr)
	}

	// The last one out sets it down but keeps it, and with it the sysctl path Cilium
	// keeps rewriting.
	if err := b.releaseInterface(); err != nil {
		t.Fatalf("release %s: %v", b.ipAddr, err)
	}
	if up, addrs := linkState(t, "egr0"); up || len(addrs) != 0 {
		t.Fatalf("after releasing both: up=%v addrs=%v, want down with no address", up, addrs)
	}
	if _, err := os.Stat("/proc/sys/net/ipv4/conf/egr0/rp_filter"); err != nil {
		t.Fatalf("rp_filter of the kept link: %v", err)
	}

	// Releasing again, as a second shutdown would, is a no-op.
	if err := b.releaseInterface(); err != nil {
		t.Fatalf("release %s again: %v", b.ipAddr, err)
	}

	// An agent landing back on the node reuses the link.
	if err := a.ensureInterface(); err != nil {
		t.Fatalf("ensure %s on the kept link: %v", a.ipAddr, err)
	}
	if up, addrs := linkState(t, "egr0"); !up || len(addrs) != 1 || addrs[0] != a.ipAddr {
		t.Fatalf("after landing back: up=%v addrs=%v, want up with %s", up, addrs, a.ipAddr)
	}
}

func TestReleaseInterfaceWithoutLink(t *testing.T) {
	inTestNetns(t)
	c := &config{iface: "egr0", ipAddr: "203.0.113.10", ipMask: "32"}
	if err := c.releaseInterface(); err != nil {
		t.Fatalf("release with no link: %v", err)
	}
}
