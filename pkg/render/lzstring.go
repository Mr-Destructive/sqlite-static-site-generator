package render

import (
	"strings"
	"unicode/utf16"
)

const uriAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+-$"

// CompressToEncodedURIComponent is lz-string 1.5.0's function of the same
// name. Share links store the payload this way, so the output must match
// the JavaScript library exactly. It works on UTF-16 code units, as
// JavaScript strings do.
func CompressToEncodedURIComponent(s string) string {
	const bits = 6
	in := utf16.Encode([]rune(s))
	key := func(u []uint16) string {
		b := make([]byte, 0, 2*len(u))
		for _, c := range u {
			b = append(b, byte(c>>8), byte(c))
		}
		return string(b)
	}

	var out strings.Builder
	val, pos := 0, 0
	emit := func(bit int) {
		val = val<<1 | bit
		if pos == bits-1 {
			pos = 0
			out.WriteByte(uriAlphabet[val])
			val = 0
		} else {
			pos++
		}
	}
	emitN := func(v, n int) { // n bits of v, least significant first
		for i := 0; i < n; i++ {
			emit(v & 1)
			v >>= 1
		}
	}

	dict := map[string]int{}
	toCreate := map[string]bool{}
	enlargeIn, dictSize, numBits := 2, 3, 2
	var w []uint16

	grow := func() {
		enlargeIn--
		if enlargeIn == 0 {
			enlargeIn = 1 << numBits
			numBits++
		}
	}
	writeW := func() {
		kw := key(w)
		if toCreate[kw] {
			if c := w[0]; c < 256 {
				emitN(0, numBits)
				emitN(int(c), 8)
			} else {
				emitN(1, numBits)
				emitN(int(c), 16)
			}
			grow()
			delete(toCreate, kw)
		} else {
			emitN(dict[kw], numBits)
		}
		grow()
	}

	for _, c := range in {
		kc := key([]uint16{c})
		if _, ok := dict[kc]; !ok {
			dict[kc] = dictSize
			dictSize++
			toCreate[kc] = true
		}
		wc := append(append([]uint16{}, w...), c)
		if _, ok := dict[key(wc)]; ok {
			w = wc
			continue
		}
		writeW()
		dict[key(wc)] = dictSize
		dictSize++
		w = []uint16{c}
	}
	if len(w) > 0 {
		writeW()
	}
	emitN(2, numBits) // end of stream
	for {
		val <<= 1
		if pos == bits-1 {
			out.WriteByte(uriAlphabet[val])
			break
		}
		pos++
	}
	return out.String()
}
