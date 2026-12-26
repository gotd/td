package crypto

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
)

// DecomposePQ decomposes pq into prime factors such that p < q.
//
// In the Telegram auth-key exchange pq is always a 63-bit semiprime, so the
// common path factors it with uint64 arithmetic only. big.Int division is
// software-emulated in wasm (no hardware 128/64-bit divide) and makes the
// original big.Int implementation hundreds of times slower there; the uint64
// path uses only additions, shifts and a binary GCD, so it stays fast in wasm.
// A big.Int fallback handles the non-Telegram case where pq does not fit in
// 63 bits.
func DecomposePQ(pq *big.Int, randSource io.Reader) (p, q *big.Int, err error) {
	if pq.BitLen() <= 63 {
		p64, q64, err := decomposePQ64(pq.Uint64(), randSource)
		if err != nil {
			return nil, nil, err
		}
		return new(big.Int).SetUint64(p64), new(big.Int).SetUint64(q64), nil
	}
	return decomposePQBig(pq, randSource)
}

func randUint64(r io.Reader) (uint64, error) {
	var buf [8]byte
	if _, err := io.ReadFull(r, buf[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(buf[:]), nil
}

func gcd64(a, b uint64) uint64 {
	if a == 0 {
		return b
	}
	if b == 0 {
		return a
	}
	shift := uint(0)
	for (a|b)&1 == 0 {
		a >>= 1
		b >>= 1
		shift++
	}
	for a&1 == 0 {
		a >>= 1
	}
	for {
		for b&1 == 0 {
			b >>= 1
		}
		if a > b {
			a, b = b, a
		}
		b -= a
		if b == 0 {
			return a << shift
		}
	}
}

// decomposePQ64 factors a 63-bit semiprime with uint64 arithmetic. It is the
// splitPQ/Pollard-rho variant, rewritten to avoid big.Int entirely: the
// iteration function f(x) = x^2 + v (mod pq) is computed with additions only
// (square-and-multiply), and the per-step GCD is a binary GCD (shifts and
// subtraction), so no division runs inside the hot loop.
func decomposePQ64(pq uint64, randSource io.Reader) (p, q uint64, err error) {
	if pq < 3 {
		return 0, 0, errors.New("bad pq")
	}
	what := pq
	var g uint64
	i := uint(0)
	for !(g > 1 && g < what) {
		v, err := randUint64(randSource)
		if err != nil {
			return 0, 0, err
		}
		v = ((v & 15) + 17) % what

		x, err := randUint64(randSource)
		if err != nil {
			return 0, 0, err
		}
		x = x%(what-1) + 1

		y := x
		var lim uint64
		if i+18 >= 64 {
			lim = ^uint64(0)
		} else {
			lim = uint64(1) << (i + 18)
		}
		j := uint64(1)
		flag := true
		for j < lim && flag {
			a := x
			b := x
			c := v
			for b > 0 {
				if b&1 == 1 {
					c += a
					if c >= what {
						c -= what
					}
				}
				a += a
				if a >= what {
					a -= what
				}
				b >>= 1
			}
			x = c
			var z uint64
			if x < y {
				z = what + x - y
			} else {
				z = x - y
			}
			g = gcd64(z, what)
			if (j & (j - 1)) == 0 {
				y = x
			}
			j++
			if g != 1 {
				flag = false
			}
		}
		i++
	}
	p = g
	q = what / g
	if p > q {
		p, q = q, p
	}
	return p, q, nil
}

// decomposePQBig is the original big.Int implementation, kept for pq values
// that do not fit in 63 bits (Telegram never produces these).
func decomposePQBig(pq *big.Int, randSource io.Reader) (p, q *big.Int, err error) { // nolint:gocognit
	var (
		value0  = big.NewInt(0)
		value1  = big.NewInt(1)
		value15 = big.NewInt(15)
		value17 = big.NewInt(17)
		rndMax  = big.NewInt(0).SetBit(big.NewInt(0), 64, 1)

		y        = big.NewInt(0)
		whatNext = big.NewInt(0)

		a = big.NewInt(0)
		b = big.NewInt(0)
		c = big.NewInt(0)

		b2 = big.NewInt(0)

		z = big.NewInt(0)
	)

	what := big.NewInt(0).Set(pq)
	g := big.NewInt(0)
	i := 0
	for !(g.Cmp(value1) == 1 && g.Cmp(what) == -1) {
		v, err := rand.Int(randSource, rndMax)
		if err != nil {
			return nil, nil, err
		}
		v = v.And(v, value15)
		v = v.Add(v, value17)
		v = v.Mod(v, what)

		x, err := rand.Int(randSource, rndMax)
		if err != nil {
			return nil, nil, err
		}
		whatNext.Sub(what, value1)
		x = x.Mod(x, whatNext)
		x = x.Add(x, value1)

		y.Set(x)
		lim := 1 << (uint(i) + 18)
		j := 1
		flag := true

		for j < lim && flag {
			a.Set(x)
			b.Set(x)
			c.Set(v)

			for b.Cmp(value0) == 1 {
				b2.SetInt64(0)
				if b2.And(b, value1).Cmp(value0) == 1 {
					c.Add(c, a)
					if c.Cmp(what) >= 0 {
						c.Sub(c, what)
					}
				}
				a.Add(a, a)
				if a.Cmp(what) >= 0 {
					a.Sub(a, what)
				}
				b.Rsh(b, 1)
			}
			x.Set(c)

			z.SetInt64(0)
			if x.Cmp(y) == -1 {
				z.Add(what, x)
				z.Sub(z, y)
			} else {
				z.Sub(x, y)
			}
			g.GCD(nil, nil, z, what)

			if (j & (j - 1)) == 0 {
				y.Set(x)
			}
			j++

			if g.Cmp(value1) != 0 {
				flag = false
			}
		}
		i++
	}

	p = big.NewInt(0).Set(g)
	q = big.NewInt(0).Div(what, g)

	if p.Cmp(q) == 1 {
		p, q = q, p
	}

	return p, q, nil
}
