// SPDX-License-Identifier: Apache-2.0

// Package inside shows the packages that go with goardex what is in its fields,
// values, filters and signals, which show nobody else. Package goardex sets the
// functions here.
package inside

import (
	"context"
	"io"
	"math"

	"github.com/jpg/goaring"

	"github.com/jpg/goardex/analysis"
	"github.com/jpg/goardex/internal/expr"
	"github.com/jpg/goardex/internal/globe"
	"github.com/jpg/goardex/internal/phrase"
)

// Fields returns the fields that a goardex.Field stands for: one, or one for each
// language.
var Fields func(field any) ([]Field, error)

// Declared returns the goardex.Fields that a []goardex.Field stands for, as they are now,
// whatever becomes of the slice and of what is in it.
var Declared func(fields any) (any, error)

// Values adds the parts of a []goardex.Value to dst.
var Values func(dst []Value, values any) []Value

// Stage validates one document's []goardex.Value against a checker *goardex.Builder
// without adding it, and returns its key and a deep-cloned []goardex.Value.
var Stage func(checker, values any) (key string, cloned any, err error)

// Wish returns the parts of a goardex.Filter.
var Wish func(filter any) Filter

// Looks returns what a goardex.Query looks for in texts.
var Looks func(query any) []Look

// Wordless reports whether a goardex.Query finds nothing because its texts come to no
// words, as a text of only stopwords does.
var Wordless func(query any) bool

// Signal makes a goardex.Signal, and Node returns what is in one.
var (
	Signal func(expr.Node) any
	Node   func(signal any) expr.Node
)

// FormatVersion is the version that goardex gives its files. It reads the older ones too.
var FormatVersion uint32

// Identity returns what tells a *goardex.Index of one file from every other.
var Identity func(index any) [16]byte

// Whole reports whether a *goardex.Index of one file has a key, and the sections of every
// field.
var Whole func(index any) bool

// Sound compares the contents of a *goardex.Index of one file with their checksums.
var Sound func(index any) error

// Compose makes one *goardex.Index of several, without the documents in dead. An
// entry of dead can be nil.
var Compose func(files []any, dead []*goaring.Bitmap) (any, error)

// Merge writes the documents of a *goardex.Index as one file.
var Merge func(ctx context.Context, w io.Writer, index any) error

// MostWord is the most bytes that a word can have. An index has none that is longer.
const MostWord = math.MaxUint16

// Look is what a query looks for in one text field.
type Look struct {
	Field    string // its name
	Analyzer analysis.Analyzer
	Terms    []Term
	Order    []phrase.Word // if set, Terms are the words of a phrase
	Near     uint32
}

// Term is a word that is looked for, or one like it.
type Term struct {
	Word string
	Like func(word []byte) bool // if set, whether another word will do
}

// Kind is the type of a field, with the number that files have for it.
type Kind uint8

const (
	Key Kind = iota + 1
	Text
	Keyword
	Int64
	Float64
	Time
	Bool
	Vector
	Point
	Stored
)

func (k Kind) String() string {
	return [...]string{
		Key: "key", Text: "text", Keyword: "keyword", Int64: "int64", Float64: "float64",
		Time: "time", Bool: "bool", Vector: "vector", Point: "point", Stored: "stored",
	}[k]
}

type Field struct {
	Name     string
	Kind     Kind
	Analyzer analysis.Analyzer // of a text field
}

// Value is one field of an item. True and false are the strings "true" and
// "false".
type Value struct {
	Field   Field
	Strings []string
	Numbers []Number
	Set     bool
	Err     error
}

type Op uint8

const (
	In    Op = iota // one of Values
	Range           // from Low to High
	Has
	Phrase  // Values in the order of Words, with up to Near more among them
	Box     // in Area
	Circle  // in Area, which is a circle
	AtLeast // Least of Kids; And and Or are this too. A Field here is that of the words.
	Not     // the first of Kids
)

type Filter struct {
	Op        Op
	Field     Field
	Values    []string
	Low, High Number
	Words     []phrase.Word // one for each of Values
	Near      uint32
	Area      globe.Area
	Least     int
	Kids      []Filter
	Err       error
}

// Number is a value of a number or time field, as an integer that sorts as the
// value does. Times are in milliseconds. The places of a point field are Numbers
// too, but do not sort.
type Number uint64

const signBit = 1 << 63

func OfInt(v int64) Number { return Number(v) ^ signBit }

// OfFloat takes a number that is neither NaN nor -0.
func OfFloat(v float64) Number {
	n := Number(math.Float64bits(v))
	if n&signBit != 0 {
		return ^n
	}
	return n | signBit
}

func (n Number) Int() int64 { return int64(n ^ signBit) }

func (n Number) Place() globe.Place { return globe.Unpack(uint64(n.Int())) }

func (n Number) Float() float64 {
	if n&signBit != 0 {
		return math.Float64frombits(uint64(n ^ signBit))
	}
	return math.Float64frombits(uint64(^n))
}
