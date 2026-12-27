package wheel

import (
	"sync"
	"time"
)

// An extraction is weighed, waits for memory, then fetched. Both steps read the
// release listing, and for a wheel read by range both read its tail with the zip
// directory. A Handoff passes what Weigh read to the Fetch that follows, which
// saves a request to PyPI and a megabyte from the file host for each extraction.
//
// An entry is taken once and expires, and the cache holds few, so a weighed
// extraction that never fetches (a cancelled request, a wait that outlived the
// entry) pins little and only briefly, whatever the traffic.
const (
	handoffMax = 4
	handoffTTL = time.Minute
	// A directory longer than the tail leaves more than the tail in the reader.
	// That is not worth holding.
	handoffMaxSeedBytes = 2 * rangeTailSize
)

// Handoff holds what Weigh read, for Fetch.
type Handoff struct {
	mu      sync.Mutex
	entries []handoffEntry // oldest first
	// now is replaced in tests.
	now func() time.Time
}

type handoffEntry struct {
	key     string
	at      time.Time
	release release
	seed    *rangeSeed
}

// release is the listing of one release's files.
type release struct {
	wheels, sdists []WheelFile
	resolved       string
}

// NewHandoff returns an empty Handoff.
func NewHandoff() *Handoff { return &Handoff{now: time.Now} }

// sharedHandoff is the one NewSource gives every source: Weigh and Fetch are called
// on separate sources, one for each step.
var sharedHandoff = NewHandoff()

func handoffKey(baseURL, name, version string) string {
	return baseURL + "\x00" + name + "\x00" + version
}

// put keeps what one weighing read, dropping the oldest entry beyond handoffMax.
func (h *Handoff) put(key string, rel release, seed *rangeSeed) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prune()
	h.drop(key)
	if len(h.entries) >= handoffMax {
		h.entries[0] = handoffEntry{}
		h.entries = h.entries[1:]
	}
	h.entries = append(h.entries, handoffEntry{key: key, at: h.now(), release: rel, seed: seed})
}

// take removes and returns the entry for key, if there is one that has not expired.
func (h *Handoff) take(key string) (handoffEntry, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prune()
	for i, e := range h.entries {
		if e.key == key {
			h.entries = append(h.entries[:i], h.entries[i+1:]...)
			return e, true
		}
	}
	return handoffEntry{}, false
}

func (h *Handoff) drop(key string) {
	for i, e := range h.entries {
		if e.key == key {
			h.entries = append(h.entries[:i], h.entries[i+1:]...)
			return
		}
	}
}

func (h *Handoff) prune() {
	cutoff := h.now().Add(-handoffTTL)
	n := 0
	for n < len(h.entries) && h.entries[n].at.Before(cutoff) {
		h.entries[n] = handoffEntry{}
		n++
	}
	h.entries = h.entries[n:]
}

// rangeSeed is the bytes a ranged reader already holds, for another reader of the
// same file to start from. Wheel files are immutable at their URL, so the bytes
// stay right for as long as the entry lives.
type rangeSeed struct {
	url     string
	size    int64
	blocks  map[int64][]byte
	lastEnd int64
}

// seed returns what r holds, or nil if that is more than a handoff should keep.
func (r *httpReaderAt) seed() *rangeSeed {
	r.mu.Lock()
	defer r.mu.Unlock()
	var held int64
	blocks := make(map[int64][]byte, len(r.blocks))
	for b, data := range r.blocks {
		held += int64(len(data))
		blocks[b] = data
	}
	if held > handoffMaxSeedBytes {
		return nil
	}
	return &rangeSeed{url: r.url, size: r.size, blocks: blocks, lastEnd: r.lastEnd}
}
