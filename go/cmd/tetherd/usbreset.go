// usbreset.go — last-resort recovery for a wedged USB CDC bridge.
//
// The stock-Meshtastic nRF52 TinyUSB stack can stop servicing the
// OUT endpoint entirely (writes vanish host-side OR EIO, IN silence,
// no client-side reopen helps — only resetting the device unwedges
// it). tetherd escalates: session reopen first (client watchdog);
// if a stall signature recurs, it issues USBDEVFS_RESET on the
// device node, which forces re-enumeration and a clean slate.
//
// Requires rw access to /dev/bus/usb/<bus>/<dev>; the lab installs
// /etc/udev/rules.d/99-tether-reset.rules (MODE 0666 for the bridge
// vendor) as part of bring-up.

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const usbDevfsReset = 0x5514

type usbResetter struct {
	vendor string
	mu     sync.Mutex
	last   time.Time
	// cooldown between resets (device flapping while wedged must not
	// become a reset storm).
	cooldown time.Duration
	logf     func(string, ...any)
}

// reset issues USBDEVFS_RESET on the first USB device whose idVendor
// matches. Rate limited; returns an error when nothing matched or the
// ioctl failed.
func (r *usbResetter) reset() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.last) < r.cooldown {
		return nil // within cooldown: pretend success, no-op
	}
	devs, _ := filepath.Glob("/sys/bus/usb/devices/[0-9]*-[0-9]*")
	for _, d := range devs {
		b, err := os.ReadFile(filepath.Join(d, "idVendor"))
		if err != nil || strings.TrimSpace(string(b)) != r.vendor {
			continue
		}
		busB, err := os.ReadFile(filepath.Join(d, "busnum"))
		if err != nil {
			continue
		}
		devB, err := os.ReadFile(filepath.Join(d, "devnum"))
		if err != nil {
			continue
		}
		bus, _ := strconv.Atoi(strings.TrimSpace(string(busB)))
		dev, _ := strconv.Atoi(strings.TrimSpace(string(devB)))
		path := fmt.Sprintf("/dev/bus/usb/%03d/%03d", bus, dev)
		fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK, 0)
		if err != nil {
			if r.logf != nil {
				r.logf("usb reset: open %s: %v (udev rule missing?)", path, err)
			}
			continue
		}
		err = unix.IoctlSetInt(fd, usbDevfsReset, 0)
		unix.Close(fd)
		if r.logf != nil {
			if err != nil {
				r.logf("usb reset: ioctl %s: %v", path, err)
			} else {
				r.logf("usb reset: issued USBDEVFS_RESET on %s", path)
			}
		}
		if err == nil {
			r.last = time.Now()
		}
		return err
	}
	return fmt.Errorf("usb reset: no device with vendor %s", r.vendor)
}
