package intercom

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"
)

var (
	sha256Initial = [8]uint32{
		0x6A09E667, 0xBB67AE85, 0x3C6EF372, 0xA54FF53A,
		0x510E527F, 0x9B05688C, 0x1F83D9AB, 0x5BE0CD19,
	}
	sha256State = [8]uint32{
		0xFD9FBEA2, 0x91243CE7, 0xBE499094, 0xCD2E1E0A,
		0x6C006F49, 0x04BD35AB, 0xFEB0A7E4, 0x03EFFBD2,
	}
	sha256Schedule = [14]uint32{
		0xEB24BF9E, 0x1558691F, 0xA0C09EE2, 0x0CFA32BA,
		0xA622EE8C, 0xD1DD9491, 0xC0DD25A0, 0xF9E70AB6,
		0xF0C31573, 0x7058CE4E, 0x7188E606, 0x00E5AB33,
		0xD258B060, 0x72766564,
	}
	sha256RoundConsts = [64]uint32{
		0x428A2F98, 0x71374491, 0xB5C0FBCF, 0xE9B5DBA5,
		0x3956C25B, 0x59F111F1, 0x923F82A4, 0xAB1C5ED5,
		0xD807AA98, 0x12835B01, 0x243185BE, 0x550C7DC3,
		0x72BE5D74, 0x80DEB1FE, 0x9BDC06A7, 0xC19BF174,
		0xE49B69C1, 0xEFBE4786, 0x0FC19DC6, 0x240CA1CC,
		0x2DE92C6F, 0x4A7484AA, 0x5CB0A9DC, 0x76F988DA,
		0x983E5152, 0xA831C66D, 0xB00327C8, 0xBF597FC7,
		0xC6E00BF3, 0xD5A79147, 0x06CA6351, 0x14292967,
		0x27B70A85, 0x2E1B2138, 0x4D2C6DFC, 0x53380D13,
		0x650A7354, 0x766A0ABB, 0x81C2C92E, 0x92722C85,
		0xA2BFE8A1, 0xA81A664B, 0xC24B8B70, 0xC76C51A3,
		0xD192E819, 0xD6990624, 0xF40E3585, 0x106AA070,
		0x19A4C116, 0x1E376C08, 0x2748774C, 0x34B0BCB5,
		0x391C0CB3, 0x4ED8AA4A, 0x5B9CCA4F, 0x682E6FF3,
		0x748F82EE, 0x78A5636F, 0x84C87814, 0x8CC70208,
		0x90BEFFFA, 0xA4506CEB, 0xBEF9A3F7, 0xC67178F2,
	}
	cs64Coeffs = [14][2]uint32{
		{0xE82E91B1, 0xB32700D0}, {0x44DE24C6, 0x88DFF51D},
		{0x3BEB65BC, 0x29514038}, {0xC89C5933, 0xB328CBDF},
		{0x8D1EC211, 0xD405B4D5}, {0x314EF5D5, 0x26E55F3C},
		{0xE92491B1, 0x607801C6}, {0xF0A5B9D5, 0x82B2C1FB},
		{0x06064CF3, 0xFA51A3DA}, {0xDA79FA60, 0x207CC464},
		{0xBED20560, 0x3C3C74F3}, {0x89F9C9F8, 0xD2D14B61},
		{0x35FA38C6, 0xBB04A2C1}, {0xCB49E3C6, 0xC5626167},
	}
)

const (
	sha256Adjustment      uint32 = 0xC9DC06A7
	sha256Sigma0Adjust    uint32 = 0x059C0B80
	sha256Sigma1Adjust    uint32 = 0x000B92C0
	cs64Factor            uint32 = 0x82893933
	cs64Adjust0           uint32 = 0xF2F90B1A
	cs64Adjust1           uint32 = 0x0B1A0000
)

func rotr32(v uint32, n uint) uint32 {
	return (v >> n) | (v << (32 - n))
}

func rol16(v uint32) uint32 {
	return (v << 16) | (v >> 16)
}

func sigma0(v uint32) uint32 {
	return rotr32(v, 7) ^ rotr32(v, 18) ^ (v >> 3)
}

func sigma1(v uint32) uint32 {
	return rotr32(v, 17) ^ rotr32(v, 19) ^ (v >> 10)
}

func sha256Rounds(st [8]uint32, w *[64]uint32, firstRound int) [8]uint32 {
	a, b, c, d, e, f, g, h := st[0], st[1], st[2], st[3], st[4], st[5], st[6], st[7]
	for i := firstRound; i < 64; i++ {
		rc := sha256RoundConsts[i]
		if firstRound == 14 && i == 14 {
			rc = sha256Adjustment
		}
		s1 := rotr32(e, 6) ^ rotr32(e, 11) ^ rotr32(e, 25)
		ch := (e & f) ^ ((^e) & g)
		t1 := h + s1 + ch + rc + w[i]
		s0 := rotr32(a, 2) ^ rotr32(a, 13) ^ rotr32(a, 22)
		maj := (a & b) ^ (a & c) ^ (b & c)
		t2 := s0 + maj
		h = g
		g = f
		f = e
		e = d + t1
		d = c
		c = b
		b = a
		a = t1 + t2
	}
	return [8]uint32{a, b, c, d, e, f, g, h}
}

func expandSchedule(w *[64]uint32, first int) {
	for i := first; i < 64; i++ {
		w[i] = sigma1(w[i-2]) + w[i-7] + sigma0(w[i-15]) + w[i-16]
	}
}

func sha256InitState(prefix7 []byte) [8]uint32 {
	var w [64]uint32
	w[14] = uint32(prefix7[0])<<16 | uint32(prefix7[1])<<8 | uint32(prefix7[2])
	w[15] = binary.BigEndian.Uint32(prefix7[3:7])
	for i := 16; i < 30; i++ {
		val := sha256Schedule[i-16]
		if i == 16 {
			val += sigma1(w[14]) ^ sha256Sigma1Adjust
		} else {
			val += sigma1(w[i-2])
		}
		val += w[i-7]
		if i == 29 {
			val += sigma0(w[14]) ^ sha256Sigma0Adjust
		} else {
			val += sigma0(w[i-15])
		}
		w[i] = val
	}
	w[30] = sigma1(w[28]) + w[23] + sigma0(w[15]) + w[14] + sha256Adjustment - sha256RoundConsts[14]
	expandSchedule(&w, 31)
	working := sha256Rounds(sha256State, &w, 14)
	var out [8]uint32
	for i := 0; i < 8; i++ {
		out[i] = sha256Initial[i] + working[i]
	}
	return out
}

func tokenSHA256(data []byte) [32]byte {
	length := uint64(57 + len(data))
	var padded []byte
	padded = append(padded, data[7:]...)
	padded = append(padded, 0x80)
	rem := int((55 - length) % 64)
	if rem < 0 {
		rem += 64
	}
	padded = append(padded, make([]byte, rem)...)
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], length*8)
	padded = append(padded, lenBuf[:]...)

	st := sha256InitState(data[:7])
	for off := 0; off < len(padded); off += 64 {
		var w [64]uint32
		for i := 0; i < 16; i++ {
			w[i] = binary.BigEndian.Uint32(padded[off+i*4 : off+i*4+4])
		}
		expandSchedule(&w, 16)
		working := sha256Rounds(st, &w, 0)
		for i := 0; i < 8; i++ {
			st[i] += working[i]
		}
	}
	var digest [32]byte
	for i := 0; i < 8; i++ {
		binary.BigEndian.PutUint32(digest[i*4:i*4+4], st[i])
	}
	return digest
}

func cs64Digest(data []byte, digest [32]byte) (uint32, uint32) {
	keyA := binary.LittleEndian.Uint32(digest[0:4]) | 1
	keyB := binary.LittleEndian.Uint32(digest[4:8]) | 1
	facA := keyA * cs64Factor
	facB := keyB * cs64Factor

	terms := make([]uint32, 0, 32)
	offsets := make([]uint32, 0, 32)
	for i, c := range cs64Coeffs {
		fac := facA
		if i%2 == 1 {
			fac = facB
		}
		terms = append(terms, c[0]*fac)
		offsets = append(offsets, c[1])
	}

	buf := append([]byte{0}, data...)
	for len(buf)%4 != 0 {
		buf = append(buf, 0)
	}
	nWords := len(buf) / 4
	if nWords%2 == 1 {
		buf = append(buf, 0, 0, 0, 0)
		nWords++
	}
	for i := 0; i < nWords; i++ {
		word := binary.LittleEndian.Uint32(buf[i*4 : i*4+4])
		var term, offset uint32
		if i%2 == 0 {
			term = word * keyA
			offset = rol16(word) * 0xEF0569FB
		} else {
			term = word * keyB
			offset = rol16(word) * 0xC31713DB
		}
		if i == 0 {
			term += cs64Adjust0 * facA
			offset += cs64Adjust1
		}
		terms = append(terms, term)
		offsets = append(offsets, offset)
	}

	var swapAcc, swapLast, state, acc uint32
	for i := 0; i < len(terms); i += 2 {
		x, y := terms[i], terms[i+1]
		t := rol16(offsets[i] + x)
		q := t * 0x76F50F34
		swapAcc += rol16(q)*0xC3EFEA97 + q
		t = rol16(offsets[i+1] + y)
		q = t * 0x1881CE3C
		swapLast = rol16(q)*0x35BD1EC9 + q
		swapAcc += swapLast

		state = state*keyA + x
		state = rol16(state) * 0xCF98B111
		state = rol16(state) * 0x87085B9F
		state = rol16(state) * 0x12CEB96D
		state = rol16(state) * 0x257E1D83
		acc += state
		t = state*keyB + y
		t = rol16(t) * 0xA27416F5
		t = rol16(t) * 0xD38396FF
		state = rol16(rol16(t)*0x7C932B89) * 0xBFA49F69
		acc += state
	}
	return swapLast ^ state, swapAcc ^ acc
}

func generateSecMSGECv2(now time.Time) string {
	const winEpoch = 11644473600.0
	ticks := float64(now.Unix()) + winEpoch
	ticks -= math.Mod(ticks, 300.0)
	ticks *= 1e7
	raw := []byte(fmt.Sprintf("%.0f%s", ticks, edgeTrustedClientToken))
	digest := tokenSHA256(raw)
	c0, c1 := cs64Digest(raw, digest)
	var csBuf [8]byte
	binary.LittleEndian.PutUint32(csBuf[0:4], c0)
	binary.LittleEndian.PutUint32(csBuf[4:8], c1)
	return strings.ToUpper(hex.EncodeToString(csBuf[:])) + "-" + strings.ToUpper(hex.EncodeToString(digest[:]))
}

func generateMUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}
