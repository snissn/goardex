// SPDX-License-Identifier: Apache-2.0

package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jpg/goardex"
	"github.com/jpg/goardex/analysis/whitespace"
	"github.com/jpg/goardex/rank"
)

var (
	id     = goardex.Key("id")
	title  = goardex.Text("title", whitespace.Analyzer).WithPositions()
	brand  = goardex.Keyword("brand")
	price  = goardex.Int64("price")
	fields = []goardex.Field{id, title, brand, price}
)

// doc is what a document has, besides its key.
type doc struct {
	title, brand string
	price        int64
}

func (d doc) values(key string) []goardex.Value {
	return []goardex.Value{id.Value(key), title.Value(d.title), brand.Value(d.brand), price.Value(d.price)}
}

func randomDoc(r *rand.Rand) doc {
	var words []string
	for range 1 + r.IntN(6) {
		words = append(words, fmt.Sprint("w", r.IntN(1+r.IntN(30))))
	}
	return doc{strings.Join(words, " "), fmt.Sprint("b", r.IntN(5)), int64(r.IntN(20))}
}

func full(t testing.TB, docs map[string]doc) *goardex.Index {
	t.Helper()
	b, err := goardex.NewBuilder(fields...)
	for _, key := range slices.Sorted(maps.Keys(docs)) {
		err = errors.Join(err, b.Add(docs[key].values(key)...))
	}
	var out bytes.Buffer
	if _, e := b.WriteTo(&out); err != nil || e != nil {
		t.Fatal(err, e)
	}
	ix, err := goardex.Open(out.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return ix
}

// same reports whether an index has just these documents.
func same(t testing.TB, ix *goardex.Index, docs map[string]doc) bool {
	t.Helper()
	if err := ix.Verify(); err != nil {
		t.Fatal(err)
	}
	if ix.Len() != len(docs) {
		return false
	}
	brands, err1 := brand.Column(ix)
	prices, err2 := price.Column(ix)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	for key, d := range docs {
		at, err := ix.Lookup(key)
		if err != nil {
			return false
		}
		b, _ := brands.At(at)
		p, _ := prices.At(at)
		found, err := ix.NewSearcher().Matches(t.Context(), nil, title.Phrase(d.title), goardex.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		if b != d.brand || p != d.price || !found.Contains(uint32(at)) {
			return false
		}
	}
	return true
}

// alike fails unless two indexes with the same documents give the same results.
func alike(t testing.TB, r *rand.Rand, got, want *goardex.Index) {
	t.Helper()
	results := func(ix *goardex.Index, req goardex.Request) string {
		res, err := ix.Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := id.Column(ix)
		if err != nil {
			t.Fatal(err)
		}
		out := fmt.Sprint(res.Total, res.BestText, res.Tallies)
		for _, h := range res.Hits {
			key, _ := ids.At(h.Doc)
			out += fmt.Sprintf(" %s:%v:%v", key, h.Score, h.Text)
		}
		return out
	}
	for range 10 {
		req := goardex.Request{Query: title.Match(randomDoc(r).title), Limit: 1 + r.IntN(20), Tally: []goardex.Tally{brand.Tally(3)}}
		switch r.IntN(4) {
		case 0:
			req.Sort = []goardex.Order{brand.Descending(), price.Ascending()}
		case 1:
			req.Rank = rank.Sum(rank.TextOverBest(0), rank.Gauss(price, 10, 5))
		case 2:
			req.Refine = []goardex.Filter{brand.In("b1", "b2")}
		}
		if a, b := results(got, req), results(want, req); a != b {
			t.Fatalf("%+v:\n%s, want\n%s", req, a, b)
		}
	}
}

func change(t testing.TB, r *rand.Rand, w *Writer, docs map[string]doc, most, keys int) {
	t.Helper()
	for range r.IntN(most + 1) {
		key := fmt.Sprint("k", r.IntN(keys))
		_, had := docs[key]
		if r.IntN(3) == 0 {
			if found, err := w.Remove(key); err != nil || found != had {
				t.Fatalf("Remove(%s) = %v, %v", key, found, err)
			}
			delete(docs, key)
			continue
		}
		docs[key] = randomDoc(r)
		if err := w.Set(docs[key].values(key)...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestChanges(t *testing.T) {
	for seed := range uint64(8) {
		r := rand.New(rand.NewPCG(seed, 1))
		dir := filepath.Join(t.TempDir(), "index")
		w, err := Open(dir, fields...)
		if err != nil {
			t.Fatal(err)
		}
		docs := map[string]doc{}
		most, keys := []int{1, 10, 60}[r.IntN(3)], []int{3, 40, 500}[r.IntN(3)]
		segments := 0
		for step := range 60 {
			change(t, r, w, docs, most, keys)
			if r.IntN(15) == 0 { // everything
				for key := range docs {
					if _, err := w.Remove(key); err != nil {
						t.Fatal(err)
					}
				}
				clear(docs)
			}
			if r.IntN(12) == 0 {
				err = w.Merge(t.Context())
			} else {
				err = w.Commit()
			}
			if err != nil {
				t.Fatal(err)
			}
			segments = max(segments, len(w.last.segments))
			if r.IntN(8) == 0 {
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if w, err = Open(dir, fields...); err != nil {
					t.Fatal(err)
				}
			}
			got, err := Read(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !same(t, got, docs) {
				t.Fatalf("seed %d, step %d: not the documents that were committed", seed, step)
			}
			alike(t, r, got, full(t, docs))
			if own, err := w.Index(); err != nil || !same(t, own, docs) {
				t.Fatalf("seed %d, step %d: Index gives other documents, %v", seed, step, err)
			}
		}
		if segments < 2 || segments > 30 {
			t.Errorf("seed %d: up to %d segments", seed, segments)
		}
		if err := w.Merge(t.Context()); err != nil {
			t.Fatal(err)
		}
		files, err := filepath.Glob(filepath.Join(dir, w.last.segments[0].name()))
		if err != nil || len(files) != 1 || len(w.last.segments) != 1 {
			t.Fatal(files, err)
		}
		data, err := os.ReadFile(files[0])
		if err != nil {
			t.Fatal(err)
		}
		if alone, err := goardex.Open(data); err != nil || !same(t, alone, docs) {
			t.Fatal("the joined file alone has other documents", err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

var errStopped = errors.New("stopped")

// entries is what a folder's names stand for.
type entries map[string][]byte

// fake is a folder that can stop, and that forgets what was not safe.
type fake struct {
	now  entries // what programs see
	safe entries // what a power cut leaves for certain
	// Changes of names that a power cut may lose, each by itself.
	unsafe []func(entries)
	steps  int  // until it stops; it never does if negative
	once   bool // whether only one step fails, and not all that follow
	kept   bool // whether a file could not be removed
}

func newFake() *fake { return &fake{now: entries{}, safe: entries{}, steps: -1} }

func (f *fake) step() error {
	if f.steps < 0 {
		return nil
	}
	if f.steps > 0 {
		f.steps--
		return nil
	}
	if f.once {
		f.steps = -1
	}
	return errStopped
}

func (f *fake) change(c func(entries)) {
	c(f.now)
	f.unsafe = append(f.unsafe, c)
}

func (f *fake) names() ([]string, error) { return slices.Sorted(maps.Keys(f.now)), f.step() }

func (f *fake) read(name string) ([]byte, error) {
	data, ok := f.now[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return data, nil
}

func (f *fake) write(name string, data []byte) error {
	err := f.step()
	if err != nil {
		data = data[:len(data)/2]
	}
	f.change(func(e entries) { e[name] = data })
	return err
}

func (f *fake) rename(from, to string) error {
	if err := f.step(); err != nil {
		return err
	}
	data := f.now[from]
	f.change(func(e entries) { delete(e, from); e[to] = data })
	return nil
}

func (f *fake) remove(name string) error {
	if err := f.step(); err != nil {
		f.kept = true
		return err
	}
	f.change(func(e entries) { delete(e, name) })
	return nil
}

func (f *fake) sync() error {
	if err := f.step(); err != nil {
		return err
	}
	f.safe, f.unsafe = maps.Clone(f.now), nil
	return nil
}

// powerCut leaves what is safe, and any of the rest.
func (f *fake) powerCut(r *rand.Rand) {
	left := maps.Clone(f.safe)
	for _, c := range f.unsafe {
		if r.IntN(2) == 0 {
			c(left)
		}
	}
	f.now, f.safe, f.unsafe = maps.Clone(left), left, nil
}

// A program that stops at any step leaves the last commit or the one before.
func TestStops(t *testing.T) {
	stops, after := 0, 0
	for seed := range uint64(300) {
		r := rand.New(rand.NewPCG(seed, 2))
		f := newFake()
		f.steps = r.IntN(60)
		at := either(f, seed%2 == 1)
		docs := map[string]doc{}
		before := map[string]doc{}
		w, err := open(at, fields)
		for err == nil {
			before = maps.Clone(docs)
			change(t, r, w, docs, 6, 12)
			if r.IntN(6) == 0 {
				err = w.Merge(t.Context())
			} else {
				err = w.Commit()
			}
			if err != nil {
				break
			}
			before = maps.Clone(docs)
		}
		if !errors.Is(err, errStopped) {
			t.Fatal(err)
		}
		stops++
		for range 3 { // a second stop, right after the first, must not hurt either
			if r.IntN(3) > 0 {
				f.powerCut(r)
			}
			f.steps = r.IntN(8)
			if w, err := open(at, fields); err == nil && r.IntN(2) == 0 {
				if err := w.Merge(t.Context()); err != nil && !errors.Is(err, errStopped) {
					t.Fatal(err)
				}
			}
		}
		f.steps = -1
		w, err = open(at, fields)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		ix, err := w.Index()
		if err != nil {
			t.Fatal(err)
		}
		if same(t, ix, docs) {
			after++
		} else if !same(t, ix, before) {
			t.Fatalf("seed %d: neither commit is there", seed)
		}
		// It still works, and leaves nothing behind.
		if err := errors.Join(w.Set(doc{"last", "b", 1}.values("last")...), w.Merge(t.Context()),
			w.Set(doc{"more", "b", 1}.values("more")...), w.Merge(t.Context()), w.put(t.Context(), w.last.number+1, w.last.segments)); err != nil {
			t.Fatal(err)
		}
		if len(f.now) != 3 {
			t.Fatalf("seed %d: files are left: %v", seed, slices.Collect(maps.Keys(f.now)))
		}
	}
	if after < stops/20 || after > stops*19/20 {
		t.Errorf("%d stops of %d left the newer commit", after, stops)
	}
}

// If one step fails, the changes are still there to commit again.
func TestFailures(t *testing.T) {
	closed := 0
	for step := range 28 {
		f := newFake()
		w, err := open(either(f, step >= 14), fields)
		if err != nil {
			t.Fatal(err)
		}
		docs := map[string]doc{"a": {"one", "b", 1}, "b": {"two", "b", 2}}
		for range 2 {
			for _, key := range slices.Sorted(maps.Keys(docs)) {
				err = errors.Join(err, w.Set(docs[key].values(key)...))
			}
			err = errors.Join(err, w.Commit()) // the second time the file is the same
		}
		docs["c"] = doc{"three", "b", 3}
		if err = errors.Join(err, w.Set(docs["c"].values("c")...)); err != nil {
			t.Fatal(err)
		}
		f.steps, f.once = step%14, true
		err = w.Commit()
		if errors.Is(err, ErrClosed) {
			closed++
			if err := errors.Join(w.Commit(), w.Set()); !errors.Is(err, ErrClosed) {
				t.Error(err)
			}
			continue
		}
		if failed := f.steps < 0 && !f.kept; failed != errors.Is(err, errStopped) {
			t.Fatal(step, err)
		}
		f.steps = -1
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
		if ix, err := w.Index(); err != nil || !same(t, ix, docs) {
			t.Fatalf("step %d: other documents, %v", step, err)
		}
	}
	if closed != 4 {
		t.Errorf("%d failures closed a writer, want 2 of each: the last rename, and the sync after it", closed)
	}
}

func TestReadWhileWriting(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, fields...)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		var err error
		for i := range 60 {
			err = errors.Join(err, w.Set(doc{"x", "b", int64(i)}.values(fmt.Sprint(i%20))...), w.Merge(context.Background()))
		}
		done <- errors.Join(err, w.Close())
	}()
	for last := 0; ; {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
		ix, err := Read(dir)
		if err != nil {
			t.Fatal(err)
		}
		if ix.Len() < last {
			t.Fatalf("%d documents after %d", ix.Len(), last)
		}
		last = ix.Len()
	}
}

// moving is a folder whose newest generation is replaced while it is read.
type moving struct {
	*fake
	at   string // the end of the first file that is gone
	why  error  // what the system says of it
	then entries
}

func (m *moving) read(name string) ([]byte, error) {
	if m.then != nil && strings.HasSuffix(name, m.at) {
		m.now, m.then = m.then, nil
		return nil, &fs.PathError{Op: "open", Path: name, Err: m.why}
	}
	return m.fake.read(name)
}

func TestReadAgain(t *testing.T) {
	f := newFake()
	w, err := open(f, fields)
	if err != nil {
		t.Fatal(err)
	}
	old := maps.Clone(f.now)
	for _, key := range []string{"a", "b"} {
		if err := errors.Join(w.Set(doc{"x", "b", 1}.values(key)...), w.Merge(t.Context())); err != nil {
			t.Fatal(err)
		}
	}
	var g *generation
	for _, at := range []string{segmentEnd, generationEnd} {
		for _, why := range []error{fs.ErrNotExist, fs.ErrPermission} {
			if g, err = readLast(&moving{&fake{now: maps.Clone(old), steps: -1}, at, why, f.now}); err != nil || g.number != 3 {
				t.Fatal(at, why, g, err)
			}
		}
	}
	delete(f.now, g.segments[0].name())
	if _, err := readLast(f); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file is missing: %v", err)
	}
}

// missing is a folder that at first lists no generation.
type missing struct {
	*fake
	times, looks int
}

func (m *missing) names() ([]string, error) {
	names, err := m.fake.names()
	if m.looks++; m.looks <= m.times {
		names = slices.DeleteFunc(names, func(name string) bool { return strings.HasSuffix(name, generationEnd) })
	}
	return names, err
}

// The system can leave out the newest generation, and the one before it can be gone.
func TestListAgain(t *testing.T) {
	f := newFake()
	if _, err := open(f, fields); err != nil {
		t.Fatal(err)
	}
	if _, err := readLast(&missing{fake: f, times: 1}); !errors.Is(err, ErrNoIndex) {
		t.Errorf("a folder without a lock: %v", err)
	}
	f.now[lockName] = nil
	for times := range 5 {
		if g, err := readLast(&missing{fake: f, times: times}); err != nil || g.number != 1 {
			t.Errorf("missing %d times: %v", times, err)
		}
	}
	m := &missing{fake: f, times: 1000}
	if _, err := readLast(m); !errors.Is(err, ErrNoIndex) || m.looks != 5 {
		t.Errorf("always missing: %v after %d looks", err, m.looks)
	}
}

func TestErrors(t *testing.T) {
	dir := t.TempDir()
	if _, err := Read(dir); !errors.Is(err, ErrNoIndex) {
		t.Errorf("an empty folder: %v", err)
	}
	if _, err := Read(filepath.Join(dir, "none")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("no folder: %v", err)
	}
	for name, fields := range map[string][]goardex.Field{
		"no key": {title}, "no fields": nil, "a field twice": {id, id}, "no analyser": {id, goardex.Text("x", nil)},
	} {
		if _, err := Open(filepath.Join(dir, "bad"), fields...); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	index := filepath.Join(dir, "index")
	w, err := Open(index, fields...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(index, fields...); !errors.Is(err, ErrLocked) {
		t.Errorf("a second writer: %v", err)
	}
	if err := w.Set(title.Value("x")); err == nil {
		t.Error("a document without a key")
	}
	if err := w.Set(id.Value("a"), goardex.Int64("other").Value(1)); !errors.Is(err, goardex.ErrField) {
		t.Errorf("another field: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := errors.Join(w.Set(id.Value("a")), w.Commit(), w.Set(id.Value("b"))); err != nil {
		t.Fatal(err)
	}
	if err := w.Merge(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled Merge: %v", err)
	}
	if err := errors.Join(w.Set(id.Value("b")), w.Set(id.Value("b"))); err != nil {
		t.Fatal(err)
	}
	if err := w.Merge(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled Merge of changes: %v", err)
	}
	if err := w.Merge(t.Context()); err != nil || w.last.segments[0].ix.Len() != 2 {
		t.Errorf("Merge after that: %v", err)
	}
	if err := errors.Join(w.Close(), w.Close()); err != nil {
		t.Fatal(err)
	}
	_, removing := w.Remove("a")
	_, reading := w.Index()
	for _, err := range []error{w.Set(id.Value("a")), removing, reading, w.Commit(), w.Merge(ctx)} {
		if !errors.Is(err, ErrClosed) {
			t.Errorf("after Close: %v", err)
		}
	}
	if _, err := Open(index, id, title); err == nil {
		t.Error("the folder has other fields")
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(file, fields...); err == nil {
		t.Error("a file is not a folder")
	}
	if err := os.MkdirAll(filepath.Join(dir, "odd", lockName), 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(filepath.Join(dir, "odd"), fields...); err == nil {
		t.Error("the lock is a folder")
	}
	d, err := openDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.write("none/x", nil); err == nil {
		t.Error("wrote to no folder")
	}
	d.Close()
	if err := d.sync(); err == nil && runtime.GOOS != "windows" { // which has nothing to sync
		t.Error("synced a folder that is closed")
	}
	if _, err := d.names(); err == nil {
		t.Error("read a folder that is closed")
	}
}

// A folder that Open could not make safe is free for another try.
func TestOpenAgain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a folder there cannot be closed to its owner")
	}
	for _, name := range []string{"index", "all/new/index"} { // the name of "all" must be safe too
		dir := t.TempDir()
		index := filepath.Join(dir, name)
		if err := os.Chmod(dir, 0o300); err != nil {
			t.Fatal(err)
		}
		w, err := Open(index, fields...)
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(err, fs.ErrPermission) || w != nil {
			t.Fatalf("the folder above cannot be read: %v, %v", w, err)
		}
		if w, err = Open(index, fields...); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(w.Close(), os.Chmod(index, 0o300)); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(index, fields...); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("the folder cannot be read: %v", err)
		}
		if err := os.Chmod(index, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func namesIn(t *testing.T, dir string) []string {
	t.Helper()
	d, err := openDisk(dir)
	if err != nil {
		t.Fatal(err)
	}
	names, err := d.names()
	if err := errors.Join(err, d.Close()); err != nil {
		t.Fatal(err)
	}
	return names
}

// Files that a Writer did not make stay.
func TestOtherFiles(t *testing.T) {
	dir := t.TempDir()
	others := []string{"notes.txt", "1.live", "x.goardex", strings.Repeat("A", 32) + segmentEnd, strings.Repeat("a", 34) + segmentEnd, "000000000000000000001.live", "0000000000000000001.live.new", "backup.new", "99999999999999999999.live"}
	mine := []string{generationName(0), strings.Repeat("a", 32) + segmentEnd, generationName(7) + unfinishedEnd}
	for _, name := range append(slices.Clone(others), mine...) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	w, err := Open(dir, fields...)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(w.Set(id.Value("a")), w.Commit(), w.Close()); err != nil {
		t.Fatal(err)
	}
	names := namesIn(t, dir)
	for _, name := range others {
		if !slices.Contains(names, name) {
			t.Errorf("%s was removed", name)
		}
	}
	for _, name := range mine[1:] {
		if slices.Contains(names, name) {
			t.Errorf("%s was left", name)
		}
	}
}

// A damaged folder gives an error, and never a crash.
func TestDamaged(t *testing.T) {
	f := newFake()
	w, err := open(f, fields)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 1))
	docs := map[string]doc{}
	for range 6 {
		change(t, r, w, docs, 40, 100)
		if err := w.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	name := generationName(w.last.number)
	good := f.now[name]
	read := func(data []byte) error {
		f.now[name] = data
		g, err := readLast(f)
		if err == nil {
			_, err = g.index()
		}
		return err
	}
	if err := read(good); err != nil {
		t.Fatal(err)
	}
	seal := func(b []byte) []byte {
		le.PutUint64(b[24:], uint64(len(b)))
		clear(b[32:36])
		le.PutUint32(b[32:], checksum(b))
		return b
	}
	for i := range good {
		for _, by := range []byte{1, 0x80, 0xff} {
			b := bytes.Clone(good)
			b[i] ^= by
			if err := read(b); err == nil {
				t.Fatalf("byte %d changed: no error", i)
			}
			// With the checksum put right, it can be another folder, but not crash.
			if err := read(seal(b)); err != nil && !errors.Is(err, goardex.ErrDamaged) && !errors.Is(err, goardex.ErrVersion) &&
				!errors.Is(err, goardex.ErrFormat) && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("byte %d changed: %v", i, err)
			} else if err == nil && 36 <= i && i < headerSize {
				t.Fatalf("byte %d changed, which is always 0: no error", i)
			}
		}
	}
	for n := range len(good) {
		if err := read(bytes.Clone(good[:n])); err == nil {
			t.Fatalf("%d bytes: no error", n)
		}
		if n >= headerSize {
			if err := read(seal(bytes.Clone(good[:n]))); !errors.Is(err, goardex.ErrDamaged) {
				t.Fatalf("%d bytes: %v", n, err)
			}
		}
	}
	if err := read(seal(append(bytes.Clone(good), 0))); !errors.Is(err, goardex.ErrDamaged) {
		t.Errorf("a byte too many: %v", err)
	}
	f.now[name] = good
	segment := w.last.segments[0].name()
	f.now[segment] = f.now[segment][:100]
	if _, err := readLast(f); !errors.Is(err, goardex.ErrDamaged) {
		t.Errorf("half a file: %v", err)
	}
	if _, err := open(f, fields); !errors.Is(err, goardex.ErrDamaged) {
		t.Errorf("a writer with half a file: %v", err)
	}
}

// Damage in a file that is in memory, and a Builder that cannot be made, are reported.
func TestBadSegments(t *testing.T) {
	w, err := open(newFake(), fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(w.Set(doc{"x", "b", 1}.values("a")...), w.Commit()); err != nil {
		t.Fatal(err)
	}
	s, found := w.last.segments[0], false
	for i := range s.file.data {
		bad := bytes.Clone(s.file.data)
		bad[i] ^= 0xff
		if s.ix, err = goardex.Open(bad); err != nil {
			continue
		}
		if _, err := s.ix.Lookup("a"); err == nil || errors.Is(err, goardex.ErrNoDocument) {
			continue
		}
		found = true
		if _, err := w.Remove("a"); !errors.Is(err, goardex.ErrDamaged) {
			t.Fatalf("Remove: %v", err)
		}
		if err := w.Set(id.Value("a")); !errors.Is(err, goardex.ErrDamaged) {
			t.Fatalf("Set: %v", err)
		}
	}
	if !found {
		t.Error("no byte damages a key")
	}

	if w, err = open(newFake(), fields); err != nil {
		t.Fatal(err)
	}
	other, err := open(newFake(), []goardex.Field{id})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := merge(t.Context(), []*segment{w.empty, other.empty}); err == nil {
		t.Error("joined files with different fields")
	}
	if err := w.Set(id.Value("a")); err != nil {
		t.Fatal(err)
	}
	w.fields = []goardex.Field{id, id}
	if err := w.Commit(); err == nil {
		t.Error("no Builder can be made, and there is no error")
	}
}

func ExampleWriter() {
	dir, err := os.MkdirTemp("", "goardex")
	if err != nil {
		fmt.Println(err)
		return
	}
	defer os.RemoveAll(dir)

	w, err := Open(dir, id, title)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer w.Close()
	err = errors.Join(
		w.Set(id.Value("1"), title.Value("steel watch")),
		w.Set(id.Value("2"), title.Value("gold watch")),
		w.Commit(),
		w.Set(id.Value("1"), title.Value("steel ring")), // in place of the watch
		w.Commit(),
	)
	if err != nil {
		fmt.Println(err)
		return
	}

	ix, err := Read(dir) // any program can
	if err != nil {
		fmt.Println(err)
		return
	}
	found, err := ix.Search(context.Background(), goardex.Request{Query: title.Match("watch"), Limit: 10})
	if err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(found.Total, "of", ix.Len())
	// Output: 1 of 2
}
