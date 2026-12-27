package wheel

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"testing"
	"testing/iotest"
)

// The reads below are the goopy-speed change's intent: reading a source into memory
// allocates about its own size, where io.ReadAll allocated about twice that.

func TestReadSized_AllocatesOnceTheDataSize(t *testing.T) {
	const n = 4 << 20
	line := []byte("def f(): pass\n")
	data := bytes.Repeat(line, n/len(line)+1)[:n]
	read := func(b *testing.B) {
		for range b.N {
			got, err := readSized(bytes.NewReader(data), n, MaxDecompressedFile+1)
			if err != nil || len(got) != n {
				b.Fatalf("readSized: %d bytes, %v", len(got), err)
			}
		}
	}
	readAll := func(b *testing.B) {
		for range b.N {
			if got, err := io.ReadAll(io.LimitReader(bytes.NewReader(data), MaxDecompressedFile+1)); err != nil || len(got) != n {
				b.Fatalf("ReadAll: %d bytes, %v", len(got), err)
			}
		}
	}
	sized := testing.Benchmark(read).AllocedBytesPerOp()
	all := testing.Benchmark(readAll).AllocedBytesPerOp()
	if sized > n+n/16 {
		t.Errorf("readSized allocated %d bytes for %d bytes of data, want at most %d", sized, n, n+n/16)
	}
	if all < sized+n/2 {
		t.Errorf("io.ReadAll allocated %d bytes, readSized %d: the baseline no longer shows the saving", all, sized)
	}
}

func TestReadSized(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 1000)
	for _, tc := range []struct {
		name        string
		size, limit int64
		want        int
		wantErr     error
	}{
		{"exact size", 1000, 5000, 1000, nil},
		{"size too small", 10, 5000, 1000, nil},
		{"size too large", 1 << 40, 5000, 1000, nil},
		{"size unknown", -1, 5000, 1000, nil},
		{"size zero", 0, 5000, 1000, nil},
		{"stops at the limit", 1000, 600, 600, nil},
		{"limit below size", 1 << 40, 1, 1, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readSized(bytes.NewReader(data), tc.size, tc.limit)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if len(got) != tc.want {
				t.Errorf("read %d bytes, want %d", len(got), tc.want)
			}
			if !bytes.Equal(got, data[:len(got)]) {
				t.Error("bytes read differ from the source")
			}
		})
	}
}

func TestReadSized_ReturnsReadError(t *testing.T) {
	boom := errors.New("boom")
	r := io.MultiReader(bytes.NewReader([]byte("abc")), iotest.ErrReader(boom))
	got, err := readSized(r, 100, 1000)
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if string(got) != "abc" {
		t.Errorf("got %q before the error, want abc", got)
	}
}

func TestEntryReadHint(t *testing.T) {
	hint := func(uncompressed, compressed uint64, totalSoFar int64) int64 {
		return entryReadHint(&zip.File{FileHeader: zip.FileHeader{
			UncompressedSize64: uncompressed, CompressedSize64: compressed,
		}}, totalSoFar)
	}
	for _, tc := range []struct {
		name         string
		uncompressed uint64
		compressed   uint64
		totalSoFar   int64
		want         int64
	}{
		{"a source that deflates 4 times", 40_000, 10_000, 0, 40_000},
		{"an empty file", 0, 0, 0, 0},
		{"a header that lies about a tiny stream", 1 << 40, 100, 0, 100*entryMaxRatio + entryMinHint},
		{"a header above the per file cap", 1 << 40, 1 << 40, 0, MaxDecompressedFile},
		{"the last bytes of the total budget", 40_000, 40_000, MaxDecompressedTotal - 5_000, 5_000},
		{"an exhausted total budget", 40_000, 40_000, MaxDecompressedTotal, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hint(tc.uncompressed, tc.compressed, tc.totalSoFar); got != tc.want {
				t.Errorf("hint = %d, want %d", got, tc.want)
			}
		})
	}
}
