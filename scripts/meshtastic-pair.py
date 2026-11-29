#!/usr/bin/env python3
"""meshtastic-pair.py [MAC] [pin-file] — pair a Meshtastic BLE node with a
human-supplied passkey, at human pace.

BLE passkey entry with a displayed PIN has a multi-minute human loop in it
(read the node's OLED, type it), which no single 15-second bluetoothctl
pipe can survive — and regenerating the node PIN after each failed attempt
makes late input worthless. So: hold the pairing attempt open for a long
window (default 5 min) and feed the passkey from a FILE the instant it
appears. The operator tells the agent the number; the agent writes the
number into pin-file; the live attempt submits it within ~1 s.

Usage:
  # 1) start the waiter (background):
  meshtastic-pair.py 44:1B:F6:8F:A4:2D /tmp/pin.txt
  # 2) operator reads the node's Passkey screen, tells the agent the number
  # 3) agent: echo 123456 > /tmp/pin.txt   <-- submitted immediately

Prereq: node must not hold a stale bond from another central (long-press
-> "Clear node list and bonds" -> Accept), or every PIN fails.
"""
import os
import subprocess
import sys
import threading
import time

addr = sys.argv[1] if len(sys.argv) > 1 else "44:1B:F6:8F:A4:2D"
pin_file = sys.argv[2] if len(sys.argv) > 2 else "/tmp/mesh-pin.txt"
window_s = int(sys.argv[3]) if len(sys.argv) > 3 else 300

# fresh PIN => start clean on our side too
subprocess.run(["bluetoothctl", "remove", addr], capture_output=True, timeout=10)

try:
    os.remove(pin_file)
except FileNotFoundError:
    pass

proc = subprocess.Popen(
    ["bluetoothctl"],
    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
    text=True, bufsize=1)

log = open("/tmp/meshtastic-pair.log", "w")

def pump():
    for line in proc.stdout:
        log.write(line)
        log.flush()
        print(line.rstrip(), flush=True)

threading.Thread(target=pump, daemon=True).start()

def send(s):
    proc.stdin.write(s + "\n")
    proc.stdin.flush()

send("agent on")
send("default-agent")
send("scan on")
time.sleep(5)
send(f"pair {addr}")
print(f"[waiter] pairing started for {addr}; waiting up to {window_s}s "
      f"for {pin_file} to appear with the 6-digit passkey", flush=True)

deadline = time.time() + window_s
submitted = False
while time.time() < deadline:
    if os.path.exists(pin_file):
        pin = open(pin_file).read().strip()
        if pin.isdigit():
            print(f"[waiter] submitting passkey {pin}", flush=True)
            send(pin)
            submitted = True
            break
        os.remove(pin_file)
    time.sleep(0.5)

time.sleep(8)  # let the result print
send("exit")
print("[waiter] done; check /tmp/meshtastic-pair.log", flush=True)
sys.exit(0 if submitted else 1)
