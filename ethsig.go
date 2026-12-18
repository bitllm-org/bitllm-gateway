package main

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"strings"
)

// Just enough Ethereum to check who signed a message (personal_sign, EIP-191),
// on the standard library alone. Everything here handles public data, so none
// of it needs to run in constant time. Never use it to sign.

var keccakRC = [24]uint64{
	0x0000000000000001, 0x0000000000008082, 0x800000000000808a, 0x8000000080008000, 0x000000000000808b, 0x0000000080000001,
	0x8000000080008081, 0x8000000000008009, 0x000000000000008a, 0x0000000000000088, 0x0000000080008009, 0x000000008000000a,
	0x000000008000808b, 0x800000000000008b, 0x8000000000008089, 0x8000000000008003, 0x8000000000008002, 0x8000000000000080,
	0x000000000000800a, 0x800000008000000a, 0x8000000080008081, 0x8000000000008080, 0x0000000080000001, 0x8000000080008008}

var keccakRot = [24]int{1, 3, 6, 10, 15, 21, 28, 36, 45, 55, 2, 14, 27, 41, 56, 8, 25, 43, 62, 18, 39, 61, 20, 44}
var keccakPi = [24]int{10, 7, 11, 17, 18, 3, 5, 16, 8, 21, 24, 4, 15, 23, 19, 13, 12, 2, 20, 14, 22, 9, 6, 1}

// keccak256 is Ethereum's hash: Keccak with the original padding, which the
// standard library's SHA3-256 does not offer.
func keccak256(data []byte) [32]byte {
	const rate = 136
	var st [25]uint64
	p := append(append(make([]byte, 0, len(data)+rate), data...), 0x01)
	for len(p)%rate != 0 {
		p = append(p, 0)
	}
	p[len(p)-1] |= 0x80
	for ; len(p) > 0; p = p[rate:] {
		for i := 0; i < rate/8; i++ {
			st[i] ^= binary.LittleEndian.Uint64(p[i*8:])
		}
		for _, rc := range keccakRC {
			var c [5]uint64
			for i := range c {
				c[i] = st[i] ^ st[i+5] ^ st[i+10] ^ st[i+15] ^ st[i+20]
			}
			for i := range c {
				t := c[(i+4)%5] ^ bits.RotateLeft64(c[(i+1)%5], 1)
				for j := 0; j < 25; j += 5 {
					st[j+i] ^= t
				}
			}
			t := st[1]
			for i, j := range keccakPi {
				st[j], t = bits.RotateLeft64(t, keccakRot[i]), st[j]
			}
			for j := 0; j < 25; j += 5 {
				r := [5]uint64(st[j : j+5])
				for i := range r {
					st[j+i] = r[i] ^ (^r[(i+1)%5] & r[(i+2)%5])
				}
			}
			st[0] ^= rc
		}
	}
	var out [32]byte
	for i := 0; i < 4; i++ {
		binary.LittleEndian.PutUint64(out[i*8:], st[i])
	}
	return out
}

// personalHash is what a wallet signs for a text message (EIP-191).
func personalHash(msg string) [32]byte {
	return keccak256([]byte(fmt.Sprintf("\x19Ethereum Signed Message:\n%d%s", len(msg), msg)))
}

func bigHex(s string) *big.Int { n, _ := new(big.Int).SetString(s, 16); return n }

// secp256k1: y^2 = x^3 + 7 over p, generator (gx, gy) of order n.
var (
	secpP  = bigHex("fffffffffffffffffffffffffffffffffffffffffffffffffffffffefffffc2f")
	secpN  = bigHex("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141")
	secpGx = bigHex("79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	secpGy = bigHex("483ada7726a3c4655da4fbfc0e1108a8fd17b448a68554199c47d08ffb10d4b8")
)

type point struct{ x, y *big.Int } // x == nil is the point at infinity

func secpAdd(a, b point) point {
	if a.x == nil {
		return b
	}
	if b.x == nil {
		return a
	}
	var num, den *big.Int
	if a.x.Cmp(b.x) == 0 {
		if a.y.Cmp(b.y) != 0 || a.y.Sign() == 0 {
			return point{}
		}
		num = new(big.Int).Mul(big.NewInt(3), new(big.Int).Mul(a.x, a.x))
		den = new(big.Int).Lsh(a.y, 1)
	} else {
		num, den = new(big.Int).Sub(b.y, a.y), new(big.Int).Sub(b.x, a.x)
	}
	l := num.Mul(num, den.ModInverse(den.Mod(den, secpP), secpP))
	l.Mod(l, secpP)
	x := new(big.Int).Mul(l, l)
	x.Sub(x, a.x).Sub(x, b.x).Mod(x, secpP)
	y := new(big.Int).Sub(a.x, x)
	y.Mul(y, l).Sub(y, a.y).Mod(y, secpP)
	return point{x, y}
}

func secpMul(p point, k *big.Int) point {
	var r point
	for i := k.BitLen() - 1; i >= 0; i-- {
		r = secpAdd(r, r)
		if k.Bit(i) == 1 {
			r = secpAdd(r, p)
		}
	}
	return r
}

// parseSig reads a 0x-hex signature.
func parseSig(s string) ([]byte, error) {
	b, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(s), "0x"))
	if err != nil || len(b) == 0 {
		return nil, errors.New("the signature is not hex: paste the whole 0x... value")
	}
	return b, nil
}

// recoverAddress returns the lowercase 0x address whose key made the 65-byte
// signature (r, s, v) over hash.
func recoverAddress(hash [32]byte, sig []byte) (string, error) {
	if len(sig) != 65 {
		return "", errors.New("a wallet signature has 65 bytes")
	}
	r, s, v := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:64]), sig[64]
	if v >= 27 {
		v -= 27
	}
	if v > 1 || r.Sign() == 0 || s.Sign() == 0 || r.Cmp(secpN) >= 0 || s.Cmp(secpN) >= 0 {
		return "", errors.New("not a valid signature")
	}
	y := new(big.Int).Exp(r, big.NewInt(3), secpP)
	y.Add(y, big.NewInt(7)).Mod(y, secpP)
	if y.ModSqrt(y, secpP) == nil {
		return "", errors.New("not a valid signature")
	}
	if y.Bit(0) != uint(v) {
		y.Sub(secpP, y)
	}
	// Q = (s*R - e*G) / r
	ri := new(big.Int).ModInverse(r, secpN)
	u1 := new(big.Int).SetBytes(hash[:])
	u1.Neg(u1).Mul(u1, ri).Mod(u1, secpN)
	u2 := new(big.Int).Mul(s, ri)
	u2.Mod(u2, secpN)
	q := secpAdd(secpMul(point{secpGx, secpGy}, u1), secpMul(point{r, y}, u2))
	if q.x == nil {
		return "", errors.New("not a valid signature")
	}
	pub := make([]byte, 64)
	q.x.FillBytes(pub[:32])
	q.y.FillBytes(pub[32:])
	h := keccak256(pub)
	return "0x" + hex.EncodeToString(h[12:]), nil
}

// parseAddress returns an address in lowercase.
func parseAddress(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if b, err := hex.DecodeString(strings.TrimPrefix(s, "0x")); err != nil || len(b) != 20 || !strings.HasPrefix(s, "0x") {
		return "", errors.New("not an Ethereum address: want 0x and 40 hex digits")
	}
	return s, nil
}

// checksumAddress is the mixed-case spelling wallets show (EIP-55).
func checksumAddress(lower string) string {
	b := []byte(strings.TrimPrefix(lower, "0x"))
	h := keccak256(b)
	for i, c := range b {
		if c >= 'a' && (h[i/2]>>(4*(1-i%2)))&0xf >= 8 {
			b[i] = c - 32
		}
	}
	return "0x" + string(b)
}
