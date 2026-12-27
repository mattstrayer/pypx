package wheel

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
)

const (
	rangeBlockSize    = 256 * 1024      // cache granularity
	rangeTailSize     = 1024 * 1024     // fetched up front for the zip central directory
	rangeMaxReadahead = 4 * 1024 * 1024 // cap on one coalesced request
)

// errRangeUnsupported means the server did not honour an HTTP Range request.
var errRangeUnsupported = errors.New("wheel: server does not support range requests")

// httpReaderAt implements io.ReaderAt over HTTP Range requests. It caches
// fetched 256 KiB blocks. A miss that directly follows the previous fetch
// doubles the request length (up to rangeMaxReadahead), so sequential reads
// of adjacent zip entries coalesce into few requests.
type httpReaderAt struct {
	ctx    context.Context
	client *http.Client
	url    string
	size   int64

	mu      sync.Mutex
	blocks  map[int64][]byte
	lastEnd int64 // block index after the last fetched run, -1 if none
	nextRun int64 // blocks to fetch on the next sequential miss
	// chunks are the planned ranges, sorted by start. A read inside one needs no
	// request. A read outside them falls back to blocks.
	chunks []chunk

	statsMu  sync.Mutex
	requests int
	received int64
}

// chunk is a fetched range of the archive: data holds bytes start onward.
type chunk struct {
	start int64
	data  []byte
}

func (c chunk) end() int64 { return c.start + int64(len(c.data)) }

// newHTTPReaderAt prefetches the tail of the file, which also verifies that
// the server supports range requests.
func newHTTPReaderAt(ctx context.Context, client *http.Client, url string, size int64) (*httpReaderAt, error) {
	if size <= 0 {
		return nil, errRangeUnsupported
	}
	r := &httpReaderAt{
		ctx:     ctx,
		client:  client,
		url:     url,
		size:    size,
		blocks:  make(map[int64][]byte),
		lastEnd: -1,
		nextRun: 1,
	}
	first := int64(0)
	if size > rangeTailSize {
		first = (size - rangeTailSize) / rangeBlockSize
	}
	last := (size - 1) / rangeBlockSize
	if err := r.fetch(first, last); err != nil {
		return nil, err
	}
	return r, nil
}

// openHTTPReaderAt is newHTTPReaderAt for a file a reader already fetched the tail
// of: from seed, which makes no request.
func openHTTPReaderAt(ctx context.Context, client *http.Client, url string, size int64, seed *rangeSeed) (*httpReaderAt, error) {
	if seed == nil || seed.url != url || seed.size != size {
		return newHTTPReaderAt(ctx, client, url, size)
	}
	return &httpReaderAt{
		ctx:     ctx,
		client:  client,
		url:     url,
		size:    size,
		blocks:  maps.Clone(seed.blocks),
		lastEnd: seed.lastEnd,
		nextRun: 1,
	}, nil
}

// Stats returns the number of range requests made and body bytes received.
func (r *httpReaderAt) Stats() (requests int, received int64) {
	r.statsMu.Lock()
	defer r.statsMu.Unlock()
	return r.requests, r.received
}

// fetch downloads blocks [first, last] in one request and caches them.
func (r *httpReaderAt) fetch(first, last int64) error {
	start := first * rangeBlockSize
	end := min((last+1)*rangeBlockSize-1, r.size-1)
	buf, err := r.getRange(start, end)
	if err != nil {
		return err
	}
	for b := first; b <= last; b++ {
		lo := (b - first) * rangeBlockSize
		hi := min(lo+rangeBlockSize, int64(len(buf)))
		r.blocks[b] = buf[lo:hi]
	}
	r.lastEnd = last + 1
	return nil
}

// getRange downloads bytes [start, end] (inclusive) in one request. It does not
// touch the block cache, so several may run at once, and counts under the lock.
func (r *httpReaderAt) getRange(start, end int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	r.count(1, 0)

	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("status %d: %w", resp.StatusCode, errRangeUnsupported)
	}
	var cs, ce, ct int64
	cr := resp.Header.Get("Content-Range")
	if n, err := fmt.Sscanf(cr, "bytes %d-%d/%d", &cs, &ce, &ct); err != nil || n != 3 {
		return nil, fmt.Errorf("bad Content-Range %q: %w", cr, errRangeUnsupported)
	}
	if cs != start || ce != end || ct != r.size {
		return nil, fmt.Errorf("Content-Range %q does not match bytes=%d-%d/%d: %w", cr, start, end, r.size, errRangeUnsupported)
	}
	buf := make([]byte, end-start+1)
	if _, err := io.ReadFull(resp.Body, buf); err != nil {
		return nil, fmt.Errorf("reading range body: %w", err)
	}
	r.count(0, int64(len(buf)))
	return buf, nil
}

// count adds to the request and byte totals. fetch holds r.mu already, so the
// totals have their own lock.
func (r *httpReaderAt) count(requests int, received int64) {
	r.statsMu.Lock()
	r.requests += requests
	r.received += received
	r.statsMu.Unlock()
}

// prefetch fetches the planned spans, planParallel at a time, and serves reads
// inside them from memory. It fails with the first error, the same one a read of
// that range would have returned.
func (r *httpReaderAt) prefetch(spans []span) error {
	chunks := make([]chunk, len(spans))
	errs := make([]error, len(spans))
	sem := make(chan struct{}, planParallel)
	var wg sync.WaitGroup
	for i, s := range spans {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			data, err := r.getRange(s.start, s.end-1)
			chunks[i], errs[i] = chunk{s.start, data}, err
		}()
	}
	wg.Wait()
	// Report one cause. A range refusal stays recognisable as one, since the caller
	// falls back to a whole download on it.
	var first error
	for _, err := range errs {
		if errors.Is(err, errRangeUnsupported) {
			return err
		}
		if first == nil {
			first = err
		}
	}
	if first != nil {
		return first
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chunks = chunks
	return nil
}

// releaseBefore drops the planned chunks that end at or before off, once the caller
// has read everything it needs from them.
func (r *httpReaderAt) releaseBefore(off int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for n < len(r.chunks) && r.chunks[n].end() <= off {
		r.chunks[n] = chunk{}
		n++
	}
	r.chunks = r.chunks[n:]
}

// chunkAt returns the planned chunk that holds pos. The caller holds r.mu.
func (r *httpReaderAt) chunkAt(pos int64) (chunk, bool) {
	i, found := slices.BinarySearchFunc(r.chunks, pos, func(c chunk, pos int64) int {
		switch {
		case pos < c.start:
			return 1
		case pos >= c.end():
			return -1
		}
		return 0
	})
	if !found {
		return chunk{}, false
	}
	return r.chunks[i], true
}

// ReadAt implements io.ReaderAt.
func (r *httpReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= r.size {
		return 0, io.EOF
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	want := int64(len(p))
	eof := false
	if off+want > r.size {
		want = r.size - off
		eof = true
	}
	n := int64(0)
	for n < want {
		pos := off + n
		if c, ok := r.chunkAt(pos); ok {
			n += int64(copy(p[n:want], c.data[pos-c.start:]))
			continue
		}
		b := pos / rangeBlockSize
		blk, ok := r.blocks[b]
		if !ok {
			if err := r.fill(b, off+want-1); err != nil {
				return int(n), err
			}
			blk = r.blocks[b]
		}
		n += int64(copy(p[n:want], blk[pos-b*rangeBlockSize:]))
	}
	if eof {
		return int(n), io.EOF
	}
	return int(n), nil
}

// fill fetches the missing run starting at block b, covering at least up to
// byte lastByte, plus readahead when the miss continues the previous fetch.
func (r *httpReaderAt) fill(b, lastByte int64) error {
	needLast := lastByte / rangeBlockSize
	if b == r.lastEnd {
		if r.nextRun < rangeMaxReadahead/rangeBlockSize {
			r.nextRun *= 2
		}
	} else {
		r.nextRun = 1
	}
	last := max(b+r.nextRun-1, needLast)
	last = min(last, (r.size-1)/rangeBlockSize)
	// Stop the run before the first block that is already cached.
	for i := b + 1; i <= last; i++ {
		if _, ok := r.blocks[i]; ok {
			last = i - 1
			break
		}
	}
	return r.fetch(b, last)
}

// plan plans the reads of the entries extractPyFiles will open. The reader holds
// the archive from its prefetched tail onward, so the plan leaves that part out.
func (r *httpReaderAt) plan(zr *zip.Reader) (*rangePlan, error) {
	r.mu.Lock()
	heldFrom := r.size
	for b := range r.blocks {
		heldFrom = min(heldFrom, b*rangeBlockSize)
	}
	r.mu.Unlock()
	return planRanges(r, r.size, heldFrom, zr)
}
