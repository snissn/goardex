// SPDX-License-Identifier: Apache-2.0

package goardex

import (
	"cmp"
	"errors"
	"iter"
	"math"
	"sync"

	"github.com/jpg/goaring"
)

// Column holds one field's values, by document. The first Column of a field of strings
// takes a pass over its words, to check them. After that, one is quick to open.
//
// Vectors stored in 32 bits, and stored bytes, point into the index's data. Strings,
// and vectors stored in 16 bits, do not: each is copied out when it is read. A program
// that reads the same strings very often can keep them itself.
type Column[T any] struct {
	docs  uint32
	find  func(doc uint32) (lo, hi int)
	value func(i int) T
	parts []columnPart[T] // of an index of several files, in place of the others
}

type columnPart[T any] struct {
	ix *Index
	Column[T]
}

// At returns a document's value, or its smallest if there are several, and
// whether it has one.
func (c Column[T]) At(doc Doc) (value T, ok bool) {
	c, doc = c.part(doc)
	if uint32(doc) >= c.docs {
		return value, false
	}
	lo, hi := c.find(uint32(doc))
	if lo == hi {
		return value, false
	}
	return c.value(lo), true
}

// All returns a document's values, smallest first.
func (c Column[T]) All(doc Doc) iter.Seq[T] {
	c, doc = c.part(doc)
	return func(yield func(T) bool) {
		if uint32(doc) >= c.docs {
			return
		}
		for i, hi := c.find(uint32(doc)); i < hi; i++ {
			if !yield(c.value(i)) {
				return
			}
		}
	}
}

// column is a field's Column section.
type column struct {
	kind      kind
	base      int64
	docs      uint32
	totalDocs uint32
	offsets   array // width 0 if no document has several values
	values    array
	present   *goaring.Bitmap
	words     uint32 // keyword and key: how many there are

	once sync.Once
	err  error

	reading  sync.Once // of every word, before a Column of strings
	wordsErr error

	zonesOnce sync.Once
	zones     []zone
	fzones    []fzone
}

const (
	zoneShift   = 8
	zoneSize    = 1 << zoneShift // 256
	zoneMinDocs = 512
)

type zone struct {
	min, max   uint64
	hasAny     bool
	allPresent bool
}

type fzone struct {
	min, max   float64
	hasAny     bool
	allPresent bool
}

// ensureZones lazily computes per-256-doc raw uint64 min/max zone maps.
func (c *column) ensureZones() []zone {
	c.zonesOnce.Do(func() {
		n := int(c.totalDocs)
		numBlocks := (n + zoneSize - 1) / zoneSize
		zones := make([]zone, numBlocks)
		for b := range numBlocks {
			docStart := b * zoneSize
			docEnd := min(docStart+zoneSize, n)
			z := zone{allPresent: true}
			if c.offsets.w == 0 {
				for doc := docStart; doc < docEnd; doc++ {
					v := c.values.at(doc)
					// A missing value in a single-valued column is stored as 0.
					if c.present != nil && v == 0 && !c.present.Contains(uint32(doc)) {
						z.allPresent = false
						continue
					}
					if !z.hasAny {
						z.min, z.max, z.hasAny = v, v, true
					} else if v < z.min {
						z.min = v
					} else if v > z.max {
						z.max = v
					}
				}
			} else {
				lo := int(c.offsets.at(docStart))
				for doc := docStart; doc < docEnd; doc++ {
					hi := int(c.offsets.at(doc + 1))
					if lo == hi {
						z.allPresent = false
						continue
					}
					for ; lo < hi; lo++ {
						v := c.values.at(lo)
						if !z.hasAny {
							z.min, z.max, z.hasAny = v, v, true
						} else if v < z.min {
							z.min = v
						} else if v > z.max {
							z.max = v
						}
					}
				}
			}
			zones[b] = z
		}
		c.zones = zones
	})
	return c.zones
}

// ensureFloatZones lazily computes per-256-doc float64 min/max zone maps.
func (c *column) ensureFloatZones() []fzone {
	c.zonesOnce.Do(func() {
		n := int(c.totalDocs)
		numBlocks := (n + zoneSize - 1) / zoneSize
		zones := make([]fzone, numBlocks)
		for b := range numBlocks {
			docStart := b * zoneSize
			docEnd := min(docStart+zoneSize, n)
			z := fzone{allPresent: true}
			if c.offsets.w == 0 {
				for doc := docStart; doc < docEnd; doc++ {
					raw := c.values.at(doc)
					// A missing value in a single-valued column is stored as 0 (+0.0).
					if c.present != nil && raw == 0 && !c.present.Contains(uint32(doc)) {
						z.allPresent = false
						continue
					}
					v := math.Float64frombits(raw)
					if !z.hasAny {
						z.min, z.max, z.hasAny = v, v, true
					} else if v < z.min {
						z.min = v
					} else if v > z.max {
						z.max = v
					}
				}
			} else {
				lo := int(c.offsets.at(docStart))
				for doc := docStart; doc < docEnd; doc++ {
					hi := int(c.offsets.at(doc + 1))
					if lo == hi {
						z.allPresent = false
						continue
					}
					for ; lo < hi; lo++ {
						v := math.Float64frombits(c.values.at(lo))
						if !z.hasAny {
							z.min, z.max, z.hasAny = v, v, true
						} else if v < z.min {
							z.min = v
						} else if v > z.max {
							z.max = v
						}
					}
				}
			}
			zones[b] = z
		}
		c.fzones = zones
	})
	return c.fzones
}

func openColumn(data []byte, k kind, n uint32) (*column, error) {
	if len(data) < columnHeader {
		return nil, damaged("column is cut short")
	}
	count := le.Uint64(data)
	c := &column{kind: k, base: int64(le.Uint64(data[8:])), docs: le.Uint32(data[16:]), totalDocs: n}
	w, o := data[20], data[21]
	if w > 8 || w&(w-1) != 0 || o != 0 && o != 4 && o != 8 || k.wide() && w != 8 ||
		k == boolKind && w > 1 || (k == keyKind || k == keywordKind) && w > 4 ||
		(k == keyKind || k == boolKind) && o != 0 || o == 0 && count != uint64(n) {
		return nil, damaged("column with widths %d and %d", w, o)
	}
	rest, ok := data[columnHeader:], false
	if o != 0 {
		if c.offsets, rest, ok = takeArray(rest, uint64(n)+1, o); !ok {
			return nil, damaged("column offsets are cut short")
		}
		gap := alignUp(len(data)-len(rest), 8) - (len(data) - len(rest))
		if gap > len(rest) {
			return nil, damaged("column is cut short")
		}
		rest = rest[gap:]
		last := uint64(0)
		for i := range int(n) + 1 {
			at := c.offsets.at(i)
			if at < last || i == 0 && at != 0 {
				return nil, damaged("column offset %d", i)
			}
			last = at
		}
		if last != count {
			return nil, damaged("column of %d values, not %d", count, last)
		}
	}
	if c.values, rest, ok = takeArray(rest, count, w); !ok {
		return nil, damaged("column values are cut short")
	}
	var err error
	c.present, err = openPresent(rest, c.docs, n)
	return c, err
}

// ready checks, once, that every word's number is one that exists.
func (c *column) ready() error {
	c.once.Do(func() {
		if c.kind != keyKind && c.kind != keywordKind {
			return
		}
		count := 0
		if c.values.w > 0 {
			count = len(c.values.b) / int(c.values.w)
		}
		for i := range count {
			if v := c.values.at(i); v >= uint64(c.words) && (v != 0 || c.docs != 0) {
				c.err = damaged("word %d of %d", v, c.words)
				return
			}
		}
		// With offsets there can be values though no document should have any.
		some := c.docs > 0 || c.offsets.w != 0 && c.offsets.at(len(c.offsets.b)/int(c.offsets.w)-1) > 0
		if some && c.words == 0 {
			c.err = damaged("documents but no words")
		}
	})
	return c.err
}

// find returns where a document's values are.
func (c *column) find(doc uint32) (lo, hi int) {
	if c.offsets.w != 0 {
		return int(c.offsets.at(int(doc))), int(c.offsets.at(int(doc) + 1))
	}
	// A missing value is stored as 0, so anything else is there.
	if c.present != nil && c.values.at(int(doc)) == 0 && !c.present.Contains(doc) {
		return 0, 0
	}
	return int(doc), int(doc) + 1
}

var errSeveral = errors.New("goardex: field has several values; choose one with Smallest or Largest")

// single returns an error if a search cannot take one value from a document.
func (fd *fieldData) single(p pick) error {
	if fd.several && p == pickOnly {
		return errSeveral
	}
	return fd.column.ready()
}

// anySeveral reports whether some document that is not in dead has several values. The
// column has offsets.
func (c *column) anySeveral(dead *goaring.Bitmap) bool {
	n := len(c.offsets.b)/int(c.offsets.w) - 1
	more := int64(c.offsets.at(n)) - int64(c.docs) // values, besides each document's first
	for d := range dead.All() {
		lo, hi := c.find(d)
		more -= int64(max(hi-lo-1, 0))
	}
	return more != 0
}

// one returns a document's chosen value, as it is stored.
func (c *column) one(doc uint32, p pick) (uint64, bool) {
	lo, hi := c.find(doc)
	if lo == hi {
		return 0, false
	}
	if p == pickLargest {
		lo = hi - 1
	}
	return c.values.at(lo), true
}

// number turns a stored value into the one that was added.
func (c *column) number(v uint64) number {
	if c.kind == float64Kind {
		return number{f: math.Float64frombits(v)}
	}
	return number{i: int64(uint64(c.base) + v)}
}

// compare puts two stored values in order.
func (c *column) compare(a, b uint64) int {
	if c.kind.wide() {
		return c.kind.compare(c.number(a), c.number(b))
	}
	return cmp.Compare(a, b)
}

// wide reports whether values of this kind are kept whole, in 8 bytes.
func (k kind) wide() bool { return k == float64Kind || k == pointKind }

func (k kind) compare(a, b number) int {
	switch k {
	case float64Kind:
		return cmp.Compare(a.f, b.f)
	case pointKind:
		p, q := a.place(), b.place()
		return cmp.Or(cmp.Compare(p.Lat, q.Lat), cmp.Compare(p.Lon, q.Lon))
	}
	return cmp.Compare(a.i, b.i)
}

func numberColumn[T any](ix *Index, f Field, value func(number) T) (Column[T], error) {
	if ix.segments != nil {
		return joinColumns(ix, func(s *Index) (Column[T], error) { return numberColumn(s, f, value) })
	}
	fd, err := ix.use(f.spec())
	if err != nil {
		return Column[T]{}, err
	}
	c := fd.column
	return Column[T]{docs: ix.n, find: c.find, value: func(i int) T { return value(c.number(c.values.at(i))) }}, nil
}

// stringColumn reads strings out of the file as they are asked for. At cannot return an
// error, so every word is read once here. The file remembers that, also for a later
// generation that has it too.
func stringColumn(ix *Index, f Field) (Column[string], error) {
	if ix.segments != nil {
		return joinColumns(ix, func(s *Index) (Column[string], error) { return stringColumn(s, f) })
	}
	fd, err := ix.use(f.spec())
	if err != nil {
		return Column[string]{}, err
	}
	c, w := fd.column, fd.words
	if err := c.ready(); err != nil {
		return Column[string]{}, fieldError(fd, err)
	}
	c.reading.Do(func() { c.wordsErr = w.each(func(*entry) error { return nil }) })
	if c.wordsErr != nil {
		return Column[string]{}, fieldError(fd, c.wordsErr)
	}
	return Column[string]{docs: ix.n, find: c.find, value: func(i int) string { return w.text(uint32(c.values.at(i))) }}, nil
}

// stored is a field's Stored section.
type stored struct {
	offsets array
	data    []byte
}

func openStored(data []byte, n uint32) (s *stored, docs uint32, present *goaring.Bitmap, err error) {
	if len(data) < storedHeader || data[4] != 4 && data[4] != 8 {
		return nil, 0, nil, damaged("stored values")
	}
	docs = le.Uint32(data)
	offsets, rest, ok := takeArray(data[storedHeader:], uint64(n)+1, data[4])
	if !ok {
		return nil, 0, nil, damaged("stored offsets are cut short")
	}
	last := uint64(0)
	for i := range int(n) + 1 {
		at := offsets.at(i)
		if at < last || i == 0 && at != 0 {
			return nil, 0, nil, damaged("stored offset %d", i)
		}
		last = at
	}
	if last > uint64(len(rest)) {
		return nil, 0, nil, damaged("stored values are cut short")
	}
	present, err = openPresent(rest[last:], docs, n)
	return &stored{offsets, rest[:last]}, docs, present, err
}

func (s *stored) read(i int) []byte {
	lo, hi := s.offsets.at(i), s.offsets.at(i+1)
	return s.data[lo:hi:hi]
}
