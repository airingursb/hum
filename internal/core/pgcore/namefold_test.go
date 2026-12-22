package pgcore

import (
	"sync"
	"testing"
)

// These tests are pure functions: they need no PostgreSQL and never call newEnv.

var nameFoldInputs = []string{
	"",
	"readme.md",
	"README.MD",
	"Makefile",
	"straße",          // ß folds to ss
	"STRASSE",         // already folds to strasse
	"ſtate",           // long s folds to s
	"ǰ.txt",           // j with caron: full fold expands to j + U+030C
	"J̌.txt",          // decomposed capital J + combining caron
	"Ǆ-dz",            // titlecase digraph
	"ΣΊΣΥΦΟΣ",         // final sigma
	"İstanbul",        // dotted capital I
	"école",          // decomposed é, NFC recomposes
	"ÉCOLE",           // precomposed
	"ﬁle",             // ligature fi folds to fi
	"日本語/ファイル",        // no case
	"mixed-ß-ſ-ǰ-ABC", // all of the above in one name
}

func TestNameFoldValues(t *testing.T) {
	cases := map[string]string{
		"README.MD": "readme.md",
		"straße":    "strasse",
		"ſtate":     "state",
		"ǰ.txt":     "ǰ.txt",
		"J̌.txt":    "ǰ.txt",
		"ﬁle":       "file",
		"école":    "école",
		"ÉCOLE":     "école",
	}
	for in, want := range cases {
		if got := nameFold(in); got != want {
			t.Errorf("nameFold(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestNameFoldConcurrent guards #128: a shared cases.Caser is stateful and must
// not be used from several goroutines. Run with -race.
func TestNameFoldConcurrent(t *testing.T) {
	want := make([]string, len(nameFoldInputs))
	for i, s := range nameFoldInputs {
		want[i] = nameFold(s)
	}

	const goroutines = 32
	iters := 3000
	if testing.Short() {
		iters = 300
	}

	var wg sync.WaitGroup
	errs := make(chan string, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				k := (g + i) % len(nameFoldInputs)
				if got := nameFold(nameFoldInputs[k]); got != want[k] {
					errs <- "goroutine mismatch for " + nameFoldInputs[k] + ": got " + got + ", want " + want[k]
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func BenchmarkNameFold(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		nameFold(nameFoldInputs[i%len(nameFoldInputs)])
	}
}

func BenchmarkNameFoldParallel(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			nameFold(nameFoldInputs[i%len(nameFoldInputs)])
			i++
		}
	})
}
