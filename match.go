// SPDX-License-Identifier: Apache-2.0

package goardex

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"unicode/utf8"

	"github.com/jpg/goaring"

	"github.com/jpg/goardex/analysis"
	"github.com/jpg/goardex/internal/spelling"
)

// A search works on whole sets. It finds every match first, then adds each
// word's scores to an array with a place for every document. Places outside the
// matches hold leftovers, which nothing reads.

// encoded is a set that a searcher uses again to read an encoded one, which can be
// in buf. Sets that hold results are kept apart from these, because opening an
// encoded set makes a Bitmap forget its own memory.
type encoded struct {
	set goaring.Bitmap
	buf []byte
}

// open reads the set in buf. err is what went wrong in making it, if anything did.
func (s *encoded) open(err error) *goaring.Bitmap {
	var rest []byte
	if err == nil {
		rest, err = s.set.Reopen(s.buf)
	}
	if err != nil || len(rest) != 0 {
		panic("goardex: internal error: a set that cannot be read: " + fmt.Sprint(err))
	}
	return &s.set
}

// pool hands out things that a searcher uses again for each search.
type pool[T any] struct {
	all  []*T
	used int
}

func (p *pool[T]) next() *T {
	if p.used == len(p.all) {
		p.all = append(p.all, new(T))
	}
	p.used++
	return p.all[p.used-1]
}

// state is what matching found out about a query, for scoring. States are in
// the order of a walk through the query, and next is the one after this query's.
type state struct {
	set    *goaring.Bitmap // nil for a query whose lists say it all
	lo, hi int             // its lists
	next   int
	field  *fieldData
}

// list is one word of the search, in one field.
type list struct {
	set    *goaring.Bitmap // nil if the word is in one document
	doc    uint32
	count  uint32
	counts array // each less 1
	df     uint32
	times  int // how often the search has the word
	number uint32
	typed  string // if it stands for every word that begins like this
	like   string // if it stands for every word like this
	inside string // if it stands for every word with this in it
	places []byte // its record in Positions, if the field has them

	// Where matcher.counted has it. If it is a phrase, that is where the words of the
	// phrase begin, and words is how many there are.
	counted, words int
}

type matcher struct {
	ix      *Index
	views   pool[encoded]
	made    pool[goaring.Bitmap]
	states  []state
	lists   []list
	bits    []uint64
	members []uint64 // the set whose documents markRange looks at, as bits
	seen    []uint32
	batch   [256]uint32
	entry   entry
	partFinder
	text   []byte
	tokens []analysis.Token
	own    []analysis.Token
	terms  []term
	hashes []uint32 // of the terms' words, which are quicker to look through
	sets   []*goaring.Bitmap
	many   []*goaring.Bitmap
	single []uint32

	phrases phrases
	counted []counted
}

// counted says how many documents of the whole index have a word of the search. The
// searchers of several files that are searched as one have the same words, in the
// same order.
type counted struct {
	times int
	df    uint32
}

// count adds what a word's list says to m.counted, or that it has none.
func (m *matcher) count(times int, l *list) {
	c := counted{times: times}
	if l != nil {
		l.counted = len(m.counted)
		c.df = l.df
		if dead := m.ix.dead; dead != nil && l.set != nil {
			c.df -= uint32(goaring.AndCount(l.set, dead))
		} else if dead != nil && dead.Contains(l.doc) {
			c.df = 0
		}
	}
	m.counted = append(m.counted, c)
}

type term struct {
	word   []byte
	times  int
	typing string // the word as typed, if it can be the beginning of one
	typed  string
	also   []string // other ways that the text has it
}

func (m *matcher) reset() {
	m.views.used, m.made.used = 0, 0
	m.states, m.lists, m.counted = m.states[:0], m.lists[:0], m.counted[:0]
}

var none = new(goaring.Bitmap)

func (m *matcher) and(a, b *goaring.Bitmap) *goaring.Bitmap {
	switch {
	case a == m.ix.all || a == b:
		return b
	case b == m.ix.all:
		return a
	}
	return goaring.And(m.made.next(), a, b)
}

// filter finds the documents that f admits. The set is only for reading. The
// caller wants only those in among, and what filter says of others means nothing.
func (m *matcher) filter(f Filter, among *goaring.Bitmap) (*goaring.Bitmap, error) {
	n := f.node
	if n == nil {
		return m.ix.all, nil
	}
	switch n.op {
	case inOp:
		return m.in(n)
	case prefixOp:
		return m.beginning(n)
	case rangeOp:
		return m.between(n, among)
	case oneOfOp:
		return m.oneOf(n, among)
	case areaOp:
		return m.inside(n, among)
	case hasOp:
		fd, err := m.ix.use(n.field.spec())
		if err != nil {
			return nil, err
		}
		if fd.present == nil {
			return m.ix.all, nil
		}
		return fd.present, nil
	case andOp:
		out := m.ix.all
		for _, last := range []bool{false, true} { // ranges, which look at what the others leave
			for _, k := range n.kids {
				if k.ranges() != last {
					continue
				}
				left := among
				if out != m.ix.all && out.Count() < among.Count() {
					left = out
				}
				set, err := m.filter(k, left)
				if err != nil {
					return nil, err
				}
				out = m.and(out, set)
			}
		}
		return out, nil
	case orOp:
		start := len(m.sets)
		defer func() { m.sets = m.sets[:start] }()
		for _, k := range n.kids {
			set, err := m.filter(k, among)
			if err != nil {
				return nil, err
			}
			m.sets = append(m.sets, set)
		}
		return m.union(nil, nil, m.sets[start:], m.ix.all), nil
	case notOp:
		set, err := m.filter(n.kids[0], among)
		if err != nil {
			return nil, err
		}
		if set == m.ix.all {
			return none, nil
		}
		return goaring.Flip(m.made.next(), set, 0, uint64(m.ix.n)), nil
	case docsOp:
		m.clearBits()
		for _, d := range n.docs {
			if uint32(d) >= m.ix.end {
				return nil, fmt.Errorf("%w: %d of %d", ErrNoDocument, d, m.ix.end)
			}
			if at := uint32(d) - m.ix.first; at < m.ix.n { // or it is in another file
				m.bits[at/64] |= 1 << (at % 64)
			}
		}
		return m.fromBits(), nil
	case bitmapOp:
		if n.bitmap == nil {
			return nil, errors.New("goardex: a filter with a nil Bitmap")
		}
		if top, ok := n.bitmap.Max(); ok && top >= m.ix.end {
			return nil, fmt.Errorf("%w: %d of %d", ErrNoDocument, top, m.ix.end)
		}
		if m.ix.n != m.ix.end {
			own := goaring.Shift(m.made.next(), n.bitmap, -int64(m.ix.first))
			return goaring.And(own, own, m.ix.all), nil
		}
		return n.bitmap, nil
	case asFilterOp:
		return m.query(n.query, true)
	}
	return nil, fmt.Errorf("goardex: filter %d", n.op)
}

func (m *matcher) in(n *filterNode) (*goaring.Bitmap, error) {
	fd, err := m.ix.use(n.field.spec())
	if err != nil {
		return nil, err
	}
	start := len(m.lists)
	defer func() { m.lists = m.lists[:start] }()
	for i, v := range n.values {
		if len(n.values) <= 16 && slices.Contains(n.values[:i], v) {
			continue
		}
		m.text = append(m.text[:0], v...)
		if err := m.list(fd, m.text, 1); err != nil {
			return nil, err
		}
	}
	return m.union(nil, m.lists[start:], nil, m.ix.all), nil
}

// beginning finds the documents with a value that begins with one of n's.
func (m *matcher) beginning(n *filterNode) (*goaring.Bitmap, error) {
	fd, err := m.ix.use(n.field.spec())
	if err != nil {
		return nil, err
	}
	m.clearBits()
	view := &m.views.next().set
	for _, prefix := range n.values {
		err := fd.words.beginning(&m.entry, []byte(prefix), func(e *entry) error {
			if e.df == 1 {
				m.bits[e.doc>>6] |= 1 << (e.doc & 63)
				return nil
			}
			if _, err := fd.words.open(e, view); err != nil {
				return err
			}
			m.each(view, func(d uint32) { m.bits[d>>6] |= 1 << (d & 63) })
			return nil
		})
		if err != nil {
			return nil, fieldError(fd, err)
		}
	}
	return m.fromBits(), nil
}

// list looks a word up, and adds its list if any document has it.
func (m *matcher) list(fd *fieldData, word []byte, times int) error {
	e := &m.entry
	ok, err := fd.words.find(e, word)
	if err != nil {
		return fieldError(fd, err)
	}
	if !ok {
		return nil
	}
	l := list{doc: e.doc, count: e.count, df: e.df, times: times, number: e.number, places: e.places}
	if e.df > 1 {
		l.set = &m.views.next().set
		if l.counts, err = fd.words.open(e, l.set); err != nil {
			return fieldError(fd, err)
		}
	}
	m.lists = append(m.lists, l)
	return nil
}

// listJoined adds one list for all the words that can begin like t, or that t can
// be if it has mistakes, as if they were one word.
func (m *matcher) listJoined(fd *fieldData, n *queryNode, t term) error {
	a := n.alike(t)
	m.seen = slices.Grow(m.seen[:0], int(m.ix.n))[:m.ix.n] // how often each document has the words
	clear(m.seen)
	m.clearBits()
	view := &m.views.next().set
	add := func(e *entry) error {
		if e.df == 1 {
			m.seen[e.doc] += e.count
			m.bits[e.doc>>6] |= 1 << (e.doc & 63)
			return nil
		}
		counts, err := fd.words.open(e, view)
		if err != nil {
			return err
		}
		at := 0
		m.each(view, func(d uint32) {
			m.seen[d] += uint32(counts.at(at)) + 1
			m.bits[d>>6] |= 1 << (d & 63)
			at++
		})
		return nil
	}
	var err error
	switch {
	case n.inside:
		err = fd.eachInside(&m.partFinder, &m.entry, t.word, add)
	case n.fuzzy == 0:
		err = fd.words.beginning(&m.entry, a.prefix, add)
	default:
		err = fd.words.skim(&m.entry, func(e *entry, shared int) (next []byte, end bool, err error) {
			if a.has(e.word, shared) {
				return nil, false, add(e)
			}
			next, end = a.skip()
			return next, end, nil
		})
	}
	for _, word := range a.others {
		if err != nil {
			break
		}
		if a.has(word, 0) {
			continue
		}
		var ok bool
		if ok, err = fd.words.find(&m.entry, word); ok {
			err = add(&m.entry)
		}
	}
	if err != nil {
		return fieldError(fd, err)
	}
	set := m.fromBits()
	if set.Count() == 0 {
		return nil
	}
	buffer := m.views.next()
	buffer.buf = buffer.buf[:0]
	m.each(set, func(d uint32) { buffer.buf = le.AppendUint32(buffer.buf, m.seen[d]-1) })
	l := list{set: set, counts: array{buffer.buf, 4}, df: uint32(set.Count()), times: t.times, typed: t.typing}
	switch {
	case n.inside:
		l.inside = string(t.word)
	case n.fuzzy > 0:
		l.like = string(t.word)
	}
	m.lists = append(m.lists, l)
	return nil
}

// corrected finds the words that a text can be if it has one mistake, without their
// endings. A mistake in an ending keeps the analyser from taking it off, and then
// what is left is not like any word of the index.
func corrected(a analysis.Analyzer, text string) [][]byte {
	if n := utf8.RuneCountInString(text); n < 4 || n > 32 { // it is too slow for more
		return nil
	}
	var out [][]byte
	var tokens []analysis.Token
	spelling.Corrections([]byte(text), func(word []byte) {
		if tokens = a.Analyze(tokens[:0], word); len(tokens) == 1 {
			out = append(out, bytes.Clone(tokens[0].Word))
		}
	})
	slices.SortFunc(out, bytes.Compare)
	return slices.CompactFunc(out, bytes.Equal)
}

func (m *matcher) clearBits() {
	n := (int(m.ix.n) + 63) / 64
	m.bits = slices.Grow(m.bits[:0], n)[:n]
	clear(m.bits)
}

// fromBits makes a set of m.bits. It writes the set's encoding and opens that,
// which needs no new memory once its buffer is large enough.
func (m *matcher) fromBits() *goaring.Bitmap {
	const span = 1 << 16 / 64
	s := m.views.next()
	containers := 0
	for i := 0; i < len(m.bits); i += span {
		for _, w := range m.bits[i:min(i+span, len(m.bits))] {
			if w != 0 {
				containers++
				break
			}
		}
	}
	const noRuns = 12346
	b := le.AppendUint32(s.buf[:0], noRuns)
	b = le.AppendUint32(b, uint32(containers))
	keys, offsets := len(b), len(b)+4*containers
	b = append(b, make([]byte, 8*containers)...)
	for i := 0; i < len(m.bits); i += span {
		words := m.bits[i:min(i+span, len(m.bits))]
		count := 0
		for _, w := range words {
			count += bits.OnesCount64(w)
		}
		if count == 0 {
			continue
		}
		le.PutUint16(b[keys:], uint16(i/span))
		le.PutUint16(b[keys+2:], uint16(count-1))
		le.PutUint32(b[offsets:], uint32(len(b)))
		keys, offsets = keys+4, offsets+4
		if count <= 4096 {
			for j, w := range words {
				for ; w != 0; w &= w - 1 {
					b = le.AppendUint16(b, uint16(j*64+bits.TrailingZeros64(w)))
				}
			}
			continue
		}
		for _, w := range words {
			b = le.AppendUint64(b, w)
		}
		b = append(b, make([]byte, 8*(span-len(words)))...)
	}
	s.buf = b
	return s.open(nil)
}

// fromSorted makes a set of a few documents in increasing order.
func (m *matcher) fromSorted(docs []uint32) *goaring.Bitmap {
	s := m.views.next()
	var err error
	s.buf, err = goaring.AppendSorted(s.buf[:0], docs)
	return s.open(err)
}

// union joins the parts of lists and sets that are in within. If the result is
// not a set that it has already, it is in dst, or in one of m.made if dst is nil.
func (m *matcher) union(dst *goaring.Bitmap, lists []list, sets []*goaring.Bitmap, within *goaring.Bitmap) *goaring.Bitmap {
	switch {
	case len(lists)+len(sets) == 0:
		return none
	case slices.Contains(sets, m.ix.all):
		return within
	}
	m.many, m.single = append(m.many[:0], sets...), m.single[:0]
	for _, l := range lists {
		if l.set == nil {
			m.single = append(m.single, l.doc)
		} else {
			m.many = append(m.many, l.set)
		}
	}
	if len(m.single) > 0 {
		slices.Sort(m.single)
		m.many = append(m.many, m.fromSorted(slices.Compact(m.single)))
	}
	for i, x := range m.many {
		m.many[i] = m.and(x, within)
	}
	if len(m.many) == 1 {
		return m.many[0]
	}
	if dst == nil {
		dst = m.made.next()
	}
	return goaring.OrAll(dst, m.many...)
}

// countLists counts the documents in any of the lists that are not deleted.
func (m *matcher) countLists(lists []list) uint64 {
	n := m.countAll(lists)
	if m.ix.dead != nil {
		n -= m.union(nil, lists, nil, m.ix.dead).Count()
	}
	return n
}

func (m *matcher) countAll(lists []list) uint64 {
	most := 0
	for i, l := range lists {
		if l.df > lists[most].df {
			most = i
		}
	}
	if len(lists) == 0 || lists[most].set == nil {
		return m.union(nil, lists, nil, m.ix.all).Count()
	}
	// The largest need not be joined, only compared.
	lists[0], lists[most] = lists[most], lists[0]
	n := goaring.OrCount(lists[0].set, m.union(nil, lists[1:], nil, m.ix.all))
	lists[0], lists[most] = lists[most], lists[0]
	return n
}

// ranges reports whether a filter has a range, numbers or an area in it, which are
// quicker to find for a few documents than for all.
func (f Filter) ranges() bool {
	return f.node != nil && (f.node.op == rangeOp || f.node.op == oneOfOp || f.node.op == areaOp || slices.ContainsFunc(f.node.kids, Filter.ranges))
}

// between finds the documents in among with a value in a range, by reading the
// value of each.
func (m *matcher) between(n *filterNode, among *goaring.Bitmap) (*goaring.Bitmap, error) {
	fd, err := m.ix.use(n.field.spec())
	if err != nil {
		return nil, err
	}
	if err := errors.Join(n.low.err, n.high.err); err != nil {
		return nil, fieldError(fd, err)
	}
	c := fd.column
	m.clearBits()
	if c.kind == float64Kind {
		low, high := math.Inf(-1), math.Inf(1)
		if n.low.set {
			low = n.low.value.f
		}
		if n.high.set {
			high = n.high.value.f
		}
		if high < low || (high == low && (n.low.open || n.high.open)) {
			return none, nil
		}
		m.markFloatRange(c, among, low, high, n.low.open, n.high.open)
	} else {
		low, high := c.base, int64(math.MaxInt64)
		if n.low.set {
			v := n.low.value.i
			if n.low.open {
				if v == math.MaxInt64 {
					return none, nil
				}
				v++
			}
			low = max(low, v)
		}
		if n.high.set {
			high = n.high.value.i
			if n.high.open {
				if high == math.MinInt64 {
					return none, nil
				}
				high--
			}
		}
		if high < low {
			return none, nil
		}
		m.markRange(c, among, uint64(low)-uint64(c.base), uint64(high)-uint64(low))
	}
	return m.marked(fd), nil
}

// oneOf finds the documents in among with one of n's numbers, by reading the value of
// each.
func (m *matcher) oneOf(n *filterNode, among *goaring.Bitmap) (*goaring.Bitmap, error) {
	fd, err := m.ix.use(n.field.spec())
	if err != nil {
		return nil, err
	}
	if n.err != nil {
		return nil, fieldError(fd, n.err)
	}
	c := fd.column
	wanted := make([]uint64, 0, len(n.numbers)) // as the column has them
	for _, x := range n.numbers {
		if c.kind == float64Kind {
			wanted = append(wanted, math.Float64bits(x.f))
		} else if x.i >= c.base {
			wanted = append(wanted, uint64(x.i)-uint64(c.base))
		}
	}
	if len(wanted) == 0 {
		return none, nil
	}
	slices.Sort(wanted)
	wanted = slices.Compact(wanted)
	m.clearBits()
	first := wanted[0]
	switch span := wanted[len(wanted)-1] - first; {
	case span == uint64(len(wanted)-1):
		m.markRange(c, among, first, span)
	case span < 1<<16:
		has := make([]uint64, span/64+1)
		for _, v := range wanted {
			has[(v-first)/64] |= 1 << ((v - first) % 64)
		}
		m.mark(c, among, func(v uint64) bool {
			v -= first
			return v <= span && has[v/64]>>(v%64)&1 != 0
		})
	default:
		// A hash table, at most a quarter full. Whatever is empty holds the first number.
		shift := 62 - bits.Len(uint(len(wanted)))
		table := make([]uint64, 1<<(64-shift))
		for i := range table {
			table[i] = first
		}
		at := func(v uint64) uint64 { return (v - first) * 0x9e3779b97f4a7c15 >> shift }
		for _, v := range wanted[1:] {
			i := at(v)
			for table[i] != first {
				i = (i + 1) % uint64(len(table))
			}
			table[i] = v
		}
		m.mark(c, among, func(v uint64) bool {
			i := at(v)
			for table[i] != v && table[i] != first {
				i = (i + 1) % uint64(len(table))
			}
			return table[i] == v
		})
	}
	return m.marked(fd), nil
}

// marked returns the documents whose bits are set and that have the field.
func (m *matcher) marked(fd *fieldData) *goaring.Bitmap {
	set := m.fromBits()
	if fd.column.offsets.w == 0 && fd.present != nil {
		set = m.and(set, fd.present)
	}
	return set
}

// mark sets the bits of documents with a value that ok accepts. If the field
// has one value for each, a missing one counts as 0.
func (m *matcher) mark(c *column, among *goaring.Bitmap, ok func(uint64) bool) {
	if among != m.ix.all {
		m.each(among, func(d uint32) {
			for lo, hi := c.find(d); lo < hi; lo++ {
				if ok(c.values.at(lo)) {
					m.bits[d>>6] |= 1 << (d & 63)
					return
				}
			}
		})
		return
	}
	if c.offsets.w == 0 {
		for d := range int(m.ix.n) {
			if ok(c.values.at(d)) {
				m.bits[d>>6] |= 1 << (d & 63)
			}
		}
		return
	}
	lo := 0
	for d := range int(m.ix.n) {
		hi := int(c.offsets.at(d + 1))
		for ; lo < hi; lo++ {
			if ok(c.values.at(lo)) {
				m.bits[d>>6] |= 1 << (d & 63)
				lo = hi
				break
			}
		}
	}
}

// bulkMarkBits sets all bits in [docStart, docEnd). docStart must be a multiple of 64.
func bulkMarkBits(dst []uint64, docStart, docEnd int) {
	w := docStart >> 6
	fullEnd := docEnd >> 6
	for ; w < fullEnd; w++ {
		dst[w] = ^uint64(0)
	}
	if rem := docEnd & 63; rem != 0 {
		dst[fullEnd] |= (uint64(1) << rem) - 1
	}
}

// markFloatRange sets the bits of documents in among with a float64 value inside
// the given bounds, using 256-doc zone maps when broad and large enough.
func (m *matcher) markFloatRange(c *column, among *goaring.Bitmap, low, high float64, lowOpen, highOpen bool) {
	ok := func(v uint64) bool {
		x := math.Float64frombits(v)
		return x >= low && x <= high && (!lowOpen || x != low) && (!highOpen || x != high)
	}
	if c.totalDocs < zoneMinDocs || (among != m.ix.all && among.Count()*16 < uint64(c.totalDocs)) {
		m.mark(c, among, ok)
		return
	}
	zones := c.ensureFloatZones()
	wanted := m.bits
	n := int(m.ix.n)
	if among != m.ix.all {
		m.members = among.AppendWords(m.members[:0])
		wanted = wanted[:len(m.members)]
	}
	for b, z := range zones {
		docStart := b << zoneShift
		wStart := docStart >> 6
		if wStart >= len(wanted) {
			break
		}
		if !z.hasAny || z.max < low || (lowOpen && z.max == low) || z.min > high || (highOpen && z.min == high) {
			continue
		}
		docEnd := min(docStart+zoneSize, n)
		wEnd := min(wStart+4, len(wanted))
		if z.allPresent && (z.min > low || (!lowOpen && z.min == low)) && (z.max < high || (!highOpen && z.max == high)) {
			if among == m.ix.all {
				bulkMarkBits(wanted, docStart, docEnd)
			} else {
				copy(wanted[wStart:wEnd], m.members[wStart:wEnd])
			}
			continue
		}
		if c.offsets.w == 0 {
			raw := c.values.b
			if among == m.ix.all {
				for i := wStart; i < wEnd; i++ {
					end := min(64*(i+1), docEnd)
					var matched uint64
					for doc := 64 * i; doc < end; doc++ {
						x := math.Float64frombits(le.Uint64(raw[8*doc:]))
						if x >= low && x <= high && (!lowOpen || x != low) && (!highOpen || x != high) {
							matched |= 1 << (doc & 63)
						}
					}
					wanted[i] = matched
				}
			} else {
				for i := wStart; i < wEnd; i++ {
					var matched uint64
					for w := m.members[i]; w != 0; w &= w - 1 {
						bit := bits.TrailingZeros64(w)
						doc := 64*i + bit
						x := math.Float64frombits(le.Uint64(raw[8*doc:]))
						if x >= low && x <= high && (!lowOpen || x != low) && (!highOpen || x != high) {
							matched |= 1 << bit
						}
					}
					wanted[i] = matched
				}
			}
			continue
		}
		m.markMultiBlock(c, among, wanted, docStart, docEnd, wStart, wEnd, ok)
	}
}

func (m *matcher) markMultiBlock(c *column, among *goaring.Bitmap, wanted []uint64, docStart, docEnd, wStart, wEnd int, ok func(uint64) bool) {
	if among == m.ix.all {
		lo := int(c.offsets.at(docStart))
		for d := docStart; d < docEnd; d++ {
			hi := int(c.offsets.at(d + 1))
			for ; lo < hi; lo++ {
				if ok(c.values.at(lo)) {
					wanted[d>>6] |= 1 << (d & 63)
					lo = hi
					break
				}
			}
		}
		return
	}
	for i := wStart; i < wEnd; i++ {
		var matched uint64
		for w := m.members[i]; w != 0; w &= w - 1 {
			bit := bits.TrailingZeros64(w)
			d := 64*i + bit
			for lo, hi := c.find(uint32(d)); lo < hi; lo++ {
				if ok(c.values.at(lo)) {
					matched |= 1 << bit
					break
				}
			}
		}
		wanted[i] = matched
	}
}

// markRange is mark for a range. If the field has one value for each document, it has
// no branch that depends on the numbers.
func (m *matcher) markRange(c *column, among *goaring.Bitmap, first, span uint64) {
	if among != m.ix.all && among.Count()*16 < uint64(c.totalDocs) {
		if c.offsets.w != 0 {
			m.mark(c, among, func(v uint64) bool { return v-first <= span })
			return
		}
		wanted := m.bits
		m.each(among, func(d uint32) {
			_, out := bits.Sub64(span, c.values.at(int(d))-first, 0)
			wanted[d>>6] |= (out ^ 1) << (d & 63)
		})
		return
	}
	n := int(m.ix.n)
	if c.totalDocs < zoneMinDocs || c.kind == float64Kind {
		if c.offsets.w != 0 {
			m.mark(c, among, func(v uint64) bool { return v-first <= span })
			return
		}
		wanted := m.bits
		if among != m.ix.all {
			m.members = among.AppendWords(m.members[:0])
			wanted = wanted[:len(m.members)]
		}
		m.markRangeWords(c, among, wanted, 0, len(wanted), n, first, span)
		return
	}
	zones := c.ensureZones()
	wanted := m.bits
	if among != m.ix.all {
		m.members = among.AppendWords(m.members[:0])
		wanted = wanted[:len(m.members)]
	}
	for b, z := range zones {
		docStart := b << zoneShift
		wStart := docStart >> 6
		if wStart >= len(wanted) {
			break
		}
		if !z.hasAny || z.max < first || (z.min > first && z.min-first > span) {
			continue
		}
		docEnd := min(docStart+zoneSize, n)
		wEnd := min(wStart+4, len(wanted))
		if z.allPresent && z.min >= first && z.max-first <= span {
			if among == m.ix.all {
				bulkMarkBits(wanted, docStart, docEnd)
			} else {
				copy(wanted[wStart:wEnd], m.members[wStart:wEnd])
			}
			continue
		}
		if c.offsets.w != 0 {
			m.markMultiBlock(c, among, wanted, docStart, docEnd, wStart, wEnd, func(v uint64) bool { return v-first <= span })
			continue
		}
		m.markRangeWords(c, among, wanted, wStart, wEnd, n, first, span)
	}
}

func (m *matcher) markRangeWords(c *column, among *goaring.Bitmap, wanted []uint64, wStart, wEnd, n int, first, span uint64) {
	for i := wStart; i < wEnd; i++ {
		w := ^uint64(0)
		if among != m.ix.all {
			w = m.members[i]
		}
		if bits.OnesCount64(w) >= fewMembers && 64*i+64 <= n {
			wanted[i] = w & c.values.within(i, first, span)
			continue
		}
		for ; w != 0; w &= w - 1 {
			d := 64*i + bits.TrailingZeros64(w)
			if d >= n {
				break
			}
			_, out := bits.Sub64(span, c.values.at(d)-first, 0)
			wanted[i] |= (out ^ 1) << (d & 63)
		}
	}
}

// fewMembers is the least of 64 documents next to each other for which it is quicker to
// look at the numbers of all 64.
const fewMembers = 16

// within returns 64 bits, for the numbers from 64*i on. A bit is set if the number, less
// first, is at most span. This has no branch that depends on the numbers.
func (a array) within(i int, first, span uint64) (w uint64) {
	switch a.w {
	case 8:
		b := (*[8 * 64]byte)(a.b[8*64*i:])
		for j := 0; j < len(b); j += 32 {
			w = w>>4 | above(span, le.Uint64(b[j:j+8])-first, le.Uint64(b[j+8:j+16])-first,
				le.Uint64(b[j+16:j+24])-first, le.Uint64(b[j+24:j+32])-first)<<60
		}
	case 4:
		b := (*[4 * 64]byte)(a.b[4*64*i:])
		for j := 0; j < len(b); j += 16 {
			w = w>>4 | above(span, uint64(le.Uint32(b[j:j+4]))-first, uint64(le.Uint32(b[j+4:j+8]))-first,
				uint64(le.Uint32(b[j+8:j+12]))-first, uint64(le.Uint32(b[j+12:j+16]))-first)<<60
		}
	default:
		for j := 64 * i; j < 64*i+64; j += 4 {
			w = w>>4 | above(span, a.at(j)-first, a.at(j+1)-first, a.at(j+2)-first, a.at(j+3)-first)<<60
		}
	}
	return ^w
}

// above returns a bit for each of four numbers, which is set if the number is above most.
func above(most, a, b, c, d uint64) uint64 {
	var x, y, z, w uint64
	if a > most {
		x = 1
	}
	if b > most {
		y = 2
	}
	if c > most {
		z = 4
	}
	if d > most {
		w = 8
	}
	return x | y | z | w
}

// plain reports whether a query matches whatever is in any of its lists.
func (q Query) plain() bool {
	return q.node != nil && q.node.op == matchOp && q.node.atLeast == 1
}

// query finds what q matches, and keeps what scoring needs. Unless whole is
// set, it can return nil for a plain query, whose lists say the same.
func (m *matcher) query(q Query, whole bool) (*goaring.Bitmap, error) {
	at := len(m.states)
	m.states = append(m.states, state{lo: len(m.lists)})
	set, err := m.querySet(q, whole, at)
	if err != nil {
		return nil, err
	}
	s := &m.states[at]
	s.set, s.hi, s.next = set, len(m.lists), len(m.states)
	return set, nil
}

func (m *matcher) querySet(q Query, whole bool, at int) (*goaring.Bitmap, error) {
	n := q.node
	if n == nil {
		return m.ix.all, nil
	}
	if n.err != nil {
		return nil, n.err
	}
	switch n.op {
	case matchOp:
		fd, err := m.ix.use(n.field.spec())
		if err != nil {
			return nil, err
		}
		m.states[at].field = fd
		start := len(m.lists)
		different, err := m.words(fd, n)
		if err != nil {
			return nil, err
		}
		lists := m.lists[start:]
		switch want := n.atLeast; {
		case want == 1 && !whole:
			return nil, nil
		case want == 1:
			return m.union(nil, lists, nil, m.ix.all), nil
		case want == everyWord:
			return m.several(lists, different), nil
		default:
			return m.several(lists, want), nil
		}
	case phraseOp:
		fd, err := m.ix.use(n.field.spec())
		if err != nil {
			return nil, err
		}
		m.states[at].field = fd
		return m.phrase(fd, n)
	case anyOp:
		// The lists of plain queries are joined all at once.
		lists, sets := len(m.lists), len(m.sets)
		defer func() { m.sets = m.sets[:sets] }()
		mixed := false
		for _, k := range n.kids {
			before := len(m.lists)
			set, err := m.query(k, false)
			if err != nil {
				return nil, err
			}
			if set != nil {
				m.sets = append(m.sets, set)
				mixed = mixed || len(m.lists) > before
			}
		}
		if !mixed {
			return m.union(nil, m.lists[lists:], m.sets[sets:], m.ix.all), nil
		}
		// Some lists belong to queries that want more than one word, so take
		// only those of the plain ones.
		child := at + 1
		for _, k := range n.kids {
			s := m.states[child]
			if k.plain() {
				m.sets = append(m.sets, m.union(nil, m.lists[s.lo:s.hi], nil, m.ix.all))
			}
			child = s.next
		}
		return m.union(nil, nil, m.sets[sets:], m.ix.all), nil
	case allOp:
		out := m.ix.all
		for _, k := range n.kids {
			set, err := m.query(k, true)
			if err != nil {
				return nil, err
			}
			out = m.and(out, set)
		}
		return out, nil
	case optionalOp:
		out, err := m.query(n.kids[0], true)
		if err != nil {
			return nil, err
		}
		for _, k := range n.kids[1:] {
			if _, err := m.query(k, false); err != nil {
				return nil, err
			}
		}
		return out, nil
	case scoreOp:
		return m.filter(n.filter, m.ix.all)
	}
	return nil, fmt.Errorf("goardex: query %d", n.op)
}

// words adds a list for each different word of the text that the index has, in
// the text's order. It returns how many different words the text has.
func (m *matcher) words(fd *fieldData, n *queryNode) (different int, err error) {
	m.findTerms(n)
	for _, t := range m.terms {
		before := len(m.lists)
		if t.typing != "" || n.inside || n.fuzzy > 0 {
			err = m.listJoined(fd, n, t)
		} else {
			err = m.list(fd, t.word, t.times)
		}
		if err != nil {
			return 0, err
		}
		if len(m.lists) > before {
			m.count(t.times, &m.lists[before])
		} else {
			m.count(t.times, nil)
		}
	}
	return len(m.terms), nil
}

// findTerms puts the different words of a query's text in m.terms, and returns all
// of them.
func (m *matcher) findTerms(n *queryNode) []analysis.Token {
	m.text = append(m.text[:0], n.text...)
	m.tokens = n.analyze(n.field.analyzer, m.tokens[:0], m.text)
	m.findOwn(n)
	m.terms, m.hashes = m.terms[:0], m.hashes[:0]
	kept := m.tokens[:0]
	for _, t := range m.tokens {
		if len(t.Word) > maxWord {
			continue // the index does not have it
		}
		if len(m.own) > 0 {
			i, _ := slices.BinarySearchFunc(m.own, t.Start+1, func(o analysis.Token, at int) int { return cmp.Compare(o.End, at) })
			if i == len(m.own) || m.own[i].Start >= t.End {
				continue
			}
		}
		kept = append(kept, t)
		typed := n.text[t.Start:t.End]
		hash := hashWord(t.Word)
		if n.typing && t.End == len(n.text) {
			m.terms, m.hashes = append(m.terms, term{word: t.Word, times: 1, typing: typed, typed: typed}), append(m.hashes, hash)
			continue
		}
		i := m.term(t.Word, hash)
		if i < 0 {
			i = len(m.terms)
			m.terms, m.hashes = append(m.terms, term{word: t.Word, typed: typed}), append(m.hashes, hash)
		}
		x := &m.terms[i]
		if x.times++; n.fuzzy > 0 && x.typed != typed && !slices.Contains(x.also, typed) {
			x.also = append(x.also, typed)
		}
	}
	return kept
}

// findOwn puts in m.own where the text has words in its own language. It joins those that
// share letters, so they end in the order that they begin.
func (m *matcher) findOwn(n *queryNode) {
	m.own = m.own[:0]
	if n.own == nil {
		return
	}
	m.own = n.analyze(n.own, m.own, m.text)
	m.own = slices.DeleteFunc(m.own, func(t analysis.Token) bool { return len(t.Word) > maxWord })
	slices.SortFunc(m.own, func(a, b analysis.Token) int { return cmp.Compare(a.Start, b.Start) })
	joined := m.own[:0]
	for _, t := range m.own {
		if last := len(joined) - 1; last >= 0 && t.Start < joined[last].End {
			joined[last].End = max(joined[last].End, t.End)
		} else {
			joined = append(joined, t)
		}
	}
	m.own = joined
}

func (n *queryNode) analyze(a analysis.Analyzer, dst []analysis.Token, text []byte) []analysis.Token {
	if p, ok := a.(analysis.Phraser); ok && n.op == phraseOp {
		return p.AnalyzePhrase(dst, text)
	}
	return a.Analyze(dst, text)
}

// term returns the place of a word in m.terms, or -1.
func (m *matcher) term(word []byte, hash uint32) int {
	for i, h := range m.hashes {
		if h == hash && bytes.Equal(m.terms[i].word, word) {
			return i
		}
	}
	return -1
}

// several finds the documents in at least want of the lists.
func (m *matcher) several(lists []list, want int) *goaring.Bitmap {
	if want == 0 || want > len(lists) {
		return none
	}
	if want == 1 {
		return m.union(nil, lists, nil, m.ix.all)
	}
	if want == len(lists) {
		m.many = m.many[:0]
		for _, l := range lists {
			if l.set == nil {
				l.set = m.fromSorted(append(m.single[:0], l.doc))
			}
			m.many = append(m.many, l.set)
		}
		return goaring.AndAll(m.made.next(), m.many...)
	}
	m.seen = slices.Grow(m.seen[:0], int(m.ix.n))[:m.ix.n]
	clear(m.seen)
	m.clearBits()
	count := func(d uint32) {
		m.seen[d]++
		if m.seen[d] == uint32(want) {
			m.bits[d>>6] |= 1 << (d & 63)
		}
	}
	for _, l := range lists {
		if l.set == nil {
			count(l.doc)
			continue
		}
		for c := l.set.Cursor(); ; {
			n := c.Fill(m.batch[:])
			for _, d := range m.batch[:n] {
				count(d)
			}
			if n < len(m.batch) {
				break
			}
		}
	}
	return m.fromBits()
}
