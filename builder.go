// SPDX-License-Identifier: Apache-2.0

package goardex

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/jpg/goardex/analysis"
	"github.com/jpg/goardex/internal/inside"
	"github.com/jpg/goardex/internal/phrase"
)

func init() {
	inside.Stage = func(checker, values any) (string, any, error) {
		return checker.(*Builder).stage(values.([]Value))
	}
}

// Builder collects documents and writes them as an index. It keeps them in
// memory until then, with their words in about the space that the index takes.
//
// It is for one goroutine. Others can read files and prepare documents for it.
//
// Go lets a program's memory grow to twice what is in use before it collects garbage. A
// Builder makes little garbage, in blocks that take no time to look through. So for a
// large index, debug.SetGCPercent(25) saves a third of the memory and costs next to nothing.
type Builder struct {
	fields []*fieldBuilder
	byName map[string]*fieldBuilder
	key    *fieldBuilder
	n      uint32
	tries  uint64 // how many documents Add was given, those it refused too
	tokens []analysis.Token
	text   []byte // the texts of the document being added, which words are slices of
	word   []byte
	recent recent
	places []byte // a word's positions in a document, for its list

	mostWords uint64 // in one field of a document; tests change it
}

// fieldBuilder holds one field of every document.
type fieldBuilder struct {
	spec
	number  int
	try     uint64 // the last try with a value for this field
	present []uint32

	// Text, keyword and key: each different word, and where it is.
	lists   lists
	lengths []uint32 // text: words in each document

	// Text: the words of the document being added.
	added []added
	spots []spot // where the words are, if the field keeps positions

	// Keyword, key and numbers: each document's values, up to its end.
	ends    []uint64
	values  []uint32
	numbers []number

	vectors []float32
	bytes   []byte

	// In place of vectors, if halves is set: ones that a file has in 16 bits.
	halves bool
	half   []uint16
	scales []float32
}

type added struct {
	word  []byte
	hash  uint32
	id    uint32 // its number in the field
	fresh bool   // whether it is new there, and has no number yet
	count uint32

	first, last int    // its spots
	at          uint64 // the position of the last
}

// spot is one place of a word in the document being added.
type spot struct {
	gap  uint32 // from the word's spot before it
	next int    // the word's next spot
}

// maxDocs is the most documents that an index can have.
const maxDocs = math.MaxUint32

var errFullIndex = errors.New("goardex: too many documents")

// NewBuilder makes a Builder for documents with these fields. It returns an
// error if two share a name, or if there is more than one key.
func NewBuilder(fields ...Field) (*Builder, error) {
	fields, err := single(fields)
	if err != nil {
		return nil, err
	}
	if len(fields) > maxFields {
		return nil, fmt.Errorf("goardex: %d fields; at most %d", len(fields), maxFields)
	}
	b := &Builder{byName: make(map[string]*fieldBuilder, len(fields)), mostWords: math.MaxUint32}
	for i, field := range fields {
		f := &fieldBuilder{spec: field.spec(), number: i}
		if err := f.valid(); err != nil {
			return nil, fmt.Errorf("goardex: field %q: %w", f.name, err)
		}
		if b.byName[f.name] != nil {
			return nil, fmt.Errorf("goardex: two fields are called %q", f.name)
		}
		if f.kind == keyKind {
			if b.key != nil {
				return nil, fmt.Errorf("goardex: two keys, %q and %q", b.key.name, f.name)
			}
			b.key = f
		}
		f.lists.places = f.kind == textKind && f.places
		b.byName[f.name] = f
		b.fields = append(b.fields, f)
	}
	return b, nil
}

func (s *spec) valid() error {
	switch {
	case s.kind.sections() == nil:
		return errors.New("not declared")
	case !validName(s.name):
		return errors.New("a name is 1 to 255 bytes of UTF-8")
	case s.kind == textKind && s.analyzer == nil:
		return errors.New("no analyser")
	case s.kind == textKind && !validName(s.analyzer.Name()):
		return errors.New("an analyser's name is 1 to 255 bytes of UTF-8")
	case s.kind == vectorKind && (s.dims < 1 || s.dims > math.MaxUint16):
		return fmt.Errorf("%d dimensions; from 1 to %d", s.dims, math.MaxUint16)
	}
	return nil
}

func validName(s string) bool { return s != "" && len(s) <= 255 && utf8.ValidString(s) }

// Add adds a document. It copies what it keeps. A field that is left out, or
// has no values, is missing from the document. If Add returns an error, the
// document was not added and the Builder can still be used.
func (b *Builder) Add(values ...Value) error {
	if b.n == maxDocs {
		return errFullIndex
	}
	if err := b.validate(values); err != nil {
		return err
	}
	for _, v := range values {
		if v.set {
			b.add(b.byName[v.spec.name], v)
		}
	}
	b.n++
	for _, f := range b.fields {
		switch f.kind {
		case textKind:
			if len(f.lengths) < int(b.n) {
				f.lengths = append(f.lengths, 0)
			}
		case keyKind, keywordKind:
			f.ends = append(f.ends, uint64(len(f.values)))
		case int64Kind, float64Kind, timeKind, boolKind, pointKind:
			f.ends = append(f.ends, uint64(len(f.numbers)))
		case storedKind:
			f.ends = append(f.ends, uint64(len(f.bytes)))
		}
	}
	return nil
}

// validate checks one document's values, leaving text words in f.added.
func (b *Builder) validate(values []Value) error {
	if b.key != nil && !slices.ContainsFunc(values, func(v Value) bool { return v.spec.name == b.key.name }) {
		return fmt.Errorf("goardex: document %d has no key", b.n)
	}
	b.tries++
	b.text = b.text[:0]
	for _, v := range values {
		f := b.byName[v.spec.name]
		err := v.err
		if err == nil {
			err = b.check(f, v)
		}
		if err == nil && f.try == b.tries {
			err = errors.New("given twice")
		}
		if err != nil {
			return fmt.Errorf("goardex: document %d, field %q: %w", b.n, v.spec.name, err)
		}
		f.try = b.tries
	}
	return nil
}

// stage validates one document without adding it, and returns its key and a deep copy
// of its values.
func (b *Builder) stage(values []Value) (string, []Value, error) {
	if err := b.validate(values); err != nil {
		return "", nil, err
	}
	key := ""
	cloned := make([]Value, len(values))
	for i, v := range values {
		if v.spec.kind == keyKind {
			key = v.strings[0]
		}
		cloned[i] = v.clone()
	}
	return key, cloned, nil
}

func (v Value) clone() Value {
	v.strings = slices.Clone(v.strings)
	v.numbers = slices.Clone(v.numbers)
	v.vector = slices.Clone(v.vector)
	v.bytes = bytes.Clone(v.bytes)
	return v
}

// check finds whatever could stop a value from being added, and leaves a
// text's words in f.added.
func (b *Builder) check(f *fieldBuilder, v Value) error {
	if f == nil {
		return ErrField
	}
	if err := f.spec.same(v.spec); err != nil {
		return err
	}
	switch f.kind {
	case keyKind, keywordKind:
		size := 0
		for _, s := range v.strings {
			if len(s) > maxWord {
				return fmt.Errorf("a value of %d bytes; at most %d", len(s), maxWord)
			}
			size += len(s)
		}
		if f.lists.full(len(v.strings), 0, size) {
			return errFull
		}
		if f.kind == keyKind {
			b.word = append(b.word[:0], v.strings[0]...)
			if _, ok := f.lists.find(b.word, hashWord(b.word)); ok {
				return fmt.Errorf("another document has the key %q", v.strings[0])
			}
		}
	case textKind:
		return b.analyze(f, v.strings)
	case vectorKind:
		if v.set {
			return checkVector(v.vector, f.dims)
		}
	}
	return nil
}

func (b *Builder) analyze(f *fieldBuilder, texts []string) error {
	f.added = f.added[:0]
	f.spots = f.spots[:0]
	b.recent.reset()
	total := 0
	start, end := uint64(0), uint64(0) // of the positions of a text
	for _, text := range texts {
		from := len(b.text)
		b.text = append(b.text, text...)
		b.tokens = f.analyzer.Analyze(b.tokens[:0], b.text[from:len(b.text):len(b.text)])
		total += len(b.tokens)
		if uint64(total) > b.mostWords {
			return errors.New("too many words")
		}
		b.recent.fit(len(f.added)+len(b.tokens), f.added)
		for _, t := range b.tokens {
			if len(t.Word) == 0 {
				return errors.New("the analyser gave an empty word")
			}
			if len(t.Word) > maxWord {
				continue // see TextField
			}
			var i int
			i, f.added = b.recent.find(t.Word, f.added)
			f.added[i].count++
			if f.places {
				at := start + uint64(t.Position)
				if err := f.spot(&f.added[i], at, t.Position); err != nil {
					return err
				}
				end = max(end, at)
			}
		}
		if len(f.spots) > 0 {
			start = end + phrase.Between
		}
	}
	size := f.lists.findAll(f.added)
	if f.lists.full(len(f.added), binary.MaxVarintLen32*len(f.spots), size) {
		return errFull
	}
	return nil
}

// spot records where a word is.
func (f *fieldBuilder) spot(a *added, at uint64, position int) error {
	if position < 0 || at > math.MaxUint32 {
		return fmt.Errorf("the analyser gave a word the position %d", position)
	}
	s, n := spot{gap: uint32(at)}, len(f.spots)
	if a.count == 1 {
		a.first = n
	} else {
		if at <= a.at {
			return errors.New("the analyser gave a word the same position twice, or went back")
		}
		s.gap = uint32(at - a.at)
		f.spots[a.last].next = n
	}
	a.last, a.at = n, at
	f.spots = append(f.spots, s)
	return nil
}

func (b *Builder) add(f *fieldBuilder, v Value) {
	doc := b.n
	f.present = append(f.present, doc)
	switch f.kind {
	case keyKind, keywordKind:
		for _, s := range v.strings {
			b.word = append(b.word[:0], s...)
			id := f.id(b.word)
			if l := &f.lists.words[id]; l.n > 0 && l.last == doc {
				continue // given twice
			}
			f.values = append(f.values, id)
			f.lists.put(id, doc, 1, nil)
		}
	case textKind:
		length := uint32(0)
		for i := range f.added {
			a := &f.added[i]
			if a.fresh {
				a.id = f.lists.add(a.word, a.hash)
			}
			b.places = b.places[:0]
			for i, left := a.first, a.count; f.places && left > 0; left-- {
				b.places = binary.AppendUvarint(b.places, uint64(f.spots[i].gap))
				i = f.spots[i].next
			}
			f.lists.put(a.id, doc, a.count, b.places)
			length += a.count
		}
		f.lengths = append(f.lengths, make([]uint32, int(doc)-len(f.lengths))...)
		f.lengths = append(f.lengths, length)
	case int64Kind, float64Kind, timeKind, boolKind, pointKind:
		start := len(f.numbers)
		f.numbers = append(f.numbers, v.numbers...)
		own := f.numbers[start:]
		slices.SortFunc(own, f.kind.compare)
		f.numbers = f.numbers[:start+len(slices.Compact(own))]
	case vectorKind:
		f.vectors = append(f.vectors, v.vector...)
	case storedKind:
		f.bytes = append(f.bytes, v.bytes...)
	}
}

// id returns the number of a word, which may be new.
func (f *fieldBuilder) id(word []byte) uint32 {
	hash := hashWord(word)
	if id, ok := f.lists.find(word, hash); ok {
		return id
	}
	return f.lists.add(word, hash)
}

// WriteTo writes the index. The same documents, added in the same order, always
// give the same bytes.
func (b *Builder) WriteTo(w io.Writer) (int64, error) {
	sections, err := b.sections()
	if err != nil {
		return 0, err
	}
	return writeFile(w, b.n, identify(b.n, sections), sections)
}

// WriteSplit writes the index as two files, with the given fields in the
// second. A program can search the first at once and join the second later.
func (b *Builder) WriteSplit(main, second io.Writer, fields ...Field) error {
	fields, err := single(fields)
	if err != nil {
		return err
	}
	moved := map[uint16]bool{}
	for _, field := range fields {
		s := field.spec()
		f := b.byName[s.name]
		if f == nil {
			return fmt.Errorf("goardex: field %q: %w", s.name, ErrField)
		}
		if err := f.spec.same(s); err != nil {
			return fmt.Errorf("goardex: field %q: %w", s.name, err)
		}
		moved[uint16(f.number)] = true
	}
	sections, err := b.sections()
	if err != nil {
		return err
	}
	identity := identify(b.n, sections)
	var one, two []section
	for _, s := range sections {
		if s.kind == fieldsSection || !moved[s.field] {
			one = append(one, s)
		}
		if s.kind == fieldsSection || moved[s.field] {
			two = append(two, s)
		}
	}
	if _, err := writeFile(main, b.n, identity, one); err != nil {
		return err
	}
	_, err = writeFile(second, b.n, identity, two)
	return err
}
