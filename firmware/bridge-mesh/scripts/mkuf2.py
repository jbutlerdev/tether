# Emit UF2 in the layout the WisBlock RAK4631 bootloader (UF2 0.4.3,
# Adafruit-based) expects, byte-for-byte matching the known-good
# Meshtastic firmware-rak4631 uf2:
#   words: magic0, magic1, flags=0x2000, addr, 0x100, blockNo, numBlocks, familyID
#   then 256 bytes payload, zero pad to 508, MAGIC_END.
#
# familyID defaults to 0xADA52840 ("nRF52840 with softdevice") — verified
# against both the official firmware-rak4631-2.7.26.54e0d8d.uf2 block-0
# header and meshtastic's own emitter (extra_scripts/nrf52_extra.py calls
# bin/uf2conv.py -c -f 0xADA52840). The boot-proven images carry this ID;
# the flags field has FLAG_FAMILY_ID_PRESENT (0x2000) set, so a zero
# familyID is a header lie the bootloader can refuse. Pass a 4th arg to
# override (e.g. 0 to reproduce the original /tmp/mkuf2.py output).
import sys, struct
src, base, out = sys.argv[1], int(sys.argv[2], 16), sys.argv[3]
family = int(sys.argv[4], 16) if len(sys.argv) > 4 else 0xADA52840
MAGIC0, MAGIC1, MAGICEND = 0x0A324655, 0x9E5D5157, 0x0AB16F30
data = open(src, 'rb').read()
numblocks = (len(data) + 255) // 256
with open(out, 'wb') as f:
    for n in range(numblocks):
        chunk = data[n*256:(n+1)*256].ljust(256, b'\x00')
        hd = struct.pack('<8I', MAGIC0, MAGIC1, 0x2000, base + n*256, 256,
                         n, numblocks, family)
        block = hd + chunk + b'\x00' * (508 - 32 - 256) + struct.pack('<I', MAGICEND)
        assert len(block) == 512
        f.write(block)
print(f"{numblocks} blocks -> {out} (familyID=0x{family:08X})")
