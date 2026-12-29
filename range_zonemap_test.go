// SPDX-License-Identifier: Apache-2.0

package goardex_test

import (
	"bytes"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jpg/goardex"
)

var zoneDocCounts = []int{
	0, 1, 255, 256, 257, 511, 512, 513, 576, 767, 4096, 65535, 65536, 65537, 70000,
}

func buildZoneTestIndex(t *testing.T, fields []goardex.Field, add func(b *goardex.Builder) error) *goardex.Index {
	t.Helper()
	b, err := goardex.NewBuilder(fields...)
	if err != nil {
		t.Fatal(err)
	}
	if err := add(b); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := b.WriteTo(&buf); err != nil {
		t.Fatal(err)
	}
	ix, err := goardex.Open(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return ix
}

func assertFilterExact(t *testing.T, s *goardex.Searcher, name string, f goardex.Filter, want []uint32) {
	t.Helper()
	got, err := s.Matches(t.Context(), nil, goardex.Query{}, f)
	if err != nil {
		t.Fatalf("%s: Matches error: %v", name, err)
	}
	gotDocs := slices.Collect(got.All())
	if !slices.Equal(gotDocs, want) {
		t.Fatalf("%s: got %d docs (first 10: %v), want %d docs (first 10: %v)",
			name, len(gotDocs), gotDocs[:min(len(gotDocs), 10)],
			len(want), want[:min(len(want), 10)])
	}
}

func assertFilterAndNot(t *testing.T, s *goardex.Searcher, n int, name string, f goardex.Filter, want []uint32) {
	t.Helper()
	assertFilterExact(t, s, name, f, want)

	// Build exact complement over [0, n).
	var wantNot []uint32
	wi := 0
	for d := range n {
		if wi < len(want) && want[wi] == uint32(d) {
			wi++
			continue
		}
		wantNot = append(wantNot, uint32(d))
	}
	assertFilterExact(t, s, "Not("+name+")", goardex.Not(f), wantNot)
}

func filterWhere(n int, pred func(d int) bool) []uint32 {
	var out []uint32
	for d := range n {
		if pred(d) {
			out = append(out, uint32(d))
		}
	}
	return out
}

func filterWhereIn(among []bool, pred func(d int) bool) []uint32 {
	var out []uint32
	for d, ok := range among {
		if ok && pred(d) {
			out = append(out, uint32(d))
		}
	}
	return out
}

func intInBounds(vals []int64, low, high int64, hasLow, lowOpen, hasHigh, highOpen bool) bool {
	for _, v := range vals {
		if hasLow && (v < low || (lowOpen && v == low)) {
			continue
		}
		if hasHigh && (v > high || (highOpen && v == high)) {
			continue
		}
		return true
	}
	return false
}

func floatInBounds(vals []float64, low, high float64, hasLow, lowOpen, hasHigh, highOpen bool) bool {
	for _, v := range vals {
		if hasLow && (v < low || (lowOpen && v == low)) {
			continue
		}
		if hasHigh && (v > high || (highOpen && v == high)) {
			continue
		}
		return true
	}
	return false
}

func TestColumnZoneMapParityAllShapes(t *testing.T) {
	dense := goardex.Int64("dense")
	sparse := goardex.Int64("sparse")
	allEqDense := goardex.Int64("eq_dense")
	allEqSparse := goardex.Int64("eq_sparse")
	multiDense := goardex.Int64("multi_dense")
	multiSparse := goardex.Int64("multi_sparse")
	fDense := goardex.Float64("f_dense")
	fSparse := goardex.Float64("f_sparse")
	fMulti := goardex.Float64("f_multi")
	when := goardex.Time("when")
	flagDense := goardex.Bool("flag_dense")
	flagSparse := goardex.Bool("flag_sparse")
	rare := goardex.Bool("rare")
	mid := goardex.Bool("mid")
	broad := goardex.Bool("broad")
	firstBlock := goardex.Bool("first_block")
	tag := goardex.Keyword("tag")

	fields := []goardex.Field{
		dense, sparse, allEqDense, allEqSparse, multiDense, multiSparse,
		fDense, fSparse, fMulti, when, flagDense, flagSparse, rare, mid, broad, firstBlock, tag,
	}
	epoch := time.UnixMilli(1_700_000_000_000)

	for _, n := range zoneDocCounts {
		// Ground-truth per-doc slices.
		denseVals := make([]int64, n)
		sparseHas := make([]bool, n)
		sparseVals := make([]int64, n)
		eqSparseHas := make([]bool, n)
		multiDenseVals := make([][]int64, n)
		multiSparseVals := make([][]int64, n)
		fDenseVals := make([]float64, n)
		fSparseHas := make([]bool, n)
		fSparseVals := make([]float64, n)
		fMultiVals := make([][]float64, n)
		whenHas := make([]bool, n)
		whenVals := make([]int64, n) // unix milli
		flagDenseVals := make([]bool, n)
		flagSparseHas := make([]bool, n)
		flagSparseVals := make([]bool, n)
		rareMask := make([]bool, n)
		midMask := make([]bool, n)
		broadMask := make([]bool, n)
		firstBlockMask := make([]bool, n)

		ix := buildZoneTestIndex(t, fields, func(b *goardex.Builder) error {
			for d := range n {
				blk := d / 256
				// Block-clustered int64 values with occasional empty/mixed blocks.
				var dv int64
				switch blk % 5 {
				case 0:
					dv = 100 + int64(d%10) // tightly clustered [100, 109]
				case 1:
					dv = 500 + int64(d%20) // tightly clustered [500, 519]
				case 2:
					dv = int64(1000 + (d % 400)) // wider [1000, 1399]
				case 3:
					dv = 2000 // constant block
				default:
					dv = int64(d % 3000) // straddling across blocks
				}
				denseVals[d] = dv

				row := []goardex.Value{
					dense.Value(dv),
					allEqDense.Value(42),
				}

				// Sparse int64: block 0 empty if n > 256, plus alternating missing docs.
				// All present values are >= 100 except when blk == 2 where doc d%256==0 has 0
				// so base=0 and missing docs store 0 which MUST NOT pollute blocks whose
				// present docs are in [500, 600] or [100, 109].
				if !(blk == 0 && n > 256) && blk%6 != 4 && d%3 != 0 {
					sv := int64(500 + (blk%4)*100 + d%25)
					if blk == 2 && d%256 == 0 {
						sv = 0
					}
					sparseHas[d] = true
					sparseVals[d] = sv
					row = append(row, sparse.Value(sv))
				}

				// Sparse all-equal (values.w == 0, present != nil, empty blocks).
				if blk%3 != 1 && d%2 == 0 {
					eqSparseHas[d] = true
					row = append(row, allEqSparse.Value(77))
				}

				// Dense multi-valued: every doc has >= 1 value, some have 2 or 3.
				switch blk % 4 {
				case 0:
					multiDenseVals[d] = []int64{10, 15}
				case 1:
					multiDenseVals[d] = []int64{100 + int64(d%10), 500 + int64(d%10)}
				case 2:
					multiDenseVals[d] = []int64{200 + int64(d%5)}
				default:
					multiDenseVals[d] = []int64{0, 1000, 2000}
				}
				row = append(row, multiDense.Value(multiDenseVals[d]...))

				// Sparse multi-valued: empty blocks (blk%3==0) and missing docs.
				if blk%3 != 0 && d%4 != 0 {
					mv := []int64{int64(blk*10 + 1), int64(blk*10 + 3)}
					multiSparseVals[d] = mv
					row = append(row, multiSparse.Value(mv...))
				}

				// Dense float64 including ±Inf, -0.0/+0.0, negatives.
				var fv float64
				switch {
				case d%17 == 0 && blk%5 == 4:
					fv = math.Inf(-1)
				case d%19 == 0 && blk%5 == 4:
					fv = math.Inf(1)
				case blk%5 == 0:
					fv = -0.0 // normalized to +0.0 on write
				case blk%5 == 1:
					fv = 10.0 + float64(d%5)*0.5
				case blk%5 == 2:
					fv = 100.0
				case blk%5 == 3:
					fv = -50.0 + float64(d%10)
				default:
					fv = float64(d%200) - 100.0
				}
				fDenseVals[d] = fv + 0
				row = append(row, fDense.Value(fv))

				// Sparse float64: missing docs store 0 (+0.0) while present docs are in [10, 20] or [-20, -10].
				if blk%4 != 0 && d%3 != 1 {
					sfv := 10.0 + float64(d%11)
					if blk%4 == 2 {
						sfv = -20.0 + float64(d%11)
					}
					fSparseHas[d] = true
					fSparseVals[d] = sfv
					row = append(row, fSparse.Value(sfv))
				}

				// Multi-valued float64 with empty blocks and mixed/contained blocks.
				if blk%3 != 1 {
					var fmv []float64
					if blk%3 == 0 {
						fmv = []float64{5.0, 6.0}
					} else {
						fmv = []float64{-10.0 - float64(d%5), 20.0 + float64(d%5)}
					}
					fMultiVals[d] = fmv
					row = append(row, fMulti.Value(fmv...))
				}

				// Time field (with empty block and ms precision).
				if blk%4 != 2 && d%5 != 0 {
					wt := epoch.Add(time.Duration(blk*100+d%20) * time.Second)
					whenHas[d] = true
					whenVals[d] = wt.UnixMilli()
					row = append(row, when.Value(wt))
				}

				// Bool dense & sparse (with all-true, all-false, mixed, and empty blocks).
				var bv bool
				switch blk % 3 {
				case 0:
					bv = true
				case 1:
					bv = false
				default:
					bv = d%2 == 0
				}
				flagDenseVals[d] = bv
				row = append(row, flagDense.Value(bv))

				if blk%4 != 3 && d%2 == 1 {
					sbv := blk%2 == 0
					flagSparseHas[d] = true
					flagSparseVals[d] = sbv
					row = append(row, flagSparse.Value(sbv))
				}

				// Masks for narrow (< n/16), mid (~n/10), and broad (~n/2) among.
				rm := d%50 == 0
				mm := d%10 == 0
				bm := d%2 == 0
				rareMask[d] = rm
				midMask[d] = mm
				broadMask[d] = bm
				fbm := d < 256
				firstBlockMask[d] = fbm
				row = append(row, rare.Value(rm), mid.Value(mm), broad.Value(bm), firstBlock.Value(fbm))
				if rm {
					row = append(row, tag.Value("rare"))
				}

				if err := b.Add(row...); err != nil {
					return err
				}
			}
			return nil
		})

		s := ix.NewSearcher()

		// 1. Dense Int64 ranges + Not(...) + In(...) contiguous & non-contiguous.
		for _, tc := range []struct {
			name     string
			f        goardex.Filter
			low      int64
			high     int64
			hasLow   bool
			lowOpen  bool
			hasHigh  bool
			highOpen bool
		}{
			{"dense_[100,109]", dense.Range(goardex.Including(int64(100)), goardex.Including(int64(109))), 100, 109, true, false, true, false},
			{"dense_[500,519]", dense.Range(goardex.Including(int64(500)), goardex.Including(int64(519))), 500, 519, true, false, true, false},
			{"dense_[2000,2000]", dense.Range(goardex.Including(int64(2000)), goardex.Including(int64(2000))), 2000, 2000, true, false, true, false},
			{"dense_(105,1150)", dense.Range(goardex.Excluding(int64(105)), goardex.Excluding(int64(1150))), 105, 1150, true, true, true, true},
			{"dense_From(1500)", dense.From(1500), 1500, 0, true, false, false, false},
			{"dense_After(1999)", dense.After(1999), 1999, 0, true, true, false, false},
			{"dense_UpTo(109)", dense.UpTo(109), 0, 109, false, false, true, false},
			{"dense_Before(100)", dense.Before(100), 0, 100, false, false, true, true},
			{"dense_In_contiguous", dense.In(500, 501, 502, 503, 504), 500, 504, true, false, true, false},
			{"dense_In_noncontig", dense.In(100, 500, 2000), 0, 0, false, false, false, false},
			{"dense_all", dense.Range(goardex.Including(int64(math.MinInt64)), goardex.Including(int64(math.MaxInt64))), math.MinInt64, math.MaxInt64, true, false, true, false},
			{"dense_empty_hi<lo", dense.Range(goardex.Including(int64(500)), goardex.Including(int64(400))), 500, 400, true, false, true, false},
			{"dense_After_MaxInt64", dense.After(math.MaxInt64), math.MaxInt64, 0, true, true, false, false},
			{"dense_Before_MinInt64", dense.Before(math.MinInt64), 0, math.MinInt64, false, false, true, true},
		} {
			var want []uint32
			if tc.name == "dense_In_noncontig" {
				want = filterWhere(n, func(d int) bool {
					return denseVals[d] == 100 || denseVals[d] == 500 || denseVals[d] == 2000
				})
			} else {
				want = filterWhere(n, func(d int) bool {
					return intInBounds([]int64{denseVals[d]}, tc.low, tc.high, tc.hasLow, tc.lowOpen, tc.hasHigh, tc.highOpen)
				})
			}
			assertFilterAndNot(t, s, n, tc.name, tc.f, want)
		}

		// 2. Sparse Int64 where missing slots store 0 (outside [100, 900], and matching base 0).
		for _, tc := range []struct {
			name    string
			f       goardex.Filter
			low, hi int64
		}{
			{"sparse_[0,0]", sparse.Range(goardex.Including(int64(0)), goardex.Including(int64(0))), 0, 0},
			{"sparse_[0,550]", sparse.Range(goardex.Including(int64(0)), goardex.Including(int64(550))), 0, 550},
			{"sparse_[500,524]", sparse.Range(goardex.Including(int64(500)), goardex.Including(int64(524))), 500, 524},
			{"sparse_[600,824]", sparse.Range(goardex.Including(int64(600)), goardex.Including(int64(824))), 600, 824},
			{"sparse_[900,1000]", sparse.Range(goardex.Including(int64(900)), goardex.Including(int64(1000))), 900, 1000},
		} {
			want := filterWhere(n, func(d int) bool {
				return sparseHas[d] && sparseVals[d] >= tc.low && sparseVals[d] <= tc.hi
			})
			assertFilterAndNot(t, s, n, tc.name, tc.f, want)
		}

		// 3. All-equal (values.w == 0) dense & sparse.
		assertFilterAndNot(t, s, n, "eqDense_42", allEqDense.Range(goardex.Including(int64(42)), goardex.Including(int64(42))), filterWhere(n, func(int) bool { return true }))
		assertFilterAndNot(t, s, n, "eqDense_41", allEqDense.Range(goardex.Including(int64(41)), goardex.Including(int64(41))), nil)
		assertFilterAndNot(t, s, n, "eqDense_43", allEqDense.From(43), nil)
		assertFilterAndNot(t, s, n, "eqSparse_77", allEqSparse.Range(goardex.Including(int64(77)), goardex.Including(int64(77))), filterWhere(n, func(d int) bool { return eqSparseHas[d] }))
		assertFilterAndNot(t, s, n, "eqSparse_76", allEqSparse.UpTo(76), nil)

		// 4. Multi-valued dense & sparse.
		for _, tc := range []struct {
			name    string
			f       goardex.Filter
			low, hi int64
			sparse  bool
		}{
			{"multiDense_[10,15]", multiDense.Range(goardex.Including(int64(10)), goardex.Including(int64(15))), 10, 15, false},
			{"multiDense_[100,110]", multiDense.Range(goardex.Including(int64(100)), goardex.Including(int64(110))), 100, 110, false},
			{"multiDense_[10,520]", multiDense.Range(goardex.Including(int64(10)), goardex.Including(int64(520))), 10, 520, false},
			{"multiDense_[300,400]", multiDense.Range(goardex.Including(int64(300)), goardex.Including(int64(400))), 300, 400, false},
			{"multiSparse_[10,30]", multiSparse.Range(goardex.Including(int64(10)), goardex.Including(int64(30))), 10, 30, true},
			{"multiSparse_[0,1000000]", multiSparse.Range(goardex.Including(int64(0)), goardex.Including(int64(1_000_000))), 0, 1_000_000, true},
		} {
			want := filterWhere(n, func(d int) bool {
				vals := multiDenseVals[d]
				if tc.sparse {
					vals = multiSparseVals[d]
				}
				return intInBounds(vals, tc.low, tc.hi, true, false, true, false)
			})
			assertFilterAndNot(t, s, n, tc.name, tc.f, want)
		}

		// 5. Float64 dense, sparse, multi-valued (±Inf, -0.0/+0.0, open/closed).
		negZero := math.Copysign(0, -1)
		for _, tc := range []struct {
			name     string
			f        goardex.Filter
			low      float64
			high     float64
			hasLow   bool
			lowOpen  bool
			hasHigh  bool
			highOpen bool
		}{
			{"fDense_[-0,+0]", fDense.Range(goardex.Including(negZero), goardex.Including(0.0)), negZero, 0.0, true, false, true, false},
			{"fDense_(-0,+0]", fDense.Range(goardex.Excluding(negZero), goardex.Including(0.0)), negZero, 0.0, true, true, true, false},
			{"fDense_[-0,+0)", fDense.Range(goardex.Including(negZero), goardex.Excluding(0.0)), negZero, 0.0, true, false, true, true},
			{"fDense_[10,12]", fDense.Range(goardex.Including(10.0), goardex.Including(12.0)), 10.0, 12.0, true, false, true, false},
			{"fDense_(10,12)", fDense.Range(goardex.Excluding(10.0), goardex.Excluding(12.0)), 10.0, 12.0, true, true, true, true},
			{"fDense_[100,100]", fDense.Range(goardex.Including(100.0), goardex.Including(100.0)), 100.0, 100.0, true, false, true, false},
			{"fDense_[-Inf,+Inf]", fDense.Range(goardex.Including(math.Inf(-1)), goardex.Including(math.Inf(1))), math.Inf(-1), math.Inf(1), true, false, true, false},
			{"fDense_(-Inf,+Inf)", fDense.Range(goardex.Excluding(math.Inf(-1)), goardex.Excluding(math.Inf(1))), math.Inf(-1), math.Inf(1), true, true, true, true},
			{"fDense_After(100)", fDense.After(100.0), 100.0, 0, true, true, false, false},
			{"fDense_Before(-50)", fDense.Before(-50.0), 0, -50.0, false, false, true, true},
			{"fDense_UpTo(0)", fDense.UpTo(0.0), 0, 0.0, false, false, true, false},
			{"fDense_From(100)", fDense.From(100.0), 100.0, 0, true, false, false, false},
			{"fDense_empty_hi<lo", fDense.Range(goardex.Including(20.0), goardex.Including(10.0)), 20.0, 10.0, true, false, true, false},
			{"fDense_empty_open", fDense.Range(goardex.Excluding(10.0), goardex.Including(10.0)), 10.0, 10.0, true, true, true, false},
			{"fDense_In_dup", fDense.In(10.0, 10.0), 10.0, 10.0, true, false, true, false},
		} {
			want := filterWhere(n, func(d int) bool {
				return floatInBounds([]float64{fDenseVals[d]}, tc.low, tc.high, tc.hasLow, tc.lowOpen, tc.hasHigh, tc.highOpen)
			})
			assertFilterAndNot(t, s, n, tc.name, tc.f, want)
		}
		for _, tc := range []struct {
			name    string
			f       goardex.Filter
			low, hi float64
			lowOpen bool
			hiOpen  bool
		}{
			{"fSparse_[0,0]", fSparse.Range(goardex.Including(0.0), goardex.Including(0.0)), 0, 0, false, false},
			{"fSparse_[10,20]", fSparse.Range(goardex.Including(10.0), goardex.Including(20.0)), 10, 20, false, false},
			{"fSparse_(-20,-10)", fSparse.Range(goardex.Excluding(-20.0), goardex.Excluding(-10.0)), -20, -10, true, true},
			{"fSparse_[-1,1]", fSparse.Range(goardex.Including(-1.0), goardex.Including(1.0)), -1, 1, false, false},
		} {
			want := filterWhere(n, func(d int) bool {
				return fSparseHas[d] && floatInBounds([]float64{fSparseVals[d]}, tc.low, tc.hi, true, tc.lowOpen, true, tc.hiOpen)
			})
			assertFilterAndNot(t, s, n, tc.name, tc.f, want)
		}
		assertFilterAndNot(t, s, n, "fMulti_[5,6]", fMulti.Range(goardex.Including(5.0), goardex.Including(6.0)),
			filterWhere(n, func(d int) bool { return floatInBounds(fMultiVals[d], 5.0, 6.0, true, false, true, false) }))
		assertFilterAndNot(t, s, n, "fMulti_(5,6)", fMulti.Range(goardex.Excluding(5.0), goardex.Excluding(6.0)),
			filterWhere(n, func(d int) bool { return floatInBounds(fMultiVals[d], 5.0, 6.0, true, true, true, true) }))
		assertFilterAndNot(t, s, n, "fMulti_[10,25]", fMulti.Range(goardex.Including(10.0), goardex.Including(25.0)),
			filterWhere(n, func(d int) bool { return floatInBounds(fMultiVals[d], 10.0, 25.0, true, false, true, false) }))

		// 6. Time field.
		tLo, tHi := epoch.Add(100*time.Second), epoch.Add(320*time.Second)
		assertFilterAndNot(t, s, n, "when_range", when.Range(goardex.Including(tLo), goardex.Including(tHi)),
			filterWhere(n, func(d int) bool {
				return whenHas[d] && whenVals[d] >= tLo.UnixMilli() && whenVals[d] <= tHi.UnixMilli()
			}))

		// 7. Bool dense & sparse.
		assertFilterAndNot(t, s, n, "flagDense_true", flagDense.Is(true), filterWhere(n, func(d int) bool { return flagDenseVals[d] }))
		assertFilterAndNot(t, s, n, "flagDense_false", flagDense.Is(false), filterWhere(n, func(d int) bool { return !flagDenseVals[d] }))
		assertFilterAndNot(t, s, n, "flagSparse_true", flagSparse.Is(true), filterWhere(n, func(d int) bool { return flagSparseHas[d] && flagSparseVals[d] }))
		assertFilterAndNot(t, s, n, "flagSparse_false", flagSparse.Is(false), filterWhere(n, func(d int) bool { return flagSparseHas[d] && !flagSparseVals[d] }))

		// 8. Narrow (< n/16), mid (~n/10), and broad (~n/2) among combinations.
		for _, mask := range []struct {
			name string
			f    goardex.Filter
			ok   []bool
		}{
			{"rare", rare.Is(true), rareMask},
			{"rare_tag", tag.In("rare"), rareMask},
			{"mid", mid.Is(true), midMask},
			{"broad", broad.Is(true), broadMask},
			{"first_block", firstBlock.Is(true), firstBlockMask},
		} {
			assertFilterExact(t, s, "dense_"+mask.name,
				goardex.And(mask.f, dense.Range(goardex.Including(int64(100)), goardex.Including(int64(519)))),
				filterWhereIn(mask.ok, func(d int) bool { return denseVals[d] >= 100 && denseVals[d] <= 519 }))
			assertFilterExact(t, s, "sparse_"+mask.name,
				goardex.And(mask.f, sparse.Range(goardex.Including(int64(500)), goardex.Including(int64(624)))),
				filterWhereIn(mask.ok, func(d int) bool { return sparseHas[d] && sparseVals[d] >= 500 && sparseVals[d] <= 624 }))
			assertFilterExact(t, s, "multiDense_"+mask.name,
				goardex.And(mask.f, multiDense.Range(goardex.Including(int64(10)), goardex.Including(int64(15)))),
				filterWhereIn(mask.ok, func(d int) bool { return intInBounds(multiDenseVals[d], 10, 15, true, false, true, false) }))
			assertFilterExact(t, s, "fDense_"+mask.name,
				goardex.And(mask.f, fDense.Range(goardex.Including(10.0), goardex.Including(12.0))),
				filterWhereIn(mask.ok, func(d int) bool { return fDenseVals[d] >= 10.0 && fDenseVals[d] <= 12.0 }))
			assertFilterExact(t, s, "fMulti_"+mask.name,
				goardex.And(mask.f, fMulti.Range(goardex.Including(5.0), goardex.Including(6.0))),
				filterWhereIn(mask.ok, func(d int) bool { return floatInBounds(fMultiVals[d], 5.0, 6.0, true, false, true, false) }))
		}
	}
}

func TestColumnZoneMapUint64OverflowBounds(t *testing.T) {
	// Include MinInt64 and MaxInt64 so base=MinInt64 and full/near-full spans wrap uint64 if unguarded.
	v := goardex.Int64("v")
	const n = 1024
	vals := make([]int64, n)
	ix := buildZoneTestIndex(t, []goardex.Field{v}, func(b *goardex.Builder) error {
		for d := range n {
			switch d / 256 {
			case 0:
				vals[d] = math.MinInt64 + int64(d%10)
			case 1:
				vals[d] = -10 + int64(d%20)
			case 2:
				vals[d] = 1_000_000 + int64(d%10)
			default:
				vals[d] = math.MaxInt64 - int64(d%10)
			}
			if err := b.Add(v.Value(vals[d])); err != nil {
				return err
			}
		}
		return nil
	})
	s := ix.NewSearcher()
	for _, tc := range []struct {
		name    string
		low, hi int64
	}{
		{"min_only", math.MinInt64, math.MinInt64 + 5},
		{"max_only", math.MaxInt64 - 5, math.MaxInt64},
		{"mid_only", -5, 5},
		{"high_gap", math.MaxInt64 - 1000, math.MaxInt64 - 500},
		{"low_gap", math.MinInt64 + 500, math.MinInt64 + 1000},
		{"huge_span", math.MinInt64 + 100, math.MaxInt64 - 100},
		{"full_span", math.MinInt64, math.MaxInt64},
	} {
		want := filterWhere(n, func(d int) bool { return vals[d] >= tc.low && vals[d] <= tc.hi })
		assertFilterAndNot(t, s, n, tc.name, v.Range(goardex.Including(tc.low), goardex.Including(tc.hi)), want)
	}
}

func TestColumnZoneMapConcurrentSearchers(t *testing.T) {
	id := goardex.Int64("id")
	score := goardex.Float64("score")
	flag := goardex.Bool("flag")
	multi := goardex.Int64("multi")
	const n = 4096
	ix := buildZoneTestIndex(t, []goardex.Field{id, score, flag, multi}, func(b *goardex.Builder) error {
		for d := range n {
			if err := b.Add(
				id.Value(int64(d)),
				score.Value(float64(d)*0.5),
				flag.Value(d/256%2 == 0),
				multi.Value(int64(d), int64(d+10000)),
			); err != nil {
				return err
			}
		}
		return nil
	})
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			s := ix.NewSearcher()
			lo := int64((g % 8) * 512)
			hi := lo + 255
			for range 20 {
				got, err := s.Count(t.Context(), goardex.Query{}, id.Range(goardex.Including(lo), goardex.Including(hi)))
				if err != nil || got != 256 {
					t.Errorf("id count: got %d err %v", got, err)
				}
				fgot, err := s.Count(t.Context(), goardex.Query{}, score.Range(goardex.Including(float64(lo)*0.5), goardex.Including(float64(hi)*0.5)))
				if err != nil || fgot != 256 {
					t.Errorf("score count: got %d err %v", fgot, err)
				}
				bgot, err := s.Count(t.Context(), goardex.Query{}, flag.Is(true))
				if err != nil || bgot != n/2 {
					t.Errorf("flag count: got %d err %v", bgot, err)
				}
				mgot, err := s.Count(t.Context(), goardex.Query{}, multi.Range(goardex.Including(lo), goardex.Including(hi)))
				if err != nil || mgot != 256 {
					t.Errorf("multi count: got %d err %v", mgot, err)
				}
			}
		})
	}
	wg.Wait()
}

const benchDocs = 1_000_000

func buildBenchIndex(b *testing.B, mode string) *goardex.Index {
	b.Helper()
	num := goardex.Int64("num")
	flt := goardex.Float64("flt")
	tag := goardex.Keyword("tag")
	builder, err := goardex.NewBuilder(num, flt, tag)
	if err != nil {
		b.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(42, 99))
	for d := range benchDocs {
		var iv int64
		switch mode {
		case "clustered":
			// 1000-doc clusters spaced 1000 apart, small intra-cluster spread.
			iv = int64(d/1024)*1000 + int64(rng.IntN(100))
		case "selective":
			// Strictly monotonic values (e.g. timestamps/IDs); 1% slice hits 10k contiguous docs.
			iv = int64(d)
		case "uniform":
			// Uniform random across [0, 1M); every 256-doc block spans almost the whole range.
			iv = int64(rng.IntN(benchDocs))
		}
		tv := "common"
		if d%1000 == 0 {
			tv = "rare"
		}
		if err := builder.Add(num.Value(iv), flt.Value(float64(iv)), tag.Value(tv)); err != nil {
			b.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if _, err := builder.WriteTo(&buf); err != nil {
		b.Fatal(err)
	}
	ix, err := goardex.Open(buf.Bytes())
	if err != nil {
		b.Fatal(err)
	}
	return ix
}

func runRangeBench(b *testing.B, ix *goardex.Index, f goardex.Filter) {
	b.Helper()
	s := ix.NewSearcher()
	ctx := b.Context()
	// Warm once so lazy metadata is initialized outside the timed loop.
	if _, err := s.Matches(ctx, nil, goardex.Query{}, f); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	var sink uint64
	for b.Loop() {
		bm, err := s.Matches(ctx, nil, goardex.Query{}, f)
		if err != nil {
			b.Fatal(err)
		}
		sink += bm.Count()
	}
	if sink == 0 {
		b.Fatal("unexpected zero matches")
	}
}

func BenchmarkFilterRange_Clustered1M(b *testing.B) {
	ix := buildBenchIndex(b, "clustered")
	num, flt := goardex.Int64("num"), goardex.Float64("flt")
	b.Run("int64", func(b *testing.B) {
		runRangeBench(b, ix, num.Range(goardex.Including(int64(500_000)), goardex.Including(int64(509_999))))
	})
	b.Run("float64", func(b *testing.B) {
		runRangeBench(b, ix, flt.Range(goardex.Including(500_000.0), goardex.Including(509_999.0)))
	})
}

func BenchmarkFilterRange_Selective1Pct1M(b *testing.B) {
	ix := buildBenchIndex(b, "selective")
	num, flt := goardex.Int64("num"), goardex.Float64("flt")
	b.Run("int64", func(b *testing.B) {
		runRangeBench(b, ix, num.Range(goardex.Including(int64(500_000)), goardex.Including(int64(509_999))))
	})
	b.Run("float64", func(b *testing.B) {
		runRangeBench(b, ix, flt.Range(goardex.Including(500_000.0), goardex.Including(509_999.0)))
	})
}

func BenchmarkFilterRange_Uniform1M(b *testing.B) {
	ix := buildBenchIndex(b, "uniform")
	num, flt := goardex.Int64("num"), goardex.Float64("flt")
	b.Run("int64", func(b *testing.B) {
		runRangeBench(b, ix, num.Range(goardex.Including(int64(500_000)), goardex.Including(int64(509_999))))
	})
	b.Run("float64", func(b *testing.B) {
		runRangeBench(b, ix, flt.Range(goardex.Including(500_000.0), goardex.Including(509_999.0)))
	})
}

func BenchmarkFilterRange_NarrowAmong(b *testing.B) {
	ix := buildBenchIndex(b, "selective")
	num, flt, tag := goardex.Int64("num"), goardex.Float64("flt"), goardex.Keyword("tag")
	b.Run("int64", func(b *testing.B) {
		runRangeBench(b, ix, goardex.And(tag.In("rare"), num.Range(goardex.Including(int64(100_000)), goardex.Including(int64(900_000)))))
	})
	b.Run("float64", func(b *testing.B) {
		runRangeBench(b, ix, goardex.And(tag.In("rare"), flt.Range(goardex.Including(100_000.0), goardex.Including(900_000.0))))
	})
}
