package main

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

// Content generation. Everything here is synthetic: words come from a fixed
// list of neutral English words, names from counters.

var (
	rngMu sync.Mutex
	rng   = rand.New(rand.NewPCG(uint64(time.Now().UnixNano()), 1))
)

// seedRand makes generated names and content repeatable; 0 keeps the
// time-based seed.
func seedRand(seed uint64) {
	if seed == 0 {
		return
	}
	rngMu.Lock()
	rng = rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	rngMu.Unlock()
}

func randN(n uint64) uint64 {
	if n == 0 {
		return 0
	}
	rngMu.Lock()
	defer rngMu.Unlock()
	return rng.Uint64N(n)
}

func randInt(n int) int { return int(randN(uint64(n))) }

var words = strings.Fields(`alpha bravo river stone cloud maple orbit signal paper lantern
harbor meadow copper window garden falcon thread summit canvas ember
violet anchor beacon cedar delta forest glacier hollow island jasper
kettle ledger marble nectar oasis pebble quartz ripple saddle tundra
umber valley willow yonder zephyr bridge candle drift echo fable`)

// sentence returns n random words.
func sentence(n int) string {
	b := make([]string, n)
	for i := range b {
		b[i] = words[randInt(len(words))]
	}
	return strings.Join(b, " ")
}

// smallFile is the content of a seeded file in the flat test.
func smallFile(dir, name string) []byte {
	return []byte(fmt.Sprintf("# %s/%s\n\n%s\n", dir, name, sentence(8)))
}

// document is a whole Markdown document with a version token in its title,
// so every rewrite differs from the previous one.
func document(title, token string, lines int) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s (%s)\n\n", title, token)
	for i := 0; i < lines; i++ {
		if i > 0 && i%10 == 0 {
			fmt.Fprintf(&b, "\n## %s\n\n", sentence(2))
		}
		b.WriteString(sentence(6 + randInt(6)))
		b.WriteByte('\n')
	}
	return []byte(b.String())
}
