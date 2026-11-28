package history

import (
	"slices"
	"testing"

	"pgregory.net/rapid"
)

func TestExcerptPoolCoversDistinctTermsInConversationOrder(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		parts [][]bool
		limit int
		want  []int
	}{
		{
			"one term keeps the first parts",
			[][]bool{{true}, {true}, {true}, {true}},
			3,
			[]int{0, 1, 2},
		},
		{
			"an uncovered term beats earlier repeats",
			[][]bool{{true, false}, {true, false}, {true, false}, {false, true}},
			2,
			[]int{0, 3},
		},
		{
			"a part with both terms comes first",
			[][]bool{{true, false}, {false, true}, {true, true}, {true, false}},
			1,
			[]int{2},
		},
		{
			"covered terms then prefer parts matching more terms",
			[][]bool{{true, true, false}, {false, false, true}, {true, false, false}, {false, true, true}},
			3,
			[]int{0, 1, 3},
		},
		{
			"fewer parts than the limit",
			[][]bool{{false, true}},
			3,
			[]int{0},
		},
	} {
		var pool excerptPool[int]
		for position, hits := range test.parts {
			if pool.wants(hits, test.limit) {
				pool.add(hits, position)
			}
		}

		if got := pool.pick(test.limit); !slices.Equal(got, test.want) {
			t.Errorf("%s: picked %v, want %v", test.name, got, test.want)
		}
	}
}

// TestExcerptPoolKeepsOnlyChoosableParts checks that bounding each set of
// matched terms to the limit, as both search paths do while reading parts,
// picks the same excerpts as choosing among every matching part.
func TestExcerptPoolKeepsOnlyChoosableParts(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		terms := rapid.IntRange(1, 3).Draw(t, "terms")
		limit := rapid.IntRange(1, 4).Draw(t, "limit")
		parts := rapid.SliceOfN(
			rapid.SliceOfN(rapid.Bool(), terms, terms),
			0,
			12,
		).Draw(t, "parts")

		var bounded, complete excerptPool[int]

		for position, hits := range parts {
			if !slices.Contains(hits, true) {
				continue
			}

			if bounded.wants(hits, limit) {
				bounded.add(hits, position)
			}

			complete.add(hits, position)
		}

		if got, want := bounded.pick(limit), complete.pick(limit); !slices.Equal(got, want) {
			t.Fatalf("bounded pool picked %v, complete pool %v", got, want)
		}
	})
}
