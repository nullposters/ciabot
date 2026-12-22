package embed

import (
	crand "crypto/rand"
	"encoding/binary"
	"math/rand/v2"
	"strings"
)

// osSource draws from the operating system's random source, so fakes can't be predicted.
type osSource struct{}

func (osSource) Uint64() uint64 {
	var b [8]byte
	_, _ = crand.Read(b[:]) // never fails: it ends the program instead
	return binary.NativeEndian.Uint64(b[:])
}

// osRand is safe for concurrent use, as osSource keeps no state.
var osRand = rand.New(osSource{})

// FakeQuery is a link's query (with its ?) with every ASCII letter and digit in every value swapped
// for a random one of the same kind (spec section 8.7). Keys, parameters without =, percent escapes
// and everything else stay as written.
func FakeQuery(query string) string {
	out := []byte(query)
	inValue := false
	for i := strings.IndexByte(query, '?') + 1; i < len(out); i++ {
		c := out[i]
		switch {
		case c == '&':
			inValue = false
		case !inValue:
			inValue = c == '='
		case c == '%':
			// The escape is up to two characters after the %, whatever they are, but not the &
			// that ends the parameter.
			for n := 0; n < 2 && i+1 < len(out) && out[i+1] != '&'; n++ {
				i++
				for i+1 < len(out) && out[i+1]&0xC0 == 0x80 {
					i++ // the rest of a non-ASCII character
				}
			}
		case 'a' <= c && c <= 'z':
			out[i] = 'a' + byte(osRand.IntN(26))
		case 'A' <= c && c <= 'Z':
			out[i] = 'A' + byte(osRand.IntN(26))
		case '0' <= c && c <= '9':
			out[i] = '0' + byte(osRand.IntN(10))
		}
	}
	return string(out)
}
