package gateway

import (
	"errors"
	"strings"
)

// A small QR Code encoder (ISO/IEC 18004, byte mode, error correction level
// M, versions 1–40, mask chosen by the standard penalty rules), enough to
// show a pairing code in a terminal. The structure follows Project Nayuki's
// public-domain-style reference design (MIT): raw data modules are computed,
// blocks are split short/long, and the format bits use the fixed BCH code.

// eccPerBlockM and blocksM are the level-M rows of the standard tables,
// indexed by version (index 0 unused).
var eccPerBlockM = [41]int{-1, 10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26, 26, 26, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28}
var blocksM = [41]int{-1, 1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16, 17, 17, 18, 20, 21, 23, 25, 26, 28, 29, 31, 33, 35, 37, 38, 40, 43, 45, 47, 49}

// qrFormatM is level M's two format bits.
const qrFormatM = 0

// QR is a square module matrix; true is dark.
type QR struct {
	Size    int
	Version int
	Mask    int
	dark    [][]bool
	isFunc  [][]bool
}

// Dark reports whether the module at column x, row y is dark.
func (q *QR) Dark(x, y int) bool { return q.dark[y][x] }

func rawDataModules(ver int) int {
	r := (16*ver+128)*ver + 64
	if ver >= 2 {
		align := ver/7 + 2
		r -= (25*align-10)*align - 55
		if ver >= 7 {
			r -= 36
		}
	}
	return r
}

func dataCodewords(ver int) int {
	return rawDataModules(ver)/8 - eccPerBlockM[ver]*blocksM[ver]
}

// EncodeQR encodes text in byte mode at level M, choosing the smallest
// version and the mask with the lowest penalty. mask -1 picks automatically.
func EncodeQR(text string, mask int) (*QR, error) {
	data := []byte(text)
	ver := 0
	for v := 1; v <= 40; v++ {
		countBits := 8
		if v >= 10 {
			countBits = 16
		}
		if len(data) >= 1<<countBits {
			continue
		}
		if 4+countBits+8*len(data) <= dataCodewords(v)*8 {
			ver = v
			break
		}
	}
	if ver == 0 {
		return nil, errors.New("文本太长，无法编码为二维码")
	}
	countBits := 8
	if ver >= 10 {
		countBits = 16
	}
	var bits bitBuffer
	bits.append(0x4, 4) // byte mode
	bits.append(len(data), countBits)
	for _, b := range data {
		bits.append(int(b), 8)
	}
	capacity := dataCodewords(ver) * 8
	bits.append(0, min(4, capacity-len(bits)))
	bits.append(0, (8-len(bits)%8)%8)
	for pad := 0xEC; len(bits) < capacity; pad ^= 0xEC ^ 0x11 {
		bits.append(pad, 8)
	}
	codewords := make([]byte, len(bits)/8)
	for i, b := range bits {
		if b {
			codewords[i>>3] |= 1 << (7 - uint(i&7))
		}
	}
	q := newQR(ver)
	q.drawFunctionPatterns()
	q.drawCodewords(addECCAndInterleave(ver, codewords))
	if mask < 0 {
		best, bestPenalty := 0, -1
		for m := 0; m < 8; m++ {
			q.applyMask(m)
			q.drawFormatBits(m)
			if p := q.penalty(); bestPenalty < 0 || p < bestPenalty {
				best, bestPenalty = m, p
			}
			q.applyMask(m) // XOR undoes it
		}
		mask = best
	}
	if mask > 7 {
		return nil, errors.New("掩码必须是 0–7")
	}
	q.Mask = mask
	q.applyMask(mask)
	q.drawFormatBits(mask)
	return q, nil
}

type bitBuffer []bool

func (b *bitBuffer) append(val, n int) {
	for i := n - 1; i >= 0; i-- {
		*b = append(*b, (val>>uint(i))&1 != 0)
	}
}

func newQR(ver int) *QR {
	size := ver*4 + 17
	q := &QR{Size: size, Version: ver}
	q.dark = make([][]bool, size)
	q.isFunc = make([][]bool, size)
	for i := range q.dark {
		q.dark[i] = make([]bool, size)
		q.isFunc[i] = make([]bool, size)
	}
	return q
}

func (q *QR) set(x, y int, dark bool) {
	q.dark[y][x] = dark
	q.isFunc[y][x] = true
}

func (q *QR) drawFunctionPatterns() {
	for i := 0; i < q.Size; i++ {
		q.set(6, i, i%2 == 0)
		q.set(i, 6, i%2 == 0)
	}
	q.drawFinder(3, 3)
	q.drawFinder(q.Size-4, 3)
	q.drawFinder(3, q.Size-4)
	pos := alignmentPositions(q.Version)
	n := len(pos)
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if (i == 0 && j == 0) || (i == 0 && j == n-1) || (i == n-1 && j == 0) {
				continue
			}
			q.drawAlignment(pos[i], pos[j])
		}
	}
	q.drawFormatBits(0) // reserve; redrawn after masking
	q.drawVersion()
}

func (q *QR) drawFinder(x, y int) {
	for dy := -4; dy <= 4; dy++ {
		for dx := -4; dx <= 4; dx++ {
			dist := max(abs(dx), abs(dy))
			xx, yy := x+dx, y+dy
			if xx >= 0 && xx < q.Size && yy >= 0 && yy < q.Size {
				q.set(xx, yy, dist != 2 && dist != 4)
			}
		}
	}
}

func (q *QR) drawAlignment(x, y int) {
	for dy := -2; dy <= 2; dy++ {
		for dx := -2; dx <= 2; dx++ {
			q.set(x+dx, y+dy, max(abs(dx), abs(dy)) != 1)
		}
	}
}

func alignmentPositions(ver int) []int {
	if ver == 1 {
		return nil
	}
	n := ver/7 + 2
	step := (ver*8 + n*3 + 5) / (n*4 - 4) * 2
	out := make([]int, n)
	out[0] = 6
	for i, p := n-1, ver*4+10; i >= 1; i, p = i-1, p-step {
		out[i] = p
	}
	return out
}

func (q *QR) drawFormatBits(mask int) {
	data := qrFormatM<<3 | mask
	rem := data
	for i := 0; i < 10; i++ {
		rem = (rem << 1) ^ ((rem >> 9) * 0x537)
	}
	bits := (data<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return (bits>>uint(i))&1 != 0 }
	for i := 0; i <= 5; i++ {
		q.set(8, i, bit(i))
	}
	q.set(8, 7, bit(6))
	q.set(8, 8, bit(7))
	q.set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		q.set(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		q.set(q.Size-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		q.set(8, q.Size-15+i, bit(i))
	}
	q.set(8, q.Size-8, true) // the dark module
}

func (q *QR) drawVersion() {
	if q.Version < 7 {
		return
	}
	rem := q.Version
	for i := 0; i < 12; i++ {
		rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
	}
	bits := q.Version<<12 | rem
	for i := 0; i < 18; i++ {
		dark := (bits>>uint(i))&1 != 0
		a, b := q.Size-11+i%3, i/3
		q.set(a, b, dark)
		q.set(b, a, dark)
	}
}

func addECCAndInterleave(ver int, data []byte) []byte {
	numBlocks := blocksM[ver]
	eccLen := eccPerBlockM[ver]
	raw := rawDataModules(ver) / 8
	numShort := numBlocks - raw%numBlocks
	shortLen := raw / numBlocks
	gen := rsGenerator(eccLen)
	blocks := make([][]byte, 0, numBlocks)
	k := 0
	for i := 0; i < numBlocks; i++ {
		n := shortLen - eccLen
		if i >= numShort {
			n++
		}
		dat := data[k : k+n]
		k += n
		block := make([]byte, 0, shortLen+1)
		block = append(block, dat...)
		if i < numShort {
			block = append(block, 0) // placeholder, skipped when interleaving
		}
		block = append(block, rsRemainder(dat, gen)...)
		blocks = append(blocks, block)
	}
	out := make([]byte, 0, raw)
	for i := 0; i < len(blocks[0]); i++ {
		for j, b := range blocks {
			if i != shortLen-eccLen || j >= numShort {
				out = append(out, b[i])
			}
		}
	}
	return out
}

func gfMul(x, y byte) byte {
	z := 0
	for i := 7; i >= 0; i-- {
		z = (z << 1) ^ ((z >> 7) * 0x11D)
		z ^= int((y>>uint(i))&1) * int(x)
	}
	return byte(z)
}

func rsGenerator(degree int) []byte {
	res := make([]byte, degree)
	res[degree-1] = 1
	root := byte(1)
	for i := 0; i < degree; i++ {
		for j := range res {
			res[j] = gfMul(res[j], root)
			if j+1 < len(res) {
				res[j] ^= res[j+1]
			}
		}
		root = gfMul(root, 0x02)
	}
	return res
}

func rsRemainder(data, gen []byte) []byte {
	res := make([]byte, len(gen))
	for _, b := range data {
		factor := b ^ res[0]
		copy(res, res[1:])
		res[len(res)-1] = 0
		for i := range res {
			res[i] ^= gfMul(gen[i], factor)
		}
	}
	return res
}

func (q *QR) drawCodewords(data []byte) {
	i := 0
	for right := q.Size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < q.Size; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				upward := (right+1)&2 == 0
				y := vert
				if upward {
					y = q.Size - 1 - vert
				}
				if !q.isFunc[y][x] && i < len(data)*8 {
					q.dark[y][x] = (data[i>>3]>>(7-uint(i&7)))&1 != 0
					i++
				}
			}
		}
	}
}

func maskBit(mask, x, y int) bool {
	switch mask {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	default:
		return ((x+y)%2+x*y%3)%2 == 0
	}
}

func (q *QR) applyMask(mask int) {
	for y := 0; y < q.Size; y++ {
		for x := 0; x < q.Size; x++ {
			if !q.isFunc[y][x] && maskBit(mask, x, y) {
				q.dark[y][x] = !q.dark[y][x]
			}
		}
	}
}

// penalty scores the matrix by the four rules of ISO/IEC 18004 §7.8.3.
func (q *QR) penalty() int {
	n := q.Size
	p := 0
	line := func(get func(i int) bool) {
		run, color := 0, false
		for i := 0; i < n; i++ {
			c := get(i)
			if i > 0 && c == color {
				run++
				if run == 5 {
					p += 3
				} else if run > 5 {
					p++
				}
			} else {
				color, run = c, 1
			}
		}
		// Finder-like 1:1:3:1:1 with four light modules on either side.
		pattern := []bool{true, false, true, true, true, false, true}
		for i := 0; i+7 <= n; i++ {
			match := true
			for k := 0; k < 7 && match; k++ {
				match = get(i+k) == pattern[k]
			}
			if !match {
				continue
			}
			light := func(from, to int) bool {
				for k := from; k < to; k++ {
					if k >= 0 && k < n && get(k) {
						return false
					}
				}
				return true
			}
			if light(i-4, i) || light(i+7, i+11) {
				p += 40
			}
		}
	}
	for y := 0; y < n; y++ {
		line(func(i int) bool { return q.dark[y][i] })
	}
	for x := 0; x < n; x++ {
		line(func(i int) bool { return q.dark[i][x] })
	}
	darkCount := 0
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if q.dark[y][x] {
				darkCount++
			}
			if x+1 < n && y+1 < n {
				c := q.dark[y][x]
				if c == q.dark[y][x+1] && c == q.dark[y+1][x] && c == q.dark[y+1][x+1] {
					p += 3
				}
			}
		}
	}
	total := n * n
	k := (abs(darkCount*20-total*10)+total-1)/total - 1
	p += max(k, 0) * 10
	return p
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// Terminal renders the code with half-block characters, two rows per line,
// with a four-module quiet zone. Colors are explicit (black on white) so it
// scans in dark and light terminal themes alike.
func (q *QR) Terminal() string {
	const quiet = 4
	n := q.Size + 2*quiet
	dark := func(x, y int) bool {
		x, y = x-quiet, y-quiet
		return x >= 0 && y >= 0 && x < q.Size && y < q.Size && q.dark[y][x]
	}
	var b strings.Builder
	for y := 0; y < n; y += 2 {
		b.WriteString("\x1b[30;47m") // default: black foreground on white
		for x := 0; x < n; x++ {
			top, bottom := dark(x, y), y+1 < n && dark(x, y+1)
			switch {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String()
}
