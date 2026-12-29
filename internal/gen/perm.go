package gen

import "math/bits"

// mix is the splitmix64 finaliser: a fast, well-distributed 64-bit hash.
func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

const permRounds = 5

// perm is a keyed, reversible shuffle of 0..n-1. It needs no memory per element, which is
// what lets the generator produce unique random numbers at any count without storing them.
type perm struct {
	n        uint64
	mask     uint64
	shift    uint
	mul, inv [permRounds]uint64
	add      [permRounds]uint64
	identity bool
}

func newPerm(n int64, key uint64) perm {
	p := perm{n: uint64(n)}
	if n <= 1 {
		p.identity = true
		return p
	}
	b := uint(bits.Len64(p.n - 1))
	p.mask = 1<<b - 1
	p.shift = (b + 1) / 2
	for r := range p.mul {
		key = mix(key + uint64(r) + 1)
		m := key | 1
		p.mul[r] = m
		i := m
		for range 5 { // Newton iteration for the inverse modulo 2^64
			i *= 2 - m*i
		}
		p.inv[r] = i
		p.add[r] = mix(key)
	}
	return p
}

func identityPerm(n int64) perm { return perm{n: uint64(n), identity: true} }

func (p *perm) at(i int64) int64 {
	if p.identity {
		return i
	}
	x := uint64(i)
	for {
		for r := range p.mul {
			x = (x*p.mul[r] + p.add[r]) & p.mask
			x ^= x >> p.shift
		}
		if x < p.n { // values outside 0..n-1 are shuffled again until they land inside
			return int64(x)
		}
	}
}

// indexOf is the inverse of at.
func (p *perm) indexOf(v int64) int64 {
	if p.identity {
		return v
	}
	x := uint64(v)
	for {
		for r := permRounds - 1; r >= 0; r-- {
			x ^= x >> p.shift
			x = ((x - p.add[r]) * p.inv[r]) & p.mask
		}
		if x < p.n {
			return int64(x)
		}
	}
}

// strata places b marked rows among n rows, one at a random spot in each of b equal slices.
// Whether a row is marked, and how many marked rows precede it, is computed directly.
type strata struct {
	n, b int64
	key  uint64
}

func (s *strata) pos(j int64) int64 {
	lo, hi := j*s.n/s.b, (j+1)*s.n/s.b
	return lo + int64(mix(s.key^uint64(j))%uint64(hi-lo))
}

func (s *strata) at(i int64) (before int64, marked bool) {
	if s.b == 0 {
		return 0, false
	}
	j := i * s.b / s.n
	for (j+1)*s.n/s.b <= i {
		j++
	}
	switch p := s.pos(j); {
	case p == i:
		return j, true
	case p < i:
		return j + 1, false
	}
	return j, false
}

// rng is a small deterministic random stream, seeded per row and column.
type rng uint64

func (r *rng) next() uint64 {
	*r += 0x9e3779b97f4a7c15
	return mix(uint64(*r))
}

func (r *rng) intn(n int64) int64 {
	if n <= 1 {
		return 0
	}
	return int64(r.next() % uint64(n))
}
