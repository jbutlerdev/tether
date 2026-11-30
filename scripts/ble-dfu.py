#!/usr/bin/env python3
"""ble-dfu.py <package.zip> [mode] — Meshtastic RAK4631 OTA over BLE.

Modes:
  (default)  device is running the Meshtastic app: ask its in-app legacy
             DFU service to reboot into the bootloader, then flash.
  boot       device already sits in the bootloader (advertising AdaDFU —
             e.g. after a rejected/half-applied image): flash directly.
  guess      legacy fallback: the old un-flow-controlled SDS401-guess
             flow kept only because it is what "worked" once; prefer the
             spec flow.

Protocol (Adafruit-lineage BLE legacy DFU — what Meshtastic's nRF52840
bootloader actually speaks; verified against xiao_ble_dfu.py,
LegacyDfuImpl.java, adafruit-nrfutil's dfu_transport_ble.py):

  control point 0x1531 (write-with-response + notify), packet 0x1532
  (write-no-response). Opcodes: START_DFU=0x01 INIT_DFU=0x02
  RECEIVE_FW=0x03 VALIDATE=0x04 ACTIVATE_RESET=0x05 PRN=0x08
  RESPONSE=0x10 PKT_RECEIPT=0x11, image type APPLICATION=0x04.
  Flow: [0x01,0x04] + 12B sizes(0,0,app) (long erase wait) ->
  [0x02,0x00] + .dat + [0x02,0x01] -> [0x08,PRN,0] -> [0x03] + stream
  20B packets, verify receipt every PRN -> [0x04] -> [0x05].
  The receipt check is NOT cosmetic: without it (the original version of
  this script) dropped write-no-response packets silently produced a
  short object and a bootload that just re-advertises.

Device prerequisites (see docs/OTA-BLE.md): bonded with PIN 123456;
bluetooth.wait_to_turnoff_secs raised; match by name (RPAs rotate).
"""
import asyncio
import json
import struct
import sys
import time
import zipfile

from bleak import BleakClient, BleakScanner

APP_ADDR = "EB:72:39:A1:7F:37"
BASES = [
    lambda n: f"0000{n}-1212-efde-1523-785feabcd123",  # nRF5 SDK>=7 / Adafruit (Meshtastic)
    lambda n: f"0000{n}-1212-EFEF-451C-770000000000",  # old Nordic SDK 4.3-6.0
]
START_DFU, INIT_DFU, RECEIVE_FW, VALIDATE, ACTIVATE_RESET = 0x01, 0x02, 0x03, 0x04, 0x05
PRN_REQ, RESPONSE, PKT_RECEIPT = 0x08, 0x10, 0x11
IMG_APPLICATION = 0x04
STATUS = {1: "SUCCESS", 2: "INVALID_STATE", 3: "NOT_SUPPORTED",
          4: "DATA_SIZE_EXCEEDS_LIMIT", 5: "CRC_ERROR", 6: "OPERATION_FAILED"}
PKT = 20
PRN = 10


def load_package(path):
    with zipfile.ZipFile(path) as z:
        names = z.namelist()
        bin_b = z.read([n for n in names if n.endswith(".bin")][0])
        dat_b = z.read([n for n in names if n.endswith(".dat")][0])
    return bin_b, dat_b


async def find(prefixes=("Meshtastic", "AdaDFU", "DfuTarg")):
    # SAFETY (2026-11-29): the prefix fallback once matched the lab's
    # stock-Meshtastic ThinkNode oracle (Meshtastic_a42c) when the bridge
    # wasn't advertising — a DFU client must NEVER flash "whichever
    # Meshtastic node happens to be visible". Allowlist: our bridge's
    # known address, its advertised name suffix, or a DFU bootloader
    # (only the bridge is ever put in DFU mode).
    dev = await BleakScanner.find_device_by_address(APP_ADDR, timeout=8.0)
    if dev:
        return dev
    devs = await BleakScanner.discover(timeout=12.0)
    cands = [d for d in devs if (d.name or "").startswith(prefixes)]
    print("scan names:", [d.name for d in cands], flush=True)
    for d in cands:
        n = d.name or ""
        if "7f37" in n.lower() or n.startswith(("AdaDFU", "DfuTarg")):
            return d
    if cands:
        print("REFUSING non-bridge candidates (pass the bridge by name "
              "suffix _7f37 or wake it; set APP_ADDR if the board moved)",
              flush=True)
    return None


def resolve(c):
    for mk in BASES:
        if c.services.get_service(mk("1530")) is not None:
            print(f"resolved DFU base: {mk('1530')}", flush=True)
            return mk("1531"), mk("1532")
    return None, None


async def dfu(c, CP, PKCHR, firmware, init):
    q: asyncio.Queue = asyncio.Queue()
    await c.start_notify(CP, lambda _s, d: q.put_nowait(bytes(d)))

    async def expect(op, timeout):
        while True:
            d = await asyncio.wait_for(q.get(), timeout)
            if d[0] == RESPONSE and d[1] == op:
                if d[2] != 1:
                    raise RuntimeError(f"op 0x{op:02x} failed: "
                                       f"{STATUS.get(d[2], d[2])}")
                return
            # stray receipts from a previous phase are harmless here

    async def cp(data):
        await c.write_gatt_char(CP, bytes(data), response=True)

    async def pkt(data):
        await c.write_gatt_char(PKCHR, bytes(data), response=False)

    print("start DFU (bootloader erases the app region — long wait)", flush=True)
    await cp([START_DFU, IMG_APPLICATION])
    await pkt(struct.pack("<III", 0, 0, len(firmware)))
    await expect(START_DFU, 120)

    print("init packet", flush=True)
    await cp([INIT_DFU, 0x00])
    for i in range(0, len(init), PKT):
        await pkt(init[i:i + PKT])
    await cp([INIT_DFU, 0x01])
    await expect(INIT_DFU, 30)

    await cp([PRN_REQ, PRN & 0xFF, PRN >> 8])
    await cp([RECEIVE_FW])
    t0, sent, n, last_pct = time.monotonic(), 0, 0, -1
    while sent < len(firmware):
        chunk = firmware[sent:sent + PKT]
        await pkt(chunk)
        sent += len(chunk)
        n += 1
        if n % PRN == 0 and sent < len(firmware):
            while True:
                d = await asyncio.wait_for(q.get(), 30)
                if d[0] == PKT_RECEIPT:
                    got = struct.unpack_from("<I", d, 1)[0]
                    if got != sent:
                        raise RuntimeError(
                            f"receipt says {got} B, sent {sent} B — dropped packets")
                    break
                if d[0] == RESPONSE:
                    raise RuntimeError(f"unexpected response mid-transfer: {d.hex()}")
        pct = sent * 100 // len(firmware)
        if pct != last_pct and pct % 10 == 0:
            rate = sent / max(time.monotonic() - t0, 1e-3) / 1024
            print(f"  {pct:3d}%  {sent}/{len(firmware)} B  {rate:.1f} KB/s", flush=True)
            last_pct = pct
    await expect(RECEIVE_FW, 60)
    print(f"transfer complete in {time.monotonic() - t0:.0f} s", flush=True)

    await cp([VALIDATE])
    await expect(VALIDATE, 60)
    print("validated; activating (board resets into the new image)", flush=True)
    try:
        await cp([ACTIVATE_RESET])
    except Exception as e:  # link drops as the board resets — expected
        print(f"  (link dropped on reset: {type(e).__name__}, expected)", flush=True)


async def dfu_guess(c, CP, PKCHR, firmware, init):
    """Old empirical flow (un-flow-controlled SDS401 guesses). Fallback only."""
    resp = asyncio.Queue()
    await c.start_notify(CP, lambda _s, d: resp.put_nowait(bytes(d)))

    async def cmd(payload):
        try:
            await c.write_gatt_char(CP, bytes(payload), response=True)
        except Exception as e:
            print("  write err", e, flush=True)
        try:
            d = await asyncio.wait_for(resp.get(), 3)
            print("  resp", d.hex(), flush=True)
        except asyncio.TimeoutError:
            pass

    await cmd([0x02, 0x02, 0, 0, 0, 0])
    await cmd([0x02, 0x01, 0x01] + list(struct.pack("<I", len(init))))
    for i in range(0, len(init), PKT):
        await c.write_gatt_char(PKCHR, init[i:i + PKT], response=False)
    await cmd([0x02, 0x03, 0x01])
    await cmd([0x02, 0x01, 0x02] + list(struct.pack("<I", len(firmware))))
    for i in range(0, len(firmware), 20):
        await c.write_gatt_char(PKCHR, firmware[i:i + 20], response=False)
        if (i // 20) % 128 == 0:
            print(f"  {i}/{len(firmware)}", flush=True)
    await asyncio.sleep(0.5)
    await cmd([0x02, 0x03, 0x01])
    print("EXECUTED (guess flow) — device rebooting", flush=True)


async def main():
    if len(sys.argv) < 2:
        print(__doc__)
        return 2
    firmware, init = load_package(sys.argv[1])
    mode = sys.argv[2] if len(sys.argv) > 2 else ""
    print(f"pkg: bin={len(firmware)}B dat={len(init)}B mode={mode or 'enter'}", flush=True)

    dev = await find()
    if not dev:
        print("device not advertising", flush=True)
        return 2

    if mode == "enter":
        # Meshtastic app running: its in-app DFU service reboots the node
        # into the bootloader on a control-point enter write (empirically
        # [0x01,0x01]).
        print("connecting app for DFU-mode enter...", flush=True)
        async with BleakClient(dev, timeout=20) as c:
            CP, PKCHR = resolve(c) or (None, None)
            if CP is None:
                print("no legacy DFU service on the app?", flush=True)
                return 3
            try:
                await c.write_gatt_char(CP, bytes([0x01, 0x01]), response=True)
                print("enter sent; device rebooting into bootloader", flush=True)
            except Exception as e:
                print("enter write failed:", e, flush=True)
        await asyncio.sleep(6)
        for _ in range(5):
            dev = await find()
            if dev:
                break
            await asyncio.sleep(3)
        if not dev:
            print("bootloader never appeared", flush=True)
            return 8
        await asyncio.sleep(2)

    print(f"flashing {dev} ({dev.name!r})", flush=True)
    async with BleakClient(dev, timeout=30) as c:
        CP, PKCHR = resolve(c)
        if CP is None:
            print("connected but no legacy DFU service", flush=True)
            return 3
        flow = dfu_guess if mode == "guess" else dfu
        try:
            await flow(c, CP, PKCHR, firmware, init)
        except RuntimeError as e:
            print(f"FAILED: {e}", flush=True)
            print("board stays in DFU mode — rerun with 'boot' to retry; "
                  "'guess' flow available as fallback.", flush=True)
            return 4
    print("done", flush=True)
    return 0


sys.exit(asyncio.run(main()))
