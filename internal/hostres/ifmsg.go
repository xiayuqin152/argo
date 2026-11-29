package hostres

import "encoding/binary"

// Darwin's sysctl NET_RT_IFLIST2 answer is a run of routing messages; the
// RTM_IFINFO2 ones are struct if_msghdr2 with a struct if_data64 at offset
// 32. Offsets below are the macOS SDK's (checked with offsetof static
// asserts against MacOSX15.2.sdk for arm64 and x86_64):
//
//	ifm_msglen 0 (u16), ifm_type 3 (u8), ifm_flags 8 (i32), ifm_data 32,
//	ifi_type 32+0 (u8), ifi_ibytes 32+64 (u64), ifi_obytes 32+72 (u64).
//
// The parser lives in a file without a build tag so it is tested on Linux.
const (
	rtmIfinfo2     = 0x12
	iffLoopback    = 0x8
	iftEther       = 0x6 // IFT_ETHER: Ethernet and Wi-Fi (en*)
	ifm2DataOffset = 32
	ifm2MinLen     = ifm2DataOffset + 80
)

// sumIfList2 adds the byte counters of every non-loopback Ethernet-type
// interface (Wi-Fi included). utun VPN tunnels, bridges and other virtual
// types carry the same bytes a second time and are left out. ok is false
// when a message is truncated.
func sumIfList2(b []byte) (in, out uint64, ok bool) {
	le := binary.LittleEndian // every supported Mac is little-endian
	for len(b) >= 4 {
		n := int(le.Uint16(b[0:2]))
		if n < 4 || n > len(b) {
			return 0, 0, false
		}
		msg := b[:n]
		b = b[n:]
		if msg[3] != rtmIfinfo2 {
			continue
		}
		if n < ifm2MinLen {
			return 0, 0, false
		}
		flags := le.Uint32(msg[8:12])
		if flags&iffLoopback != 0 || msg[ifm2DataOffset] != iftEther {
			continue
		}
		in += le.Uint64(msg[ifm2DataOffset+64:])
		out += le.Uint64(msg[ifm2DataOffset+72:])
	}
	return in, out, len(b) == 0
}
