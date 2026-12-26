// Package zlibcompat reproduces zlib's default deflate bitstream for Git patches.
// Ordinary compression should use compress/zlib instead.
package zlibcompat

import (
	"context"
	"encoding/binary"
	"hash/adler32"
	"math/bits"
	"sync"
)

const (
	window          = 32768
	maxDist         = window - 262
	endOfBlockSym   = 256
	maxStoredBlock  = 65535
	maxBlockTokens  = 16383
	maxMatchLen     = 258
	niceMatchLen    = 128
	maxMinMatchDist = 4096
	// RFC 1950 default zlib header: CMF=0x78 (deflate, 32 KiB window), FLG=0x9c (default level, valid FCHECK).
	zlibHeaderCMF = 0x78
	zlibHeaderFLG = 0x9c
)

//nolint:gochecknoglobals // process-wide sync.Pool reusing 512 KiB deflate matchers across Git patch compressions
var matcherPool = sync.Pool{
	New: func() any { return new(matcher) },
}

type stream struct {
	data    []byte
	pending uint
	count   int
}

func (s *stream) put(v, n int) {
	s.pending |= uint(v) << s.count
	s.count += n
	for s.count >= 8 {
		s.data = append(s.data, byte(s.pending&0xff))
		s.pending >>= 8
		s.count -= 8
	}
}
func (s *stream) align() { s.put(0, (-s.count)&7) }

type symbol struct{ code, value, width int }

func (s *stream) send(t tree, x symbol) {
	c := t[x.code]
	s.put(c.value, c.width)
	s.put(x.value, x.width)
}

// Lengths have four codes per extra-bit count, distances two (RFC 1951 §3.2.5).
func encode(v, group int) symbol {
	n := max(0, bits.Len(uint(v))-1-group)
	return symbol{n<<group + v>>n, v & ((1 << n) - 1), n}
}

type block struct {
	tokens []symbol
	lit    [286]int
	dist   [30]int
}

func (b *block) add(l, d symbol) {
	b.tokens = append(b.tokens, l)
	b.lit[l.code]++
	if l.code > endOfBlockSym {
		b.tokens = append(b.tokens, d)
		b.dist[d.code]++
	}
}

func (b *block) write(s *stream, l, d tree) {
	for i := 0; i < len(b.tokens); i++ {
		x := b.tokens[i]
		s.send(l, x)
		if x.code > endOfBlockSym {
			i++
			s.send(d, b.tokens[i])
		}
	}
}

// zlib trees.c, _tr_flush_block: compare rounded sizes, preferring stored,
// then fixed, on ties. The block header is included in both coded sizes.
func (b *block) flush(s *stream, raw []byte, last int) {
	b.add(symbol{code: endOfBlockSym}, symbol{})
	fixed, dynamic := stream{}, stream{}
	fixed.put(2+last, 3)
	b.write(&fixed, fixedLit, fixedDist)
	dynamic.put(4+last, 3)
	l, d := b.header(&dynamic)
	b.write(&dynamic, l, d)
	best := fixed
	if len(dynamic.data)+(dynamic.count+7)/8 < len(fixed.data)+(fixed.count+7)/8 {
		best = dynamic
	}
	if len(raw) <= maxStoredBlock && len(raw)+4 <= len(best.data)+(best.count+7)/8 {
		s.put(last, 3)
		s.align()
		s.put(len(raw), 16)
		s.put(maxStoredBlock-len(raw), 16)
		s.data = append(s.data, raw...)
	} else {
		for _, v := range best.data {
			s.put(int(v), 8)
		}
		s.put(int(best.pending), best.count)
	}
	*b = block{tokens: b.tokens[:0]}
}

type matcher struct {
	head, prev [window]int
	data       []byte
}

func (m *matcher) insert(i int) int {
	if i+3 > len(m.data) {
		return 0
	}
	h := (int(m.data[i])<<10 ^ int(m.data[i+1])<<5 ^ int(m.data[i+2])) & (window - 1)
	j := m.head[h]
	m.prev[i%window] = j
	m.head[h] = i
	return j
}

func (m *matcher) matchLen(i, j, end int) int {
	n := 0
	for n < end && m.data[i+n] == m.data[j+n] {
		n++
	}
	return n
}

// deflate.c: longest_match, level 6 (good=8, lazy=16, nice=128, chain=128).
func (m *matcher) match(i, j, previous int) (int, int) {
	if previous >= 16 || j == 0 || i-j > maxDist {
		return 0, 0
	}
	// When remaining lookahead drops below MIN_LOOKAHEAD (window-maxDist),
	// zlib's fill_window slides by window and zeroes any head at a window
	// multiple into its NIL (0) sentinel.
	if i-j == maxDist && j%window == 0 && len(m.data)-i < window-maxDist {
		return 0, 0
	}
	limit := max(0, i-maxDist)
	chain := 128
	if previous >= 8 {
		chain /= 4
	}
	end := min(maxMatchLen, len(m.data)-i)
	length := max(previous, 2)
	distance := 0
	// Match zlib's do { ... } while ((j = prev[j & wmask]) > limit) loop so
	// an initial candidate at exact distance maxDist (j == limit) is evaluated.
	for ok := length < end; ok; ok = chain > 0 && length < end && j > limit {
		if m.data[j+length] == m.data[i+length] {
			if n := m.matchLen(i, j, end); n > length {
				length, distance = n, i-j
				if n >= niceMatchLen {
					break
				}
			}
		}
		chain, j = chain-1, m.prev[j%window]
	}
	if distance == 0 || length == 3 && distance > maxMinMatchDist {
		return 0, 0
	}
	return length, distance
}

func (m *matcher) emitMatch(b *block, i, n, d int) {
	l := encode(n-3, 2)
	l.code += 257
	if n == maxMatchLen {
		l = symbol{code: 285}
	}
	b.add(l, encode(d-1, 1))
	for j := i + 2; j < i+n; j++ {
		m.insert(j)
	}
}

func newMatcher(data []byte) *matcher {
	m, ok := matcherPool.Get().(*matcher)
	if !ok || m == nil {
		m = new(matcher)
	}
	m.data = data
	return m
}

func (m *matcher) release() {
	clear(m.head[:])
	clear(m.prev[:])
	m.data = nil
	matcherPool.Put(m)
}

// Compress uses deflate_slow's one-byte lookahead and memLevel 8 block size.
func Compress(ctx context.Context, data []byte) ([]byte, error) {
	s := stream{data: []byte{zlibHeaderCMF, zlibHeaderFLG}}
	m := newMatcher(data)
	defer m.release()
	var b block
	start, n, d, count := 0, 0, 0, 0
	for i := 0; i < len(data); {
		if count%1024 == 0 && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if n == 0 {
			n, d = m.match(i, m.insert(i), 0)
		}
		next, dist := 0, 0
		if n > 0 {
			next, dist = m.match(i+1, m.insert(i+1), n)
		}
		if n == 0 || next > n {
			b.add(symbol{code: int(data[i])}, symbol{})
			i++
		} else {
			m.emitMatch(&b, i, n, d)
			i += n
		}
		n, d = next, dist
		count++
		if count == maxBlockTokens {
			b.flush(&s, data[start:i], 0)
			start, count = i, 0
		}
	}
	b.flush(&s, data[start:], 1)
	s.align()
	return binary.BigEndian.AppendUint32(s.data, adler32.Checksum(data)), ctx.Err()
}
