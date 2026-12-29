// SPDX-License-Identifier: Apache-2.0

package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/jpg/goardex"
)

func mustLookupDoc(t *testing.T, ix *goardex.Index, key string) goardex.Doc {
	t.Helper()
	d, err := ix.Lookup(key)
	if err != nil {
		t.Fatalf("lookup %q: %v", key, err)
	}
	return d
}

func assertMissing(t *testing.T, ix *goardex.Index, key string) {
	t.Helper()
	if _, err := ix.Lookup(key); !errors.Is(err, goardex.ErrNoDocument) {
		t.Fatalf("lookup %q: got %v, want ErrNoDocument", key, err)
	}
}

func TestLiveCoalesceOverwritesStateMachine(t *testing.T) {
	dir := t.TempDir()
	w, err := Open(dir, fields...)
	must(t, err)
	defer func() { must(t, w.Close()) }()

	// Seed committed documents for Case 2 and Case 3.
	must(t,
		w.Set(doc{"committed2", "b2", 2}.values("c2")...),
		w.Set(doc{"committed3", "b3", 3}.values("c3")...),
		w.Commit(),
	)
	baseGen := w.last.number

	// Case 1: key not in w.last — Set, overwrite, Remove -> Commit is idle.
	must(t,
		w.Set(doc{"v1", "b", 1}.values("new1")...),
		w.Set(doc{"v2", "b", 2}.values("new1")...),
	)
	if found, err := w.Remove("new1"); !found || err != nil {
		t.Fatalf("Case 1 first Remove: (%v, %v)", found, err)
	}
	if found, err := w.Remove("new1"); found || err != nil {
		t.Fatalf("Case 1 second Remove: (%v, %v)", found, err)
	}
	must(t, w.Commit())
	if w.last.number != baseGen {
		t.Fatalf("Case 1 Commit changed generation: %d -> %d", baseGen, w.last.number)
	}
	ix, err := w.Index()
	must(t, err)
	assertMissing(t, ix, "new1")

	// Case 2: key in w.last — Set, Remove -> second Remove false, Commit deletes.
	must(t, w.Set(doc{"updated2", "b2", 20}.values("c2")...))
	if found, err := w.Remove("c2"); !found || err != nil {
		t.Fatalf("Case 2 first Remove: (%v, %v)", found, err)
	}
	if found, err := w.Remove("c2"); found || err != nil {
		t.Fatalf("Case 2 second Remove: (%v, %v)", found, err)
	}

	// Case 3: key in w.last — Remove, Set, overwrite -> Commit replaces.
	if found, err := w.Remove("c3"); !found || err != nil {
		t.Fatalf("Case 3 Remove: (%v, %v)", found, err)
	}
	must(t,
		w.Set(doc{"replaced3a", "b3", 30}.values("c3")...),
		w.Set(doc{"replaced3b", "b3", 31}.values("c3")...),
	)

	// Dead slot before a live slot in w.pending (plus empty-string key "").
	must(t,
		w.Set(doc{"dropme", "bd", 99}.values("drop")...),
		w.Set(doc{"empty1", "be", 1}.values("")...),
		w.Set(doc{"empty2", "be", 2}.values("")...),
	)
	if found, err := w.Remove("drop"); !found || err != nil {
		t.Fatalf("drop Remove: (%v, %v)", found, err)
	}

	// Missing key is rejected without disturbing pending state.
	if err := w.Set(title.Value("no-key")); err == nil || !strings.Contains(err.Error(), "has no key") {
		t.Fatalf("missing key: got %v", err)
	}

	// Retryable cancelled Merge leaves pending state intact.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := w.Merge(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Merge: %v", err)
	}
	must(t, w.Merge(t.Context()))

	ix, err = w.Index()
	must(t, err)
	assertMissing(t, ix, "new1")
	assertMissing(t, ix, "c2")
	assertMissing(t, ix, "drop")
	prices, err := price.Column(ix)
	must(t, err)
	if got, ok := prices.At(mustLookupDoc(t, ix, "c3")); !ok || got != 31 {
		t.Fatalf("c3 price: got (%d, %v), want (31, true)", got, ok)
	}
	if got, ok := prices.At(mustLookupDoc(t, ix, "")); !ok || got != 2 {
		t.Fatalf("empty key price: got (%d, %v), want (2, true)", got, ok)
	}

	// Removing the empty-string key works after commit.
	if found, err := w.Remove(""); !found || err != nil {
		t.Fatalf("Remove empty key: (%v, %v)", found, err)
	}
	must(t, w.Commit())
	ix, err = w.Index()
	must(t, err)
	assertMissing(t, ix, "")
}

func TestLiveSetErrorAtomicityAndBufferSafety(t *testing.T) {
	score := goardex.Float64("score")
	vec := goardex.Vector("vec", 2)
	raw := goardex.Stored("raw")
	schema := []goardex.Field{id, title, price, score, vec, raw}

	w, err := Open(t.TempDir(), schema...)
	must(t, err)
	defer func() { must(t, w.Close()) }()

	initVec := []float32{1, 2}
	initRaw := []byte("original")
	initTexts := []string{"first"}
	initNums := []int64{10}
	vals := []goardex.Value{
		id.Value("k1"),
		title.Value(initTexts...),
		price.Value(initNums...),
		score.Value(1.5),
		vec.Value(initVec),
		raw.Value(initRaw),
	}
	must(t, w.Set(vals...))

	// Mutate every caller-owned buffer and the values slice after Set returns.
	initVec[0], initVec[1] = 99, 99
	copy(initRaw, "MUTATED!")
	initTexts[0] = "MUTATED"
	initNums[0] = 999
	vals[0] = id.Value("corrupted")

	must(t, w.Commit())

	// Failing Set on an existing committed key must leave it intact (not tombstoned).
	badCalls := [][]goardex.Value{
		{id.Value("k1"), score.Value(math.NaN())},
		{id.Value("k1"), vec.Value([]float32{1})},
		{id.Value("k1"), price.Value(1), price.Value(2)},
		{id.Value("k1"), goardex.Int64("unknown").Value(1)},
	}
	for i, bad := range badCalls {
		if err := w.Set(bad...); err == nil {
			t.Fatalf("badCalls[%d]: expected error", i)
		}
	}
	// Failing overwrite of a staged doc also leaves the staged doc intact.
	must(t, w.Set(id.Value("k2"), price.Value(42)))
	if err := w.Set(id.Value("k2"), vec.Value([]float32{1, 2, 3})); err == nil {
		t.Fatal("expected vector dimension error on staged overwrite")
	}
	must(t, w.Commit())

	ix, err := w.Index()
	must(t, err)
	d1 := mustLookupDoc(t, ix, "k1")

	vecs, err := vec.Column(ix)
	must(t, err)
	if got, ok := vecs.At(d1); !ok || !slices.Equal(got, []float32{1, 2}) {
		t.Fatalf("vec after caller mutation: (%v, %v)", got, ok)
	}
	raws, err := raw.Column(ix)
	must(t, err)
	if got, ok := raws.At(d1); !ok || !bytes.Equal(got, []byte("original")) {
		t.Fatalf("raw after caller mutation: (%q, %v)", got, ok)
	}
	prices, err := price.Column(ix)
	must(t, err)
	if got, ok := prices.At(d1); !ok || got != 10 {
		t.Fatalf("price after caller mutation: (%d, %v)", got, ok)
	}
	if got, ok := prices.At(mustLookupDoc(t, ix, "k2")); !ok || got != 42 {
		t.Fatalf("k2 price after failed overwrite: (%d, %v)", got, ok)
	}
	found, err := ix.NewSearcher().Matches(t.Context(), nil, title.Match("first"), goardex.Filter{})
	must(t, err)
	if got := slices.Collect(found.All()); !slices.Equal(got, []uint32{uint32(d1)}) {
		t.Fatalf("title after caller mutation: %v (want [%d])", got, d1)
	}
}

func BenchmarkLiveHotKeyOverwrites(b *testing.B) {
	w, err := open(newFake(), fields)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := w.Close(); err != nil {
			b.Fatal(err)
		}
	}()
	const (
		keys    = 10
		updates = 1000
	)
	var keyIDs [keys]string
	for i := range keyIDs {
		keyIDs[i] = fmt.Sprintf("hot-%d", i)
	}
	titles := [4]string{
		"alpha beta gamma delta",
		"beta gamma delta epsilon",
		"gamma delta epsilon zeta",
		"delta epsilon zeta alpha",
	}
	b.ReportAllocs()
	for b.Loop() {
		for i := range updates {
			k := keyIDs[i%keys]
			t := titles[i%len(titles)]
			if err := w.Set(
				id.Value(k),
				title.Value(t),
				brand.Value("acme"),
				price.Value(int64(i)),
			); err != nil {
				b.Fatal(err)
			}
		}
		if err := w.Commit(); err != nil {
			b.Fatal(err)
		}
	}
}
