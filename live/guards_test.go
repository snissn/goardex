// SPDX-License-Identifier: Apache-2.0

package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jpg/goaring"

	"github.com/jpg/goardex"
	"github.com/jpg/goardex/rank"
)

func must(t testing.TB, errs ...error) {
	t.Helper()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

func keysIn(t testing.TB, dir string) []string {
	t.Helper()
	ix, err := Read(dir)
	must(t, err)
	ids, err := id.Column(ix)
	must(t, err)
	found, err := ix.NewSearcher().Matches(t.Context(), nil, goardex.Query{}, goardex.Filter{})
	must(t, err)
	var keys []string
	for doc := range found.All() {
		key, _ := ids.At(goardex.Doc(doc))
		keys = append(keys, key)
	}
	return slices.Sorted(slices.Values(keys))
}

// A caller can use its slice of fields again, and the variables in it.
func TestFieldsOfItsOwn(t *testing.T) {
	name, city := goardex.Keyword("name"), goardex.Keyword("city")
	changing := name
	mine := []goardex.Field{id, name, &changing}
	mine[2] = city
	mine = append(mine[:1:1], &changing, city)
	dir := t.TempDir()
	w, err := Open(dir, mine...)
	must(t, err)
	must(t, w.Set(id.Value("a"), name.Value("x")), w.Commit())
	changing, mine[2] = goardex.Keyword("id"), id
	if got := w.fields[1].Name(); got != "name" {
		t.Error(got)
	}
	must(t, w.Set(id.Value("b"), name.Value("y"), city.Value("z")), w.Commit(), w.Merge(t.Context()), w.Close())
	if got := keysIn(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Error(got)
	}
	if _, err := Open(t.TempDir(), id, goardex.Multilingual("title")); err == nil {
		t.Error("a field without languages")
	}
}

// A Writer has one folder, wherever that goes.
func TestFolderMoves(t *testing.T) {
	one, two := t.TempDir(), t.TempDir()
	for _, how := range []func(string, ...goardex.Field) (*Writer, error){Open, OpenMapped} {
		t.Chdir(one)
		w, err := how("index", fields...)
		must(t, err)
		t.Chdir(two)
		other, err := how("index", fields...)
		must(t, err)
		must(t, other.Set(id.Value("important")), other.Commit(), w.Set(id.Value("other")), w.Commit())
		if runtime.GOOS != "windows" { // which refuses to move a folder that is in use
			a, b := filepath.Join(one, "index"), filepath.Join(two, "index")
			must(t, os.Rename(a, a+"2"), os.Rename(b, a), os.Rename(a+"2", b))
			must(t, w.Set(id.Value("more")), w.Merge(t.Context()))
			must(t, os.Rename(a, a+"2"), os.Rename(b, a), os.Rename(a+"2", b))
		} else {
			must(t, w.Set(id.Value("more")), w.Merge(t.Context()))
		}
		must(t, w.Close(), other.Close())
		if got := keysIn(t, filepath.Join(one, "index")); !slices.Equal(got, []string{"more", "other"}) {
			t.Error(got)
		}
		if got := keysIn(t, filepath.Join(two, "index")); !slices.Equal(got, []string{"important"}) {
			t.Error(got)
		}
	}
}

// watched is a real folder that a test hears of before each sync.
type watched struct {
	disk
	sees func() error
}

func (w *watched) sync() error { return errors.Join(w.sees(), w.disk.sync()) }

// If nobody can tell whether a commit took effect, the folder is free to open again.
func TestFreeAfterFailure(t *testing.T) {
	dir, syncs := t.TempDir(), 0
	w, err := openFolder(dir, func(d disk) folder {
		return &watched{d, func() error {
			if syncs++; syncs == 5 { // of Open three, and the second of Commit
				return errStopped
			}
			return nil
		}}
	}, fields)
	must(t, err)
	must(t, w.Set(id.Value("a")))
	if err := w.Commit(); !errors.Is(err, ErrClosed) || !errors.Is(err, errStopped) {
		t.Fatal(err)
	}
	again, err := Open(dir, fields...)
	must(t, err)
	must(t, w.Close(), again.Close())
	if got := keysIn(t, dir); !slices.Equal(got, []string{"a"}) {
		t.Error(got)
	}
}

// A Merge that is cancelled changes nothing, however late.
func TestCancelled(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	stop := false
	w, err := openFolder(dir, func(d disk) folder {
		return &watched{d, func() error {
			if stop {
				cancel()
			}
			return nil
		}}
	}, fields)
	must(t, err)
	must(t, w.Set(id.Value("a")))
	stop = true
	for range 2 { // while it writes, and before it begins
		if err := w.Merge(ctx); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if got := keysIn(t, dir); len(got) != 0 {
			t.Error(got)
		}
	}
	must(t, w.Merge(t.Context()))
	if err := w.Merge(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("with nothing to do: %v", err)
	}
	must(t, w.Close())
	if got := keysIn(t, dir); !slices.Equal(got, []string{"a"}) {
		t.Error(got)
	}
}

// patience is a context that ends once it was asked so many times.
type patience struct {
	context.Context
	left int
}

func (p *patience) Err() error {
	if p.left--; p.left < 0 {
		return context.Canceled
	}
	return nil
}

// Wherever a Merge is cancelled, the changes are still there for the next.
func TestCancelledAnywhere(t *testing.T) {
	defer func(n uint64) { mostDocs = n }(mostDocs)
	mostDocs = 4
	for left := 0; ; left++ {
		f := newFake()
		w, err := open(f, fields)
		must(t, err)
		must(t, w.Set(id.Value("a")), w.Set(id.Value("b")), w.Set(id.Value("c")), w.Commit())
		must(t, w.Set(id.Value("a")), w.Set(id.Value("d")))
		done := w.Merge(&patience{t.Context(), left})
		if done != nil {
			if !errors.Is(done, context.Canceled) {
				t.Fatal(done)
			}
			if g, err := readLast(f); err != nil || g.number != 2 {
				t.Fatal(g, err)
			}
			must(t, w.Merge(t.Context()))
		}
		if ix, err := w.Index(); err != nil || ix.Len() != 4 || ix.End() != 4 {
			t.Fatal(ix, err)
		}
		if done == nil {
			if left < 10 {
				t.Errorf("it looked only %d times", left)
			}
			return
		}
	}
}

// A copy of a Mapped cannot let go of what somebody else has.
func TestCopyOfMapped(t *testing.T) {
	f := &spoiling{fake: newFake()}
	w, err := open(f, fields)
	must(t, err)
	docs := map[string]doc{"a": {"x", "b", 1}}
	must(t, w.Set(docs["a"].values("a")...), w.Commit())
	one, err := w.Map()
	must(t, err)
	two, err := w.Map()
	must(t, err)
	again := *one
	must(t, w.Close(), one.Close(), again.Close(), new(Mapped).Close())
	if !same(t, two.Index, docs) {
		t.Error("other documents")
	}
	if must(t, two.Close()); f.open != 0 {
		t.Errorf("%d files are open", f.open)
	}
}

// Documents that are replaced or taken back before a commit take no memory, and a commit
// without changes removes what the one before replaced.
func TestNothingIsKept(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, fields...)
	must(t, err)
	must(t, w.Set(id.Value("a")), w.Commit())
	for range 5 {
		must(t, w.Set(id.Value("x")))
		if found, err := w.Remove("x"); !found || err != nil {
			t.Fatal(found, err)
		}
		if must(t, w.Commit()); len(w.pending) != 0 || len(w.pendingByKey) != 0 {
			t.Errorf("%d pending slots, %d keys are kept", len(w.pending), len(w.pendingByKey))
		}
	}
	for range 5 {
		must(t, w.Set(id.Value("x")), w.Set(id.Value("y")))
	}
	if len(w.pending) != 2 || len(w.pendingByKey) != 2 {
		t.Errorf("got %d pending slots, %d keys; want 2", len(w.pending), len(w.pendingByKey))
	}
	if found, err := w.Remove("a"); !found || err != nil {
		t.Fatal(found, err)
	}
	must(t, w.Commit())
	if names := namesIn(t, dir); len(names) != 5 {
		t.Errorf("after a commit: %v", names) // the lock, and two generations
	}
	if must(t, w.Commit()); len(namesIn(t, dir)) != 3 {
		t.Errorf("after one without changes: %v", namesIn(t, dir))
	}
	if got := keysIn(t, dir); !slices.Equal(got, []string{"x", "y"}) {
		t.Error(got)
	}
	must(t, w.Set(id.Value("z")), w.Close())
	if w.checker != nil || w.pending != nil || w.pendingByKey != nil {
		t.Error("a closed Writer keeps what was added")
	}
}

// The same documents again are the same file, which stays.
func TestSameFileAgain(t *testing.T) {
	f := &spoiling{fake: newFake()}
	w, err := open(f, fields)
	must(t, err)
	docs := map[string]doc{"a": {"x", "b", 1}, "b": {"y", "b", 2}}
	set := func() {
		for _, key := range slices.Sorted(maps.Keys(docs)) {
			must(t, w.Set(docs[key].values(key)...))
		}
		must(t, w.Commit())
	}
	set()
	first := w.last.segments[0].file
	if set(); len(w.last.segments) != 1 || w.last.segments[0].file != first {
		t.Error("the file was written again")
	}
	ix, err := w.Index()
	must(t, err)
	if !same(t, ix, docs) {
		t.Error("other documents")
	}
	if must(t, w.Close()); f.open != 0 {
		t.Errorf("%d files are open", f.open)
	}
}

// Joining files gives them new checksums, so it must look at the old ones first.
func TestMergeOfDamage(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, fields...)
	must(t, err)
	must(t, w.Set(doc{"order1234", "b", 1}.values("a")...), w.Commit())
	name := w.last.segments[0].name()
	must(t, w.Close())
	path := filepath.Join(dir, name)
	data, err := os.ReadFile(path)
	must(t, err)
	at := bytes.Index(data, []byte("order1234"))
	data[at+8]++
	must(t, os.WriteFile(path, data, 0o666))

	w, err = Open(dir, fields...)
	must(t, err)
	must(t, w.Set(id.Value("b")))
	if err := w.Merge(t.Context()); !errors.Is(err, goardex.ErrDamaged) || !strings.Contains(err.Error(), name) {
		t.Errorf("a damaged file was joined: %v", err)
	}
	must(t, w.Commit(), w.Close())
	if got := keysIn(t, dir); !slices.Equal(got, []string{"a", "b"}) {
		t.Error(got)
	}
}

// A folder's files have a key and every field, though a file alone need not.
func TestNotWhole(t *testing.T) {
	card := goardex.Stored("card")
	for name, fields := range map[string][]goardex.Field{"no key": {title, card}, "half a build": {id, card}} {
		b, err := goardex.NewBuilder(fields...)
		must(t, err)
		var main, second bytes.Buffer
		if name == "no key" {
			_, err = b.WriteTo(&main)
		} else {
			err = b.WriteSplit(&main, &second, card)
		}
		must(t, err)
		ix, err := goardex.Open(main.Bytes())
		must(t, err)
		g := newGeneration(1, []*segment{{ix: ix, file: newContents(main.Bytes(), nil)}})
		data, err := g.encode()
		must(t, err)
		f := newFake()
		must(t, f.write(g.segments[0].name(), main.Bytes()), f.write(generationName(1), data))
		if _, err := readLast(f); !errors.Is(err, goardex.ErrDamaged) || !strings.Contains(err.Error(), g.segments[0].name()) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Deleted documents have numbers until their file is written again. If there are too many
// with them, those files are.
func TestTooManyDocuments(t *testing.T) {
	defer func(n uint64) { mostDocs = n }(mostDocs)
	mostDocs = 5
	f := newFake()
	w, err := open(f, fields)
	must(t, err)
	docs := map[string]doc{}
	set := func(key string, price int64) {
		docs[key] = doc{"x", "b", price}
		must(t, w.Set(docs[key].values(key)...))
	}
	for i := range 5 {
		set(fmt.Sprint(i), 0)
	}
	must(t, w.Commit())
	for i := range 5 {
		set(fmt.Sprint(i), 1)
		must(t, w.Commit())
		if n := w.last.docs(); n > 5 {
			t.Errorf("%d numbers", n)
		}
	}
	ix, err := w.Index()
	must(t, err)
	if !same(t, ix, docs) {
		t.Error("other documents")
	}

	must(t, w.Set(id.Value("one more")))
	if err := w.Commit(); err == nil || !strings.Contains(err.Error(), "too many documents") {
		t.Error(err)
	}
	if found, err := w.Remove("0"); !found || err != nil {
		t.Fatal(found, err)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if err := w.Merge(stopped); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	must(t, w.Commit())
}

func TestLastNumber(t *testing.T) {
	f := newFake()
	w, err := open(f, fields)
	must(t, err)
	must(t, w.Set(id.Value("a")), w.put(t.Context(), math.MaxUint64, w.last.segments))
	if err := w.Commit(); err == nil {
		t.Error("a commit that no reader would find")
	}
	if g, err := readLast(f); err != nil || g.number != math.MaxUint64 {
		t.Error(g, err)
	}
}

// Only documents that are not deleted can have too many values to sort by.
func TestSeveralValuesDeleted(t *testing.T) {
	w, err := open(newFake(), fields)
	must(t, err)
	must(t, w.Set(id.Value("a"), price.Value(1), brand.Value("x")), w.Set(id.Value("b"), price.Value(2, 3), brand.Value("x", "y")),
		w.Set(id.Value("c"), price.Value(4, 5)), w.Set(id.Value("d")), w.Commit())
	requests := []goardex.Request{
		{Sort: []goardex.Order{price.Ascending()}, Limit: 5},
		{Sort: []goardex.Order{brand.Ascending()}, Limit: 5},
		{Rank: rank.Gauss(price, 1, 5), Limit: 5},
	}
	for left, key := range []string{"c", "b", ""} {
		ix, err := w.Index()
		must(t, err)
		for i, r := range requests {
			_, err := ix.Search(t.Context(), r)
			if several := left == 0 || left == 1; several != (err != nil) {
				t.Errorf("request %d before %q is gone: %v", i, key, err)
			}
		}
		if key != "" {
			if found, err := w.Remove(key); !found || err != nil {
				t.Fatal(found, err)
			}
			must(t, w.Commit())
		}
	}
}

// Nothing is rounded because an older file, without vectors, was to have them in 16 bits.
func TestCompactWithoutVectors(t *testing.T) {
	f, meaning := newFake(), goardex.Vector("meaning", 2)
	exact := []float32{1, 0.37775642}
	w, err := open(f, []goardex.Field{id, meaning.Compact()})
	must(t, err)
	must(t, w.Set(id.Value("a")), w.Commit())
	if w, err = open(f, []goardex.Field{id, meaning}); err != nil {
		t.Fatal(err)
	}
	must(t, w.Set(id.Value("b"), meaning.Value(exact)), w.Commit(), w.Merge(t.Context()))
	ix, err := w.Index()
	must(t, err)
	at, err := ix.Lookup("b")
	must(t, err)
	vectors, err := meaning.Column(ix)
	must(t, err)
	if got, ok := vectors.At(at); !ok || !slices.Equal(got, exact) {
		t.Error(got)
	}
}

func TestNoFolder(t *testing.T) {
	if err := makeFolder(filepath.Join(t.TempDir(), "no\x00name")); err == nil {
		t.Error("a name that cannot be")
	}
	if _, err := OpenMapped(filepath.Join(t.TempDir(), "no\x00name"), fields...); err == nil {
		t.Error("a name that cannot be")
	}
	f := newFake()
	w, err := open(f, fields)
	must(t, err)
	f.steps = 0
	if err := w.Commit(); !errors.Is(err, errStopped) || errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a commit without changes: %v", err)
	}
}

// A generation whose checksum is right can still say what is not so.
func TestWrongGeneration(t *testing.T) {
	f := newFake()
	w, err := open(f, fields)
	must(t, err)
	for i := range 4 {
		must(t, w.Set(id.Value(fmt.Sprint(i))))
	}
	must(t, w.Commit())
	name, segment, good := generationName(w.last.number), w.last.segments[0].name(), f.now[generationName(w.last.number)]
	deleted := func(count uint32, docs ...uint32) func(b []byte) []byte {
		return func(b []byte) []byte {
			set, err := goaring.Of(docs...).AppendBinary(nil)
			must(t, err)
			le.PutUint32(b[headerSize+28:], count)
			le.PutUint64(b[headerSize+32:], uint64(len(set)))
			return append(b, set...)
		}
	}
	for what, change := range map[string]func(b []byte) []byte{
		"": func(b []byte) []byte { return b },
		"another file": func(b []byte) []byte {
			b[headerSize] ^= 1
			f.now[fmt.Sprintf("%x%s", b[headerSize:headerSize+16], segmentEnd)] = f.now[segment]
			return b
		},
		"another size":               func(b []byte) []byte { b[headerSize+16] ^= 1; return b },
		"a document more":            func(b []byte) []byte { b[headerSize+24]++; return b },
		"a document less":            func(b []byte) []byte { b[headerSize+24]--; return b },
		"a later number":             func(b []byte) []byte { b[16]++; return b },
		"an earlier number":          func(b []byte) []byte { b[16]--; return b },
		"a document after the last":  deleted(1, 4),
		"more documents than it has": deleted(1, 1, 2),
		"fewer documents":            deleted(2, 1),
		"every document":             deleted(4, 0, 1, 2, 3),
	} {
		b := change(bytes.Clone(good))
		le.PutUint64(b[24:], uint64(len(b)))
		le.PutUint32(b[32:], checksum(b))
		f.now[name] = b
		if _, err := readLast(f); errors.Is(err, goardex.ErrDamaged) != (what != "") || what == "" && err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}

	// Together the files can have as many documents as there are numbers for them.
	for last, want := range map[uint32]bool{math.MaxUint32 - 1<<31: true, math.MaxUint32 - 1<<31 + 1: false} {
		b := append(bytes.Clone(good), good[headerSize:]...)
		le.PutUint32(b[12:], 2)
		le.PutUint32(b[headerSize+24:], 1<<31)
		le.PutUint32(b[headerSize+rowSize+24:], last)
		le.PutUint64(b[24:], uint64(len(b)))
		le.PutUint32(b[32:], checksum(b))
		if _, err := decode(b, w.last.number); (err == nil) != want || err != nil && !errors.Is(err, goardex.ErrDamaged) {
			t.Errorf("%d documents: %v", uint64(1<<31)+uint64(last), err)
		}
	}
}

// Eight files of similar size become one.
func TestJoined(t *testing.T) {
	w, err := open(newFake(), fields)
	must(t, err)
	for i := range 64 {
		must(t, w.Set(id.Value(fmt.Sprint(i))), w.Commit())
		if got, want := len(w.last.segments), (i+1)/8+(i+1)%8; i < 63 && got != want || i == 63 && got != 1 {
			t.Errorf("after %d commits there are %d files, not %d", i+1, got, want)
		}
	}
}
