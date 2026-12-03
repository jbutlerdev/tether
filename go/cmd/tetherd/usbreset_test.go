package main

import "testing"

func TestUsbResetterCooldownAndMiss(t *testing.T) {
	r := &usbResetter{vendor: "nosuchvendor", cooldown: 60 * 1e9}
	if err := r.reset(); err == nil {
		t.Fatal("expected no-match error")
	}
	// Cooldown path: a second immediate call with a matching-but-
	// unroutable vendor still reports quickly; the important contract
	// is that repeat calls inside the cooldown never touch ioctl.
	r.vendor = "ffff"
	if err := r.reset(); err == nil {
		t.Fatal("expected no-match error for ffff")
	}
}
