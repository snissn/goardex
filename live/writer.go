// SPDX-License-Identifier: Apache-2.0

package live

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"slices"
	"sync"

	"github.com/jpg/goaring"

	"github.com/jpg/goardex"
	"github.com/jpg/goardex/internal/inside"
)

// atOnce is how many segments of similar size a commit joins into one.
const atOnce = 8

// Writer changes a folder's index. It is for one goroutine at a time. It keeps the
// index in memory, unless [OpenMapped] made it, and the changes until they are
// committed.
type Writer struct {
	folder folder
	held   []io.Closer // the lock and the folder
	fields []goardex.Field
	empty  *segment // a file without documents
	last   *generation
	// Held to change last, and by whoever is not the Writer's goroutine to look at it.
	lastLock sync.Mutex
	gone     []map[uint32]bool // of each segment of last, documents deleted since

	// Documents added since the last commit, in order. Repeated Set calls on the same
	// key overwrite its pendingDoc slot in place; Remove clears it. checker validates
	// and clones each document synchronously without advancing a Builder.
	pending      []pendingDoc
	pendingByKey map[string]int
	checker      *goardex.Builder
}

// pendingDoc holds one uncommitted document, or the zero value once removed.
type pendingDoc struct {
	values []goardex.Value
	live   bool
}

// Open opens a folder to change its index, or makes one without documents if there is
// none. The fields must be those that the folder has, in the same order, and one of
// them is a key. Close the Writer to let another have the folder.
func Open(dir string, fields ...goardex.Field) (*Writer, error) {
	return openFolder(dir, func(d disk) folder { return d }, fields)
}

func openFolder(dir string, as func(disk) folder, fields []goardex.Field) (*Writer, error) {
	if err := makeFolder(dir); err != nil {
		return nil, err
	}
	d, err := openDisk(dir)
	if err != nil {
		return nil, err
	}
	l, err := lock(d)
	if err != nil {
		return nil, errors.Join(err, d.Close())
	}
	w, err := open(as(d), fields)
	if err != nil {
		return nil, errors.Join(err, l.Close(), d.Close())
	}
	w.held = []io.Closer{l, d}
	return w, nil
}

func open(f folder, fields []goardex.Field) (*Writer, error) {
	// The caller can change its slice, or a field that it has a pointer to.
	own, err := inside.Declared(fields)
	if err != nil {
		return nil, err
	}
	w := &Writer{folder: f, fields: own.([]goardex.Field)}
	if err := w.renew(); err != nil {
		return nil, err
	}
	empty, err := made(func(to io.Writer) error { _, err := w.checker.WriteTo(to); return err })
	if err == nil && !slices.ContainsFunc(empty.ix.Fields(), func(f goardex.FieldInfo) bool { return f.Type == inside.Key.String() }) {
		err = errors.New("goardex: an index that changes needs a key")
	}
	if err != nil {
		return nil, err
	}
	w.empty = empty
	// A program that stopped may have left names that are not safe yet.
	if err := f.sync(); err != nil {
		return nil, err
	}
	w.last, err = readLast(f)
	if errors.Is(err, ErrNoIndex) {
		w.last = newGeneration(0, nil)
		return w, w.put(context.Background(), 1, []*segment{empty})
	}
	if err != nil {
		return nil, err
	}
	// This compares the fields.
	if _, err := compose(append([]*segment{empty}, w.last.segments...)); err != nil {
		return nil, errors.Join(err, w.last.drop())
	}
	w.gone = make([]map[uint32]bool, len(w.last.segments))
	return w, w.renew()
}

// renew forgets what has been added.
func (w *Writer) renew() (err error) {
	w.pending, w.pendingByKey = nil, map[string]int{}
	w.checker, err = goardex.NewBuilder(w.fields...)
	return err
}

// Set adds a document, or puts it in place of the one with its key. It takes the values
// that a [goardex.Builder] does, and copies what it keeps. If it returns an error,
// nothing has changed.
func (w *Writer) Set(values ...goardex.Value) error {
	if w.last == nil {
		return ErrClosed
	}
	key, raw, err := inside.Stage(w.checker, values)
	if err != nil {
		return err
	}
	cloned := raw.([]goardex.Value)
	if slot, again := w.pendingByKey[key]; again {
		w.pending[slot].values = cloned
		return nil
	}
	old, err := w.find(key)
	if err != nil {
		return err
	}
	if old != nil {
		old()
	}
	w.pendingByKey[key] = len(w.pending)
	w.pending = append(w.pending, pendingDoc{values: cloned, live: true})
	return nil
}

// Remove deletes the document with a key, and reports whether there was one.
func (w *Writer) Remove(key string) (found bool, err error) {
	if w.last == nil {
		return false, ErrClosed
	}
	if slot, ok := w.pendingByKey[key]; ok {
		w.pending[slot] = pendingDoc{}
		delete(w.pendingByKey, key)
		if len(w.pendingByKey) == 0 {
			w.pending = w.pending[:0]
		}
		return true, nil
	}
	remove, err := w.find(key)
	if remove == nil {
		return false, err
	}
	remove()
	return true, nil
}

// find looks for a document in the last generation, and returns what deletes it.
func (w *Writer) find(key string) (remove func(), err error) {
	for i, s := range w.last.segments {
		doc, err := s.ix.Lookup(key)
		if errors.Is(err, goardex.ErrNoDocument) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if d := uint32(doc); !w.gone[i][d] && (s.dead == nil || !s.dead.Contains(d)) {
			return func() {
				if w.gone[i] == nil {
					w.gone[i] = map[uint32]bool{}
				}
				w.gone[i][d] = true
			}, nil
		}
	}
	return nil, nil
}

func made(write func(io.Writer) error) (*segment, error) {
	var b bytes.Buffer
	if err := write(&b); err != nil {
		return nil, err
	}
	ix, err := goardex.Open(b.Bytes())
	return &segment{ix: ix, file: newContents(b.Bytes(), nil)}, err
}

// Index returns the index as of the last commit, as [Read] does, but without reading
// the folder. If [OpenMapped] made the Writer, it copies the index into memory each
// time, and Map does not.
func (w *Writer) Index() (*goardex.Index, error) {
	w.lastLock.Lock() // because a Map can be making the index too
	defer w.lastLock.Unlock()
	if w.last == nil {
		return nil, ErrClosed
	}
	if _, ok := w.folder.(mapper); !ok {
		return w.last.index()
	}
	var all []*segment
	for _, s := range w.last.segments {
		s, err := s.copied()
		if err != nil {
			return nil, err
		}
		all = append(all, s)
	}
	return compose(all)
}

// Commit makes every change since the last commit take effect together. When it
// returns, they are safe on disk. It joins segments of similar size once there are 8 of
// them, which now and then takes as long as building the index again without its texts.
//
// If it returns an error, the changes have not taken effect, and it can be called again.
// If the very last step fails, nobody can tell whether they have. The Writer is closed
// then, and the error is also [ErrClosed].
func (w *Writer) Commit() error { return w.commit(context.Background(), false) }

// Merge commits, and joins everything into one file without the deleted documents. Any
// program can open that file alone, with [goardex.Open]. Searches are quickest then. If
// ctx ends first, Merge returns its error and nothing has changed.
func (w *Writer) Merge(ctx context.Context) error { return w.commit(ctx, true) }

func (w *Writer) commit(ctx context.Context, whole bool) error {
	if w.last == nil {
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.last.number == math.MaxUint64 {
		return errors.New("goardex: no number is left for another commit")
	}
	next := &generation{}
	changed := false
	for i, s := range w.last.segments {
		if len(w.gone[i]) > 0 {
			s, changed = s.without(w.gone[i]), true
		}
		if s.live() > 0 {
			next.segments = append(next.segments, s)
		}
	}
	if len(w.pendingByKey) > 0 {
		s, err := w.addition(ctx)
		if err != nil {
			return err
		}
		next.segments, changed = append(next.segments, s), true
	}
	if !changed && !whole {
		return w.idle()
	}
	if len(next.segments) == 0 { // an index without documents has one empty file
		next.segments = append(next.segments, w.empty)
	}
	joined := false
	// The numbers of deleted documents count too, and with them there can be too many.
	for next.docs() > mostDocs {
		s := slices.MaxFunc(next.segments, func(a, b *segment) int { return cmp.Compare(a.deleted(), b.deleted()) })
		if s.deleted() == 0 {
			return errors.New("goardex: too many documents")
		}
		if err := next.join(ctx, []*segment{s}); err != nil {
			return err
		}
	}
	for {
		some := next.toJoin(whole)
		if some == nil {
			break
		}
		if err := next.join(ctx, some); err != nil {
			return err
		}
		joined = true
	}
	if !changed && !joined {
		return w.idle()
	}
	if err := w.put(ctx, w.last.number+1, next.segments); err != nil {
		return err
	}
	return w.renew()
}

var mostDocs uint64 = math.MaxUint32 // tests change it

// docs is how many numbers the documents take, with those of deleted ones.
func (g *generation) docs() (n uint64) {
	for _, s := range g.segments {
		n += uint64(s.ix.End())
	}
	return n
}

// idle ends a commit that has nothing to write. What the one before replaced can go, and
// so can documents that were added and taken back.
func (w *Writer) idle() error { return errors.Join(w.clear(), w.renew()) }

// without returns a segment that lacks more documents.
func (s *segment) without(gone map[uint32]bool) *segment {
	docs := make([]uint32, 0, len(gone))
	for d := range gone {
		docs = append(docs, d)
	}
	out := *s
	out.dead = goaring.Of(docs...)
	if s.dead != nil {
		out.dead = goaring.Or(nil, out.dead, s.dead)
	}
	return &out
}

// addition makes one segment of every document that was added and is still wanted,
// without mutating pending state so a failed commit can be retried.
func (w *Writer) addition(ctx context.Context) (*segment, error) {
	b, err := goardex.NewBuilder(w.fields...)
	for i := 0; i < len(w.pending) && err == nil; i++ {
		if !w.pending[i].live {
			continue
		}
		if err = ctx.Err(); err == nil {
			err = b.Add(w.pending[i].values...)
		}
	}
	if err != nil {
		return nil, err
	}
	return made(func(to io.Writer) error { _, err := b.WriteTo(to); return err })
}

func merge(ctx context.Context, segments []*segment) (*segment, error) {
	// The new file gets checksums of its own, which would hide damage to these.
	for _, s := range segments {
		if err := inside.Sound(s.ix); err != nil {
			return nil, fmt.Errorf("%s: %w", s.name(), err)
		}
	}
	ix, err := compose(segments)
	if err != nil {
		return nil, err
	}
	return made(func(to io.Writer) error { return inside.Merge(ctx, to, ix) })
}

// toJoin returns segments to join into one, or nil: all of them, or 8 of similar size,
// or one that has lost half of its documents.
func (g *generation) toJoin(whole bool) []*segment {
	if whole {
		if len(g.segments) == 1 && g.segments[0].dead == nil {
			return nil
		}
		return g.segments
	}
	var sizes [65][]*segment
	for _, s := range g.segments {
		if s.deleted() > s.live() {
			return []*segment{s}
		}
		i := bits.Len64(s.live()) / 3 // eight times as many are the next size
		if sizes[i] = append(sizes[i], s); len(sizes[i]) == atOnce {
			return sizes[i]
		}
	}
	return nil
}

func (g *generation) join(ctx context.Context, some []*segment) error {
	s, err := merge(ctx, some)
	if err != nil {
		return err
	}
	var left []*segment
	for _, x := range g.segments {
		if !slices.Contains(some, x) {
			left = append(left, x)
		}
	}
	g.segments = append(left, s)
	return nil
}

// clear removes what the last generation does not have. If a reader still looks for some
// of it, it finds that there is a newer generation.
func (w *Writer) clear() error {
	names, err := w.folder.names()
	if err != nil {
		return err
	}
	keep := w.last.names()
	for _, name := range names {
		if ours(name) && !slices.Contains(keep, name) {
			if err := w.folder.remove(name); err != nil {
				continue // a later commit removes it: on Windows a file stays while it is read
			}
		}
	}
	return nil
}

// put writes a generation, and makes it the last, unless ctx ends before that.
func (w *Writer) put(ctx context.Context, number uint64, segments []*segment) error {
	next := newGeneration(number, nil)
	defer func() {
		if next != w.last {
			next.drop() // the error that is returned matters more
		}
	}()
	if err := w.clear(); err != nil {
		return err
	}
	for _, s := range segments {
		if old := w.last.like(s); old != nil {
			old.file.uses.Add(1)
			next.segments = append(next.segments, &segment{old.ix, old.file, s.dead})
			continue
		}
		err := w.folder.write(s.name()+unfinishedEnd, s.file.data)
		if err == nil {
			err = w.folder.rename(s.name()+unfinishedEnd, s.name())
		}
		if err == nil {
			s, err = w.stored(s)
		}
		if err != nil {
			return err
		}
		next.segments = append(next.segments, s)
	}
	// The names of the segments must be safe before that of the generation.
	if err := errors.Join(w.folder.sync(), ctx.Err()); err != nil {
		return err
	}
	name := generationName(next.number)
	data, err := next.encode()
	if err == nil {
		err = w.folder.write(name+unfinishedEnd, data)
	}
	if err != nil {
		return err
	}
	err = w.folder.rename(name+unfinishedEnd, name)
	if err == nil {
		err = w.folder.sync()
	}
	if err != nil {
		return errors.Join(ErrClosed, err, w.Close())
	}
	w.gone = make([]map[uint32]bool, len(next.segments))
	w.setLast(next) // it has taken effect, so there is no error to return
	return nil
}

// stored returns a segment whose file was just written as the next generation has it:
// from the disk if the folder maps files, so that what is in memory can go.
func (w *Writer) stored(s *segment) (*segment, error) {
	m, ok := w.folder.(mapper)
	if !ok {
		s.file.uses.Add(1)
		return s, nil
	}
	c, err := m.mapFile(s.name())
	if err != nil {
		return nil, err
	}
	ix, err := goardex.Open(c.data)
	if err != nil {
		return nil, errors.Join(err, c.drop())
	}
	return &segment{ix, c, s.dead}, nil
}

// setLast ends the Writer's use of the last generation, and begins that of another or
// of none.
func (w *Writer) setLast(g *generation) error {
	w.lastLock.Lock()
	old := w.last
	w.last = g
	w.lastLock.Unlock()
	if old == nil {
		return nil
	}
	return old.drop()
}

// Close lets another Writer have the folder. Changes that were not committed are lost.
func (w *Writer) Close() error {
	err := w.setLast(nil)
	for _, h := range w.held {
		err = errors.Join(err, h.Close())
	}
	w.held, w.gone, w.pending, w.pendingByKey, w.checker = nil, nil, nil, nil, nil
	return err
}
