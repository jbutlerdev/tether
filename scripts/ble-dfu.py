#!/usr/bin/env python3
"""Nordic LEGACY DFU (SDS401) over BLE — Meshtastic OTA path.

Phase 1: connect to the running Meshtastic app, write 0x01 to the
buttonless characteristic (00001533-...) => jumps to the bootloader.
Phase 2: reconnect to the bootloader (advertises "DfuTarg" / same
address on the Adafruit-style bootloader), then per SDS401:
  SetPRN=0; Create COMMAND object + stream init .dat + Execute;
  Create DATA object + stream .bin + Execute; device reboots running
  the new image.
"""
import asyncio, struct, sys, zipfile
from bleak import BleakClient, BleakScanner

APP_ADDR = "EB:72:39:A1:7F:37"
BOOT_ADDR = "EB:72:39:A1:7F:38"   # common +1 convention; name fallback used
# Two legacy-DFU base UUIDs exist in the wild (same protocol):
#   00001530-1212-efde-1523-785feabcd123  nRF5 SDK>=7 / Adafruit bootloader (Meshtastic uses this)
#   00001530-1212-EFEF-451C-770000000000  old Nordic SDK 4.3-6.0
# Resolve by enumeration at connect time; keep both as candidates.
BASES = [
    lambda n: f"0000{n}-1212-efde-1523-785feabcd123",
    lambda n: f"0000{n}-1212-EFEF-451C-770000000000",
]
CTRL = BASES[0]("1531")
DATA = BASES[0]("1532")
BUTTONLESS = None  # in-app DFU: no buttonless hop needed
ZIP = sys.argv[1] if len(sys.argv) > 1 else \
    "/tmp/meshfw/.pio/build/tether_bridge/firmware-tether_bridge-2.7.26.54e0d8d.zip"

zf = zipfile.ZipFile(ZIP)
names = zf.namelist()
bin_bytes = zf.read([n for n in names if n.endswith(".bin")][0])
dat_bytes = zf.read([n for n in names if n.endswith(".dat")][0])
print(f"pkg: bin={len(bin_bytes)}B dat={len(dat_bytes)}B", flush=True)

resp_evt = asyncio.Event()
resp_val = bytearray()

def on_notify(_, data):
    global resp_val
    print("  notif:", bytes(data).hex(), flush=True)
    resp_val = bytearray(data)
    resp_evt.set()

async def ctrl_write(c, payload, expect=True):
    # payload is the FULL control frame per SDS401:
    #   enter bootloader:  [0x01, mode]        (0x02 = reboot into bootloader)
    #   command:           [0x02, sub, ...]    sub: 0x01 create, 0x02 setPRN,
    #                                          0x03 execute, 0x04 select
    if not expect:
        await c.write_gatt_char(CTRL, payload, response=True)
        return b""
    resp_evt.clear()
    await c.write_gatt_char(CTRL, payload, response=True)
    try:
        await asyncio.wait_for(resp_evt.wait(), timeout=12.0)
    except asyncio.TimeoutError:
        print("  (no notif for", payload[:5].hex(), ")", flush=True)
        return b""
    return bytes(resp_val)

def ok_resp(resp):
    if not resp:
        return True
    # Adafruit/nRF5-SDK ble_dfu emits [0x10, op, status]; old Nordic uses
    # 0x60 (command resp) / 0x61 (init resp). status 0x01 == success.
    if resp[0] in (0x10, 0x60, 0x61):
        st = resp[2] if resp[0] == 0x60 and len(resp) > 2 else (
            resp[1] if len(resp) > 1 else 0)
        print(f"  resp[{resp[0]:#04x}] status={st:#04x}", flush=True)
        return st == 0x01
    print("  ?? resp", resp.hex(), flush=True)
    return True

async def stream(c, blob, chunk):
    for i in range(0, len(blob), chunk):
        await c.write_gatt_char(DATA, blob[i:i + chunk], response=False)
        if (i // chunk) % 128 == 0:
            print(f"  {i}/{len(blob)}", flush=True)
    await asyncio.sleep(0.5)  # let no-response queue drain

async def dfu_on_bootloader(dev):
    async with BleakClient(dev) as c:
        mtu = c.mtu_size
        chunk = max(20, mtu - 3)
        print(f"bootloader connected mtu={mtu}", flush=True)
        global CTRL, DATA
        for mk in BASES:
            if c.services.get_service(mk("1530")) is not None:
                CTRL, DATA = mk("1531"), mk("1532")
                print(f"resolved DFU base: {mk('1530')}", flush=True)
                break
        await c.start_notify(CTRL, on_notify)
        await ctrl_write(c, bytes([0x02, 0x02]) + struct.pack("<I", 0))  # SetPRN=0

        # init packet as COMMAND object
        print("== init as command object ==", flush=True)
        r = await ctrl_write(c, bytes([0x02, 0x01, 0x01]) + struct.pack("<I", len(dat_bytes)))
        if not ok_resp(r): return 3
        # init .dat is written RAW to the DATA char inside a COMMAND object
        await stream(c, dat_bytes, chunk)
        r = await ctrl_write(c, bytes([0x02, 0x03, 0x01]))
        if not ok_resp(r): return 4

        # firmware as DATA object
        print("== bin as data object ==", flush=True)
        r = await ctrl_write(c, bytes([0x02, 0x01, 0x02]) + struct.pack("<I", len(bin_bytes)))
        if not ok_resp(r): return 5
        await stream(c, bin_bytes, chunk)
        r = await ctrl_write(c, bytes([0x02, 0x03, 0x01]))
        if not ok_resp(r): return 6
        print("EXECUTED — device rebooting into new image", flush=True)
        return 0

async def find(prefixes=("Meshtastic", "DfuTarg")):
    dev = await BleakScanner.find_device_by_address(APP_ADDR, timeout=8.0)
    if dev:
        return dev
    devs = await BleakScanner.discover(timeout=10.0)
    cands = [d for d in devs if (d.name or "").startswith(prefixes)]
    print("scan names:", [d.name for d in cands], flush=True)
    return cands[0] if cands else None

async def main():
    dev = await find()
    if not dev:
        print("device not advertising", flush=True); return 2
    if len(sys.argv) > 2 and sys.argv[2] == "boot":
        # device is already sitting in the bootloader (e.g. it rejected a
        # bad image and is waiting for a new one) — DFU it directly.
        print(f"direct bootloader DFU: {dev}", flush=True)
        return await dfu_on_bootloader(dev)
    print("connecting app for DFU-mode enter...", flush=True)
    async with BleakClient(dev, timeout=20) as c:
        # may already be the bootloader (then the service/char differs —
        # detect by 1533 absence below)
        for uuid in (
            "00001534-1212-efde-1523-785feabcd123",   # nrf stub: buttonless
            "00001533-1212-efde-1523-785feabcd123",   # classic buttonless
            "00001531-1212-efde-1523-785feabcd123",   # last resort: ctrl enter
        ):
            payload = bytes([0x01]) if "153" in uuid[-8:-1] and uuid != "00001531-1212-efde-1523-785feabcd123" else bytes([0x01, 0x01])
            try:
                await c.write_gatt_char(uuid, payload, response=True)
                print(f"enter-mode written to {uuid[:9]} ({payload.hex()}); device rebooting into bootloader", flush=True)
                break
            except Exception as e:
                print(f"enter via {uuid[:9]} failed: {e}", flush=True)
    await asyncio.sleep(6)
    for _ in range(5):
        boot = await find()
        if boot:
            break
        await asyncio.sleep(3)
    if not boot:
        print("bootloader never appeared", flush=True); return 8
    print("post-enter device:", boot, flush=True)
    await asyncio.sleep(2)
    return await dfu_on_bootloader(boot)

sys.exit(asyncio.run(main()))
