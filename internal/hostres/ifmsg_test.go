package hostres

import (
	"encoding/binary"
	"testing"
)

// ifmsg2 builds one RTM_IFINFO2 message at the SDK offsets (ifmsg.go).
func ifmsg2(flags uint32, ifType byte, in, out uint64) []byte {
	m := make([]byte, ifm2MinLen+40) // the real struct is longer than what is read
	binary.LittleEndian.PutUint16(m[0:], uint16(len(m)))
	m[3] = rtmIfinfo2
	binary.LittleEndian.PutUint32(m[8:], flags)
	m[ifm2DataOffset] = ifType
	binary.LittleEndian.PutUint64(m[ifm2DataOffset+64:], in)
	binary.LittleEndian.PutUint64(m[ifm2DataOffset+72:], out)
	return m
}

func TestSumIfList2CountsEthernetTypeOnly(t *testing.T) {
	addr := make([]byte, 20) // an RTM_NEWADDR between interfaces is skipped
	binary.LittleEndian.PutUint16(addr, 20)
	addr[3] = 0xc
	join := func(parts ...[]byte) (b []byte) {
		for _, p := range parts {
			b = append(b, p...)
		}
		return b
	}
	en0 := ifmsg2(0x8863, iftEther, 1000, 2000)
	en1 := ifmsg2(0x8863, iftEther, 5, 7)
	for _, tc := range []struct {
		name    string
		b       []byte
		in, out uint64
		ok      bool
	}{
		{"en0+en1, lo0, utun, bridge and an address message", join(en0, ifmsg2(0x8049, 0x18, 9e9, 9e9), addr, ifmsg2(0x8051, 0x1, 9e9, 9e9), ifmsg2(0x8863, 0xd1, 9e9, 9e9), en1), 1005, 2007, true},
		{"loopback flag wins over an ether type", ifmsg2(iffLoopback, iftEther, 9e9, 9e9), 0, 0, true},
		{"empty", nil, 0, 0, true},
		{"truncated message", en0[:len(en0)-1], 0, 0, false},
		{"IFINFO2 shorter than its data", func() []byte {
			m := make([]byte, 40)
			binary.LittleEndian.PutUint16(m, 40)
			m[3] = rtmIfinfo2
			return m
		}(), 0, 0, false},
		{"zero length never loops", make([]byte, 8), 0, 0, false},
	} {
		in, out, ok := sumIfList2(tc.b)
		if in != tc.in || out != tc.out || ok != tc.ok {
			t.Errorf("%s: got %d %d %v, want %d %d %v", tc.name, in, out, ok, tc.in, tc.out, tc.ok)
		}
	}
}
