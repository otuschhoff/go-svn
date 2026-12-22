package zlibcompat

import "math/bits"

type (
	code struct{ width, value int }
	tree []code
)

var fixedLit, fixedDist = func() (tree, tree) { //nolint:gochecknoglobals // RFC 1951 fixed trees are built once and read by every block
	l, d := make(tree, 288), make(tree, 32)
	for i := range l {
		switch {
		case i < 144:
			l[i].width = 8
		case i < 256:
			l[i].width = 9
		case i < 280:
			l[i].width = 7
		default:
			l[i].width = 8
		}
	}
	for i := range d {
		d[i].width = 5
	}
	return l.canonical(), d.canonical()
}()

func (t tree) canonical() tree {
	var count, next [16]uint16
	for _, c := range t {
		if c.width > 0 {
			count[c.width]++
		}
	}
	for i := 1; i < len(next); i++ {
		next[i] = (next[i-1] + count[i-1]) << 1
	}
	for i, c := range t {
		if c.width > 0 {
			t[i].value = int(bits.Reverse16(next[c.width])) >> (16 - c.width)
			next[c.width]++
		}
	}
	return t
}

type node struct{ freq, depth, parent, width int }

// zlib trees.c build_tree/pqdownheap: equally deep ties choose the right
// child, but do not displace an equal parent. container/heap differs here.
func down(nodes []node, heap []int, i int) {
	smaller := func(i, j int) bool {
		a, b := nodes[i], nodes[j]
		return a.freq < b.freq || a.freq == b.freq && a.depth <= b.depth
	}
	v := heap[i]
	for 2*i < len(heap) {
		j := 2 * i
		if j+1 < len(heap) && smaller(heap[j+1], heap[j]) {
			j++
		}
		if smaller(v, heap[j]) {
			break
		}
		heap[i] = heap[j]
		i = j
	}
	heap[i] = v
}

func build(freq []int, limit int) tree {
	nodes := make([]node, len(freq), 2*len(freq))
	heap := []int{0}
	size := 0
	for i, f := range freq {
		if f != 0 {
			heap = append(heap, i)
			nodes[i].freq = f
			size = i + 1
		}
	}
	for len(heap) < 3 {
		i := 0
		if size < 3 {
			i = size
			size++
		}
		heap = append(heap, i)
		nodes[i].freq = 1
	}
	for i := (len(heap) - 1) / 2; i > 0; i-- {
		down(nodes, heap, i)
	}
	var order []int
	for len(heap) > 2 {
		a := heap[1]
		heap[1] = heap[len(heap)-1]
		heap = heap[:len(heap)-1]
		down(nodes, heap, 1)
		b := heap[1]
		order = append(order, a, b)
		nodes[a].parent = len(nodes)
		nodes[b].parent = len(nodes)
		heap[1] = len(nodes)
		nodes = append(nodes, node{freq: nodes[a].freq + nodes[b].freq, depth: max(nodes[a].depth, nodes[b].depth) + 1})
		down(nodes, heap, 1)
	}
	return codeLengths(nodes, order, size, limit).canonical()
}

// gen_bitlen caps internal nodes too, then redistributes overflow from
// the least frequent leaves in heap extraction order.
func codeLengths(nodes []node, order []int, size, limit int) tree {
	var counts [16]int
	overflow := 0
	t := make(tree, size)
	for i := len(order) - 1; i >= 0; i-- {
		j := order[i]
		n := nodes[nodes[j].parent].width + 1
		if n > limit {
			n = limit
			overflow++
		}
		nodes[j].width = n
		if j < size {
			counts[n]++
			t[j].width = n
		}
	}
	if overflow == 0 {
		return t
	}
	for ; overflow > 0; overflow -= 2 {
		n := limit - 1
		for counts[n] == 0 {
			n--
		}
		counts[n]--
		counts[n+1] += 2
		counts[limit]--
	}
	n := limit
	for _, j := range order {
		if j >= size {
			continue
		}
		for counts[n] == 0 {
			n--
		}
		counts[n]--
		t[j].width = n
	}
	return t
}

// RFC 1951 §3.2.7: code 16 repeats a nonzero width; 17 and 18 repeat zeroes.
func emitRun(w, n int, emit func(symbol)) {
	if w != 0 {
		emit(symbol{code: w})
		n--
		for n >= 3 {
			k := min(n, 6)
			emit(symbol{16, k - 3, 2})
			n -= k
		}
	} else {
		for n >= 11 {
			k := min(n, 138)
			emit(symbol{18, k - 11, 7})
			n -= k
		}
		if n >= 3 {
			emit(symbol{17, n - 3, 3})
			n = 0
		}
	}
	for range n {
		emit(symbol{code: w})
	}
}

func (b *block) header(s *stream) (tree, tree) {
	l, d := build(b.lit[:], 15), build(b.dist[:], 15)
	var freq [19]int
	var runs []symbol
	emit := func(x symbol) { freq[x.code]++; runs = append(runs, x) }
	for _, t := range []tree{l, d} {
		for i := 0; i < len(t); {
			w := t[i].width
			j := i + 1
			for j < len(t) && t[j].width == w {
				j++
			}
			emitRun(w, j-i, emit)
			i = j
		}
	}
	h := build(freq[:], 7)
	h = append(h, make(tree, 19-len(h))...)
	permutation := [...]int{16, 17, 18, 0, 8, 7, 9, 6, 10, 5, 11, 4, 12, 3, 13, 2, 14, 1, 15}
	n := len(permutation)
	for n > 4 && h[permutation[n-1]].width == 0 {
		n--
	}
	s.put(len(l)-257, 5)
	s.put(len(d)-1, 5)
	s.put(n-4, 4)
	for _, i := range permutation[:n] {
		s.put(h[i].width, 3)
	}
	for _, x := range runs {
		s.send(h, x)
	}
	return l, d
}
